package web

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"sort"
	"strings"
	"sync"
	"time"
)

func emptyMessageContent(v any) bool {
	if v == nil {
		return true
	}
	if s, ok := v.(string); ok {
		return strings.TrimSpace(s) == ""
	}
	return false
}

type contextBinding struct {
	AccountID      string    `json:"accountId"`
	ConversationID string    `json:"conversationId"`
	SessionID      string    `json:"sessionId"`
	LastUsedAt     time.Time `json:"lastUsedAt"`
	Hash           string    `json:"hash"`
	Messages       []oaiMsg  `json:"messages,omitempty"`
	ExplicitID     string    `json:"explicitId,omitempty"`
	Tenant         string    `json:"tenant,omitempty"`
	User           string    `json:"user,omitempty"`
	IPFinger       string    `json:"ipFinger,omitempty"`
}

func affinityScope(tenant, user string) string {
	if user == "" {
		return tenant
	}
	return tenant + "\x00" + user
}

type contextAffinity struct {
	mu         sync.Mutex
	ttl        time.Duration
	max        int
	bindings   map[string]contextBinding
	byHash     map[string]string
	byExplicit map[string]string
}

func newContextAffinity() *contextAffinity {
	return &contextAffinity{
		ttl:        2 * time.Hour,
		max:        1000,
		bindings:   map[string]contextBinding{},
		byHash:     map[string]string{},
		byExplicit: map[string]string{},
	}
}

func (c *contextAffinity) evictLocked(now time.Time) {
	for k, b := range c.bindings {
		if now.Sub(b.LastUsedAt) > c.ttl {
			scope := affinityScope(b.Tenant, b.User)
			delete(c.bindings, k)
			if b.Hash != "" {
				if c.byHash[scope+":"+b.Hash] == k {
					delete(c.byHash, scope+":"+b.Hash)
				}
			}
			if b.ExplicitID != "" {
				if c.byExplicit[scope+":"+b.ExplicitID] == k {
					delete(c.byExplicit, scope+":"+b.ExplicitID)
				}
			}
		}
	}
	if len(c.bindings) <= c.max {
		return
	}
	ids := make([]string, 0, len(c.bindings))
	last := make(map[string]time.Time, len(c.bindings))
	for k, b := range c.bindings {
		ids = append(ids, k)
		last[k] = b.LastUsedAt
	}
	sort.Slice(ids, func(i, j int) bool { return last[ids[i]].Before(last[ids[j]]) })
	for _, k := range ids[:len(c.bindings)-c.max] {
		b := c.bindings[k]
		scope := affinityScope(b.Tenant, b.User)
		delete(c.bindings, k)
		if b.Hash != "" && c.byHash[scope+":"+b.Hash] == k {
			delete(c.byHash, scope+":"+b.Hash)
		}
		if b.ExplicitID != "" && c.byExplicit[scope+":"+b.ExplicitID] == k {
			delete(c.byExplicit, scope+":"+b.ExplicitID)
		}
	}
}

func canonicalContentForAffinity(v any) any {
	switch x := v.(type) {
	case nil, string, bool, float64:
		return x
	case json.Number:
		return x
	case []any:
		out := make([]any, len(x))
		for i, e := range x {
			out[i] = canonicalContentForAffinity(e)
		}
		return out
	case map[string]any:
		out := make(map[string]any, len(x))
		for k, e := range x {
			out[k] = canonicalContentForAffinity(e)
		}
		return out
	default:
		b, _ := json.Marshal(x)
		var m any
		if json.Unmarshal(b, &m) == nil {
			return canonicalContentForAffinity(m)
		}
		return x
	}
}

