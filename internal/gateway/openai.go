package gateway

import (
	"bufio"
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"
	"unicode/utf8"
	"zcode2api/internal/upstream"
	"zcode2api/internal/util"
)

func (s *Server) handleChatCompletions(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		w.WriteHeader(http.StatusMethodNotAllowed)
		return
	}
	raw, err := io.ReadAll(io.LimitReader(r.Body, 50<<20))
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	anth, err := OpenAIToAnthropic(raw)
	if err != nil {
		writeOpenAIError(w, http.StatusBadRequest, err.Error())
		return
	}
	s.routeAnthropic(w, r, anth, true)
}

func OpenAIToAnthropic(raw []byte) ([]byte, error) {
	var req struct {
		Model            string          `json:"model"`
		Stream           bool            `json:"stream"`
		MaxTokens        int             `json:"max_tokens"`
		MaxCompletionTok int             `json:"max_completion_tokens"`
		Stop             []string        `json:"stop"`
		ToolChoice       json.RawMessage `json:"tool_choice"`
		Messages         []oaMessage     `json:"messages"`
		Tools            []oaTool        `json:"tools"`
		Thinking         json.RawMessage `json:"thinking"`
	}
	if err := json.Unmarshal(raw, &req); err != nil {
		return nil, err
	}
	out := map[string]any{
		"model":  req.Model,
		"stream": req.Stream,
	}
	maxTok := req.MaxTokens
	if maxTok <= 0 {
		maxTok = req.MaxCompletionTok // OpenAI's newer field
	}
	if maxTok > 0 {
		out["max_tokens"] = maxTok
	} else {
		out["max_tokens"] = 4096 // OpenAI-compat default
	}
	if len(req.Stop) > 0 {
		out["stop_sequences"] = req.Stop
	}
	if len(req.Thinking) > 0 && string(req.Thinking) != "null" {
		var t any
		_ = json.Unmarshal(req.Thinking, &t)
		out["thinking"] = t
	}
	var system []any
	var msgs []any
	for _, m := range req.Messages {
		if m.Role == "system" || m.Role == "developer" {
			system = append(system, map[string]any{"type": "text", "text": m.Text()})
			continue
		}
		msgs = append(msgs, openaiMsgToAnth(m))
	}
	if len(system) > 0 {
		out["system"] = system
	}
	out["messages"] = msgs
	if len(req.Tools) > 0 {
		var tools []any
		for _, t := range req.Tools {
			schema := t.Function.Parameters
			if schema == nil {
				schema = map[string]any{"type": "object", "properties": map[string]any{}}
			}
			tools = append(tools, map[string]any{
				"name":         t.Function.Name,
				"description":  t.Function.Description,
				"input_schema": schema,
			})
		}
		// tool_choice: none drops tools entirely; required/named map through
		choice := "auto"
		var tcName string
		if len(req.ToolChoice) > 0 && string(req.ToolChoice) != "null" {
			var tc any
			if json.Unmarshal(req.ToolChoice, &tc) == nil {
				switch v := tc.(type) {
				case string:
					if v == "none" {
						tools = nil
					} else if v == "required" {
						choice = "any"
					}
				case map[string]any:
					if fn, ok := v["function"].(map[string]any); ok {
						if n, ok := fn["name"].(string); ok {
							choice = "tool"
							tcName = n
						}
					}
				}
			}
		}
		if len(tools) > 0 {
			out["tools"] = tools
			if choice == "tool" {
				out["tool_choice"] = map[string]any{"type": "tool", "name": tcName}
			} else {
				out["tool_choice"] = map[string]any{"type": choice}
			}
		}
	}
	return json.Marshal(out)
}

type oaMessage struct {
	Role       string          `json:"role"`
	Content    json.RawMessage `json:"content"`
	ToolCalls  []oaToolCall    `json:"tool_calls,omitempty"`
	ToolCallID string          `json:"tool_call_id,omitempty"`
}

