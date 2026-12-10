package server

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/Autumn-27/artex/agent"
	"github.com/Autumn-27/artex/chatgptoauth"
	"github.com/Autumn-27/artex/db"
	"github.com/golang-jwt/jwt/v5"
)

func TestChatGPTCallbackLocalURL(t *testing.T) {
	for _, host := range []string{"localhost:8787", "127.0.0.1:8787", "[::1]:8787"} {
		r := httptest.NewRequest("POST", "http://"+host+"/api/llm/chatgpt/start", nil)
		got, err := chatGPTCallbackURL(r)
		if err != nil || got != "http://127.0.0.1:8787/auth/callback" {
			t.Fatalf("%s: callback=%q err=%v", host, got, err)
		}
	}
	for _, address := range []string{"https://localhost:8787", "http://public.example", "http://127.0.0.1.evil.example:8787"} {
		if _, err := chatGPTCallbackURL(httptest.NewRequest("POST", address, nil)); err == nil {
			t.Fatalf("accepted non-local HTTP origin %s", address)
		}
	}
}

func chatGPTAttempt(t *testing.T) (*Server, *chatGPTLogin) {
	t.Helper()
	flow, err := chatgptoauth.NewFlow("urn:uuid:synthetic-host", "", "http://127.0.0.1:8787/auth/callback")
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	t.Cleanup(cancel)
	login := &chatGPTLogin{
		flow: flow, owner: "owner-session", expires: time.Now().Add(time.Minute),
		sessionEnd: time.Now().Add(time.Hour), status: "pending", ctx: ctx, cancel: cancel,
	}
	return &Server{chatgptLogins: map[string]*chatGPTLogin{"synthetic-login-id": login}}, login
}

func TestChatGPTCallbackStateReplayAndDuplicates(t *testing.T) {
	for _, query := range []string{
		"state=wrong&code=synthetic-secret",
		"code=synthetic-secret",
		"state=%zz",
	} {
		s, _ := chatGPTAttempt(t)
		if _, _, _, err := s.claimChatGPTCallback(httptest.NewRequest("GET", "http://127.0.0.1:8787/auth/callback?"+query, nil)); err == nil {
			t.Fatalf("accepted invalid callback %q", query)
		}
	}
	for _, key := range []string{"state", "code", "client_id", "error", "scope"} {
		s, login := chatGPTAttempt(t)
		q := url.Values{"state": {login.flow.State}, "code": {"synthetic-code"}}
		if q.Get(key) == "" {
			q.Set(key, "first")
		}
		q.Add(key, "duplicate")
		if _, _, _, err := s.claimChatGPTCallback(httptest.NewRequest("GET", "http://127.0.0.1:8787/auth/callback?"+q.Encode(), nil)); err == nil {
			t.Fatalf("accepted duplicate %s", key)
		}
	}
	s, login := chatGPTAttempt(t)
	address := "http://127.0.0.1:8787/auth/callback?state=" + url.QueryEscape(login.flow.State) + "&code=synthetic-code"
	if got, _, _, err := s.claimChatGPTCallback(httptest.NewRequest("GET", address, nil)); err != nil || got != login {
		t.Fatalf("valid claim: %v", err)
	}
	if _, _, _, err := s.claimChatGPTCallback(httptest.NewRequest("GET", address, nil)); err == nil {
		t.Fatal("callback replay accepted")
	}
	if login.flow.Verifier != "" || login.flow.Nonce != "" {
		t.Fatal("claimed attempt retained temporary secrets")
	}
}

func TestChatGPTCallbackExpiryAndHost(t *testing.T) {
	for _, expired := range []bool{false, true} {
		s, login := chatGPTAttempt(t)
		host := "127.0.0.1:9999"
		if expired {
			login.expires = time.Now().Add(-time.Second)
			host = "127.0.0.1:8787"
		}
		r := httptest.NewRequest("GET", "http://"+host+"/auth/callback?state="+url.QueryEscape(login.flow.State), nil)
		if _, _, _, err := s.claimChatGPTCallback(r); err == nil {
			t.Fatal("expired/wrong-port callback accepted")
		}
	}
}

