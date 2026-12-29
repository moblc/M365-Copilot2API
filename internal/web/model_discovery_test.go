package web

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"
	"time"
)

type selectorTransport func(*http.Request) (*http.Response, error)

func (f selectorTransport) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

const selectorFixture = `{
 "store": {
  "modelSelectorMetadata": {
   "defaultModelSelectionId": "Magic",
   "availableModelSelectionOptions": [
    {"id":"AutoGroup","options":[{"id":"Magic"},{"id":"Chat"},{"id":"Reasoning"}]},
    {"id":"GPT_7_Chat"},
    {"id":"Gpt_7_Reasoning"},
    {"id":"Gpt_7_Auto"},
    {"id":"Claude_Sonnet_9","disabled":true},
    {"id":"Gpt_8_Chat","isAvailable":false}
   ]
  },
  "unrelated": {"example":"Claude_Opus_9"}
 }
}`

func mockSelectorClient(t *testing.T, status *int, body *string) *M365CloudClient {
	t.Helper()
	c := NewM365CloudClientWithHTTP("test-client", "test-tenant", "fake-refresh", &http.Client{
		Transport: selectorTransport(func(r *http.Request) (*http.Response, error) {
			if r.Method != "POST" || r.URL.String() != modelAppShellURL || r.Header.Get("Authorization") != "Bearer fake-access" || r.Header.Get("X-Route-Id") != "app-shell-action" {
				t.Fatal("unexpected upstream request")
			}
			var request map[string]any
			if err := json.NewDecoder(r.Body).Decode(&request); err != nil || request["action"] != "RefreshNavPane" {
				t.Fatal("unexpected discovery action")
			}
			if request["skipNotebooks"] != false || request["enableLastMessage"] != false || request["state"] == nil || r.Header.Get("X-Client-Eligibility") != "" {
				t.Fatal("unexpected navigation parameters")
			}
			return &http.Response{StatusCode: *status, Header: http.Header{"Content-Type": {"application/json"}}, Body: io.NopCloser(strings.NewReader(*body))}, nil
		}),
	})
	c.accessToken = "fake-access"
	c.expiresAt = time.Now().Add(time.Hour)
	return c
}

func TestModelDiscoveryReadsOnlyAccountOptions(t *testing.T) {
	status, body := 200, selectorFixture
	c := mockSelectorClient(t, &status, &body)
	got, err := c.DiscoverTones()
	want := []string{"Chat", "GPT_7_Chat", "Gpt_7_Auto", "Gpt_7_Reasoning", "Magic", "Reasoning"}
	if err != nil || !reflect.DeepEqual(got, want) {
		t.Fatalf("got %v, err %v", got, err)
	}
	body = `{"store":{"developerNotes":"Magic Gpt_7_Chat"}}`
	if got, err := c.DiscoverTones(); err == nil || len(got) != 0 || !strings.Contains(err.Error(), "contains no availableModelSelectionOptions") {
		t.Fatal("arbitrary strings should not be discovered")
	}
	body = `{"store":{"modelSelectorMetadata":{"availableModelSelectionOptions":[{"id":"AutoGroup"}]}}}`
	if got, err := c.DiscoverTones(); err == nil || len(got) != 0 || !strings.Contains(err.Error(), "no recognized selectable IDs") {
		t.Fatal("unrecognized fields should be reported separately from missing fields")
	}
}

func TestModelDiscoverySyncTruthfulAndRetainsLastSuccess(t *testing.T) {
	previousClient := GetM365CloudClient()
	defer setM365CloudClient(previousClient)
	status, body := 200, selectorFixture
	setM365CloudClient(mockSelectorClient(t, &status, &body))
	s := &Server{}
	sync := func() map[string]any {
		w := httptest.NewRecorder()
		s.adminModelSync(w, httptest.NewRequest(http.MethodPost, "/api/admin/models/sync", nil))
		var got map[string]any
		if w.Code != 200 || json.Unmarshal(w.Body.Bytes(), &got) != nil {
			t.Fatal("invalid sync response")
		}
		return got
	}
	if sync()["synced"] != true {
		t.Fatal("actual selector response must count as a successful sync")
	}
	tones, metadata := modelDiscoverySnapshot()
	if metadata.Source != "account_selector" || metadata.LastSuccess == nil || metadata.Error != "" {
		t.Fatalf("metadata=%+v", metadata)
	}
	specs := configuredModelSpecs([]modelMapping{{PublicModel: "my-manual-model", UpstreamTone: "Gpt_5_5_Chat"}})
	ids := map[string]bool{}
	for _, m := range specs {
		ids[m.ID] = true
	}
	for _, id := range []string{"copilot-auto", "copilot-fast", "copilot-deep-thinking", "gpt-7", "gpt-7-auto", "gpt-7-reasoning", "flux-3", "my-manual-model"} {
		if !ids[id] {
			t.Fatalf("missing %s", id)
		}
	}
	if ids["gpt-5.5"] || ids["claude-opus-9"] {
		t.Fatal("unobserved chat models advertised")
	}
	for _, tc := range []struct{ model, effort, want string }{
		{"copilot-auto", "high", "Magic"}, {"copilot-fast", "high", "Chat"}, {"copilot-deep-thinking", "none", "Reasoning"},
		{"gpt-7", "low", "GPT_7_Chat"}, {"gpt-7", "high", "Gpt_7_Reasoning"},
	} {
		tone, err := reasoningTone(tc.model, tc.effort)
		if err != nil || tone != tc.want {
			t.Fatalf("%s: tone %q, want %q, err %v", tc.model, tone, tc.want, err)
		}
	}
	status, body = 401, `{"error":"secret body"}`
	if sync()["synced"] != false {
		t.Fatal("HTTP failure reported as success")
	}
	got, meta := modelDiscoverySnapshot()
	if !reflect.DeepEqual(got, tones) || meta.Error != "RefreshNavPane HTTP 401" || meta.Source != "account_selector" {
		t.Fatal("last successful selector should remain available with failure status")
	}
	setM365CloudClient(nil)
	if sync()["synced"] != false {
		t.Fatal("missing account reported as successful")
	}
	_, meta = modelDiscoverySnapshot()
	if meta.Source != "legacy" || meta.LastSuccess != nil {
		t.Fatal("previous account selector retained after account change")
	}
}

func TestModelDiscoveryBaselineOnlyIsStillSuccess(t *testing.T) {
	previousClient := GetM365CloudClient()
	defer setM365CloudClient(previousClient)
	// The two metadata copies and itemGroup nesting match the current HAR.
	const metadata = `{"clientPreferences":{"modelSelectorMetadata":{"defaultModelSelectionId":"Magic","availableModelSelectionOptions":[{"type":"itemGroup","id":"AutoGroup","itemGroup":[{"id":"Magic","type":"item","menuItemTitle":"自动"},{"id":"Chat","type":"item","menuItemTitle":"快速响应"},{"id":"Reasoning","type":"item","menuItemTitle":"深度思考"}]}],"totalNumberOfSections":1}}}`
	status, body := 200, `{"store":{"bizchatAsAgentGpt":`+metadata+`,"bizchatAsAgentGptWebTab":`+metadata+`}}`
	setM365CloudClient(mockSelectorClient(t, &status, &body))
	if err := syncUpstreamTones(); err != nil {
		t.Fatal(err)
	}
	got, meta := modelDiscoverySnapshot()
	if len(got) != 3 || meta.Source != "account_selector" {
		t.Fatal("baseline selector incorrectly treated as a failed discovery")
	}
}
