package agent

import (
	"bufio"
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"iter"
	"net/http"
	"reflect"
	"slices"
	"strings"

	"github.com/Autumn-27/artex/chatgptoauth"
	"github.com/Autumn-27/norma/llm"
)

const (
	chatGPTPlaceholder  = "artex-oauth-placeholder"
	chatGPTNamespace    = "artex"
	chatGPTReasoning    = "chatgpt-reasoning:v1:"
	maxChatGPTBody      = 16 << 20
	maxChatGPTFrame     = 8 << 20
	maxChatGPTError     = 64 << 10
	chatGPTResponsesURL = chatgptoauth.APIBaseURL + "/responses"
)

type chatGPTInvocationKey struct{}

// Each invocation owns its history and SSE validation. There is deliberately no
// credential cache here: the DB-backed TokenSource owns refresh and persistence.
type chatGPTInvocation struct {
	request   llm.CompletionRequest
	pending   []llm.StreamEvent
	completed bool
	err       error
}

type chatGPTProvider struct{ inner llm.Provider }

func (p *chatGPTProvider) Stream(ctx context.Context, req llm.CompletionRequest) iter.Seq2[llm.StreamEvent, error] {
	return func(yield func(llm.StreamEvent, error) bool) {
		call := &chatGPTInvocation{request: req}
		callCtx := context.WithValue(ctx, chatGPTInvocationKey{}, call)
		toolCall := false
		drain := func() bool {
			for _, ev := range call.pending {
				if !yield(ev, nil) {
					return false
				}
			}
			call.pending = nil
			return true
		}
		for ev, err := range p.inner.Stream(callCtx, req) {
			if err != nil {
				if ctx.Err() != nil {
					err = ctx.Err()
				} else if call.err != nil {
					err = call.err
				} else {
					err = errors.New("chatgpt: response stream failed")
				}
				yield(llm.StreamEvent{}, err)
				return
			}
			if !drain() {
				return
			}
			if ev.Type == llm.SEToolUseStart {
				toolCall = true
			}
			if ev.Type == llm.SEMessageDelta && toolCall {
				ev.StopReason = "tool_use"
			}
			if !yield(ev, nil) {
				return
			}
		}
		if ctx.Err() != nil {
			yield(llm.StreamEvent{}, ctx.Err())
			return
		}
		if call.err != nil {
			yield(llm.StreamEvent{}, call.err)
			return
		}
		if !drain() {
			return
		}
		if !call.completed {
			yield(llm.StreamEvent{}, errors.New("chatgpt: stream ended without response.completed"))
		}
	}
}

// SIWC is streaming-only even when the host requests a buffered completion.
// Never pass an SSE body to Norma's JSON-only Complete implementation.
func (p *chatGPTProvider) Complete(ctx context.Context, req llm.CompletionRequest) (llm.Message, string, llm.Usage, error) {
	acc := llm.NewAccumulator()
	for ev, err := range p.Stream(ctx, req) {
		if err != nil {
			return llm.Message{}, "", llm.Usage{}, err
		}
		acc.Add(ev)
	}
	msg := acc.Message()
	stop := acc.StopReason
	if len(msg.ToolUses()) > 0 {
		stop = "tool_use"
	}
	return msg, stop, acc.Usage, nil
}

func validateChatGPTConfig(c Config) error {
	if c.Format != llm.FormatOpenAIResponses {
		return errors.New("chatgpt: OAuth credentials require openai-responses")
	}
	if c.BaseURL != "" && c.BaseURL != chatgptoauth.APIBaseURL {
		return errors.New("chatgpt: OAuth requires the public OpenAI API base URL")
	}
	if strings.TrimSpace(c.Model) == "" {
		return errors.New("chatgpt: select a model from this account's catalog")
	}
	if _, err := chatgptoauth.Decode(c.APIKey); err != nil {
		return err
	}
	if c.ChatGPTTokenSource == nil {
		return errors.New("chatgpt: a persistent token source is required")
	}
	v := reflect.ValueOf(c.ChatGPTTokenSource)
	if !v.Comparable() {
		return errors.New("chatgpt: token source must be comparable")
	}
	switch v.Kind() {
	case reflect.Chan, reflect.Func, reflect.Interface, reflect.Map, reflect.Pointer, reflect.Slice:
		if v.IsNil() {
			return errors.New("chatgpt: token source must not be nil")
		}
	}
	return nil
}

