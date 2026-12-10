package server

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/Autumn-27/artex/agent"
	"github.com/Autumn-27/artex/chatgptoauth"
	"github.com/Autumn-27/artex/db"
)

const chatGPTLoginTTL = 10 * time.Minute

type chatGPTAPI interface {
	Exchange(context.Context, chatgptoauth.Flow, string, string) (chatgptoauth.Credentials, error)
	Models(context.Context, string) ([]chatgptoauth.Model, error)
}

type chatGPTLogin struct {
	mu           sync.Mutex
	flow         chatgptoauth.Flow
	registration db.ChatGPTRegistration
	key          string
	name         string
	model        string
	owner        string
	password     int64
	sessionEnd   time.Time
	expires      time.Time
	ctx          context.Context
	cancel       context.CancelFunc
	claimed      bool
	status       string
	err          string
	profileID    int64
}

func chatGPTRegistrationKey(name string) string {
	sum := sha256.Sum256([]byte(name))
	return hex.EncodeToString(sum[:])
}

// The existing local listener is already running before authorization starts.
// Docker publishes this port on loopback; a remote origin is intentionally not
// supported by the local-app OAuth registration.
func chatGPTCallbackURL(r *http.Request) (string, error) {
	u := &url.URL{Host: r.Host}
	if !isLoopbackHost(u.Hostname()) || r.TLS != nil {
		return "", errors.New("open ARTEX over local HTTP (localhost or 127.0.0.1) to connect ChatGPT")
	}
	port := u.Port()
	if port == "" {
		port = "80"
	}
	n, err := strconv.Atoi(port)
	if err != nil || n < 1 || n > 65535 {
		return "", errors.New("invalid local ARTEX port")
	}
	return "http://" + net.JoinHostPort("127.0.0.1", port) + "/auth/callback", nil
}

func (s *Server) chatGPTAPI() chatGPTAPI {
	if s.chatgptClient != nil {
		return s.chatgptClient
	}
	return chatgptoauth.NewClient()
}

func chatGPTSession(r *http.Request) *sessionClaims {
	c, _ := r.Context().Value(sessionClaimsKey{}).(*sessionClaims)
	if c == nil || c.ID == "" || c.ExpiresAt == nil || !c.ExpiresAt.After(time.Now()) {
		return nil
	}
	return c
}

