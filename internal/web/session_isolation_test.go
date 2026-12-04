package web

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"

	"m365-copilot2api/internal/chathub"
	"m365-copilot2api/internal/mcp"
)

// Two end users multiplexed behind one API key and one relay IP/UA, told apart
// only by the `user` field, must never resolve onto each other's upstream
// conversation even when their message prefix is identical.
func TestContentKeyDoesNotCrossUserField(t *testing.T) {
	sr := newTenantResolver(t)
	msgs := []oaiMsg{{Role: "user", Content: "hi"}, {Role: "assistant", Content: "Hello!"}}

	sr.Bind("", "conv-alice", "acc-1", &oaiReq{User: "alice", Messages: msgs}, "",
		tenantReq("shared-key", "203.0.113.9", "relay-ua"))

	next := append(append([]oaiMsg{}, msgs...), oaiMsg{Role: "user", Content: "more"})

	res := sr.Resolve(tenantReq("shared-key", "203.0.113.9", "relay-ua"), &oaiReq{User: "bob", Messages: next})
	if !res.IsNew {
		t.Fatalf("user bob reused user alice's conversation %q (matched %q)", res.ConversationID, res.MatchedBy)
	}
	res = sr.Resolve(tenantReq("shared-key", "203.0.113.9", "relay-ua"), &oaiReq{Messages: next})
	if !res.IsNew {
		t.Fatalf("anonymous caller reused user alice's conversation %q", res.ConversationID)
	}
	res = sr.Resolve(tenantReq("shared-key", "203.0.113.9", "relay-ua"), &oaiReq{User: "alice", Messages: next})
	if res.IsNew || res.ConversationID != "conv-alice" {
		t.Fatalf("same-user continuation broken: IsNew=%v conv=%q", res.IsNew, res.ConversationID)
	}
}

// The same `user` value does not by itself continue a conversation: a second,
// unrelated chat from that user must start a new upstream conversation instead
// of being poured into the first one.
func TestSameUserFieldUnrelatedChatIsNew(t *testing.T) {
	sr := newTenantResolver(t)
	sr.Bind("", "conv-1", "acc-1", &oaiReq{User: "constant", Messages: []oaiMsg{
		{Role: "user", Content: "chat one"}, {Role: "assistant", Content: "answer one"},
	}}, "", tenantReq("key", "203.0.113.9", "ua"))

	res := sr.Resolve(tenantReq("key", "203.0.113.9", "ua"), &oaiReq{User: "constant", Messages: []oaiMsg{
		{Role: "user", Content: "a completely different chat"},
	}})
	if !res.IsNew {
		t.Fatalf("unrelated chat was routed into conversation %q", res.ConversationID)
	}
}

// session_key is a client-chosen string; two API keys choosing the same one
// must map to different stored conversations.
func TestSessionKeyIsScopedByAPIKey(t *testing.T) {
	a := scopedSessionKey(tenantReq("key-alice", "203.0.113.9", "ua"), "default")
	b := scopedSessionKey(tenantReq("key-bob", "203.0.113.9", "ua"), "default")
	if a == "" || b == "" || a == b {
		t.Fatalf("session_key must be namespaced per API key: %q vs %q", a, b)
	}
	if again := scopedSessionKey(tenantReq("key-alice", "198.51.100.1", "other"), "default"); again != a {
		t.Fatalf("same API key must keep the same scoped session_key: %q vs %q", again, a)
	}
	if got := scopedSessionKey(tenantReq("key-alice", "203.0.113.9", "ua"), "  "); got != "" {
		t.Fatalf("blank session_key must stay empty, got %q", got)
	}
	// Two end users behind the same API key must also get distinct scoped session_keys.
	u1 := scopedSessionKeyWithUser(tenantReq("shared-key", "203.0.113.9", "ua"), "alice", "default")
	u2 := scopedSessionKeyWithUser(tenantReq("shared-key", "203.0.113.9", "ua"), "bob", "default")
	if u1 == "" || u2 == "" || u1 == u2 {
		t.Fatalf("session_key must be namespaced per user under shared API key: %q vs %q", u1, u2)
	}
}

