package auth

import (
	"errors"
	"io"
	"net/http"
	"strings"
	"testing"

	"m365-copilot2api/internal/outbound"
)

func TestROPCEndpoint(t *testing.T) {
	const base = "https://login.microsoftonline.com"
	for _, path := range []string{"", "/", "/common", "/common/", "/organizations", "/organizations/", "/contoso.onmicrosoft.com/", "/a2818c04-bacf-426b-9e1c-de51481278b6"} {
		want := strings.Trim(path, "/")
		if want == "" || want == "common" {
			want = "organizations"
		}
		got, err := ropcEndpoint(base + path)
		if err != nil || got != base+"/"+want+"/oauth2/v2.0/token" {
			t.Errorf("authority %q: got %q, %v", path, got, err)
		}
	}
	for _, bad := range []string{base + "/consumers", base + "/common/organizations", base + "/..", "http://login.microsoftonline.com", "https://example.com", base + "@example.com"} {
		if _, err := ropcEndpoint(bad); err == nil {
			t.Errorf("accepted %q", bad)
		}
	}
}

type ropcTransport func(*http.Request) (*http.Response, error)

func (f ropcTransport) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestROPCRequest(t *testing.T) {
	t.Setenv("M365_BROWSER_AUTHORITY", DefaultAuthority)
	t.Setenv("M365_BROWSER_CLIENT_ID", "test-client")
	t.Setenv("M365_BROWSER_SCOPE", "test-scope")
	client := outbound.HTTPClient()
	old := client.Transport
	t.Cleanup(func() { client.Transport = old })
	const user, password = "a+b@example.com", "fake+&=%"
	code, body := 200, `{"access_token":"test-token","refresh_token":"test-refresh","expires_in":3600}`
	client.Transport = ropcTransport(func(r *http.Request) (*http.Response, error) {
		if r.Method != "POST" || r.URL.String() != "https://login.microsoftonline.com/organizations/oauth2/v2.0/token" {
			t.Fatal("unexpected request or redirect")
		}
		if err := r.ParseForm(); err != nil || r.PostForm.Get("grant_type") != "password" ||
			r.PostForm.Get("username") != user || r.PostForm.Get("password") != password ||
			r.PostForm.Get("client_id") != "test-client" || r.PostForm.Get("scope") != "test-scope" {
			t.Fatal("incorrect ROPC form")
		}
		return &http.Response{StatusCode: code, Header: http.Header{"Location": {"https://example.com/"}}, Body: io.NopCloser(strings.NewReader(body))}, nil
	})
	tok, err := ROPC(user, password)
	if err != nil || !tok.Valid() || tok.RefreshToken != "test-refresh" {
		t.Fatalf("ROPC success case: %v", err)
	}
	code, body = 400, `{"error":"invalid_grant","error_description":"AADSTS50076: private details"}`
	_, err = ROPC(user, password)
	var oauth *OAuthError
	if !errors.As(err, &oauth) || oauth.AADSTS != "AADSTS50076" || strings.Contains(err.Error(), "private") {
		t.Fatal("expected sanitized OAuth error with AADSTS code")
	}
	code, body = 307, "{}"
	if _, err := ROPC(user, password); err == nil {
		t.Fatal("redirect should be rejected")
	}
}
