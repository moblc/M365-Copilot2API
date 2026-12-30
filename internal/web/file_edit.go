package web

import (
	"encoding/json"
	"regexp"
	"strings"
)

// Only the active user instruction can trigger a new planning request. Tool
// results, quoted code and harness metadata are not user instructions.
var (
	editInstruction = regexp.MustCompile(`(?i)(修改|更改|编辑|更新|改写|重写|修复|新建|创建|写入|新增|添加|替换|删除|重构|保存|改成|改为|改一下|改下|改文件|改代码|帮我改|直接改|^改\s|打补丁|应用补丁|\b(edit|modify|update|write|create|add|replace|delete|fix|rewrite|refactor|patch|change|save|implement)\b)`)
	editTarget      = regexp.MustCompile(`(?i)(文件|代码|脚本|项目|配置|源码|程序|仓库|补丁|页面|接口|函数|模块|组件|\b(files?|code|script|project|config|repo|readme|dockerfile|makefile|patch|function|module|component)\b|[\w/-]+\.[a-z][a-z0-9]{0,10}\b)`)
	editExcluded    = regexp.MustCompile(`(?i)(如何|怎么|为什么|什么原因|能否|能不能|是否|会不会|可以.{0,24}吗|吗[?？]?$|不要|别改|不改|不用改|无需|只读|只看|仅查看|只[需要]?(给|分析|解释|检查|查看|提供)|先不|暂不|\b(how (do|can|to|would|should)|why|read.only|do not|don['’]t|without (changing|modifying|editing)|explain|show me (how|an example)|what (does|is|if)|example only|plan only|dry.run)\b)`)
	editFailure     = regexp.MustCompile(`(?i)(\b(denied|rejected|cancelled|canceled|aborted|skipped|failed|unsuccessful|not (?:applied|written|updated|created|modified|saved|changed|successful)|no changes|nothing to (change|edit)|no files (modified|changed))\b|tool_error|失败|拒绝|取消|未修改|未写入|未成功|未应用|未更新|未完成|无更改|没有更改|"(success|ok|changed)"\s*:\s*false|"(isError|is_error)"\s*:\s*true|"exit_?code"\s*:\s*-?[1-9]|"error"\s*:\s*["{])`)
	editSuccess     = regexp.MustCompile(`(?i)(\b(success(?:ful(?:ly)?)?|done|ok|applied|written|wrote|created|edited|modified|updated|saved|replaced|deleted|completed)\b|成功|已(写入|保存|修改|更新|创建|应用|替换|删除)|"(ok|success|changed)"\s*:\s*true)`)
	editClaim       = regexp.MustCompile(`(?i)(已.{0,40}(改|写|修|完成|更新|保存|创建|新建|添加|替换|删除|应用|实现|处理|调整|搞定|重构)|(完成|修改|更改|修复|创建|更新|写入|删除|替换|添加|保存)(了|成功|完毕)|改好|改完|搞定|^\s*完成[。！!\s]*$|\b(done|edited|changed|modified|updated|fixed|saved|wrote|applied|implemented|patched|replaced|added|rewritten|refactored)\b)`)
	shellMutation   = regexp.MustCompile(`(?i)(>>?|\b(tee|touch|apply_patch|set-content|add-content|out-file|writefile(sync)?|write_text|write_bytes)\b|\bsed\s+-i)`)
)

var editPath = regexp.MustCompile(`(?i)[\w./-]+\.[a-z][a-z0-9]{0,10}\b`)

func currentEditInstruction(active []oaiMsg) string {
	if len(active) == 0 || active[0].Role != "user" {
		return ""
	}
	raw, _ := parseContent(active[0].Content)
	user, _ := extractHarnessContextFromUser(raw)
	var lines []string
	for i, block := range strings.Split(user, "```") {
		if i%2 == 1 {
			continue
		}
		for _, line := range strings.Split(block, "\n") {
			if !strings.HasPrefix(strings.TrimSpace(line), ">") {
				lines = append(lines, line)
			}
		}
	}
	user = strings.Join(lines, "\n")
	if editExcluded.MatchString(user) || !editInstruction.MatchString(user) || !editTarget.MatchString(user) {
		return ""
	}
	return user
}

var (
	permissionDenied  = regexp.MustCompile(`(?i)(\b(denied|rejected|cancelled|canceled|forbidden)\b|拒绝|取消|禁止执行)`)
	patchTarget       = regexp.MustCompile(`(?m)^(?:\*\*\* (?:Add File|Update File|Delete File|Move to): |\+\+\+ |--- )(.+)$`)
	shellChangeResult = regexp.MustCompile(`(?i)(\b(wrote|written|created|edited|modified|updated|saved|deleted|patched)\b|已(写入|保存|修改|更新|创建|应用|替换|删除))`)
)

func firstStringArg(args map[string]any, keys ...string) string {
	for _, k := range keys {
		if v, ok := args[k].(string); ok && v != "" {
			return v
		}
	}
	return ""
}

type fileEditTurn struct {
	requested, canEdit, attempted, verified, denied bool
	// A Codex patch can return {} even though the file was created. Its
	// read-only follow-up must be a separate completed tool call.
	verificationCall              *detectedToolCall
	codexChecked, verifiedByCheck bool
}

