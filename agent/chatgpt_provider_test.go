package agent

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/Autumn-27/artex/chatgptoauth"
	"github.com/Autumn-27/norma/llm"
)

// All credentials and encrypted-content strings here are synthetic fixtures.
type chatGPTMockSource struct {
	calls atomic.Int64
	value string
	err   error
}

func (s *chatGPTMockSource) Token(context.Context) (string, error) {
	s.calls.Add(1)
	return s.value, s.err
}

type chatGPTComparableSource struct {
	source *chatGPTMockSource
	rowID  int64
}

func (s chatGPTComparableSource) Token(ctx context.Context) (string, error) {
	return s.source.Token(ctx)
}

type chatGPTUncomparableSource []string

func (s chatGPTUncomparableSource) Token(context.Context) (string, error) { return "", nil }

type chatGPTMockTransport struct {
	handle func(*http.Request) (*http.Response, error)
}

func (t *chatGPTMockTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	return t.handle(req)
}

func chatGPTEnvelope(t *testing.T) string {
	t.Helper()
	value, err := chatgptoauth.Encode(chatgptoauth.Credentials{
		ClientID: "oaiapp_synthetic", HostID: "synthetic-host", Issuer: chatgptoauth.Issuer,
		Subject: "synthetic-subject", AccessToken: "synthetic-stale-access",
		RefreshToken: "synthetic-refresh-never-send", Scope: "openid chatgpt.tokens.use.direct",
		ExpiresAt: 1800000000,
	})
	if err != nil {
		t.Fatal(err)
	}
	return value
}

func chatGPTEvent(kind string, payload map[string]any) string {
	if payload == nil {
		payload = map[string]any{}
	}
	payload["type"] = kind
	data, _ := json.Marshal(payload)
	return "event: " + kind + "\ndata: " + string(data) + "\n\n"
}

func chatGPTCompleted() string {
	return chatGPTEvent("response.completed", map[string]any{"response": map[string]any{
		"status": "completed", "usage": map[string]any{
			"input_tokens": 17, "output_tokens": 4,
			"input_tokens_details": map[string]int{"cached_tokens": 3},
		},
	}})
}

func chatGPTResponse(body string) *http.Response {
	return &http.Response{
		StatusCode: 200, Header: http.Header{"Content-Type": {"text/event-stream"}},
		Body: io.NopCloser(strings.NewReader(body)), ContentLength: int64(len(body)),
	}
}

func chatGPTConfig(t *testing.T, source chatgptoauth.TokenSource, handle func(*http.Request) (*http.Response, error)) Config {
	t.Helper()
	return Config{
		Format: llm.FormatOpenAIResponses, APIKey: chatGPTEnvelope(t),
		Model: "synthetic-account-model", ChatGPTTokenSource: source,
		HTTPTransport: &chatGPTMockTransport{handle: handle},
	}
}

func chatGPTReadRequest(t *testing.T, r *http.Request) map[string]json.RawMessage {
	t.Helper()
	body, err := io.ReadAll(r.Body)
	if err != nil {
		t.Fatal(err)
	}
	if int64(len(body)) != r.ContentLength || r.Header.Get("Content-Length") != "" {
		t.Fatal("body rewrite left ContentLength inconsistent")
	}
	replay, err := r.GetBody()
	if err != nil {
		t.Fatal(err)
	}
	defer replay.Close()
	replayed, err := io.ReadAll(replay)
	if err != nil || !bytes.Equal(body, replayed) {
		t.Fatal("body rewrite left GetBody inconsistent")
	}
	if strings.Contains(string(body), "synthetic-refresh-never-send") ||
		strings.Contains(string(body), chatgptoauth.Prefix) || strings.Contains(string(body), chatGPTPlaceholder) {
		t.Fatal("SDK placeholder/envelope/refresh token leaked into the request")
	}
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(body, &fields); err != nil {
		t.Fatal(err)
	}
	return fields
}