func (s *Server) startChatGPT(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	claims := chatGPTSession(r)
	if claims == nil {
		writeErr(w, 401, "sign in to ARTEX again before connecting ChatGPT")
		return
	}
	callback, err := chatGPTCallbackURL(r)
	if err != nil {
		writeErr(w, 400, err.Error())
		return
	}
	var body struct {
		Name  string `json:"name"`
		Model string `json:"model"`
	}
	if err := decode(w, r, &body); err != nil {
		writeErr(w, 400, "invalid ChatGPT connection request")
		return
	}
	body.Name, body.Model = strings.TrimSpace(body.Name), strings.TrimSpace(body.Model)
	if body.Name == "" || utf8.RuneCountInString(body.Name) > 120 || len(body.Model) > 200 ||
		strings.ContainsAny(body.Name+body.Model, "\r\n\x00") {
		writeErr(w, 400, "enter a connection name (at most 120 characters) and an optional model ID")
		return
	}
	pg := s.pg(w)
	if pg == nil {
		return
	}
	hostID, err := pg.ChatGPTInstallationID(r.Context())
	if err != nil {
		writeErr(w, 500, "could not prepare the ChatGPT installation registration")
		return
	}
	key := chatGPTRegistrationKey(body.Name)
	registration, err := pg.ChatGPTRegistration(key)
	if err != nil || (registration.HostID != "" && registration.HostID != hostID) {
		writeErr(w, 500, "could not read this ChatGPT registration")
		return
	}
	flow, err := chatgptoauth.NewFlow(hostID, registration.ClientID, callback)
	if err != nil {
		writeErr(w, 400, "could not prepare ChatGPT authorization")
		return
	}
	base := s.ctx
	if base == nil {
		base = context.Background()
	}
	ctx, cancel := context.WithTimeout(base, chatGPTLoginTTL)
	login := &chatGPTLogin{
		flow: flow, registration: registration, key: key,
		name: body.Name, model: body.Model, owner: claims.ID,
		password: claims.Pwd, sessionEnd: claims.ExpiresAt.Time,
		expires: time.Now().Add(chatGPTLoginTTL), ctx: ctx, cancel: cancel,
		status: "pending",
	}
	id := rand.Text()
	s.chatgptMu.Lock()
	if s.chatgptLogins == nil {
		s.chatgptLogins = make(map[string]*chatGPTLogin)
	}
	for oldID, old := range s.chatgptLogins {
		old.mu.Lock()
		if !time.Now().Before(old.expires) {
			old.cancel()
			old.flow = chatgptoauth.Flow{}
			delete(s.chatgptLogins, oldID)
		} else if old.key == key && old.status == "pending" {
			if old.owner == claims.ID && !old.claimed {
				// A browser may abort start before receiving its login ID.
				// Retrying from the same session safely replaces that attempt.
				old.cancel()
				old.status = "expired"
				old.flow = chatgptoauth.Flow{}
				delete(s.chatgptLogins, oldID)
			} else {
				old.mu.Unlock()
				s.chatgptMu.Unlock()
				cancel()
				writeErr(w, 409, "a sign-in for this connection is already pending; cancel it or wait for expiry")
				return
			}
		}
		old.mu.Unlock()
	}
	if len(s.chatgptLogins) >= 8 {
		s.chatgptMu.Unlock()
		cancel()
		writeErr(w, 429, "too many ChatGPT sign-ins; cancel a pending sign-in or wait for expiry")
		return
	}
	s.chatgptLogins[id] = login
	s.chatgptMu.Unlock()
	writeJSON(w, 200, map[string]any{
		"login_id": id, "authorization_url": flow.AuthorizationURL,
		"expires_in": int(chatGPTLoginTTL.Seconds()), "interval": 3,
	})
}

func (s *Server) ownedChatGPTLogin(w http.ResponseWriter, r *http.Request) (*chatGPTLogin, string) {
	claims := chatGPTSession(r)
	if claims == nil {
		writeErr(w, 401, "sign in to ARTEX again")
		return nil, ""
	}
	var body struct {
		LoginID string `json:"login_id"`
	}
	if err := decode(w, r, &body); err != nil || len(body.LoginID) > 100 {
		writeErr(w, 400, "invalid ChatGPT sign-in ID")
		return nil, ""
	}
	s.chatgptMu.Lock()
	login := s.chatgptLogins[body.LoginID]
	s.chatgptMu.Unlock()
	if login == nil || login.owner != claims.ID {
		writeErr(w, 404, "ChatGPT sign-in not found or expired")
		return nil, ""
	}
	return login, body.LoginID
}

func (s *Server) pollChatGPT(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	login, _ := s.ownedChatGPTLogin(w, r)
	if login == nil {
		return
	}
	login.mu.Lock()
	defer login.mu.Unlock()
	if login.status == "pending" && (!time.Now().Before(login.expires) || login.ctx.Err() != nil) {
		login.status = "expired"
		login.flow = chatgptoauth.Flow{}
		login.cancel()
	}
	writeJSON(w, 200, map[string]any{
		"status": login.status, "profile_id": login.profileID,
		"error": login.err, "interval": 3,
	})
}

func (s *Server) cancelChatGPT(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	login, id := s.ownedChatGPTLogin(w, r)
	if login == nil {
		return
	}
	login.mu.Lock()
	login.cancel()
	login.flow = chatgptoauth.Flow{}
	if login.status == "pending" {
		login.status = "expired"
	}
	login.mu.Unlock()
	s.chatgptMu.Lock()
	delete(s.chatgptLogins, id)
	s.chatgptMu.Unlock()
	writeJSON(w, 200, map[string]any{"ok": true})
}