func affinityMessageCanon(m oaiMsg) map[string]any {
	content := canonicalContentForAffinity(m.Content)
	if len(m.ToolCalls) > 0 && emptyMessageContent(m.Content) {
		content = ""
	}
	out := map[string]any{
		"role":    strings.ToLower(strings.TrimSpace(m.Role)),
		"content": content,
	}
	if m.Name != "" {
		out["name"] = m.Name
	}
	if m.ToolCallID != "" {
		out["tool_call_id"] = m.ToolCallID
	}
	if len(m.ToolCalls) > 0 {
		calls := make([]map[string]any, 0, len(m.ToolCalls))
		for _, call := range m.ToolCalls {
			fn, _ := call["function"].(map[string]any)
			name := ""
			if fn != nil {
				name, _ = fn["name"].(string)
			}
			args := any(nil)
			if fn != nil {
				args = canonicalContentForAffinity(fn["arguments"])
				if s, ok := args.(string); ok {
					var dec any
					if json.Unmarshal([]byte(s), &dec) == nil {
						args = canonicalContentForAffinity(dec)
					}
				}
			}
			calls = append(calls, map[string]any{"name": name, "arguments": args})
		}
		out["tool_calls"] = calls
	}
	return out
}

func contextHash(messages []oaiMsg) string {
	if len(messages) == 0 {
		return ""
	}
	canon := make([]map[string]any, len(messages))
	for i, m := range messages {
		canon[i] = affinityMessageCanon(m)
	}
	b, _ := json.Marshal(canon)
	h := sha256.Sum256(b)
	return hex.EncodeToString(h[:])
}

func (c *contextAffinity) lookupPrefixLocked(tenant, user, ipFinger string, messages []oaiMsg) (string, int) {
	bestKey := ""
	bestN := 0
	var bestTime time.Time
	for k, b := range c.bindings {
		if b.Tenant != tenant || b.User != user {
			continue
		}
		if b.IPFinger != "" && ipFinger != "" && b.IPFinger != ipFinger {
			continue
		}
		if len(b.Messages) == 0 || len(messages) < len(b.Messages) {
			continue
		}
		n := len(b.Messages)
		match := true
		for i := 0; i < n; i++ {
			if !messagesEqual(b.Messages[i], messages[i]) {
				match = false
				break
			}
		}
		if !match {
			continue
		}
		if n > bestN || (n == bestN && b.LastUsedAt.After(bestTime)) {
			bestKey = k
			bestN = n
			bestTime = b.LastUsedAt
		}
	}
	return bestKey, bestN
}

