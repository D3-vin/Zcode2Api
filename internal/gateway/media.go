package gateway

import (
	"bytes"
	"context"
	"encoding/base64"
	"fmt"
	"io"
	"log"
	"mime"
	"net"
	"net/http"
	"net/url"
	"path/filepath"
	"strings"
	"time"
	"unicode/utf8"
)

const maxMediaBytes = 10 << 20 // 10 MiB cap for remote media downloads

// safeMediaClient fetches client-supplied media URLs (OpenAI image_url /
// file URLs, Anthropic image / document URL sources) directly without proxy
// env inheritance, blocking loopback/private/link-local targets (SSRF guard).
var safeMediaClient = newSafeMediaClient(false)

func isBlockedIP(ip net.IP) bool {
	if ip == nil {
		return true
	}
	if ip.IsLoopback() || ip.IsPrivate() || ip.IsLinkLocalUnicast() ||
		ip.IsLinkLocalMulticast() || ip.IsMulticast() || ip.IsUnspecified() {
		return true
	}
	if ip4 := ip.To4(); ip4 != nil && ip4[0] == 100 && ip4[1]&0xc0 == 64 {
		return true // CGNAT 100.64.0.0/10
	}
	return false
}

func newSafeMediaClient(allowPrivate bool) *http.Client {
	dialer := &net.Dialer{Timeout: 10 * time.Second, KeepAlive: 30 * time.Second}
	tr := &http.Transport{
		Proxy: nil,
		DialContext: func(ctx context.Context, network, addr string) (net.Conn, error) {
			host, port, err := net.SplitHostPort(addr)
			if err != nil {
				return nil, err
			}
			if ip := net.ParseIP(host); ip != nil {
				if !allowPrivate && isBlockedIP(ip) {
					return nil, fmt.Errorf("blocked address %s", host)
				}
				return dialer.DialContext(ctx, network, net.JoinHostPort(ip.String(), port))
			}
			ips, err := net.DefaultResolver.LookupIPAddr(ctx, host)
			if err != nil {
				return nil, err
			}
			for _, ip := range ips {
				if allowPrivate || !isBlockedIP(ip.IP) {
					return dialer.DialContext(ctx, network, net.JoinHostPort(ip.IP.String(), port))
				}
			}
			return nil, fmt.Errorf("blocked address for host %s", host)
		},
	}
	return &http.Client{
		Timeout:   15 * time.Second,
		Transport: tr,
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			if len(via) >= 5 {
				return fmt.Errorf("too many redirects")
			}
			if req.URL == nil || (req.URL.Scheme != "http" && req.URL.Scheme != "https") || req.URL.Hostname() == "" {
				return fmt.Errorf("invalid redirect URL")
			}
			return nil
		},
	}
}

type fetchedMedia struct {
	mediaType string
	data      []byte
	isImage   bool
	isPDF     bool
	isText    bool
}

func parseDataURL(s string) (mediaType, data string, isBase64, ok bool) {
	if len(s) < 5 || !strings.EqualFold(s[:5], "data:") {
		return "", "", false, false
	}
	meta, payload, found := strings.Cut(s[5:], ",")
	if !found {
		return "", "", false, false
	}
	parts := strings.Split(meta, ";")
	mediaType = strings.ToLower(strings.TrimSpace(parts[0]))
	for _, p := range parts[1:] {
		if strings.EqualFold(strings.TrimSpace(p), "base64") {
			isBase64 = true
		}
	}
	return mediaType, payload, isBase64, true
}

func normalizeImageMedia(mt string) (string, bool) {
	mt = strings.ToLower(strings.TrimSpace(mt))
	if mt == "image/jpg" {
		mt = "image/jpeg"
	}
	switch mt {
	case "image/png", "image/jpeg", "image/gif", "image/webp":
		return mt, true
	default:
		return "", false
	}
}

