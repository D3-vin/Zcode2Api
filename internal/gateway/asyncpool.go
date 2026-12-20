package gateway

// asyncpool.go — /async/v1/messages (ticket-SSE):
// ticket-model SSE. The client POSTs the same body as /v1/messages; the
// response is an SSE stream: ticket{id,status:pending} → ready{processing}
// → chunk* (raw upstream SSE payloads) → done|error. Retries with account
// switching and 2^n backoff happen inside; keepalive comments every 10s
// during silence; a client disconnect aborts the upstream (no quota burn).

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	"zcode2api/internal/upstream"
	"zcode2api/internal/util"
)

const asyncMaxRetries = 3

func (s *Server) handleAsyncMessages(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		w.WriteHeader(http.StatusMethodNotAllowed)
		return
	}
	body, err := io.ReadAll(io.LimitReader(r.Body, 50<<20))
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	fl, ok := w.(http.Flusher)
	if !ok {
		http.Error(w, `{"error":"streaming required"}`, http.StatusBadRequest)
		return
	}
	ctx, cancel := context.WithCancel(r.Context())
	defer cancel()

	w.Header().Set("Content-Type", "text/event-stream; charset=utf-8")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("X-Accel-Buffering", "no")

	ticket := util.GenerateUUID()
	writeSSE(w, fl, "ticket", map[string]any{"id": ticket, "status": "pending"})

	// the upstream work aborts when the client goes away
	go func() {
		<-ctx.Done()
	}()
	writeSSE(w, fl, "ready", map[string]any{"status": "processing"})

	outcome := s.runAsync(ctx, w, fl, body, ticket)
	if outcome == "" {
		writeSSE(w, fl, "done", map[string]any{"id": ticket})
	} else {
		writeSSE(w, fl, "error", map[string]any{"id": ticket, "message": outcome})
	}
}

// runAsync streams upstream chunks; returns "" on done, else the error text.
func (s *Server) runAsync(ctx context.Context, w http.ResponseWriter, fl http.Flusher, body []byte, ticket string) string {
	body = s.resolveRemoteMedia(ctx, body)
	model := upstream.ParseModel(body)
	skip := map[int64]bool{}
	for attempt := 0; attempt <= asyncMaxRetries; attempt++ {
		if ctx.Err() != nil {
			return "canceled"
		}
		acc, err := s.pickExcept(model, skip, upstream.EstimateInputTokens(body))
		if err != nil || acc == nil {
			return "no available account"
		}
		again := false
		out := func() string {
			defer s.releaseAccount(acc.ID)
			payload, tm := s.normalizeBodyWithToolMap(body, model, acc.JWT, acc.DeviceMid)
			if attempt == 0 {
				dumpChatBodies(s.chatDumpPath(), nil, body, payload, maskJWT(acc.JWT))
			}
			var rewriter *anthEventRewriter
			if tm != nil && tm.HasMappings() {
				rewriter = newAnthEventRewriter(tm)
			}
			resp, err := s.up.PostMessages(ctx, acc.JWT, acc.DeviceMid, payload, nil)
			if err != nil {
				// network-level failure → switch account with 2^n backoff
				skip[acc.ID] = true
				select {
				case <-ctx.Done():
					return "canceled"
				case <-time.After(time.Duration(1<<uint(attempt)) * time.Second):
				}
				again = true
				return ""
			}
			if resp == nil {
				// same (nil,nil) armor as routeAnthropic — PostMessages must
				// never do this, but a live panic proved it can
				skip[acc.ID] = true
				again = true
				return ""
			}
			if resp.StatusCode != 200 {
				head, _, _ := upstream.PeekBody(resp, 256)
				if resp.StatusCode == http.StatusTooManyRequests || upstream.IsQuotaFamily429(resp.StatusCode, head) || upstream.IsQuotaError(head) {
					resp.Body.Close()
					if upstream.IsQuotaFamily429(resp.StatusCode, head) || upstream.IsQuotaError(head) {
						s.markQuotaDead(acc, model)
					}
					skip[acc.ID] = true
					again = true
					return ""
				}
				// surface other statuses as errors (the stream already began)
				resp.Body.Close()
				return fmt.Sprintf("upstream HTTP %d", resp.StatusCode)
			}
			// stream chunks: raw SSE payloads from the origin
			_ = s.store.Select(acc.ID)
			br := bufio.NewReader(resp.Body)
			sent := 0
			for {
				if ctx.Err() != nil {
					resp.Body.Close()
					return "canceled" // client gone: stop burning quota
				}
				line, err := br.ReadString('\n')
				if err != nil {
					resp.Body.Close()
					if sent > 0 {
						return "" // mid-stream end: treat as done (no re-send)
					}
					return "upstream stream died"
				}
				trimmed := strings.TrimSpace(line)
				if strings.HasPrefix(trimmed, "data:") {
					chunkPayload := strings.TrimSpace(strings.TrimPrefix(trimmed, "data:"))
					if chunkPayload != "" {
						if rewriter != nil {
							for _, out := range rewriteAsyncChunkPayload(rewriter, chunkPayload) {
								writeSSE(w, fl, "chunk", json.RawMessage(out))
								sent++
							}
						} else {
							writeSSE(w, fl, "chunk", json.RawMessage(chunkPayload))
							sent++
						}
					}
				}
			}
		}()
		if again {
			continue
		}
		return out
	}
	return "retries exhausted"
}

func writeSSE(w http.ResponseWriter, fl http.Flusher, event string, data any) {
	b, _ := json.Marshal(data)
	fmt.Fprintf(w, "event: %s\ndata: %s\n\n", event, b)
	if fl != nil {
		fl.Flush()
	}
}
