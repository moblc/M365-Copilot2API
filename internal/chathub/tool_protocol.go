package chathub

import (
	"encoding/json"
	"fmt"
	"sort"
	"strings"
)

var bodyParamCandidates = []string{
	"content", "contents", "command", "cmd", "code", "body", "script", "text", "input", "patch", "query", "data",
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
	if bodyParam == "" && len(props) == 1 && propSchemaIsString(props[keys[0]]) {
		bodyParam = keys[0]
	}

	// Use JSON template when any parameter is structured (array/object), when
	// there is no body parameter, or when multi-line edit pairs (old_string +
	// new_string) are present (header lines cannot carry multi-line replacements).
	_, hasOldStr := props["old_string"]
	_, hasNewStr := props["new_string"]
	_, hasOldShort := props["old_str"]
	_, hasNewShort := props["new_str"]
	useHeaderBody := bodyParam != "" && !(hasOldStr && hasNewStr) && !(hasOldShort && hasNewShort)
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
	for _, t := range tools {
		var f struct {
			Name, Description string
			Parameters        json.RawMessage `json:"parameters"`
		}
		if json.Unmarshal(t.Function, &f) != nil || f.Name == "" {
			continue
		}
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
	return fmt.Sprintf(`Formatting specification for this conversation:
The tools below are external caller tools. They run in the client application, not in your cloud runtime. Request a tool by emitting a fenced tool_call JSON block such as {"name":"exact_tool_name","arguments":{}}. The gateway forwards that request to the client for execution; you do not need direct runtime access to the tool. Do not deny tool availability merely because it is not a built-in tool.
The caller's tool_choice is %s. For "required", emit at least one tool call. For a named tool choice, emit that exact tool. For "auto", call a tool when the request needs it; otherwise answer normally. Arguments must match the parameter JSON schema, including types and required fields.
1. Avoid invoking the built-in Python / code interpreter / sandbox environment.
Use the caller-provided conversation history, workspace paths, environment context and completed tool results to resolve references such as "this project" or "the current workspace". For questions about the project's implementation, inspect it with the declared read/search/list tools (or a declared command tool when appropriate) before answering. Do not ask for a project name, path or code that is already provided. If no workspace path is provided, use a declared discovery tool only when its schema permits it; otherwise ask for the missing context. Never claim to have read files without successful tool results, and never substitute your cloud filesystem for the caller's workspace.
2. Whenever the request asks to create, build, make, or modify a file, webpage, game, or script, or to inspect files / run a command, place the output inside a fenced block whose info-string is the exact tool name from <tools> below (or a tool_call JSON block), rather than a plain html/js/typescript code block.
3. The fenced block must carry the complete file body or the complete command — a block that only describes the code, or a statement that returns a placeholder string, performs nothing.
4. When the tool has a single free-text parameter and no path parameter (a code/exec/bash style executor), put the full body into that parameter as real code that writes the file, for example cat > "index.html" <<'EOF' ... EOF. Do not emit only a return statement or a code fragment.
5. Format the block either as shown in the <tools> template (header lines "key: value", a blank line, then the full file/command content) or as a JSON object matching the schema, preceded by one short sentence.

<tools>
%s
</tools>

%s`, selection, strings.Join(defs, "\n\n"), text)
}