func (s *Server) claimChatGPTCallback(r *http.Request) (*chatGPTLogin, chatgptoauth.Flow, url.Values, error) {
	values, err := url.ParseQuery(r.URL.RawQuery)
	if err != nil || r.Method != http.MethodGet {
		return nil, chatgptoauth.Flow{}, nil, errors.New("invalid ChatGPT callback")
	}
	for _, key := range []string{"state", "code", "client_id", "error", "scope"} {
		if len(values[key]) > 1 {
			return nil, chatgptoauth.Flow{}, nil, errors.New("duplicate ChatGPT callback parameter")
		}
	}
	state := values.Get("state")
	if state == "" || len(state) > 256 {
		return nil, chatgptoauth.Flow{}, nil, errors.New("missing ChatGPT authorization state")
	}
	s.chatgptMu.Lock()
	defer s.chatgptMu.Unlock()
	for _, login := range s.chatgptLogins {
		login.mu.Lock()
		if subtle.ConstantTimeCompare([]byte(login.flow.State), []byte(state)) != 1 {
			login.mu.Unlock()
			continue
		}
		flow := login.flow
		redirect, _ := url.Parse(flow.RedirectURI)
		valid := login.status == "pending" && !login.claimed && login.ctx.Err() == nil &&
			time.Now().Before(login.expires) && redirect != nil && r.Host == redirect.Host
		if !valid {
			login.mu.Unlock()
			return nil, chatgptoauth.Flow{}, nil, errors.New("ChatGPT sign-in expired or already used")
		}
		login.claimed = true
		login.flow = chatgptoauth.Flow{}
		login.mu.Unlock()
		return login, flow, values, nil
	}
	return nil, chatgptoauth.Flow{}, nil, errors.New("unknown ChatGPT authorization state")
}

func (s *Server) chatGPTSessionActive(login *chatGPTLogin) bool {
	if s.pwdState.Load() == pwdUnreadable || (s.pwdVersion.Load() > 0 && s.pwdVersion.Load() != login.password) ||
		!time.Now().Before(login.sessionEnd) {
		return false
	}
	active, err := s.sessionActive(login.owner)
	return err == nil && active
}

func (s *Server) chatGPTCallback(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Referrer-Policy", "no-referrer")
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	if r.Method == http.MethodGet && r.URL.RawQuery == "complete=1" {
		fmt.Fprintln(w, "Return to the original ARTEX tab to see the connection status. You can close this tab.")
		return
	}
	login, flow, values, err := s.claimChatGPTCallback(r)
	if err != nil {
		http.Error(w, "This ChatGPT sign-in is invalid, expired, or already used. Start again in ARTEX.", 400)
		return
	}
	err = s.completeChatGPTLogin(login, flow, values)
	login.mu.Lock()
	if login.status == "pending" {
		if err != nil {
			login.status, login.err = "failed", err.Error()
		} else {
			login.status = "connected"
		}
	}
	login.cancel()
	login.mu.Unlock()
	// Strip the code and state from the final browser URL. No third-party
	// content, links, or untrusted provider error descriptions are rendered.
	http.Redirect(w, r, "/auth/callback?complete=1", http.StatusSeeOther)
}

