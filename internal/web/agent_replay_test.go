package web

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	"m365-copilot2api/internal/chathub"
)

// Sanitized replay fixture: no upstream credentials, network or filesystem
// writes. Exercise model parsing -> dispatch -> client output -> final answer.
func TestAgentReplayCodexCreateFile(t *testing.T) {
	var f struct {
		Task, Upstream, ToolResult, Final string
		Tool                              map[string]any
	}
	b, err := os.ReadFile("testdata/agent_replay.json")
	if err != nil {
		t.Fatal(err)
	}
	var raw map[string]json.RawMessage
	if err = json.Unmarshal(b, &raw); err != nil {
		t.Fatal(err)
	}
	if err = json.Unmarshal(b, &f); err != nil {
		t.Fatal(err)
	}
	_ = json.Unmarshal(raw["tool_result"], &f.ToolResult)
	req := responsesRequest{Input: f.Task, Tools: []map[string]any{f.Tool}}
	o, err := req.openAI()
	if err != nil {
		t.Fatal(err)
	}
	var tools []map[string]any
	if err = json.Unmarshal([]byte(mustJSON(o.Tools)), &tools); err != nil {
		t.Fatal(err)
	}
	decision := parseAgentAnswer(f.Upstream, tools, "auto")
	if decision.Malformed || len(decision.Calls) != 1 || strings.Contains(decision.Text, "exec_command") {
		t.Fatalf("unexpected decision %+v", decision)
	}
	c := decision.Calls[0]
	w := newDirectAgentWriter(context.Background(), func(d chatDelta) {})
	if err := writeToolStream(newSSEWriter(w, w), "chat", "m", true, true, decision.Calls, chathub.Result{}); err != nil {
		t.Fatal(err)
	}
	if failure := w.streamFailure(); failure != nil || len(w.raw) != 0 {
		t.Fatalf("typed stream failed: %+v raw=%q", failure, w.raw)
	}
	o.Messages = append(o.Messages, oaiMsg{Role: "assistant", ToolCalls: detectedCallsToOAIMap(decision.Calls)}, oaiMsg{Role: "tool", ToolCallID: c.ID, Content: f.ToolResult})
	l := buildAgentLedger(activeMessages(o.Messages))
	if len(l.Completed) != 1 || len(l.Pending) > 0 || l.Completed[0].Status != toolResultSucceeded {
		t.Fatalf("ledger %+v", l)
	}
	turn := inspectFileEdit(activeMessages(o.Messages), l, tools, "auto")
	calls, _, bad := resolveToolDecision(f.Final, nil, chathub.Result{}, tools, "auto", turn, l, func() (chathub.Result, error) {
		t.Fatal("completed turn requested another planner")
		return chathub.Result{}, nil
	})
	if len(calls) != 0 || bad || turn.checkedAnswer(f.Final) != f.Final {
		t.Fatalf("unexpected final turn: %+v", turn)
	}
}
func TestAgentAnswerExamplesAndAtomicBatch(t *testing.T) {
	tools := testTools()
	payload := `{"name":"get_weather","arguments":{"city":"Beijing"}}`
	for _, sample := range []string{
		"Example: " + payload,
		"```json\n" + payload + "\n```",
		"Do not run this:\nCALL_TOOL: get_weather({\"city\":\"Beijing\"})",
		"<tool_call>" + payload + "</tool_call>",
		"````reply\nExample:\n```tool_call\n" + payload + "\n```\n````",
		"~~~text\n```tool_call\n" + payload + "\n```\n~~~",
		"    ```tool_call\n    " + payload + "\n    ```",
	} {
		got := parseAgentAnswer(sample, tools, "auto")
		if got.Malformed || len(got.Calls) > 0 {
			t.Fatalf("executed example: %q", sample)
		}
	}
	for _, bad := range []string{
		"```tool_call\n" + payload,
		"```tool_call\n" + payload + "\n```\n```tool_call\ninvalid\n```",
		"```tool_call\n[" + payload + ",{\"name\":\"unknown\",\"arguments\":{}}]\n```",
	} {
		if got := parseAgentAnswer(bad, tools, "auto"); !got.Malformed || len(got.Calls) != 0 {
			t.Fatalf("accepted partial batch: %+v", got)
		}
	}
}
func TestAgentToolResultReceiptAndExplicitStatus(t *testing.T) {
	for _, tc := range []struct {
		result any
		status toolResultStatus
	}{
		{"", toolResultUnknown},
		{map[string]any{"ok": true, "exit_code": 2}, toolResultFailed},
		{"Process exited with code 0\nOutput: no exception occurred", toolResultSucceeded},
		{"Script completed\nOutput:\n{\"exit_code\":2,\"output\":\"compiler output\"}", toolResultFailed},
		{"Found exception handling code", toolResultUnknown},
	} {
		o := []oaiMsg{{Role: "assistant", ToolCalls: []map[string]any{{"id": "c", "function": map[string]any{"name": "exec", "arguments": "{}"}}}}, {Role: "tool", ToolCallID: "c", Content: tc.result}}
		l := buildAgentLedger(o)
		if len(l.Completed) != 1 || len(l.Pending) != 0 || l.Completed[0].Status != tc.status || l.CanContinue(32) != nil {
			t.Fatalf("result=%q ledger=%+v", tc.result, l)
		}
	}
}
func TestAgentNamespaceAndReasoningItems(t *testing.T) {
	var r responsesRequest
	err := json.Unmarshal([]byte(`{"model":"m","tools":[{"type":"namespace","name":"a","tools":[{"type":"function","name":"read"}]},{"type":"namespace","name":"b","tools":[{"type":"function","name":"read"}]}],"input":[{"role":"user","content":"read"},{"type":"reasoning","summary":[]},{"type":"function_call","namespace":"b","name":"read","arguments":"{}","call_id":"c"},{"type":"function_call_output","call_id":"c","output":""}]}`), &r)
	if err != nil {
		t.Fatal(err)
	}
	o, err := r.openAI()
	if err != nil {
		t.Fatal(err)
	}
	if len(o.Tools) != 2 || len(o.Messages) != 3 || buildAgentLedger(o.Messages).Completed[0].Name != "b.read" {
		t.Fatalf("namespace/history lost: %+v", o)
	}
	item := map[string]any{"name": "b.read"}
	applyResponseToolNamespace(item, o.Tools, "b.read")
	if item["name"] != "read" || item["namespace"] != "b" {
		t.Fatal(item)
	}
}
func TestAgentSessionAndContinuationRetry(t *testing.T) {
	for _, alias := range []string{"", "pck:shared"} {
		if !shouldIsolateAgentSession(false, true, alias, "") {
			t.Fatal("unsafe implicit agent reuse")
		}
	}
	if shouldIsolateAgentSession(false, true, "metasid:session", "") {
		t.Fatal("explicit session lost")
	}
	s := &Server{responseMessages: map[string]map[string]*RespNode{}}
	ns := responseNamespace("anonymous", "", "")
	prior := &RespNode{At: time.Now(), Messages: []oaiMsg{{Role: "user", Content: "hello"}}, Version: 1}
	s.responseMessages[ns] = map[string]*RespNode{"resp_1": prior}
	// The uninitialized gateway deliberately fails after acquiring the parent.
	for i := 0; i < 2; i++ {
		req := httptest.NewRequest("POST", "/v1/responses", strings.NewReader(`{"model":"m","input":"continue","previous_response_id":"resp_1"}`))
		w := httptest.NewRecorder()
		s.responses(w, req)
		if prior.Consumed || w.Code == 409 {
			t.Fatalf("failed request permanently consumed parent: %s", w.Body.String())
		}
	}
}
func TestAgentTraceRedactionAndBound(t *testing.T) {
	tr := &agentTrace{Capture: true, Remaining: 100}
	ctx := context.WithValue(context.Background(), traceContextKey{}, tr)
	traceAgentContent(ctx, "sample", map[string]any{"access_token": "sensitive", "name": "safe"})
	traceAgentContent(ctx, "oversized", strings.Repeat("a", 200))
	b := mustJSON(tr.snapshot())
	if strings.Contains(b, "sensitive") || !strings.Contains(b, "[redacted]") || !strings.Contains(b, "truncated") {
		t.Fatal(b)
	}
}
func TestAgentResponsesLifecycle(t *testing.T) {
	s := &Server{}
	o := oaiReq{Messages: []oaiMsg{{Role: "user", Content: "read"}}}
	w := httptest.NewRecorder()
	r := httptest.NewRequest("POST", "/v1/responses", nil)
	// Replay in-memory stream without network or a live account.
	chat := func(w http.ResponseWriter, r *http.Request) {
		sw := newSSEWriter(w, nil)
		_ = sw.agent("id", "m", 0, agentEvent{Role: true, Content: "checking"})
		_ = writeToolStream(sw, "id", "m", false, false, []detectedToolCall{{ID: "c", Name: "read", Arguments: json.RawMessage(`{"path":"x"}`)}}, chathub.Result{})
	}
	if !s.streamResponsesAdapter(w, r, o, "m", chat) {
		t.Fatal(w.Body.String())
	}
	seq := 0
	events := map[string]bool{}
	for _, line := range strings.Split(w.Body.String(), "\n") {
		if !strings.HasPrefix(line, "data: ") {
			continue
		}
		var v map[string]any
		if json.Unmarshal([]byte(line[6:]), &v) != nil {
			t.Fatal(line)
		}
		if v["sequence_number"] != float64(seq) {
			t.Fatalf("sequence %d: %s", seq, line)
		}
		seq++
		events[v["type"].(string)] = true
	}
	for _, e := range []string{"response.created", "response.in_progress", "response.content_part.added", "response.output_text.delta", "response.output_text.done", "response.content_part.done", "response.function_call_arguments.done", "response.completed"} {
		if !events[e] {
			t.Fatal("missing", e)
		}
	}
}

