package main

import (
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime"
	"net/url"
	"os"
	"regexp"
	"sort"
	"strings"

	"m365-copilot2api/internal/web"
)

const maxHARSize = 256 << 20
const maxSelectorBody = 16 << 20

type harCapture struct {
	Log struct {
		Entries []struct {
			Request struct {
				Method string
				URL    string
			}
			Response struct {
				Status  int
				Content struct {
					MimeType string
					Text     string
					Encoding string
				}
			}
		}
	}
}

var serverFunctionPath = regexp.MustCompile(`^/_serverFn/[a-fA-F0-9]{64}$`)
var selectorDeclaration = regexp.MustCompile(`"availableModelSelectionOptions"\s*:\s*`)

// inspectModelHAR is an offline diagnostic. It never processes request headers,
// cookies or bodies, makes no network requests and does not print raw data.
func inspectModelHAR(path string, out io.Writer) error {
	f, err := os.Open(path)
	if err != nil {
		return errors.New("无法打开 HAR 文件")
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil || !info.Mode().IsRegular() || info.Size() > maxHARSize {
		return errors.New("请选择不超过 256 MiB 的普通 HAR 文件")
	}
	var capture harCapture
	if err := json.NewDecoder(io.LimitReader(f, maxHARSize+1)).Decode(&capture); err != nil {
		return errors.New("HAR 文件不是有效的 JSON")
	}
	if capture.Log.Entries == nil {
		return errors.New("文件缺少 HAR log.entries")
	}
	responses, matches, missing := 0, 0, 0
	for i, entry := range capture.Log.Entries {
		method := entry.Request.Method
		if method != "GET" && method != "POST" {
			continue
		}
		route, ok := safeCopilotRoute(entry.Request.URL)
		if !ok || entry.Response.Status < 200 || entry.Response.Status >= 300 {
			continue
		}
		content := entry.Response.Content
		mediaType, _, _ := mime.ParseMediaType(content.MimeType)
		if mediaType != "" && mediaType != "application/json" && !strings.HasSuffix(mediaType, "+json") &&
			mediaType != "text/html" && mediaType != "text/plain" && mediaType != "text/x-component" &&
			mediaType != "application/octet-stream" {
			continue // No public JS or CSS bundle scraping.
		}
		if content.Text == "" {
			missing++
			continue
		}
		if len(content.Text) > maxSelectorBody {
			continue
		}
		body := content.Text
		if content.Encoding == "base64" {
			decoded, err := base64.StdEncoding.DecodeString(body)
			if err != nil {
				continue
			}
			body = string(decoded)
		} else if content.Encoding != "" {
			continue
		}
		responses++
		inspected, marker := inspectCapturedSelector(body)
		if !marker && !inspected.MetadataFound && !inspected.OptionsFound {
			continue
		}
		matches++
		fmt.Fprintf(out, "HAR #%d: %s %s (HTTP %d)\n", i+1, method, route, entry.Response.Status)
		fmt.Fprintf(out, "  模型选择器标记: %t; 结构化选项字段: %t\n", marker || inspected.MetadataFound, inspected.OptionsFound)
		if len(inspected.Tones) != 0 {
			fmt.Fprintf(out, "  识别到的选择器 ID: %s\n", strings.Join(inspected.Tones, ", "))
		} else {
			fmt.Fprintln(out, "  未解析出选择器 ID（可能是其他序列化格式）")
		}
	}
	fmt.Fprintf(out, "共检查 %d 个 Copilot 响应，%d 个模型选择器候选，%d 个响应无正文。\n", responses, matches, missing)
	if matches == 0 {
		fmt.Fprintln(out, "未找到模型选择器。请确认导出之前已在 Network 中重新加载页面并展开模型菜单。")
	}
	return nil
}

// Only allow known service hostnames and fixed public route names or the
// server function fingerprint. Never echo a query string or arbitrary path.
func safeCopilotRoute(rawURL string) (string, bool) {
	u, err := url.Parse(rawURL)
	if err != nil || u.Scheme != "https" || u.User != nil || u.Port() != "" {
		return "", false
	}
	host := u.Hostname()
	if host != "copilot.cloud.microsoft" && host != "m365.cloud.microsoft" {
		return "", false
	}
	path := u.EscapedPath()
	switch path {
	case "", "/", "/home", "/chat", "/chat/all", "/chat/agentstore", "/resources/app-shell-action":
	default:
		if !serverFunctionPath.MatchString(path) {
			path = "/<其他路由，已隐藏>"
		}
	}
	return host + path, true
}

func inspectCapturedSelector(body string) (web.ModelSelectorInspection, bool) {
	var out web.ModelSelectorInspection
	seen := map[string]bool{}
	merge := func(v web.ModelSelectorInspection) {
		out.MetadataFound = out.MetadataFound || v.MetadataFound
		out.OptionsFound = out.OptionsFound || v.OptionsFound
		for _, tone := range v.Tones {
			seen[tone] = true
		}
	}
	// Exact named field from a JSON response, or an embedded JSON array in
	// an HTML / serialized server response. A bare text marker is only a
	// candidate, and does not establish which selectors are available.
	marker := strings.Contains(body, "modelSelectorMetadata") || strings.Contains(body, "availableModelSelectionOptions")
	if !marker {
		return out, false
	}
	var value any
	if json.Unmarshal([]byte(body), &value) == nil {
		merge(web.InspectModelSelector(value))
	}
	if len(seen) == 0 {
		for _, source := range []string{body, strings.ReplaceAll(body, `\"`, `"`)} {
			// Bound the work even when a document contains repeated markers.
			for _, loc := range selectorDeclaration.FindAllStringIndex(source, 32) {
				remaining := source[loc[1]:]
				if len(remaining) == 0 || remaining[0] != '[' {
					continue
				}
				var options []any
				if json.NewDecoder(strings.NewReader(remaining)).Decode(&options) == nil {
					merge(web.InspectModelSelector(map[string]any{"availableModelSelectionOptions": options}))
				}
			}
		}
	}
	for tone := range seen {
		out.Tones = append(out.Tones, tone)
	}
	sort.Strings(out.Tones)
	return out, marker
}