func fileTool(name string) (direct, shell bool) {
	switch strings.ToLower(name) {
	case "create", "create_file":
		return true, false
	case "shell_command", "terminal":
		return false, true
	}
	canonical, _ := resolveDeclaredToolName(name, map[string]bool{"write": true, "edit": true, "patch": true, "shell": true, "exec": true, "powershell": true, "cmd": true})
	switch canonical {
	case "write", "edit", "patch":
		return true, false
	case "shell", "exec", "powershell", "cmd":
		return false, true
	}
	return false, false
}

func inspectFileEdit(active []oaiMsg, ledger agentLedger, tools []map[string]any, choice any) fileEditTurn {
	var turn fileEditTurn
	for name := range allowedToolNames(tools) {
		direct, shell := fileTool(name)
		if (direct || shell) && toolChoiceAllows(choice, name) {
			turn.canEdit = true
			break
		}
	}
	if len(tools) == 0 && len(ledger.Completed) == 0 {
		return turn
	}
	instruction := currentEditInstruction(active)
	turn.requested = instruction != ""
	targets := map[string]bool{}
	for _, target := range editPath.FindAllString(strings.ReplaceAll(instruction, "\\", "/"), -1) {
		targets[strings.TrimPrefix(target, "./")] = false
	}
	for i, e := range ledger.Completed {
		direct, shell := fileTool(e.Name)
		if (direct || shell || e.Failed || len(e.Result) < 256 || strings.HasPrefix(e.Result, "[tool_error]")) && permissionDenied.MatchString(strings.SplitN(e.Result, "\n", 2)[0]) {
			turn.denied = true
		}
		if !direct && !shell {
			continue
		}
		var args map[string]any
		_ = json.Unmarshal([]byte(e.Arguments), &args)
		// Look only at the destination, never at incidental file names in a
		// write body, oldString/newString, or a read result.
		destination := firstStringArg(args, "path", "filePath", "file_path", "filename", "file")
		if shell {
			destination = firstStringArg(args, "command", "cmd", "input", "script")
			if !shellMutation.MatchString(destination) {
				continue
			}
		} else if destination == "" {
			patch := firstStringArg(args, "patchText", "patch_text", "patch", "input")
			var files strings.Builder
			for _, m := range patchTarget.FindAllStringSubmatch(patch, -1) {
				files.WriteString(m[1])
				files.WriteByte('\n')
			}
			destination = files.String()
		}
		turn.attempted = true
		turn.verificationCall = nil
		success := !e.Failed && (editSuccess.MatchString(e.Result) || (direct && e.Status == toolResultSucceeded))
		// An exit code or "OK" alone cannot show what a shell command changed.
		if shell && !shellChangeResult.MatchString(e.Result) {
			success = false
		}
		if shell && codexEmptyPatchResult(e) {
			if files := codexCreatedFiles(firstStringArg(args, "input")); len(files) > 0 {
				var paths []string
				for _, f := range files {
					paths = append(paths, f.path)
				}
				destination = strings.Join(paths, "\n")
				if check := codexCheckCall(e, files, active, tools, choice); check != nil {
					turn.codexChecked = true
					for _, result := range ledger.Completed[i+1:] {
						if result.Name == check.Name && canonicalToolArguments(result.Arguments) == canonicalToolArguments(string(check.Arguments)) {
							success = codexCheckSucceeded(result, files)
							turn.verifiedByCheck = turn.verifiedByCheck || success
							check = nil
							break
						}
					}
					// Never replay a completed verification, including failures.
					if check != nil && !ledger.hasCompleted(check.Name, string(check.Arguments)) {
						turn.verificationCall = check
					}
				}
			}
		}
		if len(targets) == 0 {
			turn.verified = success
			continue
		}
		for _, actual := range editPath.FindAllString(strings.ReplaceAll(destination, "\\", "/"), -1) {
			for target := range targets {
				if actual == target || strings.HasSuffix(actual, "/"+target) {
					targets[target] = success
				}
			}
		}
	}
	if len(targets) > 0 {
		turn.verified = true
		for _, ok := range targets {
			turn.verified = turn.verified && ok
		}
	}
	if !turn.requested || turn.denied || turn.verified {
		turn.verificationCall = nil
	}
	return turn
}

func (turn fileEditTurn) needsVerification() bool {
	return (turn.requested || turn.attempted) && !turn.verified
}

func (turn fileEditTurn) checkedAnswer(text string) string {
	if turn.needsVerification() && (editClaim.MatchString(text) || unsupportedSuccess.MatchString(text)) {
		return text + "\n\n（网关提示：工具结果未能独立确认全部文件变更，请以客户端实际文件状态为准。）"
	}
	return text
}

func (turn fileEditTurn) shouldReplan(text string, rejected int, choice any) bool {
	if turn.denied || normalizedToolChoiceMode(choice) == "none" || isContentPolicyBlock(text) {
		return false
	}
	if toolChoiceRequiresCall(choice) {
		return true
	}
	if turn.attempted || (turn.requested && !turn.canEdit) {
		return false
	}
	if rejected > 0 || isToolRefusal(text) || isSandboxHallucination(text) {
		return true
	}
	text = strings.TrimSpace(text)
	return turn.requested && !strings.HasSuffix(text, "?") && !strings.HasSuffix(text, "？")
}
