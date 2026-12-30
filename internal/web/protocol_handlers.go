package web

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"log"
	"net/http"
	"sort"
	"strings"
	"time"

	"m365-copilot2api/internal/chathub"

	"github.com/google/uuid"
)

// responseNamespace builds the isolation key tenant\x00user\x00session so a
// tenant can never read another tenant's response, two end-users multiplexed
// under one API key via `user` cannot cross-read, and two explicit sessions
// (X-M365-Session-Id / Session-Id) cannot cross-read.
func responseNamespace(tenant, user, sessionID string) string {
	return mustJSON([]string{tenant, strings.TrimSpace(user), sessionID})
}

func responseSessionID(r *http.Request, requests ...oaiReq) string {
	if h := explicitSessionHeader(r); h != "" {
		return h
	}
	if len(requests) > 0 {
		o := requests[0]
		if o.SessionKey != "" {
			return "body:" + o.SessionKey
		}
		if o.Metadata != nil && o.Metadata.SessionID != "" {
			return "metadata:" + o.Metadata.SessionID
		}
	}
	return ""
}

func tenantHashPrefix(tenant string) string {
	if len(tenant) >= 8 {
		return tenant[:8]
	}
	return tenant
}

func extractResponsesToolOutputIDs(input any) []string {
	arr, ok := input.([]any)
	if !ok {
		return nil
	}
	ids := make([]string, 0, len(arr))
	for _, raw := range arr {
		m, ok := raw.(map[string]any)
		if !ok {
			continue
		}
		typ, _ := m["type"].(string)
		if typ != "function_call_output" && typ != "custom_tool_call_output" {
			continue
		}
		if id, _ := m["call_id"].(string); strings.TrimSpace(id) != "" {
			ids = append(ids, strings.TrimSpace(id))
		}
	}
	return ids
}

func buildRespToolCallsMap(toolCalls []map[string]any) map[string]*ToolCallRecord {
	if len(toolCalls) == 0 {
		return map[string]*ToolCallRecord{}
	}
	m := make(map[string]*ToolCallRecord, len(toolCalls))
	for _, tc := range toolCalls {
		id, _ := tc["id"].(string)
		if id == "" {
			continue
		}
		fn, _ := tc["function"].(map[string]any)
		name, _ := fn["name"].(string)
		args, _ := fn["arguments"].(string)
		typ, _ := tc["type"].(string)
		if typ == "" {
			typ = "function"
		}
		m[id] = &ToolCallRecord{CallID: id, Name: name, Arguments: args, Type: typ}
	}
	return m
}

func sessionHashPrefix(s string) string {
	if s == "" {
		return "-"
	}
	h := sha256.Sum256([]byte(s))
	return hex.EncodeToString(h[:])[:8]
}

