package web

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/url"
	"os"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"m365-copilot2api/internal/auth"
)

type M365CloudClient struct {
	mu           sync.Mutex
	clientID     string
	tenantID     string
	refreshToken string
	accessToken  string
	expiresAt    time.Time
	httpClient   *http.Client
}

func NewM365CloudClient(clientID, tenantID, refreshToken string) *M365CloudClient {
	return NewM365CloudClientWithHTTP(clientID, tenantID, refreshToken, nil)
}

func NewM365CloudClientWithHTTP(clientID, tenantID, refreshToken string, httpClient *http.Client) *M365CloudClient {
	if httpClient == nil {
		httpClient = &http.Client{Timeout: 30 * time.Second}
	}
	if strings.TrimSpace(tenantID) == "" {
		tenantID = "common"
	}
	return &M365CloudClient{
		clientID:     clientID,
		tenantID:     tenantID,
		refreshToken: refreshToken,
		httpClient:   httpClient,
	}
}

func (c *M365CloudClient) updateRefreshToken(newToken string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if newToken != "" && newToken != c.refreshToken {
		c.refreshToken = newToken
	}
}

func (c *M365CloudClient) getAccessToken() (string, error) {
	c.mu.Lock()
	if c.accessToken != "" && time.Now().Before(c.expiresAt.Add(-2*time.Minute)) {
		token := c.accessToken
		c.mu.Unlock()
		return token, nil
	}
	c.mu.Unlock()

	c.mu.Lock()
	defer c.mu.Unlock()

	if c.accessToken != "" && time.Now().Before(c.expiresAt.Add(-2*time.Minute)) {
		return c.accessToken, nil
	}

	v := url.Values{}
	v.Set("client_id", c.clientID)
	v.Set("refresh_token", c.refreshToken)
	v.Set("grant_type", "refresh_token")
	v.Set("scope", "https://m365.cloud.microsoft/v2/.default")
	payload := v.Encode()

	resp, err := c.httpClient.Post(
		fmt.Sprintf("https://login.microsoftonline.com/%s/oauth2/v2.0/token", c.tenantID),
		"application/x-www-form-urlencoded",
		strings.NewReader(payload),
	)
	if err != nil {
		return "", fmt.Errorf("token refresh: %w", err)
	}
	defer resp.Body.Close()

	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return "", fmt.Errorf("read token response: %w", err)
	}

	var result struct {
		AccessToken  string `json:"access_token"`
		RefreshToken string `json:"refresh_token"`
		ExpiresIn    int    `json:"expires_in"`
		Error        string `json:"error"`
		ErrorDesc    string `json:"error_description"`
	}
	if err := json.Unmarshal(body, &result); err != nil {
		return "", fmt.Errorf("parse token response: %w", err)
	}
	if result.Error != "" {
		return "", fmt.Errorf("token error: %s - %s", result.Error, result.ErrorDesc)
	}

	c.accessToken = result.AccessToken
	c.expiresAt = time.Now().Add(time.Duration(result.ExpiresIn) * time.Second)
	if result.RefreshToken != "" {
		c.refreshToken = result.RefreshToken
	}

	log.Printf("[m365-cloud] token refreshed, expires in %ds", result.ExpiresIn)
	return c.accessToken, nil
}

func (c *M365CloudClient) doAPI(action string, payload map[string]any) (map[string]any, error) {
	token, err := c.getAccessToken()
	if err != nil {
		return nil, err
	}

	reqBody := map[string]any{
		"action": action,
		"state":  payload,
	}
	for k, v := range payload {
		if k != "state" {
			reqBody[k] = v
		}
	}
	return c.postAPI("https://copilot.cloud.microsoft/chat", token, reqBody, false)
}