func TestChatGPTCompleteAlwaysStreamsWithFreshBearer(t *testing.T) {
	t.Setenv("OPENAI_BASE_URL", "https://example.invalid/never-use-this")
	t.Setenv("OPENAI_API_KEY", "sk-synthetic-environment-key-never-send")
	source := &chatGPTMockSource{value: "synthetic-current-access"}
	c := chatGPTConfig(t, chatGPTComparableSource{source, 42}, func(r *http.Request) (*http.Response, error) {
		if r.URL.String() != chatGPTResponsesURL || r.Host != "" ||
			r.Header.Get("Authorization") != "Bearer synthetic-current-access" ||
			r.Header.Get("User-Agent") != "ARTEX" || r.Header.Get("Accept") != "text/event-stream" {
			t.Fatal("inference headers/destination do not implement direct ARTEX OAuth")
		}
		if strings.Contains(fmt.Sprint(r.Header), chatGPTPlaceholder) ||
			strings.Contains(fmt.Sprint(r.Header), chatgptoauth.Prefix) {
			t.Fatal("SDK credential reached outbound headers")
		}
		fields := chatGPTReadRequest(t, r)
		if string(fields["store"]) != "false" || string(fields["stream"]) != "true" ||
			string(fields["parallel_tool_calls"]) != "false" || len(fields["temperature"]) != 0 ||
			len(fields["max_output_tokens"]) != 0 || !bytes.HasPrefix(fields["input"], []byte("[")) {
			t.Fatal("subscription request restrictions were not enforced")
		}
		if string(fields["instructions"]) != `"ARTEX system guidance"` ||
			!bytes.Contains(fields["input"], []byte(`"role":"developer"`)) ||
			!bytes.Contains(fields["include"], []byte(`"reasoning.encrypted_content"`)) {
			t.Fatal("system guidance or stateless reasoning configuration was lost")
		}
		return chatGPTResponse(chatGPTEvent("response.output_text.delta", map[string]any{"delta": "OK"}) + chatGPTCompleted()), nil
	})
	c.Stream = false
	c.UserAgent = "not-ARTEX"
	if c != c { // Comparable value source, matching the main session's DB adapter.
		t.Fatal("Config is no longer comparable")
	}
	provider, err := c.NewProvider()
	if err != nil {
		t.Fatal(err)
	}
	temp := 0.7
	for range 2 {
		msg, stop, usage, err := provider.Complete(context.Background(), llm.CompletionRequest{
			System: []string{"ARTEX system guidance"}, MaxTokens: 2000, Temperature: &temp,
			Messages: []llm.Message{
				{Role: llm.Role("system"), Content: []llm.ContentBlock{llm.TextBlock("dynamic guidance")}},
				llm.UserText("ping"),
			},
		})
		if err != nil || msg.Text() != "OK" || stop != "end_turn" ||
			usage.InputTokens != 17 || usage.OutputTokens != 4 || usage.CacheReadTokens != 3 {
			t.Fatalf("buffered stream result: text=%q stop=%q usage=%+v err=%v", msg.Text(), stop, usage, err)
		}
	}
	if source.calls.Load() != 2 {
		t.Fatal("provider cached an access token instead of asking the persistent source")
	}
}

func TestChatGPTConfigurationFailsClosed(t *testing.T) {
	source := &chatGPTMockSource{value: "synthetic-access"}
	base := chatGPTConfig(t, source, func(*http.Request) (*http.Response, error) {
		t.Fatal("invalid configuration reached transport")
		return nil, nil
	})
	for _, tc := range []struct {
		name   string
		mutate func(*Config)
	}{
		{"wrong_format", func(c *Config) { c.Format = llm.FormatOpenAI }},
		{"wrong_origin", func(c *Config) { c.BaseURL = "https://example.invalid/v1" }},
		{"wrong_path", func(c *Config) { c.BaseURL = chatgptoauth.APIBaseURL + "/" }},
		{"missing_model", func(c *Config) { c.Model = "" }},
		{"explicit_port", func(c *Config) { c.BaseURL = "https://api.openai.com:443/v1" }},
		{"missing_source", func(c *Config) { c.ChatGPTTokenSource = nil }},
		{"typed_nil_source", func(c *Config) { c.ChatGPTTokenSource = (*chatGPTMockSource)(nil) }},
		{"uncomparable_source", func(c *Config) { c.ChatGPTTokenSource = chatGPTUncomparableSource{"x"} }},
		{"malformed_envelope", func(c *Config) { c.APIKey = chatgptoauth.Prefix + "invalid" }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := base
			tc.mutate(&c)
			if _, err := c.NewProvider(); err == nil {
				t.Fatal("invalid OAuth config was accepted")
			}
		})
	}
	c := ConfigFrom("openai-responses", "", "", chatGPTEnvelope(t), "")
	if c.Model != "" {
		t.Fatal("OAuth must not use a hardcoded API-key model fallback")
	}
}

