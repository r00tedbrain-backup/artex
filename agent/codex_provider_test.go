package agent

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"reflect"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Autumn-27/artex/codexlocal"
	"github.com/Autumn-27/artex/db"
	"github.com/Autumn-27/norma/agentcore"
	"github.com/Autumn-27/norma/hook"
	"github.com/Autumn-27/norma/llm"
	"github.com/Autumn-27/norma/permission"
	"github.com/Autumn-27/norma/tool"
	"github.com/gorilla/websocket"
)

const (
	codexMockToken = "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"
	codexMockModel = "synthetic-blue-model"
)

type codexMockFrame struct {
	ID     json.RawMessage `json:"id"`
	Method string          `json:"method"`
	Params json.RawMessage `json:"params"`
	Result json.RawMessage `json:"result"`
	Error  json.RawMessage `json:"error"`
}

type codexMockRecord struct {
	peer int
	codexMockFrame
}

type codexMockScript struct {
	handle  func(*codexMockPeer, codexMockFrame) bool
	onTurn  func(*codexMockPeer)
	onReply func(*codexMockPeer, codexMockFrame)
}

type codexMock struct {
	t      *testing.T
	server *httptest.Server
	script codexMockScript
	mu     sync.Mutex
	peers  []*codexMockPeer
	log    []codexMockRecord
	closed bool
	wg     sync.WaitGroup
}

// Each peer has one reader/writer, both in its HTTP handler. Tests inspect the
// mutex-protected transcript instead of racing that handler's protocol state.
type codexMockPeer struct {
	mock    *codexMock
	conn    *websocket.Conn
	id      int
	thread  string
	turn    string
	aliases []string
	input   string
	replies int
}

func newCodexMock(t *testing.T, script codexMockScript) *codexMock {
	t.Helper()
	m := &codexMock{t: t, script: script}
	m.server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer "+codexMockToken {
			http.Error(w, "synthetic capability required", http.StatusUnauthorized)
			return
		}
		upgrader := websocket.Upgrader{}
		conn, err := upgrader.Upgrade(w, r, nil)
		if err != nil {
			t.Errorf("mock websocket upgrade: %v", err)
			return
		}
		m.mu.Lock()
		if m.closed {
			m.mu.Unlock()
			conn.Close()
			return
		}
		id := len(m.peers) + 1
		p := &codexMockPeer{mock: m, conn: conn, id: id,
			thread: fmt.Sprintf("thread-%d", id), turn: fmt.Sprintf("turn-%d", id)}
		m.peers = append(m.peers, p)
		m.wg.Add(1)
		m.mu.Unlock()
		defer m.wg.Done()
		defer conn.Close()
		for {
			var frame codexMockFrame
			if err := conn.ReadJSON(&frame); err != nil {
				return
			}
			m.mu.Lock()
			m.log = append(m.log, codexMockRecord{peer: p.id, codexMockFrame: frame})
			m.mu.Unlock()
			if script.handle != nil && script.handle(p, frame) {
				continue
			}
			p.handle(frame)
		}
	}))
	t.Cleanup(func() {
		m.mu.Lock()
		m.closed = true
		peers := slices.Clone(m.peers)
		m.mu.Unlock()
		for _, p := range peers {
			p.conn.Close()
		}
		m.server.Close()
		m.wg.Wait()
	})
	return m
}

func (m *codexMock) provider(t *testing.T) *codexProvider {
	t.Helper()
	p, err := newCodexProvider(Config{
		Format: FormatCodex, BaseURL: "ws" + strings.TrimPrefix(m.server.URL, "http"),
		APIKey: codexMockToken, Model: codexMockModel, ReasoningEffort: "high",
	})
	if err != nil {
		t.Fatal(err)
	}
	return p
}

func (m *codexMock) frames(method string) []codexMockRecord {
	m.mu.Lock()
	defer m.mu.Unlock()
	var out []codexMockRecord
	for _, frame := range m.log {
		if frame.Method == method {
			out = append(out, frame)
		}
	}
	return out
}

func (p *codexMockPeer) send(value any) {
	if err := p.conn.WriteJSON(value); err != nil {
		p.mock.mu.Lock()
		closed := p.mock.closed
		p.mock.mu.Unlock()
		if !closed {
			p.mock.t.Errorf("mock websocket write: %v", err)
		}
	}
}

func (p *codexMockPeer) reply(id json.RawMessage, result any) {
	p.send(map[string]any{"id": id, "result": result})
}

func (p *codexMockPeer) notify(method string, params any) {
	p.send(map[string]any{"method": method, "params": params})
}

func (p *codexMockPeer) text(text string) {
	p.notify("item/completed", map[string]any{"threadId": p.thread, "turnId": p.turn,
		"item": map[string]any{"id": "message", "type": "agentMessage", "text": text}})
}

func (p *codexMockPeer) finish(text string) {
	p.text(text)
	p.notify("turn/completed", map[string]any{"threadId": p.thread,
		"turn": map[string]any{"id": p.turn, "status": "completed", "items": []any{}, "error": nil}})
}

func (p *codexMockPeer) toolParams(callID string, index int) map[string]any {
	return map[string]any{
		"threadId": p.thread, "turnId": p.turn, "callId": callID,
		"namespace": "artex", "tool": p.aliases[index],
		"arguments": map[string]any{"text": "synthetic input"},
	}
}

func (p *codexMockPeer) tool(id any, callID string, index int) {
	p.send(map[string]any{"id": id, "method": "item/tool/call", "params": p.toolParams(callID, index)})
}

func (p *codexMockPeer) usage(input, cached, write, output int) {
	p.notify("thread/tokenUsage/updated", map[string]any{
		"threadId": p.thread, "turnId": p.turn, "tokenUsage": map[string]any{
			"total": map[string]int{"inputTokens": input, "cachedInputTokens": cached,
				"cacheWriteInputTokens": write, "outputTokens": output},
		},
	})
}

func codexMockLateRetirementUsage(p *codexMockPeer, frame codexMockFrame) bool {
	if p.id != 1 {
		return false
	}
	switch frame.Method {
	case "turn/interrupt":
		p.usage(40, 9, 4, 5)
	case "thread/unsubscribe":
		p.usage(45, 10, 5, 6)
		p.reply(frame.ID, map[string]any{"status": "unsubscribed"})
		// Native usage can still arrive after the unsubscribe acknowledgment.
		// The matching idle-eviction event, not the reply, ends retirement.
		p.usage(50, 10, 5, 7)
		p.notify("thread/closed", map[string]any{"threadId": p.thread})
		return true
	}
	return false
}

func (p *codexMockPeer) handle(frame codexMockFrame) {
	switch frame.Method {
	case "":
		p.replies++
		if p.mock.script.onReply != nil {
			p.mock.script.onReply(p, frame)
		}
	case "initialize":
		p.reply(frame.ID, map[string]any{"userAgent": "codex_mock/" + codexlocal.Version + " (synthetic)"})
	case "initialized":
	case "account/gatewayOAuth/read":
		p.reply(frame.ID, map[string]any{"required": false})
	case "account/read":
		p.reply(frame.ID, map[string]any{"account": map[string]any{"type": "chatgpt"}})
	case "config/read":
		p.reply(frame.ID, map[string]any{"config": codexSafeMockConfig()})
	case "model/list":
		p.reply(frame.ID, map[string]any{"data": []any{codexMockCatalogEntry(codexMockModel, false, "daybreakBlue")}, "nextCursor": nil})
	case "thread/start":
		var params struct {
			Dynamic []struct {
				Tools []struct {
					Name string `json:"name"`
				} `json:"tools"`
			} `json:"dynamicTools"`
		}
		if err := json.Unmarshal(frame.Params, &params); err != nil {
			p.mock.t.Errorf("mock thread parameters: %v", err)
		}
		for _, namespace := range params.Dynamic {
			for _, tool := range namespace.Tools {
				p.aliases = append(p.aliases, tool.Name)
			}
		}
		p.reply(frame.ID, codexMockThreadResult(p.thread))
	case "turn/start":
		var params struct {
			Input []struct{ Text string } `json:"input"`
		}
		if err := json.Unmarshal(frame.Params, &params); err != nil || len(params.Input) != 1 {
			p.mock.t.Errorf("mock turn input: %s (%v)", frame.Params, err)
		} else {
			p.input = params.Input[0].Text
		}
		p.reply(frame.ID, map[string]any{"turn": map[string]any{
			"id": p.turn, "status": "inProgress", "items": []any{}, "error": nil,
		}})
		if p.mock.script.onTurn != nil {
			p.mock.script.onTurn(p)
		} else {
			p.finish("synthetic answer")
		}
	case "turn/interrupt":
		p.reply(frame.ID, map[string]any{})
		p.notify("turn/completed", map[string]any{"threadId": p.thread,
			"turn": map[string]any{"id": p.turn, "status": "interrupted", "items": []any{}, "error": nil}})
	case "thread/unsubscribe":
		p.reply(frame.ID, map[string]any{"status": "unsubscribed"})
		p.notify("thread/closed", map[string]any{"threadId": p.thread})
	case "thread/inject_items":
		p.reply(frame.ID, map[string]any{})
	default:
		p.mock.t.Errorf("unexpected client method %q", frame.Method)
		p.send(map[string]any{"id": frame.ID, "error": map[string]any{"code": -32601, "message": "unexpected mock method"}})
	}
}

