package web

import (
	"encoding/json"
	"fmt"
	"strings"

	"m365-copilot2api/internal/chathub"
)

// responsesRequest is the OpenAI Responses API request subset supported by the gateway.
type responsesRequest struct {
	Model              string           `json:"model"`
	AccountID          string           `json:"accountId,omitempty"`
	Instructions       string           `json:"instructions,omitempty"`
	Input              any              `json:"input"`
	Tools              []map[string]any `json:"tools,omitempty"`
	ToolChoice         any              `json:"tool_choice,omitempty"`
	Stream             bool             `json:"stream,omitempty"`
	User               string           `json:"user,omitempty"`
	Reasoning          *reasoningConfig `json:"reasoning,omitempty"`
	PreviousResponseID string           `json:"previous_response_id,omitempty"`
	Conversation       string           `json:"conversation,omitempty"`
	PromptCacheKey     string           `json:"prompt_cache_key,omitempty"`
	NewConversation    bool             `json:"new_conversation,omitempty"`
	Temperature        *float64         `json:"temperature,omitempty"`
	TopP               *float64         `json:"top_p,omitempty"`
	MaxOutputTokens    *int             `json:"max_output_tokens,omitempty"`
	Metadata           *oaiMetadata     `json:"metadata,omitempty"`
}

const customExecWorkspaceInstruction = `You are operating through the caller's local OpenCode execution bridge. Never use, request, or mention Microsoft 365/Copilot native tools. The only permitted execution tool is the caller-provided custom exec tool, which can read, create, and edit any project file directly (for example via node, python, cat, or shell scripts). Never claim you lack file-editing tools — use exec to inspect and modify files directly. The executor already starts in the caller-selected project workspace. Use relative paths only; never guess, cd to, or write under /root, /workspace, /tmp, or any other absolute project path. Inspect pwd and ls before changes. Do not create files outside the current working directory. Never claim a file was created, modified, or verified until custom exec returns a successful result. After every execution, use custom exec to verify the result.`