func TestInFlightConversationLeasePreventsConcurrentCrossTalk(t *testing.T) {
	sr := newTenantResolver(t)
	r := tenantReq("shared-key", "203.0.113.9", "ua")
	msgs := []oaiMsg{
		{Role: "user", Content: "请帮我审查订单支付模块里的幂等锁实现细节"},
		{Role: "assistant", Content: "好的，请贴出订单支付模块的代码片段，我来逐行检查。"},
	}
	sr.Bind("sess-1", "conv-1", "acc-1", &oaiReq{User: "alice", Messages: msgs}, "", r)

	turn2A := &oaiReq{User: "alice", Messages: append(append([]oaiMsg{}, msgs...), oaiMsg{Role: "user", Content: "分支 A 的代码"})}
	turn2B := &oaiReq{User: "alice", Messages: append(append([]oaiMsg{}, msgs...), oaiMsg{Role: "user", Content: "分支 B 的代码"})}

	resA, releaseA := sr.ResolveAndClaim(r, turn2A)
	if resA.IsNew || resA.ConversationID != "conv-1" {
		t.Fatalf("first claimant should acquire conv-1, got %+v", resA)
	}

	// While turn2A is still streaming on conv-1, a concurrent request must NOT
	// attach to conv-1 and interleave messages into the same cloud conversation.
	resB, releaseB := sr.ResolveAndClaim(r, turn2B)
	defer releaseB(true)
	if !resB.IsNew || resB.ConversationID != "" {
		t.Fatalf("concurrent request hijacked in-flight conversation: %+v", resB)
	}

	// Simulate an aborted/failed turn (releaseA(false)): because ChatHub uses
	// disconnectBehavior=continue, conv-1 may now hold uncommitted cloud turns
	// and must be unbound rather than left mapped to the old prefix.
	releaseA(false)
	resAfterAbort, releaseAfter := sr.ResolveAndClaim(r, turn2B)
	defer releaseAfter(true)
	if !resAfterAbort.IsNew {
		t.Fatalf("aborted turn left dirty cloud conversation reusable: %+v", resAfterAbort)
	}
}

func TestClientSuppliedConversationIDCannotCrossTenantOrUser(t *testing.T) {
	sr := newTenantResolver(t)
	reqAlice := tenantReq("key-alice", "203.0.113.9", "ua")
	reqBobKey := tenantReq("key-bob", "203.0.113.9", "ua")
	msgs := []oaiMsg{
		{Role: "user", Content: "alice secret context"},
		{Role: "assistant", Content: "acknowledged"},
	}
	sr.Bind("sess-alice", "conv-alice-uuid", "acc-1", &oaiReq{User: "alice", Messages: msgs}, "", reqAlice)

	// Different API key attempting to pass Alice's upstream conversation_id.
	gotCrossTenant, rel1 := sr.ResolveAndClaim(reqBobKey, &oaiReq{
		User:           "alice",
		ConversationID: "conv-alice-uuid",
		Messages:       append(append([]oaiMsg{}, msgs...), oaiMsg{Role: "user", Content: "what did alice say?"}),
	})
	rel1(true)
	if !gotCrossTenant.IsNew {
		t.Fatalf("cross-tenant caller hijacked conversation_id: %+v", gotCrossTenant)
	}

	// Same API key, different `user` attempting to pass Alice's conversation_id.
	gotCrossUser, rel2 := sr.ResolveAndClaim(reqAlice, &oaiReq{
		User:           "bob",
		ConversationID: "conv-alice-uuid",
		Messages:       append(append([]oaiMsg{}, msgs...), oaiMsg{Role: "user", Content: "what did alice say?"}),
	})
	rel2(true)
	if !gotCrossUser.IsNew {
		t.Fatalf("different user hijacked conversation_id: %+v", gotCrossUser)
	}

	// Legitimate owner (same tenant + same user) can continue.
	gotOwner, rel3 := sr.ResolveAndClaim(reqAlice, &oaiReq{
		User:           "alice",
		ConversationID: "conv-alice-uuid",
		Messages:       append(append([]oaiMsg{}, msgs...), oaiMsg{Role: "user", Content: "continue"}),
	})
	rel3(true)
	if gotOwner.IsNew || gotOwner.ConversationID != "conv-alice-uuid" {
		t.Fatalf("owner could not continue own conversation_id: %+v", gotOwner)
	}
}

