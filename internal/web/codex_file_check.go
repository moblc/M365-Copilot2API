package web

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"path"
	"regexp"
	"strings"
)

// Codex's JS executor may successfully return an empty object from
// tools.apply_patch. That is an acknowledgement, not evidence of file content.
// Recognize only simple, literal apply_patch invocations (not arbitrary JS),
// and check the intended new file contents via the same declared executor.
var (
	codexPatchVariable = regexp.MustCompile(`(?s)^\s*(?:const|let)\s+([A-Za-z_$][A-Za-z0-9_$]*)\s*=\s*("(?:\\.|[^"\\])*")\s*;\s*text\(\s*await\s+tools\.apply_patch\(\s*([A-Za-z_$][A-Za-z0-9_$]*)\s*\)\s*\)\s*;?\s*$`)
	codexPatchInline   = regexp.MustCompile(`(?s)^\s*text\(\s*await\s+tools\.apply_patch\(\s*("(?:\\.|[^"\\])*")\s*\)\s*\)\s*;?\s*$`)
	codexScriptOutput  = regexp.MustCompile(`^Script completed\r?\nWall time [0-9]+(?:\.[0-9]+)? seconds\r?\nOutput:\r?\n`)
	codexShell         = regexp.MustCompile(`(?i)<shell>\s*(powershell|pwsh|bash|zsh|sh)\s*</shell>`)
	safeCheckPath      = regexp.MustCompile(`^[\pL\pN_./ -]+$`)
	checkDigest        = regexp.MustCompile(`(?im)^([a-f0-9]{64})(?:[ \t]+[^\r\n]+)?\r?$`)
)

type codexNewFile struct {
	path, content string
}

func codexOutput(s string) (string, bool) {
	s = strings.TrimSpace(s)
	m := codexScriptOutput.FindStringIndex(s)
	if m == nil {
		return "", false
	}
	return strings.TrimSpace(s[m[1]:]), true
}

func codexEmptyPatchResult(e toolEvidence) bool {
	out, ok := codexOutput(e.Result)
	return !e.Failed && ok && out == "{}"
}

func codexCreatedFiles(input string) []codexNewFile {
	if len(input) > 1<<20 {
		return nil
	}
	var literal string
	if m := codexPatchVariable.FindStringSubmatch(input); len(m) == 4 && m[1] == m[3] {
		literal = m[2]
	} else if m := codexPatchInline.FindStringSubmatch(input); len(m) == 2 {
		literal = m[1]
	}
	var patch string
	if literal == "" || json.Unmarshal([]byte(literal), &patch) != nil {
		return nil
	}
	lines := strings.Split(strings.TrimSpace(strings.ReplaceAll(patch, "\r\n", "\n")), "\n")
	if len(lines) < 3 || lines[0] != "*** Begin Patch" || lines[len(lines)-1] != "*** End Patch" {
		return nil
	}
	var files []codexNewFile
	seen := map[string]bool{}
	var content strings.Builder
	for _, line := range lines[1 : len(lines)-1] {
		if strings.HasPrefix(line, "*** Add File: ") {
			if len(files) > 0 {
				files[len(files)-1].content = content.String()
				content.Reset()
			}
			name := strings.ReplaceAll(strings.TrimPrefix(line, "*** Add File: "), "\\", "/")
			// Never manufacture commands for absolute paths, traversal, shell
			// metacharacters or ambiguous path names. Only read the same target.
			if len(name) > 240 || !safeCheckPath.MatchString(name) || name != strings.TrimSpace(name) ||
				strings.HasPrefix(name, "/") || name == "." || name == ".." ||
				strings.HasPrefix(name, "../") || path.Clean(name) != name || seen[name] || len(files) >= 8 {
				return nil
			}
			seen[name] = true
			files = append(files, codexNewFile{path: name})
		} else if strings.HasPrefix(line, "+") && len(files) > 0 {
			content.WriteString(line[1:])
			content.WriteByte('\n')
		} else {
			// Update/delete/move or nonliteral patches need different evidence.
			return nil
		}
	}
	if len(files) > 0 {
		files[len(files)-1].content = content.String()
	}
	return files
}

func codexCheckCall(e toolEvidence, files []codexNewFile, active []oaiMsg, tools []map[string]any, choice any) *detectedToolCall {
	if len(files) == 0 || len(active) == 0 || !toolChoiceAllows(choice, e.Name) {
		return nil
	}
	fn := toolFunction(e.Name, tools)
	desc, _ := fn["description"].(string)
	if !strings.Contains(desc, "tools.exec_command") || !strings.Contains(desc, "V8 isolate") {
		return nil
	}
	// Use only the shell explicitly supplied by this caller. No default OS.
	raw, _ := parseContent(active[0].Content)
	var shell string
	for _, block := range envContextBlockPattern.FindAllString(raw, -1) {
		if m := codexShell.FindStringSubmatch(block); len(m) == 2 {
			shell = strings.ToLower(m[1])
		}
	}
	if shell == "" {
		return nil
	}
	cmds := make([]string, 0, len(files))
	for _, f := range files {
		if shell == "powershell" || shell == "pwsh" {
			cmds = append(cmds, "(Get-FileHash -LiteralPath './"+f.path+"' -Algorithm SHA256 -ErrorAction Stop).Hash")
		} else {
			// Both GNU and BSD environments are supported without guessing
			// which SHA-256 utility is installed.
			cmds = append(cmds, "if command -v sha256sum; then sha256sum -- './"+f.path+"'; else shasum -a 256 -- './"+f.path+"'; fi")
		}
	}
	input := "const checks = []; for (const cmd of " + mustJSON(cmds) +
		") { const r = await tools.exec_command({cmd, max_output_tokens:256}); checks.push({exit_code:r.exit_code,output:r.output}); } text({m365_file_check:checks});"
	args := mustJSON(map[string]any{"input": input})
	valid, _ := validateDetectedToolCalls([]detectedToolCall{{Name: e.Name, Arguments: json.RawMessage(args)}}, tools, choice)
	if len(valid) != 1 {
		return nil
	}
	return &valid[0]
}

func digestMatches(content, output string) bool {
	// apply_patch can write LF or CRLF on different client platforms.
	for _, candidate := range []string{content, strings.ReplaceAll(content, "\n", "\r\n")} {
		sum := sha256.Sum256([]byte(candidate))
		want := hex.EncodeToString(sum[:])
		for _, m := range checkDigest.FindAllStringSubmatch(output, -1) {
			if strings.EqualFold(m[1], want) {
				return true
			}
		}
	}
	return false
}

func codexCheckSucceeded(e toolEvidence, files []codexNewFile) bool {
	if e.Failed {
		return false
	}
	out, ok := codexOutput(e.Result)
	if !ok {
		return false
	}
	var v struct {
		Checks []struct {
			ExitCode *int   `json:"exit_code"`
			Output   string `json:"output"`
		} `json:"m365_file_check"`
	}
	if json.Unmarshal([]byte(out), &v) != nil || len(v.Checks) != len(files) {
		return false
	}
	for i, c := range v.Checks {
		if c.ExitCode == nil || *c.ExitCode != 0 || !digestMatches(files[i].content, c.Output) {
			return false
		}
	}
	return true
}
