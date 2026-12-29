package main

import (
	"encoding/base64"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestInspectModelHARPrintsOnlySelectorData(t *testing.T) {
	const body = `{"store":{"modelSelectorMetadata":{"availableModelSelectionOptions":[{"id":"AutoGroup","type":"itemGroup","itemGroup":[{"id":"Magic","title":"secret-title"},{"id":"Chat"}]},{"id":"Gpt_7_Reasoning"},{"id":"Claude_Opus_9","disabled":true}]},"secret":"private-response","other":"Gpt_8_Chat"}}`
	makeEntry := func(method, u, media, encoding, content string) map[string]any {
		return map[string]any{
			"request": map[string]any{
				"method": method, "url": u, "headers": []any{map[string]any{"name": "Authorization", "value": "private-token"}},
				"postData": map[string]any{"text": "private-request"},
			},
			"response": map[string]any{
				"status": 200, "content": map[string]any{"mimeType": media, "encoding": encoding, "text": content},
			},
		}
	}
	entries := []any{
		makeEntry("POST", "https://copilot.cloud.microsoft/resources/app-shell-action?access_token=private-query", "application/json", "base64", base64.StdEncoding.EncodeToString([]byte(body))),
		makeEntry("GET", "https://copilot.cloud.microsoft/private-path", "text/html", "", `<script>{"modelSelectorMetadata":{"availableModelSelectionOptions":[{"id":"Reasoning"}]}}</script>`),
		makeEntry("GET", "https://copilot.cloud.microsoft/bundle.js", "application/javascript", "", body),
		makeEntry("GET", "https://unrelated.example/secret", "application/json", "", body),
	}
	raw, err := json.Marshal(map[string]any{"log": map[string]any{"entries": entries}})
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(t.TempDir(), "test.har")
	if err := os.WriteFile(path, raw, 0600); err != nil {
		t.Fatal(err)
	}
	var out strings.Builder
	if err := inspectModelHAR(path, &out); err != nil {
		t.Fatal(err)
	}
	got := out.String()
	for _, want := range []string{"POST copilot.cloud.microsoft/resources/app-shell-action", "Chat, Gpt_7_Reasoning, Magic", "GET copilot.cloud.microsoft/<其他路由，已隐藏>", "选择器 ID: Reasoning", "2 个模型选择器候选"} {
		if !strings.Contains(got, want) {
			t.Errorf("missing expected diagnostic %q", want)
		}
	}
	for _, forbidden := range []string{"private-token", "private-query", "private-response", "private-request", "private-path", "secret-title", "Claude_Opus_9", "Gpt_8_Chat", "AutoGroup", "unrelated.example", "bundle.js"} {
		if strings.Contains(got, forbidden) {
			t.Errorf("unexpected private or unrelated value %q", forbidden)
		}
	}
}

func TestInspectCapturedSelectorReportsUnknownSerialization(t *testing.T) {
	body := `{"k":["modelSelectorMetadata","availableModelSelectionOptions"],"v":[1,2]}`
	got, marker := inspectCapturedSelector(body)
	if !marker || got.OptionsFound || len(got.Tones) != 0 {
		t.Fatalf("an unparsed marker must not be reported as model availability: %+v", got)
	}
}
