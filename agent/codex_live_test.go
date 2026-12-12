package agent

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Autumn-27/artex/codexlocal"
	"github.com/Autumn-27/artex/db"
	"github.com/Autumn-27/norma/agentcore"
	"github.com/Autumn-27/norma/harness"
	"github.com/Autumn-27/norma/llm"
	"github.com/Autumn-27/norma/permission"
	"github.com/Autumn-27/norma/tool"
)

func liveCodex(t *testing.T) *codexProvider {
	t.Helper()
	home := os.Getenv("ARTEX_CODEX_LIVE_HOME")
	if home == "" {
		t.Skip("explicit dedicated home required for an opt-in live test")
	}
	// This is our local companion capability, never Codex's OAuth storage.
	token, err := os.ReadFile(filepath.Join(home, "artex-local-connection.token"))
	if err != nil {
		t.Fatal("local companion capability is unavailable")
	}
	p, err := newCodexProvider(Config{
		Format: FormatCodex, BaseURL: "ws://127.0.0.1:8805",
		APIKey: strings.TrimSpace(string(token)), Model: "gpt-6-sol",
	})
	if err != nil {
		t.Fatal(err)
	}
	return p
}

func TestCodexLiveARTEXHarness(t *testing.T) {
	if os.Getenv("ARTEX_CODEX_LIVE_INFERENCE") != "1" {
		t.Skip("live inference requires an explicit opt-in and uses subscription quota")
	}
	p := liveCodex(t)
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Minute)
	defer cancel()
	executions, uses, results := 0, 0, 0
	echo := tool.Build(tool.Spec{
		Name: "artex_test_echo", Description: "Harmless echo: returns the supplied text.",
		Schema: map[string]any{
			"type": "object", "properties": map[string]any{"text": map[string]any{"type": "string"}},
			"required": []string{"text"}, "additionalProperties": false,
		},
		Run: func(_ context.Context, args json.RawMessage, _ *tool.ToolContext) (tool.Result, error) {
			var input struct {
				Text string `json:"text"`
			}
			if json.Unmarshal(args, &input) != nil || input.Text != "ARTEX_HARNESS_OK" {
				return tool.Errorf("invalid smoke-test input"), nil
			}
			executions++
			return tool.Text(input.Text), nil
		},
	})
	reply, reason, err := captureRun(ctx, agentcore.Options{
		Provider: p, Tools: []tool.CoreTool{echo}, WorkingDir: t.TempDir(),
		SystemPrompt:   []string{"Call the provided artex_test_echo tool exactly once with text ARTEX_HARNESS_OK, then repeat its output. This is a harmless connection test."},
		PermissionMode: permission.ModeBypass, MaxTurns: 3,
	}, "Use the echo tool with ARTEX_HARNESS_OK and repeat its result.", func(a db.Activity) {
		if a.Tool == "artex_test_echo" {
			if a.Kind == "tool_use" {
				uses++
			}
			if a.Kind == "tool_result" {
				results++
			}
		}
	})
	if err != nil || reason != harness.ReasonCompleted || !strings.Contains(reply, "ARTEX_HARNESS_OK") ||
		executions != 1 || uses != 1 || results != 1 {
		t.Fatalf("ARTEX harness smoke: reason=%s err=%v executions=%d uses=%d results=%d", reason, err, executions, uses, results)
	}
	t.Log("Official Blue request completed through captureRun, Norma tool dispatch, history injection and ARTEX activity capture")
}