func isTextMedia(mt string) bool {
	mt = strings.ToLower(strings.TrimSpace(mt))
	if strings.HasPrefix(mt, "text/") {
		return true
	}
	switch mt {
	case "application/json", "application/xml", "application/javascript",
		"application/x-javascript", "application/yaml", "application/x-yaml",
		"application/toml":
		return true
	}
	return false
}

func detectMediaMIME(raw []byte, urlPath string) string {
	sniff := http.DetectContentType(raw)
	if i := strings.IndexByte(sniff, ';'); i >= 0 {
		sniff = sniff[:i]
	}
	sniff = strings.ToLower(strings.TrimSpace(sniff))
	if sniff == "text/plain" {
		if ext := strings.ToLower(filepath.Ext(urlPath)); ext != "" {
			if byExt := mime.TypeByExtension(ext); byExt != "" {
				if i := strings.IndexByte(byExt, ';'); i >= 0 {
					byExt = byExt[:i]
				}
				return strings.ToLower(strings.TrimSpace(byExt))
			}
		}
	}
	return sniff
}

func fetchMedia(ctx context.Context, client *http.Client, rawURL string) (fetchedMedia, error) {
	u, err := url.Parse(strings.TrimSpace(rawURL))
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Hostname() == "" {
		return fetchedMedia{}, fmt.Errorf("invalid media URL")
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u.String(), nil)
	if err != nil {
		return fetchedMedia{}, err
	}
	req.Header.Set("User-Agent", "zcode2api/1.0")
	resp, err := client.Do(req)
	if err != nil {
		return fetchedMedia{}, err
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return fetchedMedia{}, fmt.Errorf("HTTP %d", resp.StatusCode)
	}
	raw, err := io.ReadAll(io.LimitReader(resp.Body, maxMediaBytes+1))
	if err != nil {
		return fetchedMedia{}, err
	}
	if len(raw) == 0 {
		return fetchedMedia{}, fmt.Errorf("empty media body")
	}
	if len(raw) > maxMediaBytes {
		return fetchedMedia{}, fmt.Errorf("media exceeds %d bytes", maxMediaBytes)
	}
	ct := strings.ToLower(strings.TrimSpace(strings.Split(resp.Header.Get("Content-Type"), ";")[0]))
	if ct == "" || ct == "application/octet-stream" || ct == "binary/octet-stream" {
		var p string
		if resp.Request != nil && resp.Request.URL != nil {
			p = resp.Request.URL.Path
		}
		ct = detectMediaMIME(raw, p)
	}
	if imgMT, ok := normalizeImageMedia(ct); ok {
		return fetchedMedia{mediaType: imgMT, data: raw, isImage: true}, nil
	}
	if ct == "application/pdf" {
		return fetchedMedia{mediaType: "application/pdf", data: raw, isPDF: true}, nil
	}
	if isTextMedia(ct) && utf8.Valid(raw) {
		return fetchedMedia{mediaType: ct, data: raw, isText: true}, nil
	}
	return fetchedMedia{}, fmt.Errorf("unsupported media type: %s", ct)
}

func decodeBase64Loose(s string) ([]byte, bool) {
	s = strings.TrimSpace(s)
	if s == "" {
		return nil, false
	}
	if b, err := base64.StdEncoding.DecodeString(s); err == nil {
		return b, true
	}
	if b, err := base64.RawStdEncoding.DecodeString(s); err == nil {
		return b, true
	}
	return nil, false
}

func formatFileText(title, ctxNote, body string) string {
	title = strings.TrimSpace(title)
	ctxNote = strings.TrimSpace(ctxNote)
	switch {
	case title != "" && ctxNote != "":
		return "[Document: " + title + "]\n" + ctxNote + "\n\n" + body
	case title != "":
		return "[Document: " + title + "]\n" + body
	case ctxNote != "":
		return ctxNote + "\n\n" + body
	default:
		return body
	}
}

func copyCacheControl(src, dst *orderedDoc) {
	if cc, ok := src.Get("cache_control"); ok {
		dst.Set("cache_control", cc)
	}
}

