package agent

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"iter"
	"reflect"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/Autumn-27/artex/codexlocal"
	"github.com/Autumn-27/norma/llm"
)

const FormatCodex llm.Format = codexlocal.Format

type codexProvider struct {
	connection codexlocal.Connection
	model      string
	effort     string
}

type codexRunKey struct{}
type codexRun struct {
	mu     sync.Mutex
	states map[*codexProvider]*codexState
}

// Each captured run owns its suspended Codex turns. In particular a permission
// judge or summarizer (no tools) always gets an independent invocation.
func withCodexRun(ctx context.Context) (context.Context, func()) {
	ctx, cancel := context.WithCancel(ctx)
	run := &codexRun{states: make(map[*codexProvider]*codexState)}
	return context.WithValue(ctx, codexRunKey{}, run), func() {
		cancel()
		run.mu.Lock()
		states := make([]*codexState, 0, len(run.states))
		for _, state := range run.states {
			states = append(states, state)
		}
		run.mu.Unlock()
		for _, state := range states {
			state.mu.Lock()
			state.close()
			state.mu.Unlock()
		}
	}
}

type codexPending struct {
	rpcID  json.RawMessage
	callID string
	call   llm.ContentBlock
}

type codexState struct {
	mu           sync.Mutex
	rpc          *codexRPC
	thread       string
	turn         string
	system       []string
	toolSpec     []byte
	expected     []llm.Message
	pending      *codexPending
	aliases      map[string]string // native name -> ARTEX name
	names        map[string]string // ARTEX name -> native name
	totalUsage   llm.Usage
	sentUsage    llm.Usage
	carriedUsage llm.Usage
	failed       error
	finished     bool
}

func newCodexProvider(c Config) (*codexProvider, error) {
	if c.Format != FormatCodex || c.Proxy != "" || c.CustomHeaders != "" ||
		c.UserAgent != "" || c.SessionHeaderKey != "" ||
		c.ThinkingType != "" || c.RatePerSecond != 0 || c.RatePerMinute != 0 ||
		(c.SessionHeaderMode != "" && c.SessionHeaderMode != "off") ||
		(c.SessionRecoveryMode != "" && c.SessionRecoveryMode != "off") ||
		(c.PromptCacheKeyMode != "" && c.PromptCacheKeyMode != "off") {
		return nil, codexError("use the dedicated local Codex format without proxies, custom headers, or affinity overrides")
	}
	connection, err := codexlocal.Decode(c.BaseURL, c.APIKey)
	if err != nil {
		return nil, err
	}
	if strings.TrimSpace(c.Model) == "" {
		return nil, codexError("select a model advertised for Daybreak Blue")
	}
	return &codexProvider{connection: connection, model: c.Model, effort: c.ReasoningEffort}, nil
}

func (p *codexProvider) Models(ctx context.Context) ([]string, error) {
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	rpc, err := dialCodex(ctx, p.connection)
	if err != nil {
		return nil, err
	}
	defer rpc.close()
	if err := rpc.initialize(ctx); err != nil {
		return nil, err
	}
	if err := rpc.checkSafety(ctx); err != nil {
		return nil, err
	}
	if err := rpc.checkAccount(ctx); err != nil {
		return nil, err
	}
	return rpc.models(ctx)
}

func (p *codexProvider) Stream(ctx context.Context, req llm.CompletionRequest) iter.Seq2[llm.StreamEvent, error] {
	return func(yield func(llm.StreamEvent, error) bool) {
		message, stop, usage, err := p.Complete(ctx, req)
		if err != nil {
			if usage != (llm.Usage{}) && !yield(llm.StreamEvent{Type: llm.SEMessageStart, Usage: usage}, nil) {
				return
			}
			yield(llm.StreamEvent{}, err)
			return
		}
		if !yield(llm.StreamEvent{Type: llm.SEMessageStart, Usage: usage}, nil) {
			return
		}
		for _, block := range message.Content {
			switch block.Type {
			case llm.BlockText:
				if !yield(llm.StreamEvent{Type: llm.SETextDelta, Text: block.Text}, nil) {
					return
				}
			case llm.BlockToolUse:
				if !yield(llm.StreamEvent{Type: llm.SEToolUseStart, ToolID: block.ID, ToolName: block.Name}, nil) ||
					!yield(llm.StreamEvent{Type: llm.SEToolInputJSON, Text: string(block.Input)}, nil) {
					return
				}
			}
		}
		if yield(llm.StreamEvent{Type: llm.SEMessageDelta, StopReason: stop}, nil) {
			yield(llm.StreamEvent{Type: llm.SEMessageStop}, nil)
		}
	}
}

