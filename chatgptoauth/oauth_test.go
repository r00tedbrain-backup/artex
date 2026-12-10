package chatgptoauth

import (
	"context"
	"crypto/rand"
	"crypto/rsa"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"math/big"
	"net/http"
	"net/http/httptest"
	"net/url"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/golang-jwt/jwt/v5"
)

var keyOnce sync.Once
var signingKey *rsa.PrivateKey
var signingKeyErr error

func mockSigningKey(t *testing.T) *rsa.PrivateKey {
	t.Helper()
	keyOnce.Do(func() { signingKey, signingKeyErr = rsa.GenerateKey(rand.Reader, 2048) })
	if signingKeyErr != nil {
		t.Fatal(signingKeyErr)
	}
	return signingKey
}

type oauthFixture struct {
	client    *Client
	flow      Flow
	tokens    tokenResponse
	claims    jwt.MapClaims
	form      url.Values
	tokenHits int
	discovery map[string]any
	handler   func(http.ResponseWriter, *http.Request)
	key       *rsa.PrivateKey
}

func mockOAuth(t *testing.T) *oauthFixture {
	t.Helper()
	flow, err := NewFlow("urn:uuid:synthetic-host", "", "http://127.0.0.1:8787/auth/callback")
	if err != nil {
		t.Fatal(err)
	}
	f := &oauthFixture{
		client: NewClient(), flow: flow, key: mockSigningKey(t),
		tokens: tokenResponse{
			AccessToken: "synthetic-access-rotated", RefreshToken: "synthetic-refresh-rotated",
			TokenType: "Bearer", ExpiresIn: 3600, Scope: requestedScope,
		},
		claims: jwt.MapClaims{
			"iss": Issuer, "aud": "oaiapp_synthetic", "exp": int64(1800003600),
			"sub": "synthetic-subject", "nonce": flow.Nonce, "email": "synthetic@example.invalid",
		},
	}
	f.client.now = func() time.Time { return time.Unix(1800000000, 0) }
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("User-Agent") != "ARTEX" {
			t.Error("auth requests must identify ARTEX truthfully")
		}
		if r.URL.RawQuery != "" {
			t.Error("credentials must not reach a URL")
		}
		switch r.URL.Path {
		case "/token", "/revoke":
			if r.Method != http.MethodPost || r.Header.Get("Content-Type") != "application/x-www-form-urlencoded" {
				t.Error("token and revocation requests must be form-encoded POST")
			}
			_ = r.ParseForm()
			f.form = r.PostForm
			f.tokenHits++
			if f.handler != nil {
				f.handler(w, r)
				return
			}
			if r.URL.Path == "/revoke" {
				return
			}
			if f.tokens.IDToken == "" && f.claims != nil {
				token := jwt.NewWithClaims(jwt.SigningMethodRS256, f.claims)
				token.Header["kid"] = "synthetic-kid"
				f.tokens.IDToken, err = token.SignedString(f.key)
				if err != nil {
					t.Error(err)
					w.WriteHeader(500)
					return
				}
			}
			_ = json.NewEncoder(w).Encode(f.tokens)
		case "/discovery":
			_ = json.NewEncoder(w).Encode(f.discovery)
		case "/keys":
			_ = json.NewEncoder(w).Encode(map[string]any{"keys": []any{map[string]any{
				"kid": "synthetic-kid", "kty": "RSA", "alg": "RS256", "use": "sig",
				"n": base64.RawURLEncoding.EncodeToString(mockSigningKey(t).N.Bytes()),
				"e": base64.RawURLEncoding.EncodeToString(big.NewInt(int64(mockSigningKey(t).E)).Bytes()),
			}}})
		case "/models":
			if f.handler == nil {
				t.Error("model mock handler was not set")
				w.WriteHeader(500)
				return
			}
			f.handler(w, r)
		default:
			w.WriteHeader(404)
		}
	}))
	t.Cleanup(srv.Close)
	f.client.tokenURL, f.client.revokeURL = srv.URL+"/token", srv.URL+"/revoke"
	f.client.discoveryURL, f.client.jwksURL = srv.URL+"/discovery", srv.URL+"/keys"
	f.client.apiURL = srv.URL
	f.discovery = map[string]any{
		"issuer": Issuer, "token_endpoint": f.client.tokenURL, "revocation_endpoint": f.client.revokeURL,
		"jwks_uri": f.client.jwksURL, "id_token_signing_alg_values_supported": []string{"RS256"},
	}
	return f
}