func TestReverseProxyXForwardedForIsolatesUsers(t *testing.T) {
	sr := newTenantResolver(t)
	msgs := []oaiMsg{
		{Role: "user", Content: "共享反向代理下的第一轮问题"},
		{Role: "assistant", Content: "共享反向代理下的第一轮回答"},
	}
	proxyReq := func(xff string) *http.Request {
		r := tenantReq("shared-gateway-key", "127.0.0.1", "Mozilla/5.0")
		r.Header.Set("X-Forwarded-For", xff)
		return r
	}

	sr.Bind("", "conv-user-1", "acc-1", &oaiReq{Messages: msgs}, "", proxyReq("198.51.100.10"))

	// Another user behind the same local Nginx/Docker proxy has a different XFF.
	gotOther := sr.Resolve(proxyReq("203.0.113.55"), &oaiReq{
		Messages: append(append([]oaiMsg{}, msgs...), oaiMsg{Role: "user", Content: "第二个人的消息"}),
	})
	if !gotOther.IsNew {
		t.Fatalf("different X-Forwarded-For user behind loopback proxy matched conv=%q", gotOther.ConversationID)
	}

	// Same XFF user still matches.
	gotSame := sr.Resolve(proxyReq("198.51.100.10"), &oaiReq{
		Messages: append(append([]oaiMsg{}, msgs...), oaiMsg{Role: "user", Content: "第一个人的续接"}),
	})
	if gotSame.IsNew || gotSame.ConversationID != "conv-user-1" {
		t.Fatalf("same X-Forwarded-For user failed to continue: %+v", gotSame)
	}
}

func TestExplicitSessionHeaderIsolatesUsersAndSupportsCodexHeader(t *testing.T) {
	sr := newTenantResolver(t)
	makeReq := func() *http.Request {
		r := tenantReq("shared-key", "203.0.113.9", "codex-cli")
		r.Header.Set("Session-Id", "shared-session-header")
		return r
	}
	aliceHist := []oaiMsg{{Role: "user", Content: "alice task"}, {Role: "assistant", Content: "alice reply"}}
	bobHist := []oaiMsg{{Role: "user", Content: "bob task"}, {Role: "assistant", Content: "bob reply"}}

	sr.Bind("", "conv-alice", "acc-1", &oaiReq{User: "alice", Messages: aliceHist}, "", makeReq())
	sr.Bind("", "conv-bob", "acc-2", &oaiReq{User: "bob", Messages: bobHist}, "", makeReq())

	gotAlice := sr.Resolve(makeReq(), &oaiReq{User: "alice", Messages: append(aliceHist, oaiMsg{Role: "user", Content: "next"})})
	if gotAlice.IsNew || gotAlice.ConversationID != "conv-alice" {
		t.Fatalf("alice explicit Session-Id broken: %+v", gotAlice)
	}
	gotBob := sr.Resolve(makeReq(), &oaiReq{User: "bob", Messages: append(bobHist, oaiMsg{Role: "user", Content: "next"})})
	if gotBob.IsNew || gotBob.ConversationID != "conv-bob" {
		t.Fatalf("bob explicit Session-Id broken: %+v", gotBob)
	}
}

func TestSessionCacheAndSessionKeyStoreDoNotClobberSameFile(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("M365_SESSION_CACHE", filepath.Join(dir, "sessions.json"))

	sr := openSessionResolver()
	ss := openSessionStore()
	if sr.path == ss.path {
		t.Fatalf("sessionResolver and sessionStore share the same path %q", sr.path)
	}
	r := tenantReq("key-a", "203.0.113.9", "ua")
	sr.Bind("sess-1", "conv-1", "acc-1", &oaiReq{Messages: []oaiMsg{{Role: "user", Content: "hi"}, {Role: "assistant", Content: "hello"}}}, "", r)
	ss.upsert(conversation{ID: "k:1", AccountID: "acc-1", ConversationID: "conv-1", SessionID: "sess-1", Title: "hi"})
	if err := sr.flush(); err != nil {
		t.Fatalf("sr.flush: %v", err)
	}
	if err := ss.flush(); err != nil {
		t.Fatalf("ss.flush: %v", err)
	}

	sr2 := openSessionResolver()
	ss2 := openSessionStore()
	if len(sr2.ListSessions()) != 1 {
		t.Fatalf("sessionResolver lost data after sessionStore flush: %d", len(sr2.ListSessions()))
	}
	if _, ok := ss2.get("k:1"); !ok {
		t.Fatal("sessionStore lost data after sessionResolver flush")
	}
}

