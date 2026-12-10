package chatgptoauth

import (
	"crypto/sha256"
	"encoding/base64"
	"net/url"
	"strings"
	"testing"
)

// All credential and identity values in these tests are synthetic fixtures.
func syntheticCredentials() Credentials {
	return Credentials{
		ClientID: "oaiapp_synthetic", HostID: "urn:uuid:synthetic-host", Issuer: Issuer,
		Subject: "synthetic-subject", Email: "synthetic@example.invalid",
		AccessToken: "synthetic-access-token", RefreshToken: "synthetic-refresh-token",
		Scope: requestedScope, ExpiresAt: 1800003600,
	}
}

func TestChatGPTCredentialsEnvelope(t *testing.T) {
	want := syntheticCredentials()
	value, err := Encode(want)
	if err != nil {
		t.Fatal(err)
	}
	if !IsCredentials(value) || IsCredentials("sk-synthetic") {
		t.Fatal("reserved credential prefix was not recognized")
	}
	got, err := Decode(value)
	if err != nil || got != want {
		t.Fatalf("round trip: got=%#v err=%v", got, err)
	}
	invalid := []string{"", Prefix, Prefix + "not+base64", Prefix + base64.RawURLEncoding.EncodeToString([]byte("{}"))}
	for _, value := range invalid {
		if _, err := Decode(value); err == nil || strings.Contains(err.Error(), want.RefreshToken) {
			t.Fatal("malformed envelope was accepted or exposed a credential")
		}
	}
	for _, mutate := range []func(*Credentials){
		func(c *Credentials) { c.ClientID = dynamicClient },
		func(c *Credentials) { c.HostID = "" },
		func(c *Credentials) { c.Issuer = "https://example.invalid" },
		func(c *Credentials) { c.Subject = "" },
		func(c *Credentials) { c.RefreshToken = "" },
		func(c *Credentials) { c.AccessToken = "synthetic-access with-space" },
		func(c *Credentials) { c.AccessToken = value },
		func(c *Credentials) { c.Scope = "openid email" },
		func(c *Credentials) { c.ExpiresAt = 0 },
	} {
		c := want
		mutate(&c)
		if _, err := Encode(c); err == nil {
			t.Fatal("invalid credentials were accepted")
		}
	}
}

func TestChatGPTOAuthURLAndPKCE(t *testing.T) {
	f, err := NewFlow("urn:uuid:synthetic-host", "", "http://127.0.0.1:8787/auth/callback")
	if err != nil {
		t.Fatal(err)
	}
	u, err := url.Parse(f.AuthorizationURL)
	if err != nil {
		t.Fatal(err)
	}
	q := u.Query()
	if u.Scheme+"://"+u.Host+u.Path != Issuer+"/api/accounts/authorize" ||
		q.Get("client_id") != dynamicClient || q.Get("agent_name_hint") != "ARTEX" ||
		q.Get("scope") != requestedScope || q.Get("resource") != APIBaseURL ||
		q.Get("ext_agent_host_id") != f.HostID || q.Get("nonce") != f.Nonce ||
		q.Get("state") != f.State || q.Get("redirect_uri") != f.RedirectURI ||
		q.Get("response_type") != "code" || q.Get("code_challenge_method") != "S256" {
		t.Fatal("authorization parameters do not implement the direct OSS flow")
	}
	sum := sha256.Sum256([]byte(f.Verifier))
	if q.Get("code_challenge") != base64.RawURLEncoding.EncodeToString(sum[:]) ||
		len(f.Verifier) < 43 || q.Has("id_token_hint") || q.Has("client_secret") {
		t.Fatal("invalid PKCE or private authorization material exposed")
	}
	second, err := NewFlow(f.HostID, "oaiapp_synthetic", f.RedirectURI)
	if err != nil {
		t.Fatal(err)
	}
	returning, _ := url.Parse(second.AuthorizationURL)
	if returning.Query().Get("client_id") != "oaiapp_synthetic" || returning.Query().Has("agent_name_hint") ||
		second.State == f.State || second.Nonce == f.Nonce || second.Verifier == f.Verifier {
		t.Fatal("returning authorization did not reuse client ID with fresh randomness")
	}
	for _, redirect := range []string{
		"http://localhost:8787/auth/callback", "https://127.0.0.1:8787/auth/callback",
		"http://127.0.0.1/auth/callback", "http://127.0.0.1:0/auth/callback",
		"http://127.0.0.1:8787/auth/callback?token=synthetic", "http://user@127.0.0.1:8787/auth/callback",
		"http://127.0.0.1:8787/auth/callback#fragment",
		"http://127.0.0.1:8787/callback", "http://127.0.0.1:8787/other",
		"http://127.0.0.1:8787/auth/callback/", "http://127.0.0.1:8787/%61uth/callback",
		"http://127.0.0.1:8787/auth/../auth/callback",
	} {
		if _, err := NewFlow(f.HostID, "", redirect); err == nil {
			t.Errorf("unsafe callback was accepted: %s", redirect)
		}
	}
	for _, redirect := range []string{
		"http://127.0.0.1:80/auth/callback",
		"http://127.0.0.1:1455/auth/callback",
		"http://127.0.0.1:54321/auth/callback",
	} {
		flow, err := NewFlow(f.HostID, "", redirect)
		if err != nil || flow.RedirectURI != redirect {
			t.Errorf("valid explicit callback port was rejected: %s (%v)", redirect, err)
		}
	}
}