// Resolve returns accountID for given context if sticky exists, or allocates a new one via round-robin.
// Caller must respect explicit accountId/conversation binding before calling this: if those are present,
// this function returns ("", false) meaning no affinity decision.
// Thread-safe.
func (c *contextAffinity) Resolve(s *Server, r *http.Request, body *oaiReq) (string, bool) {
	if c == nil || s == nil || body == nil {
		return "", false
	}
	if strings.TrimSpace(body.AccountID) != "" {
		return "", false
	}
	if body.ConversationID != "" || body.SessionID != "" || body.SessionKey != "" {
		return "", false
	}
	tenant := tenantFromRequest(r)
	user := body.User
	scope := affinityScope(tenant, user)
	ipFinger := clientIPFingerprint(r)
	explicitID := explicitSessionHeader(r)
	if explicitID == "" {
		explicitID = explicitBodySessionAlias(body)
	}
	// Prefer explicit session header / body key as affinity key if present
	if explicitID != "" {
		c.mu.Lock()
		defer c.mu.Unlock()
		c.evictLocked(time.Now())
		scopedKey := scope + ":" + explicitID
		if key, ok := c.byExplicit[scopedKey]; ok {
			if b, ok := c.bindings[key]; ok {
				if b.Tenant == tenant && b.User == user && s.accountUsable(b.AccountID) {
					b.LastUsedAt = time.Now()
					c.bindings[key] = b
					return b.AccountID, true
				}
			}
		}
		// allocate new for this explicit session
		accID := c.pickNextHealthyLocked(s)
		if accID == "" {
			return "", false
		}
		key := scopedKey
		if _, exists := c.bindings[key]; exists {
			key = scopedKey + ":" + contextHash(body.Messages)
		}
		b := contextBinding{AccountID: accID, LastUsedAt: time.Now(), Hash: contextHash(body.Messages), Messages: cloneMessages(body.Messages), ExplicitID: explicitID, Tenant: tenant, User: user, IPFinger: ipFinger}
		c.bindings[key] = b
		c.byExplicit[scopedKey] = key
		if b.Hash != "" {
			c.byHash[scope+":"+b.Hash] = key
		}
		return accID, true
	}

	hash := contextHash(body.Messages)
	if hash == "" {
		return "", false
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	c.evictLocked(time.Now())
	if s.implicitSessionReuseDisabled() {
		accID := c.pickNextHealthyLocked(s)
		if accID == "" {
			return "", false
		}
		return accID, true
	}
	scopedHash := scope + ":" + hash
	if key, ok := c.byHash[scopedHash]; ok {
		if b, ok := c.bindings[key]; ok {
			if b.Tenant == tenant && b.User == user && (b.IPFinger == "" || ipFinger == "" || b.IPFinger == ipFinger) && s.accountUsable(b.AccountID) {
				b.LastUsedAt = time.Now()
				c.bindings[key] = b
				return b.AccountID, true
			}
		}
	}
	if key, _ := c.lookupPrefixLocked(tenant, user, ipFinger, body.Messages); key != "" {
		if b, ok := c.bindings[key]; ok {
			if b.Tenant == tenant && b.User == user && s.accountUsable(b.AccountID) {
				newHash := hash
				// migrate binding to new hash (sticky continuation)
				oldHash := b.Hash
				b.Hash = newHash
				b.Messages = cloneMessages(body.Messages)
				b.LastUsedAt = time.Now()
				c.bindings[key] = b
				if oldHash != "" && oldHash != newHash {
					delete(c.byHash, scope+":"+oldHash)
				}
				c.byHash[scope+":"+newHash] = key
				return b.AccountID, true
			}
		}
	}
	accID := c.pickNextHealthyLocked(s)
	if accID == "" {
		return "", false
	}
	key := scopedHash
	if _, exists := c.bindings[key]; exists {
		key = scopedHash + ":" + hex.EncodeToString([]byte(time.Now().Format(time.RFC3339Nano)))[:8]
	}
	b := contextBinding{AccountID: accID, LastUsedAt: time.Now(), Hash: hash, Messages: cloneMessages(body.Messages), Tenant: tenant, User: user, IPFinger: ipFinger}
	c.bindings[key] = b
	c.byHash[scopedHash] = key
	return accID, true
}

// ForgetAccount drops every sticky binding that points at accountID. Call it
// when an account turns out to be unusable so later requests are re-routed
// instead of repeatedly hitting a dead account.
func (c *contextAffinity) ForgetAccount(accountID string) {
	if c == nil || accountID == "" {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	for k, b := range c.bindings {
		if b.AccountID != accountID {
			continue
		}
		scope := affinityScope(b.Tenant, b.User)
		delete(c.bindings, k)
		if b.Hash != "" && c.byHash[scope+":"+b.Hash] == k {
			delete(c.byHash, scope+":"+b.Hash)
		}
		if b.ExplicitID != "" && c.byExplicit[scope+":"+b.ExplicitID] == k {
			delete(c.byExplicit, scope+":"+b.ExplicitID)
		}
	}
}

func (c *contextAffinity) ForgetConversation(conversationID string) {
	if c == nil || conversationID == "" {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	for k, b := range c.bindings {
		if b.ConversationID != conversationID {
			continue
		}
		scope := affinityScope(b.Tenant, b.User)
		delete(c.bindings, k)
		if b.Hash != "" && c.byHash[scope+":"+b.Hash] == k {
			delete(c.byHash, scope+":"+b.Hash)
		}
		if b.ExplicitID != "" && c.byExplicit[scope+":"+b.ExplicitID] == k {
			delete(c.byExplicit, scope+":"+b.ExplicitID)
		}
	}
}

func (c *contextAffinity) pickNextHealthyLocked(s *Server) string {
	accounts := s.tokens.List()
	if len(accounts) == 0 {
		return ""
	}
	used := make(map[string]bool, len(c.bindings))
	for _, b := range c.bindings {
		if time.Since(b.LastUsedAt) < 5*time.Minute {
			used[b.AccountID] = true
		}
	}
	// Visit each account at most once in round-robin order. Previously looping
	// len(accounts)*2 times called Next() 2*N times (0 mod N) whenever all N
	// accounts were recently used, pinning every subsequent request onto the same
	// first account instead of rotating across the pool.
	tried := make(map[string]bool, len(accounts))
	bestFallback := ""
	bestInflight := int(^uint(0) >> 1)
	for attempts := 0; len(tried) < len(accounts) && attempts < len(accounts)*2+1; attempts++ {
		acc, ok := s.tokens.Next()
		if !ok {
			break
		}
		if tried[acc.ID] {
			continue
		}
		tried[acc.ID] = true
		if !s.accountAvailable(acc.ID) {
			continue
		}
		if !used[acc.ID] {
			return acc.ID
		}
		inf := 0
		if s.accountConcurrency != nil {
			inf = s.accountConcurrency.Inflight(acc.ID)
		}
		if bestFallback == "" || inf < bestInflight {
			bestFallback = acc.ID
			bestInflight = inf
		}
	}
	// Advance cursor by 1 step after a full N-step scan so consecutive callers
	// start at the next account rather than repeating 0 mod N.
	if bestFallback != "" && len(accounts) > 1 {
		_, _ = s.tokens.Next()
	}
	return bestFallback
}

func (c *contextAffinity) BindConversation(accountID, conversationID, sessionID string, body *oaiReq, r *http.Request) {
	if c == nil || accountID == "" || body == nil {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	tenant := tenantFromRequest(r)
	user := body.User
	scope := affinityScope(tenant, user)
	ipFinger := clientIPFingerprint(r)
	hash := contextHash(body.Messages)
	explicitID := explicitSessionHeader(r)
	if explicitID == "" {
		explicitID = explicitBodySessionAlias(body)
	}
	scopedKey := scope + ":" + explicitID
	scopedHash := scope + ":" + hash
	if explicitID != "" {
		if key, ok := c.byExplicit[scopedKey]; ok {
			if b, ok := c.bindings[key]; ok && b.Tenant == tenant && b.User == user {
				b.AccountID = accountID
				b.ConversationID = conversationID
				b.SessionID = sessionID
				b.LastUsedAt = time.Now()
				if hash != "" {
					oldHash := b.Hash
					b.Hash = hash
					b.Messages = cloneMessages(body.Messages)
					if oldHash != "" && oldHash != hash {
						delete(c.byHash, scope+":"+oldHash)
					}
					c.byHash[scopedHash] = key
				}
				c.bindings[key] = b
				return
			}
		}
	}
	if hash != "" {
		if key, ok := c.byHash[scopedHash]; ok {
			if b, ok := c.bindings[key]; ok && b.Tenant == tenant && b.User == user && (b.IPFinger == "" || ipFinger == "" || b.IPFinger == ipFinger) {
				b.AccountID = accountID
				b.ConversationID = conversationID
				b.SessionID = sessionID
				b.LastUsedAt = time.Now()
				b.Messages = cloneMessages(body.Messages)
				c.bindings[key] = b
				return
			}
		}
	}
	// also check prefix match for continuation
	if key, _ := c.lookupPrefixLocked(tenant, user, ipFinger, body.Messages); key != "" {
		if b, ok := c.bindings[key]; ok {
			if b.Tenant == tenant && b.User == user {
				b.AccountID = accountID
				b.ConversationID = conversationID
				b.SessionID = sessionID
				b.LastUsedAt = time.Now()
				if hash != "" {
					oldHash := b.Hash
					b.Hash = hash
					b.Messages = cloneMessages(body.Messages)
					if oldHash != "" && oldHash != hash {
						delete(c.byHash, scope+":"+oldHash)
					}
					c.byHash[scopedHash] = key
				}
				c.bindings[key] = b
			}
			return
		}
	}
}
