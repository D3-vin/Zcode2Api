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
	s.routeAnthropic(w, r, anth, true, ParseIncludeUsage(raw))
}

func OpenAIToAnthropic(raw []byte) ([]byte, error) {
	var req struct {
		Model             string          `json:"model"`
		Stream            bool            `json:"stream"`
		MaxTokens         int             `json:"max_tokens"`
		MaxCompletionTok  int             `json:"max_completion_tokens"`
		Stop              []string        `json:"stop"`
		ToolChoice        json.RawMessage `json:"tool_choice"`
		ParallelToolCalls *bool           `json:"parallel_tool_calls"`
		Messages          []oaMessage     `json:"messages"`
		Tools             []oaTool        `json:"tools"`
		Thinking          json.RawMessage `json:"thinking"`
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
		// tool_choice: none drops tools entirely; required/named map through.
		// parallel_tool_calls=false maps to Anthropic's disable_parallel_tool_use.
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
			choiceObj := map[string]any{}
			if choice == "tool" {
				choiceObj["type"] = "tool"
				choiceObj["name"] = tcName
			} else if choice != "auto" {
				choiceObj["type"] = choice
			} else if req.ParallelToolCalls != nil && !*req.ParallelToolCalls {
				choiceObj["type"] = "auto"
			}
			if req.ParallelToolCalls != nil && !*req.ParallelToolCalls {
				choiceObj["disable_parallel_tool_use"] = true
			}
			if len(choiceObj) > 0 {
				out["tool_choice"] = choiceObj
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

func (s *Server) writeOpenAIFromOrigin(w http.ResponseWriter, resp *http.Response, head []byte, rest io.ReadCloser, outModel string, stream bool, includeUsage bool) {
	s.writeOpenAIFromOriginMap(w, resp, head, rest, outModel, stream, includeUsage, nil)
}

func (s *Server) writeOpenAIFromOriginMap(w http.ResponseWriter, resp *http.Response, head []byte, rest io.ReadCloser, outModel string, stream bool, includeUsage bool, tm *ToolMap) {
	defer resp.Body.Close()
	id := "chatcmpl-" + util.GenerateUUID()
	// rest (the wrapped resp.Body) already starts with head — head feeds
	// detection only, never the byte stream
	if !upstream.IsSSE(head) {
		// non-stream upstream: a complete Anthropic message JSON — convert it
		writeOpenAIFromJSONMap(w, resp.StatusCode, rest, id, outModel, tm)
		return
	}
	src := rest
	if !stream {
		text, tools, usage, err := collectAnthropic(src)
		if err != nil {
			writeOpenAIError(w, http.StatusBadGateway, err.Error())
			return
		}
		if tm != nil {
			tm.RewriteOpenAIToolCalls(tools)
		}
		msg := map[string]any{"role": "assistant", "content": text}
		finish := "stop"
		if len(tools) > 0 {
			msg["tool_calls"] = tools
			finish = "tool_calls"
		}
		out := map[string]any{
			"id":      id,
			"object":  "chat.completion",
			"created": time.Now().Unix(),
			"model":   outModel,
			"choices": []any{map[string]any{
				"index": 0, "message": msg, "finish_reason": finish,
			}},
		}
		if um := openAIUsageMap(usage); um != nil {
			out["usage"] = um
		}
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(out)
		return
	}
	w.Header().Set("Content-Type", "text/event-stream; charset=utf-8")
	w.Header().Set("Cache-Control", "no-cache")
	fl, _ := w.(http.Flusher)
	state := openAIStreamState{indices: make(map[int]int), tm: tm}
	err := scanAnthropicSSE(src, func(ev string, data map[string]any) {
		chunk := state.chunk(ev, data, id, outModel)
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
	if includeUsage {
		if um := openAIUsageMap(state.usage); um != nil {
			usageChunk := map[string]any{
				"id": id, "object": "chat.completion.chunk", "created": time.Now().Unix(),
				"model": outModel, "choices": []any{}, "usage": um,
			}
			b, _ := json.Marshal(usageChunk)
			fmt.Fprintf(w, "data: %s\n\n", b)
			if fl != nil {
				fl.Flush()
			}
		}
	}
	fmt.Fprintf(w, "data: [DONE]\n\n")
	if fl != nil {
		fl.Flush()
	}
}

// writeOpenAIFromJSON converts a complete Anthropic message document (the
// origin's non-stream reply) into an OpenAI chat.completion.
func writeOpenAIFromJSON(w http.ResponseWriter, status int, body io.Reader, id, outModel string) {
	writeOpenAIFromJSONMap(w, status, body, id, outModel, nil)
}

func writeOpenAIFromJSONMap(w http.ResponseWriter, status int, body io.Reader, id, outModel string, tm *ToolMap) {
	raw, err := io.ReadAll(io.LimitReader(body, 8<<20))
	if err != nil {
		writeOpenAIError(w, http.StatusBadGateway, "read origin response: "+err.Error())
		return
	}
	var doc struct {
		StopReason string `json:"stop_reason"`
		Content    []struct {
			ID    string          `json:"id"`
			Name  string          `json:"name"`
			Input json.RawMessage `json:"input"`
			Type  string          `json:"type"`
			Text  string          `json:"text"`
		} `json:"content"`
		Usage *struct {
			InputTokens              int `json:"input_tokens"`
			OutputTokens             int `json:"output_tokens"`
			CacheReadInputTokens     int `json:"cache_read_input_tokens"`
			CacheCreationInputTokens int `json:"cache_creation_input_tokens"`
		} `json:"usage"`
	}
	if err := json.Unmarshal(raw, &doc); err != nil {
		writeOpenAIError(w, status, string(raw))
		return
	}
	text := strings.Builder{}
	var tools []any
	for _, b := range doc.Content {
		if b.Type == "text" {
			text.WriteString(b.Text)
		} else if b.Type == "tool_use" {
			name := b.Name
			args := string(b.Input)
			if args == "" || args == "null" {
				args = "{}"
			}
			if tm != nil {
				if e := tm.entryByOfficial(b.Name); e != nil {
					name = e.ClientName
					if e.Full {
						args = tm.RewriteArgumentString(b.Name, args)
					}
				}
			}
			tools = append(tools, map[string]any{"id": b.ID, "type": "function",
				"function": map[string]any{"name": name, "arguments": args}})
		}
	}
	message := map[string]any{"role": "assistant", "content": text.String()}
	if len(tools) > 0 {
		message["tool_calls"] = tools
	}
	out := map[string]any{
		"id":      id,
		"object":  "chat.completion",
		"created": time.Now().Unix(),
		"model":   outModel,
		"choices": []any{map[string]any{
			"index": 0, "message": message,
			"finish_reason": openAIFinish(doc.StopReason, len(tools) > 0),
		}},
	}
	if doc.Usage != nil {
		if um := openAIUsageMap(Usage{
			In: doc.Usage.InputTokens, Out: doc.Usage.OutputTokens,
			CacheRead: doc.Usage.CacheReadInputTokens, CacheCreate: doc.Usage.CacheCreationInputTokens,
		}); um != nil {
			out["usage"] = um
		}
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	json.NewEncoder(w).Encode(out)
}

func collectAnthropic(r io.Reader) (string, []any, Usage, error) {
	var text strings.Builder
	var tools []any
	var curTool map[string]any
	var args strings.Builder
	var usage Usage
	err := scanAnthropicSSE(r, func(ev string, data map[string]any) {
		switch ev {
		case "message_start":
			if msg, ok := data["message"].(map[string]any); ok {
				if um, ok := msg["usage"].(map[string]any); ok {
					usage = mergeUsage(usage, usageFromMap(um))
				}
			}
		case "message_delta":
			if um, ok := data["usage"].(map[string]any); ok {
				usage = mergeUsage(usage, usageFromMap(um))
			}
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
	return text.String(), tools, usage, err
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

func usageFromMap(m map[string]any) Usage {
	if m == nil {
		return Usage{}
	}
	return Usage{
		In:          upstream.AsInt(m["input_tokens"]),
		Out:         upstream.AsInt(m["output_tokens"]),
		CacheRead:   upstream.AsInt(m["cache_read_input_tokens"]),
		CacheCreate: upstream.AsInt(m["cache_creation_input_tokens"]),
	}
}

func mergeUsage(dst, src Usage) Usage {
	if src.In > 0 {
		dst.In = src.In
	}
	if src.Out > 0 {
		dst.Out = src.Out
	}
	if src.CacheRead > 0 {
		dst.CacheRead = src.CacheRead
	}
	if src.CacheCreate > 0 {
		dst.CacheCreate = src.CacheCreate
	}
	return dst
}

// openAIUsageMap converts Anthropic token accounting (input_tokens excludes
// cache reads/creations) into OpenAI prompt/completion token fields.
func openAIUsageMap(u Usage) map[string]any {
	if u.In == 0 && u.Out == 0 && u.CacheRead == 0 && u.CacheCreate == 0 {
		return nil
	}
	prompt := u.In + u.CacheRead + u.CacheCreate
	out := map[string]any{
		"prompt_tokens":     prompt,
		"completion_tokens": u.Out,
		"total_tokens":      prompt + u.Out,
	}
	if u.CacheRead > 0 {
		out["prompt_tokens_details"] = map[string]any{"cached_tokens": u.CacheRead}
	}
	return out
}

func openAIFinish(reason string, hasTools bool) string {
	if reason == "max_tokens" || reason == "model_context_window_exceeded" {
		return "length"
	}
	if hasTools || reason == "tool_use" {
		return "tool_calls"
	}
	return "stop"
}

// Anthropic block indices include text and thinking. OpenAI only counts tools.
type openAIStreamState struct {
	indices  map[int]int
	finished bool
	usage    Usage
	tm       *ToolMap
	// full-schema mapping may need to buffer input_json_delta per OpenAI
	// tool index and emit the field-translated JSON at content_block_stop.
	toolTransform map[int]bool
	toolBuf       map[int]*strings.Builder
	toolOfficial  map[int]string
}

func (s *openAIStreamState) chunk(ev string, data map[string]any, id, model string) map[string]any {
	switch ev {
	case "message_start":
		if msg, ok := data["message"].(map[string]any); ok {
			if um, ok := msg["usage"].(map[string]any); ok {
				s.usage = mergeUsage(s.usage, usageFromMap(um))
			}
		}
	case "message_delta":
		if um, ok := data["usage"].(map[string]any); ok {
			s.usage = mergeUsage(s.usage, usageFromMap(um))
		}
	}
	if s.finished {
		return nil
	}
	if ev == "content_block_stop" && s.tm != nil && s.toolTransform != nil {
		aidx := upstream.AsInt(data["index"])
		if idx, ok := s.indices[aidx]; ok && s.toolTransform[idx] {
			raw := ""
			if b := s.toolBuf[idx]; b != nil {
				raw = b.String()
			}
			official := s.toolOfficial[idx]
			delete(s.toolTransform, idx)
			delete(s.toolBuf, idx)
			delete(s.toolOfficial, idx)
			args := s.tm.RewriteArgumentString(official, raw)
			delta := map[string]any{"tool_calls": []any{map[string]any{
				"index": idx, "function": map[string]any{"arguments": args},
			}}}
			return map[string]any{
				"id": id, "object": "chat.completion.chunk", "created": time.Now().Unix(),
				"model": model, "choices": []any{map[string]any{"index": 0, "delta": delta}},
			}
		}
	}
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
			aidx := upstream.AsInt(data["index"])
			idx, ok := s.indices[aidx]
			if !ok {
				return nil
			}
			if s.toolTransform != nil && s.toolTransform[idx] {
				if s.toolBuf[idx] == nil {
					s.toolBuf[idx] = &strings.Builder{}
				}
				s.toolBuf[idx].WriteString(upstream.Str(d["partial_json"]))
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
		aidx := upstream.AsInt(data["index"])
		idx := len(s.indices)
		s.indices[aidx] = idx
		rawName := upstream.Str(cb["name"])
		outName := rawName
		if s.tm != nil {
			if e := s.tm.entryByOfficial(rawName); e != nil {
				outName = e.ClientName
				if e.Full && e.TransformArgs {
					if s.toolTransform == nil {
						s.toolTransform = map[int]bool{}
						s.toolBuf = map[int]*strings.Builder{}
						s.toolOfficial = map[int]string{}
					}
					s.toolTransform[idx] = true
					s.toolBuf[idx] = &strings.Builder{}
					s.toolOfficial[idx] = rawName
				}
			}
		}
		delta["tool_calls"] = []any{map[string]any{
			"index": idx, "id": upstream.Str(cb["id"]), "type": "function",
			"function": map[string]any{"name": outName, "arguments": ""},
		}}
	case "message_delta", "message_stop":
		md, _ := data["delta"].(map[string]any)
		sr := upstream.Str(md["stop_reason"])
		if sr == "" && ev != "message_stop" {
			return nil
		}
		fr := openAIFinish(sr, len(s.indices) > 0)
		finish = &fr
		s.finished = true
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
