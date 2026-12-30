package web

import (
	"encoding/base64"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"m365-copilot2api/internal/auth"
	"m365-copilot2api/internal/outbound"
)

func TestStartPKCEUsesBrowserClientDefaults(t *testing.T) {
	t.Setenv("M365_CLIENT_ID", "")
	t.Setenv("M365_AUTHORITY", "")
	t.Setenv("M365_REDIRECT_URI", "")

	s := &Server{pkce: map[string]pendingPKCE{}}
	rr := httptest.NewRecorder()
	r := httptest.NewRequest(http.MethodPost, "/api/auth/start", nil)
	r.Host = "172.30.0.214"
	r.Header.Set("X-Forwarded-Host", "unregistered.example")
	r.Header.Set("X-Forwarded-Proto", "https")
	s.startPKCE(rr, r)

	if rr.Code != http.StatusOK {
		t.Fatalf("status = %d, body = %s", rr.Code, rr.Body.String())
	}
	var response struct {
		State       string `json:"state"`
		URL         string `json:"url"`
		RedirectURI string `json:"redirectUri"`
	}
	if err := json.NewDecoder(rr.Body).Decode(&response); err != nil {
		t.Fatal(err)
	}
	if response.State == "" {
		t.Fatal("response omitted state")
	}
	if got, want := response.RedirectURI, "https://login.microsoftonline.com/common/oauth2/nativeclient"; got != want {
		t.Fatalf("redirect URI = %q, want %q", got, want)
	}
	u, err := url.Parse(response.URL)
	if err != nil {
		t.Fatal(err)
	}
	if got, want := u.Query().Get("client_id"), "c0ab8ce9-e9a0-42e7-b064-33d422df41f1"; got != want {
		t.Fatalf("client_id = %q, want %q", got, want)
	}
	if got := u.Query().Get("redirect_uri"); got != response.RedirectURI {
		t.Fatalf("authorization redirect URI = %q, response redirect URI = %q", got, response.RedirectURI)
	}
}

func TestCallbackPKCERejectsMissingUnknownExpiredAndConsumedState(t *testing.T) {
	tests := []struct {
		name   string
		state  string
		entry  pendingPKCE
		add    bool
		status int
	}{
		{name: "missing", status: http.StatusBadRequest},
		{name: "unknown", state: "unknown", status: http.StatusBadRequest},
		{name: "expired", state: "expired", entry: pendingPKCE{Created: time.Now().Add(-11 * time.Minute), Status: "pending"}, add: true, status: http.StatusBadRequest},
		{name: "consumed", state: "consumed", entry: pendingPKCE{Created: time.Now(), Status: "authenticated"}, add: true, status: http.StatusConflict},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			s := &Server{pkce: map[string]pendingPKCE{}}
			if tc.add {
				s.pkce[tc.state] = tc.entry
			}
			path := "/api/auth/callback"
			if tc.state != "" {
				path += "?state=" + url.QueryEscape(tc.state) + "&code=code"
			}
			rr := httptest.NewRecorder()
			s.callbackPKCE(rr, httptest.NewRequest(http.MethodGet, path, nil))
			if rr.Code != tc.status {
				t.Fatalf("status = %d, want %d; body = %s", rr.Code, tc.status, rr.Body.String())
			}
		})
	}
}

func TestCallbackPKCEConsumesMicrosoftErrorOnce(t *testing.T) {
	s := &Server{pkce: map[string]pendingPKCE{
		"state": {Created: time.Now(), Status: "pending"},
	}}
	path := "/api/auth/callback?state=state&error=access_denied"
	first := httptest.NewRecorder()
	s.callbackPKCE(first, httptest.NewRequest(http.MethodGet, path, nil))
	if first.Code != http.StatusBadRequest {
		t.Fatalf("first status = %d, body = %s", first.Code, first.Body.String())
	}
	second := httptest.NewRecorder()
	s.callbackPKCE(second, httptest.NewRequest(http.MethodGet, path, nil))
	if second.Code != http.StatusConflict {
		t.Fatalf("second status = %d, body = %s", second.Code, second.Body.String())
	}
}