func (r responsesRequest) openAI() (oaiReq, error) {
	o := oaiReq{Model: r.Model, AccountID: r.AccountID, Stream: r.Stream, ToolChoice: r.ToolChoice, User: r.User, PromptCacheKey: strings.TrimSpace(r.PromptCacheKey)}
	if conv := strings.TrimSpace(r.Conversation); conv != "" && !r.NewConversation {
		o.SessionKey = conv
	}
	// Forward request metadata so /v1/responses clients can use
	// metadata.copilot_temp_session, and treat new_conversation as an explicit
	// request to avoid reusing the cached conversation (issue #79).
	if r.Metadata != nil || r.NewConversation {
		m := oaiMetadata{}
		if r.Metadata != nil {
			m = *r.Metadata
		}
		if r.NewConversation {
			m.CopilotTempSession = true
		}
		o.Metadata = &m
	}
	if r.Temperature != nil {
		o.Temperature = r.Temperature
	}
	if r.TopP != nil {
		o.TopP = r.TopP
	}
	if r.MaxOutputTokens != nil {
		o.MaxCompletionTokens = r.MaxOutputTokens
	}
	if instructions := strings.TrimSpace(r.Instructions); instructions != "" {
		o.Messages = append(o.Messages, oaiMsg{Role: "system", Content: instructions})
	}
	if r.Reasoning != nil {
		o.Reasoning = r.Reasoning
		o.ReasoningEffort = r.Reasoning.Effort
	}
	extraTools := make([]map[string]any, 0, len(r.Tools))
	switch v := r.Input.(type) {
	case string:
		if v == "" {
			return o, fmt.Errorf("input required")
		}
		o.Messages = append(o.Messages, oaiMsg{Role: "user", Content: v})
	case []any:
		for _, raw := range v {
			m, ok := raw.(map[string]any)
			if !ok {
				continue
			}
			typ, _ := m["type"].(string)
			switch typ {
			case "additional_tools":
				// Codex declares its tools inside the input array as
				// {"type":"additional_tools","role":"developer","tools":[...]}
				// rather than in the top-level tools field. Without this the
				// model is never told what it can call.
				extraTools = append(extraTools, flattenAdditionalTools(m["tools"])...)
				continue
			case "function_call_progress":
				// Progress is deliberately not converted into an assistant/tool
				// message. It is transport metadata from a long-running client-side
				// executor and must not trigger a model turn or tool completion.
				if _, ok := parseToolProgress(m); !ok {
					return o, fmt.Errorf("invalid function_call_progress")
				}
				continue
			case "function_call_output":
				id, _ := m["call_id"].(string)
				if strings.TrimSpace(id) == "" {
					return o, fmt.Errorf("function_call_output missing call_id")
				}
				o.Messages = append(o.Messages, oaiMsg{Role: "tool", ToolCallID: strings.TrimSpace(id), Content: m["output"]})
			case "custom_tool_call_output":
				id, _ := m["call_id"].(string)
				if strings.TrimSpace(id) == "" {
					return o, fmt.Errorf("custom_tool_call_output missing call_id")
				}
				o.Messages = append(o.Messages, oaiMsg{Role: "tool", ToolCallID: strings.TrimSpace(id), Content: m["output"]})
			case "function_call":
				id, _ := m["call_id"].(string)
				name, _ := m["name"].(string)
				args := m["arguments"]
				if s, ok := args.(string); ok {
					var x any
					if json.Unmarshal([]byte(s), &x) == nil {
						args = x
					}
				}
				tc := map[string]any{"id": id, "type": "function", "function": map[string]any{"name": name, "arguments": mustJSON(args)}}
				appendResponsesAssistantToolCall(&o.Messages, tc)
			case "custom_tool_call":
				id, _ := m["call_id"].(string)
				name, _ := m["name"].(string)
				input, _ := m["input"].(string)
				tc := map[string]any{"id": id, "type": "custom", "function": map[string]any{"name": name, "arguments": mustJSON(map[string]any{"input": input})}}
				appendResponsesAssistantToolCall(&o.Messages, tc)
			default:
				role, _ := m["role"].(string)
				if role == "" {
					role = "user"
				}
				// Responses input items use input_text/input_image/input_file/
				// input_audio blocks. Keep the blocks intact so flattenPromptMessages
				// can extract every attachment into the ChatHub payload.
				content := m["content"]
				if content == nil {
					content = []any{m}
				}
				o.Messages = append(o.Messages, oaiMsg{Role: role, Content: content})
			}
		}
	default:
		return o, fmt.Errorf("input must be string or array")
	}
	if len(extraTools) > 0 {
		r.Tools = append(extraTools, r.Tools...)
	}
	hasCustomExec := false
	for _, t := range r.Tools {
		typ, _ := t["type"].(string)
		name, _ := t["name"].(string)
		if typ == "custom" && name == "exec" {
			hasCustomExec = true
			break
		}
	}
	for _, t := range r.Tools {
		typ, _ := t["type"].(string)
		name, _ := t["name"].(string)
		if hasCustomExec && !(typ == "custom" && name == "exec") {
			continue
		}
		f := map[string]any{"name": t["name"], "description": t["description"], "parameters": t["parameters"]}
		if typ == "custom" {
			// ChatHub accepts JSON function arguments while Codex custom tools
			// (exec, apply_patch, etc.) accept a raw input string. Preserve the
			// distinction in Tool.Type and bridge the input through a single string field.
			f["parameters"] = map[string]any{"type": "object", "properties": map[string]any{"input": map[string]any{"type": "string"}}, "required": []string{"input"}, "additionalProperties": false}
		} else if typ != "function" {
			continue
		}
		b, _ := json.Marshal(f)
		o.Tools = append(o.Tools, chathub.Tool{Type: typ, Function: b})
	}
	if hasCustomExec {
		o.Messages = append([]oaiMsg{{Role: "system", Content: customExecWorkspaceInstruction}}, o.Messages...)
	}
	return o, nil
}

