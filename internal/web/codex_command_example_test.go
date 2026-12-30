package web

import (
	"encoding/json"
	"strings"
	"testing"

	"m365-copilot2api/internal/chathub"
)

func TestCodexFinalCommandExamplesAreNotToolCalls(t *testing.T) {
	// Reproduce the reported turn after the real file write succeeded.
	req, tools := codexReplay(t, "powershell",
		`const r = await tools.exec_command({cmd:"Set-Content -LiteralPath 'BubbleSort.java' -Value 'class BubbleSort {}'; Write-Output 'Created: BubbleSort.java'"}); text(r);`,
		"Script completed\nWall time 0.5 seconds\nOutput:\n"+`{"exit_code":0,"output":"Created: BubbleSort.java\r\n"}`)
	turn, ledger := codexInspectReplay(t, req, tools, "auto")
	if !turn.verified {
		t.Fatalf("file creation evidence lost: %+v", turn)
	}
	for _, lang := range []string{"powershell", "bash", "cmd", "shell", "javascript", "typescript", "python"} {
		for _, command := range []string{"javac BubbleSort.java\njava BubbleSort", "cd C:\\workspace\\test\njavac BubbleSort.java\njava BubbleSort"} {
			answer := "✅ 已创建 Java 冒泡排序文件。\n\n在 PowerShell 中运行：\n\n```" + lang + "\n" + command + "\n```"
			if calls := fencedToolCalls(answer, tools, "auto"); len(calls) != 0 {
				t.Fatalf("display example became executable: %+v", calls)
			}
			calls, _, invalid := resolveToolDecision(answer, nil, chathub.Result{}, tools, "auto", turn, ledger, func() (chathub.Result, error) {
				t.Fatal("finished task should not replan")
				return chathub.Result{}, nil
			})
			if invalid || len(calls) > 0 {
				t.Fatalf("final answer triggered another tool: %+v invalid=%v", calls, invalid)
			}
			for split := 0; split <= len(answer); split++ {
				got := collect(t, []string{answer[:split], answer[split:]}, func(s string) bool { return isToolProtocolText(s, tools, "auto") })
				if got != answer {
					t.Fatalf("stream lost display example at %d: %q", split, got)
				}
			}
		}
	}
	// A plain JSON command sample is not an invocation either.
	if calls, _ := parseModelToolDecision("Example: "+`{"command":"javac BubbleSort.java"}`, tools, "auto"); len(calls) != 0 {
		t.Fatalf("JSON sample became executable: %+v", calls)
	}
}

func TestCodexExplicitJSCallStillWorks(t *testing.T) {
	_, tools := codexReplay(t, "powershell", "unused", codexPatchAck)
	code := `text(await tools.exec_command({cmd:"javac BubbleSort.java; java BubbleSort"}));`
	for _, answer := range []string{
		"```exec\n" + code + "\n```",
		"```tool_call\n" + mustJSON(map[string]any{"name": "exec", "arguments": map[string]any{"input": code}}) + "\n```",
		"CALL_TOOL: exec(" + mustJSON(map[string]any{"input": code}) + ")",
	} {
		raw, _ := parseModelToolDecision(answer, tools, "auto")
		calls, rejected := validateDetectedToolCalls(raw, tools, "auto")
		if len(calls) != 1 || len(rejected) != 0 || !strings.Contains(string(calls[0].Arguments), "tools.exec_command") {
			t.Fatalf("valid explicit JS tool call rejected: %+v %+v", calls, rejected)
		}
	}
	for _, raw := range []string{"javac BubbleSort.java\njava BubbleSort", "cd C:\\workspace\\test\njavac BubbleSort.java"} {
		calls, rejected := validateDetectedToolCalls([]detectedToolCall{{Name: "exec", Arguments: json.RawMessage(mustJSON(map[string]string{"input": raw}))}}, tools, "auto")
		if len(calls) != 0 || len(rejected) != 1 {
			t.Fatalf("raw shell accepted by JavaScript executor: %+v", calls)
		}
	}
}
func TestSyntaxFailedCallIsNotRepeated(t *testing.T) {
	args := `{"input":"javac BubbleSort.java\njava BubbleSort"}`
	l := agentLedger{Completed: []toolEvidence{{Name: "exec", Arguments: args, Result: "Script failed\nWall time 0.0 seconds\nOutput:\nScript error:\nSyntaxError: Unexpected identifier 'BubbleSort'", Failed: true}}}
	calls, blocked := filterSyntaxFailedCalls([]detectedToolCall{{Name: "exec", Arguments: json.RawMessage(args)}, {Name: "exec", Arguments: json.RawMessage(`{"input":"text(await tools.exec_command({cmd:\"javac BubbleSort.java\"}));"}`)}}, l)
	if blocked != 1 || len(calls) != 1 || string(calls[0].Arguments) == args {
		t.Fatalf("failed syntax was replayed or corrected call was filtered: %+v", calls)
	}
	l.Completed[0].Result = "Script completed\nOutput:\nCompiler SyntaxError: fix the source file"
	if calls, blocked := filterSyntaxFailedCalls([]detectedToolCall{{Name: "exec", Arguments: json.RawMessage(args)}}, l); blocked != 0 || len(calls) != 1 {
		t.Fatal("compiler output must allow retesting after edits")
	}
}
