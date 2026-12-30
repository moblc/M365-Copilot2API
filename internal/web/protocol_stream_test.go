package web

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"m365-copilot2api/internal/chathub"
)

func TestAdapterParallelToolChoice(t *testing.T) {
	for _, tc := range []struct {
		responses, messages string
		want                string
	}{
		{`{"input":"read"}`, `{}`, "default"},
		{`{"input":"read","parallel_tool_calls":false}`, `{"tool_choice":{"type":"auto","disable_parallel_tool_use":true}}`, "false"},
		{`{"input":"read","parallel_tool_calls":true}`, `{"tool_choice":{"type":"any","disable_parallel_tool_use":false}}`, "true"},
	} {
		var resp responsesRequest
		var msg anthropicRequest
		if err := json.Unmarshal([]byte(tc.responses), &resp); err != nil {
			t.Fatal(err)
		}
		if err := json.Unmarshal([]byte(tc.messages), &msg); err != nil {
			t.Fatal(err)
		}
		for _, convert := range []func() (oaiReq, error){resp.openAI, msg.openAI} {
			o, err := convert()
			if err != nil {
				t.Fatal(err)
			}
			// The adapters marshal once more before Chat Completions reads the flag.
			var actual oaiReq
			if err := json.Unmarshal([]byte(mustJSON(o)), &actual); err != nil {
				t.Fatal(err)
			}
			got := "default"
			if actual.ParallelToolCalls != nil {
				got = fmt.Sprint(*actual.ParallelToolCalls)
			}
			if got != tc.want {
				t.Fatalf("parallel=%s want %s", got, tc.want)
			}
		}
	}
}

func TestCustomExecEditPlanningAndEvidence(t *testing.T) {
	req := responsesRequest{Input: "请修改 a.txt", Tools: []map[string]any{{"type": "custom", "name": "exec"}}}
	o, err := req.openAI()
	if err != nil {
		t.Fatal(err)
	}
	var tools []map[string]any
	if err := json.Unmarshal([]byte(mustJSON(o.Tools)), &tools); err != nil {
		t.Fatal(err)
	}
	active := activeMessages(o.Messages)
	turn := inspectFileEdit(active, agentLedger{}, tools, "auto")
	if !turn.shouldReplan("我将修改文件。", 0, "auto") {
		t.Fatal("custom exec missing from planning")
	}
	if turn.shouldReplan("我将修改文件。", 0, "none") {
		t.Fatal("tool_choice=none ignored")
	}
	for _, tc := range []struct {
		result   string
		verified bool
	}{
		{"Wrote a.txt successfully", true},
		{"Permission denied", false},
		{"exit code 0", false},
	} {
		input := []any{map[string]any{"role": "user", "content": "修改 a.txt"},
			map[string]any{"type": "custom_tool_call", "call_id": "e", "name": "exec", "input": "touch a.txt"},
			map[string]any{"type": "custom_tool_call_output", "call_id": "e", "output": tc.result}}
		req.Input = input
		o, err := req.openAI()
		if err != nil {
			t.Fatal(err)
		}
		active := activeMessages(o.Messages)
		turn := inspectFileEdit(active, buildAgentLedger(active), tools, "auto")
		if !turn.attempted || turn.verified != tc.verified || turn.shouldReplan("已修改文件", 0, "auto") {
			t.Fatalf("result=%q turn=%+v", tc.result, turn)
		}
	}
}

func TestAdapterStreamFailure(t *testing.T) {
	const partial = "data: " + `{"choices":[{"delta":{"content":"part"}}]}` + "\n\n"
	const failed = "data: " + `{"error":{"code":"rate_limit_error","message":"try later"}}` + "\n\ndata: [DONE]\n\n"
	for _, tc := range []struct{ name, tail, code string }{
		{"in-band", failed, "rate_limit_error"},
		{"truncated", "", "incomplete_stream"},
		{"malformed", "data: {oops}\n\ndata: [DONE]\n\n", "invalid_stream"},
	} {
		for _, path := range []string{"/v1/responses", "/v1/messages"} {
			t.Run(tc.name+path, func(t *testing.T) {
				s := &Server{responseMessages: map[string]map[string]*RespNode{}}
				w := httptest.NewRecorder()
				r := httptest.NewRequest("POST", path, nil)
				chat := func(w http.ResponseWriter, r *http.Request) { fmt.Fprint(w, partial, tc.tail) }
				want := "event: response.failed"
				if path == "/v1/responses" {
					s.streamResponsesAdapter(w, r, oaiReq{}, "m", chat)
				} else {
					want = "event: error"
					s.streamAnthropicAdapter(w, r, oaiReq{}, "m", time.Now(), chat)
				}
				body := w.Body.String()
				if !strings.Contains(body, "part") || strings.Count(body, want) != 1 || !strings.Contains(body, tc.code) || strings.Contains(body, "response.completed") || strings.Contains(body, "message_stop") || len(s.responseMessages) > 0 {
					t.Fatalf("unexpected terminal state: %s", body)
				}
			})
		}
	}
}

