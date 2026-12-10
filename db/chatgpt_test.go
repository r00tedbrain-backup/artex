package db

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Autumn-27/artex/chatgptoauth"
)

func testChatGPTCredentials() chatgptoauth.Credentials {
	return chatgptoauth.Credentials{
		ClientID: "oaiapp_synthetic_test", HostID: "urn:uuid:synthetic-host",
		Issuer: chatgptoauth.Issuer, Subject: "synthetic-subject",
		AccessToken: "synthetic-access-secret", RefreshToken: "synthetic-refresh-secret",
		Scope:     "openid offline_access resource.invoke chatgpt.tokens.use.direct",
		ExpiresAt: time.Now().Add(-time.Minute).Unix(),
	}
}

func TestChatGPTProfileHintAndRoute(t *testing.T) {
	key, err := chatgptoauth.Encode(testChatGPTCredentials())
	if err != nil {
		t.Fatal(err)
	}
	if got := profileKeyHint(key, ""); got != chatGPTKeyHint {
		t.Fatalf("OAuth hint=%q", got)
	}
	if got := profileKeyHint("sk-test-1234", ""); got != "…1234" {
		t.Fatalf("ordinary key hint=%q", got)
	}
	p := LLMProfile{Format: "openai-responses", BaseURL: chatgptoauth.APIBaseURL, APIKey: key}
	if err := validateChatGPTProfile(&p); err != nil {
		t.Fatal(err)
	}
	for _, mutate := range []func(*LLMProfile){
		func(p *LLMProfile) { p.BaseURL = "https://evil.example/v1" },
		func(p *LLMProfile) { p.BaseURL = "http://api.openai.com/v1" },
		func(p *LLMProfile) { p.Format = "openai" },
		func(p *LLMProfile) { p.Proxy = "https://proxy.example" },
		func(p *LLMProfile) { p.APIKey = chatgptoauth.Prefix + "invalid" },
	} {
		bad := p
		mutate(&bad)
		if err := validateChatGPTProfile(&bad); err == nil {
			t.Fatal("invalid OAuth route/envelope accepted")
		}
	}
}