func docStringField(doc *orderedDoc, key string) string {
	v, ok := doc.Get(key)
	if !ok {
		return ""
	}
	s, _ := v.(string)
	return s
}

// resolveRemoteMedia downloads client-supplied remote media URLs ONCE per
// request so upstream Z.AI (which rejects image source.type=url with 400/1210)
// receives base64 payloads. On download failure the block is left untouched so
// upstream can still handle PDF URLs or return its native error.
func (s *Server) resolveRemoteMedia(ctx context.Context, body []byte) []byte {
	if !bytes.Contains(body, []byte(`"url"`)) {
		return body
	}
	obj, err := parseOrdered(body)
	if err != nil {
		return body
	}
	mv, ok := obj.Get("messages")
	if !ok {
		return body
	}
	msgs, ok := mv.([]any)
	if !ok {
		return body
	}
	type result struct {
		m   fetchedMedia
		err error
	}
	cache := map[string]result{}
	changed := false

	get := func(rawURL string) (fetchedMedia, error) {
		if r, ok := cache[rawURL]; ok {
			return r.m, r.err
		}
		m, err := fetchMedia(ctx, safeMediaClient, rawURL)
		cache[rawURL] = result{m: m, err: err}
		return m, err
	}

	var rewriteContent func([]any) []any
	rewriteContent = func(blocks []any) []any {
		for i, item := range blocks {
			doc, ok := item.(*orderedDoc)
			if !ok {
				continue
			}
			btype := docStringField(doc, "type")
			if btype == "tool_result" {
				if sub, ok := doc.Get("content"); ok {
					if subArr, ok := sub.([]any); ok {
						doc.Set("content", rewriteContent(subArr))
						blocks[i] = doc
					}
				}
				continue
			}
			if btype != "image" && btype != "document" {
				continue
			}
			srcRaw, ok := doc.Get("source")
			src, ok := srcRaw.(*orderedDoc)
			if !ok || src == nil || docStringField(src, "type") != "url" {
				continue
			}
			rawURL := docStringField(src, "url")
			if rawURL == "" {
				continue
			}
			m, ferr := get(rawURL)
			if ferr != nil {
				log.Printf("[media] fetch failed (%s): %v", rawURL, ferr)
				continue
			}
			title := docStringField(doc, "title")
			ctxNote := docStringField(doc, "context")
			switch {
			case m.isImage:
				next := newOrderedDoc()
				next.Set("type", "image")
				sdoc := newOrderedDoc()
				sdoc.Set("type", "base64")
				sdoc.Set("media_type", m.mediaType)
				sdoc.Set("data", base64.StdEncoding.EncodeToString(m.data))
				next.Set("source", sdoc)
				copyCacheControl(doc, next)
				blocks[i] = next
				changed = true
			case m.isPDF:
				next := newOrderedDoc()
				next.Set("type", "document")
				if title != "" {
					next.Set("title", title)
				}
				if ctxNote != "" {
					next.Set("context", ctxNote)
				}
				sdoc := newOrderedDoc()
				sdoc.Set("type", "base64")
				sdoc.Set("media_type", "application/pdf")
				sdoc.Set("data", base64.StdEncoding.EncodeToString(m.data))
				next.Set("source", sdoc)
				copyCacheControl(doc, next)
				blocks[i] = next
				changed = true
			case m.isText:
				next := newOrderedDoc()
				next.Set("type", "text")
				next.Set("text", formatFileText(title, ctxNote, string(m.data)))
				copyCacheControl(doc, next)
				blocks[i] = next
				changed = true
			}
		}
		return blocks
	}

	for i, m := range msgs {
		doc, ok := m.(*orderedDoc)
		if !ok {
			continue
		}
		cv, ok := doc.Get("content")
		if !ok {
			continue
		}
		arr, ok := cv.([]any)
		if !ok {
			continue
		}
		doc.Set("content", rewriteContent(arr))
		msgs[i] = doc
	}
	if !changed {
		return body
	}
	obj.Set("messages", msgs)
	return encodeBody(obj)
}

