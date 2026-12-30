package web

import (
	"fmt"
	"strings"
	"testing"
)

func TestResponsesToOpenAI(t *testing.T) {
	r := responsesRequest{Model: "m", Input: "what time", Tools: []map[string]any{{"type": "function", "name": "clock", "parameters": map[string]any{"type": "object"}}}}
	o, err := r.openAI()
	if err != nil || len(o.Messages) != 1 || len(o.Tools) != 1 {
		t.Fatalf("%+v %v", o, err)
	}
}

func TestResponsesCustomExecToOpenAI(t *testing.T) {
	r := responsesRequest{Model: "m", Input: "inspect", Tools: []map[string]any{{"type": "custom", "name": "exec", "description": "run a command", "format": map[string]any{"type": "grammar"}}}}
	o, err := r.openAI()
	if err != nil || len(o.Tools) != 1 || o.Tools[0].Type != "custom" {
		t.Fatalf("tools=%+v err=%v", o.Tools, err)
	}
	if string(o.Tools[0].Function) == "" || !containsJSON(o.Tools[0].Function, "input") {
		t.Fatalf("custom exec did not receive an input schema: %s", o.Tools[0].Function)
	}
}

func TestResponsesCustomExecPreservesOtherTools(t *testing.T) {
	r := responsesRequest{Input: "edit the project", Tools: []map[string]any{
		{"type": "custom", "name": "exec", "description": "local execution"},
		{"type": "function", "name": "edit", "description": "edit a file"},
		{"type": "custom", "name": "apply_patch"},
	}}
	o, err := r.openAI()
	if err != nil {
		t.Fatal(err)
	}
	if len(o.Tools) != 3 || o.Tools[0].Type != "custom" || o.Tools[1].Type != "function" || !containsJSON(o.Tools[1].Function, "edit") || o.Tools[2].Type != "custom" || !containsJSON(o.Tools[2].Function, "apply_patch") {
		t.Fatalf("tool list changed: %#v", o.Tools)
	}
	if strings.Contains(fmt.Sprint(o.Messages[0].Content), "only permitted execution tool") {
		t.Fatal("exec excluded other tools in the system prompt")
	}
}

func TestResponsesInstructionsAndCustomExecPolicyAreSystemMessages(t *testing.T) {
	r := responsesRequest{
		Instructions: "Use the repository selected by the caller.",
		Input:        "inspect the repository",
		Tools:        []map[string]any{{"type": "custom", "name": "exec", "description": "run a command"}},
	}
	o, err := r.openAI()
	if err != nil {
		t.Fatal(err)
	}
	if len(o.Messages) != 3 {
		t.Fatalf("messages=%#v", o.Messages)
	}
	if o.Messages[0].Role != "system" || o.Messages[0].Content != customExecWorkspaceInstruction {
		t.Fatalf("missing custom exec policy: %#v", o.Messages[0])
	}
	if o.Messages[1].Role != "system" || o.Messages[1].Content != r.Instructions {
		t.Fatalf("instructions not preserved: %#v", o.Messages[1])
	}
	if o.Messages[2].Role != "user" || o.Messages[2].Content != r.Input {
		t.Fatalf("input ordering changed: %#v", o.Messages[2])
	}
}

func TestResponsesCustomToolOutputToOpenAI(t *testing.T) {
	r := responsesRequest{Input: []any{
		map[string]any{"type": "custom_tool_call", "call_id": "call_exec", "name": "exec", "input": "uname -s"},
		map[string]any{"type": "custom_tool_call_output", "call_id": "call_exec", "output": "Linux"},
	}}
	o, err := r.openAI()
	if err != nil || len(o.Messages) != 2 || o.Messages[0].Role != "assistant" || o.Messages[0].ToolCalls[0]["type"] != "custom" || o.Messages[1].Role != "tool" || o.Messages[1].ToolCallID != "call_exec" {
		t.Fatalf("messages=%+v err=%v", o.Messages, err)
	}
	if err := validateToolConversation(o.Messages); err != nil {
		t.Fatalf("custom tool continuation rejected: %v", err)
	}
}