// This list is intentionally explicit, not derived from DisabledFeatures: a
// production regression must not silently weaken the mock's safety contract.
func codexSafeMockConfig() map[string]any {
	features := map[string]any{
		"skip_host_skill_discovery": true,
		"code_mode": map[string]any{
			"enabled": false, "direct_only_tool_namespaces": []string{"artex"},
		},
	}
	for _, feature := range []string{
		"shell_tool", "codex_hooks", "hooks", "plugin_hooks", "plugins", "apps",
		"code_mode_only", "code_mode_host", "multi_agent_v2", "code_mode_only_strict_3p_tools",
		"incremental_tools", "js_repl", "computer_use", "browser_use", "image_generation",
		"memory_tool", "memories", "skill_mcp_dependency_install",
	} {
		features[feature] = false
	}
	return map[string]any{
		"model_provider": "openai", "openai_base_url": "https://chatgpt.com/backend-api/codex",
		"chatgpt_base_url":         "https://chatgpt.com/backend-api/",
		"thread_unload_delay_secs": 0, "mcp_servers": map[string]any{},
		"agents": map[string]any{"enabled": false}, "features": features,
	}
}

func codexMockThreadResult(id string) map[string]any {
	return map[string]any{
		"thread": map[string]any{"id": id, "ephemeral": true}, "model": codexMockModel, "modelProvider": "openai",
		"sandbox": map[string]any{"type": "readOnly"}, "instructionSources": []string{},
	}
}

func codexMockCatalogEntry(model string, hidden bool, programs ...string) map[string]any {
	return map[string]any{"model": model, "hidden": hidden,
		"availableAccessPrograms": map[string]any{"cyber": programs}}
}

func codexMockRequest() llm.CompletionRequest {
	return llm.CompletionRequest{
		System:   []string{"synthetic host policy", "tools execute only in ARTEX"},
		Messages: []llm.Message{llm.UserText("synthetic user request")},
		Tools: []llm.ToolSchema{
			{Name: "mcp__test.server__read/path", Description: "Synthetic read",
				InputSchema: map[string]any{"type": "object", "properties": map[string]any{
					"text": map[string]any{"type": "string"},
				}, "required": []string{"text"}, "additionalProperties": false}},
			{Name: "mcp__test.server__denied-action", Description: "Synthetic guarded action",
				InputSchema: map[string]any{"type": "object"}},
		},
	}
}

func codexMockRun(t *testing.T) context.Context {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 8*time.Second)
	t.Cleanup(cancel)
	ctx, closeRun := withCodexRun(ctx)
	t.Cleanup(closeRun)
	return ctx
}

func codexInvoke(p *codexProvider, ctx context.Context, req llm.CompletionRequest, stream bool) (llm.Message, string, llm.Usage, error) {
	if !stream {
		return p.Complete(ctx, req)
	}
	acc := llm.NewAccumulator()
	stopped := false
	for event, err := range p.Stream(ctx, req) {
		if err != nil {
			return llm.Message{}, "", llm.Usage{}, err
		}
		acc.Add(event)
		stopped = event.Type == llm.SEMessageStop
	}
	if !stopped {
		return llm.Message{}, "", llm.Usage{}, errors.New("stream omitted message_stop")
	}
	return acc.Message(), acc.StopReason, acc.Usage, nil
}

func codexWantJSON(t *testing.T, raw json.RawMessage, want any) {
	t.Helper()
	expected, err := json.Marshal(want)
	if err != nil {
		t.Fatal(err)
	}
	var gotValue, wantValue any
	if json.Unmarshal(raw, &gotValue) != nil || json.Unmarshal(expected, &wantValue) != nil ||
		!reflect.DeepEqual(gotValue, wantValue) {
		t.Fatalf("wire JSON = %s; want %s", raw, expected)
	}
}

func codexWantCounts(t *testing.T, mock *codexMock, counts map[string]int) {
	t.Helper()
	for method, want := range counts {
		if got := len(mock.frames(method)); got != want {
			t.Errorf("method %q received %d times; want %d", method, got, want)
		}
	}
}

func codexAwait[T any](t *testing.T, ch <-chan T) T {
	t.Helper()
	select {
	case value := <-ch:
		return value
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for synthetic app-server")
		var zero T
		return zero
	}
}

func TestCodexModelsHandshakeAndBlueCatalog(t *testing.T) {
	mock := newCodexMock(t, codexMockScript{handle: func(p *codexMockPeer, frame codexMockFrame) bool {
		if frame.Method != "model/list" {
			return false
		}
		var params struct{ Cursor string }
		if err := json.Unmarshal(frame.Params, &params); err != nil {
			t.Errorf("catalog parameters: %v", err)
		}
		if params.Cursor == "" {
			p.reply(frame.ID, map[string]any{"data": []any{
				codexMockCatalogEntry("standard-only", false, "standard"),
				codexMockCatalogEntry("hidden-blue", true, "daybreakBlue"),
				map[string]any{"model": "missing-access", "hidden": false},
				codexMockCatalogEntry(codexMockModel, false, "daybreakBlue", "daybreakRed"),
			}, "nextCursor": "synthetic-page-2"})
		} else {
			if params.Cursor != "synthetic-page-2" {
				t.Errorf("unexpected catalog cursor %q", params.Cursor)
			}
			p.reply(frame.ID, map[string]any{"data": []any{
				codexMockCatalogEntry("red-only", false, "daybreakRed"),
				codexMockCatalogEntry("second-blue", false, "daybreakBlue"),
			}, "nextCursor": nil})
		}
		return true
	}})
	models, err := mock.provider(t).Models(t.Context())
	if err != nil || !slices.Equal(models, []string{codexMockModel, "second-blue"}) {
		t.Fatalf("Blue models = %v, err=%v", models, err)
	}
	codexWantCounts(t, mock, map[string]int{"initialize": 1, "initialized": 1, "account/read": 1,
		"account/gatewayOAuth/read": 1, "model/list": 2, "thread/start": 0, "turn/start": 0})
	codexWantJSON(t, mock.frames("initialize")[0].Params, map[string]any{
		"clientInfo":   map[string]string{"name": "artex", "version": "0.1.0"},
		"capabilities": map[string]bool{"experimentalApi": true, "explicitGatewayOauth": true},
	})
	codexWantJSON(t, mock.frames("account/gatewayOAuth/read")[0].Params, map[string]any{"modelProvider": "openai"})
	codexWantJSON(t, mock.frames("account/read")[0].Params, map[string]any{"refreshToken": false})
	codexWantJSON(t, mock.frames("model/list")[0].Params,
		map[string]any{"modelProvider": "openai", "includeHidden": false, "limit": 100})
	codexWantJSON(t, mock.frames("model/list")[1].Params,
		map[string]any{"modelProvider": "openai", "includeHidden": false, "limit": 100, "cursor": "synthetic-page-2"})
}