func newChatGPTTestProfile(t *testing.T) (*DB, int64) {
	t.Helper()
	d, err := Open(testDSN(t))
	if err != nil {
		SkipPGUnavailable(t, err)
	}
	t.Cleanup(func() { d.Close() })
	encoded, err := chatgptoauth.Encode(testChatGPTCredentials())
	if err != nil {
		t.Fatal(err)
	}
	id, err := d.SaveProfile(&LLMProfile{
		Name: "synthetic ChatGPT test", Format: "openai-responses", BaseURL: chatgptoauth.APIBaseURL,
		Model: "synthetic-model", APIKey: encoded, Streaming: true, PoolExclude: true,
		PriceInputPerM: 0.123,
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { d.Exec(`DELETE FROM llm_profiles WHERE id=$1`, id) })
	return d, id
}

func TestChatGPTRefreshSerializedAndEncrypted(t *testing.T) {
	d, id := newChatGPTTestProfile(t)
	var refreshes atomic.Int32
	refresh := func(_ context.Context, c chatgptoauth.Credentials) (chatgptoauth.Credentials, error) {
		refreshes.Add(1)
		c.AccessToken, c.RefreshToken = "synthetic-new-access", "synthetic-rotated-refresh"
		c.ExpiresAt = time.Now().Add(time.Hour).Unix()
		return c, nil
	}
	var wg sync.WaitGroup
	for range 12 {
		wg.Go(func() {
			// Independent sources coordinate through the database row lock.
			token, err := (chatGPTProfileTokens{db: d, id: id}).token(t.Context(), refresh)
			if err != nil || token != "synthetic-new-access" {
				t.Errorf("token=%q err=%v", token, err)
			}
		})
	}
	wg.Wait()
	if refreshes.Load() != 1 {
		t.Fatalf("refreshes=%d, want one", refreshes.Load())
	}
	p, err := d.ProfileByID(id)
	if err != nil || p == nil {
		t.Fatalf("profile load: %v", err)
	}
	credentials, err := chatgptoauth.Decode(p.APIKey)
	if err != nil || credentials.RefreshToken != "synthetic-rotated-refresh" ||
		p.Model != "synthetic-model" || p.PriceInputPerM != 0.123 || !p.PoolExclude {
		t.Fatal("refresh did not preserve rotated credentials and profile settings")
	}
	var sealed, hint string
	if err := d.QueryRow(`SELECT api_key,api_key_hint FROM llm_profiles WHERE id=$1`, id).Scan(&sealed, &hint); err != nil {
		t.Fatal(err)
	}
	if !isEncrypted(sealed) || strings.Contains(sealed, "synthetic-") || hint != chatGPTKeyHint {
		t.Fatal("credentials/hint are not safely stored")
	}
	// A new source after a cache/process restart reads the persisted rotation.
	if _, err := (chatGPTProfileTokens{db: d, id: id}).token(t.Context(), func(context.Context, chatgptoauth.Credentials) (chatgptoauth.Credentials, error) {
		t.Error("fresh persisted token was refreshed again")
		return chatgptoauth.Credentials{}, errors.New("unexpected refresh")
	}); err != nil {
		t.Fatal(err)
	}
}

func TestChatGPTRefreshFailsClosed(t *testing.T) {
	d, id := newChatGPTTestProfile(t)
	source := chatGPTProfileTokens{db: d, id: id}
	before, _ := d.ProfileByID(id)
	for _, refresh := range []func(context.Context, chatgptoauth.Credentials) (chatgptoauth.Credentials, error){
		func(context.Context, chatgptoauth.Credentials) (chatgptoauth.Credentials, error) {
			return chatgptoauth.Credentials{}, errors.New("synthetic transient failure")
		},
		func(_ context.Context, c chatgptoauth.Credentials) (chatgptoauth.Credentials, error) {
			c.Subject = "another-subject"
			return c, nil
		},
		func(_ context.Context, c chatgptoauth.Credentials) (chatgptoauth.Credentials, error) {
			c.AccessToken = ""
			return c, nil // Persistence validation must fail before returning a bearer.
		},
	} {
		if token, err := source.token(t.Context(), refresh); err == nil || token != "" {
			t.Fatal("failed refresh returned a usable bearer")
		}
		after, _ := d.ProfileByID(id)
		if after.APIKey != before.APIKey {
			t.Fatal("failed refresh erased or replaced durable credentials")
		}
	}
}

func TestChatGPTReconnectWinsConcurrentRefresh(t *testing.T) {
	d, id := newChatGPTTestProfile(t)
	key := fmt.Sprintf("synthetic-reconnect-%d", id)
	current := testChatGPTCredentials()
	registration, _ := json.Marshal(ChatGPTRegistration{
		ClientID: current.ClientID, HostID: current.HostID, Issuer: current.Issuer, Subject: current.Subject, ProfileID: id,
	})
	if err := d.SetSetting("chatgpt.registration."+key, string(registration)); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { d.Exec(`DELETE FROM settings WHERE key=$1`, "chatgpt.registration."+key) })
	entered, release := make(chan struct{}), make(chan struct{})
	refreshed := make(chan error, 1)
	go func() {
		_, err := (chatGPTProfileTokens{db: d, id: id}).token(t.Context(), func(_ context.Context, c chatgptoauth.Credentials) (chatgptoauth.Credentials, error) {
			close(entered)
			<-release
			c.AccessToken, c.RefreshToken = "synthetic-refresh-access", "synthetic-refresh-rotation"
			c.ExpiresAt = time.Now().Add(time.Hour).Unix()
			return c, nil
		})
		refreshed <- err
	}()
	<-entered
	reconnected := make(chan error, 1)
	newCredentials := testChatGPTCredentials()
	newCredentials.AccessToken, newCredentials.RefreshToken = "synthetic-reconnect-access", "synthetic-reconnect-refresh"
	newCredentials.ExpiresAt = time.Now().Add(time.Hour).Unix()
	go func() {
		_, err := d.SaveChatGPTConnection(t.Context(), key, "ignored existing name", "ignored existing model", newCredentials)
		reconnected <- err
	}()
	close(release)
	if err := <-refreshed; err != nil {
		t.Fatal(err)
	}
	if err := <-reconnected; err != nil {
		t.Fatal(err)
	}
	p, _ := d.ProfileByID(id)
	got, err := chatgptoauth.Decode(p.APIKey)
	if err != nil || got.RefreshToken != newCredentials.RefreshToken {
		t.Fatal("stale refresh overwrote reauthorization")
	}
}