type chatGPTTransport struct {
	base   http.RoundTripper
	source chatgptoauth.TokenSource
}

func (t *chatGPTTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	call, _ := req.Context().Value(chatGPTInvocationKey{}).(*chatGPTInvocation)
	fail := func(err error) (*http.Response, error) {
		if req.Body != nil {
			_ = req.Body.Close()
		}
		if call != nil {
			call.err = err
		}
		return nil, err
	}
	// Check EVERY attempt, including those from retries/affinity. Keep the
	// caller's guarded base transport, but never let it see another destination,
	// a Host override, a downgrade, a query, or a redirect replay.
	if req.Method != http.MethodPost || req.URL == nil || req.URL.String() != chatGPTResponsesURL ||
		(req.Host != "" && req.Host != "api.openai.com") {
		return fail(errors.New("chatgpt: refused noncanonical inference destination"))
	}
	outgoing, err := chatGPTRequest(req, call)
	if err != nil {
		return fail(err)
	}
	token, err := t.source.Token(req.Context())
	if err != nil || !safeBearer(token) {
		_ = outgoing.Body.Close()
		if req.Context().Err() != nil {
			return fail(req.Context().Err())
		}
		return fail(errors.New("chatgpt: could not obtain a valid access token"))
	}
	outgoing.Header.Set("Authorization", "Bearer "+token)
	outgoing.Header.Set("User-Agent", "ARTEX")
	outgoing.Header.Set("Accept", "text/event-stream")
	outgoing.Header.Set("Content-Type", "application/json")
	outgoing.Header.Del("X-Api-Key")
	resp, err := t.base.RoundTrip(outgoing)
	if err != nil {
		if req.Context().Err() != nil {
			return fail(req.Context().Err())
		}
		return fail(errors.New("chatgpt: inference transport failed"))
	}
	if resp == nil || resp.Body == nil {
		return fail(errors.New("chatgpt: invalid inference response"))
	}
	if resp.StatusCode != http.StatusOK {
		data, _ := io.ReadAll(io.LimitReader(resp.Body, maxChatGPTError+1))
		_ = resp.Body.Close()
		safe := responseError(resp.StatusCode, resp.Header.Get("X-Request-Id"), data)
		if call != nil {
			call.err = safe
		}
		// Norma embeds pre-stream bodies into errors and retries status codes.
		// Keep the real status, but never hand it arbitrary diagnostic text.
		data, _ = json.Marshal(map[string]any{"error": map[string]string{
			"code": safe.Code, "param": safe.Param, "message": "ChatGPT request failed",
		}})
		resp.Body = io.NopCloser(bytes.NewReader(data))
		resp.ContentLength = int64(len(data))
		resp.Header = resp.Header.Clone()
		resp.Header.Del("Content-Length")
		return resp, nil
	}
	resp.Body = newChatGPTStream(req.Context(), resp.Body, call, resp.Header.Get("X-Request-Id"))
	resp.ContentLength = -1
	resp.Header = resp.Header.Clone()
	resp.Header.Del("Content-Length")
	return resp, nil
}

func safeBearer(value string) bool {
	if value == "" || len(value) > 64<<10 || value == chatGPTPlaceholder || chatgptoauth.IsCredentials(value) {
		return false
	}
	for _, r := range value {
		if r <= 0x20 || r >= 0x7f {
			return false
		}
	}
	return true
}