func TestCodexUnsafeSetupNeverStartsThread(t *testing.T) {
	tests := []struct {
		name, method, reason string
		result               any
		mutateConfig         func(map[string]any)
	}{
		{name: "wrong-version", method: "initialize", reason: "unsupported app-server version",
			result: map[string]any{"userAgent": "codex_mock/0.168.0 (synthetic)"}},
		{name: "gateway-auth", method: "account/gatewayOAuth/read", reason: "gateway sign-in",
			result: map[string]any{"required": true}},
		{name: "api-key-account", method: "account/read", reason: "API-key fallback is disabled",
			result: map[string]any{"account": map[string]any{"type": "apiKey"}}},
		{name: "no-account", method: "account/read", reason: "approved ChatGPT account",
			result: map[string]any{"account": nil}},
		{name: "no-blue-fallback", method: "model/list", reason: "no Standard or alternate-model fallback",
			result: map[string]any{"data": []any{codexMockCatalogEntry(codexMockModel, false, "standard")}}},
		{name: "inherited-mcp", reason: "no inherited MCP servers", mutateConfig: func(c map[string]any) {
			c["mcp_servers"] = map[string]any{"unexpected": map[string]any{}}
		}},
		{name: "alternate-inference-url", reason: "dedicated Codex home", mutateConfig: func(c map[string]any) {
			c["openai_base_url"] = "https://synthetic.invalid"
		}},
		{name: "alternate-account-url", reason: "dedicated Codex home", mutateConfig: func(c map[string]any) {
			c["chatgpt_base_url"] = "https://synthetic.invalid"
		}},
		{name: "missing-unload-delay", reason: "dedicated Codex home", mutateConfig: func(c map[string]any) {
			delete(c, "thread_unload_delay_secs")
		}},
		{name: "nonzero-unload-delay", reason: "dedicated Codex home", mutateConfig: func(c map[string]any) {
			c["thread_unload_delay_secs"] = 1
		}},
		{name: "code-mode-host-fallback", reason: "native code-mode host", mutateConfig: func(c map[string]any) {
			c["features"].(map[string]any)["code_mode_host"] = map[string]any{"enabled": false}
		}},
		{name: "native-shell", reason: "native capability shell_tool", mutateConfig: func(c map[string]any) {
			c["features"].(map[string]any)["shell_tool"] = true
		}},
		{name: "missing-native-flag", reason: "native capability browser_use", mutateConfig: func(c map[string]any) {
			delete(c["features"].(map[string]any), "browser_use")
		}},
		{name: "code-mode-enabled", reason: "native capability code_mode", mutateConfig: func(c map[string]any) {
			c["features"].(map[string]any)["code_mode"].(map[string]any)["enabled"] = true
		}},
		{name: "code-mode-indirect", reason: "exposed directly", mutateConfig: func(c map[string]any) {
			c["features"].(map[string]any)["code_mode"] = false
		}},
		{name: "code-mode-wrong-namespace", reason: "exposed directly", mutateConfig: func(c map[string]any) {
			c["features"].(map[string]any)["code_mode"].(map[string]any)["direct_only_tool_namespaces"] = []string{"other"}
		}},
		{name: "host-skills", reason: "host skill discovery", mutateConfig: func(c map[string]any) {
			c["features"].(map[string]any)["skip_host_skill_discovery"] = false
		}},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			mock := newCodexMock(t, codexMockScript{handle: func(p *codexMockPeer, frame codexMockFrame) bool {
				if test.mutateConfig != nil && frame.Method == "config/read" {
					config := codexSafeMockConfig()
					test.mutateConfig(config)
					p.reply(frame.ID, map[string]any{"config": config})
					return true
				}
				if frame.Method == test.method {
					p.reply(frame.ID, test.result)
					return true
				}
				return false
			}})
			req := codexMockRequest()
			req.Tools = nil
			_, _, _, err := mock.provider(t).Complete(t.Context(), req)
			if !IsCodexError(err) || !strings.Contains(err.Error(), test.reason) {
				t.Fatalf("setup error = %v; want non-retryable %q", err, test.reason)
			}
			codexWantCounts(t, mock, map[string]int{"thread/start": 0, "turn/start": 0, "initialize": 1})
			if test.mutateConfig != nil {
				codexWantCounts(t, mock, map[string]int{"account/gatewayOAuth/read": 0, "account/read": 0})
			}
		})
	}
}

func TestCodexThreadIsolationOverridesRejectedBeforeTurn(t *testing.T) {
	tests := []struct {
		name   string
		mutate func(map[string]any)
	}{
		{"model-fallback", func(r map[string]any) { r["model"] = "synthetic-standard-model" }},
		{"provider-fallback", func(r map[string]any) { r["modelProvider"] = "synthetic-other-provider" }},
		{"writable-sandbox", func(r map[string]any) { r["sandbox"] = map[string]any{"type": "workspaceWrite"} }},
		{"inherited-instructions", func(r map[string]any) { r["instructionSources"] = []string{"/synthetic/AGENTS.md"} }},
		{"persistent-thread", func(r map[string]any) { r["thread"].(map[string]any)["ephemeral"] = false }},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			mock := newCodexMock(t, codexMockScript{handle: func(p *codexMockPeer, frame codexMockFrame) bool {
				if frame.Method != "thread/start" {
					return false
				}
				result := codexMockThreadResult(p.thread)
				test.mutate(result)
				p.reply(frame.ID, result)
				return true
			}})
			req := codexMockRequest()
			req.Tools = nil
			_, _, _, err := mock.provider(t).Complete(t.Context(), req)
			if !IsCodexError(err) || !strings.Contains(err.Error(), "isolated thread settings") {
				t.Fatalf("unsafe native thread accepted: %v", err)
			}
			codexWantCounts(t, mock, map[string]int{"thread/start": 1, "turn/start": 0, "thread/unsubscribe": 1})
		})
	}
}

func TestCodexCaptureRunExecutesOnlyHostApprovedTools(t *testing.T) {
	for _, nonStreaming := range []bool{false, true} {
		t.Run(map[bool]string{false: "Stream", true: "Complete"}[nonStreaming], func(t *testing.T) {
			mock := newCodexMock(t, codexMockScript{
				onTurn: func(p *codexMockPeer) {
					if len(p.aliases) == 0 {
						p.finish("synthetic judge allow")
						return
					}
					p.tool("host-rpc/1", "host-tool-1", 0)
				},
				onReply: func(p *codexMockPeer, frame codexMockFrame) {
					if p.replies == 1 {
						p.tool("host-rpc/2", "host-tool-2", 1)
					} else if p.replies == 2 {
						params := p.toolParams("host-tool-3", 0)
						params["arguments"] = map[string]any{"text": 123}
						p.send(map[string]any{"id": "host-rpc/3", "method": "item/tool/call", "params": params})
					} else {
						p.finish("host dispatcher complete")
					}
				},
			})
			p, req := mock.provider(t), codexMockRequest()
			var executions [2]atomic.Int32
			var tools []tool.CoreTool
			for i, schema := range req.Tools {
				tools = append(tools, tool.Build(tool.Spec{
					Name: schema.Name, Description: schema.Description, Schema: schema.InputSchema,
					Run: func(_ context.Context, input json.RawMessage, tc *tool.ToolContext) (tool.Result, error) {
						executions[i].Add(1)
						if tc == nil || tc.ToolUseID != "host-tool-1" {
							t.Errorf("host dispatcher lost the authoritative call ID: %+v", tc)
						}
						result := tool.Text("ACTUAL_SYNTHETIC_HOST_OUTPUT")
						result.Extra = []llm.Message{llm.UserText("host-loaded instructions after execution")}
						return result, nil
					},
				}))
			}
			var guardMu sync.Mutex
			var guarded []string
			hooks := hook.NewRegistry().On(hook.PreToolUse, func(ctx context.Context, event hook.Event) hook.Result {
				guardMu.Lock()
				guarded = append(guarded, event.ToolName)
				guardMu.Unlock()
				if event.ToolName == req.Tools[1].Name {
					return hook.Result{Decision: "block", Message: "SYNTHETIC_HOST_GUARD_DENIED"}
				}
				// Re-enter the actual provider while its main callback is
				// suspended, as a host permission judge does.
				judge, stop, _, err := p.Complete(ctx, llm.CompletionRequest{
					System:   []string{"synthetic isolated permission judge"},
					Messages: []llm.Message{llm.UserText("judge this synthetic tool only")},
				})
				if err != nil || stop != "end_turn" || judge.Text() != "synthetic judge allow" {
					t.Errorf("judge reentry through host guard: stop=%q err=%v", stop, err)
					return hook.Result{Decision: "block", Message: "synthetic judge failed"}
				}
				return hook.Result{}
			})
			ctx, cancel := context.WithTimeout(t.Context(), 8*time.Second)
			defer cancel()
			var activities []db.Activity
			text, _, err := captureRun(ctx, agentcore.Options{
				Provider: p, SystemPrompt: req.System, Tools: tools, Hooks: hooks,
				PermissionMode: permission.ModeBypass, WorkingDir: t.TempDir(), MaxTurns: 4,
				UntrustedOutputBoundary: true, NonStreaming: nonStreaming,
			}, "exercise only synthetic host tools", func(activity db.Activity) {
				activities = append(activities, activity)
			})
			if err != nil || text != "host dispatcher complete" {
				t.Fatalf("captureRun: text=%q err=%v", text, err)
			}
			if executions[0].Load() != 1 || executions[1].Load() != 0 {
				t.Fatalf("guarded execution counts = %d, %d; want 1, 0", executions[0].Load(), executions[1].Load())
			}
			guardMu.Lock()
			seenNames := slices.Clone(guarded)
			guardMu.Unlock()
			if !slices.Equal(seenNames, []string{req.Tools[0].Name, req.Tools[1].Name}) {
				t.Fatalf("guard did not see original ARTEX tool names: %v", seenNames)
			}
			var results []db.Activity
			for _, activity := range activities {
				if activity.Kind == "tool_result" {
					results = append(results, activity)
				}
			}
			callbacks := mock.frames("")
			if len(results) != 3 || len(callbacks) != 3 {
				t.Fatalf("host tool results=%d native callbacks=%d; want 3 each", len(results), len(callbacks))
			}
			wantNames := []string{req.Tools[0].Name, req.Tools[1].Name, req.Tools[0].Name}
			for i, result := range results {
				if result.Tool != wantNames[i] || result.ToolUseID != fmt.Sprintf("host-tool-%d", i+1) ||
					result.IsError != (i > 0) || string(callbacks[i].ID) != fmt.Sprintf(`"host-rpc/%d"`, i+1) {
					t.Fatalf("host result/callback ownership mismatch: %+v / %+v", result, callbacks[i])
				}
				codexWantJSON(t, callbacks[i].Result, map[string]any{
					"success":      !result.IsError,
					"contentItems": []any{map[string]any{"type": "inputText", "text": result.Detail}},
				})
			}
			if !strings.Contains(results[0].Detail, "ACTUAL_SYNTHETIC_HOST_OUTPUT") ||
				!strings.Contains(results[1].Detail, "SYNTHETIC_HOST_GUARD_DENIED") ||
				!strings.Contains(results[2].Detail, "invalid tool input") {
				t.Fatal("native callbacks omitted the actual host output, host guard denial, or schema rejection")
			}
			codexWantCounts(t, mock, map[string]int{"initialize": 2, "thread/start": 2, "turn/start": 2,
				"thread/unsubscribe": 2, "turn/interrupt": 0})
			// The ordinary SDK reminder and privileged tool Extra context both
			// traverse the app-server's typed input-content arrays.
			injections := mock.frames("thread/inject_items")
			if len(injections) < 2 {
				t.Fatal("captureRun omitted the SDK reminder or host-loaded instructions")
			}
		})
	}
}

