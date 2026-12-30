package web

import (
	"encoding/json"
	"testing"
)

func TestValidateDetectedToolCallsRejectsUndeclaredName(t *testing.T) {
	calls := []detectedToolCall{{
		ID:        "tool_call_0",
		Name:      "unknown_tool",
		Arguments: json.RawMessage(`{"path":"E:\\SoarClient-fork","pattern":"*.jsonl"}`),
	}}

	valid, rejected := validateDetectedToolCalls(calls, testTools(), "auto")
	if len(valid) != 0 {
		t.Fatalf("undeclared call escaped validation: %#v", valid)
	}
	if len(rejected) != 1 || rejected[0].Name != "unknown_tool" {
		t.Fatalf("rejected=%#v", rejected)
	}
}

func TestValidateDetectedToolCallsRejectsInvalidArguments(t *testing.T) {
	calls := []detectedToolCall{{
		ID:        "tool_call_0",
		Name:      "get_weather",
		Arguments: json.RawMessage(`{"city":2}`),
	}}

	valid, rejected := validateDetectedToolCalls(calls, testTools(), "auto")
	if len(valid) != 0 || len(rejected) != 1 {
		t.Fatalf("valid=%#v rejected=%#v", valid, rejected)
	}
}

func TestValidateDetectedToolCallsAcceptsDeclaredCall(t *testing.T) {
	calls := []detectedToolCall{{
		Name:      "get_weather",
		Arguments: json.RawMessage(`{"city":"Paris"}`),
	}}

	valid, rejected := validateDetectedToolCalls(calls, testTools(), "auto")
	if len(rejected) != 0 || len(valid) != 1 {
		t.Fatalf("valid=%#v rejected=%#v", valid, rejected)
	}
	if valid[0].ID == "" || valid[0].Type != "function" {
		t.Fatalf("call was not normalized: %#v", valid[0])
	}
}

func TestParseNaturalToolDecisionRejectsBadSchema(t *testing.T) {
	calls, parsed := parseModelToolDecision(`CALL_TOOL: get_weather({"city":2})`, testTools(), "auto")
	if parsed || len(calls) != 0 {
		t.Fatalf("calls=%#v parsed=%v", calls, parsed)
	}
}

func TestFencedHeaderBodyCoercesIntBoolAndHandlesQueryHeader(t *testing.T) {
	tools := []map[string]any{{
		"type": "function",
		"function": map[string]any{
			"name": "search_web",
			"parameters": map[string]any{
				"type": "object",
				"properties": map[string]any{
					"query":            map[string]any{"type": "string"},
					"max_results":      map[string]any{"type": "integer"},
					"include_snippets": map[string]any{"type": "boolean"},
				},
				"required": []any{"query", "max_results"},
			},
		},
	}}

	// Header-only form where "query" (a bodyParam candidate) is written as key: val
	// alongside integer and boolean headers.
	reply := "```search_web\nquery: golang chathub\nmax_results: 5\ninclude_snippets: true\n```"
	raw := fencedToolCalls(reply, tools, "auto")
	valid, rejected := validateDetectedToolCalls(raw, tools, "auto")
	if len(rejected) != 0 || len(valid) != 1 {
		t.Fatalf("valid=%+v rejected=%+v", valid, rejected)
	}
	var got map[string]any
	if err := json.Unmarshal(valid[0].Arguments, &got); err != nil {
		t.Fatal(err)
	}
	if got["query"] != "golang chathub" || got["max_results"] != float64(5) || got["include_snippets"] != true {
		t.Fatalf("unexpected coerced args: %#v", got)
	}
}

