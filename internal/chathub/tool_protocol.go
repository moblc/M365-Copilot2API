package chathub

import (
	"encoding/json"
	"fmt"
	"sort"
	"strings"
)

var bodyParamCandidates = []string{
	"content", "contents", "command", "cmd", "code", "body", "script", "text", "input", "patchText", "patch_text", "patch", "query", "data",
}

func propSchemaAllowsHeaderScalar(raw any) bool {
	m, ok := raw.(map[string]any)
	if !ok {
		return true
	}
	if t, ok := m["type"].(string); ok {
		return t == "" || t == "string" || t == "integer" || t == "number" || t == "boolean"
	}
	if arr, ok := m["type"].([]any); ok {
		for _, item := range arr {
			s, _ := item.(string)
			if s == "array" || s == "object" {
				return false
			}
		}
		return true
	}
	for _, key := range []string{"anyOf", "oneOf"} {
		if branches, ok := m[key].([]any); ok {
			for _, br := range branches {
				if bm, ok := br.(map[string]any); ok {
					bt, _ := bm["type"].(string)
					if bt == "array" || bt == "object" {
						return false
					}
				}
			}
		}
	}
	return true
}

func propSchemaIsString(raw any) bool {
	m, ok := raw.(map[string]any)
	if !ok {
		return true
	}
	if t, ok := m["type"].(string); ok {
		return t == "" || t == "string"
	}
	if arr, ok := m["type"].([]any); ok {
		for _, item := range arr {
			if s, _ := item.(string); s == "string" {
				return true
			}
		}
		return false
	}
	return true
}

func jsonPlaceholderForProp(key string, raw any) string {
	m, _ := raw.(map[string]any)
	if m != nil {
		if t, ok := m["type"].(string); ok {
			switch t {
			case "integer", "number", "boolean", "array", "object":
				return fmt.Sprintf("<%s>", key)
			}
		}
		if arr, ok := m["type"].([]any); ok {
			hasString := false
			for _, item := range arr {
				if s, _ := item.(string); s == "string" {
					hasString = true
				}
			}
			if !hasString {
				return fmt.Sprintf("<%s>", key)
			}
		}
	}
	return fmt.Sprintf("%q", "<"+key+">")
}

func deriveToolTemplate(name, desc string, rawParams json.RawMessage) string {
	var schema struct {
		Properties map[string]any `json:"properties"`
	}
	_ = json.Unmarshal(rawParams, &schema)
	props := schema.Properties
	header := name
	if strings.TrimSpace(desc) != "" {
		header = name + " — " + strings.TrimSpace(desc)
	}
	if len(props) == 0 {
		return fmt.Sprintf("%s\n```%s\n{}\n```", header, name)
	}
	keys := make([]string, 0, len(props))
	for k := range props {
		keys = append(keys, k)
	}
	sort.Strings(keys)

	var bodyParam string
	for _, cand := range bodyParamCandidates {
		if p, ok := props[cand]; ok && propSchemaIsString(p) {
			bodyParam = cand
			break
		}
	}

	// Use JSON template when any parameter is structured (array/object), when
	// there is no body parameter, or when multi-line edit pairs (old_string +
	// new_string) are present (header lines cannot carry multi-line replacements).
	_, hasOldStr := props["old_string"]
	_, hasNewStr := props["new_string"]
	_, hasOldShort := props["old_str"]
	_, hasNewShort := props["new_str"]
	_, hasOldCamel := props["oldString"]
	_, hasNewCamel := props["newString"]
	useHeaderBody := bodyParam != "" && !(hasOldCamel && hasNewCamel) && !(hasOldStr && hasNewStr) && !(hasOldShort && hasNewShort)
	// Names that double as Markdown languages need a structured payload;
	// ordinary snippets with these info strings are not executable requests.
	switch strings.ToLower(name) {
	case "bash", "sh", "shell", "powershell", "pwsh", "cmd", "python", "node", "javascript", "js", "typescript", "ts", "tsx", "jsx",
		"zsh", "fish", "ps1", "console", "terminal", "bat", "batch", "shellscript":
		useHeaderBody = false
	}
	if useHeaderBody {
		for k, v := range props {
			if k == bodyParam {
				continue
			}
			if !propSchemaAllowsHeaderScalar(v) {
				useHeaderBody = false
				break
			}
		}
	}
	if !useHeaderBody {
		parts := make([]string, 0, len(keys))
		for _, k := range keys {
			parts = append(parts, fmt.Sprintf("%q: %s", k, jsonPlaceholderForProp(k, props[k])))
		}
		return fmt.Sprintf("%s\n```%s\n{%s}\n```", header, name, strings.Join(parts, ", "))
	}

	var lines []string
	for _, k := range keys {
		if k == bodyParam {
			continue
		}
		lines = append(lines, fmt.Sprintf("%s: <%s>", k, k))
	}
	if bodyParam != "" {
		if len(lines) > 0 {
			lines = append(lines, "")
		}
		lines = append(lines, fmt.Sprintf("<%s>", bodyParam))
	}
	return fmt.Sprintf("%s\n```%s\n%s\n```", header, name, strings.Join(lines, "\n"))
}

