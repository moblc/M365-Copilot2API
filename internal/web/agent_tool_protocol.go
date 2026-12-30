package web

import (
	"encoding/json"
	"strings"
)

// agentToolDecision separates the answer channel from the execution channel.
// Ordinary Markdown, bare JSON and CALL_TOOL examples are never interpreted
// as tool calls by the answer path. Legacy named fences are accepted only
// when the entire turn consists of declared tool fences.
type agentToolDecision struct {
	Text      string
	Calls     []detectedToolCall
	Malformed bool
}

type protocolBlock struct {
	start, end int
	info, body string
	closed     bool
}

// Scan top-level Markdown blocks, respecting longer fences and nested fences.
// Never look inside a display block for executable markers.
func agentBlocks(text string) []protocolBlock {
	var out []protocolBlock
	for pos := 0; pos < len(text); {
		next := strings.IndexByte(text[pos:], '\n')
		if next < 0 {
			next = len(text) - pos
		} else {
			next++
		}
		rawLine := strings.TrimRight(text[pos:pos+next], "\r\n")
		line := strings.TrimSpace(rawLine)
		if len(rawLine)-len(strings.TrimLeft(rawLine, " ")) >= 4 || strings.HasPrefix(rawLine, "\t") {
			pos += next
			continue
		}
		marker := "`"
		if strings.HasPrefix(line, "~~~") {
			marker = "~"
		}
		ticks := strings.TrimLeft(line, marker)
		n := len(line) - len(ticks)
		if n < 3 || strings.Contains(ticks, marker) {
			pos += next
			continue
		}
		info := strings.TrimSpace(ticks)
		if marker == "~" {
			info = "display:" + info
		}
		start, bodyStart := pos, pos+next
		pos = bodyStart
		block := protocolBlock{start: start, end: len(text), info: info}
		for pos < len(text) {
			lineLen := strings.IndexByte(text[pos:], '\n')
			if lineLen < 0 {
				lineLen = len(text) - pos
			} else {
				lineLen++
			}
			raw := strings.TrimSpace(text[pos : pos+lineLen])
			if len(raw) >= n && strings.Trim(raw, marker) == "" {
				block.body = strings.TrimSuffix(strings.TrimSuffix(text[bodyStart:pos], "\n"), "\r")
				block.end = pos + lineLen
				block.closed = true
				pos = block.end
				break
			}
			pos += lineLen
		}
		out = append(out, block)
	}
	return out
}

func explicitToolFence(info string) bool {
	return info == "tool_call" || info == "tool_calls" || info == "m365-tool-call"
}

func parseAgentAnswer(text string, tools []map[string]any, choice any) agentToolDecision {
	d := agentToolDecision{Text: text}
	if len(tools) == 0 || normalizedToolChoiceMode(choice) == "none" {
		return d
	}
	blocks := agentBlocks(text)
	allowed := allowedToolNames(tools)
	// A legacy named fence is only a call when it is the whole response.
	// A JSON/JS/etc. code block is always ordinary display text.
	legacyOnly := len(blocks) > 0
	pos := 0
	for _, b := range blocks {
		_, declared := resolveDeclaredToolName(b.info, allowed)
		if strings.TrimSpace(text[pos:b.start]) != "" || !declared || languageFence[strings.ToLower(b.info)] || isToolEnvelopeInfoString(b.info) || b.info == "reply" {
			legacyOnly = false
		}
		pos = b.end
	}
	if strings.TrimSpace(text[pos:]) != "" {
		legacyOnly = false
	}
	var prose strings.Builder
	pos = 0
	for _, b := range blocks {
		prose.WriteString(text[pos:b.start])
		pos = b.end
		info := strings.ToLower(b.info)
		if info == "reply" && b.closed {
			prose.WriteString(b.body)
			if b.end > 0 && text[b.end-1] == '\n' {
				prose.WriteByte('\n')
			}
			continue
		}
		if explicitToolFence(info) {
			calls, ok := parseExplicitCalls(b.body, tools, choice)
			if !b.closed || !ok {
				d.Malformed = true
				continue
			}
			d.Calls = append(d.Calls, calls...)
			continue
		}
		if legacyOnly {
			if !b.closed {
				d.Malformed = true
				continue
			}
			calls := fencedToolCalls(text[b.start:b.end], tools, choice)
			if len(calls) == 0 {
				d.Malformed = true
			}
			d.Calls = append(d.Calls, calls...)
			continue
		}
		prose.WriteString(text[b.start:b.end])
	}
	prose.WriteString(text[pos:])
	d.Text = prose.String()
	if d.Malformed {
		d.Calls = nil
	}
	return d
}

// The explicit envelope is deliberately small: every element must name a
// declared tool and carry explicit arguments. Reject whole malformed batches.
func parseExplicitCalls(body string, tools []map[string]any, choice any) ([]detectedToolCall, bool) {
	var v any
	if json.Unmarshal([]byte(body), &v) != nil {
		return nil, false
	}
	var items []any
	switch t := v.(type) {
	case []any:
		items = t
	case map[string]any:
		for _, key := range []string{"calls", "tool_calls"} {
			if a, ok := t[key].([]any); ok {
				items = a
				break
			}
		}
		if items == nil {
			items = []any{t}
		}
	default:
		return nil, false
	}
	if len(items) == 0 {
		return nil, false
	}
	allowed := allowedToolNames(tools)
	out := make([]detectedToolCall, 0, len(items))
	for _, item := range items {
		m, ok := item.(map[string]any)
		if !ok {
			return nil, false
		}
		name, _ := m["name"].(string)
		if name == "" {
			if fn, ok := m["function"].(map[string]any); ok {
				name, _ = fn["name"].(string)
				m = fn
			}
		}
		if !allowed[name] || !toolChoiceAllows(choice, name) {
			return nil, false
		}
		args, exists := m["arguments"]
		if !exists && toolType(name, tools) == "custom" {
			if in, ok := m["input"].(string); ok {
				args = map[string]any{"input": in}
				exists = true
			}
		}
		if !exists {
			return nil, false
		}
		if raw, ok := args.(string); ok {
			var obj map[string]any
			if json.Unmarshal([]byte(raw), &obj) != nil {
				return nil, false
			}
			args = obj
		}
		obj, ok := args.(map[string]any)
		if !ok || obj == nil {
			return nil, false
		}
		b, _ := json.Marshal(obj)
		out = append(out, detectedToolCall{ID: callID(name, string(b), len(out)), Name: name, Type: toolType(name, tools), Arguments: b})
	}
	valid, rejected := validateDetectedToolCalls(out, tools, choice)
	return valid, len(rejected) == 0 && len(valid) == len(items)
}
