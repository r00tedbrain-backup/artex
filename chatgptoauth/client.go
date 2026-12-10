package chatgptoauth

import (
	"context"
	"crypto/rsa"
	"crypto/subtle"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/big"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"time"

	"github.com/golang-jwt/jwt/v5"
)

const maxResponse = 1 << 20

// Error contains only safe protocol codes and status, never a response body,
// token, authorization code, URL, or server-supplied diagnostic text.
type Error struct {
	Operation string
	Status    int
	Code      string
}

func (e *Error) Error() string {
	message := "chatgpt oauth: " + e.Operation + " failed"
	if e.Status != 0 {
		message += fmt.Sprintf(" (HTTP %d)", e.Status)
	}
	if e.Code != "" {
		message += ": " + e.Code
	}
	return message
}

// Client has fixed production endpoints. Its unexported configuration permits
// local mock tests without exposing arbitrary OAuth origins to application code.
type Client struct {
	http         *http.Client
	tokenURL     string
	jwksURL      string
	discoveryURL string
	revokeURL    string
	apiURL       string
	now          func() time.Time
}

func NewClient() *Client {
	transport := http.DefaultTransport.(*http.Transport).Clone()
	transport.Proxy = nil
	return &Client{
		http: &http.Client{
			Transport: transport,
			Timeout:   15 * time.Second,
			CheckRedirect: func(*http.Request, []*http.Request) error {
				return http.ErrUseLastResponse
			},
		},
		tokenURL:     Issuer + "/api/accounts/oauth/token",
		jwksURL:      Issuer + "/.well-known/jwks.json",
		discoveryURL: Issuer + "/.well-known/openid-configuration",
		revokeURL:    Issuer + "/api/accounts/oauth/revoke",
		apiURL:       APIBaseURL,
		now:          time.Now,
	}
}

type tokenResponse struct {
	AccessToken  string `json:"access_token"`
	RefreshToken string `json:"refresh_token"`
	IDToken      string `json:"id_token"`
	TokenType    string `json:"token_type"`
	ExpiresIn    int64  `json:"expires_in"`
	Scope        string `json:"scope"`
}

func (c *Client) Exchange(ctx context.Context, flow Flow, code, issuedClientID string) (Credentials, error) {
	clientID := issuedClientID
	if flow.ClientID != dynamicClient {
		if issuedClientID != "" && issuedClientID != flow.ClientID {
			return Credentials{}, errors.New("chatgpt oauth: callback client does not match pending registration")
		}
		clientID = flow.ClientID
	}
	if !validIssuedClient(clientID) || !validRedirect(flow.RedirectURI) ||
		!clean(flow.HostID, 1024) || !clean(flow.Verifier, 128) || !clean(flow.Nonce, 128) ||
		!clean(code, 16<<10) {
		return Credentials{}, errors.New("chatgpt oauth: incomplete authorization")
	}
	tokens, err := c.tokens(ctx, "exchange", url.Values{
		"grant_type":    {"authorization_code"},
		"client_id":     {clientID},
		"code":          {code},
		"code_verifier": {flow.Verifier},
		"redirect_uri":  {flow.RedirectURI},
		"resource":      {APIBaseURL},
	})
	if err != nil {
		return Credentials{}, err
	}
	if !hasScope(tokens.Scope, directScope) {
		return Credentials{}, errors.New("chatgpt oauth: ChatGPT plan usage permission was not granted")
	}
	claims, err := c.verifyIDToken(ctx, tokens.IDToken, clientID, flow.Nonce)
	if err != nil {
		return Credentials{}, err
	}
	result := Credentials{
		ClientID: clientID, HostID: flow.HostID, Issuer: Issuer,
		Subject: claims.Subject, Email: claims.Email, Scope: tokens.Scope,
		AccessToken: tokens.AccessToken, RefreshToken: tokens.RefreshToken,
		ExpiresAt: c.now().Unix() + tokens.ExpiresIn,
	}
	if err := validateCredentials(result); err != nil {
		return Credentials{}, err
	}
	return result, nil
}

func (c *Client) Refresh(ctx context.Context, saved Credentials) (Credentials, error) {
	if err := validateCredentials(saved); err != nil {
		return Credentials{}, err
	}
	tokens, err := c.tokens(ctx, "refresh", url.Values{
		"grant_type":    {"refresh_token"},
		"client_id":     {saved.ClientID},
		"refresh_token": {saved.RefreshToken},
		"resource":      {APIBaseURL},
	})
	if err != nil {
		return Credentials{}, err
	}
	if tokens.Scope == "" {
		tokens.Scope = saved.Scope // OAuth refresh omits scope to retain the grant.
	}
	if !hasScope(tokens.Scope, directScope) {
		return Credentials{}, errors.New("chatgpt oauth: refreshed grant does not allow ChatGPT plan usage")
	}
	if tokens.IDToken != "" {
		claims, err := c.verifyIDToken(ctx, tokens.IDToken, saved.ClientID, "")
		if err != nil {
			return Credentials{}, err
		}
		if claims.Subject != saved.Subject {
			return Credentials{}, errors.New("chatgpt oauth: refreshed account identity changed")
		}
	}
	result := saved
	result.AccessToken = tokens.AccessToken
	result.RefreshToken = tokens.RefreshToken
	result.ExpiresAt = c.now().Unix() + tokens.ExpiresIn
	result.Scope = tokens.Scope
	if err := validateCredentials(result); err != nil {
		return Credentials{}, err
	}
	return result, nil
}