func TestOpenAIStrictNullableOptionalNullAndZeroArgTools(t *testing.T) {
	tools := []map[string]any{
		{
			"type": "function",
			"function": map[string]any{
				"name": "mcp.fs:read_file",
				"parameters": map[string]any{
					"type": "object",
					"properties": map[string]any{
						"file_path": map[string]any{"type": "string"},
						// OpenAI Strict / Pydantic v2 nullable field listed in required
						"offset": map[string]any{"anyOf": []any{map[string]any{"type": "integer"}, map[string]any{"type": "null"}}},
						// Union array type ["integer", "null"] listed in required
						"limit": map[string]any{"type": []any{"integer", "null"}},
						// Optional non-nullable field where LLM passes explicit null
						"encoding": map[string]any{"type": "string"},
					},
					"required":             []any{"file_path", "offset", "limit"},
					"additionalProperties": false,
				},
			},
		},
		{
			"type": "function",
			"function": map[string]any{
				"name":       "get_server_time",
				"parameters": map[string]any{"type": "object", "properties": map[string]any{}},
			},
		},
	}

	// 1) Namespaced MCP tool omitting nullable strict fields and passing null for optional encoding.
	reply1 := "```mcp.fs:read_file\n{\"path\": \"README.md\", \"encoding\": null}\n```"
	valid1, rej1 := validateDetectedToolCalls(fencedToolCalls(reply1, tools, "auto"), tools, "auto")
	if len(rej1) != 0 || len(valid1) != 1 || valid1[0].Name != "mcp.fs:read_file" {
		t.Fatalf("strict/MCP tool call rejected: valid=%+v rejected=%+v", valid1, rej1)
	}

	// 2) Zero-arg tool invoked with empty fenced block.
	reply2 := "```get_server_time\n```"
	valid2, rej2 := validateDetectedToolCalls(fencedToolCalls(reply2, tools, "auto"), tools, "auto")
	if len(rej2) != 0 || len(valid2) != 1 || valid2[0].Name != "get_server_time" {
		t.Fatalf("zero-arg tool call failed: valid=%+v rejected=%+v", valid2, rej2)
	}

	// 3) Model-prefixed "functions.get_server_time" in CALL_TOOL router output.
	calls3, ok := parseModelToolDecision(`CALL_TOOL: functions.get_server_time({})`, tools, "auto")
	if !ok || len(calls3) != 1 || calls3[0].Name != "get_server_time" {
		t.Fatalf("prefixed CALL_TOOL failed: ok=%v calls=%+v", ok, calls3)
	}
}

func TestFenceStreamHoldsToolCallWithNestedMarkdownCodeBlock(t *testing.T) {
	tools := []map[string]any{{
		"type": "function",
		"function": map[string]any{
			"name": "write_file",
			"parameters": map[string]any{
				"type": "object",
				"properties": map[string]any{
					"path":    map[string]any{"type": "string"},
					"content": map[string]any{"type": "string"},
				},
				"required": []any{"path", "content"},
			},
		},
	}}
	hold := func(fence string) bool {
		return len(fencedToolCalls(fence, tools, "auto")) > 0
	}
	full := "我将创建文档：\n```write_file\npath: README.md\n\n# Demo\n\n```python\nprint('hello')\n```\n\nDone.\n```\n后续说明。"
	for split := 0; split <= len(full); split++ {
		pending := ""
		var leaked string
		for _, ch := range []string{full[:split], full[split:]} {
			emitted, held := fenceStream(pending, ch, 3, hold)
			leaked += emitted
			pending = held
		}
		if leaked != "我将创建文档：\n" {
			t.Fatalf("split %d: nested markdown fence leaked tool payload into stream text: %q (held=%q)", split, leaked, pending)
		}
		calls := fencedToolCalls(pending, tools, "auto")
		if len(calls) != 1 || calls[0].Name != "write_file" {
			t.Fatalf("split %d: expected held write_file call with nested markdown, got %+v (held=%q)", split, calls, pending)
		}
	}
}