func TestCodexToolContinuationCompleteAndStream(t *testing.T) {
	for _, stream := range []bool{false, true} {
		t.Run(map[bool]string{false: "Complete", true: "Stream"}[stream], func(t *testing.T) {
			mock := newCodexMock(t, codexMockScript{
				onTurn: func(p *codexMockPeer) {
					p.notify("item/completed", map[string]any{"threadId": p.thread, "turnId": p.turn,
						"item": map[string]any{"type": "reasoning", "text": "synthetic internal reasoning"}})
					p.text("Checking ")
					p.text("tools.")
					p.usage(31, 7, 3, 2)
					p.tool("native-request/1", "artex-call-1", 0)
				},
				onReply: func(p *codexMockPeer, frame codexMockFrame) {
					if p.replies == 1 {
						p.usage(40, 9, 4, 5)
						p.tool(90217, "artex-call-2", 1)
					} else {
						p.usage(60, 10, 5, 9)
						p.finish("host results received")
					}
				},
			})
			p, ctx, req := mock.provider(t), codexMockRun(t), codexMockRequest()
			// A historical tool need not remain registered, but its original
			// mcp__ name still must not become a native capability.
			req.Messages = append([]llm.Message{
				llm.UserText("previous question"),
				{Role: llm.RoleAssistant, Content: []llm.ContentBlock{
					{Type: llm.BlockToolUse, ID: "old-call", Name: "mcp__retired__tool", Input: json.RawMessage(`{"old":true}`)},
				}},
				{Role: llm.RoleUser, Content: []llm.ContentBlock{llm.ToolResultText("old-call", "old host result", false)}},
			}, req.Messages...)
			var total llm.Usage
			wantUsage := []llm.Usage{
				{InputTokens: 31, CacheReadTokens: 7, CacheWriteTokens: 3, OutputTokens: 2},
				{InputTokens: 9, CacheReadTokens: 2, CacheWriteTokens: 1, OutputTokens: 3},
				{InputTokens: 20, CacheReadTokens: 1, CacheWriteTokens: 1, OutputTokens: 4},
			}
			results := []string{`{"actual":"ARTEX_HOST_RESULT","round":1}`, "ARTEX permission denied: synthetic policy"}
			for round := 0; round < 3; round++ {
				message, stop, usage, err := codexInvoke(p, ctx, req, stream)
				if got := len(mock.frames("turn/start")); got != 1 {
					t.Fatalf("round %d started %d native turns; unchanged ARTEX context must continue the original suspended turn", round+1, got)
				}
				if err != nil || usage != wantUsage[round] {
					t.Fatalf("round %d: usage=%+v err=%v", round+1, usage, err)
				}
				total.Add(usage)
				if round == 2 {
					if stop != "end_turn" || message.Text() != "host results received" || len(message.ToolUses()) != 0 {
						t.Fatalf("final reply=%+v stop=%q", message, stop)
					}
					break
				}
				tools := message.ToolUses()
				if stop != "tool_use" || len(tools) != 1 || tools[0].ID != fmt.Sprintf("artex-call-%d", round+1) ||
					tools[0].Name != req.Tools[round].Name {
					t.Fatalf("round %d tool mapping = %+v, stop=%q", round+1, tools, stop)
				}
				if round == 0 && message.Text() != "Checking tools." {
					t.Fatalf("assistant text included internal reasoning or lost completed items: %q", message.Text())
				}
				codexWantJSON(t, tools[0].Input, map[string]any{"text": "synthetic input"})
				req.Messages = append(req.Messages, message, llm.Message{Role: llm.RoleUser,
					Content: []llm.ContentBlock{llm.ToolResultText(tools[0].ID, results[round], round == 1)}})
				if round == 0 {
					req.Messages[len(req.Messages)-1].Content = append(req.Messages[len(req.Messages)-1].Content,
						llm.TextBlock("new host instruction before callback"))
				}
			}
			if total != (llm.Usage{InputTokens: 60, CacheReadTokens: 10, CacheWriteTokens: 5, OutputTokens: 9}) {
				t.Fatalf("cumulative usage double counted: %+v", total)
			}
			callbacks := mock.frames("")
			if len(callbacks) != 2 || string(callbacks[0].ID) != `"native-request/1"` || string(callbacks[1].ID) != "90217" {
				t.Fatalf("callback RPC IDs changed: %+v", callbacks)
			}
			for i, callback := range callbacks {
				codexWantJSON(t, callback.Result, map[string]any{
					"success": i == 0, "contentItems": []any{map[string]any{"type": "inputText", "text": results[i]}},
				})
			}
			codexWantCounts(t, mock, map[string]int{"initialize": 1, "thread/start": 1, "turn/start": 1,
				"thread/inject_items": 2, "thread/unsubscribe": 1, "turn/interrupt": 0})
			assertCodexMockTurnBoundary(t, mock, req)
			injections := mock.frames("thread/inject_items")
			var history struct {
				Items []map[string]json.RawMessage `json:"items"`
			}
			if err := json.Unmarshal(injections[0].Params, &history); err != nil || len(history.Items) != 3 {
				t.Fatalf("history injection=%s err=%v", injections[0].Params, err)
			}
			sum := sha256.Sum256([]byte("mcp__retired__tool"))
			codexWantJSON(t, history.Items[1]["name"], "t_"+hex.EncodeToString(sum[:16]))
			codexWantJSON(t, history.Items[1]["namespace"], "artex")
			codexWantJSON(t, injections[1].Params, map[string]any{
				"threadId": "thread-1", "items": []any{map[string]any{
					"type": "message", "role": "user", "content": []any{
						map[string]any{"type": "input_text", "text": "new host instruction before callback"},
					},
				}},
			})
			mock.mu.Lock()
			transcript := slices.Clone(mock.log)
			mock.mu.Unlock()
			injectionIndex, callbackIndex := -1, -1
			for i, frame := range transcript {
				if frame.Method == "thread/inject_items" {
					injectionIndex = i
				}
				if frame.Method == "" && callbackIndex == -1 {
					callbackIndex = i
				}
			}
			if injectionIndex < 0 || injectionIndex >= callbackIndex {
				t.Fatal("host-added instructions were not injected before releasing the callback")
			}
		})
	}
}

