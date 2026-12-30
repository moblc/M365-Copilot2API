package web

import (
	"encoding/json"
	"fmt"
	"m365-copilot2api/internal/chathub"
	"regexp"
	"strconv"
	"strings"

	"github.com/google/uuid"
)

type detectedToolCall struct {
	ID        string          `json:"id"`
	Type      string          `json:"type"`
	Name      string          `json:"name"`
	Arguments json.RawMessage `json:"arguments"`
}

func toolType(name string, tools []map[string]any) string {
	for _, t := range tools {
		f, _ := t["function"].(map[string]any)
		if n, _ := f["name"].(string); n == name {
			if typ, _ := t["type"].(string); typ != "" {
				return typ
			}
		}
	}
	return "function"
}

func allowedToolNames(tools []map[string]any) map[string]bool {
	out := map[string]bool{}
	for _, t := range tools {
		if f, ok := t["function"].(map[string]any); ok {
			if n, ok := f["name"].(string); ok && n != "" {
				out[n] = true
			}
		}
	}
	return out
}

type rejectedToolCall struct {
	Name   string
	Reason string
}

// coerceStringForSchema converts a stringified scalar or JSON literal (produced
// by header: value fenced templates or LLM stringification) into the non-string
// type declared in the property's JSON schema. It never converts non-strings
// into strings, preserving strict type validation for string fields.
func coerceStringForSchema(raw string, propSchema map[string]any) (any, bool) {
	types := schemaPrimaryTypes(propSchema)
	if len(types) == 0 {
		return nil, false
	}
	for _, t := range types {
		if t == "string" {
			return nil, false
		}
	}
	trimmed := strings.TrimSpace(raw)
	if schemaAllowsNull(propSchema) && (trimmed == "" || strings.EqualFold(trimmed, "null") || strings.EqualFold(trimmed, "none")) {
		return nil, true
	}
	for _, t := range types {
		switch t {
		case "boolean":
			if strings.EqualFold(trimmed, "true") {
				return true, true
			}
			if strings.EqualFold(trimmed, "false") {
				return false, true
			}
		case "integer":
			if i, err := strconv.ParseInt(trimmed, 10, 64); err == nil {
				return float64(i), true
			}
		case "number":
			if f, err := strconv.ParseFloat(trimmed, 64); err == nil {
				return f, true
			}
		case "array":
			var arr []any
			if json.Unmarshal([]byte(trimmed), &arr) == nil {
				return arr, true
			}
		case "object":
			var obj map[string]any
			if json.Unmarshal([]byte(trimmed), &obj) == nil {
				return obj, true
			}
		}
	}
	return nil, false
}

var toolArgumentAliases = [][]string{
	{"input", "command", "cmd", "code", "script"},
	{"input", "patchText", "patch_text", "patch"},
	{"file_path", "path", "filePath", "filepath", "filename", "file", "target_file"},
	{"content", "contents", "text", "body", "data"},
	{"oldString", "old_string", "old_str", "old", "search", "target"},
	{"newString", "new_string", "new_str", "new", "replace", "replacement"},
	{"replaceAll", "replace_all"},
	{"skill", "skill_name", "name"},
	{"query", "q", "search_query", "keyword", "keywords"},
	{"pattern", "regex", "regexp", "glob"},
	{"url", "uri", "link", "href"},
	{"workdir", "workDir", "cwd", "workingDirectory", "working_directory", "directory", "dir"},
}

