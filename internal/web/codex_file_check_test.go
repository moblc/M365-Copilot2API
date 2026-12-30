package web

import (
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	"m365-copilot2api/internal/chathub"
)

const (
	codexPatchAck = "Script completed\nWall time 0.0 seconds\nOutput:\n{}"
	// The patch content from the reported Codex request, without client
	// identifiers, environment paths, metadata or unrelated prompt text.
	codexNewJava = `import java.util.Arrays;

public class BubbleSort {
    public static void bubbleSort(int[] arr) {
        if (arr == null || arr.length < 2) {
            return;
        }

        for (int i = 0; i < arr.length - 1; i++) {
            boolean swapped = false;
            for (int j = 0; j < arr.length - 1 - i; j++) {
                if (arr[j] > arr[j + 1]) {
                    int temp = arr[j];
                    arr[j] = arr[j + 1];
                    arr[j + 1] = temp;
                    swapped = true;
                }
            }
            if (!swapped) {
                break;
            }
        }
    }

    public static void main(String[] args) {
        int[] numbers = {64, 34, 25, 12, 22, 11, 90};
        System.out.println("排序前：" + Arrays.toString(numbers));
        bubbleSort(numbers);
        System.out.println("排序后：" + Arrays.toString(numbers));
    }
}
`
)

func codexReplay(t *testing.T, shell, input, result string) (responsesRequest, []map[string]any) {
	t.Helper()
	user := "帮我新建java文件，生成java冒泡排序"
	if shell != "" {
		user = "<environment_context><shell>" + shell + "</shell></environment_context>\n" + user
	}
	req := responsesRequest{
		Input: []any{
			map[string]any{"type": "message", "role": "user", "content": []any{map[string]any{"type": "input_text", "text": user}}},
			map[string]any{"type": "function_call", "call_id": "edit", "name": "exec", "arguments": mustJSON(map[string]string{"input": input})},
			map[string]any{"type": "function_call_output", "call_id": "edit", "output": result},
		},
		Tools: []map[string]any{{
			"type": "function", "name": "exec",
			"description": "Run JavaScript code in a fresh V8 isolate; use await tools.exec_command(...)",
			"parameters":  map[string]any{"type": "object", "additionalProperties": false, "required": []any{"input"}, "properties": map[string]any{"input": map[string]any{"type": "string"}}},
		}},
	}
	o, err := req.openAI()
	if err != nil {
		t.Fatal(err)
	}
	var tools []map[string]any
	if err := json.Unmarshal([]byte(mustJSON(o.Tools)), &tools); err != nil {
		t.Fatal(err)
	}
	return req, tools
}

func codexNewFileInput(name, content string) string {
	patch := "*** Begin Patch\n*** Add File: " + name + "\n"
	for _, line := range strings.Split(strings.TrimSuffix(content, "\n"), "\n") {
		patch += "+" + line + "\n"
	}
	patch += "*** End Patch"
	return "const patch = " + mustJSON(patch) + "; text(await tools.apply_patch(patch));"
}

func codexInspectReplay(t *testing.T, req responsesRequest, tools []map[string]any, choice any) (fileEditTurn, agentLedger) {
	t.Helper()
	o, err := req.openAI()
	if err != nil {
		t.Fatal(err)
	}
	active := activeMessages(o.Messages)
	ledger := buildAgentLedger(active)
	return inspectFileEdit(active, ledger, tools, choice), ledger
}

