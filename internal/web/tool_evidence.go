package web

import (
	"encoding/json"
	"regexp"
	"strings"
)

type toolResultStatus string

const (
	toolResultUnknown   toolResultStatus = "unknown"
	toolResultSucceeded toolResultStatus = "succeeded"
	toolResultFailed    toolResultStatus = "failed"
)

// Recognize only transport metadata and well-known executor status prefixes.
// Tool stdout can contain arbitrary source code, compiler diagnostics, or
// words like "exception" without the execution itself having failed.
var leadingExitStatus = regexp.MustCompile(`(?i)^(?:process\s+(?:exited|finished)\s+with\s+code|exit\s*(?:code|status)?)\s*[:=]?\s*(-?\d+)\b`)
var leadingFailureStatus = regexp.MustCompile(`(?i)^(?:\[tool_error\]|script failed\b|error(?:\s|:|$)|failed(?:\s|:|$)|failure(?:\s|:|$)|explicit error\b|permission denied\b|user (?:denied|rejected|cancelled|canceled)\b|different explicit error\b)`)

func structuredToolStatus(v any) toolResultStatus {
	m, ok := v.(map[string]any)
	if !ok {
		return toolResultUnknown
	}
	status := toolResultUnknown
	for _, k := range []string{"is_error", "isError"} {
		if b, ok := m[k].(bool); ok {
			if b {
				return toolResultFailed
			}
			status = toolResultSucceeded
		}
	}
	for _, k := range []string{"success", "ok"} {
		if b, ok := m[k].(bool); ok {
			if !b {
				return toolResultFailed
			}
			status = toolResultSucceeded
		}
	}
	for _, k := range []string{"exit_code", "exitCode", "exit_status"} {
		switch n := m[k].(type) {
		case float64:
			if n != 0 {
				return toolResultFailed
			}
			status = toolResultSucceeded
		case int:
			if n != 0 {
				return toolResultFailed
			}
			status = toolResultSucceeded
		}
	}
	return status
}

func classifyToolResult(content any, isError *bool) toolResultStatus {
	if isError != nil && *isError {
		return toolResultFailed
	}
	if s := structuredToolStatus(content); s != toolResultUnknown {
		return s
	}
	raw := strings.TrimSpace(contentToString(content))
	var obj any
	if json.Unmarshal([]byte(raw), &obj) == nil {
		if s := structuredToolStatus(obj); s != toolResultUnknown {
			return s
		}
	}
	first, _, _ := strings.Cut(raw, "\n")
	if m := leadingExitStatus.FindStringSubmatch(first); len(m) == 2 {
		if m[1] == "0" {
			return toolResultSucceeded
		}
		return toolResultFailed
	}
	if leadingFailureStatus.MatchString(first) {
		return toolResultFailed
	}
	if first == "Script completed" {
		// The outer executor finished; nested subprocess metadata may still
		// indicate failure. An empty acknowledgement is not file proof.
		if _, body, ok := strings.Cut(raw, "\nOutput:\n"); ok && json.Unmarshal([]byte(strings.TrimSpace(body)), &obj) == nil {
			if s := structuredToolStatus(obj); s != toolResultUnknown {
				return s
			}
		}
		return toolResultSucceeded
	}
	if isError != nil && !*isError {
		return toolResultSucceeded
	}
	return toolResultUnknown
}