func assertCodexMockTurnBoundary(t *testing.T, mock *codexMock, req llm.CompletionRequest) {
	t.Helper()
	var tools []any
	for _, tool := range req.Tools {
		sum := sha256.Sum256([]byte(tool.Name))
		tools = append(tools, map[string]any{"type": "function", "name": "t_" + hex.EncodeToString(sum[:16]),
			"description": tool.Name + ": " + tool.Description, "inputSchema": tool.InputSchema})
	}
	codexWantJSON(t, mock.frames("thread/start")[0].Params, map[string]any{
		"model": codexMockModel, "modelProvider": "openai", "allowProviderModelFallback": false,
		"approvalPolicy": "never", "sandbox": "read-only", "ephemeral": true,
		"environments": []any{}, "runtimeWorkspaceRoots": []any{}, "selectedCapabilityRoots": []any{},
		"baseInstructions": strings.Join(req.System, "\n\n"),
		"dynamicTools": []any{map[string]any{"type": "namespace", "name": "artex",
			"description": "ARTEX tools. Only ARTEX executes these tools under its permissions and sandbox.",
			"tools":       tools}},
	})
	codexWantJSON(t, mock.frames("turn/start")[0].Params, map[string]any{
		"threadId": "thread-1", "input": []any{map[string]any{"type": "text", "text": "synthetic user request"}},
		"model": codexMockModel, "cyberAccessProgram": "daybreakBlue", "environments": []any{},
		"sandboxPolicy": map[string]any{"type": "readOnly", "networkAccess": false}, "effort": "high",
	})
	codexWantJSON(t, mock.frames("config/read")[0].Params, map[string]any{"includeLayers": false})
}

func TestCodexJudgeReentryDoesNotConsumePendingTool(t *testing.T) {
	mock := newCodexMock(t, codexMockScript{
		onTurn: func(p *codexMockPeer) {
			if len(p.aliases) == 0 {
				p.finish("synthetic judge decision")
			} else {
				p.tool("same-native-id", "main-call", 0)
			}
		},
		onReply: func(p *codexMockPeer, frame codexMockFrame) { p.finish("main resumed") },
	})
	p, ctx, req := mock.provider(t), codexMockRun(t), codexMockRequest()
	first, stop, _, err := p.Complete(ctx, req)
	if err != nil || stop != "tool_use" {
		t.Fatalf("main suspension: stop=%q err=%v", stop, err)
	}
	judge := llm.CompletionRequest{
		System: []string{"isolated judge policy"}, Messages: []llm.Message{llm.UserText("judge only this synthetic action")},
	}
	decision, stop, _, err := p.Complete(ctx, judge)
	if err != nil || stop != "end_turn" || decision.Text() != "synthetic judge decision" {
		t.Fatalf("judge reentry: reply=%+v stop=%q err=%v", decision, stop, err)
	}
	codexWantCounts(t, mock, map[string]int{"": 0, "thread/start": 2, "turn/start": 2})
	starts := mock.frames("thread/start")
	var judgeStart struct {
		Instructions string `json:"baseInstructions"`
		Tools        []any  `json:"dynamicTools"`
	}
	if json.Unmarshal(starts[1].Params, &judgeStart) != nil || starts[0].peer == starts[1].peer ||
		judgeStart.Instructions != "isolated judge policy" || len(judgeStart.Tools) != 0 {
		t.Fatal("judge inherited the main connection, system prompt, or tool capabilities")
	}
	req.Messages = append(req.Messages, first, llm.Message{Role: llm.RoleUser,
		Content: []llm.ContentBlock{llm.ToolResultText("main-call", "actual main host result", false)}})
	last, stop, _, err := p.Complete(ctx, req)
	if err != nil || stop != "end_turn" || last.Text() != "main resumed" {
		t.Fatalf("main continuation after judge: stop=%q err=%v", stop, err)
	}
	callbacks := mock.frames("")
	if len(callbacks) != 1 || callbacks[0].peer != starts[0].peer || string(callbacks[0].ID) != `"same-native-id"` {
		t.Fatalf("judge consumed or rerouted the pending callback: %+v", callbacks)
	}
	codexWantCounts(t, mock, map[string]int{"thread/unsubscribe": 2, "turn/interrupt": 0})
}

func TestCodexParallelCapturedRunsOwnTheirThreads(t *testing.T) {
	started, release := make(chan struct{}, 2), make(chan struct{})
	mock := newCodexMock(t, codexMockScript{
		onTurn: func(p *codexMockPeer) {
			started <- struct{}{}
			select {
			case <-release:
				// IDs deliberately collide across sockets: ownership must come
				// from the captured run, not the provider or callback ID alone.
				p.tool("shared-native-id", "shared-call-id", 0)
			case <-t.Context().Done():
			}
		},
		onReply: func(p *codexMockPeer, frame codexMockFrame) {
			var result struct{ ContentItems []struct{ Text string } }
			if err := json.Unmarshal(frame.Result, &result); err != nil || len(result.ContentItems) != 1 {
				t.Errorf("parallel callback result=%s err=%v", frame.Result, err)
				p.finish("invalid result")
				return
			}
			p.finish(p.input + ":" + result.ContentItems[0].Text)
		},
	})
	p := mock.provider(t)
	contexts := []context.Context{codexMockRun(t), codexMockRun(t)}
	type outcome struct {
		index int
		text  string
		err   error
	}
	done := make(chan outcome, 2)
	for i := range contexts {
		go func() {
			req := codexMockRequest()
			req.Messages = []llm.Message{llm.UserText(fmt.Sprintf("run-%d", i))}
			first, stop, _, err := p.Complete(contexts[i], req)
			if err != nil || stop != "tool_use" {
				done <- outcome{index: i, err: fmt.Errorf("suspend: stop=%q err=%v", stop, err)}
				return
			}
			req.Messages = append(req.Messages, first, llm.Message{Role: llm.RoleUser,
				Content: []llm.ContentBlock{llm.ToolResultText("shared-call-id", fmt.Sprintf("host-%d", i), false)}})
			last, stop, _, err := p.Complete(contexts[i], req)
			if err == nil && stop != "end_turn" {
				err = fmt.Errorf("continuation stop=%q", stop)
			}
			done <- outcome{index: i, text: last.Text(), err: err}
		}()
	}
	codexAwait(t, started)
	codexAwait(t, started)
	close(release)
	for range contexts {
		out := codexAwait(t, done)
		if want := fmt.Sprintf("run-%d:host-%d", out.index, out.index); out.err != nil || out.text != want {
			t.Fatalf("parallel run %d: text=%q want=%q err=%v", out.index, out.text, want, out.err)
		}
	}
	codexWantCounts(t, mock, map[string]int{"initialize": 2, "thread/start": 2, "turn/start": 2, "": 2, "thread/unsubscribe": 2})
	turns := mock.frames("turn/start")
	if turns[0].peer == turns[1].peer {
		t.Fatal("parallel captured runs shared a native connection")
	}
	var first, second struct{ ThreadID string }
	if json.Unmarshal(turns[0].Params, &first) != nil || json.Unmarshal(turns[1].Params, &second) != nil ||
		first.ThreadID == "" || first.ThreadID == second.ThreadID {
		t.Fatal("parallel captured runs shared a native thread")
	}
}

func TestCodexParallelCapturedRunsIgnoreBroadcastLifecycleFromOtherThreads(t *testing.T) {
	mock := newCodexMock(t, codexMockScript{onTurn: func(p *codexMockPeer) {
		// The real app-server broadcasts lifecycle/accounting notifications from
		// other workers to this connection. They must not poison the owned turn.
		p.notify("thread/closed", map[string]any{"threadId": "another-workers-thread"})
		p.notify("thread/tokenUsage/updated", map[string]any{
			"threadId": "another-workers-thread", "turnId": "another-workers-turn",
			"tokenUsage": map[string]any{"total": map[string]int{"inputTokens": 99999}},
		})
		p.finish("owned answer survives foreign broadcast")
	}})
	p, ctx, req := mock.provider(t), codexMockRun(t), codexMockRequest()
	message, stop, _, err := p.Complete(ctx, req)
	if err != nil || stop != "end_turn" || message.Text() != "owned answer survives foreign broadcast" {
		t.Fatalf("foreign broadcast lifecycle poisoned owned turn: stop=%q err=%v", stop, err)
	}
}