type Model struct {
	ID   string `json:"id"`
	Name string `json:"name"`
}

func (c *Client) Models(ctx context.Context, accessToken string) ([]Model, error) {
	if !validToken(accessToken) {
		return nil, errors.New("chatgpt oauth: missing access token")
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.apiURL+"/models", nil)
	if err != nil {
		return nil, &Error{Operation: "models"}
	}
	req.Header.Set("Authorization", "Bearer "+accessToken)
	data, err := c.request(req, "models")
	if err != nil {
		return nil, err
	}
	var catalog struct {
		Models []struct {
			Slug           string `json:"slug"`
			DisplayName    string `json:"display_name"`
			Visibility     string `json:"visibility"`
			SupportedInAPI *bool  `json:"supported_in_api"`
		} `json:"models"`
	}
	if json.Unmarshal(data, &catalog) != nil || catalog.Models == nil {
		return nil, &Error{Operation: "models", Code: "invalid_response"}
	}
	result := make([]Model, 0, len(catalog.Models))
	for _, m := range catalog.Models {
		// SIWC documents visibility, slug, and display_name, but does not
		// require supported_in_api. Honor an explicit exclusion when present.
		if m.Visibility == "list" && (m.SupportedInAPI == nil || *m.SupportedInAPI) &&
			clean(m.Slug, 1024) && clean(m.DisplayName, 1024) {
			result = append(result, Model{ID: m.Slug, Name: m.DisplayName})
		}
	}
	return result, nil
}

func (c *Client) Revoke(ctx context.Context, saved Credentials) error {
	if err := validateCredentials(saved); err != nil {
		return err
	}
	if err := c.discovery(ctx); err != nil {
		return err
	}
	_, err := c.post(ctx, c.revokeURL, "revoke", url.Values{
		"token":           {saved.RefreshToken},
		"token_type_hint": {"refresh_token"},
		"client_id":       {saved.ClientID},
	})
	return err
}

func (c *Client) tokens(ctx context.Context, operation string, form url.Values) (tokenResponse, error) {
	data, err := c.post(ctx, c.tokenURL, operation, form)
	if err != nil {
		return tokenResponse{}, err
	}
	var tokens tokenResponse
	if json.Unmarshal(data, &tokens) != nil || !validToken(tokens.AccessToken) ||
		!validToken(tokens.RefreshToken) || !strings.EqualFold(tokens.TokenType, "Bearer") ||
		tokens.ExpiresIn <= 0 || tokens.ExpiresIn > 24*60*60 {
		return tokenResponse{}, &Error{Operation: operation, Code: "invalid_response"}
	}
	return tokens, nil
}

func (c *Client) post(ctx context.Context, endpoint, operation string, form url.Values) ([]byte, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, strings.NewReader(form.Encode()))
	if err != nil {
		return nil, &Error{Operation: operation}
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	return c.request(req, operation)
}

func (c *Client) request(req *http.Request, operation string) ([]byte, error) {
	req.Header.Set("User-Agent", "ARTEX")
	req.Header.Set("Accept", "application/json")
	resp, err := c.http.Do(req)
	if err != nil {
		if req.Context().Err() != nil {
			return nil, req.Context().Err()
		}
		return nil, &Error{Operation: operation}
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(io.LimitReader(resp.Body, maxResponse+1))
	if err != nil || len(data) > maxResponse {
		if req.Context().Err() != nil {
			return nil, req.Context().Err()
		}
		return nil, &Error{Operation: operation, Status: resp.StatusCode, Code: "invalid_response"}
	}
	if resp.StatusCode != http.StatusOK {
		return nil, &Error{Operation: operation, Status: resp.StatusCode, Code: oauthErrorCode(data)}
	}
	return data, nil
}

func oauthErrorCode(data []byte) string {
	var body struct {
		Error string `json:"error"`
	}
	if json.Unmarshal(data, &body) != nil {
		return ""
	}
	switch body.Error {
	case "invalid_grant", "invalid_client", "invalid_refresh_token", "token_expired",
		"refresh_token_expired", "refresh_token_invalidated", "refresh_token_reused",
		"invalid_request", "invalid_scope", "unsupported_grant_type", "access_denied":
		return body.Error
	}
	return ""
}

func (c *Client) discovery(ctx context.Context) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.discoveryURL, nil)
	if err != nil {
		return &Error{Operation: "discovery"}
	}
	data, err := c.request(req, "discovery")
	if err != nil {
		return err
	}
	var d struct {
		Issuer        string   `json:"issuer"`
		TokenURL      string   `json:"token_endpoint"`
		JWKSURL       string   `json:"jwks_uri"`
		RevocationURL string   `json:"revocation_endpoint"`
		Algorithms    []string `json:"id_token_signing_alg_values_supported"`
	}
	if json.Unmarshal(data, &d) != nil || d.Issuer != Issuer ||
		d.TokenURL != c.tokenURL || d.JWKSURL != c.jwksURL || d.RevocationURL != c.revokeURL ||
		!slices.Contains(d.Algorithms, "RS256") {
		return &Error{Operation: "discovery", Code: "invalid_response"}
	}
	return nil
}