func TestChatGPTTransportRefusesEveryNoncanonicalOrigin(t *testing.T) {
	source := &chatGPTMockSource{value: "synthetic-current-access"}
	transport := &chatGPTTransport{source: source, base: &chatGPTMockTransport{
		handle: func(r *http.Request) (*http.Response, error) {
			t.Fatal("invalid destination reached the existing URL guard/base transport")
			return nil, nil
		},
	}}
	for _, destination := range []string{
		"http://api.openai.com/v1/responses", "https://api.openai.com:443/v1/responses",
		"https://api.openai.com.example.invalid/v1/responses", "https://user@api.openai.com/v1/responses",
		"https://api.openai.com/v1/responses?debug=1", "https://api.openai.com/v1/responses#fragment",
		"https://api.openai.com/v1/%72esponses", "https://api.openai.com/v1/chat/completions",
	} {
		req, err := http.NewRequest(http.MethodPost, destination, strings.NewReader(`{"input":[]}`))
		if err != nil {
			t.Fatal(err)
		}
		if _, err := transport.RoundTrip(req); err == nil {
			t.Errorf("accepted destination %s", destination)
		}
	}
	req, _ := http.NewRequest(http.MethodPost, chatGPTResponsesURL, strings.NewReader(`{"input":[]}`))
	req.Host = "example.invalid"
	if _, err := transport.RoundTrip(req); err == nil {
		t.Fatal("Host override was accepted")
	}
	if source.calls.Load() != 0 {
		t.Fatal("invalid origins must be rejected before credentials are obtained")
	}
}

func TestChatGPTRedirectsAreNeverFollowed(t *testing.T) {
	source := &chatGPTMockSource{value: "synthetic-current-access"}
	for _, location := range []string{chatGPTResponsesURL, "https://example.invalid/steal"} {
		hits := 0
		c := chatGPTConfig(t, source, func(r *http.Request) (*http.Response, error) {
			hits++
			return &http.Response{StatusCode: 307, Header: http.Header{"Location": {location}}, Body: io.NopCloser(strings.NewReader(""))}, nil
		})
		provider, err := c.NewProvider()
		if err != nil {
			t.Fatal(err)
		}
		_, _, _, err = provider.Complete(context.Background(), llm.CompletionRequest{Messages: []llm.Message{llm.UserText("ping")}})
		var responseErr *ChatGPTResponseError
		if !errors.As(err, &responseErr) || responseErr.StatusCode != 307 || hits != 1 {
			t.Fatalf("redirect was followed or status lost: hits=%d err=%v", hits, err)
		}
	}
}

func TestChatGPTRequestTransformsUnsupportedFieldsAndCustomTools(t *testing.T) {
	input := `{"model":"synthetic-model","store":true,"stream":false,"input":"hello","tools":[
		{"type":"function","name":"read","parameters":{"type":"object"}},
		{"type":"custom","name":"patch","format":{"type":"text"}}
	],"background":true,"conversation":"old","max_output_tokens":400,"max_tool_calls":2,"metadata":{},
	"moderation":{},"multi_agent":true,"prompt":"old","prompt_cache_retention":"24h","safety_identifier":"old",
	"temperature":1,"top_logprobs":3,"top_p":0.8,"truncation":"auto","user":"old","previous_response_id":"old"}`
	req, _ := http.NewRequest(http.MethodPost, chatGPTResponsesURL, strings.NewReader(input))
	out, err := chatGPTRequest(req, nil)
	if err != nil {
		t.Fatal(err)
	}
	fields := chatGPTReadRequest(t, out)
	for _, key := range []string{
		"background", "conversation", "max_output_tokens", "max_tool_calls", "metadata", "moderation",
		"multi_agent", "prompt", "prompt_cache_retention", "safety_identifier", "temperature",
		"top_logprobs", "top_p", "truncation", "user", "previous_response_id",
	} {
		if _, ok := fields[key]; ok {
			t.Errorf("unsupported field %s survived", key)
		}
	}
	if !bytes.Contains(fields["tools"], []byte(`"type":"namespace"`)) ||
		!bytes.Contains(fields["tools"], []byte(`"name":"artex"`)) ||
		!bytes.Contains(fields["tools"], []byte(`"strict":false`)) ||
		!bytes.Contains(fields["input"], []byte(`"type":"additional_tools"`)) ||
		!bytes.Contains(fields["input"], []byte(`"name":"patch"`)) ||
		!bytes.Contains(fields["input"], []byte(`"content":"hello"`)) {
		t.Fatal("functions/custom tools were not declared using the supported direct-route shapes")
	}
	_ = out.Body.Close()
}