func chatGPTRequest(req *http.Request, call *chatGPTInvocation) (*http.Request, error) {
	invalid := errors.New("chatgpt: invalid Responses request")
	var body io.ReadCloser
	var err error
	if req.GetBody != nil {
		body, err = req.GetBody()
	} else {
		body = req.Body
	}
	if err != nil || body == nil {
		return nil, invalid
	}
	data, err := io.ReadAll(io.LimitReader(body, maxChatGPTBody+1))
	_ = body.Close()
	if req.Body != nil {
		_ = req.Body.Close()
	}
	if err != nil || len(data) > maxChatGPTBody {
		return nil, invalid
	}
	var fields map[string]json.RawMessage
	if json.Unmarshal(data, &fields) != nil || fields == nil {
		return nil, invalid
	}
	for _, key := range []string{
		"background", "conversation", "max_output_tokens", "max_tool_calls", "metadata",
		"moderation", "multi_agent", "prompt", "prompt_cache_retention", "safety_identifier",
		"temperature", "top_logprobs", "top_p", "truncation", "user", "previous_response_id",
	} {
		delete(fields, key)
	}
	fields["store"] = json.RawMessage("false")
	fields["stream"] = json.RawMessage("true")
	// Norma v0.4.13 accumulates argument fragments on the most recent call;
	// parallel Responses tool calls would corrupt arguments.
	fields["parallel_tool_calls"] = json.RawMessage("false")
	var input []map[string]json.RawMessage
	if call != nil {
		input, err = chatGPTHistory(call.request.Messages)
		if err != nil {
			return nil, err
		}
	} else if string(fields["input"]) != "null" && len(fields["input"]) != 0 {
		if json.Unmarshal(fields["input"], &input) != nil {
			var text string
			if json.Unmarshal(fields["input"], &text) != nil {
				return nil, invalid
			}
			input = []map[string]json.RawMessage{{"role": rawJSON("user"), "content": rawJSON(text)}}
		}
	}
	if input == nil {
		input = []map[string]json.RawMessage{}
	}
	for _, item := range input {
		if string(item["role"]) == `"system"` {
			item["role"] = rawJSON("developer")
		}
		if string(item["type"]) == `"function_call"` && len(item["namespace"]) == 0 {
			item["namespace"] = rawJSON(chatGPTNamespace)
		}
	}
	var tools []map[string]json.RawMessage
	if len(fields["tools"]) > 0 && json.Unmarshal(fields["tools"], &tools) != nil {
		return nil, invalid
	}
	var functions, custom, hosted []map[string]json.RawMessage
	for _, tool := range tools {
		switch string(tool["type"]) {
		case `"function"`:
			// Keep ARTEX's schemas non-strict; do not let API defaults silently
			// make optional arguments required.
			tool["strict"] = json.RawMessage("false")
			functions = append(functions, tool)
		case `"custom"`:
			custom = append(custom, tool)
		case `"namespace"`, `"web_search"`, `"web_search_preview"`:
			hosted = append(hosted, tool)
		default:
			return nil, errors.New("chatgpt: unsupported tool capability")
		}
	}
	if len(functions) > 0 {
		hosted = append(hosted, map[string]json.RawMessage{
			"type": rawJSON("namespace"), "name": rawJSON(chatGPTNamespace),
			"description": rawJSON("Tools provided by ARTEX."), "tools": rawJSON(functions),
		})
	}
	if len(custom) > 0 {
		// Native namespace schemas hold functions. The documented direct route
		// also accepts custom tools through additional_tools input items.
		input = append([]map[string]json.RawMessage{{
			"type": rawJSON("additional_tools"), "role": rawJSON("developer"), "tools": rawJSON(custom),
		}}, input...)
	}
	if len(hosted) > 0 {
		fields["tools"] = rawJSON(hosted)
	} else {
		delete(fields, "tools")
	}
	fields["input"] = rawJSON(input)
	var include []string
	if len(fields["include"]) > 0 && json.Unmarshal(fields["include"], &include) != nil {
		return nil, invalid
	}
	if !slices.Contains(include, "reasoning.encrypted_content") {
		include = append(include, "reasoning.encrypted_content")
	}
	fields["include"] = rawJSON(include)
	data, err = json.Marshal(fields)
	if err != nil || len(data) > maxChatGPTBody {
		return nil, invalid
	}
	out := req.Clone(req.Context())
	out.Host = ""
	out.GetBody = func() (io.ReadCloser, error) { return io.NopCloser(bytes.NewReader(data)), nil }
	out.Body, _ = out.GetBody()
	out.ContentLength = int64(len(data))
	out.TransferEncoding = nil
	out.Header.Del("Content-Length")
	return out, nil
}