func TestChatGPTExchangeIdentityAndIssuedClient(t *testing.T) {
	f := mockOAuth(t)
	got, err := f.client.Exchange(context.Background(), f.flow, "synthetic-code", "oaiapp_synthetic")
	if err != nil {
		t.Fatal(err)
	}
	if got.ClientID != "oaiapp_synthetic" || got.Subject != "synthetic-subject" ||
		got.Issuer != Issuer || got.HostID != f.flow.HostID || got.Email != "synthetic@example.invalid" ||
		got.Scope != requestedScope || got.ExpiresAt != 1800003600 {
		t.Fatal("exchange did not retain the validated registration and grant")
	}
	if f.form.Get("grant_type") != "authorization_code" || f.form.Get("client_id") != got.ClientID ||
		f.form.Get("resource") != APIBaseURL || f.form.Get("code") != "synthetic-code" ||
		f.form.Get("code_verifier") != f.flow.Verifier || f.form.Get("redirect_uri") != f.flow.RedirectURI ||
		f.form.Has("client_secret") {
		t.Fatal("authorization-code form does not match the direct protocol")
	}
	for _, id := range []string{"", dynamicClient} {
		if _, err := f.client.Exchange(context.Background(), f.flow, "synthetic-code", id); err == nil {
			t.Fatal("initial exchange accepted a missing/unissued client")
		}
	}
	returning, err := NewFlow(f.flow.HostID, got.ClientID, f.flow.RedirectURI)
	if err != nil {
		t.Fatal(err)
	}
	before := f.tokenHits
	if _, err := f.client.Exchange(context.Background(), returning, "synthetic-code", "oaiapp_other"); err == nil ||
		before != f.tokenHits {
		t.Fatal("mismatched returning client was exchanged")
	}
	f.claims["nonce"] = returning.Nonce
	f.tokens.IDToken = ""
	if _, err := f.client.Exchange(context.Background(), returning, "synthetic-code", ""); err != nil {
		t.Fatalf("returning callback may omit client_id: %v", err)
	}
}

func TestChatGPTIDTokenValidation(t *testing.T) {
	for _, tc := range []struct {
		name   string
		mutate func(*oauthFixture)
	}{
		{"nonce", func(f *oauthFixture) { f.claims["nonce"] = "wrong" }},
		{"missing_nonce", func(f *oauthFixture) { delete(f.claims, "nonce") }},
		{"audience", func(f *oauthFixture) { f.claims["aud"] = "oaiapp_other" }},
		{"issuer", func(f *oauthFixture) { f.claims["iss"] = "https://example.invalid" }},
		{"expiration", func(f *oauthFixture) { f.claims["exp"] = int64(1799999999) }},
		{"missing_expiration", func(f *oauthFixture) { delete(f.claims, "exp") }},
		{"subject", func(f *oauthFixture) { f.claims["sub"] = "" }},
		{"signature", func(f *oauthFixture) {
			key, err := rsa.GenerateKey(rand.Reader, 2048)
			if err != nil {
				t.Fatal(err)
			}
			f.key = key
		}},
		{"algorithm", func(f *oauthFixture) {
			token := jwt.NewWithClaims(jwt.SigningMethodHS256, f.claims)
			token.Header["kid"] = "synthetic-kid"
			f.tokens.IDToken, _ = token.SignedString([]byte("synthetic-hmac-secret"))
		}},
		{"direct_permission", func(f *oauthFixture) { f.tokens.Scope = "openid profile email" }},
		{"discovery_algorithm", func(f *oauthFixture) {
			f.discovery["id_token_signing_alg_values_supported"] = []string{"HS256"}
		}},
		{"discovery_origin", func(f *oauthFixture) { f.discovery["jwks_uri"] = "https://example.invalid/keys" }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := mockOAuth(t)
			tc.mutate(f)
			if _, err := f.client.Exchange(context.Background(), f.flow, "synthetic-code", "oaiapp_synthetic"); err == nil {
				t.Fatal("unvalidated identity/permission was accepted")
			} else if strings.Contains(err.Error(), f.tokens.AccessToken) || strings.Contains(err.Error(), f.tokens.RefreshToken) {
				t.Fatal("identity validation exposed tokens")
			}
		})
	}
}

func TestChatGPTRefreshPreservesGrantAndRotates(t *testing.T) {
	f := mockOAuth(t)
	f.claims = nil // Refresh need not return an ID token.
	f.tokens.Scope = ""
	before := syntheticCredentials()
	got, err := f.client.Refresh(context.Background(), before)
	if err != nil {
		t.Fatal(err)
	}
	if got.AccessToken != f.tokens.AccessToken || got.RefreshToken != f.tokens.RefreshToken ||
		got.ExpiresAt != 1800003600 || got.Scope != before.Scope || got.ClientID != before.ClientID ||
		got.Subject != before.Subject || got.Issuer != before.Issuer || got.HostID != before.HostID ||
		got.Email != before.Email {
		t.Fatal("refresh did not atomically preserve identity/grant and rotate credentials")
	}
	if f.form.Has("scope") || f.form.Has("client_secret") || f.form.Get("grant_type") != "refresh_token" ||
		f.form.Get("client_id") != before.ClientID || f.form.Get("refresh_token") != before.RefreshToken ||
		f.form.Get("resource") != APIBaseURL {
		t.Fatal("refresh form changed the original grant or registration")
	}
	for _, tc := range []struct {
		name   string
		mutate func(*oauthFixture)
	}{
		{"identity", func(f *oauthFixture) { f.claims["sub"] = "different-subject" }},
		{"audience", func(f *oauthFixture) { f.claims["aud"] = "oaiapp_other" }},
		{"scope", func(f *oauthFixture) { f.tokens.Scope = "openid offline_access" }},
		{"rotation", func(f *oauthFixture) { f.tokens.RefreshToken = "" }},
		{"expiry", func(f *oauthFixture) { f.tokens.ExpiresIn = 0 }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := mockOAuth(t)
			tc.mutate(f)
			if _, err := f.client.Refresh(context.Background(), before); err == nil {
				t.Fatal("invalid refresh response was accepted")
			}
		})
	}
}