func TestChatGPTToolCallsReasoningAndHistoryRoundTrip(t *testing.T) {
	source := &chatGPTMockSource{value: "synthetic-current-access"}
	turn := 0
	reasoning := map[string]any{
		"type": "reasoning", "id": "rs_synthetic", "encrypted_content": "synthetic-encrypted-reasoning",
		"summary": []any{map[string]string{"type": "summary_text", "text": "Brief reasoning"}},
	}
	c := chatGPTConfig(t, source, func(r *http.Request) (*http.Response, error) {
		fields := chatGPTReadRequest(t, r)
		var tools []map[string]json.RawMessage
		if json.Unmarshal(fields["tools"], &tools) != nil || len(tools) != 1 ||
			string(tools[0]["type"]) != `"namespace"` || string(tools[0]["name"]) != `"artex"` {
			t.Fatal("function tools were not namespaced")
		}
		turn++
		if turn == 1 {
			stream := chatGPTEvent("response.reasoning_summary_text.delta", map[string]any{"delta": "Brief reasoning"}) +
				chatGPTEvent("response.output_item.done", map[string]any{"item": reasoning}) +
				chatGPTEvent("response.output_item.added", map[string]any{"item": map[string]string{
					"type": "function_call", "call_id": "call_synthetic", "name": "read_file", "namespace": "artex",
				}}) +
				chatGPTEvent("response.function_call_arguments.delta", map[string]any{"delta": `{"path":"file.txt"}`}) +
				chatGPTCompleted()
			return chatGPTResponse(stream), nil
		}
		var history []map[string]json.RawMessage
		if json.Unmarshal(fields["input"], &history) != nil || len(history) != 4 ||
			string(history[1]["type"]) != `"reasoning"` || string(history[1]["id"]) != `"rs_synthetic"` ||
			string(history[1]["encrypted_content"]) != `"synthetic-encrypted-reasoning"` ||
			string(history[2]["call_id"]) != `"call_synthetic"` || string(history[2]["namespace"]) != `"artex"` ||
			string(history[3]["call_id"]) != `"call_synthetic"` || string(history[3]["output"]) != `"file contents"` {
			t.Fatal("stateless replay lost reasoning, namespace, call IDs, or tool results")
		}
		return chatGPTResponse(chatGPTEvent("response.output_text.delta", map[string]any{"delta": "done"}) + chatGPTCompleted()), nil
	})
	provider, err := c.NewProvider()
	if err != nil {
		t.Fatal(err)
	}
	req := llm.CompletionRequest{
		Messages: []llm.Message{llm.UserText("read the file")},
		Tools: []llm.ToolSchema{{Name: "read_file", InputSchema: map[string]any{
			"type": "object", "properties": map[string]any{"path": map[string]string{"type": "string"}},
		}}},
	}
	msg, stop, _, err := provider.Complete(context.Background(), req)
	if err != nil || stop != "tool_use" || len(msg.Content) != 2 || msg.Content[0].Type != llm.BlockThinking ||
		msg.Content[0].Thinking != "Brief reasoning" || !strings.HasPrefix(msg.Content[0].Signature, chatGPTReasoning) ||
		len(msg.ToolUses()) != 1 || msg.ToolUses()[0].ID != "call_synthetic" ||
		msg.ToolUses()[0].Name != "read_file" || string(msg.ToolUses()[0].Input) != `{"path":"file.txt"}` {
		t.Fatalf("tool/reasoning completion: stop=%q msg=%+v err=%v", stop, msg, err)
	}
	req.Messages = append(req.Messages, msg, llm.Message{Role: llm.RoleUser, Content: []llm.ContentBlock{
		llm.ToolResultText("call_synthetic", "file contents", false),
	}})
	msg, stop, _, err = provider.Complete(context.Background(), req)
	if err != nil || msg.Text() != "done" || stop != "end_turn" {
		t.Fatalf("tool continuation: text=%q stop=%q err=%v", msg.Text(), stop, err)
	}
}