func (p *codexProvider) Complete(ctx context.Context, req llm.CompletionRequest) (llm.Message, string, llm.Usage, error) {
	if err := ctx.Err(); err != nil {
		return llm.Message{}, "", llm.Usage{}, err
	}
	if len(req.Stop) != 0 || req.Temperature != nil {
		return llm.Message{}, "", llm.Usage{}, codexError("stop sequences and temperature overrides are not supported by this Codex connection")
	}
	var state *codexState
	run, managed := ctx.Value(codexRunKey{}).(*codexRun)
	if !managed && len(req.Tools) > 0 {
		return llm.Message{}, "", llm.Usage{}, codexError("tool execution requires an ARTEX captured run")
	}
	if managed {
		run.mu.Lock()
		state = run.states[p]
		if state == nil && len(req.Tools) > 0 {
			state = &codexState{}
			run.states[p] = state
		}
		run.mu.Unlock()
		// A zero-tool settlement belongs to the suspended main run only when
		// its system context and authoritative call/result pair identify it.
		// Judges and summarizers have different system instructions.
		if state != nil && len(req.Tools) == 0 {
			state.mu.Lock()
			settlement := state.pending != nil && reflect.DeepEqual(state.system, req.System) && state.pendingResult(req.Messages) == nil
			state.mu.Unlock()
			if !settlement {
				state = nil
			}
		}
	}
	if state == nil {
		state = &codexState{}
		defer state.close()
	}
	state.mu.Lock()
	defer state.mu.Unlock()
	if state.failed != nil {
		return llm.Message{}, "", llm.Usage{}, state.failed
	}
	callCtx, cancel := context.WithTimeout(ctx, 5*time.Minute)
	defer cancel()
	var err error
	if state.rpc == nil {
		err = state.start(callCtx, p, req)
	} else {
		err = state.resume(callCtx, p, req)
	}
	if err != nil {
		if ctx.Err() == nil && callCtx.Err() != nil {
			err = codexError("turn timed out; continuation was not retried")
		}
		state.failed = err
		state.close()
		return llm.Message{}, "", state.usageDelta(), err
	}
	message, stop, err := state.segment(callCtx)
	if err != nil {
		if callCtx.Err() != nil && ctx.Err() == nil {
			err = codexError("turn timed out; continuation was not retried")
		}
		state.failed = err
		state.close()
		return llm.Message{}, "", state.usageDelta(), err
	}
	expected, marshalErr := json.Marshal(append(slices.Clone(req.Messages), message))
	var snapshot []llm.Message
	if marshalErr != nil || json.Unmarshal(expected, &snapshot) != nil {
		state.failed = codexError("could not retain authoritative ARTEX context")
		state.close()
		return llm.Message{}, "", state.usageDelta(), state.failed
	}
	state.expected = snapshot
	if state.finished {
		state.close()
	}
	return message, stop, state.usageDelta(), nil
}