func chatGPTRequest(session string) *http.Request {
	r := httptest.NewRequest("POST", "http://localhost:8787/api/llm/chatgpt/poll", strings.NewReader(`{"login_id":"synthetic-login-id"}`))
	claims := &sessionClaims{RegisteredClaims: jwt.RegisteredClaims{
		ID: session, ExpiresAt: jwt.NewNumericDate(time.Now().Add(time.Hour)),
	}}
	return r.WithContext(context.WithValue(r.Context(), sessionClaimsKey{}, claims))
}

func TestChatGPTPollAndCancelSessionBinding(t *testing.T) {
	s, login := chatGPTAttempt(t)
	w := httptest.NewRecorder()
	s.pollChatGPT(w, chatGPTRequest("different-session"))
	if w.Code != 404 {
		t.Fatal("another session could read authorization status")
	}
	w = httptest.NewRecorder()
	s.cancelChatGPT(w, chatGPTRequest("different-session"))
	if w.Code != 404 || login.ctx.Err() != nil {
		t.Fatal("another session could cancel authorization")
	}
	w = httptest.NewRecorder()
	s.pollChatGPT(w, chatGPTRequest("owner-session"))
	if w.Code != 200 || !strings.Contains(w.Body.String(), `"status":"pending"`) ||
		strings.Contains(w.Body.String(), login.flow.Verifier) {
		t.Fatal("poll leaked credentials or omitted pending status")
	}
	w = httptest.NewRecorder()
	s.cancelChatGPT(w, chatGPTRequest("owner-session"))
	if w.Code != 200 || login.ctx.Err() == nil || len(s.chatgptLogins) != 0 {
		t.Fatal("owner cancellation did not discard pending authorization")
	}
}

func TestChatGPTCallbackDenialAndClientMismatch(t *testing.T) {
	s, login := chatGPTAttempt(t)
	if err := s.completeChatGPTLogin(login, login.flow, url.Values{"error": {"access_denied"}}); err == nil {
		t.Fatal("denied consent accepted")
	}
	login.registration.ClientID = "oaiapp_expected"
	if err := s.completeChatGPTLogin(login, login.flow, url.Values{
		"code": {"synthetic-code"}, "client_id": {"oaiapp_another"},
	}); err == nil {
		t.Fatal("returning client-ID mismatch accepted")
	}
	w := httptest.NewRecorder()
	address := "http://127.0.0.1:8787/auth/callback?state=" + url.QueryEscape(login.flow.State) + "&error=access_denied&error_description=synthetic-secret"
	s.chatGPTCallback(w, httptest.NewRequest("GET", address, nil))
	if w.Code != 303 || w.Header().Get("Location") != "/auth/callback?complete=1" ||
		strings.Contains(w.Body.String(), "synthetic-secret") {
		t.Fatal("callback did not remove sensitive query parameters")
	}
}

func TestChatGPTModelSelectionAndNoBillingFallback(t *testing.T) {
	models := []chatgptoauth.Model{{ID: "account-first", Name: "First"}, {ID: "account-second", Name: "Second"}}
	for _, selected := range []string{"", "account-second", "unavailable"} {
		got, err := selectChatGPTModel(models, selected)
		switch selected {
		case "":
			if err != nil || got != "account-first" {
				t.Fatal("default model did not respect account ordering")
			}
		case "account-second":
			if err != nil || got != selected {
				t.Fatal("explicit available model ignored")
			}
		default:
			if err == nil {
				t.Fatal("unavailable model accepted")
			}
		}
	}
	var s *Server
	if s.poolChain(1, nil, agent.Config{APIKey: chatgptoauth.Prefix + "synthetic"}) != nil {
		t.Fatal("subscription silently fell back to an API-billed provider")
	}
}

