package web

import (
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"os"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/google/uuid"
)

type toolEvidence struct {
	ID                string           `json:"id"`
	Name              string           `json:"name"`
	Arguments         string           `json:"arguments"`
	Result            string           `json:"result"`
	Failed            bool             `json:"failed"`
	Received          bool             `json:"received"`
	Status            toolResultStatus `json:"status,omitempty"`
	resultFingerprint string
}

type meteringSnapshot struct {
	MeterError         string         `json:"meterError,omitempty"`
	HasAccess          bool           `json:"hasAccess"`
	RemainingAllowance map[string]int `json:"remainingAllowance,omitempty"`
	Timestamp          time.Time      `json:"timestamp"`
}

type agentLedger struct {
	Completed           []toolEvidence     `json:"completed"`
	Pending             []toolEvidence     `json:"pending"`
	ToolRounds          int                `json:"tool_rounds"`
	RepeatedCall        bool               `json:"repeated_call"`
	RepeatedFailure     bool               `json:"repeated_failure"`
	RepetitionSignature string             `json:"repetition_signature,omitempty"`
	StuckLoop           bool               `json:"stuck_loop"`
	Metering            []meteringSnapshot `json:"metering,omitempty"`
}

var unsupportedSuccess = regexp.MustCompile(`(?i)\b(installed|created|written|executed|ran|started|deployed|deleted|verified|completed|succeeded|successful(?:ly)?)\b`)

func compactToolResult(s string, limit int) string {
	s = strings.TrimSpace(s)
	if limit < 200 {
		limit = 200
	}
	if len(s) <= limit {
		return s
	}
	head := limit / 3
	tail := limit - head - 80
	if tail < 80 {
		tail = 80
	}
	for head > 0 && !utf8.RuneStart(s[head]) {
		head--
	}
	for tail > 0 && !utf8.RuneStart(s[len(s)-tail]) {
		tail--
	}
	return s[:head] + fmt.Sprintf("\n... [truncated %d bytes] ...\n", len(s)-head-tail) + s[len(s)-tail:]
}