// streamResponsesAdapter converts the internal OpenAI SSE incrementally instead
// of buffering the entire completion in httptest.ResponseRecorder.
func (s *Server) streamResponsesAdapter(w http.ResponseWriter, r *http.Request, o oaiReq, model string, chat http.HandlerFunc) bool {
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("X-Accel-Buffering", "no")
	flusher, _ := w.(http.Flusher)
	sequence := 0
	var emitErr error
	emit := func(name string, v any) error {
		if emitErr != nil {
			return emitErr
		}
		if m, ok := v.(map[string]any); ok {
			m["sequence_number"] = sequence
			sequence++
		}
		emitErr = writeSSE(r, w, flusher, name, v)
		return emitErr
	}
	id := "resp_" + uuid.NewString()
	created := time.Now().Unix()
	emit("response.created", map[string]any{"type": "response.created", "response": map[string]any{"id": id, "object": "response", "status": "in_progress", "model": model, "output": []any{}}})
	emit("response.in_progress", map[string]any{"type": "response.in_progress", "response": map[string]any{"id": id, "object": "response", "created_at": created, "status": "in_progress", "model": model, "output": []any{}}})

	// Chat tool indices are local to tool_calls. Responses indices cover
	// every output item, including a message preceding the first tool.
	type outputItem struct {
		index                  int
		id, kind, callID, name string
		args                   strings.Builder
	}
	var items []*outputItem
	calls := map[int]*outputItem{}
	var message *outputItem
	var text strings.Builder
	failure := s.relayAgentStream(r, o, chat, func(delta chatDelta) {
		if delta.Keepalive {
			if emitErr == nil {
				emitErr = sseRaw(r.Context(), w, flusher, ": keepalive\n\n")
			}
			return
		}
		if delta.Content != "" {
			if message == nil {
				message = &outputItem{index: len(items), id: "msg_" + uuid.NewString(), kind: "message"}
				items = append(items, message)
				item := map[string]any{"type": "message", "id": message.id, "role": "assistant", "status": "in_progress", "content": []any{}}
				emit("response.output_item.added", map[string]any{"type": "response.output_item.added", "output_index": message.index, "item": item})
				emit("response.content_part.added", map[string]any{"type": "response.content_part.added", "output_index": message.index, "item_id": message.id, "content_index": 0, "part": map[string]any{"type": "output_text", "text": "", "annotations": []any{}}})
			}
			text.WriteString(delta.Content)
			emit("response.output_text.delta", map[string]any{"type": "response.output_text.delta", "output_index": message.index, "content_index": 0, "item_id": message.id, "delta": delta.Content})
		}
		for _, tc := range delta.Tools {
			st := calls[tc.Index]
			if st == nil {
				kind, prefix, field := "function_call", "fc_", "arguments"
				if tc.Type == "custom" {
					kind, prefix, field = "custom_tool_call", "ctc_", "input"
				}
				st = &outputItem{index: len(items), id: prefix + uuid.NewString(), kind: kind, callID: tc.ID, name: tc.Function.Name}
				calls[tc.Index] = st
				items = append(items, st)
				item := map[string]any{"type": kind, "id": st.id, "call_id": st.callID, "name": st.name, field: "", "status": "in_progress"}
				applyResponseToolNamespace(item, o.Tools, st.name)
				emit("response.output_item.added", map[string]any{"type": "response.output_item.added", "output_index": st.index, "item": item})
			} else {
				if tc.ID != "" {
					st.callID = tc.ID
				}
				st.name += tc.Function.Name
			}
			if args := tc.Function.Arguments; args != "" {
				st.args.WriteString(args)
				if st.kind == "function_call" {
					emit("response.function_call_arguments.delta", map[string]any{"type": "response.function_call_arguments.delta", "output_index": st.index, "item_id": st.id, "delta": args})
				}
			}
		}
	})
	if r.Context().Err() != nil || emitErr != nil {
		return false
	}
	if failure != nil {
		emit("response.failed", map[string]any{"type": "response.failed", "response": map[string]any{
			"id": id, "object": "response", "status": "failed", "model": model,
			"error": map[string]any{"code": failure.Code, "message": failure.Message},
		}})
		return false
	}
	output := make([]any, 0, len(items))
	var storedToolCalls []map[string]any
	var usage strings.Builder
	usage.WriteString(text.String())
	for _, st := range items {
		item := map[string]any{"type": st.kind, "id": st.id, "status": "completed"}
		if st == message {
			item["role"] = "assistant"
			item["content"] = []any{map[string]any{"type": "output_text", "text": text.String(), "annotations": []any{}}}
			emit("response.output_text.done", map[string]any{"type": "response.output_text.done", "output_index": st.index, "content_index": 0, "item_id": st.id, "text": text.String()})
			emit("response.content_part.done", map[string]any{"type": "response.content_part.done", "output_index": st.index, "item_id": st.id, "content_index": 0, "part": item["content"].([]any)[0]})
		} else {
			args := st.args.String()
			item["call_id"], item["name"] = st.callID, st.name
			applyResponseToolNamespace(item, o.Tools, st.name)
			typ := "function"
			if st.kind == "custom_tool_call" {
				typ = "custom"
				input := customToolInput(args)
				item["input"] = input
				emit("response.custom_tool_call_input.delta", map[string]any{"type": "response.custom_tool_call_input.delta", "output_index": st.index, "item_id": st.id, "delta": input})
				emit("response.custom_tool_call_input.done", map[string]any{"type": "response.custom_tool_call_input.done", "output_index": st.index, "item_id": st.id, "input": input})
			} else {
				item["arguments"] = args
				emit("response.function_call_arguments.done", map[string]any{"type": "response.function_call_arguments.done", "output_index": st.index, "item_id": st.id, "arguments": args})
			}
			storedToolCalls = append(storedToolCalls, map[string]any{"id": st.callID, "type": typ, "function": map[string]any{"name": st.name, "arguments": args}})
			usage.WriteString(st.name)
			usage.WriteString(args)
		}
		output = append(output, item)
		emit("response.output_item.done", map[string]any{"type": "response.output_item.done", "output_index": st.index, "item": item})
	}
	if emitErr != nil || len(output) == 0 {
		return false
	}
	usageOutput := usage.String()
	estimate := estimateResponsesUsage(model, o.Messages, o.Tools, o.ToolChoice, usageOutput)
	// Persist the streamed response node so a follow-up request carrying
	// previous_response_id can resolve its parent history and pending tool calls.
	tenant := tenantFromRequest(r)
	if tenant == "" {
		if prefix := extractAPIKey(r); prefix != "" {
			h := sha256.Sum256([]byte(prefix))
			tenant = hex.EncodeToString(h[:])
		} else {
			tenant = "anonymous"
		}
	}
	sessionID := responseSessionID(r, o)
	nsKey := responseNamespace(tenant, o.User, sessionID)
	stored := append([]oaiMsg(nil), o.Messages...)
	storedTools := append([]chathub.Tool(nil), o.Tools...)
	stored = append(stored, oaiMsg{Role: "assistant", Content: text.String(), ToolCalls: storedToolCalls})
	toolCallsMap := buildRespToolCallsMap(storedToolCalls)
	s.responseMu.Lock()
	if s.responseMessages == nil {
		s.responseMessages = map[string]map[string]*RespNode{}
	}
	bucket := s.responseMessages[nsKey]
	if bucket == nil {
		bucket = map[string]*RespNode{}
		s.responseMessages[nsKey] = bucket
	}
	for k, h := range bucket {
		if time.Since(h.At) > time.Hour {
			delete(bucket, k)
		}
	}
	if len(bucket) >= maxResponsesPerTenant {
		var oldestKey string
		var oldestAt time.Time
		for k, h := range bucket {
			if oldestKey == "" || h.At.Before(oldestAt) {
				oldestKey, oldestAt = k, h.At
			}
		}
		delete(bucket, oldestKey)
	}
	bucket[id] = &RespNode{At: time.Now(), Messages: stored, Tools: storedTools, ToolCalls: toolCallsMap, Version: 1, Consumed: false, Tenant: tenant, SessionID: sessionID, ChainKey: o.PromptCacheKey}
	s.responseMu.Unlock()

	resp := map[string]any{"id": id, "object": "response", "created_at": created, "status": "completed", "model": model, "output": output, "usage": estimate.Values, "m365": localUsageMetadata(estimate.Source)}
	if err := emit("response.completed", map[string]any{"type": "response.completed", "response": resp}); err != nil {
		s.responseMu.Lock()
		delete(s.responseMessages[nsKey], id)
		s.responseMu.Unlock()
		return false
	}
	return true
}