type identityClaims struct {
	jwt.RegisteredClaims
	Nonce           string `json:"nonce"`
	Email           string `json:"email"`
	AuthorizedParty string `json:"azp"`
}

func (c *Client) verifyIDToken(ctx context.Context, raw, clientID, nonce string) (identityClaims, error) {
	invalid := errors.New("chatgpt oauth: invalid ID token")
	if !clean(raw, 64<<10) {
		return identityClaims{}, invalid
	}
	if err := c.discovery(ctx); err != nil {
		return identityClaims{}, err
	}
	keys, err := c.keys(ctx)
	if err != nil {
		return identityClaims{}, err
	}
	claims := identityClaims{}
	token, err := jwt.ParseWithClaims(raw, &claims, func(token *jwt.Token) (any, error) {
		kid, ok := token.Header["kid"].(string)
		if !ok || keys[kid] == nil {
			return nil, invalid
		}
		return keys[kid], nil
	}, jwt.WithValidMethods([]string{"RS256"}), jwt.WithIssuer(Issuer),
		jwt.WithAudience(clientID), jwt.WithExpirationRequired(), jwt.WithTimeFunc(c.now))
	if err != nil || !token.Valid || !clean(claims.Subject, 1024) ||
		(nonce != "" && subtle.ConstantTimeCompare([]byte(claims.Nonce), []byte(nonce)) != 1) ||
		(len(claims.Audience) > 1 && claims.AuthorizedParty != clientID) ||
		(claims.AuthorizedParty != "" && claims.AuthorizedParty != clientID) ||
		(claims.Email != "" && !clean(claims.Email, 1024)) {
		return identityClaims{}, invalid
	}
	return claims, nil
}

func (c *Client) keys(ctx context.Context) (map[string]*rsa.PublicKey, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.jwksURL, nil)
	if err != nil {
		return nil, &Error{Operation: "keys"}
	}
	data, err := c.request(req, "keys")
	if err != nil {
		return nil, err
	}
	var set struct {
		Keys []struct {
			KID string   `json:"kid"`
			KTY string   `json:"kty"`
			Alg string   `json:"alg"`
			Use string   `json:"use"`
			Ops []string `json:"key_ops"`
			N   string   `json:"n"`
			E   string   `json:"e"`
		} `json:"keys"`
	}
	invalid := &Error{Operation: "keys", Code: "invalid_response"}
	if json.Unmarshal(data, &set) != nil || len(set.Keys) == 0 || len(set.Keys) > 64 {
		return nil, invalid
	}
	keys := make(map[string]*rsa.PublicKey)
	for _, key := range set.Keys {
		if key.KTY != "RSA" || (key.Alg != "" && key.Alg != "RS256") ||
			(key.Use != "" && key.Use != "sig") || (len(key.Ops) > 0 && !slices.Contains(key.Ops, "verify")) {
			continue
		}
		n, nerr := base64.RawURLEncoding.DecodeString(key.N)
		e, eerr := base64.RawURLEncoding.DecodeString(key.E)
		if nerr != nil || eerr != nil || len(n) > 1024 || len(e) == 0 || len(e) > 4 ||
			!clean(key.KID, 1024) || keys[key.KID] != nil {
			return nil, invalid
		}
		modulus := new(big.Int).SetBytes(n)
		exponent := new(big.Int).SetBytes(e).Int64()
		if modulus.BitLen() < 2048 || exponent < 3 || exponent > 1<<31-1 || exponent%2 == 0 {
			return nil, invalid
		}
		keys[key.KID] = &rsa.PublicKey{N: modulus, E: int(exponent)}
	}
	if len(keys) == 0 {
		return nil, invalid
	}
	return keys, nil
}
