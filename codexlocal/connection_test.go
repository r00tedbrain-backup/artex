package codexlocal

import (
	"crypto/sha256"
	"encoding/hex"
	"strings"
	"testing"
)

func TestLocalConnectionIsEndpointBound(t *testing.T) {
	const endpoint = "ws://host.docker.internal:8805"
	token := strings.Repeat("a1", 32) // synthetic, not an OpenAI credential
	key, err := Encode(endpoint+"/", token)
	if err != nil {
		t.Fatal(err)
	}
	connection, err := Decode(endpoint, key)
	if err != nil || connection.Endpoint != endpoint || connection.Token != token {
		t.Fatal("local capability did not round-trip")
	}
	for _, changed := range []string{"ws://127.0.0.1:8805", "ws://host.docker.internal:8806"} {
		if _, err := Decode(changed, key); err == nil {
			t.Fatal("stored capability was reusable on a different route")
		}
	}
	if _, err := Decode(endpoint, token); err != nil {
		t.Fatal("new raw local capability was not accepted")
	}
	hash := sha256.Sum256([]byte(token))
	if TokenHash(token) != hex.EncodeToString(hash[:]) {
		t.Fatal("capability digest differs from the app-server's ASCII-token digest")
	}
}

func TestLocalConnectionRejectsRemoteAndAmbiguousRoutes(t *testing.T) {
	for _, endpoint := range []string{
		"", "https://api.openai.com/v1", "ws://example.com:8805",
		"ws://127.0.0.2:8805", "ws://localhost", "ws://localhost:0", "ws://localhost:65536",
		"ws://localhost:8805/api", "ws://localhost:8805/?token=x", "ws://localhost:8805/#x",
		"ws://user:pass@localhost:8805", "ws://localhost:8805/%2f", "ws://localhost.evil:8805",
	} {
		t.Run(endpoint, func(t *testing.T) {
			if _, err := Endpoint(endpoint); err == nil {
				t.Fatal("unsafe or ambiguous endpoint accepted")
			}
		})
	}
	for _, endpoint := range []string{"ws://127.0.0.1:8805", "ws://localhost:8805", "ws://[::1]:8805", DefaultURL} {
		if _, err := Endpoint(endpoint); err != nil {
			t.Fatal(err)
		}
	}
	for _, token := range []string{"", "sk-synthetic-openai-key", "synthetic-oauth-token", strings.Repeat("g", 64), strings.Repeat("a", 62)} {
		if _, err := Encode(DefaultURL, token); err == nil {
			t.Fatal("an arbitrary API/OAuth credential was accepted as a local capability")
		}
	}
	if _, err := Decode(DefaultURL, Prefix+"malformed"); err == nil {
		t.Fatal("corrupt local connection envelope accepted")
	}
}

func TestNativeOverridesKeepARTEXToolsDirect(t *testing.T) {
	args := strings.Join(NativeOverrides(), "\n")
	for _, required := range []string{
		`model_provider="openai"`, `forced_login_method="chatgpt"`, `web_search="disabled"`,
		`openai_base_url="https://chatgpt.com/backend-api/codex"`,
		`chatgpt_base_url="https://chatgpt.com/backend-api/"`, `thread_unload_delay_secs=0`,
		`agents.enabled=false`, `features.skip_host_skill_discovery=true`,
		`features.code_mode={enabled=false,direct_only_tool_namespaces=["artex"]}`,
		`features.code_mode_only_strict_3p_tools=false`, `features.incremental_tools=false`,
		`features.shell_tool=false`, `features.plugins=false`, `features.hooks=false`,
	} {
		if !strings.Contains(args, required) {
			t.Fatalf("companion omits safety/exposure override %s", required)
		}
	}
}