func (s *codexState) start(ctx context.Context, p *codexProvider, req llm.CompletionRequest) error {
	s.thread, s.turn, s.pending, s.finished = "", "", nil, false
	s.totalUsage, s.sentUsage = llm.Usage{}, llm.Usage{}
	rpc, err := dialCodex(ctx, p.connection)
	if err != nil {
		return err
	}
	s.rpc = rpc
	if err := rpc.initialize(ctx); err != nil {
		return err
	}
	if err := rpc.checkSafety(ctx); err != nil {
		return err
	}
	if err := rpc.checkAccount(ctx); err != nil {
		return err
	}
	models, err := rpc.models(ctx)
	if err != nil {
		return err
	}
	if !slices.Contains(models, p.model) {
		return codexError("the selected model does not advertise Daybreak Blue for this account; no Standard or alternate-model fallback was attempted")
	}
	s.names, s.aliases = map[string]string{}, map[string]string{}
	var tools []any
	for _, tool := range req.Tools {
		if tool.Name == "" || s.names[tool.Name] != "" {
			return codexError("invalid or duplicate ARTEX tool name")
		}
		sum := sha256.Sum256([]byte(tool.Name))
		alias := "t_" + hex.EncodeToString(sum[:16])
		s.names[tool.Name], s.aliases[alias] = alias, tool.Name
		tools = append(tools, map[string]any{
			"type": "function", "name": alias, "description": tool.Name + ": " + tool.Description,
			"inputSchema": tool.InputSchema,
		})
	}
	dynamic := []any{}
	if len(tools) > 0 {
		dynamic = append(dynamic, map[string]any{
			"type": "namespace", "name": chatGPTNamespace,
			"description": "ARTEX tools. Only ARTEX executes these tools under its permissions and sandbox.",
			"tools":       tools,
		})
	}
	var started struct {
		Thread struct {
			ID        string `json:"id"`
			Ephemeral bool   `json:"ephemeral"`
		} `json:"thread"`
		Model              string   `json:"model"`
		Provider           string   `json:"modelProvider"`
		InstructionSources []string `json:"instructionSources"`
		Sandbox            struct {
			Type string `json:"type"`
		} `json:"sandbox"`
	}
	params := map[string]any{
		"model": p.model, "modelProvider": "openai", "allowProviderModelFallback": false,
		"approvalPolicy": "never", "sandbox": "read-only", "ephemeral": true,
		"environments": []any{}, "runtimeWorkspaceRoots": []any{}, "selectedCapabilityRoots": []any{},
		"baseInstructions": strings.Join(req.System, "\n\n"),
		"dynamicTools":     dynamic,
	}
	if err := rpc.call(ctx, "thread/start", params, &started); err != nil {
		return err
	}
	if started.Thread.ID == "" {
		return codexError("app-server did not return an owned thread")
	}
	s.thread = started.Thread.ID
	s.rpc.mu.Lock()
	s.rpc.thread = s.thread
	s.rpc.mu.Unlock()
	if !started.Thread.Ephemeral || started.Model != p.model || started.Provider != "openai" || started.Sandbox.Type != "readOnly" ||
		len(started.InstructionSources) != 0 {
		return codexError("the app-server changed the requested model, provider, or isolated thread settings")
	}
	s.system = slices.Clone(req.System)
	s.toolSpec, err = json.Marshal(req.Tools)
	if err != nil {
		return codexError("invalid ARTEX tool schemas")
	}
	// Rehydrate authoritative ARTEX history before the final user input. Native
	// reasoning stays owned by Codex throughout the suspended tool-call loop.
	history := req.Messages
	input := []any{}
	if len(history) > 0 && history[len(history)-1].Role == llm.RoleUser {
		last := history[len(history)-1]
		plain := true
		for _, block := range last.Content {
			plain = plain && block.Type == llm.BlockText
		}
		if plain {
			input = append(input, map[string]any{"type": "text", "text": last.Text()})
			history = history[:len(history)-1]
		}
	}
	if len(input) == 0 {
		if len(history) == 0 {
			return codexError("a new Codex turn requires ARTEX conversation history")
		}
		input = append(input, map[string]any{"type": "text",
			"text": "Continue from the supplied ARTEX history. Recorded tool calls with results have already executed; use their results rather than replaying them."})
	}
	items, err := s.history(history)
	if err != nil {
		return err
	}
	if len(items) > 0 {
		var result struct{}
		if err := rpc.call(ctx, "thread/inject_items", map[string]any{"threadId": s.thread, "items": items}, &result); err != nil {
			return err
		}
	}
	var turn struct {
		Turn struct {
			ID string `json:"id"`
		} `json:"turn"`
	}
	turnParams := map[string]any{
		"threadId": s.thread, "input": input, "model": p.model,
		"cyberAccessProgram": codexlocal.Blue, "environments": []any{},
		"sandboxPolicy": map[string]any{"type": "readOnly", "networkAccess": false},
	}
	if p.effort != "" {
		turnParams["effort"] = p.effort
	}
	if err := rpc.call(ctx, "turn/start", turnParams, &turn); err != nil {
		return err
	}
	if turn.Turn.ID == "" {
		return codexError("app-server did not return an owned turn")
	}
	s.turn = turn.Turn.ID
	s.rpc.mu.Lock()
	s.rpc.turn = s.turn
	s.rpc.mu.Unlock()
	return nil
}

