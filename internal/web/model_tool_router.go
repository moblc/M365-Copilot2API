package web

import (
	"encoding/json"
	"fmt"
	"strings"

	"m365-copilot2api/internal/chathub"
)

func modelToolRouterPrompt(prompt string, tools []map[string]any, choice any) string {
	defs, _ := json.Marshal(tools)
	mode := normalizedToolChoiceMode(choice)
	rules := `- If a tool is needed, respond with: CALL_TOOL: tool_name({"arg1":"value1"})
- If no tool is needed, respond with: NO_TOOL_NEEDED
- Only use tools from the available list above
- Resolve references to the current project from the supplied history, workspace and environment context. For questions about project implementation, use an available read/search/list tool before answering; do not ask for a project name or path already supplied. Do not invent a workspace path or claim access without tool results.
- Validate all arguments against the tool's schema
- A command example in a final answer is not a tool call. For tools that run JavaScript in a V8 isolate, pass JavaScript calling the declared nested tool (for example text(await tools.exec_command({cmd:"..."}))), never unwrapped shell commands.
- Do not invent tools that are not in the list
- For an explicit request to change files, select the next necessary declared tool. Inspect the target first if needed. Never treat a proposed change, a read, or a failed call as a successful edit.
- Respect the user's scope and caller permissions. Do not repeat completed work or retry denied operations. If essential information is missing, return NO_TOOL_NEEDED in auto mode.
- Tools run on the caller. Use only the OS, paths and shell identified by the caller. Do not use a cloud sandbox.
- Output ONLY the CALL_TOOL: ... line(s) or NO_TOOL_NEEDED without extra explanation`
	if toolChoiceRequiresCall(choice) {
		selection, _ := json.Marshal(choice)
		rules += "\n- A tool call is mandatory. Honor this tool_choice exactly: " + string(selection) + ". Do not return NO_TOOL_NEEDED."
	}
	// Multi-turn: completed tool evidence (tool[...], tool_calls:) was already
	// acted upon, so re-invoking those tools would duplicate work.
	if strings.Contains(prompt, "tool_calls:") || strings.Contains(prompt, "tool[call_") {
		rules += `
- Completed evidence must not be repeated blindly: tool_calls/tool[call_x] rows are prior results already delivered to the user; repeat reads/tests only if state changed or a fresh check is necessary
- Only start a new tool call when fresh unfinished work remains on the current request`
	}
	return fmt.Sprintf(`You are a tool selection assistant. Based on the user request, decide which tool to call next.

Available tools: %s

MODE: %s

Rules:
%s

User request and evidence:
%s`, defs, mode, rules, prompt)
}