func TestAdapterHTTPErrorBeforeFirstDelta(t *testing.T) {
	w := httptest.NewRecorder()
	r := httptest.NewRequest("POST", "/v1/messages", nil)
	chat := func(w http.ResponseWriter, r *http.Request) {
		writeOpenAIError(w, http.StatusTooManyRequests, "rate_limit_error", "try later")
	}
	new(Server).streamAnthropicAdapter(w, r, oaiReq{}, "m", time.Now(), chat)
	if w.Code != 429 || !strings.Contains(w.Body.String(), "try later") || strings.Contains(w.Body.String(), "message_start") {
		t.Fatalf("status=%d body=%s", w.Code, w.Body.String())
	}
}

func TestResponsesStreamMixedOutputAndContinuation(t *testing.T) {
	s := &Server{responseMessages: map[string]map[string]*RespNode{}}
	w := httptest.NewRecorder()
	r := httptest.NewRequest("POST", "/v1/responses", nil)
	args := mustJSON(map[string]string{"path": strings.Repeat("中文", 200) + ".txt"})
	chat := func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, "data: "+`{"choices":[{"delta":{"content":"先查看。"}}]}`+"\n\n")
		calls := []detectedToolCall{
			{ID: "r1", Name: "read", Arguments: json.RawMessage(args)},
			{ID: "e1", Name: "exec", Type: "custom", Arguments: json.RawMessage(`{"input":"pwd"}`)},
		}
		_ = writeToolResponse(w, "chat", "m", true, true, calls, chathub.Result{})
	}
	o := oaiReq{Messages: []oaiMsg{{Role: "user", Content: "查看文件"}}}
	s.streamResponsesAdapter(w, r, o, "m", chat)
	var added, done []string
	var output []map[string]any
	var id, joined string
	for _, line := range strings.Split(w.Body.String(), "\n") {
		if !strings.HasPrefix(line, "data: ") {
			continue
		}
		var e struct {
			Type, Delta string
			Index       int `json:"output_index"`
			Item        struct{ ID, Type string }
			Response    struct {
				ID     string
				Output []map[string]any
			}
		}
		if err := json.Unmarshal([]byte(line[6:]), &e); err != nil {
			t.Fatal(err)
		}
		switch e.Type {
		case "response.output_item.added":
			if e.Index != len(added) {
				t.Fatalf("duplicate or skipped output_index %d", e.Index)
			}
			added = append(added, e.Item.ID)
		case "response.output_item.done":
			if e.Index != len(done) {
				t.Fatalf("wrong completed index %d", e.Index)
			}
			done = append(done, e.Item.ID)
		case "response.function_call_arguments.delta":
			if e.Index != 1 {
				t.Fatalf("wrong read index %d", e.Index)
			}
			joined += e.Delta
		case "response.custom_tool_call_input.delta":
			if e.Index != 2 || e.Delta != "pwd" {
				t.Fatalf("wrong custom input: %s", line)
			}
		case "response.completed":
			id, output = e.Response.ID, e.Response.Output
		}
	}
	if len(added) != 3 || len(done) != 3 || len(output) != 3 || joined != args {
		t.Fatal("missing message, calls or argument fragments")
	}
	for i, kind := range []string{"message", "function_call", "custom_tool_call"} {
		if added[i] != done[i] || output[i]["id"] != added[i] || output[i]["type"] != kind {
			t.Fatalf("inconsistent item %d: %#v", i, output[i])
		}
	}
	if !strings.Contains(mustJSON(output[0]), "先查看。") || output[1]["arguments"] != args || output[2]["input"] != "pwd" {
		t.Fatal("completed items lost content")
	}
	node := s.responseMessages[responseNamespace("anonymous", "", "")][id]
	if node == nil || len(node.ToolCalls) != 2 || node.Messages[1].Content != "先查看。" {
		t.Fatal("mixed response was not persisted correctly")
	}
	next := append(node.Messages, oaiMsg{Role: "tool", ToolCallID: "r1", Content: "data"}, oaiMsg{Role: "tool", ToolCallID: "e1", Content: "project"})
	if err := validateToolConversation(next); err != nil {
		t.Fatal(err)
	}
}