func (s *codexState) history(messages []llm.Message) ([]map[string]json.RawMessage, error) {
	pending := map[string]bool{}
	seen := map[string]bool{}
	for _, message := range messages {
		for _, block := range message.Content {
			switch block.Type {
			case llm.BlockToolUse:
				if message.Role != llm.RoleAssistant || block.ID == "" || seen[block.ID] {
					return nil, codexError("history contains an invalid or repeated tool call")
				}
				pending[block.ID], seen[block.ID] = true, true
			case llm.BlockToolResult:
				if message.Role != llm.RoleUser || !pending[block.ToolUseID] {
					return nil, codexError("history contains an unpaired or repeated tool result")
				}
				delete(pending, block.ToolUseID)
			}
		}
	}
	if len(pending) != 0 {
		return nil, codexError("history contains a tool call without its ARTEX result")
	}
	items, err := chatGPTHistory(messages)
	if err != nil {
		return nil, codexError("history contains unsupported content; start a new conversation for Codex")
	}
	for _, item := range items {
		switch string(item["type"]) {
		case `"message"`:
			var text, role string
			if json.Unmarshal(item["content"], &text) != nil || json.Unmarshal(item["role"], &role) != nil {
				return nil, codexError("invalid ARTEX history message")
			}
			kind := "input_text"
			if role == "assistant" {
				kind = "output_text"
			}
			item["content"] = rawJSON([]any{map[string]string{"type": kind, "text": text}})
		case `"function_call"`:
			var name string
			_ = json.Unmarshal(item["name"], &name)
			alias := s.names[name]
			if alias == "" {
				// Historical tools need not remain callable. Stable encoding
				// records their past calls without enabling them now.
				sum := sha256.Sum256([]byte(name))
				alias = "t_" + hex.EncodeToString(sum[:16])
			}
			item["name"] = rawJSON(alias)
		}
	}
	return items, nil
}

func (s *codexState) resume(ctx context.Context, p *codexProvider, req llm.CompletionRequest) error {
	tools, err := json.Marshal(req.Tools)
	if err != nil || s.pending == nil {
		return codexError("invalid or already submitted Codex continuation")
	}
	if !reflect.DeepEqual(s.system, req.System) || !bytes.Equal(s.toolSpec, tools) ||
		len(req.Messages) < len(s.expected) || !sameCodexHistory(s.expected, req.Messages[:len(s.expected)]) {
		if err := s.pendingResult(req.Messages); err != nil {
			return err
		}
		// Compaction and settlement change authoritative history or tool access.
		// Cancel the old turn without submitting a callback; rehydrate the
		// already-executed call/result into a new isolated turn with current tools.
		stopCtx, cancel := context.WithTimeout(ctx, 3*time.Second)
		stopErr := s.retire(stopCtx)
		cancel()
		carried := s.usageDelta()
		if stopErr != nil {
			s.carriedUsage.Add(carried)
			return stopErr
		}
		err := s.start(ctx, p, req)
		s.carriedUsage.Add(carried)
		return err
	}
	var output *llm.ContentBlock
	var extra []llm.Message
	for _, message := range req.Messages[len(s.expected):] {
		added := llm.Message{Role: message.Role}
		for _, block := range message.Content {
			if block.Type == llm.BlockToolResult {
				if block.ToolUseID != s.pending.callID || output != nil {
					return codexError("tool result does not match the suspended Codex call")
				}
				copy := block
				output = &copy
			} else {
				added.Content = append(added.Content, block)
			}
		}
		if len(added.Content) > 0 {
			extra = append(extra, added)
		}
	}
	if output == nil {
		return codexError("the suspended Codex call is missing its ARTEX tool result")
	}
	text, err := chatGPTToolText(output.Content)
	if err != nil {
		return codexError("Codex only accepts text ARTEX tool results")
	}
	// Host-added context is supplied before releasing the callback so Codex
	// cannot race ahead without the newly loaded instructions.
	if len(extra) > 0 {
		items, err := s.history(extra)
		if err != nil {
			return err
		}
		var result struct{}
		if err := s.rpc.call(ctx, "thread/inject_items", map[string]any{"threadId": s.thread, "items": items}, &result); err != nil {
			return err
		}
	}
	pending := s.pending
	s.pending = nil // a result is submitted at most once, even after a lost reply
	return s.rpc.writeContext(ctx, map[string]any{"id": pending.rpcID, "result": map[string]any{
		"success":      !output.IsError,
		"contentItems": []any{map[string]any{"type": "inputText", "text": text}},
	}})
}