func TestCodexEmptyPatchReadOnlyConfirmation(t *testing.T) {
	for _, shell := range []string{"powershell", "zsh"} {
		t.Run(shell, func(t *testing.T) {
			req, tools := codexReplay(t, shell, codexNewFileInput("BubbleSort.java", codexNewJava), codexPatchAck)
			turn, ledger := codexInspectReplay(t, req, tools, "auto")
			if !turn.attempted || turn.verified || turn.verificationCall == nil {
				t.Fatalf("empty patch result: %+v", turn)
			}
			const answer = "已创建 BubbleSort.java。"
			calls, _, invalid := resolveToolDecision(answer, nil, chathub.Result{}, tools, "auto", turn, ledger, func() (chathub.Result, error) {
				t.Fatal("should not invoke the planner")
				return chathub.Result{}, nil
			})
			if invalid || len(calls) != 1 || calls[0].Name != "exec" || calls[0].Type != "function" {
				t.Fatalf("invalid follow-up: %+v", calls)
			}
			args := string(calls[0].Arguments)
			want := "sha256sum"
			if shell == "powershell" {
				want = "Get-FileHash"
			}
			if !strings.Contains(args, want) || !strings.Contains(args, "BubbleSort.java") || strings.Contains(args, "apply_patch") {
				t.Fatalf("non-read-only or wrong target: %s", args)
			}
			input := req.Input.([]any)
			input = append(input, map[string]any{"type": "function_call", "call_id": calls[0].ID, "name": calls[0].Name, "arguments": args})
			for _, tc := range []struct {
				result   string
				verified bool
			}{
				{fmt.Sprintf("Script completed\nWall time 0.1 seconds\nOutput:\n{\"m365_file_check\":[{\"exit_code\":0,\"output\":\"%x\\n\"}]}", sha256.Sum256([]byte(codexNewJava))), true},
				{fmt.Sprintf("Script completed\nWall time 0.1 seconds\nOutput:\n{\"m365_file_check\":[{\"exit_code\":0,\"output\":\"%x  ./BubbleSort.java\\n\"}]}", sha256.Sum256([]byte(strings.ReplaceAll(codexNewJava, "\n", "\r\n")))), true},
				{fmt.Sprintf("Script completed\nWall time 0.1 seconds\nOutput:\n{\"m365_file_check\":[{\"exit_code\":1,\"output\":\"%x\"}]}", sha256.Sum256([]byte(codexNewJava))), false},
				{fmt.Sprintf("Script completed\nWall time 0.1 seconds\nOutput:\n{\"m365_file_check\":[{\"exit_code\":0,\"output\":\"%x\"}]}", sha256.Sum256([]byte("wrong"))), false},
				{fmt.Sprintf("Script completed\nWall time 0.1 seconds\nOutput:\n{\"m365_file_check\":[{\"output\":\"%x\"}]}", sha256.Sum256([]byte(codexNewJava))), false},
				{"Permission denied", false},
				{codexPatchAck, false},
			} {
				req.Input = append(input, map[string]any{"type": "function_call_output", "call_id": calls[0].ID, "output": tc.result})
				after, l := codexInspectReplay(t, req, tools, "auto")
				if after.verified != tc.verified || after.verificationCall != nil || (after.checkedAnswer(answer) == answer) != tc.verified {
					t.Fatalf("result=%s turn=%+v", tc.result, after)
				}
				// A model must not issue the completed mutation or the completed check again.
				repeated := []detectedToolCall{{Name: l.Completed[0].Name, Arguments: json.RawMessage(l.Completed[0].Arguments)}, calls[0]}
				more, _, _ := resolveToolDecision(answer, repeated, chathub.Result{}, tools, "auto", after, l, func() (chathub.Result, error) {
					t.Fatal("should not replan completed patch")
					return chathub.Result{}, nil
				})
				if len(more) != 0 {
					t.Fatalf("replayed completed call: %+v", more)
				}
			}
		})
	}
}

func TestCodexEmptyPatchCheckRestrictions(t *testing.T) {
	patch := codexNewFileInput("BubbleSort.java", codexNewJava)
	for _, tc := range []struct {
		shell, input, result string
		choice               any
	}{
		{"", patch, codexPatchAck, "auto"},
		{"powershell", patch, "Permission denied", "auto"},
		{"powershell", patch, codexPatchAck, "none"},
		{"powershell", patch, codexPatchAck, map[string]any{"function": map[string]any{"name": "read"}}},
		{"powershell", codexNewFileInput("../BubbleSort.java", codexNewJava), codexPatchAck, "auto"},
		{"powershell", codexNewFileInput("C:/BubbleSort.java", codexNewJava), codexPatchAck, "auto"},
		{"bash", codexNewFileInput("x';touch x;'.java", codexNewJava), codexPatchAck, "auto"},
		{"bash", "touch BubbleSort.java", codexPatchAck, "auto"},
		{"bash", patch + " text(await tools.exec_command({cmd:\"other\"}));", codexPatchAck, "auto"},
	} {
		req, tools := codexReplay(t, tc.shell, tc.input, tc.result)
		turn, _ := codexInspectReplay(t, req, tools, tc.choice)
		if turn.verified || turn.verificationCall != nil {
			t.Fatalf("unexpected evidence with %+v: %+v", tc, turn)
		}
	}
	req, tools := codexReplay(t, "powershell", patch, codexPatchAck)
	tools[0]["function"].(map[string]any)["description"] = "Run a shell command"
	if turn, _ := codexInspectReplay(t, req, tools, "auto"); turn.verificationCall != nil {
		t.Fatal("invented nested tool not declared by this executor")
	}
}