// scopedCallID returns a globally unique tool call id. The scope parameters
// are kept for signature compatibility with callers that pass per-turn
// context; the id itself must not depend on call content or scope text,
// otherwise repeating the same tool+arguments across turns collides
// (duplicate tool call id errors from clients).
func scopedCallID(name, args string, index int, scope string) string {
	return "call_" + uuid.NewString()
}
func buildAgentLedger(messages []oaiMsg) agentLedger {
	calls := map[string]toolEvidence{}
	order := []string{}
	for _, m := range messages {
		if m.Role == "assistant" {
			for _, raw := range m.ToolCalls {
				id, _ := raw["id"].(string)
				fn, _ := raw["function"].(map[string]any)
				name, _ := fn["name"].(string)
				args := fmt.Sprint(fn["arguments"])
				if id != "" {
					calls[id] = toolEvidence{ID: id, Name: name, Arguments: args}
					order = append(order, id)
				}
			}
		}
		if m.Role == "tool" {
			if e, ok := calls[m.ToolCallID]; ok {
				raw := contentToString(m.Content)
				e.Result = compactToolResult(raw, 4000)
				e.Received = true
				e.Status = classifyToolResult(m.Content, m.ToolIsError)
				e.Failed = e.Status == toolResultFailed
				e.resultFingerprint = fmt.Sprintf("%x", sha256.Sum256([]byte(raw)))
				calls[m.ToolCallID] = e
			}
		}
	}
	l := agentLedger{}
	seenCall := map[string]int{}
	var lastCallSig string
	consecutiveSameCall := 0
	var consecutiveFailureSignature string
	consecutiveFailures := 0
	for _, id := range order {
		e := calls[id]
		l.ToolRounds++
		sig := e.Name + "\x00" + canonicalToolArguments(e.Arguments)
		seenCall[sig]++
		if sig+"\x00"+e.resultFingerprint == lastCallSig {
			consecutiveSameCall++
		} else {
			lastCallSig = sig + "\x00" + e.resultFingerprint
			consecutiveSameCall = 1
		}
		if seenCall[sig] >= 3 {
			l.RepeatedCall = true
			l.RepetitionSignature = sig
		}
		if consecutiveSameCall >= 5 {
			l.StuckLoop = true
		}
		if !e.Received {
			l.Pending = append(l.Pending, e)
		} else {
			l.Completed = append(l.Completed, e)
			if e.Failed {
				fs := e.Name + "\x00" + canonicalToolArguments(e.Arguments)
				if fs == consecutiveFailureSignature {
					consecutiveFailures++
				} else {
					consecutiveFailureSignature = fs
					consecutiveFailures = 1
				}
				if consecutiveFailures >= 3 {
					l.RepeatedFailure = true
					l.RepetitionSignature = fs
				}
				if consecutiveFailures >= 5 {
					l.StuckLoop = true
				}
			} else {
				consecutiveFailureSignature = ""
				consecutiveFailures = 0
				l.RepeatedFailure = false
			}
		}
	}
	return l
}
func normalizeFailure(s string) string {
	s = strings.ToLower(s)
	s = regexp.MustCompile(`\d+`).ReplaceAllString(s, "#")
	if len(s) > 500 {
		cut := 500
		for cut > 0 && cut < len(s) && !utf8.RuneStart(s[cut]) {
			cut--
		}
		s = s[:cut]
	}
	return s
}
func (l agentLedger) RouterContext() string {
	type compact struct {
		Completed    []toolEvidence `json:"completed"`
		Pending      []toolEvidence `json:"pending"`
		RepeatedCall bool           `json:"repeated_call"`
	}
	b, _ := json.Marshal(compact{l.Completed, l.Pending, l.RepeatedCall})
	hint := "Use only this compact evidence. Completed calls have returned results (even if empty). A result marked unknown is not proof of success or failure. Avoid repeating mutations already completed; repeat reads/tests when the workspace changes or results need confirmation."
	if l.RepeatedFailure {
		hint += " The same call failed repeatedly; change strategy instead of retrying unchanged."
	}
	return hint + "\nEVIDENCE_LEDGER: " + string(b)
}
func canonicalToolArguments(s string) string {
	s = strings.TrimSpace(s)
	var v any
	if json.Unmarshal([]byte(s), &v) == nil {
		b, _ := json.Marshal(v)
		return string(b)
	}
	return s
}

func (l agentLedger) hasCompleted(name, args string) bool {
	want := canonicalToolArguments(args)
	for _, e := range l.Completed {
		if e.Name == name && canonicalToolArguments(e.Arguments) == want {
			return true
		}
	}
	return false
}
func filterCompletedCalls(calls []detectedToolCall, l agentLedger) []detectedToolCall {
	out := calls[:0]
	for _, c := range calls {
		if !l.hasCompleted(c.Name, string(c.Arguments)) {
			out = append(out, c)
		}
	}
	return out
}

// Replaying identical source that already failed to parse cannot repair it.
// Leave other failures (e.g. transient I/O, changing test state) retryable.
func filterSyntaxFailedCalls(calls []detectedToolCall, l agentLedger) ([]detectedToolCall, int) {
	out := calls[:0]
	blocked := 0
	for _, c := range calls {
		repeated := false
		for _, e := range l.Completed {
			// Distinguish failure to parse the executor's own JS from a
			// successful executor reporting a compiler/parser error in a
			// project file. The latter may be fixed and tested again.
			result := strings.ToLower(strings.ReplaceAll(e.Result, "\r\n", "\n"))
			if e.Failed && strings.HasPrefix(result, "script failed\n") &&
				strings.Contains(result, "\nscript error:\nsyntaxerror:") &&
				e.Name == c.Name && canonicalToolArguments(e.Arguments) == canonicalToolArguments(string(c.Arguments)) {
				repeated = true
				break
			}
		}
		if repeated {
			blocked++
		} else {
			out = append(out, c)
		}
	}
	return out, blocked
}
func recordMetering(l *agentLedger, meterError string, hasAccess bool, remaining map[string]int) {
	if l == nil {
		return
	}
	snap := meteringSnapshot{
		MeterError:         meterError,
		HasAccess:          hasAccess,
		RemainingAllowance: remaining,
		Timestamp:          time.Now(),
	}
	l.Metering = append(l.Metering, snap)
}