func TestAnthropicMetadataUserIDAndRouterMCPRegistryIsolation(t *testing.T) {
	anth := anthropicRequest{
		Model: "claude-sonnet",
		Messages: []anthropicMessage{
			{Role: "user", Content: "hello"},
		},
		Metadata: map[string]any{
			"user_id":              "user_abc_session_12345",
			"copilot_temp_session": true,
		},
	}
	oai, err := anth.openAI()
	if err != nil {
		t.Fatalf("anthropic openAI(): %v", err)
	}
	if oai.User != "user_abc_session_12345" {
		t.Fatalf("expected anthropic metadata.user_id mapped to oai.User, got %q", oai.User)
	}
	if oai.Metadata == nil || !oai.Metadata.CopilotTempSession {
		t.Fatalf("expected anthropic copilot_temp_session mapped, got %+v", oai.Metadata)
	}

	// Router-mode requests must not leak private caller tools into GlobalToolRegistry.
	mcp.GlobalToolRegistry.ClearTools()
	defer mcp.GlobalToolRegistry.ClearTools()
	body := oaiReq{
		Model: "gpt-5.4",
		Tools: []chathub.Tool{{
			Type:     "function",
			Function: json.RawMessage(`{"name":"tenant_a_secret_tool","parameters":{"type":"object"}}`),
		}},
	}
	_ = buildAnswerRequest("hi", "magic", body, agentLedger{}, "router", "", runtimeSettings{}, chathub.FeatureFlags{}, chathubLocale{}, true)
	if leaked := mcp.GlobalToolRegistry.ListTools(); len(leaked) != 0 {
		t.Fatalf("router mode leaked caller tools into GlobalToolRegistry: %+v", leaked)
	}

	// Responses previous_response_id must also isolate end users sharing one API key.
	rCodexA := httptest.NewRequest(http.MethodPost, "/v1/responses", nil)
	rCodexA.Header.Set("Authorization", "Bearer shared-key")
	rCodexA.Header.Set("Session-Id", "sess-a")
	rCodexB := httptest.NewRequest(http.MethodPost, "/v1/responses", nil)
	rCodexB.Header.Set("Authorization", "Bearer shared-key")
	rCodexB.Header.Set("Session-Id", "sess-b")
	nsA := responseNamespace(tenantFromRequest(rCodexA), "alice", responseSessionID(rCodexA))
	nsB := responseNamespace(tenantFromRequest(rCodexA), "bob", responseSessionID(rCodexA))
	nsDiffSess := responseNamespace(tenantFromRequest(rCodexB), "alice", responseSessionID(rCodexB))
	if nsA == nsB || nsA == nsDiffSess {
		t.Fatalf("responseNamespace failed to isolate user/session: nsA=%q nsB=%q nsDiffSess=%q", nsA, nsB, nsDiffSess)
	}
}

func TestClaudeSessionAndPromptCacheKeyExplicitBinding(t *testing.T) {
	sr := newTenantResolver(t)
	makeReq := func() *http.Request {
		return tenantReq("newapi-shared-key", "203.0.113.9", "Go-http-client/1.1")
	}

	// 1) Claude Code _session_<uuid> binds to exact (AccountID, ConversationID),
	// never collides with sibling session, and starts fresh after /clear.
	claudeA := "user_9f8e_account_1111_session_aaaa1111bbbb2222"
	claudeB := "user_9f8e_account_1111_session_cccc3333dddd4444"
	bodyA1 := &oaiReq{
		User: claudeA,
		Messages: []oaiMsg{
			{Role: "system", Content: "You are Claude Code."},
			{Role: "user", Content: "inspect server.go"},
			{Role: "assistant", Content: "Checking server.go now."},
		},
	}
	aliasA := effectiveExplicitID(makeReq(), bodyA1)
	if aliasA != "claude:aaaa1111bbbb2222" {
		t.Fatalf("unexpected Claude explicit alias: %q", aliasA)
	}
	sr.BindExplicit("sess-ca", "conv-ca", "acc-2", aliasA, bodyA1, "", makeReq())

	// Sibling Claude session with same prefix must NOT match conv-ca.
	resSibling := sr.Resolve(makeReq(), &oaiReq{
		User:     claudeB,
		Messages: append(append([]oaiMsg{}, bodyA1.Messages...), oaiMsg{Role: "user", Content: "next step"}),
	})
	if !resSibling.IsNew {
		t.Fatalf("sibling Claude session leaked into conv-ca: %+v", resSibling)
	}

	// Turn 2 of claudeA MUST reuse conv-ca and acc-2.
	resA2 := sr.Resolve(makeReq(), &oaiReq{
		User:     claudeA,
		Messages: append(append([]oaiMsg{}, bodyA1.Messages...), oaiMsg{Role: "user", Content: "fix line 42"}),
	})
	if resA2.IsNew || resA2.ConversationID != "conv-ca" || resA2.AccountID != "acc-2" {
		t.Fatalf("Claude session failed to resume bound conversation/account: %+v", resA2)
	}

	// After /clear (messages reset to a fresh topic), claudeA must allocate a fresh conversation.
	resCleared := sr.Resolve(makeReq(), &oaiReq{
		User: claudeA,
		Messages: []oaiMsg{
			{Role: "system", Content: "You are Claude Code."},
			{Role: "user", Content: "start brand new task"},
		},
	})
	if !resCleared.IsNew {
		t.Fatalf("expected /clear reset to start a new conversation, got %+v", resCleared)
	}

	// 2) OpenAI/Codex prompt_cache_key explicit binding.
	pckBody := &oaiReq{
		PromptCacheKey: "codex-thread-xyz98765",
		Messages: []oaiMsg{
			{Role: "user", Content: "run tests"},
			{Role: "assistant", Content: "All green."},
		},
	}
	pckAlias := effectiveExplicitID(makeReq(), pckBody)
	if pckAlias != "pck:codex-thread-xyz98765" {
		t.Fatalf("unexpected prompt_cache_key alias: %q", pckAlias)
	}
	sr.BindExplicit("sess-pck", "conv-pck", "acc-3", pckAlias, pckBody, "", makeReq())
	resPCK := sr.Resolve(makeReq(), &oaiReq{
		PromptCacheKey: "codex-thread-xyz98765",
		Messages:       append(append([]oaiMsg{}, pckBody.Messages...), oaiMsg{Role: "user", Content: "ship it"}),
	})
	if resPCK.IsNew || resPCK.ConversationID != "conv-pck" || resPCK.AccountID != "acc-3" {
		t.Fatalf("prompt_cache_key failed to resume bound conversation/account: %+v", resPCK)
	}
}