func TestChatGPTUnsupportedHistoryFailsBeforeWire(t *testing.T) {
	// Installed Norma v0.4.13 has no ImageBlock, file block, or media-source
	// fields. Unrepresented media must fail rather than disappear on replay.
	for _, tc := range []struct {
		name  string
		block llm.ContentBlock
		tool  bool
	}{
		{"unknown_message", llm.ContentBlock{Type: "future_block", Data: "synthetic-payload-never-log"}, false},
		{"unrepresented_image_message", llm.ContentBlock{Type: "image", Data: "synthetic-image-never-log"}, false},
		{"unrepresented_file_message", llm.ContentBlock{Type: "file", Data: "synthetic-file-never-log"}, false},
		{"unknown_tool_result", llm.ContentBlock{Type: "future_block", Data: "synthetic-payload-never-log"}, true},
		{"unrepresented_image_tool_result", llm.ContentBlock{Type: "image", Data: "synthetic-image-never-log"}, true},
		{"unrepresented_file_tool_result", llm.ContentBlock{Type: "file", Data: "synthetic-file-never-log"}, true},
		{"foreign_reasoning", llm.ContentBlock{Type: llm.BlockThinking, Thinking: "synthetic-reasoning-never-log", Signature: "synthetic-foreign-signature"}, false},
		{"unsigned_reasoning", llm.ContentBlock{Type: llm.BlockThinking, Thinking: "synthetic-reasoning-never-log"}, false},
		{"redacted_reasoning", llm.ContentBlock{Type: llm.BlockRedactedThinking, Data: "synthetic-reasoning-never-log"}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			source := &chatGPTMockSource{value: "synthetic-current-access"}
			c := chatGPTConfig(t, source, func(*http.Request) (*http.Response, error) {
				t.Fatal("unsupported content reached the outbound transport")
				return nil, nil
			})
			provider, err := c.NewProvider()
			if err != nil {
				t.Fatal(err)
			}
			block := tc.block
			var history []llm.Message
			if tc.tool {
				history = append(history, llm.Message{Role: llm.RoleAssistant, Content: []llm.ContentBlock{{
					Type: llm.BlockToolUse, ID: "call_synthetic", Name: "read_file", Input: json.RawMessage(`{}`),
				}}})
				block = llm.ContentBlock{Type: llm.BlockToolResult, ToolUseID: "call_synthetic",
					Content: []llm.ContentBlock{llm.TextBlock("visible prefix"), block, llm.TextBlock("visible suffix")}}
			}
			history = append(history, llm.Message{Role: llm.RoleUser, Content: []llm.ContentBlock{
				llm.TextBlock("visible context"), block,
			}})
			_, _, _, err = provider.Complete(context.Background(), llm.CompletionRequest{Messages: history})
			if err == nil || !strings.Contains(err.Error(), "unsupported") ||
				strings.Contains(err.Error(), "synthetic-") || source.calls.Load() != 0 {
				t.Fatalf("unsupported history was dropped, exposed, or authorized: token_calls=%d err=%v", source.calls.Load(), err)
			}
		})
	}
}