func (s *Server) runOpenAIAdapter(r *http.Request, o oaiReq) (map[string]any, []byte, int, error) {
	o.Stream = false
	w := newDirectAgentWriter(r.Context(), nil)
	s.serveAgent(w, r, o, 0)
	if w.result != nil {
		// No serialization of successful assistant data.
		if w.status >= 400 {
			return w.result, []byte(mustJSON(w.result)), w.status, nil
		}
		return w.result, nil, w.status, nil
	}
	var out map[string]any
	err := json.Unmarshal(w.raw, &out)
	return out, w.raw, w.status, err
}

func (s *Server) responses(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeResponsesError(w, 405, "invalid_request_error", "method not allowed")
		return
	}
	var body responsesRequest
	if json.NewDecoder(http.MaxBytesReader(w, r.Body, 10<<20)).Decode(&body) != nil {
		writeResponsesError(w, 400, "invalid_request_error", "bad json")
		return
	}
	o, err := body.openAI()
	if err != nil {
		writeResponsesError(w, 400, "invalid_request_error", err.Error())
		return
	}
	// Dual isolation: tenant\x00session so two keys never share history and
	// within one tenant two explicit sessions (X-M365-Session-Id) cannot
	// cross-read. Falls back to 8-char prefix display only for legacy callers
	// without a full-key tenant, but the bucket key is always
	// responseNamespace(tenant, sessionID).
	tenant := tenantFromRequest(r)
	if tenant == "" {
		if prefix := extractAPIKey(r); prefix != "" {
			h := sha256.Sum256([]byte(prefix))
			tenant = hex.EncodeToString(h[:])
		} else {
			tenant = "anonymous"
		}
	}
	sessionID := responseSessionID(r, o)
	nsKey := responseNamespace(tenant, o.User, sessionID)
	setAdapterReasoningHeaders(w, o)
	success := false
	if body.PreviousResponseID != "" {
		if body.NewConversation {
			writeResponsesError(w, 400, "invalid_request_error", "new_conversation cannot use previous_response_id")
			return
		}
		toolIDs := extractResponsesToolOutputIDs(body.Input)
		s.responseMu.Lock()
		bucket := s.responseMessages[nsKey]
		prior, ok := bucket[body.PreviousResponseID]
		if !ok || len(prior.Messages) == 0 || time.Since(prior.At) > time.Hour {
			s.responseMu.Unlock()
			writeResponsesError(w, 400, "invalid_request_error", "unknown previous_response_id")
			return
		}
		if prior.Tenant != "" && prior.Tenant != tenant {
			s.responseMu.Unlock()
			writeResponsesError(w, 400, "invalid_request_error", "previous_response_id tenant mismatch")
			return
		}
		if prior.SessionID != sessionID {
			s.responseMu.Unlock()
			writeResponsesError(w, 400, "invalid_request_error", "previous_response_id session mismatch")
			return
		}
		if prior.Consumed {
			dupVersion := prior.Version
			s.responseMu.Unlock()
			log.Printf("[responses-audit] tenantHash=%s session=%s previous=%s action=rejected_consumed version=%d tool_ids=%v", tenantHashPrefix(tenant), sessionHashPrefix(sessionID), body.PreviousResponseID, dupVersion, toolIDs)
			if s.debug != nil {
				s.debug.add(debugRecord{ID: "resp_" + uuid.NewString(), At: time.Now(), Path: "/v1/responses", Method: "POST", Status: 409, Level: "warn", Gateway: map[string]any{"previous_response_id": body.PreviousResponseID, "tenantHash": tenantHashPrefix(tenant), "session": sessionHashPrefix(sessionID), "tool_ids": toolIDs, "version": dupVersion, "action": "rejected_consumed"}})
			}
			writeResponsesError(w, 409, "conflict", "previous_response_id already consumed")
			return
		}
		if len(toolIDs) > 0 {
			if len(prior.ToolCalls) == 0 || len(toolIDs) != len(prior.ToolCalls) {
				s.responseMu.Unlock()
				writeResponsesError(w, 400, "invalid_request_error", "tool results must match all pending calls on previous_response_id")
				return
			}
			seen := make(map[string]bool, len(toolIDs))
			for _, id := range toolIDs {
				if seen[id] {
					s.responseMu.Unlock()
					writeResponsesError(w, 400, "invalid_request_error", "duplicate call_id: "+id)
					return
				}
				seen[id] = true
				if _, ok := prior.ToolCalls[id]; !ok {
					s.responseMu.Unlock()
					writeResponsesError(w, 400, "invalid_request_error", "call_id not in parent pending set: "+id)
					return
				}
			}
		} else if len(prior.ToolCalls) > 0 {
			s.responseMu.Unlock()
			writeResponsesError(w, 400, "invalid_request_error", "previous_response_id expects tool outputs for pending calls")
			return
		}
		prior.Version++
		prior.Consumed = true
		messages := append([]oaiMsg(nil), prior.Messages...)
		priorTools := append([]chathub.Tool(nil), prior.Tools...)
		priorChainKey := prior.ChainKey
		newVersion := prior.Version
		parentToolCount := len(prior.ToolCalls)
		s.responseMu.Unlock()
		// An HTTP/upstream failure must not permanently consume a valid tool
		// continuation. Release only our own claim, never another request's.
		defer func() {
			if success {
				return
			}
			s.responseMu.Lock()
			defer s.responseMu.Unlock()
			if node := s.responseMessages[nsKey][body.PreviousResponseID]; node == prior && node.Version == newVersion {
				node.Consumed = false
			}
		}()

		log.Printf("[responses-audit] tenantHash=%s session=%s previous=%s action=consumed version=%d tool_ids=%v parentToolCalls=%d", tenantHashPrefix(tenant), sessionHashPrefix(sessionID), body.PreviousResponseID, newVersion, toolIDs, parentToolCount)
		if s.debug != nil {
			s.debug.add(debugRecord{ID: "resp_" + uuid.NewString(), At: time.Now(), Path: "/v1/responses", Method: "POST", Status: 200, Level: "info", Gateway: map[string]any{"previous_response_id": body.PreviousResponseID, "tenantHash": tenantHashPrefix(tenant), "session": sessionHashPrefix(sessionID), "tool_ids": toolIDs, "version": newVersion, "parentToolCalls": parentToolCount, "action": "consumed"}})
		}
		if o.PromptCacheKey == "" && priorChainKey != "" {
			o.PromptCacheKey = priorChainKey
		}
		o.Messages = append(messages, o.Messages...)
		if len(o.Tools) == 0 && len(priorTools) > 0 {
			o.Tools = priorTools
		}
	} else if (o.Metadata == nil || !o.Metadata.CopilotTempSession) && o.PromptCacheKey == "" && o.SessionKey == "" && sessionID == "" {
		o.PromptCacheKey = "respchain_" + uuid.NewString()
	}
	if body.Stream {
		success = s.streamResponsesAdapter(w, r, o, firstNonEmpty(body.Model, "m365-copilot"), nil)
		return
	}
	out, raw, status, err := s.runOpenAIAdapter(r, o)
	if status >= 400 {
		writeResponsesError(w, status, "upstream_error", errorMessage(raw, "upstream protocol error"))
		return
	}
	if err != nil {
		writeResponsesError(w, http.StatusBadGateway, "upstream_error", "upstream protocol error: "+err.Error())
		return
	}
	if !responsesOutputHasContent(out) {
		writeResponsesError(w, http.StatusBadGateway, "upstream_error", "ChatHub returned an empty response; no reusable message was created")
		return
	}
	msg, _ := openAIChoice(out)
	outputForUsage := ""
	if msg != nil {
		outputForUsage = fmt.Sprint(msg["content"])
		if calls, ok := msg["tool_calls"].([]any); ok {
			outputForUsage += fmt.Sprint(calls)
		}
	}
	estimate := estimateResponsesUsage(firstNonEmpty(body.Model, "m365-copilot"), o.Messages, o.Tools, o.ToolChoice, outputForUsage)
	out["usage"] = estimate.Values
	out["m365_usage_source"] = estimate.Source

	// Retain the normalized history so a subsequent previous_response_id can
	// validate its function_call_output against the original tool call.
	if _, ok := out["id"].(string); ok {
		publicID := "resp_" + uuid.NewString()
		out["m365_response_id"] = publicID
		stored := append([]oaiMsg(nil), o.Messages...)
		var storedToolCalls []map[string]any
		if msg, _ := openAIChoice(out); msg != nil {
			if calls, ok := msg["tool_calls"].([]any); ok && len(calls) > 0 {
				converted := make([]map[string]any, 0, len(calls))
				for _, call := range calls {
					if m, ok := call.(map[string]any); ok {
						converted = append(converted, m)
					}
				}
				text, _ := msg["content"].(string)
				stored = append(stored, oaiMsg{Role: "assistant", Content: text, ToolCalls: converted})
				storedToolCalls = converted
			} else {
				if text, _ := msg["content"].(string); text != "" {
					stored = append(stored, oaiMsg{Role: "assistant", Content: text})
				}
			}
		}
		toolCallsMap := buildRespToolCallsMap(storedToolCalls)
		s.responseMu.Lock()
		if s.responseMessages == nil {
			s.responseMessages = map[string]map[string]*RespNode{}
		}
		bucket := s.responseMessages[nsKey]
		if bucket == nil {
			bucket = map[string]*RespNode{}
			s.responseMessages[nsKey] = bucket
		}
		for k, h := range bucket {
			if time.Since(h.At) > time.Hour {
				delete(bucket, k)
			}
		}
		if len(bucket) >= maxResponsesPerTenant {
			var oldestKey string
			var oldestAt time.Time
			for k, h := range bucket {
				if oldestKey == "" || h.At.Before(oldestAt) {
					oldestKey, oldestAt = k, h.At
				}
			}
			delete(bucket, oldestKey)
		}
		bucket[publicID] = &RespNode{At: time.Now(), Messages: stored, Tools: append([]chathub.Tool(nil), o.Tools...), ToolCalls: toolCallsMap, Version: 1, Consumed: false, ParentID: body.PreviousResponseID, Tenant: tenant, SessionID: sessionID, ChainKey: o.PromptCacheKey}
		s.responseMu.Unlock()
		log.Printf("[responses-audit] tenantHash=%s session=%s new=%s parent=%s toolCalls=%d version=1", tenantHashPrefix(tenant), sessionHashPrefix(sessionID), publicID, body.PreviousResponseID, len(toolCallsMap))
	}
	out["m365_tools"] = o.Tools
	success = true
	writeResponsesResult(w, firstNonEmpty(body.Model, "m365-copilot"), body.Stream, out)
}