func (s *Server) completeChatGPTLogin(login *chatGPTLogin, flow chatgptoauth.Flow, values url.Values) error {
	if values.Get("error") != "" {
		return errors.New("ChatGPT authorization was not approved; start again to grant ChatGPT plan access")
	}
	code, clientID := values.Get("code"), values.Get("client_id")
	if code == "" || len(code) > 8192 || len(clientID) > 512 {
		return errors.New("ChatGPT returned an incomplete authorization")
	}
	registration := login.registration
	if registration.ClientID != "" {
		if clientID != "" && clientID != registration.ClientID {
			return errors.New("ChatGPT returned a different client registration")
		}
		clientID = registration.ClientID
	}
	if clientID == "" || clientID == "dynamic_agent_client" {
		return errors.New("ChatGPT did not return an issued client registration")
	}
	if !s.chatGPTSessionActive(login) || login.ctx.Err() != nil {
		return errors.New("the ARTEX session expired; sign in and reconnect ChatGPT")
	}
	pg := s.m.pg
	// Retain the issued client even if the one-use code exchange fails.
	var err error
	registration, err = pg.RetainChatGPTRegistration(login.ctx, login.key, clientID, flow.HostID)
	if err != nil {
		return errors.New("ChatGPT registration could not be retained or changed in another process; retry with the same connection name")
	}
	credentials, err := s.chatGPTAPI().Exchange(login.ctx, flow, code, clientID)
	if err != nil {
		return fmt.Errorf("ChatGPT sign-in failed: %w", err)
	}
	if registration.Subject != "" && (registration.Issuer != credentials.Issuer || registration.Subject != credentials.Subject) {
		return errors.New("ChatGPT returned a different account; use a new connection name for another account")
	}
	models, err := s.chatGPTAPI().Models(login.ctx, credentials.AccessToken)
	if err != nil {
		return fmt.Errorf("could not discover models for this ChatGPT plan: %w", err)
	}
	model, err := selectChatGPTModel(models, login.model)
	if err != nil {
		return err
	}
	login.mu.Lock()
	defer login.mu.Unlock()
	if login.status != "pending" || login.ctx.Err() != nil || !s.chatGPTSessionActive(login) {
		return errors.New("ChatGPT sign-in was cancelled or the ARTEX session expired")
	}
	id, err := pg.SaveChatGPTConnection(login.ctx, login.key, login.name, model, credentials)
	if err != nil {
		return errors.New("could not atomically save the ChatGPT profile; retry with the same name, or choose another name if it belongs to a different profile")
	}
	login.profileID = id
	s.invalidateProfileAgents()
	s.reapplyActiveProfile()
	return nil
}

func selectChatGPTModel(models []chatgptoauth.Model, selected string) (string, error) {
	for _, model := range models {
		if selected == "" || model.ID == selected {
			return model.ID, nil
		}
	}
	if selected != "" {
		return "", errors.New("the selected model is not listed for this ChatGPT account; retry with an empty model field")
	}
	return "", errors.New("no supported models were listed for this ChatGPT account")
}

func (s *Server) attachChatGPTTokenSource(cfg *agent.Config, profileID int64) {
	if chatgptoauth.IsCredentials(cfg.APIKey) && profileID > 0 && s.m != nil && s.m.pg != nil {
		cfg.ChatGPTTokenSource = s.m.pg.ChatGPTTokenSource(profileID)
	}
}

func (s *Server) listChatGPTModels(w http.ResponseWriter, r *http.Request, profile *db.LLMProfile, cfg agent.Config) {
	if profile == nil || cfg.APIKey != profile.APIKey || cfg.Provider() != "openai-responses" ||
		cfg.BaseURL != chatgptoauth.APIBaseURL || cfg.Proxy != "" {
		writeJSON(w, 200, map[string]any{"ok": false, "error": "ChatGPT credentials can only list models on their saved official OpenAI route"})
		return
	}
	token, err := s.m.pg.ChatGPTTokenSource(profile.ID).Token(r.Context())
	if err != nil {
		writeJSON(w, 200, map[string]any{"ok": false, "error": "could not renew ChatGPT access; reconnect this profile"})
		return
	}
	models, err := s.chatGPTAPI().Models(r.Context(), token)
	if err != nil {
		writeJSON(w, 200, map[string]any{"ok": false, "error": err.Error()})
		return
	}
	ids := make([]string, 0, len(models))
	for _, model := range models {
		ids = append(ids, model.ID)
	}
	writeJSON(w, 200, map[string]any{"ok": true, "models": ids})
}