// normalizeToolArgsForSchema maps common synonymous command/patch argument keys
// (e.g. "command"/"cmd"/"patch" -> "input") when a tool's schema requires one
// specific key, coerces stringified scalars/JSON from fenced templates, fills
// defaults/nullable required fields (OpenAI strict mode / Pydantic / Zod), and
// strips undeclared keys when additionalProperties is false.
func normalizeToolArgsForSchema(args map[string]any, fn map[string]any) bool {
	if args == nil || fn == nil {
		return false
	}
	params, ok := fn["parameters"].(map[string]any)
	if !ok || params == nil {
		return false
	}
	props, _ := params["properties"].(map[string]any)
	if props == nil {
		return false
	}
	changed := false
	for _, group := range toolArgumentAliases {
		var targetKey string
		for _, k := range group {
			if _, declared := props[k]; declared {
				targetKey = k
				break
			}
		}
		if targetKey == "" {
			continue
		}
		if _, alreadySet := args[targetKey]; alreadySet {
			continue
		}
		for _, k := range group {
			if k == targetKey {
				continue
			}
			if val, exists := args[k]; exists && val != nil {
				if _, isDeclared := props[k]; !isDeclared {
					args[targetKey] = val
					delete(args, k)
					changed = true
					break
				}
			}
		}
	}
	requiredSet := map[string]bool{}
	if reqList, ok := params["required"].([]any); ok {
		for _, rawReq := range reqList {
			if reqKey, _ := rawReq.(string); reqKey != "" {
				requiredSet[reqKey] = true
			}
		}
	}
	// Strip null values passed for optional non-nullable properties (e.g.
	// {"offset": null} on an optional integer parameter), and coerce stringified
	// non-string values produced by fenced header: value templates.
	for k, val := range args {
		propSchema, declared := props[k].(map[string]any)
		if val == nil {
			if !declared || (!requiredSet[k] && !schemaAllowsNull(propSchema)) {
				delete(args, k)
				changed = true
			}
			continue
		}
		if !declared {
			continue
		}
		if s, isStr := val.(string); isStr {
			if coerced, ok := coerceStringForSchema(s, propSchema); ok {
				if coerced == nil && !requiredSet[k] && !schemaAllowsNull(propSchema) {
					delete(args, k)
				} else {
					args[k] = coerced
				}
				changed = true
				continue
			}
		}
		if subObj, isMap := val.(map[string]any); isMap {
			if normalizeToolArgsForSchema(subObj, map[string]any{"parameters": propSchema}) {
				args[k] = subObj
				changed = true
			}
		}
	}
	// Fill defaults, nullable strict-mode fields, and non-semantic metadata
	// fields (such as "description" on Bash/shell tools) when omitted by the model.
	for reqKey := range requiredSet {
		if _, exists := args[reqKey]; exists {
			continue
		}
		if propSchema, ok := props[reqKey].(map[string]any); ok {
			if defVal, hasDef := propSchema["default"]; hasDef {
				args[reqKey] = defVal
				changed = true
				continue
			}
			if schemaAllowsNull(propSchema) {
				args[reqKey] = nil
				changed = true
				continue
			}
		}
		if strings.EqualFold(reqKey, "description") && len(args) > 0 {
			args[reqKey] = "Execute tool action"
			changed = true
		}
	}
	if ap, ok := params["additionalProperties"].(bool); ok && !ap {
		for k := range args {
			if _, declared := props[k]; !declared {
				delete(args, k)
				changed = true
			}
		}
	}
	return changed
}