func rawJSON(value any) json.RawMessage {
	data, _ := json.Marshal(value) // All callers pass JSON-safe, local values.
	return data
}

func chatGPTHistory(messages []llm.Message) ([]map[string]json.RawMessage, error) {
	var input []map[string]json.RawMessage
	for _, message := range messages {
		var text strings.Builder
		flush := func() {
			if text.Len() > 0 {
				role := string(message.Role)
				if role == "system" {
					role = "developer"
				}
				input = append(input, map[string]json.RawMessage{
					"type": rawJSON("message"), "role": rawJSON(role), "content": rawJSON(text.String()),
				})
				text.Reset()
			}
		}
		for _, block := range message.Content {
			switch block.Type {
			case llm.BlockText:
				text.WriteString(block.Text)
			case llm.BlockThinking:
				if !strings.HasPrefix(block.Signature, chatGPTReasoning) {
					return nil, errors.New("chatgpt: unsupported reasoning block in message history")
				}
				flush()
				if len(block.Signature) > maxChatGPTFrame*2 {
					return nil, errors.New("chatgpt: encrypted reasoning exceeded size limit")
				}
				data, err := base64.RawURLEncoding.DecodeString(strings.TrimPrefix(block.Signature, chatGPTReasoning))
				item, valid := reasoningItem(data)
				if err != nil || !valid {
					return nil, errors.New("chatgpt: invalid encrypted reasoning history")
				}
				input = append(input, item)
			case llm.BlockToolUse:
				flush()
				args := block.Input
				if len(bytes.TrimSpace(args)) == 0 {
					args = []byte("{}")
				}
				if !json.Valid(args) {
					return nil, errors.New("chatgpt: invalid tool arguments in history")
				}
				input = append(input, map[string]json.RawMessage{
					"type": rawJSON("function_call"), "call_id": rawJSON(block.ID),
					"name": rawJSON(block.Name), "arguments": rawJSON(string(args)),
					"namespace": rawJSON(chatGPTNamespace),
				})
			case llm.BlockToolResult:
				flush()
				output, err := chatGPTToolText(block.Content)
				if err != nil {
					return nil, err
				}
				input = append(input, map[string]json.RawMessage{
					"type": rawJSON("function_call_output"), "call_id": rawJSON(block.ToolUseID),
					"output": rawJSON(output),
				})
			default:
				return nil, errors.New("chatgpt: unsupported content block in message history")
			}
		}
		flush()
	}
	return input, nil
}

func chatGPTToolText(blocks []llm.ContentBlock) (string, error) {
	var text []string
	for _, block := range blocks {
		if block.Type != llm.BlockText {
			return "", errors.New("chatgpt: unsupported content block in tool result")
		}
		text = append(text, block.Text)
	}
	return strings.Join(text, "\n"), nil
}

func reasoningItem(data []byte) (map[string]json.RawMessage, bool) {
	var item map[string]json.RawMessage
	if len(data) > maxChatGPTFrame || json.Unmarshal(data, &item) != nil || string(item["type"]) != `"reasoning"` {
		return nil, false
	}
	var encrypted string
	if json.Unmarshal(item["encrypted_content"], &encrypted) != nil || encrypted == "" {
		return nil, false
	}
	result := map[string]json.RawMessage{
		"type": rawJSON("reasoning"), "encrypted_content": rawJSON(encrypted), "summary": rawJSON([]any{}),
	}
	if id := item["id"]; len(id) > 0 {
		result["id"] = id
	}
	if summary := item["summary"]; len(summary) > 0 {
		result["summary"] = summary
	}
	return result, true
}