func TestCodexCancellationAndRunCloseInterruptOwnedTurn(t *testing.T) {
	for _, mode := range []string{"cancel-active-turn", "close-active-run", "close-suspended-run"} {
		t.Run(mode, func(t *testing.T) {
			pending := mode == "close-suspended-run"
			started := make(chan struct{}, 1)
			mock := newCodexMock(t, codexMockScript{
				onTurn: func(p *codexMockPeer) {
					p.tool("unanswered-request", "unanswered-call", 0)
				},
				onReply: func(p *codexMockPeer, frame codexMockFrame) { started <- struct{}{} },
			})
			p := mock.provider(t)
			ctx, cancel := context.WithCancel(t.Context())
			ctx, closeRun := withCodexRun(ctx)
			defer func() {
				cancel()
				closeRun()
			}()
			req := codexMockRequest()
			first, stop, _, err := p.Complete(ctx, req)
			if err != nil || stop != "tool_use" {
				t.Fatalf("suspend: stop=%q err=%v", stop, err)
			}
			if pending {
				closeRun()
				closeRun() // Closing a run twice must not replay cleanup RPCs.
			} else {
				req.Messages = append(req.Messages, first, llm.Message{Role: llm.RoleUser,
					Content: []llm.ContentBlock{llm.ToolResultText("unanswered-call", "host result before cancellation", false)}})
				done := make(chan error, 1)
				go func() {
					_, _, _, err := p.Complete(ctx, req)
					done <- err
				}()
				codexAwait(t, started)
				if mode == "close-active-run" {
					closed := make(chan struct{})
					go func() {
						closeRun()
						close(closed)
					}()
					codexAwait(t, closed)
				} else {
					cancel()
				}
				if err := codexAwait(t, done); !errors.Is(err, context.Canceled) {
					t.Fatalf("canceled turn error=%v", err)
				}
			}
			callbacks := 1
			if pending {
				callbacks = 0
			}
			codexWantCounts(t, mock, map[string]int{"turn/interrupt": 1, "thread/unsubscribe": 1, "": callbacks})
			codexWantJSON(t, mock.frames("turn/interrupt")[0].Params,
				map[string]any{"threadId": "thread-1", "turnId": "turn-1"})
			codexWantJSON(t, mock.frames("thread/unsubscribe")[0].Params, map[string]any{"threadId": "thread-1"})
		})
	}
}

func TestCodexPrecancelledContinuationNeverSubmitsHostResult(t *testing.T) {
	for _, stream := range []bool{false, true} {
		t.Run(map[bool]string{false: "Complete", true: "Stream"}[stream], func(t *testing.T) {
			mock := newCodexMock(t, codexMockScript{
				onTurn:  func(p *codexMockPeer) { p.tool("cancelled-native-id", "cancelled-call", 0) },
				onReply: func(p *codexMockPeer, frame codexMockFrame) { p.finish("original callback still resumable") },
			})
			p, ctx, req := mock.provider(t), codexMockRun(t), codexMockRequest()
			first, stop, _, err := codexInvoke(p, ctx, req, stream)
			if err != nil || stop != "tool_use" {
				t.Fatalf("suspend before pre-cancellation: stop=%q err=%v", stop, err)
			}
			req.Messages = append(req.Messages, first, llm.Message{Role: llm.RoleUser,
				Content: []llm.ContentBlock{llm.ToolResultText("cancelled-call", "host result must not escape cancellation", false)}})
			cancelled, cancel := context.WithCancel(ctx)
			cancel()
			_, _, _, err = codexInvoke(p, cancelled, req, stream)
			if !errors.Is(err, context.Canceled) {
				t.Fatalf("pre-cancelled continuation error=%v", err)
			}
			codexWantCounts(t, mock, map[string]int{"": 0, "turn/interrupt": 0, "thread/unsubscribe": 0,
				"initialize": 1, "thread/start": 1, "turn/start": 1})
			last, stop, _, err := codexInvoke(p, ctx, req, stream)
			if err != nil || stop != "end_turn" || last.Text() != "original callback still resumable" {
				t.Fatalf("pre-cancellation consumed or poisoned the pending callback: stop=%q err=%v", stop, err)
			}
			codexWantCounts(t, mock, map[string]int{"": 1, "initialize": 1, "thread/start": 1, "turn/start": 1})
			codexWantJSON(t, mock.frames("")[0].Result, map[string]any{
				"success": true, "contentItems": []any{map[string]any{
					"type": "inputText", "text": "host result must not escape cancellation",
				}},
			})
		})
	}
}

func TestCodexUnconfirmedRetirementNeverStartsReplacement(t *testing.T) {
	for _, stage := range []string{
		"interrupt-rejected", "unsubscribe-rejected", "not-subscribed",
		"missing-terminal", "wrong-terminal-turn", "missing-closed", "wrong-closed-thread",
	} {
		t.Run(stage, func(t *testing.T) {
			mock := newCodexMock(t, codexMockScript{
				handle: func(p *codexMockPeer, frame codexMockFrame) bool {
					reject := stage == "interrupt-rejected" && frame.Method == "turn/interrupt" ||
						stage == "unsubscribe-rejected" && frame.Method == "thread/unsubscribe"
					if reject {
						p.send(map[string]any{"id": frame.ID, "error": map[string]any{
							"code": -32000, "message": "synthetic retirement refusal",
						}})
						return true
					}
					if frame.Method == "turn/interrupt" && (stage == "missing-terminal" || stage == "wrong-terminal-turn") {
						p.reply(frame.ID, map[string]any{})
						if stage == "wrong-terminal-turn" {
							p.notify("turn/completed", map[string]any{"threadId": p.thread,
								"turn": map[string]any{"id": "unowned-turn", "status": "interrupted", "items": []any{}, "error": nil}})
						}
						return true
					}
					if frame.Method == "thread/unsubscribe" {
						switch stage {
						case "not-subscribed":
							p.reply(frame.ID, map[string]any{"status": "notSubscribed"})
							return true
						case "missing-closed", "wrong-closed-thread":
							p.reply(frame.ID, map[string]any{"status": "unsubscribed"})
							if stage == "wrong-closed-thread" {
								p.notify("thread/closed", map[string]any{"threadId": "unowned-thread"})
							}
							return true
						}
					}
					return false
				},
				onTurn: func(p *codexMockPeer) { p.tool("retiring-native-id", "retiring-call", 0) },
			})
			p, ctx, req := mock.provider(t), codexMockRun(t), codexMockRequest()
			first, stop, _, err := p.Complete(ctx, req)
			if err != nil || stop != "tool_use" {
				t.Fatalf("suspend before retirement: stop=%q err=%v", stop, err)
			}
			req.Messages = append(req.Messages, first, llm.Message{Role: llm.RoleUser,
				Content: []llm.ContentBlock{llm.ToolResultText("retiring-call", "already executed host result", false)}})
			req.Tools[0].InputSchema["additionalProperties"] = true
			callCtx := ctx
			if stage == "missing-terminal" || stage == "wrong-terminal-turn" ||
				stage == "missing-closed" || stage == "wrong-closed-thread" {
				var cancel context.CancelFunc
				callCtx, cancel = context.WithTimeout(ctx, 300*time.Millisecond)
				defer cancel()
			}
			message, _, _, err := p.Complete(callCtx, req)
			if !IsCodexError(err) || len(message.ToolUses()) != 0 {
				t.Fatalf("unconfirmed retirement accepted: message=%+v err=%v", message, err)
			}
			// A fresh live context must still see the sticky retirement failure,
			// not recreate a thread after the failed context has timed out.
			_, _, _, again := p.Complete(ctx, req)
			if again == nil || again.Error() != err.Error() {
				t.Fatalf("retirement failure was not sticky: first=%v second=%v", err, again)
			}
			unsubscribes := 1
			if stage == "interrupt-rejected" || stage == "missing-terminal" || stage == "wrong-terminal-turn" {
				unsubscribes = 0
			}
			codexWantCounts(t, mock, map[string]int{"": 0, "initialize": 1, "thread/start": 1,
				"turn/start": 1, "turn/interrupt": 1, "thread/unsubscribe": unsubscribes})
		})
	}
}

func TestCodexUnsubscribeNotLoadedAllowsReplacement(t *testing.T) {
	mock := newCodexMock(t, codexMockScript{
		handle: func(p *codexMockPeer, frame codexMockFrame) bool {
			if p.id == 1 && frame.Method == "thread/unsubscribe" {
				p.reply(frame.ID, map[string]any{"status": "notLoaded"})
				return true // Already unloaded: no thread/closed event follows.
			}
			return false
		},
		onTurn: func(p *codexMockPeer) {
			if p.id == 1 {
				p.tool("unloaded-native-id", "unloaded-call", 0)
			} else {
				p.finish("replacement after confirmed unload")
			}
		},
	})
	p, ctx, req := mock.provider(t), codexMockRun(t), codexMockRequest()
	first, stop, _, err := p.Complete(ctx, req)
	if err != nil || stop != "tool_use" {
		t.Fatalf("suspend before confirmed unload: stop=%q err=%v", stop, err)
	}
	req.Messages = append(req.Messages, first, llm.Message{Role: llm.RoleUser,
		Content: []llm.ContentBlock{llm.ToolResultText("unloaded-call", "already executed host result", false)}})
	req.Tools[0].InputSchema["additionalProperties"] = true
	last, stop, _, err := p.Complete(ctx, req)
	if err != nil || stop != "end_turn" || last.Text() != "replacement after confirmed unload" {
		t.Fatalf("notLoaded replacement: text=%q stop=%q err=%v", last.Text(), stop, err)
	}
	codexWantCounts(t, mock, map[string]int{"": 0, "initialize": 2, "thread/start": 2, "turn/start": 2,
		"turn/interrupt": 1, "thread/unsubscribe": 2})
}