// validateDetectedToolCalls is the final trust boundary before a model-selected
// call is serialized to the client. ChatHub/native events and model-generated
// routing text are both untrusted: an undeclared name such as "unknown_tool"
// must never escape to Claude Code, Codex, or another local tool runner.
func validateDetectedToolCalls(calls []detectedToolCall, tools []map[string]any, choice any) ([]detectedToolCall, []rejectedToolCall) {
	valid := make([]detectedToolCall, 0, len(calls))
	rejected := make([]rejectedToolCall, 0)
	allowed := allowedToolNames(tools)
	for _, call := range calls {
		if resolved, ok := resolveDeclaredToolName(call.Name, allowed); ok {
			call.Name = resolved
		}
		fn := toolFunction(call.Name, tools)
		if fn == nil {
			rejected = append(rejected, rejectedToolCall{Name: call.Name, Reason: "tool was not declared by the client"})
			continue
		}
		if !toolChoiceAllows(choice, call.Name) {
			rejected = append(rejected, rejectedToolCall{Name: call.Name, Reason: "tool_choice does not allow this tool"})
			continue
		}
		// Both native streams and stored events may wrap an argument object
		// in a JSON string. Unwrap only an object, never arbitrary text.
		if len(call.Arguments) > 0 && call.Arguments[0] == '"' {
			var raw string
			if json.Unmarshal(call.Arguments, &raw) == nil && strings.HasPrefix(strings.TrimSpace(raw), "{") {
				call.Arguments = json.RawMessage(raw)
			}
		}
		args := map[string]any{}
		if len(call.Arguments) == 0 || string(call.Arguments) == "null" {
			call.Arguments = json.RawMessage(`{}`)
		} else if err := json.Unmarshal(call.Arguments, &args); err != nil {
			rejected = append(rejected, rejectedToolCall{Name: call.Name, Reason: "arguments are not a JSON object"})
			continue
		}
		if normalizeToolArgsForSchema(args, fn) {
			if b, err := json.Marshal(args); err == nil {
				call.Arguments = b
			}
		}
		if err := schemaValid(args, fn); err != nil {
			rejected = append(rejected, rejectedToolCall{Name: call.Name, Reason: err.Error()})
			continue
		}
		if codexRawShellInput(fn, args) {
			rejected = append(rejected, rejectedToolCall{Name: call.Name, Reason: "JavaScript executor requires JS, not raw shell commands"})
			continue
		}
		if call.ID == "" {
			call.ID = callID(call.Name, string(call.Arguments), len(valid))
		}
		if call.Type == "" {
			call.Type = toolType(call.Name, tools)
		}
		valid = append(valid, call)
	}
	return valid, rejected
}

// Catch unambiguously shell-style source sent to Codex's JS executor, even
// when supplied in an explicit native/JSON call. Do not rewrite or execute
// it automatically; the model must select valid JS for an actual tool call.
var rawShellStart = regexp.MustCompile(`(?i)^\s*(?:cd|javac|java|ls|dir|git|go|npm|npx|python3?|pip3?|curl|wget|mkdir|touch|cat|Get-[a-z]+|Set-[a-z]+)[ \t]+\S`)

func codexRawShellInput(fn, args map[string]any) bool {
	desc, _ := fn["description"].(string)
	input, _ := args["input"].(string)
	return strings.Contains(desc, "V8 isolate") && strings.Contains(desc, "tools.exec_command") && rawShellStart.MatchString(input)
}

func toolChoiceRequiresCall(choice any) bool {
	if mode, ok := choice.(string); ok {
		return mode == "required"
	}
	if selection, ok := choice.(map[string]any); ok {
		if selection["type"] == "allowed_tools" {
			return selection["mode"] == "required"
		}
		if function, ok := selection["function"].(map[string]any); ok {
			name, _ := function["name"].(string)
			return name != ""
		}
		name, _ := selection["name"].(string)
		return name != ""
	}
	return false
}

func toolChoiceAllows(choice any, name string) bool {
	if choice == nil {
		return true
	}
	if s, ok := choice.(string); ok {
		return s != "none" && (s != "required" || name != "")
	}
	if m, ok := choice.(map[string]any); ok {
		if m["type"] == "allowed_tools" {
			items, _ := m["tools"].([]any)
			for _, raw := range items {
				if t, ok := raw.(map[string]any); ok {
					if n, _ := t["name"].(string); n == name {
						return true
					}
					if fn, ok := t["function"].(map[string]any); ok {
						if n, _ := fn["name"].(string); n == name {
							return true
						}
					}
				}
			}
			return false
		}
		if m["type"] == "none" {
			return false
		}
		if f, ok := m["function"].(map[string]any); ok {
			n, _ := f["name"].(string)
			return n == name
		}
		if n, ok := m["name"].(string); ok {
			return n == name
		}
	}
	return true
}

// callID returns a globally unique tool call id. Content hashes previously
// collided when the same tool+arguments was invoked again (duplicate tool call
// id errors from clients), so uniqueness must not depend on call content.
func callID(name, args string, index int) string {
	return "call_" + strings.ReplaceAll(uuid.NewString(), "-", "")
}

var xmlToolTagPairs = [][2]string{
	{"<m365-tool-call>", "</m365-tool-call>"},
	{"<tool_call>", "</tool_call>"},
	{"<tool_calls>", "</tool_calls>"},
	{"<function_call>", "</function_call>"},
}