func TestAnthropicToOpenAI(t *testing.T) {
	r := anthropicRequest{Model: "m", System: any("be concise"), Messages: []anthropicMessage{{Role: "user", Content: any("weather")}}, Tools: []anthropicTool{{Name: "weather", InputSchema: map[string]any{"type": "object"}}}}
	o, err := r.openAI()
	if err != nil || len(o.Messages) != 2 || len(o.Tools) != 1 {
		t.Fatalf("%+v %v", o, err)
	}
}

func TestAnthropicToolResult(t *testing.T) {
	r := anthropicRequest{Messages: []anthropicMessage{{Role: "assistant", Content: []any{map[string]any{"type": "tool_use", "id": "x", "name": "f", "input": map[string]any{}}}}, {Role: "user", Content: []any{map[string]any{"type": "tool_result", "tool_use_id": "x", "content": "ok"}}}}}
	o, err := r.openAI()
	if err != nil || len(o.Messages) != 2 || o.Messages[1].ToolCallID != "x" {
		t.Fatalf("%+v %v", o, err)
	}
}

func TestResponsesRequestMetadataAndNewConversation(t *testing.T) {
	r := responsesRequest{Model: "gpt-5.5", Input: "hi", NewConversation: true}
	o, err := r.openAI()
	if err != nil || o.Metadata == nil || !o.Metadata.CopilotTempSession {
		t.Fatalf("new_conversation not mapped to temp session: %#v err=%v", o.Metadata, err)
	}
	r2 := responsesRequest{Model: "gpt-5.5", Input: "hi", Metadata: &oaiMetadata{CopilotTempSession: true}}
	o2, err := r2.openAI()
	if err != nil || o2.Metadata == nil || !o2.Metadata.CopilotTempSession {
		t.Fatalf("metadata not forwarded: %#v err=%v", o2.Metadata, err)
	}
	if r.Metadata != nil {
		t.Fatal("source request metadata must not be mutated")
	}
}

func TestIsKnownPublicModel(t *testing.T) {
	if !isKnownPublicModel("gpt-5.5") || !isKnownPublicModel("flux-3") || !isKnownPublicModel("claude") {
		t.Fatal("known model reported unknown")
	}
	if isKnownPublicModel("grok-4.6") {
		t.Fatal("unknown model reported known")
	}
}

func TestResponsesCoalescesParallelToolCallsAndMatchesStoredPrefix(t *testing.T) {
	// Turn 1 stored history in sessionResolver when assistant emitted intro prose + 2 parallel calls.
	storedTurn1 := []oaiMsg{
		{Role: "user", Content: "read both files"},
		{
			Role:    "assistant",
			Content: "Reading both files now.\n",
			ToolCalls: []map[string]any{
				{"id": "call_1", "type": "function", "function": map[string]any{"name": "read_file", "arguments": `{"path":"a.go"}`}},
				{"id": "call_2", "type": "function", "function": map[string]any{"name": "read_file", "arguments": `{"path":"b.go"}`}},
			},
		},
	}

	// Turn 2 incoming stateless /v1/responses history from Codex CLI.
	r := responsesRequest{
		Model:          "gpt-5.4",
		PromptCacheKey: "codex-session-parallel",
		Input: []any{
			map[string]any{"role": "user", "content": "read both files"},
			map[string]any{"role": "assistant", "content": []any{map[string]any{"type": "output_text", "text": "Reading both files now.\n"}}},
			map[string]any{"type": "function_call", "call_id": "call_1", "name": "read_file", "arguments": `{"path":"a.go"}`},
			map[string]any{"type": "function_call", "call_id": "call_2", "name": "read_file", "arguments": `{"path":"b.go"}`},
			map[string]any{"type": "function_call_output", "call_id": "call_1", "output": "package a"},
			map[string]any{"type": "function_call_output", "call_id": "call_2", "output": "package b"},
		},
	}
	o, err := r.openAI()
	if err != nil {
		t.Fatalf("responses openAI(): %v", err)
	}
	if err := validateToolConversation(o.Messages); err != nil {
		t.Fatalf("coalesced parallel responses tool conversation rejected: %v (msgs=%+v)", err, o.Messages)
	}
	if n := contextPrefixLen(storedTurn1, o.Messages); n != len(storedTurn1) {
		t.Fatalf("expected prefix match %d on parallel tool continuation, got %d (msgs=%+v)", len(storedTurn1), n, o.Messages)
	}
}

