package agent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/Autumn-27/artex/codexlocal"
	"github.com/gorilla/websocket"
)

const maxCodexFrame = 4 << 20

// CodexError is deliberately non-retryable: a continuation may already have
// supplied a tool result. Neither upstream diagnostic bodies nor capabilities
// are included in errors, logs, or model-visible text.
type CodexError struct{ Reason string }

func (e *CodexError) Error() string { return "Codex: " + e.Reason }

func codexError(reason string) error { return &CodexError{Reason: reason} }

type codexFrame struct {
	ID     json.RawMessage `json:"id"`
	Method string          `json:"method"`
	Params json.RawMessage `json:"params"`
	Result json.RawMessage `json:"result"`
	Error  *struct {
		Code int `json:"code"`
	} `json:"error"`
}

type codexRPC struct {
	conn    *websocket.Conn
	writeMu sync.Mutex
	mu      sync.Mutex
	nextID  int
	pending map[string]chan codexFrame
	events  chan codexFrame
	done    chan struct{}
	once    sync.Once
	thread  string
	turn    string
}

func dialCodex(ctx context.Context, connection codexlocal.Connection) (*codexRPC, error) {
	dialer := websocket.Dialer{HandshakeTimeout: 10 * time.Second}
	conn, response, err := dialer.DialContext(ctx, connection.Endpoint, http.Header{
		"Authorization": {"Bearer " + connection.Token},
	})
	if response != nil && response.Body != nil {
		response.Body.Close()
	}
	if err != nil {
		return nil, codexError("could not connect to the local app-server; check that the companion is running and its connection token matches")
	}
	conn.SetReadLimit(maxCodexFrame)
	rpc := &codexRPC{
		conn: conn, pending: make(map[string]chan codexFrame),
		events: make(chan codexFrame, 128), done: make(chan struct{}),
	}
	go rpc.read()
	return rpc, nil
}

func (r *codexRPC) close() {
	r.once.Do(func() {
		close(r.done)
		r.conn.Close()
	})
}

func (r *codexRPC) write(value any) error {
	return r.writeContext(context.Background(), value)
}

func (r *codexRPC) writeContext(ctx context.Context, value any) error {
	raw, err := json.Marshal(value)
	if err != nil || len(raw) > maxCodexFrame {
		return codexError("request exceeds the supported protocol limit")
	}
	r.writeMu.Lock()
	defer r.writeMu.Unlock()
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := r.conn.SetWriteDeadline(time.Now().Add(5 * time.Second)); err != nil {
		return codexError("local connection closed")
	}
	if err := r.conn.WriteMessage(websocket.TextMessage, raw); err != nil {
		return codexError("local connection interrupted; continuation was not retried")
	}
	return nil
}

func (r *codexRPC) read() {
	defer r.close()
	for {
		kind, data, err := r.conn.ReadMessage()
		if err != nil || kind != websocket.TextMessage {
			return
		}
		var frame codexFrame
		if json.Unmarshal(data, &frame) != nil {
			return
		}
		if frame.Method == "" {
			r.mu.Lock()
			reply := r.pending[string(frame.ID)]
			r.mu.Unlock()
			if reply != nil {
				select {
				case reply <- frame:
				default:
					return
				}
			}
			continue
		}
		// Completed items are authoritative. Token deltas are not buffered, and
		// no internal raw Responses events are requested.
		switch frame.Method {
		case "item/completed", "turn/completed", "thread/tokenUsage/updated",
			"model/rerouted", "error", "thread/closed", "account/updated":
		default:
			if len(frame.ID) == 0 {
				continue
			}
		}
		select {
		case r.events <- frame:
		case <-r.done:
			return
		default:
			// Stop the owning turn before closing an overflowing connection.
			r.mu.Lock()
			thread, turn := r.thread, r.turn
			r.mu.Unlock()
			if thread != "" && turn != "" {
				_ = r.write(map[string]any{"method": "turn/interrupt", "id": -1,
					"params": map[string]any{"threadId": thread, "turnId": turn}})
			}
			return
		}
	}
}

