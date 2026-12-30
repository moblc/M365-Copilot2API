package web

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"sync"
	"time"

	"m365-copilot2api/internal/chathub"
)

type traceContextKey struct{}
type agentTrace struct {
	mu        sync.Mutex
	Events    []map[string]any
	Capture   bool
	Remaining int
}

func agentTraceHash(s string) string {
	if s == "" {
		return ""
	}
	return fmt.Sprintf("%x", sha256.Sum256([]byte(s)))[:12]
}
func appendAgentTrace(ctx context.Context, stage string, values map[string]any) {
	tr, _ := ctx.Value(traceContextKey{}).(*agentTrace)
	if tr == nil {
		return
	}
	tr.mu.Lock()
	defer tr.mu.Unlock()
	if len(tr.Events) >= 128 {
		return
	}
	values["stage"] = stage
	values["at"] = time.Now()
	tr.Events = append(tr.Events, values)
}
func (t *agentTrace) snapshot() []map[string]any {
	t.mu.Lock()
	defer t.mu.Unlock()
	return append([]map[string]any(nil), t.Events...)
}
func traceUpstreamStart(ctx context.Context, accountID string, req chathub.Request) func(chathub.Result, error) {
	now := time.Now()
	appendAgentTrace(ctx, "upstream.start", map[string]any{"account_hash": agentTraceHash(accountID), "tone": req.Tone, "conversation_hash": agentTraceHash(req.ConversationID), "prompt_bytes": len(req.Text), "tool_count": len(req.Tools)})
	traceAgentContent(ctx, "upstream.prompt", req.Text)
	return func(res chathub.Result, err error) {
		values := map[string]any{"account_hash": agentTraceHash(accountID), "conversation_hash": agentTraceHash(res.ConversationID), "duration_ms": time.Since(now).Milliseconds(), "response_bytes": len(res.Text), "event_count": len(res.Events), "ok": err == nil}
		if err != nil {
			values["error_code"] = streamErrorCode(err)
		}
		appendAgentTrace(ctx, "upstream.end", values)
		traceAgentContent(ctx, "upstream.answer", map[string]any{"text": res.Text, "events": res.Events})
	}
}

func traceAgentContent(ctx context.Context, stage string, v any) {
	tr, _ := ctx.Value(traceContextKey{}).(*agentTrace)
	if tr == nil || !tr.Capture {
		return
	}
	b, err := json.Marshal(v)
	if err != nil {
		return
	}
	tr.mu.Lock()
	defer tr.mu.Unlock()
	if len(tr.Events) >= 128 {
		return
	}
	if len(b) > tr.Remaining {
		tr.Events = append(tr.Events, map[string]any{"stage": stage, "at": time.Now(), "truncated": true, "bytes": len(b)})
		return
	}
	tr.Remaining -= len(b)
	tr.Events = append(tr.Events, map[string]any{"stage": stage, "at": time.Now(), "content": safeDebugSnapshot(b, false)})
}
