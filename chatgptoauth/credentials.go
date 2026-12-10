// Package chatgptoauth implements the public Sign in with ChatGPT OSS protocol.
// Credential persistence and serialized refresh are the caller's responsibility.
package chatgptoauth

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"strings"
)

const (
	Prefix     = "chatgpt-oauth:v1:"
	APIBaseURL = "https://api.openai.com/v1"
	Issuer     = "https://auth.openai.com"

	directScope    = "chatgpt.tokens.use.direct"
	maxCredential  = 256 << 10
	dynamicClient  = "dynamic_agent_client"
	requestedScope = "openid profile email offline_access resource.invoke " + directScope
)

// Credentials is a validated account registration. Email is display metadata,
// never an account or workspace identifier. ExpiresAt is Unix time in seconds.
// Encode is an envelope, NOT encryption; store it only in protected storage.
type Credentials struct {
	ClientID     string `json:"client_id"`
	HostID       string `json:"host_id"`
	Issuer       string `json:"issuer"`
	Subject      string `json:"subject"`
	AccessToken  string `json:"access_token"`
	RefreshToken string `json:"refresh_token"`
	Scope        string `json:"scope"`
	ExpiresAt    int64  `json:"expires_at"`
	Email        string `json:"email,omitempty"`
}

// TokenSource supplies the currently valid access token for a selected account.
// Implementations must be comparable so agent.Config remains comparable.
// The host must serialize refresh and atomically persist rotating credentials.
type TokenSource interface {
	Token(context.Context) (string, error)
}

// IsCredentials recognizes the reserved envelope prefix, including malformed
// envelopes, so they fail closed instead of being sent as ordinary API keys.
func IsCredentials(value string) bool { return strings.HasPrefix(value, Prefix) }

func Encode(c Credentials) (string, error) {
	if err := validateCredentials(c); err != nil {
		return "", err
	}
	data, err := json.Marshal(c)
	if err != nil || len(data) > maxCredential {
		return "", errors.New("chatgpt oauth: invalid credential record")
	}
	return Prefix + base64.RawURLEncoding.EncodeToString(data), nil
}

func Decode(value string) (Credentials, error) {
	invalid := errors.New("chatgpt oauth: invalid credential envelope")
	if !IsCredentials(value) || len(value) > maxCredential*2 {
		return Credentials{}, invalid
	}
	data, err := base64.RawURLEncoding.DecodeString(strings.TrimPrefix(value, Prefix))
	if err != nil || len(data) > maxCredential {
		return Credentials{}, invalid
	}
	var c Credentials
	if json.Unmarshal(data, &c) != nil || validateCredentials(c) != nil {
		return Credentials{}, invalid
	}
	return c, nil
}

func validateCredentials(c Credentials) error {
	if !validIssuedClient(c.ClientID) || !clean(c.HostID, 1024) ||
		c.Issuer != Issuer || !clean(c.Subject, 1024) ||
		!validToken(c.AccessToken) || !validToken(c.RefreshToken) ||
		!clean(c.Scope, 4096) || !hasScope(c.Scope, directScope) || c.ExpiresAt <= 0 ||
		(c.Email != "" && !clean(c.Email, 1024)) {
		return errors.New("chatgpt oauth: invalid credential record")
	}
	return nil
}

func validIssuedClient(value string) bool {
	return value != dynamicClient && clean(value, 1024)
}

func clean(value string, max int) bool {
	if strings.TrimSpace(value) == "" || len(value) > max {
		return false
	}
	for _, r := range value {
		if r < 0x20 || r == 0x7f {
			return false
		}
	}
	return true
}

func validToken(value string) bool {
	if value == "" || len(value) > 64<<10 || IsCredentials(value) {
		return false
	}
	for _, r := range value {
		if r <= 0x20 || r >= 0x7f {
			return false
		}
	}
	return true
}

func hasScope(scope, want string) bool {
	for _, part := range strings.Fields(scope) {
		if part == want {
			return true
		}
	}
	return false
}