type pkceTestTransport func(*http.Request) (*http.Response, error)

func (f pkceTestTransport) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

// Exercise the real token exchange without binding a local port or contacting Microsoft.
func mockPKCETokenEndpoint(t *testing.T, handler http.HandlerFunc) {
	t.Helper()
	const endpoint = "https://token.example.test/token"
	t.Setenv("M365_TOKEN_ENDPOINT", endpoint)
	// Settings tests may have enabled a rotating pool. Pin the mock to one
	// direct client so each exchange stays in memory regardless of test order.
	if pool := outbound.CurrentPool(); pool != nil {
		var proxies []string
		for _, item := range pool.List() {
			proxies = append(proxies, item["url"].(string))
		}
		if err := outbound.Configure(""); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() {
			if err := outbound.ConfigurePool(proxies); err != nil {
				t.Error(err)
			}
		})
	}
	client := outbound.HTTPClient()
	original := client.Transport
	t.Cleanup(func() { client.Transport = original })
	client.Transport = pkceTestTransport(func(r *http.Request) (*http.Response, error) {
		if r.Method != http.MethodPost || r.URL.String() != endpoint {
			t.Fatal("unexpected outbound request")
		}
		defer r.Body.Close()
		w := httptest.NewRecorder()
		handler(w, r)
		return w.Result(), nil
	})
}

func TestPublicPKCERoutes(t *testing.T) {
	t.Setenv("M365_BROWSER_REDIRECT_URI", auth.DefaultRedirectURI)
	store, err := auth.OpenStore(t.TempDir() + "/accounts.json")
	if err != nil {
		t.Fatal(err)
	}
	s := &Server{tokens: store, adminPassword: "test-admin", pkce: map[string]pendingPKCE{}}
	h := s.Routes()
	get := func(target string, status int) *httptest.ResponseRecorder {
		t.Helper()
		w := httptest.NewRecorder()
		h.ServeHTTP(w, httptest.NewRequest(http.MethodGet, target, nil))
		if w.Code != status {
			t.Fatalf("status %d, want %d", w.Code, status)
		}
		if strings.HasPrefix(target, "/api/auth/") && w.Header().Get("Cache-Control") != "no-store" {
			t.Fatal("authorization response is cacheable")
		}
		return w
	}
	get("/api/accounts", http.StatusUnauthorized)
	get("/api/auth/launch", http.StatusUnauthorized)
	get("/v1/models", http.StatusUnauthorized)
	start := get("/api/auth/start", http.StatusOK)
	var info map[string]string
	if json.Unmarshal(start.Body.Bytes(), &info) != nil || len(info) != 2 || info["state"] == "" || info["url"] == "" {
		t.Fatal("public start must return exactly url and state")
	}
	u, err := url.Parse(info["url"])
	if err != nil || u.Query().Get("state") != info["state"] || u.Query().Get("code_challenge_method") != "S256" {
		t.Fatal("missing authorization state or PKCE")
	}
	state := info["state"]
	const code = "sensitive+authorization/code=="
	claims := base64.RawURLEncoding.EncodeToString([]byte(`{"oid":"test-id","tid":"test-tenant","upn":"test@example.test","name":"Test User"}`))
	token := "header." + claims + ".signature"
	calls := 0
	mockPKCETokenEndpoint(t, func(w http.ResponseWriter, r *http.Request) {
		calls++
		if r.ParseForm() != nil || r.Form.Get("code") != code || r.Form.Get("redirect_uri") != auth.DefaultRedirectURI ||
			r.Form.Get("code_verifier") == "" || auth.Challenge(r.Form.Get("code_verifier")) != u.Query().Get("code_challenge") {
			t.Fatal("PKCE token exchange did not match start")
		}
		jsonOut(w, map[string]any{"access_token": token, "expires_in": 3600})
	})
	raw := auth.DefaultRedirectURI + "?code=" + url.QueryEscape(code) + "&state=" + state + "&session_state=extra"
	wrap := func(v string) string { return "/api/auth/callback?url=" + url.QueryEscape(v) }
	for _, target := range []string{
		wrap(strings.Replace(raw, "login.microsoftonline.com", "other.example.test", 1)),
		wrap(strings.Replace(raw, "nativeclient", "other", 1)),
		wrap(raw + "&state=extra"), wrap(raw + "&code=extra"), wrap(raw + "&error=access_denied"),
		wrap(raw) + "&state=other", wrap(raw) + "&url=extra", wrap("invalid"), "/api/auth/callback?url=",
	} {
		bad := get(target, http.StatusBadRequest)
		if !strings.Contains(bad.Body.String(), `"message"`) || strings.Contains(bad.Body.String(), "sensitive") {
			t.Fatal("missing or unsafe error")
		}
	}
	if calls != 0 || s.pkce[state].Status != "pending" {
		t.Fatal("invalid URL consumed the authorization")
	}
	success := get(wrap(raw), http.StatusOK)
	var result struct {
		Status  string
		Account map[string]string
	}
	if json.Unmarshal(success.Body.Bytes(), &result) != nil || result.Status != "authenticated" ||
		result.Account["id"] != "test-id" || result.Account["email"] != "test@example.test" ||
		result.Account["displayName"] != "Test User" || result.Account["tid"] != "test-tenant" {
		t.Fatal("missing public account summary")
	}
	for _, secret := range []string{"sensitive", "access_token", "refresh_token", "id_token", token, state, "code_verifier"} {
		if strings.Contains(success.Body.String(), secret) {
			t.Fatal("callback leaked sensitive data")
		}
	}
	get(wrap(raw), http.StatusConflict)
	if calls != 1 || len(store.List()) != 1 || s.pkce[state].Verifier != "" {
		t.Fatal("account not stored exactly once or verifier retained")
	}
}