func TestAnthropicClaudeCodeMultiTurnToolAndImageResultUnification(t *testing.T) {
	storedTurn1 := []oaiMsg{
		{Role: "system", Content: []any{map[string]any{"type": "text", "text": "You are Claude Code."}}},
		{Role: "user", Content: "check screenshot and run ls"},
		{
			Role:    "assistant",
			Content: "我将执行检查：\n",
			ToolCalls: []map[string]any{
				{"id": "toolu_1", "type": "function", "function": map[string]any{"name": "Bash", "arguments": `{"command":"ls"}`}},
				{"id": "toolu_2", "type": "function", "function": map[string]any{"name": "Screenshot", "arguments": `{}`}},
			},
		},
	}

	r := anthropicRequest{
		Model:      "claude-sonnet-4-5",
		System:     []any{map[string]any{"type": "text", "text": "You are Claude Code."}},
		Thinking:   map[string]any{"type": "enabled", "budget_tokens": float64(16000)},
		ToolChoice: "any",
		Metadata: map[string]any{
			"user_id": "user_hash_account_uuid_session_claude99887766",
		},
		Messages: []anthropicMessage{
			{Role: "user", Content: "check screenshot and run ls"},
			{
				Role: "assistant",
				Content: []any{
					map[string]any{"type": "thinking", "thinking": "Need Bash and Screenshot."},
					map[string]any{"type": "text", "text": "我将执行检查：\n"},
					map[string]any{"type": "tool_use", "id": "toolu_1", "name": "Bash", "input": map[string]any{"command": "ls"}},
					map[string]any{"type": "tool_use", "id": "toolu_2", "name": "Screenshot", "input": map[string]any{}},
				},
			},
			{
				Role: "user",
				Content: []any{
					map[string]any{
						"type":        "tool_result",
						"tool_use_id": "toolu_1",
						"is_error":    true,
						"content":     []any{map[string]any{"type": "text", "text": "permission denied"}},
					},
					map[string]any{
						"type":        "tool_result",
						"tool_use_id": "toolu_2",
						"content": []any{
							map[string]any{"type": "text", "text": "captured screen"},
							map[string]any{"type": "image", "source": map[string]any{"type": "base64", "media_type": "image/png", "data": "iVBORw0KGgo="}},
						},
					},
					map[string]any{"type": "text", "text": "<system-reminder>Check error carefully.</system-reminder>"},
				},
			},
		},
	}

	o, err := r.openAI()
	if err != nil {
		t.Fatalf("anthropic openAI(): %v", err)
	}
	if o.ReasoningEffort != "high" || o.ToolChoice != "required" {
		t.Fatalf("thinking/tool_choice not mapped: effort=%q choice=%v", o.ReasoningEffort, o.ToolChoice)
	}
	if err := validateToolConversation(o.Messages); err != nil {
		t.Fatalf("Claude multi-turn tool conversation rejected: %v (msgs=%+v)", err, o.Messages)
	}
	if n := contextPrefixLen(storedTurn1, o.Messages); n != len(storedTurn1) {
		t.Fatalf("Claude streaming intro+tool_use turn failed prefix match: got %d want %d", n, len(storedTurn1))
	}
	flat, atts := flattenPromptMessages(o.Messages, nil)
	if !strings.Contains(flat, "[tool_error]\npermission denied") {
		t.Fatalf("expected tool_error preserved in flattened prompt, got:\n%s", flat)
	}
	if strings.Contains(flat, "iVBORw0KGgo=") || len(atts) != 1 || !strings.HasPrefix(atts[0].URL, "data:image/png;base64,") {
		t.Fatalf("expected screenshot extracted as attachment rather than raw base64 JSON: atts=%+v flat=%s", atts, flat)
	}
}