func TestChatGPTCancelledCallerRetainsRotatedRefresh(t *testing.T) {
	d, id := newChatGPTTestProfile(t)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	token, err := (chatGPTProfileTokens{db: d, id: id}).token(ctx, func(opCtx context.Context, c chatgptoauth.Credentials) (chatgptoauth.Credentials, error) {
		cancel() // The caller disconnects after the remote server rotates R0.
		if opCtx.Err() != nil {
			t.Fatal("refresh operation still uses the cancelled request context")
		}
		c.AccessToken, c.RefreshToken = "synthetic-durable-access", "synthetic-durable-rotation"
		c.ExpiresAt = time.Now().Add(time.Hour).Unix()
		return c, nil
	})
	if !errors.Is(err, context.Canceled) || token != "" {
		t.Fatal("cancelled caller did not remain cancelled")
	}
	p, _ := d.ProfileByID(id)
	credentials, err := chatgptoauth.Decode(p.APIKey)
	if err != nil || credentials.RefreshToken != "synthetic-durable-rotation" {
		t.Fatal("caller cancellation discarded a successful remote rotation")
	}
	if token, err := (chatGPTProfileTokens{db: d, id: id}).token(t.Context(), func(context.Context, chatgptoauth.Credentials) (chatgptoauth.Credentials, error) {
		t.Error("the next caller unnecessarily refreshed a persisted rotation")
		return chatgptoauth.Credentials{}, errors.New("unexpected refresh")
	}); err != nil || token != "synthetic-durable-access" {
		t.Fatal("the next caller could not use the durable rotation")
	}
	if _, err := (chatGPTProfileTokens{db: d, id: id}).token(ctx, func(context.Context, chatgptoauth.Credentials) (chatgptoauth.Credentials, error) {
		t.Error("pre-cancelled caller refreshed credentials")
		return chatgptoauth.Credentials{}, errors.New("unexpected refresh")
	}); !errors.Is(err, context.Canceled) {
		t.Fatal("pre-cancelled caller was not rejected")
	}
}

func TestChatGPTRegistrationRetentionCannotEraseAnotherProcess(t *testing.T) {
	d, _ := newChatGPTTestProfile(t)
	key := fmt.Sprintf("synthetic-retention-%d", time.Now().UnixNano())
	t.Cleanup(func() {
		d.Exec(`DELETE FROM settings WHERE key=$1`, "chatgpt.registration."+key)
		d.Exec(`DELETE FROM llm_profiles WHERE name=$1`, key)
	})
	var successes atomic.Int32
	var winner atomic.Value
	var wg sync.WaitGroup
	for _, clientID := range []string{"oaiapp_synthetic_a", "oaiapp_synthetic_b"} {
		wg.Go(func() {
			reg, err := d.RetainChatGPTRegistration(t.Context(), key, clientID, "urn:uuid:synthetic-host")
			if err == nil {
				successes.Add(1)
				winner.Store(reg)
			}
		})
	}
	wg.Wait()
	if successes.Load() != 1 {
		t.Fatalf("concurrent registrations accepted=%d, want one", successes.Load())
	}
	reg := winner.Load().(ChatGPTRegistration)
	c := testChatGPTCredentials()
	c.ClientID = reg.ClientID
	id, err := d.SaveChatGPTConnection(t.Context(), key, key, "synthetic-model", c)
	if err != nil {
		t.Fatal(err)
	}
	current, err := d.RetainChatGPTRegistration(t.Context(), key, reg.ClientID, reg.HostID)
	if err != nil || current.ProfileID != id || current.Subject != c.Subject {
		t.Fatal("a stale retention request erased a completed profile mapping")
	}
	if _, err := d.RetainChatGPTRegistration(t.Context(), key, "oaiapp_conflicting", reg.HostID); err == nil {
		t.Fatal("another process replaced the issued client")
	}
	after, _ := d.ChatGPTRegistration(key)
	if after != current {
		t.Fatal("conflicting registration changed the verified mapping")
	}
}