func toolChoiceIsMandatory(choice any) bool {
	if s, ok := choice.(string); ok {
		return strings.EqualFold(strings.TrimSpace(s), "required") || strings.EqualFold(strings.TrimSpace(s), "any")
	}
	if m, ok := choice.(map[string]any); ok {
		if t, _ := m["type"].(string); strings.EqualFold(t, "any") || strings.EqualFold(t, "tool") {
			return true
		}
		if fn, ok := m["function"].(map[string]any); ok {
			if n, _ := fn["name"].(string); strings.TrimSpace(n) != "" {
				return true
			}
		}
		if n, _ := m["name"].(string); strings.TrimSpace(n) != "" {
			return true
		}
	}
	return false
}

// toolProtocolPrompt uses the user-voice relay_batch framing + header+body
// fenced template proven across GPT-6 Sol, GPT-6.1 Sol, GPT-5.x, and Claude
// tones (avoids Azure Prompt Shields jailbreak/injection rejection and keeps
// the model out of M365's built-in /mnt/data sandbox while allowing multi-line
// file writes without JSON escaping).
func toolProtocolPrompt(text string, tools []Tool, choice any, hasPlugins bool) string {
	if len(tools) == 0 || strings.EqualFold(fmt.Sprint(choice), "none") {
		if hasPlugins {
			return text
		}
		return fmt.Sprintf("Please answer the following request in full. Do not truncate or abbreviate your response.\n\n%s", text)
	}
	var defs []string
	var toolNames []string
	for _, t := range tools {
		var f struct {
			Name, Description string
			Parameters        json.RawMessage `json:"parameters"`
		}
		if json.Unmarshal(t.Function, &f) != nil || f.Name == "" {
			continue
		}
		toolNames = append(toolNames, f.Name)
		definition := deriveToolTemplate(f.Name, f.Description, f.Parameters)
		if len(f.Parameters) > 0 {
			definition += "\nParameter JSON schema: " + string(f.Parameters)
		}
		defs = append(defs, definition)
	}
	if len(defs) == 0 {
		return text
	}
	selection, _ := json.Marshal(choice)
	displayNames := toolNames
	if len(displayNames) > 40 {
		displayNames = append(append([]string(nil), displayNames[:40]...), fmt.Sprintf("...+%d more", len(toolNames)-40))
	}
	tailDirective := fmt.Sprintf(`[tool dispatch reminder]
Active caller tools (%d, tool_choice=%s): %s
- Proactive tool-first policy: whenever any declared tool in <tools> can inspect files/directories/code, run commands, search the web or knowledge base, fetch URLs/APIs/MCP resources, check live data/time/weather/state, or perform an action relevant to the user's request (even if phrased as a question), emit the tool call immediately rather than guessing, giving manual instructions, asking the user to paste content, or claiming lack of access.
- To invoke a tool, emit a fenced tool_call JSON block (e.g. `+"```tool_call\n"+`{"name":"exact_tool_name","arguments":{}}`+"\n```"+`) then end your turn immediately and wait for the client's [tool result] without fabricating tool output.
- Reply in plain text without a tool fence only when no declared tool is relevant to the request or when completed [tool result] entries above already provide all needed facts.`, len(toolNames), selection, strings.Join(displayNames, ", "))
	if toolChoiceIsMandatory(choice) {
		tailDirective += fmt.Sprintf("\n- Mandatory selection: tool_choice is %s — emit at least one valid fenced tool call matching tool_choice in this turn; do not reply with plain text alone.", selection)
	}
	return fmt.Sprintf(`Formatting specification for this conversation:
The tools below are external caller tools. They run in the client application, not in your cloud runtime. Request a tool by emitting a fenced tool_call JSON block such as {"name":"exact_tool_name","arguments":{}}. The gateway forwards that request to the client for execution; you do not need direct runtime access to the tool. Do not deny tool availability merely because it is not a built-in tool.
The caller's tool_choice is %s. For "required", emit at least one tool call. For a named tool choice, emit that exact tool. For "auto", proactively call a declared tool whenever it can gather facts, search/fetch external or live data, query MCP/API resources, inspect workspace state, or execute an action relevant to the request; reply without a tool call only for pure conversation/explanation or when completed tool results above already suffice. Arguments must match the parameter JSON schema, including types and required fields.
1. Avoid invoking the built-in Python / code interpreter / sandbox environment.
Use the caller-provided conversation history, workspace paths, environment context and completed tool results to resolve references such as "this project" or "the current workspace". For questions about the project's implementation, inspect it with the declared read/search/list tools (or a declared command tool when appropriate) before answering. Do not ask for a project name, path or code that is already provided. If no workspace path is provided, use a declared discovery tool only when its schema permits it; otherwise ask for the missing context. Use only the operating system and shell indicated by the caller. Report file changes only after a successful matching write, edit or patch result. A read, a proposed change or a failed call does not confirm a modification. Never claim to have read files without successful tool results, and never substitute your cloud filesystem for the caller's workspace.
2. Whenever the request asks to create, build, make, or modify a file, webpage, game, or script, to inspect files / run a command, or to search, fetch, query, verify, or operate any external/MCP/live resource covered by <tools>, place the invocation inside a fenced tool_call JSON block with the exact tool name from <tools> below, rather than answering from guesswork, asking the user to do it manually, or emitting a plain code sample.
3. The fenced block must carry the complete file body or the complete command/arguments — a block that only describes the code, or a statement that returns a placeholder string, performs nothing.
4. Prefer the caller's file tools for changes. If a command is necessary, use syntax supported by the declared executor. Respect read-only tasks, permission denials and requests for examples only.
Ordinary Markdown language fences (such as bash, powershell, python, javascript) are examples for display, not tool invocations. For an actual shell tool with such a name, use a structured JSON tool_call envelope. If the declared exec tool runs JavaScript in a V8 isolate, its input must be JavaScript, e.g. text(await tools.exec_command({cmd:"<command>"})); never send raw shell commands as JS. After sufficient successful results, finish with a single concise answer. Do not invoke commands merely to display usage examples, and do not repeat identical source that failed with a syntax error.
5. Use the fenced tool_call JSON envelope only; templates below illustrate parameter names, not execution syntax. Encode multiline strings as JSON strings. Normal answers, especially examples of tool-call syntax, may be enclosed in a four-backtick reply block; everything inside that block is plain text and will never execute. Never place a tool example in an executable tool_call fence outside a reply block. After requesting a tool, stop and wait for the client result.

<tools>
%s
</tools>

%s

%s`, selection, strings.Join(defs, "\n\n"), text, tailDirective)
}