func responsesOutputHasContent(src map[string]any) bool {
	msg, _ := openAIChoice(src)
	if msg == nil {
		return false
	}
	if calls, ok := msg["tool_calls"].([]any); ok && len(calls) > 0 {
		return true
	}
	text, _ := msg["content"].(string)
	return strings.TrimSpace(text) != ""
}

// streamAnthropicAdapter converts the internal OpenAI SSE incrementally into
// Anthropic Messages SSE events (message_start -> content_block_start/delta/stop
// -> message_delta -> message_stop) so /v1/messages clients stream token-by-token
// instead of buffering the entire turn in httptest.ResponseRecorder.
func (s *Server) streamAnthropicAdapter(w http.ResponseWriter, r *http.Request, o oaiReq, model string, startedAt time.Time, chat http.HandlerFunc) {
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("X-Accel-Buffering", "no")
	flusher, _ := w.(http.Flusher)
	aborted := false
	emit := func(name string, v any) {
		if aborted {
			return
		}
		if err := sseWriteFrame(w, flusher, name, v); err != nil {
			aborted = true
		}
	}

	id := "msg_" + uuid.NewString()
	inputEstimate := estimateResponsesUsage(model, o.Messages, o.Tools, o.ToolChoice, "")
	inputTokens := int64(inputEstimate.Values["input_tokens"].(int))

	started := false
	ensureStarted := func() {
		if !started {
			started = true
			emit("message_start", map[string]any{
				"type": "message_start",
				"message": map[string]any{
					"id": id, "type": "message", "role": "assistant", "model": model,
					"content": []any{}, "stop_reason": nil, "stop_sequence": nil,
					"usage": map[string]any{"input_tokens": inputTokens, "output_tokens": 0},
				},
			})
		}
	}

	nextBlockIdx := 0
	openBlockType := "" // "thinking" | "text"
	openBlockIdx := -1
	closeOpenBlock := func() {
		if openBlockType != "" && openBlockIdx >= 0 {
			emit("content_block_stop", map[string]any{"type": "content_block_stop", "index": openBlockIdx})
			openBlockType = ""
			openBlockIdx = -1
		}
	}

	type anthTC struct {
		ID, Name string
		Args     strings.Builder
	}
	calls := map[int]*anthTC{}
	var outText strings.Builder

	failure := s.relayAgentStream(r, o, chat, func(delta chatDelta) {
		if delta.Keepalive {
			if !aborted {
				ensureStarted()
				emit("ping", map[string]any{"type": "ping"})
			}
			return
		}
		if reasoning := delta.Reasoning; reasoning != "" {
			ensureStarted()
			if openBlockType != "thinking" {
				closeOpenBlock()
				openBlockIdx = nextBlockIdx
				nextBlockIdx++
				openBlockType = "thinking"
				emit("content_block_start", map[string]any{
					"type": "content_block_start", "index": openBlockIdx,
					"content_block": map[string]any{"type": "thinking", "thinking": "", "signature": ""},
				})
			}
			emit("content_block_delta", map[string]any{
				"type": "content_block_delta", "index": openBlockIdx,
				"delta": map[string]any{"type": "thinking_delta", "thinking": reasoning},
			})
		}
		if content := delta.Content; content != "" {
			outText.WriteString(content)
			ensureStarted()
			if openBlockType != "text" {
				closeOpenBlock()
				openBlockIdx = nextBlockIdx
				nextBlockIdx++
				openBlockType = "text"
				emit("content_block_start", map[string]any{
					"type": "content_block_start", "index": openBlockIdx,
					"content_block": map[string]any{"type": "text", "text": ""},
				})
			}
			emit("content_block_delta", map[string]any{
				"type": "content_block_delta", "index": openBlockIdx,
				"delta": map[string]any{"type": "text_delta", "text": content},
			})
		}
		for _, tc := range delta.Tools {
			st := calls[tc.Index]
			if st == nil {
				st = &anthTC{}
				calls[tc.Index] = st
			}
			if tc.ID != "" {
				st.ID = tc.ID
			}
			st.Name += tc.Function.Name
			st.Args.WriteString(tc.Function.Arguments)
		}
	})
	if r.Context().Err() != nil || aborted {
		return
	}
	if failure != nil {
		if !started {
			writeAnthropicError(w, failure.Status, "api_error", failure.Message)
		} else {
			emit("error", map[string]any{"type": "error", "error": map[string]any{"type": "api_error", "message": failure.Message, "code": failure.Code}})
		}
		return
	}
	ensureStarted()
	closeOpenBlock()

	stopReason := "end_turn"
	if len(calls) > 0 {
		stopReason = "tool_use"
		keys := make([]int, 0, len(calls))
		for k := range calls {
			keys = append(keys, k)
		}
		sort.Ints(keys)
		for _, k := range keys {
			st := calls[k]
			if st == nil {
				continue
			}
			outText.WriteString(st.Name)
			outText.WriteString(st.Args.String())
			bIdx := nextBlockIdx
			nextBlockIdx++
			callID := st.ID
			if callID == "" {
				callID = "toolu_" + uuid.NewString()
			}
			emit("content_block_start", map[string]any{
				"type": "content_block_start", "index": bIdx,
				"content_block": map[string]any{"type": "tool_use", "id": callID, "name": st.Name, "input": map[string]any{}},
			})
			argsJSON := st.Args.String()
			if strings.TrimSpace(argsJSON) == "" {
				argsJSON = "{}"
			}
			emit("content_block_delta", map[string]any{
				"type": "content_block_delta", "index": bIdx,
				"delta": map[string]any{"type": "input_json_delta", "partial_json": argsJSON},
			})
			emit("content_block_stop", map[string]any{"type": "content_block_stop", "index": bIdx})
		}
	}

	finalEst := estimateResponsesUsage(model, o.Messages, o.Tools, o.ToolChoice, outText.String())
	outputTokens := int64(finalEst.Values["output_tokens"].(int))
	emit("message_delta", map[string]any{
		"type":  "message_delta",
		"delta": map[string]any{"stop_reason": stopReason, "stop_sequence": nil},
		"usage": map[string]any{"output_tokens": outputTokens},
	})
	emit("message_stop", map[string]any{"type": "message_stop"})

}