func TestChatGPTTextToolResultsPreserveContent(t *testing.T) {
	source := &chatGPTMockSource{value: "synthetic-current-access"}
	c := chatGPTConfig(t, source, func(r *http.Request) (*http.Response, error) {
		fields := chatGPTReadRequest(t, r)
		var input []map[string]json.RawMessage
		if json.Unmarshal(fields["input"], &input) != nil || len(input) != 4 ||
			string(input[0]["content"]) != `"before"` || string(input[1]["call_id"]) != `"call_synthetic"` ||
			string(input[2]["output"]) != `"first\nsecond"` || string(input[3]["content"]) != `"after"` {
			t.Fatal("text/tool-result replay changed its content or order")
		}
		return chatGPTResponse(chatGPTCompleted()), nil
	})
	provider, err := c.NewProvider()
	if err != nil {
		t.Fatal(err)
	}
	_, _, _, err = provider.Complete(context.Background(), llm.CompletionRequest{Messages: []llm.Message{
		{Role: llm.RoleAssistant, Content: []llm.ContentBlock{
			llm.TextBlock("before"),
			{Type: llm.BlockToolUse, ID: "call_synthetic", Name: "read_file", Input: json.RawMessage(`{}`)},
		}},
		{Role: llm.RoleUser, Content: []llm.ContentBlock{
			{Type: llm.BlockToolResult, ToolUseID: "call_synthetic", Content: []llm.ContentBlock{
				llm.TextBlock("first"), llm.TextBlock("second"),
			}},
			llm.TextBlock("after"),
		}},
	}})
	if err != nil {
		t.Fatal(err)
	}
}

func TestChatGPTAdjacentEncryptedReasoningDoesNotOverwrite(t *testing.T) {
	source := &chatGPTMockSource{value: "synthetic-current-access"}
	body := ""
	for _, id := range []string{"rs_one", "rs_two"} {
		body += chatGPTEvent("response.output_item.done", map[string]any{"item": map[string]any{
			"type": "reasoning", "id": id, "summary": []any{}, "encrypted_content": "synthetic-" + id,
		}})
	}
	body += chatGPTCompleted()
	c := chatGPTConfig(t, source, func(*http.Request) (*http.Response, error) { return chatGPTResponse(body), nil })
	p, err := c.NewProvider()
	if err != nil {
		t.Fatal(err)
	}
	msg, _, _, err := p.Complete(context.Background(), llm.CompletionRequest{})
	if err != nil || len(msg.Content) != 2 {
		t.Fatalf("adjacent reasoning items were lost: count=%d err=%v", len(msg.Content), err)
	}
	for i, id := range []string{"rs_one", "rs_two"} {
		data, err := base64.RawURLEncoding.DecodeString(strings.TrimPrefix(msg.Content[i].Signature, chatGPTReasoning))
		if err != nil || !bytes.Contains(data, []byte(id)) {
			t.Fatal("reasoning signature attached to the wrong item")
		}
	}
}

func TestChatGPTToolFinalArgumentsAreReconciled(t *testing.T) {
	for _, mode := range []string{"initial", "done", "completed"} {
		t.Run(mode, func(t *testing.T) {
			item := map[string]string{
				"type": "function_call", "id": "fc_synthetic", "call_id": "call_synthetic",
				"name": "read_file", "namespace": "artex", "arguments": `{"path":"file.txt"}`,
			}
			var body string
			switch mode {
			case "initial":
				body = chatGPTEvent("response.output_item.added", map[string]any{"item": item}) + chatGPTCompleted()
			case "done":
				body = chatGPTEvent("response.output_item.done", map[string]any{"item": item}) + chatGPTCompleted()
			case "completed":
				body = chatGPTEvent("response.completed", map[string]any{"response": map[string]any{
					"status": "completed", "output": []any{item},
				}})
			}
			c := chatGPTConfig(t, &chatGPTMockSource{value: "synthetic-current-access"},
				func(*http.Request) (*http.Response, error) { return chatGPTResponse(body), nil })
			provider, err := c.NewProvider()
			if err != nil {
				t.Fatal(err)
			}
			msg, stop, _, err := provider.Complete(context.Background(), llm.CompletionRequest{})
			if err != nil || stop != "tool_use" || len(msg.ToolUses()) != 1 ||
				string(msg.ToolUses()[0].Input) != `{"path":"file.txt"}` {
				t.Fatalf("final arguments were lost: stop=%q msg=%+v err=%v", stop, msg, err)
			}
		})
	}
}

