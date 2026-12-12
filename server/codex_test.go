package server

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/Autumn-27/artex/agent"
	"github.com/Autumn-27/artex/codexlocal"
	"github.com/Autumn-27/artex/db"
	"github.com/Autumn-27/norma/harness"
	"github.com/Autumn-27/norma/llm"
)

func TestCodexErrorsNeverRetryOrAdvanceTaskProvider(t *testing.T) {
	for _, streaming := range []bool{false, true} {
		t.Run(fmt.Sprint("streaming=", streaming), func(t *testing.T) {
			original := fmt.Errorf("recorded provider: %w", &agent.CodexError{Reason: "connection reset: insufficient_quota"})
			p := &scriptedLLMProvider{err: original}
			hooks := taskLLMStreamHooks{
				current: func(context.Context) (taskLLMSelection, error) {
					return taskLLMSelection{profileID: 11, provider: p,
						retry: agent.RetryConfig{StreamAttempts: 6}}, nil
				},
				exhaust: func(taskLLMSelection, error) (db.TaskLLMTransition, error) {
					t.Fatal("Codex failure advanced to another model/provider")
					return db.TaskLLMTransition{}, nil
				},
			}
			for range llmFailStreakThreshold + 1 {
				var err error
				if streaming {
					_, err = collectTaskLLMStream(streamTaskLLM(t.Context(), "codex-no-replay", llm.CompletionRequest{}, hooks))
				} else {
					_, _, _, err = completeTaskLLM(t.Context(), "codex-no-replay", llm.CompletionRequest{}, hooks)
				}
				if !errors.Is(err, original) || isRetryableStreamError(err) ||
					retryableWorkerModelError(harness.ReasonModelError, err) {
					t.Fatal("Codex error was swallowed or eligible for an unsafe replay")
				}
			}
			if p.calls != llmFailStreakThreshold+1 {
				t.Fatal("Codex continuation was submitted more than once per logical call")
			}
		})
	}
}

func TestCodexConnectionAndDiscoveryReachOnlyLocalCompanion(t *testing.T) {
	token := strings.Repeat("d6", 32)
	var hits atomic.Int32
	companion := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		if r.Header.Get("Authorization") != "Bearer "+token {
			t.Error("connection did not use the local capability")
		}
		http.Error(w, "synthetic private diagnostics "+token, http.StatusUnauthorized)
	}))
	defer companion.Close()
	s := &Server{}
	payload, _ := json.Marshal(map[string]any{
		"provider": "codex", "model": "gpt-6-sol", "api_key": token,
		"base_url": strings.Replace(companion.URL, "http://", "ws://", 1),
	})
	for _, handler := range []func(http.ResponseWriter, *http.Request){s.testLLM, s.pgListModels} {
		before := hits.Load()
		w := httptest.NewRecorder()
		handler(w, httptest.NewRequest(http.MethodPost, "/api/llm/test", bytes.NewReader(payload)))
		if hits.Load() != before+1 || w.Code != 200 || !strings.Contains(w.Body.String(), "could not connect") ||
			strings.Contains(w.Body.String(), token) || strings.Contains(w.Body.String(), "synthetic private diagnostics") {
			t.Fatal("local Codex was blocked by the HTTP-only guard, retried, or exposed private diagnostics")
		}
	}
}