// ChatGPTResponseError retains actionable status/code/param/request ID without
// copying server diagnostic text (which can echo prompt or credential material).
type ChatGPTResponseError struct {
	StatusCode int
	Code       string
	Param      string
	RequestID  string
	Event      string
}

func (e *ChatGPTResponseError) Error() string {
	message := "chatgpt: response failed"
	if e.StatusCode != 0 {
		message = fmt.Sprintf("chatgpt: status %d", e.StatusCode)
	}
	if e.Event != "" {
		message += ": " + e.Event
	}
	if e.Code != "" {
		message += ": " + e.Code
	}
	if e.Param != "" {
		message += " (param=" + e.Param + ")"
	}
	if e.RequestID != "" {
		message += " (request_id=" + e.RequestID + ")"
	}
	return message
}

func responseError(status int, requestID string, data []byte) *ChatGPTResponseError {
	var body struct {
		Code  string `json:"code"`
		Param string `json:"param"`
		Error *struct {
			Code  string `json:"code"`
			Param string `json:"param"`
		} `json:"error"`
		Response *struct {
			Error *struct {
				Code  string `json:"code"`
				Param string `json:"param"`
			} `json:"error"`
		} `json:"response"`
	}
	_ = json.Unmarshal(data, &body)
	code, param := body.Code, body.Param
	if body.Error != nil {
		code, param = body.Error.Code, body.Error.Param
	}
	if body.Response != nil && body.Response.Error != nil {
		code, param = body.Response.Error.Code, body.Response.Error.Param
	}
	switch code {
	case "subscription_sharing_user_not_eligible", "subscription_sharing_usage_limit_exceeded",
		"subscription_sharing_workplace_individual_usage_limit_exceeded", "subscription_sharing_usage_unavailable",
		"subscription_sharing_unsupported_capability", "subscription_sharing_route_not_supported",
		"subscription_sharing_invalid_user", "subscription_sharing_user_unavailable",
		"chatpass_v2_scope_not_authorized", "chatpass_v2_invalid_authorization_context",
		"invalid_api_key", "invalid_request_error", "rate_limit_exceeded", "server_error":
	default:
		code = ""
	}
	if !safeDiagnostic(param, false) {
		param = ""
	}
	if !safeDiagnostic(requestID, true) {
		requestID = ""
	}
	return &ChatGPTResponseError{StatusCode: status, Code: code, Param: param, RequestID: requestID}
}