func parseModelToolDecision(text string, tools []map[string]any, choice any) ([]detectedToolCall, bool) {
	text = strings.TrimSpace(text)
	allowed := allowedToolNames(tools)
	decision := parseAgentAnswer(text, tools, choice)
	if decision.Malformed {
		return nil, false
	}
	if len(decision.Calls) > 0 && strings.TrimSpace(decision.Text) == "" {
		return decision.Calls, true
	}
	// Compatibility with a decision-only legacy fenced response. This is not
	// used for normal assistant text.
	if strings.HasPrefix(text, "```") && findClosingFenceEnd(text) == len(text) {
		if fenced := fencedToolCalls(text, tools, choice); len(fenced) > 0 {
			valid, rejected := validateDetectedToolCalls(fenced, tools, choice)
			if len(rejected) != 0 {
				return nil, true
			}
			return valid, true
		}
	}
	// The dedicated router is a decision-only channel. Reject mixed prose and
	// Markdown examples instead of searching them for a call.
	if blocks := agentBlocks(text); len(blocks) > 0 {
		return nil, false
	}
	// Try the natural language format first: CALL_TOOL: name({...}) on any line.
	var callToolOut []detectedToolCall
	callLineCount := 0
	for _, rawLine := range strings.Split(text, "\n") {
		line := strings.TrimSpace(rawLine)
		if line == "" {
			continue
		}
		if !strings.HasPrefix(strings.ToUpper(line), "CALL_TOOL:") {
			callToolOut = nil
			break
		}
		callLineCount++
		parts := strings.SplitN(line, ":", 2)
		if len(parts) != 2 {
			continue
		}
		rest := strings.TrimSpace(parts[1])
		start := strings.Index(rest, "(")
		end := strings.LastIndex(rest, ")")
		if start > 0 && end > start && end == len(rest)-1 {
			rawName := strings.TrimSpace(rest[:start])
			name, ok := resolveDeclaredToolName(rawName, allowed)
			if !ok {
				name = rawName
			}
			argsStr := strings.TrimSpace(rest[start+1 : end])
			if argsStr == "" {
				argsStr = "{}"
			}
			var args map[string]any
			if json.Unmarshal([]byte(argsStr), &args) == nil && toolChoiceAllows(choice, name) {
				fn := toolFunction(name, tools)
				if fn != nil {
					normalizeToolArgsForSchema(args, fn)
					if schemaValid(args, fn) == nil {
						b, _ := json.Marshal(args)
						callToolOut = append(callToolOut, detectedToolCall{ID: callID(name, string(b), len(callToolOut)), Type: toolType(name, tools), Name: name, Arguments: b})
					}
				}
			}
		}
	}
	if callLineCount > 0 && len(callToolOut) == callLineCount {
		return callToolOut, true
	}
	if strings.EqualFold(text, "NO_TOOL_NEEDED") {
		return nil, true
	}
	if strings.HasPrefix(text, "<") && strings.HasSuffix(text, ">") {
		if calls, ok := extractToolCalls(text, tools, choice); ok {
			valid, rejected := validateDetectedToolCalls(calls, tools, choice)
			if len(rejected) != 0 {
				return nil, true
			}
			return valid, true
		}
	}
	// Pure JSON only; never extract a substring from ordinary prose.
	start, end := 0, len(text)-1
	if end < 1 || text[0] != '{' || text[end] != '}' {
		return nil, false
	}
	var probe map[string]json.RawMessage
	if json.Unmarshal([]byte(text[start:end+1]), &probe) != nil {
		return nil, false
	}
	if _, ok := probe["calls"]; !ok {
		var object map[string]any
		if json.Unmarshal([]byte(text[start:end+1]), &object) == nil {
			if call, ok := coerceToolCallEnvelope(object, tools, allowedToolNames(tools), choice, 0); ok {
				return []detectedToolCall{call}, true
			}
		}
	}
	if _, ok := probe["calls"]; !ok {
		return nil, false
	}
	var envelope struct {
		Calls []struct {
			Name      string         `json:"name"`
			Arguments map[string]any `json:"arguments"`
		} `json:"calls"`
	}
	if json.Unmarshal([]byte(text[start:end+1]), &envelope) != nil {
		return nil, false
	}
	out := make([]detectedToolCall, 0, len(envelope.Calls))
	for i, c := range envelope.Calls {
		name, ok := resolveDeclaredToolName(c.Name, allowed)
		if !ok {
			name = c.Name
		}
		fn := toolFunction(name, tools)
		args := c.Arguments
		if args == nil {
			args = map[string]any{}
		}
		if fn != nil {
			normalizeToolArgsForSchema(args, fn)
		}
		if fn == nil || !toolChoiceAllows(choice, name) || schemaValid(args, fn) != nil {
			return nil, true
		}
		b, _ := json.Marshal(args)
		out = append(out, detectedToolCall{ID: callID(name, string(b), i), Type: toolType(name, tools), Name: name, Arguments: b})
	}
	return out, true
}

// resolveToolDecision is shared by streaming and JSON responses. The model
// selects normal tools; the only automatic follow-up is a bounded, read-only
// check for a recognized patch with an ambiguous acknowledgement.
// The optional planner cannot recursively trigger another request.
func resolveToolDecision(text string, native []detectedToolCall, res chathub.Result, tools []map[string]any, choice any, turn fileEditTurn, ledger agentLedger, plan func() (chathub.Result, error)) ([]detectedToolCall, chathub.Result, bool) {
	if len(tools) == 0 || normalizedToolChoiceMode(choice) == "none" {
		return nil, res, false
	}
	if turn.verificationCall != nil && !turn.denied && !isContentPolicyBlock(text) {
		calls, _ := validateDetectedToolCalls([]detectedToolCall{*turn.verificationCall}, tools, choice)
		if len(calls) == 1 {
			return calls, res, false
		}
	}
	calls, rejected := validateDetectedToolCalls(native, tools, choice)
	decision := parseAgentAnswer(text, tools, choice)
	if len(calls) == 0 {
		var invalid []rejectedToolCall
		calls, invalid = validateDetectedToolCalls(decision.Calls, tools, choice)
		rejected = append(rejected, invalid...)
	}
	if decision.Malformed {
		rejected = append(rejected, rejectedToolCall{Reason: "incomplete or malformed explicit call"})
	}
	if len(rejected) > 0 {
		// Do not dispatch a partial batch.
		calls = nil
	}
	if turn.codexChecked {
		calls = filterVerifiedPatchRepeats(calls, ledger)
	}
	calls = filterImmediateRepeatedMutations(calls, ledger)
	calls, failedRepeats := filterSyntaxFailedCalls(calls, ledger)
	if len(calls) > 0 {
		return calls, res, false
	}
	if turn.shouldReplan(text, len(rejected)+failedRepeats, choice) || ((decision.Malformed || len(rejected) > 0 || failedRepeats > 0) && !turn.denied && normalizedToolChoiceMode(choice) != "none" && !isContentPolicyBlock(text)) {
		if retry, err := plan(); err == nil {
			raw, _ := parseModelToolDecision(retry.Text, tools, choice)
			calls, _ = validateDetectedToolCalls(raw, tools, choice)
			calls = filterImmediatePlannerRepeats(calls, ledger)
			calls, _ = filterSyntaxFailedCalls(calls, ledger)
			if len(calls) > 0 {
				return calls, retry, false
			}
		}
	}
	return nil, res, toolChoiceRequiresCall(choice) || len(rejected) > 0 || failedRepeats > 0
}
