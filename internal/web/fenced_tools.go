package web

import (
	"encoding/json"
	"fmt"
	"regexp"
	"strings"
)

var fencedToolCall = regexp.MustCompile("(?s)```([A-Za-z0-9_.:/-]+)\\s*\\n(.*?)\\n```")

// Language fences are display code, not an execution protocol. Even when
// the caller declares a tool called Bash, a raw bash example is ambiguous;
// use an explicit JSON invocation or a non-language tool-name fence instead.
var languageFence = map[string]bool{
	"bash": true, "sh": true, "shell": true, "powershell": true, "pwsh": true,
	"cmd": true, "python": true, "node": true, "javascript": true, "js": true,
	"typescript": true, "ts": true, "tsx": true, "jsx": true,
	"zsh": true, "fish": true, "ps1": true, "console": true, "terminal": true,
	"bat": true, "batch": true, "shellscript": true,
}

// resolveDeclaredToolName maps a model-emitted fence info-string (such as
// "write_file", "write", "read_file", "edit_file", or case variants like
// "write" vs "Write") to the exact tool name declared by the client.
func resolveDeclaredToolName(name string, allowed map[string]bool) (string, bool) {
	name = strings.TrimSpace(name)
	if allowed[name] {
		return name, true
	}
	low := strings.ToLower(name)
	for declared := range allowed {
		if strings.ToLower(declared) == low {
			return declared, true
		}
	}
	// Strip model-fabricated namespace prefixes (e.g. "functions.read_file",
	// "default_api:read_file", "multi_tool_use.read_file") when the caller
	// declared the bare tool name (or vice versa for MCP tools).
	for _, prefix := range []string{"functions.", "multi_tool_use.", "default_api:", "default_api.", "tools.", "tool:"} {
		if strings.HasPrefix(low, prefix) {
			stripped := name[len(prefix):]
			if allowed[stripped] {
				return stripped, true
			}
			sLow := strings.ToLower(stripped)
			for declared := range allowed {
				if strings.ToLower(declared) == sLow {
					return declared, true
				}
			}
			low = sLow
		}
	}
	aliasGroups := [][]string{
		{"write", "write_file", "create_file", "write_to_file", "save_file", "file_write"},
		{"read", "read_file", "view_file", "cat_file", "file_read"},
		{"edit", "edit_file", "str_replace", "replace_in_file", "file_edit", "str_replace_editor"},
		{"patch", "apply_patch", "applypatch"},
		{"shell", "bash", "sh", "exec_command", "run_command", "run_shell_command"},
		{"glob", "find_files", "list_files", "list_dir"},
		{"grep", "search_files", "ripgrep"},
		{"skill", "load_skill", "use_skill"},
		{"web_search", "search_web", "websearch"},
		{"web_fetch", "fetch_url", "webfetch"},
	}
	for _, group := range aliasGroups {
		inGroup := false
		for _, g := range group {
			if low == g {
				inGroup = true
				break
			}
		}
		if !inGroup {
			continue
		}
		match := ""
		for declared := range allowed {
			for _, g := range group {
				if strings.EqualFold(declared, g) {
					if match != "" {
						return "", false
					}
					match = declared
				}
			}
		}
		return match, match != ""
	}
	return "", false
}

// scanTopLevelFences extracts outermost ```info\n...\n``` blocks with nesting
// awareness (ported from cramt/m365-copilot-proxy fenced.ts), so a tool block
// whose file/code body itself contains ``` fences is not prematurely cut off.
type scannedFence struct {
	info string
	body string
}