func TestAgentNonStreamDirectResult(t *testing.T) {
	call := detectedToolCall{ID: "call_test", Name: "read", Arguments: json.RawMessage(`{"path":"x"}`)}
	w := newDirectAgentWriter(context.Background(), nil)
	if err := writeToolResponseWithText(w, "id", "m", false, false, []detectedToolCall{call}, chathub.Result{}, "checking"); err != nil {
		t.Fatal(err)
	}
	if len(w.raw) != 0 || !responsesOutputHasContent(w.result) {
		t.Fatal("structured result lost")
	}
	for _, protocol := range []string{"responses", "anthropic"} {
		out := httptest.NewRecorder()
		if protocol == "responses" {
			w.result["m365_response_id"] = "resp_test"
			writeResponsesResult(out, "m", false, w.result)
		} else {
			writeAnthropicResult(out, "m", false, w.result)
		}
		if !strings.Contains(out.Body.String(), "call_test") || !strings.Contains(out.Body.String(), "checking") {
			t.Fatalf("%s dropped direct result: %s", protocol, out.Body.String())
		}
	}
}

func TestAgentIsolationDelimiterCollision(t *testing.T) {
	if responseNamespace("tenant", "a\x00b", "c") == responseNamespace("tenant", "a", "b\x00c") ||
		explicitUserKey("tenant", "a\x00b", "c") == explicitUserKey("tenant", "a", "b\x00c") {
		t.Fatal("ambiguous session key")
	}
	r := httptest.NewRequest("POST", "/v1/responses", nil)
	r.Header.Set("Authorization", "Bearer test")
	if scopedSessionKeyWithUser(r, "a:b", "c") == scopedSessionKeyWithUser(r, "a", "b:c") {
		t.Fatal("ambiguous scoped session key")
	}
}

