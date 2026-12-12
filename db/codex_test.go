package db

import (
	"strings"
	"testing"

	"github.com/Autumn-27/artex/codexlocal"
)

func TestCodexProfileValidation(t *testing.T) {
	p := LLMProfile{
		Name: "synthetic Codex", Format: codexlocal.Format, Model: "synthetic-blue",
		APIKey: strings.Repeat("a2", 32), MaxTokens: 1024, MaxTokensField: "max_tokens",
	}
	d := &DB{}
	if err := d.validateCodexProfile(&p); err != nil {
		t.Fatal(err)
	}
	if !p.PoolExclude || p.APIKeyHint != codexlocal.KeyHint ||
		p.BaseURL != codexlocal.DefaultURL || !codexlocal.IsConnection(p.APIKey) ||
		p.MaxTokens != 0 || p.MaxTokensField != "" {
		t.Fatal("local Codex profile was not normalized or excluded from fallback")
	}
	for _, mutate := range []func(*LLMProfile){
		func(p *LLMProfile) { p.Format = "openai" },
		func(p *LLMProfile) { p.BaseURL = "ws://localhost:8805" },
		func(p *LLMProfile) { p.Proxy = "http://localhost:9090" },
		func(p *LLMProfile) { p.CustomHeaders = "Authorization: synthetic" },
		func(p *LLMProfile) { p.UserAgent = "custom" },
		func(p *LLMProfile) { p.ThinkingType = "enabled" },
		func(p *LLMProfile) { p.SessionHeaderMode = "session" },
		func(p *LLMProfile) { p.RatePerMinute = 3 },
	} {
		bad := p
		mutate(&bad)
		if err := d.validateCodexProfile(&bad); err == nil {
			t.Fatal("invalid Codex credential route or settings accepted")
		}
	}
	if profileKeyHint(p.APIKey, "") != codexlocal.KeyHint {
		t.Fatal("local capability bytes were used in a public hint")
	}
}

func TestCodexProfileStorageAndProviderChanges(t *testing.T) {
	d, err := Open(testDSN(t))
	if err != nil {
		SkipPGUnavailable(t, err)
	}
	t.Cleanup(func() { d.Close() })
	p := &LLMProfile{Name: "synthetic local Codex", Format: codexlocal.Format,
		Model: "synthetic-blue", APIKey: strings.Repeat("a3", 32)}
	id, err := d.SaveProfile(p)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { d.Exec("DELETE FROM llm_profiles WHERE id=$1", id) })
	stored, err := d.ProfileByID(id)
	if err != nil || stored == nil || !stored.PoolExclude || !codexlocal.IsConnection(stored.APIKey) {
		t.Fatal("Codex profile failed to round-trip through storage")
	}
	var ciphertext string
	if err := d.QueryRow("SELECT api_key FROM llm_profiles WHERE id=$1", id).Scan(&ciphertext); err != nil ||
		!isEncrypted(ciphertext) || strings.Contains(ciphertext, stored.APIKey) {
		t.Fatal("local capability is not encrypted at rest")
	}
	edited := *stored
	edited.APIKey, edited.Name = "", "edited synthetic Codex"
	if _, err := d.SaveProfile(&edited); err != nil {
		t.Fatal("ordinary edit could not preserve the local capability")
	}
	edited.Format = "anthropic"
	if _, err := d.SaveProfile(&edited); err == nil {
		t.Fatal("changing provider reused the local capability")
	}
	edited = *stored
	edited.APIKey, edited.BaseURL = "", "ws://localhost:8806"
	if _, err := d.SaveProfile(&edited); err == nil {
		t.Fatal("changing endpoint reused the local capability")
	}
	edited.APIKey = strings.Repeat("b4", 32)
	if _, err := d.SaveProfile(&edited); err != nil {
		t.Fatal("explicit new local capability could not update the endpoint")
	}
}