func TestCodexProfileAPIKeepsKimiAndSecretsSeparate(t *testing.T) {
	skipWithoutDSN(t)
	m, err := NewManager(t.TempDir(), "")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { m.Close() })
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	s := New(ctx, m, t.TempDir(), t.TempDir(), t.TempDir())
	kimiID, err := m.pg.SaveProfile(&db.LLMProfile{
		Name: "synthetic Kimi alongside Codex", Format: "openai", Model: "k3", APIKey: "synthetic-kimi-key",
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { m.pg.Exec("DELETE FROM llm_profiles WHERE id=$1", kimiID) })
	token := strings.Repeat("c5", 32)
	body := map[string]any{
		"name": "synthetic Codex API", "format": "codex", "model": "gpt-6-sol",
		"base_url": codexlocal.DefaultURL, "api_key": token, "pool_exclude": false,
	}
	save := func() *httptest.ResponseRecorder {
		t.Helper()
		data, err := json.Marshal(body)
		if err != nil {
			t.Fatal(err)
		}
		w := httptest.NewRecorder()
		s.pgSaveProfile(w, httptest.NewRequest(http.MethodPost, "/api/llm/profiles", bytes.NewReader(data)))
		return w
	}
	w := save()
	var result struct {
		ID int64 `json:"id"`
	}
	if w.Code != 200 || json.Unmarshal(w.Body.Bytes(), &result) != nil || result.ID == 0 {
		t.Fatalf("local Codex profile save failed (%d): %s", w.Code, w.Body.String())
	}
	t.Cleanup(func() { m.pg.Exec("DELETE FROM llm_profiles WHERE id=$1", result.ID) })
	stored, err := m.pg.ProfileByID(result.ID)
	if err != nil || stored == nil || !stored.PoolExclude || stored.IsDefault {
		t.Fatal("Codex selected itself or entered implicit failover")
	}
	kimi, _ := m.pg.ProfileByID(kimiID)
	if kimi == nil || kimi.Model != "k3" || kimi.APIKey != "synthetic-kimi-key" {
		t.Fatal("adding Codex changed Kimi")
	}
	previousActive, err := m.pg.ActiveProfile()
	if err != nil {
		t.Fatal(err)
	}
	poolEnabled := m.LLMPoolEnabled()
	t.Cleanup(func() {
		m.SetLLMPoolEnabled(poolEnabled)
		if previousActive != nil {
			m.pg.SetActiveProfile(previousActive.ID)
		} else {
			m.pg.Exec("UPDATE llm_profiles SET is_default=false WHERE id=$1", result.ID)
		}
	})
	if err := m.pg.SetActiveProfile(result.ID); err != nil {
		t.Fatal(err)
	}
	if err := m.SetLLMPoolEnabled(true); err != nil {
		t.Fatal(err)
	}
	kimiConfig := agent.ConfigFrom(kimi.Format, kimi.Model, kimi.BaseURL, kimi.APIKey, "")
	if pool := s.poolChain(kimiID, &scriptedLLMProvider{}, kimiConfig); pool != nil {
		for _, member := range pool.Members() {
			if member.ID == result.ID {
				t.Fatal("active Codex entered a pinned Kimi profile's implicit failover chain")
			}
		}
	}
	if s.poolChain(result.ID, nil, agent.Config{Format: agent.FormatCodex}) != nil {
		t.Fatal("active Codex accepted implicit provider fallback")
	}
	list := httptest.NewRecorder()
	s.pgListProfiles(list, httptest.NewRequest(http.MethodGet, "/api/llm/profiles", nil))
	if list.Code != 200 || strings.Contains(list.Body.String(), token) ||
		strings.Contains(list.Body.String(), codexlocal.Prefix) || !strings.Contains(list.Body.String(), codexlocal.KeyHint) {
		t.Fatal("profiles list exposed a capability or lost the public connection hint")
	}
	body["id"], body["api_key"], body["name"] = result.ID, "", "edited synthetic Codex API"
	if got := save(); got.Code != 200 {
		t.Fatal("saved local connection could not be edited without reentering its token")
	}
	body["format"], body["base_url"] = "openai", "https://api.example.invalid/v1"
	if got := save(); got.Code != 400 {
		t.Fatal("local capability survived a provider/endpoint change without reentry")
	}
	body["format"], body["base_url"], body["api_key"], body["proxy"] =
		"codex", codexlocal.DefaultURL, token, "http://localhost:9090"
	if got := save(); got.Code != 400 {
		t.Fatal("Codex API accepted a capability over a proxy")
	}
}

func TestCodexModelRouteDoesNotOpenGeneralPrivateEndpoints(t *testing.T) {
	s := &Server{}
	for _, endpoint := range []string{"ws://127.0.0.1:8805", "ws://host.docker.internal:8805"} {
		if err := s.checkModelRoute(t.Context(), agent.ConfigFrom("codex", "", endpoint, "", "")); err != nil {
			t.Fatal(err)
		}
	}
	for _, endpoint := range []string{"ws://example.com:8805", "ws://127.0.0.1:8805/private", "http://127.0.0.1:8805"} {
		if err := s.checkModelRoute(t.Context(), agent.ConfigFrom("codex", "", endpoint, "", "")); err == nil {
			t.Fatal("unsafe Codex route accepted")
		}
	}
	if err := s.checkModelRoute(t.Context(), agent.ConfigFrom("codex", "", "ws://127.0.0.1:8805", "", "http://localhost:9090")); err == nil {
		t.Fatal("Codex capability allowed through a proxy")
	}
}