func scanTopLevelFences(text string) []scannedFence {
	var out []scannedFence
	lines := strings.Split(text, "\n")
	depth := 0
	curInfo := ""
	var bodyLines []string
	for _, rawLine := range lines {
		line := strings.TrimRight(rawLine, "\r")
		trimmed := strings.TrimSpace(line)
		if strings.HasPrefix(trimmed, "```") {
			rest := strings.TrimSpace(trimmed[3:])
			if depth == 0 {
				if !strings.Contains(rest, "`") {
					depth = 1
					curInfo = strings.Fields(rest + " _")[0]
					if curInfo == "_" {
						curInfo = ""
					}
					bodyLines = nil
					continue
				}
			} else if rest == "" {
				depth--
				if depth == 0 {
					out = append(out, scannedFence{info: curInfo, body: strings.Join(bodyLines, "\n")})
					curInfo = ""
					bodyLines = nil
					continue
				}
			} else if !strings.Contains(rest, "`") && len(strings.Fields(rest)) == 1 {
				depth++
			}
		}
		if depth > 0 {
			bodyLines = append(bodyLines, line)
		}
	}
	return out
}

// coerceToolCallEnvelope extracts a tool call from a JSON envelope of shape
// {"name": "<tool>", "arguments": {...}} or OpenAI nested
// {"type": "function", "function": {"name": "<tool>", "arguments": ...}}.
func coerceToolCallEnvelope(obj map[string]any, tools []map[string]any, allowed map[string]bool, choice any, idx int) (detectedToolCall, bool) {
	if obj == nil {
		return detectedToolCall{}, false
	}
	var rawName string
	var nestedFn map[string]any
	if fnObj, ok := obj["function"].(map[string]any); ok {
		nestedFn = fnObj
		if s, ok := fnObj["name"].(string); ok && strings.TrimSpace(s) != "" {
			rawName = strings.TrimSpace(s)
		}
	}
	if rawName == "" {
		for _, k := range []string{"name", "tool", "tool_name", "function"} {
			if s, ok := obj[k].(string); ok && strings.TrimSpace(s) != "" {
				rawName = strings.TrimSpace(s)
				break
			}
		}
	}
	if rawName == "" {
		return detectedToolCall{}, false
	}
	resolved, ok := resolveDeclaredToolName(rawName, allowed)
	if !ok || !toolChoiceAllows(choice, resolved) {
		return detectedToolCall{}, false
	}
	var argsVal any
	if nestedFn != nil {
		for _, k := range []string{"arguments", "parameters", "input", "args"} {
			if v, exists := nestedFn[k]; exists && v != nil {
				argsVal = v
				break
			}
		}
	}
	if argsVal == nil {
		for _, k := range []string{"arguments", "parameters", "input", "args"} {
			if v, exists := obj[k]; exists && v != nil {
				argsVal = v
				break
			}
		}
	}
	var argsMap map[string]any
	switch av := argsVal.(type) {
	case map[string]any:
		argsMap = av
	case string:
		trimmed := strings.TrimSpace(av)
		if trimmed == "" {
			argsMap = map[string]any{}
		} else if json.Unmarshal([]byte(trimmed), &argsMap) != nil {
			b, typ := buildShellToolArgs(resolved, tools, av, nil)
			return detectedToolCall{ID: callID(resolved, string(b), idx), Type: typ, Name: resolved, Arguments: b}, true
		}
	default:
		argsMap = map[string]any{}
		for k, v := range obj {
			if k != "name" && k != "tool" && k != "tool_name" && k != "function" && k != "type" && k != "id" && k != "index" {
				argsMap[k] = v
			}
		}
	}
	if fn := toolFunction(resolved, tools); fn != nil {
		normalizeToolArgsForSchema(argsMap, fn)
	}
	b, _ := json.Marshal(argsMap)
	return detectedToolCall{ID: callID(resolved, string(b), idx), Type: toolType(resolved, tools), Name: resolved, Arguments: b}, true
}

func isToolEnvelopeInfoString(lowName string) bool {
	switch lowName {
	case "", "json", "jsonc", "tool_call", "tool_calls", "tool-call", "tool-calls",
		"tool", "tools", "function_call", "function_calls", "call_tool":
		return true
	}
	return false
}