func (r *codexRPC) call(ctx context.Context, method string, params any, result any) error {
	r.mu.Lock()
	r.nextID++
	id := r.nextID
	reply := make(chan codexFrame, 1)
	key := strconv.Itoa(id)
	r.pending[key] = reply
	r.mu.Unlock()
	defer func() {
		r.mu.Lock()
		delete(r.pending, key)
		r.mu.Unlock()
	}()
	if err := r.writeContext(ctx, map[string]any{"id": id, "method": method, "params": params}); err != nil {
		return err
	}
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-r.done:
		return codexError("local connection interrupted; continuation was not retried")
	case frame := <-reply:
		if frame.Error != nil {
			return codexError(fmt.Sprintf("%s was rejected (protocol %d); private diagnostics withheld", method, frame.Error.Code))
		}
		if len(frame.Result) == 0 || json.Unmarshal(frame.Result, result) != nil {
			return codexError("invalid app-server response")
		}
		return nil
	}
}

func (r *codexRPC) deny(frame codexFrame) {
	var result any
	switch frame.Method {
	case "item/commandExecution/requestApproval", "item/fileChange/requestApproval":
		result = map[string]string{"decision": "cancel"}
	case "item/permissions/requestApproval":
		result = map[string]any{"permissions": map[string]any{}, "scope": "turn"}
	case "mcpServer/elicitation/request":
		result = map[string]string{"action": "cancel"}
	case "item/tool/call":
		result = map[string]any{"success": false, "contentItems": []any{}}
	default:
		_ = r.write(map[string]any{"id": frame.ID, "error": map[string]any{
			"code": -32601, "message": "Host operation unavailable",
		}})
		return
	}
	_ = r.write(map[string]any{"id": frame.ID, "result": result})
}

func (r *codexRPC) initialize(ctx context.Context) error {
	var initialized struct {
		UserAgent string `json:"userAgent"`
	}
	if err := r.call(ctx, "initialize", map[string]any{
		"clientInfo":   map[string]string{"name": "artex", "version": "0.1.0"},
		"capabilities": map[string]bool{"experimentalApi": true, "explicitGatewayOauth": true},
	}, &initialized); err != nil {
		return err
	}
	if !strings.Contains(initialized.UserAgent, "/"+codexlocal.Version+" ") {
		return codexError("unsupported app-server version; use the documented Codex " + codexlocal.Version + " companion")
	}
	return r.writeContext(ctx, map[string]any{"method": "initialized", "params": map[string]any{}})
}

func (r *codexRPC) checkAccount(ctx context.Context) error {
	var gateway struct {
		Required bool `json:"required"`
	}
	if err := r.call(ctx, "account/gatewayOAuth/read", map[string]any{"modelProvider": "openai"}, &gateway); err != nil {
		return err
	}
	if gateway.Required {
		return codexError("gateway sign-in is not supported; use the official ChatGPT provider")
	}
	var account struct {
		Account *struct {
			Type string `json:"type"`
		} `json:"account"`
	}
	if err := r.call(ctx, "account/read", map[string]any{"refreshToken": false}, &account); err != nil {
		return err
	}
	if account.Account == nil || account.Account.Type != "chatgpt" {
		return codexError("sign in to the dedicated Codex home with the approved ChatGPT account; API-key fallback is disabled")
	}
	return nil
}

func (r *codexRPC) models(ctx context.Context) ([]string, error) {
	var models []string
	cursor := ""
	seen := map[string]bool{}
	for page := 0; page < 8; page++ {
		params := map[string]any{"modelProvider": "openai", "includeHidden": false, "limit": 100}
		if cursor != "" {
			params["cursor"] = cursor
		}
		var catalog struct {
			Data []struct {
				Model  string `json:"model"`
				Hidden bool   `json:"hidden"`
				Access *struct {
					Cyber []string `json:"cyber"`
				} `json:"availableAccessPrograms"`
			} `json:"data"`
			Next *string `json:"nextCursor"`
		}
		if err := r.call(ctx, "model/list", params, &catalog); err != nil {
			return nil, err
		}
		if catalog.Data == nil {
			return nil, codexError("model catalog did not advertise access programs")
		}
		for _, model := range catalog.Data {
			if model.Hidden || model.Access == nil {
				continue
			}
			for _, program := range model.Access.Cyber {
				if program == codexlocal.Blue {
					models = append(models, model.Model)
					break
				}
			}
			if len(models) > 256 {
				return nil, codexError("model catalog exceeds the supported limit")
			}
		}
		if catalog.Next == nil || *catalog.Next == "" {
			return models, nil
		}
		cursor = *catalog.Next
		if len(cursor) > 4096 || seen[cursor] {
			return nil, codexError("invalid model catalog pagination")
		}
		seen[cursor] = true
	}
	return nil, codexError("model catalog exceeds the supported limit")
}

func IsCodexError(err error) bool {
	var typed *CodexError
	return errors.As(err, &typed)
}