func TestChatGPTModelListingNeverLeaksEnvelope(t *testing.T) {
	s := &Server{}
	cfg := agent.ConfigFrom("openai-responses", "", chatgptoauth.APIBaseURL, chatgptoauth.Prefix+"synthetic-refresh-secret", "")
	w := httptest.NewRecorder()
	s.listChatGPTModels(w, httptest.NewRequest("POST", "/", nil), nil, cfg)
	if w.Code != 200 || strings.Contains(w.Body.String(), "synthetic-refresh-secret") {
		t.Fatal("model listing leaked the OAuth envelope")
	}
	dto, _ := json.Marshal(llmProfileDTO(&db.LLMProfile{
		APIKey: cfg.APIKey, APIKeyHint: "ChatGPT subscription",
	}))
	if strings.Contains(string(dto), "synthetic-refresh-secret") || strings.Contains(string(dto), chatgptoauth.Prefix) {
		t.Fatal("profile serialization leaked credentials")
	}
}

type fakeChatGPTAPI struct {
	subject string
}

func (f *fakeChatGPTAPI) Exchange(_ context.Context, flow chatgptoauth.Flow, _, clientID string) (chatgptoauth.Credentials, error) {
	return chatgptoauth.Credentials{
		ClientID: clientID, HostID: flow.HostID, Issuer: chatgptoauth.Issuer, Subject: f.subject,
		AccessToken: "synthetic-only-access-token", RefreshToken: "synthetic-only-refresh-token",
		Scope:     "openid offline_access resource.invoke chatgpt.tokens.use.direct",
		ExpiresAt: time.Now().Add(time.Hour).Unix(),
	}, nil
}

func (*fakeChatGPTAPI) Models(_ context.Context, access string) ([]chatgptoauth.Model, error) {
	if access != "synthetic-only-access-token" {
		return nil, fmt.Errorf("expected a synthetic access token, not a credential envelope")
	}
	return []chatgptoauth.Model{{ID: "account-first", Name: "Account first"}}, nil
}

