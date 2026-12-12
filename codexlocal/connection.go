// Package codexlocal defines the local, capability-authenticated connection to
// the official Codex app-server. It never handles OpenAI OAuth credentials.
package codexlocal

import (
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net"
	"net/url"
	"strconv"
	"strings"
)

const (
	Format       = "codex"
	Prefix       = "codex-local:v1:"
	Version      = "0.169.0"
	Blue         = "daybreakBlue"
	DefaultURL   = "ws://host.docker.internal:8805"
	InferenceURL = "https://chatgpt.com/backend-api/codex"
	AccountURL   = "https://chatgpt.com/backend-api/"
	KeyHint      = "Codex local session · Daybreak Blue"
)

type Connection struct {
	Endpoint string `json:"endpoint"`
	Token    string `json:"token"`
}

func IsConnection(key string) bool { return strings.HasPrefix(strings.TrimSpace(key), Prefix) }

// Endpoint deliberately permits only the local host, including Docker Desktop's
// host bridge. No proxy, alternate path, URL credential, redirect or remote host
// may receive the capability or an agent's conversation.
func Endpoint(raw string) (string, error) {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil || u.Scheme != "ws" || u.User != nil || u.RawQuery != "" ||
		u.Fragment != "" || (u.Path != "" && u.Path != "/") || u.RawPath != "" {
		return "", errors.New("Codex requires a local ws://HOST:PORT app-server URL without a path or credentials")
	}
	switch u.Hostname() {
	case "127.0.0.1", "localhost", "::1", "host.docker.internal":
	default:
		return "", errors.New("Codex app-server must be on localhost or host.docker.internal")
	}
	port, err := strconv.Atoi(u.Port())
	if err != nil || port < 1 || port > 65535 {
		return "", errors.New("Codex app-server URL requires an explicit valid port")
	}
	return "ws://" + net.JoinHostPort(u.Hostname(), strconv.Itoa(port)), nil
}

func validToken(token string) bool {
	raw, err := hex.DecodeString(token)
	return err == nil && len(raw) == 32
}

func Encode(endpoint, token string) (string, error) {
	endpoint, err := Endpoint(endpoint)
	if err != nil {
		return "", err
	}
	token = strings.TrimSpace(token)
	if !validToken(token) {
		return "", errors.New("enter the 64-character local connection token, not an OpenAI API key or OAuth token")
	}
	raw, err := json.Marshal(Connection{Endpoint: endpoint, Token: token})
	if err != nil {
		return "", errors.New("could not encode the local Codex connection")
	}
	return Prefix + base64.RawURLEncoding.EncodeToString(raw), nil
}

func Decode(endpoint, key string) (Connection, error) {
	normalized, err := Endpoint(endpoint)
	if err != nil {
		return Connection{}, err
	}
	if !IsConnection(key) {
		key, err = Encode(normalized, key)
		if err != nil {
			return Connection{}, err
		}
	}
	if len(key) > 4096 {
		return Connection{}, errors.New("invalid local Codex connection")
	}
	raw, err := base64.RawURLEncoding.DecodeString(strings.TrimPrefix(strings.TrimSpace(key), Prefix))
	var connection Connection
	if err != nil || json.Unmarshal(raw, &connection) != nil ||
		connection.Endpoint != normalized || !validToken(connection.Token) {
		return Connection{}, errors.New("Codex connection does not match this endpoint; enter its local token again")
	}
	return connection, nil
}

func TokenHash(token string) string {
	sum := sha256.Sum256([]byte(token))
	return hex.EncodeToString(sum[:])
}

// NativeOverrides are pinned to the inspected Codex version. Empty environments
// are additionally required on every thread/turn; these flags alone are not an
// execution boundary. The client also rejects inherited MCP configuration.
func NativeOverrides() []string {
	values := []string{
		`model_provider="openai"`, `forced_login_method="chatgpt"`,
		`openai_base_url="` + InferenceURL + `"`,
		`chatgpt_base_url="` + AccountURL + `"`,
		`cli_auth_credentials_store="file"`, `web_search="disabled"`,
		`thread_unload_delay_secs=0`,
		`approval_policy="never"`, `sandbox_mode="read-only"`,
		`agents.enabled=false`, `notify=[]`, `project_doc_max_bytes=0`,
		`skills.include_instructions=false`, `skills.bundled.enabled=false`,
		`features.skip_host_skill_discovery=true`,
		`include_environment_context=false`, `include_permissions_instructions=false`,
		`include_apps_instructions=false`, `include_collaboration_mode_instructions=false`,
	}
	for _, feature := range DisabledFeatures() {
		if feature == "code_mode" {
			values = append(values, `features.code_mode={enabled=false,direct_only_tool_namespaces=["artex"]}`)
		} else {
			values = append(values, "features."+feature+"=false")
		}
	}
	var args []string
	for _, value := range values {
		args = append(args, "-c", value)
	}
	return args
}

func DisabledFeatures() []string {
	return []string{
		"shell_tool", "codex_hooks", "hooks", "plugin_hooks", "plugins", "apps",
		"code_mode", "code_mode_only", "code_mode_host", "multi_agent_v2",
		"code_mode_only_strict_3p_tools", "incremental_tools",
		"js_repl", "computer_use", "browser_use", "image_generation",
		"memory_tool", "memories", "skill_mcp_dependency_install",
	}
}