func TestAgentNamespaceAllowedTools(t *testing.T) {
	var r responsesRequest
	err := json.Unmarshal([]byte(`{"input":"read","tools":[{"type":"namespace","name":"a","tools":[{"type":"function","name":"read"}]},{"type":"namespace","name":"b","tools":[{"type":"function","name":"read"}]}],"tool_choice":{"type":"allowed_tools","mode":"required","tools":[{"type":"function","namespace":"b","name":"read"}]}}`), &r)
	if err != nil {
		t.Fatal(err)
	}
	o, err := r.openAI()
	if err != nil || !toolChoiceAllows(o.ToolChoice, "b.read") || toolChoiceAllows(o.ToolChoice, "a.read") {
		t.Fatalf("choice not isolated: %+v %v", o.ToolChoice, err)
	}
}

func TestAgentHeartbeatDoesNotBecomeOutput(t *testing.T) {
	pings := 0
	w := newDirectAgentWriter(context.Background(), func(d chatDelta) {
		if d.Keepalive {
			pings++
		}
	})
	sw := newSSEWriter(w, w)
	if err := sw.raw(": keepalive\n\n"); err != nil {
		t.Fatal(err)
	}
	if pings != 1 || len(w.raw) != 0 || w.hasOutput {
		t.Fatal("heartbeat was not forwarded as a control event")
	}
	if failure := w.streamFailure(); failure == nil {
		t.Fatal("heartbeat-only stream was treated as completed")
	}
}