func TestCallbackPKCEAcceptsPastedURLAndReturnsSafeCompletionPage(t *testing.T) {
	const code = "sensitive-authorization-code"
	mockPKCETokenEndpoint(t, func(w http.ResponseWriter, r *http.Request) {
		if r.ParseForm() != nil || r.Form.Get("code") != code || r.Form.Get("code_verifier") != "verifier" {
			t.Fatal("unexpected exchange form")
		}
		_, _ = io.WriteString(w, `{"access_token":"header.payload.signature","expires_in":3600}`)
	})
	store, err := auth.OpenStore(t.TempDir() + "/accounts.json")
	if err != nil {
		t.Fatal(err)
	}
	const loopback = "http://127.0.0.1:4141/api/auth/callback"
	for _, tc := range []struct{ uri, query, contentType string }{
		{loopback, "code=" + code + "&state=state", "text/html"},
		{loopback, "url=" + url.QueryEscape(loopback+"?code="+code+"&state=state"), "application/json"},
		{auth.DefaultRedirectURI, "login.microsoftonline.com/common/oauth2/nativeclient?code=" + code + "&state=state", "application/json"},
		{auth.DefaultRedirectURI, "url=" + auth.DefaultRedirectURI + "?code=" + code + "&state=state", "application/json"},
	} {
		s := &Server{tokens: store, pkce: map[string]pendingPKCE{
			"state": {Verifier: "verifier", Created: time.Now(), Status: "pending", RedirectURI: tc.uri},
		}}
		rr := httptest.NewRecorder()
		s.callbackPKCE(rr, httptest.NewRequest(http.MethodGet, "/api/auth/callback?"+tc.query, nil))
		if rr.Code != http.StatusOK || !strings.HasPrefix(rr.Header().Get("Content-Type"), tc.contentType) {
			t.Fatalf("unexpected response for %s, status %d", tc.contentType, rr.Code)
		}
		if strings.Contains(rr.Body.String(), code) || strings.Contains(rr.Body.String(), "header.payload.signature") {
			t.Fatal("callback exposed credentials")
		}
		if tc.contentType == "text/html" && !strings.Contains(rr.Body.String(), "window.close()") {
			t.Fatal("completion page does not attempt to close the popup")
		}
	}
}