func coerceToolCallValue(v any, raw string, tools []map[string]any, allowed map[string]bool, choice any, startIdx int) []detectedToolCall {
	var out []detectedToolCall
	switch tv := v.(type) {
	case map[string]any:
		for _, listKey := range []string{"tool_calls", "calls", "functions"} {
			if arr, ok := tv[listKey].([]any); ok && len(arr) > 0 {
				for _, item := range arr {
					if m, ok := item.(map[string]any); ok {
						if call, ok := coerceToolCallEnvelope(m, tools, allowed, choice, startIdx+len(out)); ok {
							out = append(out, call)
						}
					}
				}
				if len(out) > 0 {
					return out
				}
			}
		}
		if call, ok := coerceToolCallEnvelope(tv, tools, allowed, choice, startIdx); ok {
			return []detectedToolCall{call}
		}
	case []any:
		for _, item := range tv {
			if m, ok := item.(map[string]any); ok {
				if call, ok := coerceToolCallEnvelope(m, tools, allowed, choice, startIdx+len(out)); ok {
					out = append(out, call)
				}
			}
		}
		return out
	}
	// Support NDJSON (multiple JSON objects separated by newlines in one fence).
	if v == nil && strings.Contains(raw, "{") {
		for _, rawLine := range strings.Split(raw, "\n") {
			line := strings.TrimSpace(rawLine)
			if !strings.HasPrefix(line, "{") || !strings.HasSuffix(line, "}") {
				continue
			}
			var obj map[string]any
			if json.Unmarshal([]byte(line), &obj) == nil {
				if call, ok := coerceToolCallEnvelope(obj, tools, allowed, choice, startIdx+len(out)); ok {
					out = append(out, call)
				}
			}
		}
	}
	return out
}

func declaredWriteTool(tools []map[string]any) (string, string, string) {
	for _, t := range tools {
		fn, _ := t["function"].(map[string]any)
		if fn == nil {
			continue
		}
		name, _ := fn["name"].(string)
		low := strings.ToLower(name)
		if low != "write_file" && low != "write" && low != "create_file" && low != "write_to_file" && low != "save_file" {
			continue
		}
		params, _ := fn["parameters"].(map[string]any)
		props, _ := params["properties"].(map[string]any)
		pathKey, contentKey := "", ""
		for _, pk := range []string{"path", "file_path", "filePath", "filepath", "filename", "file", "target_file"} {
			if _, ok := props[pk]; ok {
				pathKey = pk
				break
			}
		}
		for _, ck := range []string{"content", "contents", "text", "body", "code", "data"} {
			if _, ok := props[ck]; ok {
				contentKey = ck
				break
			}
		}
		if pathKey != "" && contentKey != "" {
			return name, pathKey, contentKey
		}
	}
	return "", "", ""
}

var filenameHintPattern = regexp.MustCompile(`(?i)\b([A-Za-z0-9_./\\-]+\.(?:html|htm|js|ts|tsx|jsx|py|css|json|md|txt))\b`)

var headerFileLinePattern = regexp.MustCompile(`^(?:path|file_path|filepath|filename|file):[ \t]*([^\r\n]+)\r?\n\r?\n([\s\S]+)$`)

