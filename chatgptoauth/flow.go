package chatgptoauth

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"errors"
	"net/url"
	"strconv"
)

// Flow is a pending authorization attempt. Only AuthorizationURL goes to the
// browser. Keep the remaining fields server-side, expire them, and validate the
// callback state before calling Exchange. No ID-token hint is exposed.
type Flow struct {
	AuthorizationURL string
	State            string
	Nonce            string
	Verifier         string
	RedirectURI      string
	ClientID         string
	HostID           string
}

func NewFlow(hostID, clientID, redirectURI string) (Flow, error) {
	if !clean(hostID, 1024) || !validRedirect(redirectURI) ||
		(clientID != "" && !validIssuedClient(clientID)) {
		return Flow{}, errors.New("chatgpt oauth: invalid authorization configuration")
	}
	f := Flow{HostID: hostID, ClientID: clientID, RedirectURI: redirectURI}
	if f.ClientID == "" {
		f.ClientID = dynamicClient
	}
	for _, field := range []*string{&f.State, &f.Nonce, &f.Verifier} {
		data := make([]byte, 32)
		if _, err := rand.Read(data); err != nil {
			return Flow{}, errors.New("chatgpt oauth: could not generate authorization randomness")
		}
		*field = base64.RawURLEncoding.EncodeToString(data)
	}
	challenge := sha256.Sum256([]byte(f.Verifier))
	params := url.Values{
		"client_id":             {f.ClientID},
		"ext_agent_host_id":     {f.HostID},
		"response_type":         {"code"},
		"redirect_uri":          {f.RedirectURI},
		"scope":                 {requestedScope},
		"resource":              {APIBaseURL},
		"state":                 {f.State},
		"nonce":                 {f.Nonce},
		"code_challenge_method": {"S256"},
		"code_challenge":        {base64.RawURLEncoding.EncodeToString(challenge[:])},
	}
	if f.ClientID == dynamicClient {
		params.Set("agent_name_hint", "ARTEX")
	}
	f.AuthorizationURL = Issuer + "/api/accounts/authorize?" + params.Encode()
	return f, nil
}

func validRedirect(raw string) bool {
	u, err := url.Parse(raw)
	if err != nil || u.Scheme != "http" || u.Hostname() != "127.0.0.1" ||
		u.User != nil || u.RawQuery != "" || u.Fragment != "" ||
		u.Path != "/auth/callback" || u.RawPath != "" || u.Opaque != "" {
		return false
	}
	port, err := strconv.Atoi(u.Port())
	return err == nil && port > 0 && port <= 65535 && u.Host == "127.0.0.1:"+u.Port()
}