func (m oaMessage) Text() string {
	if len(m.Content) == 0 {
		return ""
	}
	if m.Content[0] == '"' {
		var s string
		_ = json.Unmarshal(m.Content, &s)
		return s
	}
	var parts []struct {
		Type string `json:"type"`
		Text string `json:"text"`
	}
	if json.Unmarshal(m.Content, &parts) == nil {
		var b strings.Builder
		for _, p := range parts {
			b.WriteString(p.Text)
		}
		return b.String()
	}
	return string(m.Content)
}

type oaTool struct {
	Type     string `json:"type"`
	Function struct {
		Name        string         `json:"name"`
		Description string         `json:"description"`
		Parameters  map[string]any `json:"parameters"`
	} `json:"function"`
}

type oaToolCall struct {
	ID       string `json:"id"`
	Type     string `json:"type"`
	Function struct {
		Name      string `json:"name"`
		Arguments string `json:"arguments"`
	} `json:"function"`
}

func openaiMsgToAnth(m oaMessage) map[string]any {
	if m.Role == "tool" {
		var content any = m.Text()
		if blocks := m.contentBlocks(); blocks != nil {
			content = blocks
		}
		return map[string]any{
			"role": "user",
			"content": []any{map[string]any{
				"type":        "tool_result",
				"tool_use_id": m.ToolCallID,
				"content":     content,
			}},
		}
	}
	if m.Role == "assistant" && len(m.ToolCalls) > 0 {
		var blocks []any
		if t := m.Text(); t != "" {
			blocks = append(blocks, map[string]any{"type": "text", "text": t})
		}
		for _, tc := range m.ToolCalls {
			var input any
			if json.Unmarshal([]byte(tc.Function.Arguments), &input) != nil {
				input = map[string]any{}
			}
			blocks = append(blocks, map[string]any{
				"type":  "tool_use",
				"id":    tc.ID,
				"name":  tc.Function.Name,
				"input": input,
			})
		}
		return map[string]any{"role": "assistant", "content": blocks}
	}
	// multimodal content: text, image_url/input_image (data-URL or http(s)),
	// and file parts (PDF/image/text) → Anthropic blocks
	if blocks := m.contentBlocks(); blocks != nil {
		return map[string]any{"role": m.Role, "content": blocks}
	}
	return map[string]any{"role": m.Role, "content": m.Text()}
}

// contentBlocks converts OpenAI multimodal parts to Anthropic blocks.
// Nil = plain string content.
func (m oaMessage) contentBlocks() []any {
	if len(m.Content) == 0 || m.Content[0] != '[' {
		return nil
	}
	var parts []struct {
		Type     string          `json:"type"`
		Text     string          `json:"text"`
		ImageURL json.RawMessage `json:"image_url"`
		File     *struct {
			Filename string `json:"filename"`
			FileData string `json:"file_data"`
			FileID   string `json:"file_id"`
			URL      string `json:"url"`
		} `json:"file"`
	}
	if json.Unmarshal(m.Content, &parts) != nil {
		return nil
	}
	var blocks []any
	for _, p := range parts {
		switch p.Type {
		case "text":
			if p.Text != "" {
				blocks = append(blocks, map[string]any{"type": "text", "text": p.Text})
			}
		case "image_url", "input_image":
			imgURL := extractOpenAIImageURL(p.ImageURL)
			if imgURL == "" {
				continue
			}
			if mt, data, isB64, ok := parseDataURL(imgURL); ok && isB64 {
				if norm, ok := normalizeImageMedia(mt); ok {
					mt = norm
				}
				blocks = append(blocks, map[string]any{
					"type": "image", "source": map[string]any{
						"type": "base64", "media_type": mt, "data": data,
					},
				})
			} else if strings.HasPrefix(imgURL, "http://") || strings.HasPrefix(imgURL, "https://") {
				blocks = append(blocks, map[string]any{
					"type": "image", "source": map[string]any{
						"type": "url", "url": imgURL,
					},
				})
			}
		case "file":
			if p.File == nil {
				continue
			}
			ref := strings.TrimSpace(p.File.FileData)
			if ref == "" {
				ref = strings.TrimSpace(p.File.URL)
			}
			blocks = append(blocks, openaiFileBlocks(strings.TrimSpace(p.File.Filename), ref)...)
		}
	}
	if len(blocks) == 0 {
		return nil
	}
	return blocks
}