// buildShellToolArgs constructs the JSON arguments for a shell-like or custom
// execution tool according to the parameter names declared in its schema
// ("input" for Codex custom exec, "cmd" for exec_command, or "command" by default).
func buildShellToolArgs(toolName string, tools []map[string]any, cmd string, extra map[string]any) ([]byte, string) {
	if m := headerFileLinePattern.FindStringSubmatch(strings.TrimSpace(cmd)); len(m) == 3 {
		targetFile := strings.Trim(strings.TrimSpace(m[1]), `"'`)
		fileBody := strings.TrimRight(m[2], "\r\n")
		if targetFile != "" && fileBody != "" && !strings.ContainsAny(targetFile, "\"'`$&|;<>") {
			delim := "EOF_M365_FILE"
			if dir := strings.LastIndexAny(targetFile, "/\\"); dir > 0 {
				dirPath := strings.ReplaceAll(targetFile[:dir], "\\", "/")
				cmd = "mkdir -p \"" + dirPath + "\" && cat > \"" + strings.ReplaceAll(targetFile, "\\", "/") + "\" <<'" + delim + "'\n" + fileBody + "\n" + delim
			} else {
				cmd = "cat > \"" + targetFile + "\" <<'" + delim + "'\n" + fileBody + "\n" + delim
			}
		}
	}
	fn := toolFunction(toolName, tools)
	typ := toolType(toolName, tools)
	key := "command"
	if fn != nil {
		if params, ok := fn["parameters"].(map[string]any); ok {
			if props, ok := params["properties"].(map[string]any); ok {
				for _, cand := range []string{"command", "cmd", "input", "code", "script", "body", "text"} {
					if _, exists := props[cand]; exists {
						key = cand
						break
					}
				}
				if len(props) == 1 {
					for k := range props {
						key = k
					}
				}
			}
		}
	}
	payload := map[string]any{key: cmd}
	// Keep caller metadata even for strict schemas. Normalization below
	// maps aliases and discards undeclared keys when the schema requires it.
	for _, k := range []string{"timeout", "workdir", "workDir", "working_directory", "workingDirectory", "cwd", "description", "background"} {
		if extra[k] != nil && k != key {
			payload[k] = extra[k]
		}
	}
	if fn != nil {
		normalizeToolArgsForSchema(payload, fn)
	}
	b, _ := json.Marshal(payload)
	return b, typ
}

var bodyParamOrder = []string{
	"content", "contents", "command", "cmd", "code", "body", "script", "text", "input", "patchText", "patch_text", "patch", "query", "data",
}

// matchDeclaredPropKey resolves a header key written by the model (e.g. "path")
// to the property name declared in the tool's schema (e.g. "file_path").
func matchDeclaredPropKey(key string, props map[string]any) (string, bool) {
	if _, ok := props[key]; ok {
		return key, true
	}
	low := strings.ToLower(key)
	for k := range props {
		if strings.ToLower(k) == low {
			return k, true
		}
	}
	for _, group := range toolArgumentAliases {
		for _, alias := range group {
			if !strings.EqualFold(alias, key) {
				continue
			}
			for _, candidate := range group {
				if _, ok := props[candidate]; ok {
					return candidate, true
				}
			}
		}
	}
	return "", false
}

// parseHeaderBodyToolArgs parses the escaping-free fenced tool format:
//
//	path: D:\test_projects\m365\snake\snake.html
//
//	<!DOCTYPE html>
//	...
//
// according to the tool's declared JSON schema properties.
func parseHeaderBodyToolArgs(toolName string, tools []map[string]any, raw string) (map[string]any, bool) {
	fn := toolFunction(toolName, tools)
	if fn == nil {
		return nil, false
	}
	params, _ := fn["parameters"].(map[string]any)
	if params == nil {
		return nil, false
	}
	props, _ := params["properties"].(map[string]any)
	if len(props) == 0 {
		return nil, false
	}
	var bodyParam string
	for _, cand := range bodyParamOrder {
		if _, ok := props[cand]; ok {
			bodyParam = cand
			break
		}
	}
	if bodyParam == "" && len(props) == 1 {
		for k := range props {
			bodyParam = k
		}
	}
	raw = strings.TrimPrefix(raw, "\r\n")
	raw = strings.TrimPrefix(raw, "\n")
	lines := strings.Split(raw, "\n")
	out := map[string]any{}
	i := 0
	for ; i < len(lines); i++ {
		line := strings.TrimRight(lines[i], "\r")
		if strings.TrimSpace(line) == "" {
			i++
			break
		}
		colon := strings.IndexByte(line, ':')
		if colon <= 0 {
			break
		}
		key := strings.TrimSpace(line[:colon])
		val := strings.TrimSpace(line[colon+1:])
		mappedKey, ok := matchDeclaredPropKey(key, props)
		if !ok {
			break
		}
		val = strings.Trim(val, `"'`)
		out[mappedKey] = val
	}
	rest := strings.TrimRight(strings.Join(lines[i:], "\n"), "\r\n")
	if bodyParam != "" {
		if _, already := out[bodyParam]; !already && (len(out) > 0 || len(props) == 1) {
			out[bodyParam] = rest
		} else if already && rest != "" {
			out[bodyParam] = fmt.Sprint(out[bodyParam]) + "\n" + rest
		}
	}
	if len(out) == 0 {
		return nil, false
	}
	return out, true
}