func TestProactiveToolEnvelopeVariantsXMLAndRefusalDetection(t *testing.T) {
	tools := []map[string]any{
		{
			"type": "function",
			"function": map[string]any{
				"name": "read_file",
				"parameters": map[string]any{
					"type": "object",
					"properties": map[string]any{
						"file_path": map[string]any{"type": "string"},
					},
					"required": []any{"file_path"},
				},
			},
		},
		{
			"type": "function",
			"function": map[string]any{
				"name": "get_weather",
				"parameters": map[string]any{
					"type": "object",
					"properties": map[string]any{
						"city": map[string]any{"type": "string"},
					},
					"required": []any{"city"},
				},
			},
		},
	}

	// 1) ```tool_calls array + OpenAI nested function shape.
	arrayReply := "```tool_calls\n[{\"type\":\"function\",\"function\":{\"name\":\"read_file\",\"arguments\":\"{\\\"path\\\":\\\"cmd/server/main.go\\\"}\"}},{\"name\":\"get_weather\",\"arguments\":{\"city\":\"Shanghai\"}}]\n```"
	validArr, rejArr := validateDetectedToolCalls(fencedToolCalls(arrayReply, tools, "auto"), tools, "auto")
	if len(rejArr) != 0 || len(validArr) != 2 || validArr[0].Name != "read_file" || validArr[1].Name != "get_weather" {
		t.Fatalf("tool_calls array parse failed: valid=%+v rejected=%+v", validArr, rejArr)
	}

	// 2) NDJSON inside a single ```tool_call fence.
	ndjsonReply := "```tool_call\n{\"name\":\"read_file\",\"arguments\":{\"file_path\":\"a.go\"}}\n{\"name\":\"read_file\",\"arguments\":{\"file_path\":\"b.go\"}}\n```"
	validND, rejND := validateDetectedToolCalls(fencedToolCalls(ndjsonReply, tools, "auto"), tools, "auto")
	if len(rejND) != 0 || len(validND) != 2 {
		t.Fatalf("NDJSON tool_call parse failed: valid=%+v rejected=%+v", validND, rejND)
	}

	// 3) Single-property path alias header (path: -> file_path) without keeping "path: " prefix.
	aliasHeaderReply := "```read_file\npath: internal/web/server.go\n```"
	validAlias, rejAlias := validateDetectedToolCalls(fencedToolCalls(aliasHeaderReply, tools, "auto"), tools, "auto")
	if len(rejAlias) != 0 || len(validAlias) != 1 || string(validAlias[0].Arguments) != `{"file_path":"internal/web/server.go"}` {
		t.Fatalf("single-prop path alias failed: valid=%+v rejected=%+v", validAlias, rejAlias)
	}

	// 4) XML is a decision-only planner format, not mixed assistant prose.
	xmlReply := "<tool_call>\n{\"name\":\"get_weather\",\"arguments\":{\"city\":\"Beijing\"}}\n</tool_call>"
	xmlCalls, ok := parseModelToolDecision(xmlReply, tools, "auto")
	if !ok || len(xmlCalls) != 1 || xmlCalls[0].Name != "get_weather" {
		t.Fatalf("XML <tool_call> parse failed: ok=%v calls=%+v", ok, xmlCalls)
	}

	if calls, ok := parseModelToolDecision("Let me check.\n"+xmlReply, tools, "auto"); ok || len(calls) != 0 {
		t.Fatalf("mixed prose became a planner call: %v %v", calls, ok)
	}

	// 5) Long Chinese web-chat capability disclaimer (>200 UTF-8 bytes) detected as tool refusal.
	cnRefusal := "抱歉，作为云端 AI 助手，我目前无法直接访问您的本地文件系统或直接读取项目目录中的代码文件。如果您方便的话，请把相关代码粘贴发送给我，我会立即帮您分析排查问题。"
	if !isToolRefusal(cnRefusal) {
		t.Fatalf("expected Chinese local-access disclaimer (%d bytes) to be detected as tool refusal", len(cnRefusal))
	}

	// 6) External client model aliases route to capable tones instead of casual magic.
	if tone, err := reasoningTone("claude-sonnet-4-5-20250929", ""); err != nil || tone != "Claude_Sonnet" {
		t.Fatalf("claude-sonnet-4-5 routed to %q err=%v", tone, err)
	}
	if tone, err := reasoningTone("claude-opus-4-6", ""); err != nil || tone != "Claude_Opus" {
		t.Fatalf("claude-opus-4-6 routed to %q err=%v", tone, err)
	}
	if tone, err := reasoningTone("gpt-4o", ""); err != nil || tone != "Gpt_5_6_Chat" {
		t.Fatalf("gpt-4o routed to %q err=%v", tone, err)
	}
}
