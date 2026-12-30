package web

import (
	"m365-copilot2api/internal/chathub"
	"net/http"
	"time"
	"unicode/utf8"
)

func writeToolResponse(w http.ResponseWriter, id, model string, stream bool, sendUsage bool, calls []detectedToolCall, res chathub.Result) error {
	return writeToolResponseWithText(w, id, model, stream, sendUsage, calls, res, "")
}
func writeToolResponseWithText(w http.ResponseWriter, id, model string, stream bool, sendUsage bool, calls []detectedToolCall, res chathub.Result, text string) error {
	if stream {
		flusher, _ := w.(http.Flusher)
		return writeToolStream(newSSEWriter(w, flusher), id, model, true, sendUsage, calls, res)
	}
	msg := map[string]any{"role": "assistant", "content": nil, "tool_calls": toolCallMaps(calls)}
	if text != "" {
		msg["content"] = text
	}
	if reasoning := sanitizePublicReasoningText(res.Reasoning); reasoning != "" {
		msg["reasoning_content"] = reasoning
	}
	pt, ct := toolResponseUsage(calls, res)
	jsonOut(w, map[string]any{"id": id, "object": "chat.completion", "created": time.Now().Unix(), "model": model, "choices": []any{map[string]any{"index": 0, "message": msg, "finish_reason": "tool_calls"}}, "m365": compatM365Metadata(res), "usage": map[string]any{"prompt_tokens": pt, "completion_tokens": ct, "total_tokens": pt + ct}})
	return nil
}
func toolResponseUsage(calls []detectedToolCall, res chathub.Result) (int64, int64) {
	pt := EstimateTokens(res.Text)
	for _, tc := range calls {
		pt += EstimateTokens(string(tc.Arguments))
	}
	return pt, EstimateTokens(res.Text)
}

func writeToolStream(sw *sseWriter, id, model string, first, sendUsage bool, calls []detectedToolCall, res chathub.Result) error {
	created := time.Now().Unix()
	emit := func(event agentEvent) error { return sw.agent(id, model, created, event) }
	if first {
		if err := emit(agentEvent{Role: true, Reasoning: sanitizePublicReasoningText(res.Reasoning)}); err != nil {
			return err
		}
	}
	const chunkSize = 512
	for i, tc := range calls {
		typ := tc.Type
		if typ == "" {
			typ = "function"
		}
		if err := emit(agentEvent{Tools: []agentToolDelta{{Index: i, ID: tc.ID, Type: typ, Name: tc.Name}}}); err != nil {
			return err
		}
		args := string(tc.Arguments)
		for off := 0; off < len(args); {
			end := off + chunkSize
			if end > len(args) {
				end = len(args)
			}
			for end < len(args) && !utf8.RuneStart(args[end]) {
				end++
			}
			if err := emit(agentEvent{Tools: []agentToolDelta{{Index: i, Arguments: args[off:end]}}}); err != nil {
				return err
			}
			off = end
		}
	}
	// Final status is its own event, not attached to an argument fragment.
	if err := emit(agentEvent{Finish: "tool_calls"}); err != nil {
		return err
	}
	if sendUsage {
		pt, ct := toolResponseUsage(calls, res)
		if err := emit(agentEvent{Usage: map[string]any{"prompt_tokens": pt, "completion_tokens": ct, "total_tokens": pt + ct}}); err != nil {
			return err
		}
	}
	return sw.agentDone()
}
