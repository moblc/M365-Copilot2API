package web

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"sync"
)

// Internal semantic events. Protocol-specific adapters consume these directly;
// no JSON or SSE round trip is required for production assistant output.
type agentToolDelta struct {
	Index                     int
	ID, Type, Name, Arguments string
}
type agentEvent struct {
	Role               bool
	Content, Reasoning string
	Tools              []agentToolDelta
	Finish             string
	Usage              map[string]any
	Extra              map[string]any
}

type agentEventReceiver interface {
	ReceiveAgentEvent(agentEvent) error
	ReceiveAgentDone() error
}

func (s *sseWriter) agent(id, model string, created int64, e agentEvent) error {
	if receiver, ok := s.w.(agentEventReceiver); ok {
		s.mu.Lock()
		defer s.mu.Unlock()
		s.committed = true
		return receiver.ReceiveAgentEvent(e)
	}
	delta := map[string]any{}
	if e.Role {
		delta["role"] = "assistant"
		delta["content"] = nil
	}
	if e.Content != "" {
		delta["content"] = e.Content
	}
	if e.Reasoning != "" {
		delta["reasoning_content"] = e.Reasoning
	}
	var tools []any
	for _, c := range e.Tools {
		f := map[string]any{"arguments": c.Arguments}
		call := map[string]any{"index": c.Index, "function": f}
		if c.Name != "" {
			f["name"] = c.Name
		}
		if c.ID != "" {
			call["id"] = c.ID
		}
		if c.Type != "" {
			call["type"] = c.Type
		}
		tools = append(tools, call)
	}
	if len(tools) > 0 {
		delta["tool_calls"] = tools
	}
	var finish any
	if e.Finish != "" {
		finish = e.Finish
	}
	chunk := map[string]any{"id": id, "object": "chat.completion.chunk", "created": created, "model": model, "choices": []any{map[string]any{"index": 0, "delta": delta, "finish_reason": finish}}}
	if e.Usage != nil {
		chunk["usage"] = e.Usage
		if finish == nil && len(delta) == 0 {
			chunk["choices"] = []any{}
		}
	}
	for k, v := range e.Extra {
		chunk[k] = v
	}
	return s.data(mustJSON(chunk))
}
func (s *sseWriter) agentDone() error {
	if receiver, ok := s.w.(agentEventReceiver); ok {
		s.mu.Lock()
		defer s.mu.Unlock()
		s.committed = true
		return receiver.ReceiveAgentDone()
	}
	return s.data("[DONE]")
}

// Sinks receive a structured result for non-streaming requests too.
type agentJSONReceiver interface{ ReceiveAgentJSON(any) bool }

var _ http.ResponseWriter = (*directAgentWriter)(nil)

// directAgentWriter is an internal response sink, with HTTP error capture for
// early validation failures. Only legacy error frames enter Write; successful
// output uses the typed event/result methods.
type directAgentWriter struct {
	header              http.Header
	status              int
	raw                 []byte
	result              map[string]any
	onDelta             func(chatDelta)
	failure             *adapterFailure
	finished, hasOutput bool
	ctx                 context.Context
	mu                  sync.Mutex
}

func newDirectAgentWriter(ctx context.Context, onDelta func(chatDelta)) *directAgentWriter {
	return &directAgentWriter{header: make(http.Header), ctx: ctx, onDelta: onDelta}
}
func (w *directAgentWriter) Header() http.Header { return w.header }
func (w *directAgentWriter) Flush()              {}
func (w *directAgentWriter) WriteHeader(status int) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.status == 0 {
		w.status = status
	}
}
func (w *directAgentWriter) Write(p []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if strings.HasPrefix(string(p), ":") {
		if strings.HasPrefix(string(p), ": keepalive") && w.onDelta != nil {
			w.onDelta(chatDelta{Keepalive: true})
		}
		return len(p), w.ctx.Err()
	}
	if w.status == 0 {
		w.status = 200
	}
	if len(w.raw)+len(p) <= 2<<20 {
		w.raw = append(w.raw, p...)
	}
	return len(p), w.ctx.Err()
}
func (w *directAgentWriter) ReceiveAgentJSON(v any) bool {
	m, ok := v.(map[string]any)
	if !ok {
		return false
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.status == 0 {
		w.status = 200
	}
	w.result = m
	return true
}
func (w *directAgentWriter) ReceiveAgentEvent(e agentEvent) error {
	if err := w.ctx.Err(); err != nil {
		return err
	}
	w.WriteHeader(200)
	d := chatDelta{Content: e.Content, Reasoning: e.Reasoning}
	for _, tc := range e.Tools {
		var t chatToolDelta
		t.Index, t.ID, t.Type = tc.Index, tc.ID, tc.Type
		t.Function.Name, t.Function.Arguments = tc.Name, tc.Arguments
		d.Tools = append(d.Tools, t)
	}
	w.hasOutput = w.hasOutput || d.Content != "" || len(d.Tools) > 0
	if w.onDelta != nil {
		w.onDelta(d)
	}
	return w.ctx.Err()
}
func (w *directAgentWriter) ReceiveAgentDone() error { w.finished = true; return w.ctx.Err() }
func (w *directAgentWriter) streamFailure() *adapterFailure {
	// Existing HTTP and legacy SSE error helpers still report their structured
	// error via Write. Never treat an error followed by DONE as success.
	if w.result != nil {
		if e, ok := w.result["error"].(map[string]any); ok {
			return &adapterFailure{max(w.status, 400), firstNonEmpty(fmt.Sprint(e["code"]), fmt.Sprint(e["type"]), "upstream_error"), sanitizePublicInternalText(fmt.Sprint(e["message"]))}
		}
	}
	for _, line := range strings.Split(string(w.raw), "\n") {
		line = strings.TrimSpace(strings.TrimPrefix(line, "data:"))
		var obj struct {
			Error *struct{ Code, Type, Message string }
		}
		if json.Unmarshal([]byte(line), &obj) == nil && obj.Error != nil {
			return &adapterFailure{max(w.status, 400), firstNonEmpty(obj.Error.Code, obj.Error.Type, "upstream_error"), sanitizePublicInternalText(obj.Error.Message)}
		}
	}
	if w.status >= 400 {
		return &adapterFailure{w.status, "upstream_error", errorMessage(w.raw, "upstream protocol error")}
	}
	if !w.finished {
		return &adapterFailure{502, "incomplete_stream", "agent stream ended before completion"}
	}
	if !w.hasOutput {
		return &adapterFailure{502, "empty_upstream_response", "ChatHub returned no text or tool call"}
	}
	return nil
}