func (s *Server) anthropicMessages(w http.ResponseWriter, r *http.Request) {
	startedAt := time.Now()
	if r.Method != http.MethodPost {
		writeAnthropicError(w, 405, "invalid_request_error", "method not allowed")
		return
	}
	var body anthropicRequest
	if json.NewDecoder(http.MaxBytesReader(w, r.Body, 10<<20)).Decode(&body) != nil {
		writeAnthropicError(w, 400, "invalid_request_error", "bad json")
		return
	}
	o, err := body.openAI()
	if err != nil {
		writeAnthropicError(w, 400, "invalid_request_error", err.Error())
		return
	}
	setAdapterReasoningHeaders(w, o)
	if body.Stream {
		s.streamAnthropicAdapter(w, r, o, firstNonEmpty(body.Model, "m365-copilot"), startedAt, nil)
		return
	}
	out, raw, status, err := s.runOpenAIAdapter(r, o)
	if status >= 400 {
		writeAnthropicError(w, status, "api_error", errorMessage(raw, "upstream protocol error"))
		return
	}
	if err != nil {
		writeAnthropicError(w, http.StatusBadGateway, "api_error", "upstream protocol error: "+err.Error())
		return
	}

	writeAnthropicResult(w, firstNonEmpty(body.Model, "m365-copilot"), body.Stream, out)
}
