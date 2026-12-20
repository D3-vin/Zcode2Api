package gateway

// toolmap_sse.go — streaming/non-streaming response translation when the
// tool mapper is active.  Only responses that actually carry mapped tools are
// touched; the default copyOrigin path remains byte-for-byte unchanged.

import (
	"bufio"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"

	"zcode2api/internal/upstream"
)

// writeAnthropicFromOrigin relays an Anthropic /v1/messages response, mapping
// tool_use names/arguments back to the client when tm has entries.  Without
// mappings it falls back to the exact copyOrigin path.
func writeAnthropicFromOrigin(w http.ResponseWriter, resp *http.Response, head []byte, tm *ToolMap) {
	if tm == nil || !tm.HasMappings() {
		copyOrigin(w, resp, head)
		return
	}
	defer resp.Body.Close()
	ct := resp.Header.Get("Content-Type")
	isSSE := upstream.IsSSE(head)
	if ct == "" {
		if isSSE {
			ct = "text/event-stream; charset=utf-8"
		} else {
			ct = "application/json"
		}
	}
	w.Header().Set("Content-Type", ct)
	if isSSE {
		w.Header().Set("Cache-Control", "no-cache")
		w.Header().Set("X-Accel-Buffering", "no")
	}
	w.WriteHeader(resp.StatusCode)
	if isSSE {
		_ = transformAnthropicSSE(resp.Body, &flushWriter{w: w}, tm)
		return
	}
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 50<<20))
	if err != nil {
		return
	}
	_, _ = w.Write(rewriteAnthropicJSON(raw, tm))
}

func rewriteAnthropicJSON(raw []byte, tm *ToolMap) []byte {
	var doc map[string]any
	if json.Unmarshal(raw, &doc) != nil {
		return raw
	}
	content, ok := doc["content"].([]any)
	if !ok {
		return raw
	}
	changed := false
	for _, item := range content {
		bm, ok := item.(map[string]any)
		if !ok || stringValue(bm["type"]) != "tool_use" {
			continue
		}
		official := stringValue(bm["name"])
		e := tm.entryByOfficial(official)
		if e == nil {
			continue
		}
		bm["name"] = e.ClientName
		if e.Full {
			if inp, ok := bm["input"].(map[string]any); ok {
				bm["input"] = tm.MapResponseInput(official, inp)
			}
		}
		changed = true
	}
	if !changed {
		return raw
	}
	out, err := json.Marshal(doc)
	if err != nil {
		return raw
	}
	return out
}

// transformAnthropicSSE parses SSE events, rewrites mapped tool_use blocks,
// and writes valid Anthropic-SSE back to w.  Tool input deltas are buffered
// only when argument field translation is required; they are re-emitted as
// one input_json_delta immediately before content_block_stop.
func transformAnthropicSSE(r io.Reader, w io.Writer, tm *ToolMap) error {
	sc := bufio.NewScanner(r)
	sc.Buffer(make([]byte, 0, 64*1024), 16<<20)
	rw := newAnthEventRewriter(tm)
	var evName string
	var dataLines []string

	flush := func() {
		if len(dataLines) == 0 {
			return
		}
		payload := strings.Join(dataLines, "\n")
		var data map[string]any
		if err := json.Unmarshal([]byte(payload), &data); err != nil || data == nil {
			// Forward unknown/non-JSON events unchanged.
			if evName != "" {
				fmt.Fprintf(w, "event: %s\n", evName)
			}
			fmt.Fprintf(w, "data: %s\n\n", payload)
			return
		}
		if stringValue(data["type"]) == "" && evName != "" {
			data["type"] = evName
		}
		events := rw.Rewrite(data)
		for _, out := range events {
			ev := stringValue(out["type"])
			if ev == "" {
				ev = evName
			}
			b, err := json.Marshal(out)
			if err != nil {
				continue
			}
			if ev != "" {
				fmt.Fprintf(w, "event: %s\n", ev)
			}
			fmt.Fprintf(w, "data: %s\n\n", b)
		}
	}

	for sc.Scan() {
		line := strings.TrimRight(sc.Text(), "\r")
		switch {
		case strings.HasPrefix(line, "event:"):
			evName = strings.TrimSpace(strings.TrimPrefix(line, "event:"))
		case strings.HasPrefix(line, "data:"):
			dataLines = append(dataLines, strings.TrimSpace(strings.TrimPrefix(line, "data:")))
		case strings.TrimSpace(line) == "":
			flush()
			evName = ""
			dataLines = nil
		}
	}
	flush()
	return sc.Err()
}

// rewriteAsyncChunkPayload rewrites a single async raw payload (an Anthropic
// event JSON object) through the same stateful rewriter.  It returns the new
// payloads to emit; nil means the chunk was a suppressed tool delta.
func rewriteAsyncChunkPayload(rw *anthEventRewriter, payload string) []string {
	if rw == nil {
		return []string{payload}
	}
	var data map[string]any
	if json.Unmarshal([]byte(payload), &data) != nil || data == nil {
		return []string{payload}
	}
	events := rw.Rewrite(data)
	out := make([]string, 0, len(events))
	for _, ev := range events {
		b, err := json.Marshal(ev)
		if err != nil {
			continue
		}
		out = append(out, string(b))
	}
	return out
}