func TestChatGPTMalformedOrInterleavedToolArgumentsFailClosed(t *testing.T) {
	added := chatGPTEvent("response.output_item.added", map[string]any{"item": map[string]string{
		"type": "function_call", "call_id": "call_synthetic", "name": "read_file", "id": "fc_one",
	}})
	for _, middle := range []string{
		chatGPTEvent("response.function_call_arguments.delta", map[string]any{"delta": `{"path":`}),
		chatGPTEvent("response.function_call_arguments.delta", map[string]any{"item_id": "fc_other", "delta": `{}`}),
		chatGPTEvent("response.output_item.added", map[string]any{"item": map[string]string{
			"type": "function_call", "call_id": "call_other", "name": "read_file", "id": "fc_two",
		}}),
	} {
		c := chatGPTConfig(t, &chatGPTMockSource{value: "synthetic-current-access"},
			func(*http.Request) (*http.Response, error) {
				return chatGPTResponse(added + middle + chatGPTCompleted()), nil
			})
		provider, err := c.NewProvider()
		if err != nil {
			t.Fatal(err)
		}
		if _, _, _, err := provider.Complete(context.Background(), llm.CompletionRequest{}); err == nil {
			t.Fatal("damaged tool arguments were silently replaced by {}")
		}
	}
}

func TestChatGPTStreamRejectsFailureAfterText(t *testing.T) {
	for _, tc := range []struct {
		name string
		end  string
		code string
	}{
		{"truncated", "", ""},
		{"failed", chatGPTEvent("response.failed", map[string]any{"response": map[string]any{
			"error": map[string]string{"code": "subscription_sharing_usage_limit_exceeded", "message": "synthetic-secret-never-log"},
		}}), "subscription_sharing_usage_limit_exceeded"},
		{"incomplete", chatGPTEvent("response.incomplete", map[string]any{"response": map[string]any{
			"status": "incomplete", "incomplete_details": map[string]string{"reason": "max_output_tokens"},
		}}), ""},
		{"explicit_error", chatGPTEvent("error", map[string]any{"error": map[string]string{
			"code": "server_error", "message": "synthetic-secret-never-log",
		}}), "server_error"},
		{"malformed_completion", chatGPTEvent("response.completed", nil), ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			source := &chatGPTMockSource{value: "synthetic-current-access"}
			body := chatGPTEvent("response.output_text.delta", map[string]any{"delta": "partial"}) + tc.end
			c := chatGPTConfig(t, source, func(*http.Request) (*http.Response, error) { return chatGPTResponse(body), nil })
			provider, err := c.NewProvider()
			if err != nil {
				t.Fatal(err)
			}
			var text string
			var streamErr error
			for ev, err := range provider.Stream(context.Background(), llm.CompletionRequest{}) {
				if err != nil {
					streamErr = err
					continue
				}
				if ev.Type == llm.SETextDelta {
					text += ev.Text
				}
			}
			if text != "partial" || streamErr == nil || !strings.Contains(streamErr.Error(), tc.code) ||
				strings.Contains(streamErr.Error(), "synthetic-secret-never-log") {
				t.Fatalf("partial output was certified as completed: text=%q err=%v", text, streamErr)
			}
			msg, _, _, err := provider.Complete(context.Background(), llm.CompletionRequest{})
			if err == nil || len(msg.Content) != 0 {
				t.Fatal("Complete returned a successful/partial message for a failed stream")
			}
		})
	}
}

type chatGPTCancelBody struct {
	prefix *strings.Reader
	cancel context.CancelFunc
}

func (b *chatGPTCancelBody) Read(p []byte) (int, error) {
	if b.prefix.Len() > 0 {
		return b.prefix.Read(p)
	}
	b.cancel()
	return 0, context.Canceled
}

func (b *chatGPTCancelBody) Close() error { return nil }

func TestChatGPTCancellationRemainsDistinct(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	c := chatGPTConfig(t, &chatGPTMockSource{value: "synthetic-current-access"}, func(*http.Request) (*http.Response, error) {
		return &http.Response{
			StatusCode: 200, Header: make(http.Header),
			Body: &chatGPTCancelBody{
				prefix: strings.NewReader(chatGPTEvent("response.output_text.delta", map[string]any{"delta": "partial"})),
				cancel: cancel,
			},
		}, nil
	})
	provider, err := c.NewProvider()
	if err != nil {
		t.Fatal(err)
	}
	_, _, _, err = provider.Complete(ctx, llm.CompletionRequest{})
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("cancellation became an EOF/credential error: %v", err)
	}
}