func (s *codexState) pendingResult(messages []llm.Message) error {
	callSeen, resultSeen := false, false
	for _, message := range messages {
		for _, block := range message.Content {
			if block.Type == llm.BlockToolUse && block.ID == s.pending.callID {
				if callSeen || !sameCodexHistory(
					[]llm.Message{{Role: llm.RoleAssistant, Content: []llm.ContentBlock{s.pending.call}}},
					[]llm.Message{{Role: message.Role, Content: []llm.ContentBlock{block}}},
				) {
					return codexError("ARTEX changed the suspended tool call; continuation was stopped")
				}
				callSeen = true
			}
			if block.Type == llm.BlockToolResult && block.ToolUseID == s.pending.callID {
				if !callSeen || resultSeen || message.Role != llm.RoleUser {
					return codexError("the suspended call has an invalid or duplicate ARTEX result")
				}
				resultSeen = true
			}
		}
	}
	if !resultSeen {
		return codexError("the suspended Codex call is missing its authoritative ARTEX call/result pair")
	}
	return nil
}

func (s *codexState) recordUsage(frame codexFrame) {
	var params struct {
		ThreadID   string `json:"threadId"`
		TokenUsage struct {
			Total struct {
				Input  int `json:"inputTokens"`
				Cached int `json:"cachedInputTokens"`
				Write  int `json:"cacheWriteInputTokens"`
				Output int `json:"outputTokens"`
			} `json:"total"`
		} `json:"tokenUsage"`
	}
	if json.Unmarshal(frame.Params, &params) == nil && params.ThreadID == s.thread {
		u := params.TokenUsage.Total
		s.totalUsage = llm.Usage{InputTokens: max(0, u.Input),
			OutputTokens: max(0, u.Output), CacheReadTokens: max(0, u.Cached), CacheWriteTokens: max(0, u.Write)}
	}
}

func (s *codexState) drainUsage() {
	for range cap(s.rpc.events) {
		select {
		case frame := <-s.rpc.events:
			if frame.Method == "thread/tokenUsage/updated" {
				s.recordUsage(frame)
			}
		default:
			return
		}
	}
}

func sameCodexHistory(a, b []llm.Message) bool {
	normalize := func(messages []llm.Message) []llm.Message {
		out := make([]llm.Message, 0, len(messages))
		for _, message := range messages {
			next := llm.Message{Role: message.Role}
			for _, block := range message.Content {
				if block.Type == llm.BlockText && block.Text == "" {
					continue
				}
				if block.Type == llm.BlockText && len(next.Content) > 0 && next.Content[len(next.Content)-1].Type == llm.BlockText {
					next.Content[len(next.Content)-1].Text += block.Text
				} else {
					next.Content = append(next.Content, block)
				}
			}
			out = append(out, next)
		}
		return out
	}
	left, err := json.Marshal(normalize(a))
	if err != nil {
		return false
	}
	right, err := json.Marshal(normalize(b))
	return err == nil && bytes.Equal(left, right)
}