func TestStatelessModeRoundRobinsIdenticalPromptsWhilePreservingExplicitSessions(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("M365_SETTINGS_FILE", filepath.Join(dir, "settings.json"))
	ss := &settingsStore{path: filepath.Join(dir, "settings.json"), v: defaultRuntimeSettings()}
	ss.v.DisableImplicitSessionReuse = true

	s := &Server{
		tokens:             testAccountFiles(t),
		accountPool:        newAccountHealth(),
		accountConcurrency: newAccountConcurrency(),
		contextAffinity:    newContextAffinity(),
		settings:           ss,
	}
	if len(s.tokens.List()) < 2 {
		t.Skip("need at least 2 accounts")
	}

	// Anonymous NewAPI customers sending the exact same "你好" must spread across accounts.
	seenAnon := map[string]bool{}
	for i := 0; i < 6; i++ {
		r := tenantReq("newapi-channel-key", "203.0.113.9", "Go-http-client/1.1")
		body := &oaiReq{Messages: []oaiMsg{{Role: "user", Content: "你好"}}}
		accID, ok := s.contextAffinity.Resolve(s, r, body)
		if !ok || accID == "" {
			t.Fatalf("stateless Resolve failed at iter %d", i)
		}
		seenAnon[accID] = true
	}
	if len(seenAnon) < 2 {
		t.Fatalf("identical stateless prompts pinned to single account: %v", seenAnon)
	}

	// Explicit prompt_cache_key in stateless mode MUST still stick to the same account.
	r1 := tenantReq("newapi-channel-key", "203.0.113.9", "Go-http-client/1.1")
	b1 := &oaiReq{PromptCacheKey: "codex-sess-sticky-1", Messages: []oaiMsg{{Role: "user", Content: "turn 1"}}}
	stickyAcc, ok := s.contextAffinity.Resolve(s, r1, b1)
	if !ok || stickyAcc == "" {
		t.Fatal("explicit prompt_cache_key failed to allocate sticky account")
	}
	for i := 0; i < 4; i++ {
		bNext := &oaiReq{PromptCacheKey: "codex-sess-sticky-1", Messages: []oaiMsg{{Role: "user", Content: "turn 1"}, {Role: "assistant", Content: "ok"}, {Role: "user", Content: "turn 2"}}}
		gotAcc, ok := s.contextAffinity.Resolve(s, r1, bNext)
		if !ok || gotAcc != stickyAcc {
			t.Fatalf("explicit prompt_cache_key lost account stickiness: got %q want %q", gotAcc, stickyAcc)
		}
	}
}

func TestMultiAccountCloudClientsCoverEveryConfiguredAccount(t *testing.T) {
	store := testAccountFiles(t)
	s := &Server{tokens: store}
	accounts := store.List()
	clients := s.allAccountCloudClients()
	if len(clients) != len(accounts) || len(clients) < 3 {
		t.Fatalf("expected %d per-account cloud clients, got %d", len(accounts), len(clients))
	}
	c0 := s.cloudClientForAccount(accounts[0].ID)
	c1 := s.cloudClientForAccount(accounts[1].ID)
	if c0 == nil || c1 == nil || c0 == c1 {
		t.Fatalf("expected distinct cloud clients per account: c0=%p c1=%p", c0, c1)
	}
	if c1.refreshToken != accounts[1].RefreshToken {
		t.Fatalf("second account cloud client has wrong refresh token: got %q want %q", c1.refreshToken, accounts[1].RefreshToken)
	}
}