func TestChatGPTConnectionMappingIsAtomic(t *testing.T) {
	d, _ := newChatGPTTestProfile(t)
	const key = "synthetic-atomic-registration"
	const name = "synthetic atomic ChatGPT connection"
	t.Cleanup(func() {
		d.Exec(`DROP TRIGGER IF EXISTS test_chatgpt_mapping_failure ON settings`)
		d.Exec(`DROP FUNCTION IF EXISTS test_chatgpt_mapping_failure()`)
		d.Exec(`DELETE FROM settings WHERE key=$1`, "chatgpt.registration."+key)
		d.Exec(`DELETE FROM llm_profiles WHERE name=$1`, name)
	})
	c := testChatGPTCredentials()
	if _, err := d.RetainChatGPTRegistration(t.Context(), key, c.ClientID, c.HostID); err != nil {
		t.Fatal(err)
	}
	// Fail precisely after profile insertion, on the registration UPDATE.
	_, err := d.Exec(`CREATE FUNCTION test_chatgpt_mapping_failure() RETURNS trigger AS $$
BEGIN
 IF NEW.key='chatgpt.registration.synthetic-atomic-registration' THEN
  RAISE EXCEPTION 'synthetic mapping-write failure';
 END IF;
 RETURN NEW;
END;
$$ LANGUAGE plpgsql;
CREATE TRIGGER test_chatgpt_mapping_failure BEFORE UPDATE ON settings
FOR EACH ROW EXECUTE FUNCTION test_chatgpt_mapping_failure()`)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := d.SaveChatGPTConnection(t.Context(), key, name, "synthetic-model", c); err == nil {
		t.Fatal("mapping failure was ignored")
	}
	var count int
	if err := d.QueryRow(`SELECT count(*) FROM llm_profiles WHERE name=$1`, name).Scan(&count); err != nil || count != 0 {
		t.Fatal("failed mapping left an orphaned encrypted profile")
	}
	retained, _ := d.ChatGPTRegistration(key)
	if retained.ClientID != c.ClientID || retained.ProfileID != 0 || retained.Subject != "" {
		t.Fatal("failed finalization changed the retained registration")
	}
	if _, err := d.Exec(`DROP TRIGGER test_chatgpt_mapping_failure ON settings`); err != nil {
		t.Fatal(err)
	}
	id, err := d.SaveChatGPTConnection(t.Context(), key, name, "synthetic-model", c)
	if err != nil {
		t.Fatalf("retry with the same registration failed: %v", err)
	}
	saved, _ := d.ChatGPTRegistration(key)
	if saved.ProfileID != id || saved.Subject != c.Subject {
		t.Fatal("successful retry did not persist the verified mapping")
	}
	if _, err := d.Exec(`DELETE FROM llm_profiles WHERE id=$1`, id); err != nil {
		t.Fatal(err)
	}
	recreated, err := d.SaveChatGPTConnection(t.Context(), key, name, "synthetic-model", c)
	if err != nil || recreated == id {
		t.Fatal("deleted local profile could not reuse its retained client registration")
	}
	restored, _ := d.ChatGPTRegistration(key)
	if restored.ClientID != c.ClientID || restored.ProfileID != recreated {
		t.Fatal("recreating the local profile changed the OpenAI client")
	}
}
