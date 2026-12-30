package web

import (
	"encoding/json"
	"net/http/httptest"
	"strings"
	"testing"

	"m365-copilot2api/internal/chathub"
)

func openCodeTools(t *testing.T) []map[string]any {
	t.Helper()
	var tools []map[string]any
	if err := json.Unmarshal([]byte(`[
      {"type":"function","function":{"name":"read","parameters":{"type":"object","properties":{"filePath":{"type":"string"},"offset":{"type":"integer"},"limit":{"type":"integer"}},"required":["filePath"],"additionalProperties":false}}},
      {"type":"function","function":{"name":"write","parameters":{"type":"object","properties":{"path":{"type":"string"},"content":{"type":"string"}},"required":["path","content"],"additionalProperties":false}}},
      {"type":"function","function":{"name":"edit","parameters":{"type":"object","properties":{"path":{"type":"string"},"oldString":{"type":"string"},"newString":{"type":"string"},"replaceAll":{"type":"boolean"}},"required":["path","oldString","newString"],"additionalProperties":false}}},
      {"type":"function","function":{"name":"patch","parameters":{"type":"object","properties":{"patchText":{"type":"string"}},"required":["patchText"],"additionalProperties":false}}},
      {"type":"function","function":{"name":"shell","parameters":{"type":"object","properties":{"command":{"type":"string"},"description":{"type":"string"},"timeout":{"type":"integer"},"workdir":{"type":"string"},"background":{"type":"boolean"}},"required":["command","description"],"additionalProperties":false}}}
    ]`), &tools); err != nil {
		t.Fatal(err)
	}
	return tools
}