func (s *codexState) segment(ctx context.Context) (llm.Message, string, error) {
	message := llm.Message{Role: llm.RoleAssistant}
	size := 0
	for {
		var frame codexFrame
		select {
		case <-ctx.Done():
			return message, "", ctx.Err()
		case <-s.rpc.done:
			return message, "", codexError("local connection interrupted; continuation was not retried")
		case frame = <-s.rpc.events:
		}
		if len(frame.ID) > 0 {
			if frame.Method != "item/tool/call" {
				s.rpc.deny(frame)
				return message, "", codexError("unexpected native host action was denied")
			}
			var call struct {
				ThreadID  string          `json:"threadId"`
				TurnID    string          `json:"turnId"`
				CallID    string          `json:"callId"`
				Namespace *string         `json:"namespace"`
				Tool      string          `json:"tool"`
				Arguments json.RawMessage `json:"arguments"`
			}
			if json.Unmarshal(frame.Params, &call) != nil || call.ThreadID != s.thread ||
				call.TurnID != s.turn || call.CallID == "" || call.Namespace == nil ||
				*call.Namespace != chatGPTNamespace || s.aliases[call.Tool] == "" ||
				!json.Valid(call.Arguments) || len(call.Arguments) > 1<<20 {
				s.rpc.deny(frame)
				return message, "", codexError("invalid or unregistered dynamic tool call was denied")
			}
			message.Content = append(message.Content, llm.ContentBlock{
				Type: llm.BlockToolUse, ID: call.CallID, Name: s.aliases[call.Tool], Input: call.Arguments,
			})
			ownedCall := message.Content[len(message.Content)-1]
			ownedCall.Input = bytes.Clone(ownedCall.Input)
			s.pending = &codexPending{rpcID: frame.ID, callID: call.CallID, call: ownedCall}
			return message, "tool_use", nil
		}
		var params struct {
			ThreadID string `json:"threadId"`
			TurnID   string `json:"turnId"`
			AuthMode string `json:"authMode"`
			Item     struct {
				Type string `json:"type"`
				Text string `json:"text"`
			} `json:"item"`
			Turn struct {
				ID     string `json:"id"`
				Status string `json:"status"`
				Error  *struct {
					Info json.RawMessage `json:"codexErrorInfo"`
				} `json:"error"`
			} `json:"turn"`
		}
		if json.Unmarshal(frame.Params, &params) != nil {
			return message, "", codexError("invalid app-server event")
		}
		if params.ThreadID != "" && params.ThreadID != s.thread {
			switch frame.Method {
			case "thread/closed", "thread/tokenUsage/updated":
				// These lifecycle/accounting notifications are broadcast to every
				// app-server connection. Another worker closing its own ephemeral
				// thread says nothing about this owned turn.
				continue
			default:
				return message, "", codexError("app-server event belongs to a different thread")
			}
		}
		switch frame.Method {
		case "account/updated":
			if params.AuthMode != "" && params.AuthMode != "chatgpt" {
				return message, "", codexError("the ChatGPT account changed; reconnect before continuing")
			}
		case "model/rerouted", "error", "thread/closed":
			return message, "", codexError("the app-server stopped or rerouted this turn; no fallback was accepted")
		case "thread/tokenUsage/updated":
			s.recordUsage(frame)
		case "item/completed":
			switch params.Item.Type {
			case "reasoning", "userMessage", "dynamicToolCall", "contextCompaction":
				continue
			case "agentMessage":
			default:
				return message, "", codexError("unexpected native tool activity; this turn was stopped")
			}
			if params.Item.Text != "" {
				size += len(params.Item.Text)
				if size > 1<<20 {
					return message, "", codexError("model output exceeded 1 MiB")
				}
				message.Content = append(message.Content, llm.TextBlock(params.Item.Text))
			}
		case "turn/completed":
			if params.Turn.ID != s.turn || params.Turn.Status != "completed" || params.Turn.Error != nil {
				return message, "", codexError("the Daybreak turn did not complete successfully; private diagnostics withheld")
			}
			if len(message.Content) == 0 {
				return message, "", codexError("the Daybreak turn returned no assistant content")
			}
			s.finished = true
			return message, "end_turn", nil
		}
	}
}

func (s *codexState) usageDelta() llm.Usage {
	u := llm.Usage{
		InputTokens:      max(0, s.totalUsage.InputTokens-s.sentUsage.InputTokens),
		OutputTokens:     max(0, s.totalUsage.OutputTokens-s.sentUsage.OutputTokens),
		CacheReadTokens:  max(0, s.totalUsage.CacheReadTokens-s.sentUsage.CacheReadTokens),
		CacheWriteTokens: max(0, s.totalUsage.CacheWriteTokens-s.sentUsage.CacheWriteTokens),
	}
	s.sentUsage = s.totalUsage
	u.Add(s.carriedUsage)
	s.carriedUsage = llm.Usage{}
	return u
}

func (s *codexState) close() {
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	_ = s.retire(ctx) // Best effort on final cleanup; never starts replacement work.
}