func extractToolCalls(text string, tools []map[string]any, choice any) ([]detectedToolCall, bool) {
	allowed := allowedToolNames(tools)
	var out []detectedToolCall
	for _, pair := range xmlToolTagPairs {
		openTag, closeTag := pair[0], pair[1]
		remaining := text
		for {
			start := strings.Index(remaining, openTag)
			if start < 0 {
				break
			}
			end := strings.Index(remaining[start:], closeTag)
			if end < 0 {
				break
			}
			end += start
			content := strings.TrimSpace(remaining[start+len(openTag) : end])
			remaining = remaining[end+len(closeTag):]
			if content == "" {
				continue
			}
			var raw any
			_ = json.Unmarshal([]byte(content), &raw)
			if calls := coerceToolCallValue(raw, content, tools, allowed, choice, len(out)); len(calls) > 0 {
				out = append(out, calls...)
			}
		}
	}
	return out, len(out) > 0
}

func validateToolResult(messages []oaiMsg, known map[string]bool) error {
	for _, m := range messages {
		if m.Role == "tool" {
			if m.ToolCallID == "" {
				return fmt.Errorf("tool_call_id required")
			}
			if len(known) > 0 && !known[m.ToolCallID] {
				return fmt.Errorf("unknown tool_call_id: %s", m.ToolCallID)
			}
		}
	}
	return nil
}

var toolRefusalPatterns = []string{
	"tools are not available",
	"tool is not available",
	"no access to the tool",
	"not actually registered",
	"not actually available",
	"not available in this session",
	"cannot directly access your local",
	"can't directly access your local",
	"don't have access to your local",
	"do not have access to your local",
	"cannot access your local file",
	"can't access your local file",
	"cannot execute commands on your",
	"cannot browse external",
	"don't have real-time access",
	"do not have real-time access",
	"工具不可用",
	"工具未暴露",
	"无法直接访问您的本地",
	"无法直接访问你的本地",
	"无法访问您的本地",
	"无法访问你的本地",
	"无法直接读取本地",
	"无法直接执行命令",
	"没有权限访问您的本地",
	"无法直接查询实时",
	"无法联网查询实时",
	"无法获取实时天气",
}

func isToolRefusal(text string) bool {
	if len(text) >= 1200 || strings.Contains(text, "```") {
		return false
	}
	low := strings.ReplaceAll(strings.ToLower(text), "\u2019", "'")
	if strings.Contains(low, "tool") && (strings.Contains(low, "don't have access") || strings.Contains(low, "do not have access")) {
		return true
	}
	for _, p := range toolRefusalPatterns {
		if strings.Contains(low, strings.ToLower(p)) {
			return true
		}
	}
	return false
}

func isContentPolicyBlock(text string) bool {
	return chathub.IsContentPolicyBlock(text)
}

func isImageLimitNotice(text string) bool {
	t := strings.ToLower(text)
	return strings.Contains(t, "无法生成更多图像") || strings.Contains(t, "unable to generate more images")
}

var sandboxHallucinationPatterns = []string{
	"I can run that for you",
	"I'll run that",
	"let me run that",
	"let me execute",
	"running in sandbox",
	"executing in sandbox",
	"code interpreter",
	"python sandbox",
	"sandbox environment",
	"/mnt/data",
	"linux container",
	"linux sandbox",
	"cloud sandbox",
	"execution environment has changed",
	"cannot access the Windows path",
	"only provides Linux",
	"只提供 Linux 容器",
	"no Windows execution",
	"don't have a Windows",
	"cannot execute on Windows",
	"no execution channel",
	"没有 Windows 执行通道",
	"没有执行通道",
	"cannot run commands on",
	"don't have command execution",
	"无法执行命令",
	"执行环境已经切换",
	"I don't have SSH access tools",
	"I don't have any tools",
	"none of which can reach",
}

func isSandboxHallucination(text string) bool {
	low := strings.ToLower(text)
	for _, p := range sandboxHallucinationPatterns {
		if strings.Contains(low, strings.ToLower(p)) {
			return true
		}
	}
	return false
}
