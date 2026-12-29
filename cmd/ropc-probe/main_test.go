package main

import (
	"context"
	"errors"
	"strings"
	"testing"

	"m365-copilot2api/internal/auth"
	"m365-copilot2api/internal/chathub"
)

func TestProbeUsesOnlyLoginToken(t *testing.T) {
	tok := auth.TokenSet{HomeOID: "oid", TenantID: "tid", AccessToken: "test-token"}
	calls := 0
	err := probe(tok, func(ctx context.Context, acc chathub.Account, req chathub.Request) (chathub.Result, error) {
		calls++
		if acc.AccessToken != tok.AccessToken || acc.OID != tok.HomeOID || acc.TID != tok.TenantID {
			t.Fatal("wrong account")
		}
		if _, ok := ctx.Deadline(); !ok || !req.Started || !req.DisableMemory || !strings.Contains(req.Text, "PONG") {
			t.Fatal("unexpected probe request")
		}
		return chathub.Result{Text: "**PONG**\n"}, nil
	})
	if err != nil || calls != 1 {
		t.Fatalf("calls=%d, error=%v", calls, err)
	}
}

func TestProbeRejectsFailures(t *testing.T) {
	tok := auth.TokenSet{HomeOID: "oid", TenantID: "tid", AccessToken: "test-token"}
	for _, tc := range []struct {
		reply string
		err   error
		want  string
	}{
		{"", nil, "PONG"},
		{"not PONG", nil, "PONG"},
		{"PONG", errors.New("url?access_token=test-token"), "请求未完成"},
		{"", chathub.ErrRateLimitNotice, "限流"},
		{"", &chathub.DialError{Status: 403}, "403"},
	} {
		err := probe(tok, func(context.Context, chathub.Account, chathub.Request) (chathub.Result, error) {
			return chathub.Result{Text: tc.reply}, tc.err
		})
		if err == nil || strings.Contains(err.Error(), tok.AccessToken) || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("expected safe diagnostic containing %q", tc.want)
		}
	}
	if err := probe(auth.TokenSet{}, nil); err == nil {
		t.Fatal("incomplete account should fail before chat")
	}
}

func TestCallbackCode(t *testing.T) {
	const redirect = auth.DefaultRedirectURI
	const state = "this-session"
	code, err := callbackCode(redirect+"?code=a%2Bb&state="+state, redirect, state)
	if err != nil || code != "a+b" {
		t.Fatalf("valid callback rejected: %v", err)
	}
	for _, raw := range []string{
		"https://example.org/?code=secret&state=this-session",
		redirect + "/wrong?code=secret&state=this-session",
		redirect + "?code=secret",
		redirect + "?code=secret&state=another-session",
		redirect + "?code=secret&state=this-session&state=another-session",
		redirect + "?code=secret&state=this-session&code=extra",
		redirect + "?error=access_denied&state=this-session",
		redirect + "?error=access_denied&state=this-session&code=secret",
	} {
		if got, err := callbackCode(raw, redirect, state); err == nil || got != "" || strings.Contains(err.Error(), "secret") {
			t.Fatal("invalid callback accepted or displayed")
		}
	}
}

func TestClientCredentialsDiagnostic(t *testing.T) {
	err := &auth.OAuthError{HTTPStatus: 401, Code: "invalid_client", AADSTS: "AADSTS7000218"}
	got := diagnostic(err)
	if !strings.Contains(got, "AADSTS7000218") || !strings.Contains(got, "客户端凭据") {
		t.Fatal("missing application diagnosis")
	}
}