func (c *M365CloudClient) postAPI(endpoint, token string, reqBody map[string]any, appShell bool) (map[string]any, error) {
	jsonBody, err := json.Marshal(reqBody)
	if err != nil {
		return nil, fmt.Errorf("marshal request: %w", err)
	}

	req, err := http.NewRequest("POST", endpoint, bytes.NewReader(jsonBody))
	if err != nil {
		return nil, fmt.Errorf("create request: %w", err)
	}

	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json, text/plain, */*")
	req.Header.Set("User-Agent", chromeUA)
	req.Header.Set("Origin", "https://copilot.cloud.microsoft")
	req.Header.Set("Referer", "https://copilot.cloud.microsoft/")
	req.Header.Set("X-Requested-With", "XMLHttpRequest")

	client := c.httpClient
	if appShell {
		req.Header.Set("Referer", "https://copilot.cloud.microsoft/home")
		req.Header.Set("X-Route-Id", "app-shell-action")
		req.Header.Set("X-Host-Context", `{"clientPlatform":"web","hostName":"officeweb","appName":"SSR","appMode":"default"}`)
		// Do not forward this request or its account context to redirects.
		copyClient := *c.httpClient
		copyClient.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
		client = &copyClient
	}
	resp, err := client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("do request: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		retryAfter, _ := strconv.Atoi(resp.Header.Get("Retry-After"))
		bodySnippet := ""
		if b, rerr := io.ReadAll(io.LimitReader(resp.Body, 512)); rerr == nil {
			bodySnippet = string(b)
		}
		return nil, &UpstreamHTTPError{
			Status:     resp.StatusCode,
			RetryAfter: retryAfter,
			Body:       bodySnippet,
		}
	}

	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, fmt.Errorf("read response: %w", err)
	}

	ct := resp.Header.Get("Content-Type")
	if ct != "" && !strings.HasPrefix(ct, "application/json") {
		return nil, fmt.Errorf("unexpected content type from m365 endpoint: %s", resp.Header.Get("Content-Type"))
	}

	var result map[string]any
	if err := json.Unmarshal(body, &result); err != nil {
		return nil, fmt.Errorf("parse m365 response: %w", err)
	}

	return result, nil
}

const modelAppShellURL = "https://copilot.cloud.microsoft/resources/app-shell-action"

// Only populate identity hints from the token actually obtained for this
// account. Never copy cookies, account identity, eligibility or policy
// flags from a browser capture.
func modelSelectorState(token string) map[string]any {
	state := map[string]any{}
	parts := strings.Split(token, ".")
	if len(parts) != 3 {
		return state
	}
	raw, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err != nil {
		return state
	}
	var claims map[string]any
	if json.Unmarshal(raw, &claims) != nil {
		return state
	}
	oid, _ := claims["oid"].(string)
	tid, _ := claims["tid"].(string)
	if oid == "" || tid == "" {
		return state
	}
	info := map[string]any{"objectId": oid, "tenantId": tid}
	if tid != "9188040d-6c67-4c5b-b112-36a304b66dad" {
		info["accountType"] = "AAD"
	}
	for _, key := range []string{"preferred_username", "upn", "unique_name"} {
		if name, ok := claims[key].(string); ok && name != "" {
			info["accountUpn"] = name
			break
		}
	}
	state["accountInfo"] = info
	return state
}

func (c *M365CloudClient) modelSelectorResponse() (map[string]any, error) {
	token, err := c.getAccessToken()
	if err != nil {
		return nil, err
	}
	// Request path and action parameters observed in the current HAR. The
	// server determines account availability; no client eligibility overrides.
	return c.postAPI(modelAppShellURL, token, map[string]any{
		"action": "RefreshNavPane", "conversationHistoryFilter": nil,
		"skipNotebooks": false, "skipAgentListCache": false,
		"preservePinnedChats": false, "enableLastMessage": false,
		"state": modelSelectorState(token),
	}, true)
}

func (c *M365CloudClient) DeleteConversation(conversationID string) error {
	log.Printf("[m365-cloud] deleting conversation %s", conversationID)
	_, err := c.doAPI("DeleteConversation", map[string]any{
		"conversationId": conversationID,
		"state": map[string]any{
			"conversationPageHistoryList": map[string]any{
				"chats": []any{},
			},
		},
	})
	return err
}

func (c *M365CloudClient) ListConversations() ([]map[string]any, error) {
	result, err := c.doAPI("RefreshNavPane", map[string]any{})
	if err != nil {
		return nil, err
	}

	store, ok := result["store"].(map[string]any)
	if !ok {
		log.Printf("[m365-cloud] unexpected response: %v", result)
		return nil, fmt.Errorf("unexpected response format")
	}

	historyList, ok := store["conversationPageHistoryList"].(map[string]any)
	if !ok {
		log.Printf("[m365-cloud] conversationPageHistoryList missing from store, returning empty list. store keys: %v", func() []string {
			keys := make([]string, 0)
			for k := range store {
				keys = append(keys, k)
			}
			return keys
		}())
		return []map[string]any{}, nil
	}

	chatsRaw, ok := historyList["chats"].([]any)
	if !ok {
		log.Printf("[m365-cloud] chats type: %T, value: %v", historyList["chats"], historyList["chats"])
		return nil, fmt.Errorf("no chats")
	}

	chats := make([]map[string]any, 0, len(chatsRaw))
	for _, raw := range chatsRaw {
		switch v := raw.(type) {
		case string:
			var chat map[string]any
			if err := json.Unmarshal([]byte(v), &chat); err != nil {
				log.Printf("[m365-cloud] failed to parse chat string: %v", err)
				continue
			}
			chats = append(chats, chat)
		case map[string]any:
			chats = append(chats, v)
		default:
			log.Printf("[m365-cloud] unexpected chat type: %T", raw)
		}
	}

	return chats, nil
}

func (c *M365CloudClient) CleanupOldConversations(maxAge time.Duration, keepN int) (int, error) {
	// 微软历史列表是"滑动式"的：RefreshNavPane 一次只返回一屏对话，
	// 删除后进行到的对话会顶上来成为新一批。因此循环拉取删除，直到列表清空。
	now := time.Now().UnixMilli()
	deleted := 0
	kept := 0
	for round := 0; round < 100; round++ {
		chats, err := c.ListConversations()
		if err != nil {
			return deleted, err
		}
		if len(chats) == 0 {
			break
		}
		anyDeleted := false
		for _, chat := range chats {
			convID, _ := chat["conversationId"].(string)
			createTime, ok := chat["createTimeUtc"].(float64)
			if convID == "" {
				continue
			}
			if !ok {
				continue
			}

			age := time.Duration(now-int64(createTime)) * time.Millisecond
			if age > maxAge {
				if err := c.DeleteConversation(convID); err != nil {
					log.Printf("[m365-cloud] failed to delete %s: %v", convID, err)
					continue
				}
				deleted++
				anyDeleted = true
			} else {
				if kept >= keepN {
					if err := c.DeleteConversation(convID); err != nil {
						log.Printf("[m365-cloud] failed to delete %s: %v", convID, err)
						continue
					}
					deleted++
					anyDeleted = true
				} else {
					kept++
				}
			}
		}
		// 本轮没有任何删除（剩余的都是保留项），列表不会再变化，停止循环。
		if !anyDeleted {
			break
		}
	}

	log.Printf("[m365-cloud] cleanup: deleted %d, kept %d", deleted, kept)
	return deleted, nil
}

var (
	m365CloudClient   *M365CloudClient
	m365CloudClientMu sync.RWMutex
)

func InitM365CloudClient(clientID, tenantID, refreshToken string) {
	setM365CloudClient(NewM365CloudClient(clientID, tenantID, refreshToken))
}

func setM365CloudClient(c *M365CloudClient) {
	m365CloudClientMu.Lock()
	defer m365CloudClientMu.Unlock()
	if m365CloudClient == c {
		return
	}
	m365CloudClient = c
	// A selector belongs to the authenticated account that returned it.
	dynamicMu.Lock()
	dynamicTones = nil
	dynamicAt = time.Time{}
	dynamicAttemptAt = time.Time{}
	dynamicErr = ""
	dynamicMu.Unlock()
}

func GetM365CloudClient() *M365CloudClient {
	m365CloudClientMu.RLock()
	defer m365CloudClientMu.RUnlock()
	return m365CloudClient
}

type cloudClientEntry struct {
	clientID string
	tid      string
	proxyURL string
	client   *M365CloudClient
}

// cloudClientForAccount returns a per-account M365CloudClient (honoring the
// account's BoundProxy / global outbound proxy and rotated RefreshToken) so
// multi-account pools delete transient and expired cloud conversations from the
// exact M365 account that created them rather than only accounts[0].
func (s *Server) cloudClientForAccount(accountID string) *M365CloudClient {
	if s == nil {
		return GetM365CloudClient()
	}
	if accountID != "" && s.tokens != nil {
		if acc, ok := s.tokens.Get(accountID); ok && strings.TrimSpace(acc.RefreshToken) != "" {
			tid := strings.TrimSpace(acc.TID)
			if tid == "" {
				_, tid = extractOIDTID(acc.AccessToken)
			}
			if tid == "" {
				tid = "common"
			}
			clientID := strings.TrimSpace(os.Getenv("M365_CLIENT_ID"))
			if clientID == "" {
				clientID = strings.TrimSpace(acc.ClientID)
			}
			if clientID == "" {
				clientID = auth.DefaultClientID
			}
			if v, ok := s.cloudClients.Load(acc.ID); ok {
				entry := v.(*cloudClientEntry)
				if entry.clientID == clientID && entry.tid == tid && entry.proxyURL == acc.BoundProxy {
					entry.client.updateRefreshToken(acc.RefreshToken)
					return entry.client
				}
			}
			hc := &http.Client{Timeout: 30 * time.Second}
			if ac := s.accountClient(acc.ID); ac != nil && ac.HTTPClient != nil && ac.HTTPClient.Transport != nil {
				hc.Transport = ac.HTTPClient.Transport
			}
			cc := NewM365CloudClientWithHTTP(clientID, tid, acc.RefreshToken, hc)
			s.cloudClients.Store(acc.ID, &cloudClientEntry{
				clientID: clientID,
				tid:      tid,
				proxyURL: acc.BoundProxy,
				client:   cc,
			})
			return cc
		}
	}
	if c := GetM365CloudClient(); c != nil {
		return c
	}
	if s.tokens != nil {
		for _, acc := range s.tokens.List() {
			if strings.TrimSpace(acc.RefreshToken) != "" {
				return s.cloudClientForAccount(acc.ID)
			}
		}
	}
	return nil
}

// allAccountCloudClients returns a cloud client for every configured M365
// account that holds a refresh token, falling back to m365CloudClient when no
// store accounts have refresh tokens.
func (s *Server) allAccountCloudClients() map[string]*M365CloudClient {
	out := make(map[string]*M365CloudClient)
	if s != nil && s.tokens != nil {
		for _, acc := range s.tokens.List() {
			if strings.TrimSpace(acc.RefreshToken) == "" {
				continue
			}
			if cc := s.cloudClientForAccount(acc.ID); cc != nil {
				out[acc.ID] = cc
			}
		}
	}
	if c := GetM365CloudClient(); len(out) == 0 && c != nil {
		out["default"] = c
	}
	return out
}

// DiscoverTones queries the captured app-shell navigation endpoint. Only
// selectable IDs in model metadata are evidence of account availability.
func (c *M365CloudClient) DiscoverTones() ([]string, error) {
	if c == nil {
		return nil, fmt.Errorf("no authorized account available")
	}
	result, err := c.modelSelectorResponse()
	if err != nil {
		if e, ok := err.(*UpstreamHTTPError); ok {
			return nil, fmt.Errorf("RefreshNavPane HTTP %d", e.Status)
		}
		return nil, fmt.Errorf("RefreshNavPane failed (%T); check account authorization and upstream API", err)
	}
	inspection := InspectModelSelector(result)
	if len(inspection.Tones) == 0 {
		if !inspection.OptionsFound {
			return nil, fmt.Errorf("RefreshNavPane JSON response contains no availableModelSelectionOptions (modelSelectorMetadata present: %t)", inspection.MetadataFound)
		}
		return nil, fmt.Errorf("RefreshNavPane contains availableModelSelectionOptions, but no recognized selectable IDs")
	}
	return inspection.Tones, nil
}

// ModelSelectorInspection records only flags and recognized selector IDs.
// It is intentionally safe to report without dumping the response payload.
type ModelSelectorInspection struct {
	MetadataFound bool
	OptionsFound  bool
	Tones         []string
}

func InspectModelSelector(v any) ModelSelectorInspection {
	inspection := ModelSelectorInspection{}
	seen := map[string]bool{}
	collectModelSelectorTones(v, seen, &inspection)
	for t := range seen {
		inspection.Tones = append(inspection.Tones, t)
	}
	sort.Strings(inspection.Tones)
	return inspection
}

func collectModelSelectorTones(v any, seen map[string]bool, inspection *ModelSelectorInspection) {
	switch node := v.(type) {
	case map[string]any:
		if _, ok := node["modelSelectorMetadata"]; ok {
			inspection.MetadataFound = true
		}
		if _, ok := node["availableModelSelectionOptions"]; ok {
			inspection.OptionsFound = true
		}
		if opts, ok := node["availableModelSelectionOptions"].([]any); ok {
			for _, opt := range opts {
				collectSelectorOption(opt, seen)
			}
			return
		}
		for _, child := range node {
			collectModelSelectorTones(child, seen, inspection)
		}
	case []any:
		for _, child := range node {
			collectModelSelectorTones(child, seen, inspection)
		}
	}
}

// Group containers may contain nested option lists. Their own ID is a menu
// label, not a request tone. Ignore disabled options and arbitrary strings.
func collectSelectorOption(v any, seen map[string]bool) {
	node, ok := v.(map[string]any)
	if !ok {
		return
	}
	for _, key := range []string{"disabled", "isDisabled"} {
		if disabled, _ := node[key].(bool); disabled {
			return
		}
	}
	for _, key := range []string{"isAvailable", "isEnabled"} {
		if enabled, ok := node[key].(bool); ok && !enabled {
			return
		}
	}
	hasChildren := false
	for _, key := range []string{"availableModelSelectionOptions", "modelSelectionOptions", "itemGroup", "subOptions", "options", "children", "items"} {
		if children, ok := node[key].([]any); ok && len(children) > 0 {
			hasChildren = true
			for _, child := range children {
				collectSelectorOption(child, seen)
			}
		}
	}
	if hasChildren {
		return
	}
	id, _ := node["id"].(string)
	id = strings.TrimSpace(id)
	if len(id) > 128 || !upstreamTonePattern.MatchString(id) {
		return
	}
	// Retain the exact ID case returned by the service and deterministically
	// deduplicate case aliases if both were returned.
	for prev := range seen {
		if strings.EqualFold(prev, id) {
			if prev <= id {
				return
			}
			delete(seen, prev)
		}
	}
	seen[id] = true
}