func extractOpenAIImageURL(raw json.RawMessage) string {
	raw = bytes.TrimSpace(raw)
	if len(raw) == 0 || string(raw) == "null" {
		return ""
	}
	if raw[0] == '"' {
		var s string
		_ = json.Unmarshal(raw, &s)
		return strings.TrimSpace(s)
	}
	var obj struct {
		URL string `json:"url"`
	}
	if json.Unmarshal(raw, &obj) == nil {
		return strings.TrimSpace(obj.URL)
	}
	return ""
}

func openaiFileBlocks(filename, fileData string) []any {
	if fileData == "" {
		return nil
	}
	if mt, payload, isB64, ok := parseDataURL(fileData); ok {
		if (mt == "" || mt == "application/octet-stream") && strings.HasSuffix(strings.ToLower(filename), ".pdf") {
			mt = "application/pdf"
		}
		if mt == "application/pdf" {
			doc := map[string]any{
				"type": "document",
				"source": map[string]any{
					"type": "base64", "media_type": "application/pdf", "data": payload,
				},
			}
			if filename != "" {
				doc["title"] = filename
			}
			return []any{doc}
		}
		if imgMT, ok := normalizeImageMedia(mt); ok {
			return []any{map[string]any{
				"type": "image",
				"source": map[string]any{
					"type": "base64", "media_type": imgMT, "data": payload,
				},
			}}
		}
		text := payload
		if isB64 {
			decoded, ok := decodeBase64Loose(payload)
			if !ok || !utf8.Valid(decoded) {
				return nil
			}
			text = string(decoded)
		}
		return []any{map[string]any{"type": "text", "text": formatFileText(filename, "", text)}}
	}
	if strings.HasPrefix(fileData, "http://") || strings.HasPrefix(fileData, "https://") {
		doc := map[string]any{
			"type":   "document",
			"source": map[string]any{"type": "url", "url": fileData},
		}
		if filename != "" {
			doc["title"] = filename
		}
		return []any{doc}
	}
	if strings.HasSuffix(strings.ToLower(filename), ".pdf") && strings.HasPrefix(fileData, "JVBERi0") {
		doc := map[string]any{
			"type": "document",
			"source": map[string]any{
				"type": "base64", "media_type": "application/pdf", "data": fileData,
			},
		}
		if filename != "" {
			doc["title"] = filename
		}
		return []any{doc}
	}
	return []any{map[string]any{"type": "text", "text": formatFileText(filename, "", fileData)}}
}