func (s *codexState) retire(ctx context.Context) error {
	if s.rpc == nil {
		return nil
	}
	rpc := s.rpc
	defer func() {
		s.drainUsage()
		s.rpc = nil
		rpc.close()
	}()
	var result struct{}
	if s.turn != "" && !s.finished {
		if err := rpc.call(ctx, "turn/interrupt", map[string]any{"threadId": s.thread, "turnId": s.turn}, &result); err != nil {
			return codexError("could not confirm the previous turn stopped; stop the local companion before retrying")
		}
		for !s.finished {
			select {
			case <-ctx.Done():
				return codexError("could not confirm the previous turn stopped; stop the local companion before retrying")
			case <-rpc.done:
				return codexError("lost confirmation that the previous turn stopped; stop the local companion before retrying")
			case frame := <-rpc.events:
				if frame.Method == "thread/tokenUsage/updated" {
					s.recordUsage(frame)
				}
				if frame.Method == "turn/completed" {
					var notification struct {
						ThreadID string `json:"threadId"`
						Turn     struct {
							ID     string `json:"id"`
							Status string `json:"status"`
						} `json:"turn"`
					}
					if json.Unmarshal(frame.Params, &notification) == nil && notification.ThreadID == s.thread &&
						notification.Turn.ID == s.turn &&
						slices.Contains([]string{"completed", "interrupted", "failed"}, notification.Turn.Status) {
						s.finished = true
					}
				}
			}
		}
	}
	if s.thread != "" {
		var unsubscribed struct {
			Status string `json:"status"`
		}
		if err := rpc.call(ctx, "thread/unsubscribe", map[string]any{"threadId": s.thread}, &unsubscribed); err != nil {
			return codexError("the previous turn stopped but thread cleanup failed; restart the local companion before continuing")
		}
		if unsubscribed.Status == "notLoaded" {
			return nil
		}
		if unsubscribed.Status != "unsubscribed" {
			return codexError("the previous turn stopped but its subscription changed unexpectedly")
		}
		for {
			select {
			case <-ctx.Done():
				return codexError("thread shutdown was not confirmed; restart the local companion before continuing")
			case <-rpc.done:
				return codexError("thread shutdown connection was lost; restart the local companion before continuing")
			case frame := <-rpc.events:
				if frame.Method == "thread/tokenUsage/updated" {
					s.recordUsage(frame)
				}
				if frame.Method == "thread/closed" {
					var closed struct {
						ThreadID string `json:"threadId"`
					}
					if json.Unmarshal(frame.Params, &closed) == nil && closed.ThreadID == s.thread {
						return nil
					}
				}
			}
		}
	}
	return nil
}

func (r *codexRPC) checkSafety(ctx context.Context) error {
	var response struct {
		Config struct {
			Provider    string                     `json:"model_provider"`
			BaseURL     string                     `json:"openai_base_url"`
			AccountURL  string                     `json:"chatgpt_base_url"`
			UnloadDelay *int64                     `json:"thread_unload_delay_secs"`
			MCP         map[string]json.RawMessage `json:"mcp_servers"`
			Features    map[string]json.RawMessage `json:"features"`
			Agents      struct {
				Enabled *bool `json:"enabled"`
			} `json:"agents"`
		} `json:"config"`
	}
	if err := r.call(ctx, "config/read", map[string]any{"includeLayers": false}, &response); err != nil {
		return err
	}
	config := response.Config
	if config.Provider != "openai" || config.BaseURL != codexlocal.InferenceURL || config.AccountURL != codexlocal.AccountURL ||
		config.UnloadDelay == nil || *config.UnloadDelay != 0 ||
		len(config.MCP) != 0 || config.Agents.Enabled == nil || *config.Agents.Enabled {
		return codexError("use the ARTEX companion with a dedicated Codex home and no inherited MCP servers")
	}
	if !bytes.Equal(bytes.TrimSpace(config.Features["code_mode_host"]), []byte("false")) {
		return codexError("the native code-mode host must be disabled without an in-process fallback override")
	}
	var codeMode struct {
		DirectOnly []string `json:"direct_only_tool_namespaces"`
	}
	if json.Unmarshal(config.Features["code_mode"], &codeMode) != nil ||
		!slices.Equal(codeMode.DirectOnly, []string{chatGPTNamespace}) {
		return codexError("ARTEX tools must be exposed directly; restart using the ARTEX companion")
	}
	for _, feature := range codexlocal.DisabledFeatures() {
		value := bytes.TrimSpace(config.Features[feature])
		if bytes.Equal(value, []byte("false")) {
			continue
		}
		var nested struct {
			Enabled *bool `json:"enabled"`
		}
		if json.Unmarshal(value, &nested) != nil || nested.Enabled == nil || *nested.Enabled {
			return codexError("native capability " + feature + " was not disabled; restart using the ARTEX companion")
		}
	}
	if !bytes.Equal(bytes.TrimSpace(config.Features["skip_host_skill_discovery"]), []byte("true")) {
		return codexError("host skill discovery must be disabled by the ARTEX companion")
	}
	return nil
}