func TestChatGPTAdmissionStatusAndCodeArePreservedWithoutRawText(t *testing.T) {
	hits := 0
	c := chatGPTConfig(t, &chatGPTMockSource{value: "synthetic-current-access"}, func(*http.Request) (*http.Response, error) {
		hits++
		return &http.Response{
			StatusCode: 429, Header: http.Header{"X-Request-Id": {"req_synthetic"}},
			Body: io.NopCloser(strings.NewReader(`{"error":{
				"code":"subscription_sharing_usage_limit_exceeded","param":"tools[0].type",
				"message":"synthetic-secret-never-log"
			}}`)),
		}, nil
	})
	provider, err := c.NewProvider()
	if err != nil {
		t.Fatal(err)
	}
	_, _, _, err = provider.Complete(context.Background(), llm.CompletionRequest{})
	var responseErr *ChatGPTResponseError
	if !errors.As(err, &responseErr) || responseErr.StatusCode != 429 ||
		responseErr.Code != "subscription_sharing_usage_limit_exceeded" || responseErr.Param != "tools[0].type" ||
		responseErr.RequestID != "req_synthetic" || strings.Contains(err.Error(), "synthetic-secret-never-log") || hits != 1 {
		t.Fatalf("admission failure was rewritten, leaked, or blindly retried: hits=%d err=%v", hits, err)
	}
}

func TestChatGPTTokenSourceErrorsCannotExposeCredentials(t *testing.T) {
	source := &chatGPTMockSource{value: "synthetic-current-access", err: errors.New("synthetic-secret-never-log")}
	c := chatGPTConfig(t, source, func(*http.Request) (*http.Response, error) {
		t.Fatal("invalid token source reached the outbound transport")
		return nil, nil
	})
	p, err := c.NewProvider()
	if err != nil {
		t.Fatal(err)
	}
	_, _, _, err = p.Complete(context.Background(), llm.CompletionRequest{})
	if err == nil || strings.Contains(err.Error(), "synthetic-secret-never-log") {
		t.Fatal("token source diagnostic escaped")
	}
}

func TestChatGPTNormalAPIKeyPathsUnchanged(t *testing.T) {
	for _, format := range []llm.Format{llm.FormatOpenAI, llm.FormatOpenAIResponses} {
		t.Run(string(format), func(t *testing.T) {
			c := Config{
				Format: format, APIKey: "sk-synthetic-api-key", BaseURL: "https://api.moonshot.cn/v1",
				Model: "synthetic-kimi", HTTPTransport: &chatGPTMockTransport{
					handle: func(r *http.Request) (*http.Response, error) {
						if r.Header.Get("Authorization") != "Bearer sk-synthetic-api-key" {
							t.Fatal("normal API key was changed")
						}
						fields := chatGPTReadRequest(t, r)
						if string(fields["stream"]) != "false" || len(fields["temperature"]) == 0 {
							t.Fatal("OAuth-only request transforms affected the API-key path")
						}
						var body string
						if format == llm.FormatOpenAI {
							if len(fields["max_tokens"]) == 0 || !strings.HasSuffix(r.URL.Path, "/chat/completions") {
								t.Fatal("Kimi/API-key chat-completions request changed")
							}
							body = `{"choices":[{"message":{"role":"assistant","content":"OK"},"finish_reason":"stop"}]}`
						} else {
							if len(fields["max_output_tokens"]) == 0 || !strings.HasSuffix(r.URL.Path, "/responses") {
								t.Fatal("API-key Responses request changed")
							}
							body = `{"output":[{"type":"message","content":[{"type":"output_text","text":"OK"}]}],"status":"completed"}`
						}
						return &http.Response{StatusCode: 200, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(body))}, nil
					},
				},
			}
			p, err := c.NewProvider()
			if err != nil {
				t.Fatal(err)
			}
			temp := 0.5
			msg, _, _, err := p.Complete(context.Background(), llm.CompletionRequest{
				Messages: []llm.Message{llm.UserText("ping")}, MaxTokens: 50, Temperature: &temp,
			})
			if err != nil || msg.Text() != "OK" {
				t.Fatalf("API-key regression: text=%q err=%v", msg.Text(), err)
			}
		})
	}
}