func (s *Server) writeOpenAIFromOrigin(w http.ResponseWriter, resp *http.Response, head []byte, rest io.ReadCloser, outModel string, stream bool) {
	defer resp.Body.Close()
	id := "chatcmpl-" + util.GenerateUUID()
	// rest (the wrapped resp.Body) already starts with head — head feeds
	// detection only, never the byte stream
	if !upstream.IsSSE(head) {
		// non-stream upstream: a complete Anthropic message JSON — convert it
		writeOpenAIFromJSON(w, resp.StatusCode, rest, id, outModel)
		return
	}
	src := rest
	if !stream {
		text, tools, err := collectAnthropic(src)
		if err != nil {
			writeOpenAIError(w, http.StatusBadGateway, err.Error())
			return
		}
		msg := map[string]any{"role": "assistant", "content": text}
		finish := "stop"
		if len(tools) > 0 {
			msg["tool_calls"] = tools
			finish = "tool_calls"
		}
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(map[string]any{
			"id":      id,
			"object":  "chat.completion",
			"created": time.Now().Unix(),
			"model":   outModel,
			"choices": []any{map[string]any{
				"index": 0, "message": msg, "finish_reason": finish,
			}},
		})
		return
	}
	w.Header().Set("Content-Type", "text/event-stream; charset=utf-8")
	w.Header().Set("Cache-Control", "no-cache")
	fl, _ := w.(http.Flusher)
	st := &oaStreamState{toolIdx: map[int]int{}}
	err := scanAnthropicSSE(src, func(ev string, data map[string]any) {
		chunk := anthEventToOA(ev, data, id, outModel, st)
		if chunk == nil {
			return
		}
		b, _ := json.Marshal(chunk)
		fmt.Fprintf(w, "data: %s\n\n", b)
		if fl != nil {
			fl.Flush()
		}
	})
	if err != nil {
		return
	}
	fmt.Fprintf(w, "data: [DONE]\n\n")
	if fl != nil {
		fl.Flush()
	}
}