// flattenAdditionalTools normalises the tool list Codex sends inside an
// additional_tools item. Codex groups its tools under a namespace entry such as
// {"type":"namespace","name":"functions","tools":[...]}, so the leaf tools have
// to be lifted out before the gateway can declare them upstream.
func flattenAdditionalTools(list any) []map[string]any {
	items, ok := list.([]any)
	if !ok {
		return nil
	}
	var out []map[string]any
	for _, item := range items {
		t, ok := item.(map[string]any)
		if !ok {
			continue
		}
		if typ, _ := t["type"].(string); typ == "namespace" {
			out = append(out, flattenAdditionalTools(t["tools"])...)
			continue
		}
		out = append(out, t)
	}
	return out
}

type anthropicMessage struct {
	Role    string `json:"role"`
	Content any    `json:"content"`
}
type anthropicTool struct {
	Name        string         `json:"name"`
	Description string         `json:"description,omitempty"`
	InputSchema map[string]any `json:"input_schema"`
}
type anthropicRequest struct {
	Model         string             `json:"model"`
	System        any                `json:"system,omitempty"`
	Messages      []anthropicMessage `json:"messages"`
	Tools         []anthropicTool    `json:"tools,omitempty"`
	ToolChoice    any                `json:"tool_choice,omitempty"`
	Thinking      map[string]any     `json:"thinking,omitempty"`
	Stream        bool               `json:"stream,omitempty"`
	MaxTokens     int                `json:"max_tokens,omitempty"`
	StopSequences []string           `json:"stop_sequences,omitempty"`
	Metadata      map[string]any     `json:"metadata,omitempty"`
}

func appendResponsesAssistantToolCall(msgs *[]oaiMsg, tc map[string]any) {
	if n := len(*msgs); n > 0 && (*msgs)[n-1].Role == "assistant" {
		(*msgs)[n-1].ToolCalls = append((*msgs)[n-1].ToolCalls, tc)
		return
	}
	*msgs = append(*msgs, oaiMsg{Role: "assistant", ToolCalls: []map[string]any{tc}})
}

func anthropicImageBlockToOAI(b map[string]any) (map[string]any, bool) {
	source, _ := b["source"].(map[string]any)
	if source == nil {
		return nil, false
	}
	srcType, _ := source["type"].(string)
	switch srcType {
	case "base64":
		data, _ := source["data"].(string)
		media, _ := source["media_type"].(string)
		if data != "" {
			if media == "" {
				media = "application/octet-stream"
			}
			return map[string]any{
				"type":      "input_image",
				"image_url": "data:" + media + ";base64," + data,
			}, true
		}
	case "url":
		u, _ := source["url"].(string)
		if u != "" {
			return map[string]any{
				"type":      "input_image",
				"image_url": u,
			}, true
		}
	}
	return nil, false
}

func normalizeAnthropicToolResultContent(raw any, isError bool) any {
	prefix := ""
	if isError {
		prefix = "[tool_error]\n"
	}
	switch v := raw.(type) {
	case nil:
		return strings.TrimSuffix(prefix, "\n")
	case string:
		if prefix != "" && !strings.HasPrefix(v, "[tool_error]") {
			return prefix + v
		}
		return v
	case []any:
		var textBuf strings.Builder
		var parts []any
		hasMedia := false
		if prefix != "" {
			textBuf.WriteString(prefix)
			parts = append(parts, map[string]any{"type": "text", "text": prefix})
		}
		for _, item := range v {
			bm, ok := item.(map[string]any)
			if !ok {
				continue
			}
			switch bm["type"] {
			case "text":
				if t, _ := bm["text"].(string); t != "" {
					if textBuf.Len() > len(prefix) {
						textBuf.WriteByte('\n')
					}
					textBuf.WriteString(t)
					parts = append(parts, map[string]any{"type": "text", "text": t})
				}
			case "image":
				if img, ok := anthropicImageBlockToOAI(bm); ok {
					hasMedia = true
					parts = append(parts, img)
				}
			}
		}
		if hasMedia {
			return parts
		}
		return textBuf.String()
	default:
		if prefix != "" {
			return prefix + mustJSON(v)
		}
		return v
	}
}