// normalizeDocumentsInContent unfolds Anthropic document blocks that upstream
// Z.AI either silently ignores (source.type=text / content) or rejects with
// 400/1210 (non-PDF base64 payloads like text/plain, text/csv, JSON).
// PDF documents (application/pdf) are preserved as native document blocks.
func normalizeDocumentsInContent(blocks []any) ([]any, bool) {
	changed := false
	for i, item := range blocks {
		doc, ok := item.(*orderedDoc)
		if !ok {
			continue
		}
		btype := docStringField(doc, "type")
		if btype == "tool_result" {
			if sub, ok := doc.Get("content"); ok {
				if subArr, ok := sub.([]any); ok {
					if nextSub, ch := normalizeDocumentsInContent(subArr); ch {
						doc.Set("content", nextSub)
						blocks[i] = doc
						changed = true
					}
				}
			}
			continue
		}
		if btype != "document" {
			continue
		}
		srcRaw, ok := doc.Get("source")
		src, ok := srcRaw.(*orderedDoc)
		if !ok || src == nil {
			continue
		}
		title := docStringField(doc, "title")
		ctxNote := docStringField(doc, "context")
		srcType := docStringField(src, "type")

		switch srcType {
		case "text":
			data := docStringField(src, "data")
			if data == "" {
				continue
			}
			next := newOrderedDoc()
			next.Set("type", "text")
			next.Set("text", formatFileText(title, ctxNote, data))
			copyCacheControl(doc, next)
			blocks[i] = next
			changed = true

		case "content":
			subRaw, ok := src.Get("content")
			subArr, ok := subRaw.([]any)
			if !ok || len(subArr) == 0 {
				continue
			}
			var texts []string
			var hoisted []any
			for _, sub := range subArr {
				sd, ok := sub.(*orderedDoc)
				if !ok {
					continue
				}
				switch docStringField(sd, "type") {
				case "text":
					if t := docStringField(sd, "text"); t != "" {
						texts = append(texts, t)
					}
				case "image":
					hoisted = append(hoisted, sd)
				}
			}
			var repl []any
			if len(texts) > 0 {
				tb := newOrderedDoc()
				tb.Set("type", "text")
				tb.Set("text", formatFileText(title, ctxNote, strings.Join(texts, "\n")))
				if len(hoisted) == 0 {
					copyCacheControl(doc, tb)
				}
				repl = append(repl, tb)
			}
			for j, h := range hoisted {
				if j == len(hoisted)-1 {
					if hd, ok := h.(*orderedDoc); ok {
						copyCacheControl(doc, hd)
					}
				}
				repl = append(repl, h)
			}
			if len(repl) > 0 {
				next := append(blocks[:i:i], append(repl, blocks[i+1:]...)...)
				next, _ = normalizeDocumentsInContent(next)
				return next, true
			}

		case "base64":
			mt := docStringField(src, "media_type")
			data := docStringField(src, "data")
			if strings.EqualFold(strings.TrimSpace(mt), "application/pdf") || data == "" {
				continue
			}
			if imgMT, ok := normalizeImageMedia(mt); ok {
				next := newOrderedDoc()
				next.Set("type", "image")
				sdoc := newOrderedDoc()
				sdoc.Set("type", "base64")
				sdoc.Set("media_type", imgMT)
				sdoc.Set("data", data)
				next.Set("source", sdoc)
				copyCacheControl(doc, next)
				blocks[i] = next
				changed = true
				continue
			}
			if decoded, ok := decodeBase64Loose(data); ok && utf8.Valid(decoded) {
				next := newOrderedDoc()
				next.Set("type", "text")
				next.Set("text", formatFileText(title, ctxNote, string(decoded)))
				copyCacheControl(doc, next)
				blocks[i] = next
				changed = true
			}
		}
	}
	return blocks, changed
}