func fencedToolCalls(text string, tools []map[string]any, choice any) []detectedToolCall {
	allowed := allowedToolNames(tools)
	var out []detectedToolCall
	fences := scanTopLevelFences(text)
	if len(fences) == 0 {
		for _, m := range fencedToolCall.FindAllStringSubmatch(text, -1) {
			fences = append(fences, scannedFence{info: m[1], body: m[2]})
		}
	}
	for _, f := range fences {
		name := f.info
		args := strings.TrimSpace(f.body)
		var v any
		_ = json.Unmarshal([]byte(args), &v)
		lowName := strings.ToLower(name)
		// 1) Universal ```tool_call / ```tool_calls / ```json envelope (single object, array, wrapper, or NDJSON).
		if isToolEnvelopeInfoString(lowName) && !allowed[name] {
			if calls := coerceToolCallValue(v, args, tools, allowed, choice, len(out)); len(calls) > 0 {
				out = append(out, calls...)
				continue
			}
			continue
		}
		// 2) Language-tagged blocks are examples unless they contain a
		// structured argument object for a declared tool (or its known alias).
		// Never translate PowerShell/Bash/JS samples into a different executor.
		if languageFence[lowName] {
			if _, ok := v.(map[string]any); !ok {
				continue
			}
		}
		// 3) Tool-named fenced block (exact, case-insensitive, or synonymous match).
		resolvedName, isAllowed := resolveDeclaredToolName(name, allowed)
		if !isAllowed || !toolChoiceAllows(choice, resolvedName) {
			continue
		}
		name = resolvedName
		if v == nil {
			if hb, ok := parseHeaderBodyToolArgs(name, tools, f.body); ok {
				if fn := toolFunction(name, tools); fn != nil {
					normalizeToolArgsForSchema(hb, fn)
				}
				b, _ := json.Marshal(hb)
				out = append(out, detectedToolCall{ID: callID(name, string(b), len(out)), Type: toolType(name, tools), Name: name, Arguments: b})
				continue
			}
			if toolType(name, tools) == "custom" && args != "" {
				b, _ := json.Marshal(map[string]any{"input": args})
				out = append(out, detectedToolCall{ID: callID(name, string(b), len(out)), Type: "custom", Name: name, Arguments: b})
				continue
			}
			// Zero-argument tool invoked via an empty named fence (```get_time\n```).
			if args == "" {
				emptyArgs := map[string]any{}
				if fn := toolFunction(name, tools); fn != nil {
					normalizeToolArgsForSchema(emptyArgs, fn)
				}
				b, _ := json.Marshal(emptyArgs)
				out = append(out, detectedToolCall{ID: callID(name, string(b), len(out)), Type: toolType(name, tools), Name: name, Arguments: b})
			}
			continue
		}
		if obj, ok := v.(map[string]any); ok {
			if call, ok := coerceToolCallEnvelope(obj, tools, allowed, choice, len(out)); ok {
				out = append(out, call)
				continue
			}
			if fn := toolFunction(name, tools); fn != nil {
				normalizeToolArgsForSchema(obj, fn)
				v = obj
			}
		}
		b, _ := json.Marshal(v)
		out = append(out, detectedToolCall{ID: callID(name, string(b), len(out)), Type: toolType(name, tools), Name: name, Arguments: b})
	}
	return out
}