func TestChatGPTOAuthErrorsAreSanitized(t *testing.T) {
	for _, code := range []string{
		"invalid_grant", "invalid_client", "invalid_refresh_token", "token_expired",
		"refresh_token_expired", "refresh_token_invalidated", "refresh_token_reused", "synthetic-refresh-token",
	} {
		t.Run(code, func(t *testing.T) {
			f := mockOAuth(t)
			f.handler = func(w http.ResponseWriter, r *http.Request) {
				w.WriteHeader(http.StatusBadRequest)
				_ = json.NewEncoder(w).Encode(map[string]string{
					"error": code, "error_description": "synthetic-access-token synthetic-refresh-token",
				})
			}
			_, err := f.client.Refresh(context.Background(), syntheticCredentials())
			var protocol *Error
			if !errors.As(err, &protocol) || protocol.Status != 400 ||
				strings.Contains(err.Error(), "synthetic-refresh-token") ||
				strings.Contains(err.Error(), "synthetic-access-token") {
				t.Fatalf("unsafe or missing protocol error: %v", err)
			}
			if code != "synthetic-refresh-token" && protocol.Code != code {
				t.Fatalf("lost actionable OAuth error code: %v", err)
			}
		})
	}
}

func TestChatGPTModelsSubscriptionShapeAndOrder(t *testing.T) {
	f := mockOAuth(t)
	f.handler = func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer synthetic-access-token" {
			t.Error("model request did not use the selected access token")
		}
		_, _ = io.WriteString(w, `{"models":[
			{"slug":"second","display_name":"Second model","visibility":"list","supported_in_api":true},
			{"slug":"hidden","display_name":"Hidden","visibility":"hidden","supported_in_api":true},
			{"slug":"omitted","display_name":"No API flag","visibility":"list"},
			{"slug":"unsupported","display_name":"Unsupported","visibility":"list","supported_in_api":false},
			{"slug":"first","display_name":"First model","visibility":"list","supported_in_api":true}
		]}`)
	}
	got, err := f.client.Models(context.Background(), "synthetic-access-token")
	if err != nil || !reflect.DeepEqual(got, []Model{{"second", "Second model"}, {"omitted", "No API flag"}, {"first", "First model"}}) {
		t.Fatalf("catalog: %v err=%v", got, err)
	}
	f.handler = func(w http.ResponseWriter, r *http.Request) { _, _ = io.WriteString(w, `{"data":[]}`) }
	if _, err := f.client.Models(context.Background(), "synthetic-access-token"); err == nil {
		t.Fatal("API-key catalog shape was silently treated as an empty subscription catalog")
	}
	f.handler = func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.WriteString(w, strings.Repeat("x", maxResponse+1))
	}
	if _, err := f.client.Models(context.Background(), "synthetic-access-token"); err == nil {
		t.Fatal("unbounded model response was accepted")
	}
}

func TestChatGPTRevokeUsesDiscoveryAndRefreshToken(t *testing.T) {
	f := mockOAuth(t)
	if err := f.client.Revoke(context.Background(), syntheticCredentials()); err != nil {
		t.Fatal(err)
	}
	if f.form.Get("token") != "synthetic-refresh-token" || f.form.Get("token_type_hint") != "refresh_token" ||
		f.form.Get("client_id") != "oaiapp_synthetic" {
		t.Fatal("revocation did not target the renewable session")
	}
	f.discovery["revocation_endpoint"] = "https://example.invalid/revoke"
	if err := f.client.Revoke(context.Background(), syntheticCredentials()); err == nil {
		t.Fatal("untrusted discovered revocation endpoint was accepted")
	}
}

func TestChatGPTHTTPBoundsRedirectAndCancellation(t *testing.T) {
	f := mockOAuth(t)
	if f.client.http.Timeout != 15*time.Second {
		t.Fatal("OAuth requests lack the required timeout")
	}
	hits := 0
	redirect := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { hits++ }))
	defer redirect.Close()
	f.handler = func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, redirect.URL, http.StatusTemporaryRedirect)
	}
	if _, err := f.client.Refresh(context.Background(), syntheticCredentials()); err == nil || hits != 0 {
		t.Fatal("OAuth followed a redirect")
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := f.client.Refresh(ctx, syntheticCredentials()); !errors.Is(err, context.Canceled) {
		t.Fatalf("cancellation lost its identity: %v", err)
	}
}