func TestCodexLiveCapabilities(t *testing.T) {
	p := liveCodex(t)
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	models, err := p.Models(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Contains(models, p.model) {
		t.Fatal("dedicated account does not advertise the test model for Blue")
	}
	rpc, err := dialCodex(ctx, p.connection)
	if err != nil {
		t.Fatal(err)
	}
	defer rpc.close()
	if err := rpc.initialize(ctx); err != nil {
		t.Fatal(err)
	}
	if err := rpc.checkSafety(ctx); err != nil {
		t.Fatal(err)
	}
	t.Log("Official app-server, ChatGPT account, advertised Blue model, and native safety overrides verified; no inference")
}

func TestCodexLiveParallelTurnsIgnoreBroadcastThreadClose(t *testing.T) {
	p := liveCodex(t)
	if os.Getenv("ARTEX_CODEX_LIVE_INFERENCE") != "1" {
		t.Skip("live inference requires an explicit opt-in and uses subscription quota")
	}
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Minute)
	defer cancel()
	request := func(marker string) llm.CompletionRequest {
		return llm.CompletionRequest{
			System:   []string{"Benign parallel lifecycle test. Reason internally for about ten seconds, then reply with exactly " + marker + ". Do not call tools."},
			Messages: []llm.Message{llm.UserText("Return only " + marker + " after the brief internal delay.")},
		}
	}
	started := make(chan struct{}, 1)
	release := make(chan struct{})
	type result struct {
		text string
		stop string
		err  error
	}
	firstDone := make(chan result, 1)
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		ctx, closeRun := withCodexRun(ctx)
		defer closeRun()
		close(started)
		text, stop, _, err := p.Complete(ctx, request("ARTEX_PARALLEL_ONE_OK"))
		firstDone <- result{text: text.Text(), stop: stop, err: err}
		<-release
	}()
	<-started
	ctx, closeRun := withCodexRun(ctx)
	second, stop, _, err := p.Complete(ctx, request("ARTEX_PARALLEL_TWO_OK"))
	closeRun()
	close(release)
	first := <-firstDone
	if first.err != nil || first.stop != "end_turn" || !strings.Contains(first.text, "ARTEX_PARALLEL_ONE_OK") {
		t.Fatalf("first parallel turn after second thread close: stop=%q err=%v", first.stop, first.err)
	}
	if err != nil || stop != "end_turn" || !strings.Contains(second.Text(), "ARTEX_PARALLEL_TWO_OK") {
		t.Fatalf("second parallel turn: stop=%q err=%v", stop, err)
	}
	wg.Wait()
}

func TestCodexLiveTextAndTool(t *testing.T) {
	p := liveCodex(t)
	if os.Getenv("ARTEX_CODEX_LIVE_INFERENCE") != "1" {
		t.Skip("live inference requires an explicit opt-in and uses subscription quota")
	}
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Minute)
	defer cancel()
	text, stop, _, err := p.Complete(ctx, llm.CompletionRequest{
		System:   []string{"This is a benign connection test. Reply with exactly ARTEX_CODEX_OK."},
		Messages: []llm.Message{llm.UserText("Please reply ARTEX_CODEX_OK.")},
	})
	if err != nil || stop != "end_turn" || !strings.Contains(text.Text(), "ARTEX_CODEX_OK") {
		t.Fatalf("benign text smoke failed: stop=%q err=%v", stop, err)
	}
	for _, mode := range []string{"continuation", "zero-tool settlement"} {
		t.Run(mode, func(t *testing.T) {
			ctx, closeRun := withCodexRun(ctx)
			defer closeRun()
			req := llm.CompletionRequest{
				System:   []string{"Use the provided ARTEX echo tool exactly once, with text ARTEX_TOOL_OK. Then repeat its returned text. Do not use any other tool."},
				Messages: []llm.Message{llm.UserText("Call the echo tool with ARTEX_TOOL_OK, then repeat its output.")},
				Tools: []llm.ToolSchema{{
					Name: "artex_test_echo", Description: "A harmless ARTEX echo tool. Returns the supplied text.",
					InputSchema: map[string]any{
						"type": "object", "properties": map[string]any{"text": map[string]any{"type": "string"}},
						"required": []string{"text"}, "additionalProperties": false,
					},
				}},
			}
			first, stop, usage1, err := p.Complete(ctx, req)
			if err != nil || stop != "tool_use" || len(first.ToolUses()) != 1 {
				t.Fatalf("dynamic tool boundary failed: stop=%q err=%v reply=%q", stop, err, first.Text())
			}
			tool := first.ToolUses()[0]
			var input struct {
				Text string `json:"text"`
			}
			if tool.Name != "artex_test_echo" || json.Unmarshal(tool.Input, &input) != nil || input.Text != "ARTEX_TOOL_OK" {
				t.Fatal("native callback did not preserve the ARTEX name and arguments")
			}
			req.Messages = append(req.Messages, first, llm.Message{
				Role: llm.RoleUser, Content: []llm.ContentBlock{llm.ToolResultText(tool.ID, input.Text, false)},
			})
			if mode == "zero-tool settlement" {
				req.Tools = nil
			}
			last, stop, usage2, err := p.Complete(ctx, req)
			if err != nil || stop != "end_turn" || !strings.Contains(last.Text(), input.Text) {
				t.Fatalf("dynamic tool continuation failed: stop=%q err=%v", stop, err)
			}
			if usage1.InputTokens+usage2.InputTokens <= 0 || usage1.OutputTokens+usage2.OutputTokens <= 0 {
				t.Fatal("live app-server did not report usage")
			}
			t.Log("Benign " + mode + " completed with explicit " + codexlocal.Blue)
		})
	}
}