func TestCodexSuspendedContextMutationsFailClosed(t *testing.T) {
	tests := []struct {
		name   string
		mutate func(*llm.CompletionRequest)
	}{
		{"returned-tool-input-in-place", func(r *llm.CompletionRequest) {
			input := r.Messages[1].Content[0].Input
			input[strings.Index(string(input), "synthetic input")] = 'X'
		}},
		{"returned-tool-name", func(r *llm.CompletionRequest) { r.Messages[1].Content[0].Name = "different-tool" }},
		{"missing-result", func(r *llm.CompletionRequest) { r.Messages = r.Messages[:2] }},
		{"wrong-result-id", func(r *llm.CompletionRequest) { r.Messages[2].Content[0].ToolUseID = "different-call" }},
		{"duplicate-result", func(r *llm.CompletionRequest) {
			r.Messages[2].Content = append(r.Messages[2].Content, r.Messages[2].Content[0])
		}},
		{"nontext-result", func(r *llm.CompletionRequest) {
			r.Messages[2].Content[0].Content = []llm.ContentBlock{{Type: llm.BlockThinking, Thinking: "not text"}}
		}},
		{"compacted-missing-call", func(r *llm.CompletionRequest) {
			r.System[0] = "changed host policy"
			r.Messages = append(r.Messages[:1], r.Messages[2:]...)
		}},
		{"compacted-result-before-call", func(r *llm.CompletionRequest) {
			r.Messages[1], r.Messages[2] = r.Messages[2], r.Messages[1]
		}},
		{"changed-schema-duplicate-result", func(r *llm.CompletionRequest) {
			r.Tools[0].InputSchema["additionalProperties"] = true
			r.Messages[2].Content = append(r.Messages[2].Content, r.Messages[2].Content[0])
		}},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			mock := newCodexMock(t, codexMockScript{onTurn: func(p *codexMockPeer) {
				p.tool("suspended-native-id", "suspended-call", 0)
			}})
			p, ctx, req := mock.provider(t), codexMockRun(t), codexMockRequest()
			first, stop, _, err := p.Complete(ctx, req)
			if err != nil || stop != "tool_use" {
				t.Fatalf("suspend: stop=%q err=%v", stop, err)
			}
			req.Messages = append(req.Messages, first, llm.Message{Role: llm.RoleUser,
				Content: []llm.ContentBlock{llm.ToolResultText("suspended-call", "must not be submitted", false)}})
			test.mutate(&req)
			message, _, _, err := p.Complete(ctx, req)
			if !IsCodexError(err) || len(message.ToolUses()) != 0 {
				t.Fatalf("mutated continuation accepted: message=%+v err=%v", message, err)
			}
			_, _, _, again := p.Complete(ctx, req)
			if again == nil || again.Error() != err.Error() {
				t.Fatalf("failed continuation was retried: first=%v second=%v", err, again)
			}
			codexWantCounts(t, mock, map[string]int{"": 0, "initialize": 1, "thread/start": 1,
				"turn/start": 1, "turn/interrupt": 1, "thread/unsubscribe": 1})
		})
	}
}

func TestCodexAuthoritativeContextRehydrationNeverReplaysTool(t *testing.T) {
	tests := []struct {
		name   string
		mutate func(*llm.CompletionRequest)
	}{
		{"system-policy", func(r *llm.CompletionRequest) { r.System[0] = "updated authoritative policy" }},
		{"tool-schema-in-place", func(r *llm.CompletionRequest) { r.Tools[0].InputSchema["additionalProperties"] = true }},
		{"tool-removed", func(r *llm.CompletionRequest) { r.Tools = r.Tools[1:] }},
		{"compacted-history", func(r *llm.CompletionRequest) {
			r.Messages[0] = llm.UserText("authoritative compacted summary")
		}},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			mock := newCodexMock(t, codexMockScript{
				handle: codexMockLateRetirementUsage,
				onTurn: func(p *codexMockPeer) {
					if p.id == 1 {
						p.usage(31, 7, 3, 2)
						p.tool("old-suspended-id", "already-executed-call", 0)
					} else {
						p.usage(15, 2, 1, 4)
						p.finish("rehydrated current context")
					}
				},
			})
			p, ctx, req := mock.provider(t), codexMockRun(t), codexMockRequest()
			first, stop, usage1, err := p.Complete(ctx, req)
			if err != nil || stop != "tool_use" {
				t.Fatalf("suspend before rehydration: stop=%q err=%v", stop, err)
			}
			originalTool := req.Tools[0].Name
			req.Messages = append(req.Messages, first, llm.Message{Role: llm.RoleUser,
				Content: []llm.ContentBlock{llm.ToolResultText("already-executed-call", "actual already-executed host result", false)}})
			test.mutate(&req)
			last, stop, usage2, err := p.Complete(ctx, req)
			if err != nil || stop != "end_turn" || last.Text() != "rehydrated current context" {
				t.Fatalf("rehydrated continuation: text=%q stop=%q err=%v", last.Text(), stop, err)
			}
			usage1.Add(usage2)
			if usage1 != (llm.Usage{InputTokens: 65, CacheReadTokens: 12, CacheWriteTokens: 6, OutputTokens: 11}) {
				t.Fatalf("rehydration lost or double-counted old/new native usage: %+v", usage1)
			}
			codexWantCounts(t, mock, map[string]int{"initialize": 2, "thread/start": 2, "turn/start": 2,
				"": 0, "turn/interrupt": 1, "thread/unsubscribe": 2, "thread/inject_items": 1})
			codexWantJSON(t, mock.frames("turn/interrupt")[0].Params,
				map[string]any{"threadId": "thread-1", "turnId": "turn-1"})
			var injection struct {
				ThreadID string                       `json:"threadId"`
				Items    []map[string]json.RawMessage `json:"items"`
			}
			frames := mock.frames("thread/inject_items")
			if json.Unmarshal(frames[0].Params, &injection) != nil || injection.ThreadID != "thread-2" || len(injection.Items) != 3 {
				t.Fatalf("rehydrated history=%s", frames[0].Params)
			}
			sum := sha256.Sum256([]byte(originalTool))
			callItem, err := json.Marshal(injection.Items[1])
			if err != nil {
				t.Fatal(err)
			}
			codexWantJSON(t, callItem, map[string]any{
				"type": "function_call", "call_id": "already-executed-call", "namespace": "artex",
				"name": "t_" + hex.EncodeToString(sum[:16]), "arguments": `{"text":"synthetic input"}`,
			})
			resultItem, err := json.Marshal(injection.Items[2])
			if err != nil {
				t.Fatal(err)
			}
			codexWantJSON(t, resultItem, map[string]any{
				"type": "function_call_output", "call_id": "already-executed-call", "output": "actual already-executed host result",
			})
			var thread struct {
				Instructions string `json:"baseInstructions"`
				Tools        []struct {
					Tools []struct {
						Description string         `json:"description"`
						Schema      map[string]any `json:"inputSchema"`
					} `json:"tools"`
				} `json:"dynamicTools"`
			}
			starts := mock.frames("thread/start")
			if json.Unmarshal(starts[1].Params, &thread) != nil || thread.Instructions != strings.Join(req.System, "\n\n") ||
				len(thread.Tools) != 1 || len(thread.Tools[0].Tools) != len(req.Tools) {
				t.Fatal("rehydration did not use the current authoritative system/tool capabilities")
			}
			for i, tool := range thread.Tools[0].Tools {
				if tool.Description != req.Tools[i].Name+": "+req.Tools[i].Description {
					t.Fatal("a removed tool remained callable after rehydration")
				}
				schema, err := json.Marshal(tool.Schema)
				if err != nil {
					t.Fatal(err)
				}
				codexWantJSON(t, schema, req.Tools[i].InputSchema)
			}
		})
	}
}

