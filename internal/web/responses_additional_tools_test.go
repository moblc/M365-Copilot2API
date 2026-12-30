package web

import (
	"encoding/json"
	"testing"
)

// Codex declares its tools inside the input array rather than the top-level
// tools field, and groups them under a namespace entry. Without unwrapping that
// namespace the model is never told it can call anything, so codex sessions
// produce an intent message and never execute a tool.
func TestResponsesParsesCodexAdditionalTools(t *testing.T) {
	r := responsesRequest{
		Model: "gpt-5.6-sol",
		Input: []any{
			map[string]any{
				"type": "additional_tools",
				"role": "developer",
				"tools": []any{
					map[string]any{
						"type": "namespace",
						"name": "functions",
						"tools": []any{
							map[string]any{"type": "custom", "name": "exec", "description": "run a shell command"},
							map[string]any{"type": "function", "name": "read_file", "description": "read a file"},
						},
					},
				},
			},
			map[string]any{
				"type": "message", "role": "user",
				"content": []any{map[string]any{"type": "input_text", "text": "run dir"}},
			},
		},
	}

	o, err := r.openAI()
	if err != nil {
		t.Fatalf("openAI: %v", err)
	}
	// A namespaced custom executor must not hide sibling file tools.
	if len(o.Tools) != 2 {
		t.Fatalf("expected both tools, got %d", len(o.Tools))
	}
	for i, want := range []string{"exec", "read_file"} {
		var f struct {
			Name string `json:"name"`
		}
		if err := json.Unmarshal(o.Tools[i].Function, &f); err != nil {
			t.Fatal(err)
		}
		if f.Name != want {
			t.Fatalf("tool %d=%q, want %q", i, f.Name, want)
		}
	}
	if len(o.Messages) == 0 || o.Messages[0].Role != "system" {
		t.Fatalf("exec contract not injected: %#v", o.Messages)
	}
}

// Without a namespaced wrapper the tools must survive on their own.
func TestResponsesParsesTopLevelCodexFunctionTools(t *testing.T) {
	r := responsesRequest{
		Model: "gpt-5.6-sol",
		Input: []any{
			map[string]any{
				"type": "additional_tools", "role": "developer",
				"tools": []any{
					map[string]any{"type": "function", "name": "read_file", "description": "read a file"},
					map[string]any{"type": "function", "name": "list_dir", "description": "list a directory"},
				},
			},
			map[string]any{
				"type": "message", "role": "user",
				"content": []any{map[string]any{"type": "input_text", "text": "run dir"}},
			},
		},
	}
	o, err := r.openAI()
	if err != nil {
		t.Fatalf("openAI: %v", err)
	}
	if len(o.Tools) != 2 {
		t.Fatalf("tools=%#v, want both function tools", o.Tools)
	}
}

// The additional_tools item is transport metadata, not a message: it must not
// become a user turn.
func TestResponsesAdditionalToolsAreNotMessages(t *testing.T) {
	r := responsesRequest{
		Model: "gpt-5.6-sol",
		Input: []any{
			map[string]any{
				"type": "additional_tools", "role": "developer",
				"tools": []any{map[string]any{"type": "custom", "name": "exec"}},
			},
			map[string]any{
				"type": "message", "role": "user",
				"content": []any{map[string]any{"type": "input_text", "text": "hi"}},
			},
		},
	}
	o, err := r.openAI()
	if err != nil {
		t.Fatalf("openAI: %v", err)
	}
	for _, m := range o.Messages {
		if m.Content == "developer" {
			t.Fatalf("additional_tools leaked into messages: %#v", o.Messages)
		}
	}
}

func TestFlattenAdditionalToolsIgnoresJunk(t *testing.T) {
	if got := flattenAdditionalTools("not a list"); got != nil {
		t.Fatalf("string input produced tools: %#v", got)
	}
	if got := flattenAdditionalTools([]any{42, "x"}); len(got) != 0 {
		t.Fatalf("non-object entries produced tools: %#v", got)
	}
}