func TestOpenCodeToolSchemas(t *testing.T) {
	tools := openCodeTools(t)
	for _, tc := range []struct{ name, reply, want string }{
		{"read", `CALL_TOOL: read_file({"path":"src/a.go","offset":"2","limit":"10"})`, `{"filePath":"src/a.go","offset":2,"limit":10}`},
		{"write", "```write_file\nfilePath: a.txt\n\n你好\n世界\n```", `{"path":"a.txt","content":"你好\n世界"}`},
		{"edit", `{"name":"edit_file","arguments":{"file_path":"a.txt","old_string":"a\nb","new_string":"中文","replace_all":"false"}}`, `{"path":"a.txt","oldString":"a\nb","newString":"中文","replaceAll":false}`},
		{"edit", "```edit\nfile_path: a.txt\nold_string: old\nnew_string: new\nreplace_all: true\n```", `{"path":"a.txt","oldString":"old","newString":"new","replaceAll":true}`},
		{"patch", `CALL_TOOL: apply_patch({"patch_text":"*** Begin Patch\n*** End Patch"})`, `{"patchText":"*** Begin Patch\n*** End Patch"}`},
		{"patch", "```apply_patch\n*** Begin Patch\n*** End Patch\n```", `{"patchText":"*** Begin Patch\n*** End Patch"}`},
		{"shell", "```bash\n" + `{"cmd":"pwd","cwd":"src","description":"查看路径","timeout":"2500","background":"false","ignored":1}` + "\n```", `{"command":"pwd","workdir":"src","description":"查看路径","timeout":2500,"background":false}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			raw, ok := parseModelToolDecision(tc.reply, tools, "auto")
			valid, rejected := validateDetectedToolCalls(raw, tools, "auto")
			if !ok || len(valid) != 1 || len(rejected) > 0 || valid[0].Name != tc.name || canonicalToolArguments(string(valid[0].Arguments)) != canonicalToolArguments(tc.want) {
				t.Fatalf("got %s rejected=%v want %s", mustJSON(valid), rejected, tc.want)
			}
		})
	}
}

func TestOpenCodeNativeAliases(t *testing.T) {
	tools := openCodeTools(t)
	args := `{"file_path":"a.txt","old_string":"a","new_string":"b"}`
	raw := []detectedToolCall{{Name: "edit_file", Arguments: json.RawMessage(mustJSON(args))}}
	valid, bad := validateDetectedToolCalls(raw, tools, "auto")
	if len(valid) != 1 || valid[0].Name != "edit" || !strings.Contains(string(valid[0].Arguments), "oldString") {
		t.Fatalf("native arguments rejected %v", bad)
	}
	for _, choice := range []any{"none", map[string]any{"function": map[string]any{"name": "read"}}} {
		if calls, _ := validateDetectedToolCalls(raw, tools, choice); len(calls) != 0 {
			t.Fatalf("ignored choice %v", choice)
		}
	}
	if calls, _ := validateDetectedToolCalls([]detectedToolCall{{Name: "shell", Arguments: json.RawMessage(`{"patchText":"text"}`)}}, tools, "auto"); len(calls) != 0 {
		t.Fatal("patch became a command")
	}
}

func TestOpenCodeUTF8Stream(t *testing.T) {
	var calls []detectedToolCall
	for _, s := range []string{strings.Repeat("文", 420), strings.Repeat("🙃中文\n", 850), strings.Repeat("a", 1200)} {
		args, _ := json.Marshal(map[string]string{"path": "a.txt", "content": s})
		calls = append(calls, detectedToolCall{ID: callID("write", string(args), len(calls)), Name: "write", Arguments: args})
	}
	w := httptest.NewRecorder()
	if err := writeToolResponse(w, "test", "copilot-auto", true, true, calls, chathub.Result{}); err != nil {
		t.Fatal(err)
	}
	joined := make([]string, len(calls))
	finish, done := 0, 0
	for _, line := range strings.Split(w.Body.String(), "\n") {
		if line == "data: [DONE]" {
			done++
		}
		if !strings.HasPrefix(line, "data: {") {
			continue
		}
		var data struct {
			Choices []struct {
				Finish string `json:"finish_reason"`
				Delta  struct {
					Calls []struct {
						Index    int
						Function struct{ Arguments string }
					} `json:"tool_calls"`
				}
			}
		}
		if err := json.Unmarshal([]byte(line[6:]), &data); err != nil {
			t.Fatal(err)
		}
		for _, c := range data.Choices {
			if c.Finish == "tool_calls" {
				finish++
			}
			for _, d := range c.Delta.Calls {
				joined[d.Index] += d.Function.Arguments
			}
		}
	}
	for i, c := range calls {
		if joined[i] != string(c.Arguments) {
			t.Errorf("call %d corrupted %d -> %d bytes", i, len(c.Arguments), len(joined[i]))
		}
	}
	if finish != 1 || done != 1 {
		t.Fatalf("finish=%d done=%d", finish, done)
	}
}

func TestOpenCodePlanningRetry(t *testing.T) {
	tools := openCodeTools(t)
	const read = `CALL_TOOL: read({"path":"a.txt"})`
	for _, tc := range []struct {
		user, answer, choice, plan string
		retries, calls             int
	}{
		{"请直接修改 a.txt", "我会先修改文件，然后验证。", "auto", read, 1, 1},
		{"Update the file a.txt", "Done.", "auto", "NO_TOOL_NEEDED", 1, 0},
		{"新建文件 a.txt", "我会处理。", "auto", `CALL_TOOL: unknown({})`, 1, 0},
		{"修改文件", "```tool_call\n" + `{"name":"read","arguments":{"path":"a.txt"}}` + "\n```", "auto", read, 0, 1},
		{"修改文件", "需要修改哪个文件？", "auto", read, 0, 0},
		{"修改文件", read, "none", read, 0, 0},
		{"如何修改文件？", "说明", "auto", read, 0, 0},
		{"只看这个项目，不要修改文件", "说明", "auto", read, 0, 0},
		{"Explain this code\n```\nedit a.txt\n```", "说明", "auto", read, 0, 0},
		{"你好", "您好", "auto", read, 0, 0},
		{"读取文件", "请稍候", "required", read, 1, 1},
	} {
		t.Run(tc.user, func(t *testing.T) {
			active := activeMessages([]oaiMsg{{Role: "user", Content: "修改代码"}, {Role: "assistant", Content: "ok"}, {Role: "user", Content: tc.user}, {Role: "user", Content: "<system-reminder>修改代码</system-reminder>"}})
			ledger := buildAgentLedger(active)
			turn := inspectFileEdit(active, ledger, tools, tc.choice)
			count := 0
			calls, _, bad := resolveToolDecision(tc.answer, nil, chathub.Result{}, tools, tc.choice, turn, ledger, func() (chathub.Result, error) { count++; return chathub.Result{Text: tc.plan}, nil })
			if count != tc.retries || len(calls) != tc.calls || bad {
				t.Fatalf("retry=%d calls=%v invalid=%v", count, calls, bad)
			}
		})
	}
}

func TestOpenCodeFileEvidence(t *testing.T) {
	tools := openCodeTools(t)
	for _, tc := range []struct {
		name, args, result string
		confirmed, retry   bool
	}{
		{"read", `{"filePath":"a.txt"}`, "edited successfully", false, true},
		{"read", `{"filePath":"a.txt"}`, "User rejected the action", false, false},
		{"write", `{"path":"a.txt"}`, "Wrote file successfully.", true, false},
		{"write", `{"path":"b.txt"}`, "Wrote file successfully.", false, false},
		{"edit", `{"path":"a.txt"}`, "Edit applied successfully.", true, false},
		{"edit", `{"path":"a.txt"}`, "User denied permission", false, false},
		{"edit", `{"path":"a.txt"}`, `{"success":false,"message":"not updated"}`, false, false},
		{"apply_patch", `{"input":"*** Update File: a.txt"}`, "Success. Updated the following files:\nM a.txt", true, false},
		{"patch", `{"patchText":"*** Update File: a.txt"}`, "[tool_error] Patch was not applied", false, false},
		{"shell", `{"command":"ls"}`, "success", false, true},
		{"shell", `{"command":"touch a.txt"}`, "exit code 1", false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			active := activeMessages([]oaiMsg{
				{Role: "user", Content: "修改 a.txt"},
				{Role: "assistant", ToolCalls: []map[string]any{{"id": "old", "function": map[string]any{"name": "write", "arguments": `{"path":"a.txt"}`}}}},
				{Role: "tool", ToolCallID: "old", Content: "success"},
				{Role: "user", Content: "再次修改 a.txt"},
				{Role: "assistant", ToolCalls: []map[string]any{{"id": "new", "function": map[string]any{"name": tc.name, "arguments": tc.args}}}},
				{Role: "tool", ToolCallID: "new", Content: tc.result},
			})
			turn := inspectFileEdit(active, buildAgentLedger(active), tools, "auto")
			for _, text := range []string{"已修改完成。", "我修改了 a.txt。", "I updated a.txt."} {
				if (turn.checkedAnswer(text) == text) != tc.confirmed || turn.shouldReplan(text, 0, "auto") != tc.retry {
					t.Fatalf("unexpected %+v result %s", turn, tc.result)
				}
			}
			if text := "权限不足，未能修改文件。"; turn.checkedAnswer(text) != text {
				t.Fatal("lost failure detail")
			}
		})
	}
}

func TestOpenCodePlannerRespectsHistoryAndChoice(t *testing.T) {
	tools := openCodeTools(t)
	active := []oaiMsg{{Role: "user", Content: "修改 a.txt"}}
	ledger := agentLedger{Completed: []toolEvidence{{Name: "read", Arguments: `{"filePath":"a.txt"}`, Result: "hello"}}}
	for _, tc := range []struct {
		tools       []map[string]any
		choice      any
		wantRetries int
		wantInvalid bool
	}{
		{tools[:1], "auto", 0, false},
		{tools, "auto", 1, false},
		{tools, map[string]any{"function": map[string]any{"name": "write"}}, 1, true},
	} {
		retries := 0
		turn := inspectFileEdit(active, ledger, tc.tools, tc.choice)
		calls, _, invalid := resolveToolDecision("我会先查看文件。", nil, chathub.Result{}, tc.tools, tc.choice, turn, ledger, func() (chathub.Result, error) {
			retries++
			return chathub.Result{Text: `CALL_TOOL: read({"path":"a.txt"})`}, nil
		})
		if retries != tc.wantRetries || invalid != tc.wantInvalid || len(calls) != 0 {
			t.Fatalf("retries=%d invalid=%v calls=%v", retries, invalid, calls)
		}
	}
}