func TestCallbackPKCEFailureDoesNotExposeAuthorizationCode(t *testing.T) {
	const code = "sensitive-failed-code"
	mockPKCETokenEndpoint(t, func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusBadRequest)
		_, _ = io.WriteString(w, `{"error":"invalid_grant","error_description":"AADSTS70000: invalid grant, sensitive-failed-code"}`)
	})
	s := &Server{pkce: map[string]pendingPKCE{
		"state": {Verifier: "verifier", Created: time.Now(), Status: "pending", RedirectURI: auth.DefaultRedirectURI},
	}}
	rr := httptest.NewRecorder()
	s.callbackPKCE(rr, httptest.NewRequest(http.MethodGet, "/api/auth/callback?state=state&code="+code, nil))
	if rr.Code != http.StatusBadRequest || !strings.Contains(rr.Body.String(), "invalid_grant") || !strings.Contains(rr.Body.String(), "AADSTS70000") {
		t.Fatal("missing token failure reason")
	}
	if strings.Contains(rr.Body.String(), code) || strings.Contains(s.pkce["state"].Error, code) {
		t.Fatal("failed exchange exposed authorization code")
	}
}

func TestStartPKCEUsesConfiguredRedirectURIExactly(t *testing.T) {
	const redirectURI = "https://app.example.test/api/auth/callback"
	t.Setenv("M365_REDIRECT_URI", redirectURI)
	t.Setenv("M365_PUBLIC_URL", "https://other.example.test")

	s := &Server{pkce: map[string]pendingPKCE{}}
	rr := httptest.NewRecorder()
	r := httptest.NewRequest(http.MethodPost, "/api/auth/start", nil)
	r.Host = "172.30.0.214"
	r.Header.Set("X-Forwarded-Host", "unregistered.example")
	r.Header.Set("X-Forwarded-Proto", "https")
	s.startPKCE(rr, r)

	var response struct {
		URL         string `json:"url"`
		RedirectURI string `json:"redirectUri"`
	}
	if err := json.NewDecoder(rr.Body).Decode(&response); err != nil {
		t.Fatal(err)
	}
	if got := response.RedirectURI; got != redirectURI {
		t.Fatalf("redirect URI = %q, want %q", got, redirectURI)
	}
	u, err := url.Parse(response.URL)
	if err != nil {
		t.Fatal(err)
	}
	if got := u.Query().Get("redirect_uri"); got != redirectURI {
		t.Fatalf("authorization redirect URI = %q, want %q", got, redirectURI)
	}
}

func TestPKCEStatusReportsPendingAndExpired(t *testing.T) {
	s := &Server{pkce: map[string]pendingPKCE{
		"pending": {Created: time.Now(), Status: "pending"},
		"expired": {Created: time.Now().Add(-11 * time.Minute), Status: "pending"},
	}}

	for _, tc := range []struct {
		state string
		want  string
	}{
		{state: "pending", want: "pending"},
		{state: "expired", want: "expired"},
	} {
		t.Run(tc.state, func(t *testing.T) {
			rr := httptest.NewRecorder()
			s.pkceStatus(rr, httptest.NewRequest(http.MethodGet, "/api/auth/status?state="+tc.state, nil))
			var response map[string]any
			if err := json.NewDecoder(rr.Body).Decode(&response); err != nil {
				t.Fatal(err)
			}
			if got := response["status"]; got != tc.want {
				t.Fatalf("status = %v, want %q", got, tc.want)
			}
		})
	}
}
