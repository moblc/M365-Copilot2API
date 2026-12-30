package web

import (
	"errors"
	"net/url"
	"slices"
	"strings"
)

type pkceCallback struct {
	state, code, oauthError string
	pasted                  *url.URL
}

// A pasted URL is data only. The token exchange always uses the server's
// configured endpoint and the redirect saved when this flow started.
func parsePKCECallback(raw string) (pkceCallback, error) {
	var result pkceCallback
	var full string
	// Preserve the legacy bare pasted URL and unescaped ?url=https://... forms.
	unwrapped := strings.TrimPrefix(raw, "url=")
	switch {
	case strings.HasPrefix(unwrapped, "https://"), strings.HasPrefix(unwrapped, "http://"),
		strings.HasPrefix(unwrapped, "login.microsoftonline.com/"):
		full = unwrapped
	default:
		q, err := url.ParseQuery(raw)
		if err != nil {
			return result, errors.New("invalid callback query encoding")
		}
		if q.Has("url") {
			if len(q) != 1 || len(q["url"]) != 1 || q.Get("url") == "" {
				return result, errors.New("provide one complete callback URL in url")
			}
			full = q.Get("url")
		}
	}
	if full != "" {
		if strings.HasPrefix(full, "login.microsoftonline.com/") {
			full = "https://" + full
		}
		u, err := url.Parse(full)
		if err != nil || u.User != nil || u.Host == "" || (u.Scheme != "http" && u.Scheme != "https") || u.Fragment != "" {
			return result, errors.New("invalid callback URL")
		}
		result.pasted = u
		raw = u.RawQuery
	}
	q, err := url.ParseQuery(raw)
	if err != nil || q.Has("url") || len(q["state"]) != 1 || q.Get("state") == "" {
		return result, errors.New("missing or invalid state")
	}
	if len(q["code"])+len(q["error"]) != 1 || (q.Get("code") == "" && q.Get("error") == "") {
		return result, errors.New("expected one authorization code or OAuth error")
	}
	result.state, result.code, result.oauthError = q.Get("state"), q.Get("code"), q.Get("error")
	return result, nil
}

func (c pkceCallback) matchesRedirect(redirect string) bool {
	if c.pasted == nil {
		return true // OAuth provider delivered code and state directly.
	}
	want, err := url.Parse(redirect)
	if err != nil || c.pasted.Scheme != want.Scheme || !strings.EqualFold(c.pasted.Host, want.Host) ||
		c.pasted.EscapedPath() != want.EscapedPath() {
		return false
	}
	got := c.pasted.Query()
	for key, vals := range want.Query() {
		if !slices.Equal(vals, got[key]) {
			return false
		}
	}
	return true
}

// The callback can be supplied by anyone. Do not echo arbitrary OAuth error
// strings or error_description into the API response or pending-state store.
func publicOAuthCode(code string) string {
	switch code {
	case "invalid_request", "unauthorized_client", "access_denied", "unsupported_response_type",
		"invalid_scope", "server_error", "temporarily_unavailable", "interaction_required",
		"login_required", "account_selection_required", "consent_required", "invalid_grant",
		"invalid_client", "unsupported_grant_type", "invalid_resource", "invalid_request_uri":
		return code
	default:
		return "authorization_failed"
	}
}