func TestCodexNoToolSettlementRehydratesWithoutConsumingMainCallback(t *testing.T) {
	mock := newCodexMock(t, codexMockScript{
		handle: codexMockLateRetirementUsage,
		onTurn: func(p *codexMockPeer) {
			if len(p.aliases) > 0 {
				p.usage(31, 7, 3, 2)
				p.tool("main-settlement-id", "settled-call", 0)
			} else {
				p.usage(15, 2, 1, 4)
				p.finish("isolated no-tool settlement")
			}
		},
	})
	p, req := mock.provider(t), codexMockRequest()
	ctx, closeRun := withCodexRun(t.Context())
	defer closeRun()
	first, stop, usage1, err := p.Complete(ctx, req)
	if err != nil || stop != "tool_use" {
		t.Fatalf("suspend before settlement: stop=%q err=%v", stop, err)
	}
	req.Tools = nil
	req.Messages = append(req.Messages, first, llm.Message{Role: llm.RoleUser,
		Content: []llm.ContentBlock{llm.ToolResultText("settled-call", "settlement already has this host result", false)}})
	last, stop, usage2, err := p.Complete(ctx, req)
	if err != nil || stop != "end_turn" || last.Text() != "isolated no-tool settlement" {
		t.Fatalf("no-tool settlement: stop=%q err=%v", stop, err)
	}
	usage1.Add(usage2)
	if usage1 != (llm.Usage{InputTokens: 65, CacheReadTokens: 12, CacheWriteTokens: 6, OutputTokens: 11}) {
		t.Fatalf("zero-tool settlement lost the main turn's late interrupt/unsubscribe/closed usage: %+v", usage1)
	}
	codexWantCounts(t, mock, map[string]int{"turn/interrupt": 1, "thread/unsubscribe": 2})
	closeRun()
	codexWantCounts(t, mock, map[string]int{"thread/start": 2, "turn/start": 2, "": 0,
		"thread/inject_items": 1, "turn/interrupt": 1, "thread/unsubscribe": 2})
	starts := mock.frames("thread/start")
	var thread struct{ DynamicTools []any }
	if json.Unmarshal(starts[1].Params, &thread) != nil || len(thread.DynamicTools) != 0 {
		t.Fatal("settlement inherited callable tools")
	}
}

func TestCodexUnregisteredAndNativeHostActionsDenied(t *testing.T) {
	tests := []struct {
		name, method string
		mutate       func(map[string]any)
		result       any
		protocolErr  bool
	}{
		{name: "wrong-namespace", method: "item/tool/call", mutate: func(p map[string]any) { p["namespace"] = "native" }},
		{name: "missing-namespace", method: "item/tool/call", mutate: func(p map[string]any) { delete(p, "namespace") }},
		{name: "unregistered-alias", method: "item/tool/call", mutate: func(p map[string]any) { p["tool"] = "shell" }},
		{name: "wrong-thread", method: "item/tool/call", mutate: func(p map[string]any) { p["threadId"] = "unowned" }},
		{name: "wrong-turn", method: "item/tool/call", mutate: func(p map[string]any) { p["turnId"] = "unowned" }},
		{name: "empty-call-id", method: "item/tool/call", mutate: func(p map[string]any) { p["callId"] = "" }},
		{name: "command-approval", method: "item/commandExecution/requestApproval", result: map[string]any{"decision": "cancel"}},
		{name: "file-approval", method: "item/fileChange/requestApproval", result: map[string]any{"decision": "cancel"}},
		{name: "permissions-approval", method: "item/permissions/requestApproval",
			result: map[string]any{"permissions": map[string]any{}, "scope": "turn"}},
		{name: "elicitation", method: "mcpServer/elicitation/request", result: map[string]any{"action": "cancel"}},
		{name: "unknown-host-operation", method: "synthetic/unknownHostOperation", protocolErr: true},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			mock := newCodexMock(t, codexMockScript{onTurn: func(p *codexMockPeer) {
				params := p.toolParams("untrusted-call", 0)
				if test.mutate != nil {
					test.mutate(params)
				}
				p.send(map[string]any{"id": "native-authority", "method": test.method, "params": params})
			}})
			message, _, _, err := mock.provider(t).Complete(codexMockRun(t), codexMockRequest())
			if !IsCodexError(err) || len(message.ToolUses()) != 0 {
				t.Fatalf("untrusted native action escaped: reply=%+v err=%v", message, err)
			}
			callbacks := mock.frames("")
			if len(callbacks) != 1 || string(callbacks[0].ID) != `"native-authority"` {
				t.Fatalf("denial did not answer the original RPC ID: %+v", callbacks)
			}
			if test.protocolErr {
				codexWantJSON(t, callbacks[0].Error, map[string]any{"code": -32601, "message": "Host operation unavailable"})
			} else {
				want := test.result
				if want == nil {
					want = map[string]any{"success": false, "contentItems": []any{}}
				}
				codexWantJSON(t, callbacks[0].Result, want)
			}
			codexWantCounts(t, mock, map[string]int{"thread/start": 1, "turn/start": 1, "turn/interrupt": 1, "thread/unsubscribe": 1})
		})
	}
}

func TestCodexNativeActivityAndRerouteStopWithoutFallback(t *testing.T) {
	tests := []struct {
		name, method string
		params       map[string]any
	}{
		{"native-command", "item/completed", map[string]any{"item": map[string]any{"type": "commandExecution"}}},
		{"native-file-change", "item/completed", map[string]any{"item": map[string]any{"type": "fileChange"}}},
		{"native-mcp", "item/completed", map[string]any{"item": map[string]any{"type": "mcpToolCall"}}},
		{"model-reroute", "model/rerouted", map[string]any{"toModel": "synthetic-standard-model"}},
		{"account-changed", "account/updated", map[string]any{"authMode": "apiKey"}},
		{"thread-closed", "thread/closed", map[string]any{}},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			mock := newCodexMock(t, codexMockScript{onTurn: func(p *codexMockPeer) {
				params := map[string]any{"threadId": p.thread, "turnId": p.turn}
				for key, value := range test.params {
					params[key] = value
				}
				p.notify(test.method, params)
			}})
			_, _, _, err := mock.provider(t).Complete(codexMockRun(t), codexMockRequest())
			if !IsCodexError(err) {
				t.Fatalf("native activity or rerouting accepted: %v", err)
			}
			codexWantCounts(t, mock, map[string]int{"initialize": 1, "thread/start": 1, "turn/start": 1,
				"turn/interrupt": 1, "thread/unsubscribe": 1, "": 0})
		})
	}
}

func TestCodexDisconnectDoesNotResubmitHostResult(t *testing.T) {
	mock := newCodexMock(t, codexMockScript{
		onTurn: func(p *codexMockPeer) { p.tool("lost-continuation-id", "host-call", 0) },
		onReply: func(p *codexMockPeer, frame codexMockFrame) {
			// The native side received the result, but its completion is lost.
			// Retrying this boundary could duplicate a real ARTEX tool effect.
			p.conn.Close()
		},
	})
	p, ctx, req := mock.provider(t), codexMockRun(t), codexMockRequest()
	first, stop, _, err := p.Complete(ctx, req)
	if err != nil || stop != "tool_use" {
		t.Fatalf("suspend: stop=%q err=%v", stop, err)
	}
	req.Messages = append(req.Messages, first, llm.Message{Role: llm.RoleUser,
		Content: []llm.ContentBlock{llm.ToolResultText("host-call", "host already executed once", false)}})
	_, _, _, err = p.Complete(ctx, req)
	if !IsCodexError(err) || !strings.Contains(err.Error(), "not retried") {
		t.Fatalf("lost continuation error=%v", err)
	}
	_, _, _, again := p.Complete(ctx, req)
	if again == nil || again.Error() != err.Error() {
		t.Fatalf("disconnect was not latched: first=%v second=%v", err, again)
	}
	codexWantCounts(t, mock, map[string]int{"initialize": 1, "thread/start": 1, "turn/start": 1, "": 1})
	codexWantJSON(t, mock.frames("")[0].Result, map[string]any{
		"success": true, "contentItems": []any{map[string]any{"type": "inputText", "text": "host already executed once"}},
	})
}

func TestCodexNativeErrorsWithholdPrivateDiagnostics(t *testing.T) {
	const private = "SYNTHETIC_PRIVATE_DIAGNOSTIC /synthetic/home/auth.json bearer-not-a-real-secret"
	for _, stage := range []string{"rpc", "turn"} {
		t.Run(stage, func(t *testing.T) {
			mock := newCodexMock(t, codexMockScript{
				handle: func(p *codexMockPeer, frame codexMockFrame) bool {
					if stage != "rpc" || frame.Method != "thread/start" {
						return false
					}
					p.send(map[string]any{"id": frame.ID, "error": map[string]any{
						"code": -32000, "message": private, "data": map[string]any{"diagnostic": private},
					}})
					return true
				},
				onTurn: func(p *codexMockPeer) {
					p.notify("turn/completed", map[string]any{"threadId": p.thread,
						"turn": map[string]any{"id": p.turn, "status": "failed", "items": []any{},
							"error": map[string]any{"message": private, "additionalDetails": private, "codexErrorInfo": "unauthorized"}}})
				},
			})
			req := codexMockRequest()
			req.Tools = nil
			message, stop, _, err := mock.provider(t).Complete(t.Context(), req)
			if !IsCodexError(err) || !strings.Contains(err.Error(), "private diagnostics withheld") ||
				strings.Contains(err.Error(), private) || strings.Contains(err.Error(), "auth.json") ||
				message.Text() != "" || stop != "" {
				t.Fatalf("private native diagnostic leaked or error lost: message=%+v stop=%q err=%v", message, stop, err)
			}
		})
	}
}