func safeDiagnostic(value string, requestID bool) bool {
	if value == "" || len(value) > 128 {
		return false
	}
	if requestID {
		if !strings.HasPrefix(value, "req_") {
			return false
		}
	} else {
		parts := strings.FieldsFunc(value, func(r rune) bool { return r == '.' || r == '[' })
		if len(parts) == 0 || !slices.Contains([]string{"model", "input", "tools", "tool_choice", "reasoning", "service_tier", "store", "stream"}, parts[0]) {
			return false
		}
	}
	for _, r := range value {
		if (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') ||
			r == '_' || r == '-' || (!requestID && (r == '.' || r == '[' || r == ']')) {
			continue
		}
		return false
	}
	return true
}

type chatGPTStream struct {
	ctx       context.Context
	body      io.ReadCloser
	scan      *bufio.Scanner
	call      *chatGPTInvocation
	requestID string
	buffer    []byte
	completed bool
	err       error
	tool      *chatGPTStreamTool
	before    string
	after     string
}

type chatGPTStreamTool struct {
	itemID, callID, name string
	arguments            strings.Builder
}

func newChatGPTStream(ctx context.Context, body io.ReadCloser, call *chatGPTInvocation, requestID string) *chatGPTStream {
	scan := bufio.NewScanner(body)
	scan.Buffer(make([]byte, 4096), maxChatGPTFrame)
	return &chatGPTStream{ctx: ctx, body: body, scan: scan, call: call, requestID: requestID}
}

func (s *chatGPTStream) Close() error { return s.body.Close() }

func (s *chatGPTStream) Read(p []byte) (int, error) {
	if len(p) == 0 {
		return 0, nil
	}
	if len(s.buffer) > 0 {
		n := copy(p, s.buffer)
		s.buffer = s.buffer[n:]
		return n, nil
	}
	if s.err != nil {
		return 0, s.err
	}
	if s.completed {
		return 0, io.EOF
	}
	kind, data, err := s.next()
	if err == nil {
		s.before, s.after = "", ""
		err = s.inspect(kind, data)
	}
	if err != nil {
		if s.ctx.Err() != nil {
			err = s.ctx.Err()
		}
		s.err = err
		if s.call != nil {
			s.call.err = err
		}
		return 0, err
	}
	// One frame per read prevents lookahead from attaching encrypted reasoning
	// to an earlier neutral event buffered inside Norma's SSE scanner.
	s.buffer = []byte(s.before + responseWireEvent(kind, data) + s.after)
	n := copy(p, s.buffer)
	s.buffer = s.buffer[n:]
	return n, nil
}

func (s *chatGPTStream) next() (string, []byte, error) {
	var event string
	var data strings.Builder
	for s.scan.Scan() {
		line := s.scan.Text()
		if line == "" {
			if data.Len() > 0 {
				var payload struct {
					Type string `json:"type"`
				}
				raw := []byte(strings.TrimSuffix(data.String(), "\n"))
				if json.Unmarshal(raw, &payload) != nil || payload.Type == "" || (event != "" && event != payload.Type) {
					return "", nil, errors.New("chatgpt: invalid response event")
				}
				return payload.Type, raw, nil
			}
			event = ""
			continue
		}
		switch {
		case strings.HasPrefix(line, "event:"):
			event = strings.TrimSpace(strings.TrimPrefix(line, "event:"))
		case strings.HasPrefix(line, "data:"):
			data.WriteString(strings.TrimPrefix(strings.TrimPrefix(line, "data:"), " "))
			data.WriteByte('\n')
		}
		if data.Len() > maxChatGPTFrame {
			return "", nil, errors.New("chatgpt: response event exceeded size limit")
		}
	}
	if s.ctx.Err() != nil {
		return "", nil, s.ctx.Err()
	}
	if s.scan.Err() != nil {
		return "", nil, errors.New("chatgpt: interrupted response stream")
	}
	return "", nil, errors.New("chatgpt: stream ended without response.completed")
}

func (s *chatGPTStream) inspect(kind string, data []byte) error {
	if err := s.toolFrame(kind, data); err != nil {
		return err
	}
	switch kind {
	case "response.failed", "response.incomplete", "error":
		err := responseError(http.StatusOK, s.requestID, data)
		err.Event = kind
		return err
	case "response.completed":
		var frame struct {
			Response *struct {
				Status string          `json:"status"`
				Error  json.RawMessage `json:"error"`
			} `json:"response"`
		}
		if json.Unmarshal(data, &frame) != nil || frame.Response == nil ||
			frame.Response.Status != "completed" ||
			(len(frame.Response.Error) > 0 && string(frame.Response.Error) != "null") {
			return errors.New("chatgpt: invalid completion event")
		}
		s.completed = true
		if s.call != nil {
			s.call.completed = true
		}
	case "response.output_item.done":
		var frame struct {
			Item json.RawMessage `json:"item"`
		}
		if json.Unmarshal(data, &frame) != nil {
			return errors.New("chatgpt: invalid output item")
		}
		if item, ok := reasoningItem(frame.Item); ok && s.call != nil {
			sig := chatGPTReasoning + base64.RawURLEncoding.EncodeToString(rawJSON(item))
			s.call.pending = append(s.call.pending,
				llm.StreamEvent{Type: llm.SEThinkingSignature, Text: sig},
				// Empty text creates a block boundary in Norma's accumulator
				// without adding visible content. Adjacent reasoning items must
				// not overwrite each other's encrypted signatures.
				llm.StreamEvent{Type: llm.SETextDelta},
			)
		}
	}
	return nil
}

func responseWireEvent(kind string, data []byte) string {
	return "event: " + kind + "\ndata: " + string(data) + "\n\n"
}

// Norma ignores initial/final tool arguments and only consumes deltas. Reconcile
// those documented final values before handing them to the SDK; never let its
// malformed-JSON fallback silently turn a damaged tool call into {}.
func (s *chatGPTStream) toolFrame(kind string, data []byte) error {
	type toolItem struct {
		Type      string `json:"type"`
		ID        string `json:"id"`
		CallID    string `json:"call_id"`
		Name      string `json:"name"`
		Namespace string `json:"namespace"`
		Arguments string `json:"arguments"`
	}
	var frame struct {
		Item      toolItem `json:"item"`
		ItemID    string   `json:"item_id"`
		Delta     string   `json:"delta"`
		Arguments string   `json:"arguments"`
		Response  struct {
			Output []toolItem `json:"output"`
		} `json:"response"`
	}
	invalid := errors.New("chatgpt: invalid or interleaved tool-call stream")
	if json.Unmarshal(data, &frame) != nil {
		return invalid
	}
	deltaFrame := func(delta string) string {
		return responseWireEvent("response.function_call_arguments.delta", rawJSON(map[string]string{
			"type": "response.function_call_arguments.delta", "delta": delta,
		}))
	}
	appendArgs := func(delta string) error {
		if s.tool == nil || s.tool.arguments.Len()+len(delta) > maxChatGPTBody {
			return invalid
		}
		s.tool.arguments.WriteString(delta)
		return nil
	}
	reconcile := func(item toolItem) error {
		if item.CallID == "" || item.Name == "" || (item.Namespace != "" && item.Namespace != chatGPTNamespace) {
			return invalid
		}
		if s.tool == nil {
			s.tool = &chatGPTStreamTool{itemID: item.ID, callID: item.CallID, name: item.Name}
			s.before += responseWireEvent("response.output_item.added", rawJSON(map[string]any{
				"type": "response.output_item.added", "item": item,
			}))
		}
		if s.tool.callID != item.CallID || s.tool.name != item.Name {
			return invalid
		}
		existing := s.tool.arguments.String()
		if item.Arguments != "" {
			if !strings.HasPrefix(item.Arguments, existing) {
				return invalid
			}
			if rest := strings.TrimPrefix(item.Arguments, existing); rest != "" {
				if err := appendArgs(rest); err != nil {
					return err
				}
				s.before += deltaFrame(rest)
			}
		}
		return nil
	}
	switch kind {
	case "response.output_item.added":
		if frame.Item.Type != "function_call" {
			if frame.Item.Type == "custom_tool_call" {
				return errors.New("chatgpt: unsupported custom tool-call response")
			}
			return nil
		}
		item := frame.Item
		if s.tool != nil || item.CallID == "" || item.Name == "" ||
			(item.Namespace != "" && item.Namespace != chatGPTNamespace) {
			return invalid
		}
		s.tool = &chatGPTStreamTool{itemID: item.ID, callID: item.CallID, name: item.Name}
		if item.Arguments != "" {
			if err := appendArgs(item.Arguments); err != nil {
				return err
			}
			s.after = deltaFrame(item.Arguments)
		}
	case "response.function_call_arguments.delta", "response.function_call_arguments.done":
		if s.tool == nil || (frame.ItemID != "" && s.tool.itemID != "" && frame.ItemID != s.tool.itemID) {
			return invalid
		}
		if kind == "response.function_call_arguments.delta" {
			return appendArgs(frame.Delta)
		}
		return reconcile(toolItem{CallID: s.tool.callID, Name: s.tool.name, Arguments: frame.Arguments})
	case "response.output_item.done":
		if frame.Item.Type == "function_call" {
			return reconcile(frame.Item)
		}
	case "response.completed":
		for _, item := range frame.Response.Output {
			if item.Type == "function_call" {
				if err := reconcile(item); err != nil {
					return err
				}
			}
		}
		if s.tool != nil && !json.Valid([]byte(s.tool.arguments.String())) {
			return errors.New("chatgpt: incomplete tool arguments")
		}
	}
	return nil
}