// writeOpenAIFromJSON converts a complete Anthropic message document (the
// origin's non-stream reply) into an OpenAI chat.completion.
func writeOpenAIFromJSON(w http.ResponseWriter, status int, body io.Reader, id, outModel string) {
	raw, err := io.ReadAll(io.LimitReader(body, 8<<20))
	if err != nil {
		writeOpenAIError(w, http.StatusBadGateway, "read origin response: "+err.Error())
		return
	}
	var doc struct {
		Content []struct {
			Type  string          `json:"type"`
			Text  string          `json:"text"`
			ID    string          `json:"id"`
			Name  string          `json:"name"`
			Input json.RawMessage `json:"input"`
		} `json:"content"`
		StopReason string `json:"stop_reason"`
	}
	if err := json.Unmarshal(raw, &doc); err != nil {
		writeOpenAIError(w, status, string(raw))
		return
	}
	text := strings.Builder{}
	var tools []any
	for _, b := range doc.Content {
		switch b.Type {
		case "text":
			text.WriteString(b.Text)
		case "tool_use":
			args := string(b.Input)
			if args == "" || args == "null" {
				args = "{}"
			}
			tools = append(tools, map[string]any{
				"id": b.ID, "type": "function",
				"function": map[string]any{"name": b.Name, "arguments": args},
			})
		}
	}
	msg := map[string]any{"role": "assistant", "content": text.String()}
	finish := oaFinishReason(doc.StopReason)
	if len(tools) > 0 {
		msg["tool_calls"] = tools
		finish = "tool_calls"
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	json.NewEncoder(w).Encode(map[string]any{
		"id":      id,
		"object":  "chat.completion",
		"created": time.Now().Unix(),
		"model":   outModel,
		"choices": []any{map[string]any{
			"index": 0, "message": msg, "finish_reason": finish,
		}},
	})
}

func collectAnthropic(r io.Reader) (string, []any, error) {
	var text strings.Builder
	var tools []any
	var curTool map[string]any
	var args strings.Builder
	err := scanAnthropicSSE(r, func(ev string, data map[string]any) {
		switch ev {
		case "content_block_start":
			cb, _ := data["content_block"].(map[string]any)
			if upstream.Str(cb["type"]) == "tool_use" {
				curTool = map[string]any{
					"id": upstream.Str(cb["id"]), "type": "function",
					"function": map[string]any{"name": upstream.Str(cb["name"]), "arguments": ""},
				}
				args.Reset()
			}
		case "content_block_delta":
			d, _ := data["delta"].(map[string]any)
			switch upstream.Str(d["type"]) {
			case "text_delta":
				text.WriteString(upstream.Str(d["text"]))
			case "input_json_delta":
				args.WriteString(upstream.Str(d["partial_json"]))
			}
		case "content_block_stop":
			if curTool != nil {
				fn, _ := curTool["function"].(map[string]any)
				fn["arguments"] = args.String()
				tools = append(tools, curTool)
				curTool = nil
			}
		}
	})
	return text.String(), tools, err
}

func scanAnthropicSSE(r io.Reader, fn func(event string, data map[string]any)) error {
	sc := bufio.NewScanner(r)
	sc.Buffer(make([]byte, 0, 64*1024), 8<<20)
	var ev string
	for sc.Scan() {
		line := sc.Text()
		if strings.HasPrefix(line, "event:") {
			ev = strings.TrimSpace(strings.TrimPrefix(line, "event:"))
			continue
		}
		if !strings.HasPrefix(line, "data:") {
			continue
		}
		payload := strings.TrimSpace(strings.TrimPrefix(line, "data:"))
		var data map[string]any
		if json.Unmarshal([]byte(payload), &data) != nil {
			continue
		}
		if t := upstream.Str(data["type"]); t != "" {
			ev = t
		}
		fn(ev, data)
	}
	return sc.Err()
}

// oaStreamState tracks one converted stream. OpenAI numbers tool calls
// 0,1,2… among tool calls only, while Anthropic's index counts every content
// block (thinking and text included), so the two must be mapped. finished
// records that finish_reason was already sent so message_stop doesn't
// overwrite "tool_calls" with "stop".
type oaStreamState struct {
	toolIdx  map[int]int
	finished bool
}

func oaFinishReason(stopReason string) string {
	switch stopReason {
	case "tool_use":
		return "tool_calls"
	case "max_tokens":
		return "length"
	}
	return "stop"
}

func anthEventToOA(ev string, data map[string]any, id, model string, st *oaStreamState) map[string]any {
	delta := map[string]any{}
	var finish *string
	switch ev {
	case "content_block_delta":
		d, _ := data["delta"].(map[string]any)
		switch upstream.Str(d["type"]) {
		case "text_delta":
			delta["content"] = upstream.Str(d["text"])
		case "thinking_delta":
			delta["reasoning_content"] = upstream.Str(d["thinking"])
		case "input_json_delta":
			idx, ok := st.toolIdx[upstream.AsInt(data["index"])]
			if !ok {
				return nil
			}
			delta["tool_calls"] = []any{map[string]any{
				"index": idx, "function": map[string]any{"arguments": upstream.Str(d["partial_json"])},
			}}
		default:
			return nil
		}
	case "content_block_start":
		cb, _ := data["content_block"].(map[string]any)
		if upstream.Str(cb["type"]) != "tool_use" {
			return nil
		}
		idx := len(st.toolIdx)
		st.toolIdx[upstream.AsInt(data["index"])] = idx
		delta["tool_calls"] = []any{map[string]any{
			"index": idx, "id": upstream.Str(cb["id"]), "type": "function",
			"function": map[string]any{"name": upstream.Str(cb["name"]), "arguments": ""},
		}}
	case "message_delta":
		md, _ := data["delta"].(map[string]any)
		if sr := upstream.Str(md["stop_reason"]); sr != "" {
			fr := oaFinishReason(sr)
			finish = &fr
			st.finished = true
		}
	case "message_stop":
		if st.finished {
			return nil
		}
		fr := "stop"
		finish = &fr
		st.finished = true
	default:
		return nil
	}
	ch := map[string]any{"index": 0, "delta": delta}
	if finish != nil {
		ch["finish_reason"] = *finish
	}
	return map[string]any{
		"id": id, "object": "chat.completion.chunk", "created": time.Now().Unix(),
		"model": model, "choices": []any{ch},
	}
}

func writeOpenAIError(w http.ResponseWriter, code int, msg string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	json.NewEncoder(w).Encode(map[string]any{
		"error": map[string]any{"message": msg, "type": "api_error"},
	})
}

func writeAnthropicError(w http.ResponseWriter, code int, typ, msg string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	json.NewEncoder(w).Encode(map[string]any{
		"type": "error", "error": map[string]any{"type": typ, "message": msg},
	})
}