func TestChatGPTMockAuthorizationLifecycle(t *testing.T) {
	skipWithoutDSN(t)
	m, err := NewManager(t.TempDir(), "")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { m.Close() })
	sessions := newMemSessions()
	_, err = sessions.CreateSession("owner-session", 1, time.Now().Add(time.Hour), "", "")
	if err != nil {
		t.Fatal(err)
	}
	api := &fakeChatGPTAPI{subject: "synthetic-original-subject"}
	s := &Server{m: m, ctx: t.Context(), sessions: sessions, chatgptClient: api}
	kimiID, err := m.pg.SaveProfile(&db.LLMProfile{Name: "synthetic Kimi", Format: "openai", Model: "kimi-synthetic", APIKey: "synthetic-kimi-key"})
	if err != nil {
		t.Fatal(err)
	}
	name := fmt.Sprintf("synthetic ChatGPT lifecycle %d", time.Now().UnixNano())
	key := chatGPTRegistrationKey(name)
	t.Cleanup(func() {
		m.pg.Exec(`DELETE FROM settings WHERE key=$1`, "chatgpt.registration."+key)
		m.pg.Exec(`DELETE FROM llm_profiles WHERE id=$1 OR name=$2`, kimiID, name)
	})
	start := func() (string, *url.URL) {
		t.Helper()
		r := chatGPTRequest("owner-session")
		r.Body = io.NopCloser(strings.NewReader(fmt.Sprintf(`{"name":%q}`, name)))
		w := httptest.NewRecorder()
		s.startChatGPT(w, r)
		if w.Code != 200 {
			t.Fatalf("start: status %d body %s", w.Code, w.Body.String())
		}
		var result struct {
			LoginID          string `json:"login_id"`
			AuthorizationURL string `json:"authorization_url"`
		}
		if err := json.Unmarshal(w.Body.Bytes(), &result); err != nil {
			t.Fatal(err)
		}
		authURL, err := url.Parse(result.AuthorizationURL)
		if err != nil {
			t.Fatal(err)
		}
		return result.LoginID, authURL
	}
	loginID, authURL := start()
	abandonedID, abandonedState := loginID, authURL.Query().Get("state")
	loginID, authURL = start()
	if s.chatgptLogins[abandonedID] != nil || abandonedState == authURL.Query().Get("state") {
		t.Fatal("retry could not safely replace an abandoned start from the same session")
	}
	if authURL.Query().Get("client_id") != "dynamic_agent_client" {
		t.Fatal("first sign-in did not register ARTEX independently")
	}
	callback := func(u *url.URL, clientID string) {
		t.Helper()
		q := url.Values{"state": {u.Query().Get("state")}, "code": {"synthetic-code"}}
		if clientID != "" {
			q.Set("client_id", clientID)
		}
		w := httptest.NewRecorder()
		s.chatGPTCallback(w, httptest.NewRequest("GET", "http://127.0.0.1:8787/auth/callback?"+q.Encode(), nil))
		if w.Code != 303 {
			t.Fatalf("callback: status %d body %s", w.Code, w.Body.String())
		}
	}
	callback(authURL, "oaiapp_synthetic_issued")
	login := s.chatgptLogins[loginID]
	if login.status != "connected" || login.profileID == 0 {
		t.Fatalf("login status=%s error=%s", login.status, login.err)
	}
	profile, err := m.pg.ProfileByID(login.profileID)
	if err != nil || profile == nil || profile.IsDefault || !profile.PoolExclude || profile.Model != "account-first" {
		t.Fatal("connection activated itself or ignored the account model catalog")
	}
	cfg1, ok := s.loadProfileConfig(profile.ID)
	cfg2, ok2 := s.loadProfileConfig(profile.ID)
	if !ok || !ok2 || cfg1.ChatGPTTokenSource == nil || cfg1 != cfg2 {
		t.Fatal("profile token source was not attached or broke comparable configs")
	}
	// No network request: the fake provider issued a fresh persisted token.
	token, err := cfg1.ChatGPTTokenSource.Token(t.Context())
	if err != nil || token != "synthetic-only-access-token" {
		t.Fatal("provider did not use the protected persisted access token")
	}
	kimi, _ := m.pg.ProfileByID(kimiID)
	if kimi == nil || kimi.APIKey != "synthetic-kimi-key" || kimi.Model != "kimi-synthetic" {
		t.Fatal("connecting ChatGPT changed the existing Kimi profile")
	}
	secondID, secondURL := start()
	if secondURL.Query().Get("client_id") != "oaiapp_synthetic_issued" ||
		secondURL.Query().Get("agent_name_hint") != "" ||
		secondURL.Query().Get("ext_agent_host_id") != authURL.Query().Get("ext_agent_host_id") {
		t.Fatal("reauthorization replaced the issued client or stable host")
	}
	callback(secondURL, "") // Returning callbacks may omit client_id.
	if s.chatgptLogins[secondID].status != "connected" || s.chatgptLogins[secondID].profileID != profile.ID {
		t.Fatal("reauthorization created/replaced a different profile")
	}
	afterReconnect, _ := m.pg.ProfileByID(profile.ID)
	thirdID, thirdURL := start()
	api.subject = "synthetic-other-subject"
	callback(thirdURL, "")
	if s.chatgptLogins[thirdID].status != "failed" {
		t.Fatal("reauthorization silently switched to another identity")
	}
	current, _ := m.pg.ProfileByID(profile.ID)
	if current.APIKey != afterReconnect.APIKey {
		t.Fatal("failed identity validation overwrote the original credentials")
	}
	// Legacy raw-key consumers must refuse OAuth even if old settings refer to it.
	w := httptest.NewRecorder()
	s.putSettings(w, httptest.NewRequest("PUT", "/api/settings", strings.NewReader(fmt.Sprintf(`{"triage_profile_id":%d}`, profile.ID))))
	if w.Code != 400 {
		t.Fatal("settings accepted an OAuth profile for a raw-key triage endpoint")
	}
	if err := m.pg.SetSetting(settingTriageProfile, fmt.Sprint(profile.ID)); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { m.pg.SetSetting(settingTriageProfile, "0") })
	if s.triageClient() != nil {
		t.Fatal("legacy triage exposed the OAuth envelope")
	}
	if err := m.pg.SetActiveProfile(profile.ID); err != nil {
		t.Fatal(err)
	}
	if base, key, model := m.deepSeekSearchCreds(); base != "" || key != "" || model != "" {
		t.Fatal("DeepSeek search borrowed a ChatGPT OAuth envelope")
	}
}