func (r anthropicRequest) openAI() (oaiReq, error) {
	o := oaiReq{Model: r.Model, Stream: r.Stream}
	if r.Metadata != nil {
		if uid, ok := r.Metadata["user_id"].(string); ok && strings.TrimSpace(uid) != "" {
			o.User = strings.TrimSpace(uid)
		}
		if sid, ok := r.Metadata["session_id"].(string); ok && strings.TrimSpace(sid) != "" {
			o.PromptCacheKey = "anthsess:" + strings.TrimSpace(sid)
		}
		if temp, ok := r.Metadata["copilot_temp_session"].(bool); ok && temp {
			o.Metadata = &oaiMetadata{CopilotTempSession: true}
		}
	}
	if r.Thinking != nil {
		if tType, _ := r.Thinking["type"].(string); tType == "enabled" || tType == "adaptive" {
			effort := "medium"
			if budget, ok := r.Thinking["budget_tokens"].(float64); ok && budget >= 8000 {
				effort = "high"
			}
			o.ReasoningEffort = effort
			o.Reasoning = &reasoningConfig{Effort: effort}
		}
	}
	if r.MaxTokens > 0 {
		mt := r.MaxTokens
		o.MaxCompletionTokens = &mt
	}
	if len(r.StopSequences) > 0 {
		o.Stop = r.StopSequences
	}
	if r.System != nil {
		o.Messages = append(o.Messages, oaiMsg{Role: "system", Content: r.System})
	}
	for _, m := range r.Messages {
		if s, ok := m.Content.(string); ok {
			o.Messages = append(o.Messages, oaiMsg{Role: m.Role, Content: s})
			continue
		}
		blocks, ok := m.Content.([]any)
		if !ok {
			return o, fmt.Errorf("invalid anthropic content")
		}
		var text []any
		var calls []map[string]any
		var reasoningBuf strings.Builder
		for _, raw := range blocks {
			b, ok := raw.(map[string]any)
			if !ok {
				continue
			}
			typ, _ := b["type"].(string)
			switch typ {
			case "thinking":
				if th, _ := b["thinking"].(string); th != "" {
					reasoningBuf.WriteString(th)
				}
			case "text":
				text = append(text, b)
			case "image":
				if img, ok := anthropicImageBlockToOAI(b); ok {
					text = append(text, img)
				}
			case "tool_use":
				calls = append(calls, map[string]any{"id": b["id"], "type": "function", "function": map[string]any{"name": b["name"], "arguments": mustJSON(b["input"])}})
			case "tool_result":
				if len(text) > 0 {
					o.Messages = append(o.Messages, oaiMsg{Role: m.Role, Content: text})
					text = nil
				}
				id, _ := b["tool_use_id"].(string)
				isErr, _ := b["is_error"].(bool)
				o.Messages = append(o.Messages, oaiMsg{Role: "tool", ToolCallID: id, Content: normalizeAnthropicToolResultContent(b["content"], isErr)})
			}
		}
		if len(text) > 0 || len(calls) > 0 {
			o.Messages = append(o.Messages, oaiMsg{Role: m.Role, Content: text, ToolCalls: calls, ReasoningContent: reasoningBuf.String()})
		}
	}
	for _, t := range r.Tools {
		f := map[string]any{"name": t.Name, "description": t.Description, "parameters": t.InputSchema}
		b, _ := json.Marshal(f)
		o.Tools = append(o.Tools, chathub.Tool{Type: "function", Function: b})
	}
	switch c := r.ToolChoice.(type) {
	case string:
		switch strings.ToLower(strings.TrimSpace(c)) {
		case "auto":
			o.ToolChoice = "auto"
		case "any", "required":
			o.ToolChoice = "required"
		case "none":
			o.ToolChoice = "none"
		}
	case map[string]any:
		switch c["type"] {
		case "auto":
			o.ToolChoice = "auto"
		case "any":
			o.ToolChoice = "required"
		case "none":
			o.ToolChoice = "none"
		case "tool":
			o.ToolChoice = map[string]any{"type": "function", "function": map[string]any{"name": c["name"]}}
		}
	}
	return o, nil
}