func (l agentLedger) CanContinue(maxRounds int) error {
	if maxRounds <= 0 {
		maxRounds = 32
	}
	if l.ToolRounds >= maxRounds {
		return fmt.Errorf("tool round limit reached: %d", maxRounds)
	}
	if l.StuckLoop {
		return fmt.Errorf("stuck tool loop detected: same call and result repeated without progress")
	}

	if len(l.Pending) > 0 {
		return fmt.Errorf("pending tool results must be returned before another turn")
	}
	return nil
}
func maxToolRounds() int {
	if raw, ok := os.LookupEnv("M365_MAX_TOOL_ROUNDS"); ok {
		if n, e := strconv.Atoi(strings.TrimSpace(raw)); e == nil && n > 0 && n <= 512 {
			return n
		}
		return 32
	}
	if n := currentSettings().MaxToolRounds; n > 0 && n <= 512 {
		return n
	}
	return 32
}
func activeMessages(messages []oaiMsg) []oaiMsg {
	last := -1
	for i, m := range messages {
		if m.Role == "user" {
			txt, _ := parseContent(m.Content)
			cleanTxt, _ := extractHarnessContextFromUser(txt)
			if cleanTxt != "" {
				last = i
			}
		}
	}
	if last <= 0 {
		return messages
	}
	return messages[last:]
}
func completionEvidenceAllows(answer string, l agentLedger) bool {
	if len(l.Pending) > 0 {
		return false
	}
	if !unsupportedSuccess.MatchString(answer) {
		return true
	}
	for _, e := range l.Completed {
		if !e.Failed {
			return true
		}
	}
	return false
}
func completedCallIDs(l agentLedger) []string {
	o := make([]string, 0, len(l.Completed))
	for _, e := range l.Completed {
		o = append(o, e.ID)
	}
	sort.Strings(o)
	return o
}

// Only block an immediately repeated successful mutation; a later read or test
// may be necessary, and an intervening change invalidates old observations.
func filterImmediateRepeatedMutations(calls []detectedToolCall, l agentLedger) []detectedToolCall {
	if len(l.Completed) == 0 {
		return calls
	}
	last := l.Completed[len(l.Completed)-1]
	direct, shell := fileTool(last.Name)
	if last.Failed || (!direct && !(shell && shellMutation.MatchString(last.Arguments))) {
		return calls
	}
	if last.Status != toolResultSucceeded && !editSuccess.MatchString(last.Result) {
		return calls
	}
	out := calls[:0]
	for _, c := range calls {
		if c.Name != last.Name || canonicalToolArguments(string(c.Arguments)) != canonicalToolArguments(last.Arguments) {
			out = append(out, c)
		}
	}
	return out
}

func filterImmediatePlannerRepeats(calls []detectedToolCall, l agentLedger) []detectedToolCall {
	if len(l.Completed) == 0 {
		return calls
	}
	last := l.Completed[len(l.Completed)-1]
	if last.Failed {
		return calls
	}
	out := calls[:0]
	for _, c := range calls {
		if c.Name != last.Name || canonicalToolArguments(string(c.Arguments)) != canonicalToolArguments(last.Arguments) {
			out = append(out, c)
		}
	}
	return out
}

func filterVerifiedPatchRepeats(calls []detectedToolCall, l agentLedger) []detectedToolCall {
	out := calls[:0]
	for _, c := range calls {
		var args map[string]any
		_ = json.Unmarshal(c.Arguments, &args)
		input, _ := args["input"].(string)
		if (len(codexCreatedFiles(input)) > 0 || strings.Contains(input, "m365_file_check:checks")) && l.hasCompleted(c.Name, string(c.Arguments)) {
			continue
		}
		out = append(out, c)
	}
	return out
}
