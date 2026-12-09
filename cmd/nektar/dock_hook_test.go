package main

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/kryptokrates/nektar/internal/server"
)

func TestHookPrefetchFailOpenFastBudget(t *testing.T) {
	// Simulate a stalled/cold-loading daemon taking 2s — hook prefetch must abort within ~250ms
	// so Claude Code's UserPromptSubmit hook never delays first token!
	slow := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case <-time.After(2 * time.Second):
			w.WriteHeader(http.StatusOK)
		case <-r.Context().Done():
		}
	}))
	defer slow.Close()

	t.Setenv("NEKTAR_HOOK_PREFETCH_TIMEOUT_MS", "150")
	t0 := time.Now()
	_, err := callLiveToolWithTimeout(&server.DaemonInfo{URL: slow.URL}, "recall", map[string]any{"query": "hello"}, hookPrefetchTimeout())
	elapsed := time.Since(t0)
	if err == nil {
		t.Fatal("expected timeout error from slow daemon")
	}
	if elapsed > 600*time.Millisecond {
		t.Fatalf("hook prefetch took %s (>600ms budget); would stall Claude Code first token", elapsed)
	}
}

func TestHookClientAutoDetectionAndCursorProtocol(t *testing.T) {
	if got := detectHookClient("auto", []byte(`{"hook_event":"beforeSubmitPrompt","conversation_id":"c1","prompt":"hello"}`)); got != "cursor" {
		t.Fatalf("expected cursor auto-detection, got %q", got)
	}
	if got := detectHookClient("auto", []byte(`{"hook_event_name":"AfterAgent","response":"ok"}`)); got != "gemini" {
		t.Fatalf("expected gemini auto-detection, got %q", got)
	}
	if got := detectHookClient("codex", []byte(`{"prompt":"hello"}`)); got != "codex" {
		t.Fatalf("expected explicit codex client, got %q", got)
	}

	// Spin up a mock daemon that records X-Nektar-Client header and returns 1 recalled fragment.
	var seenClient atomic.Value
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v1/health":
			_, _ = w.Write([]byte(`{"ok":true}`))
		case "/v1/tools/recall":
			seenClient.Store(r.Header.Get("X-Nektar-Client"))
			_ = json.NewEncoder(w).Encode(map[string]any{
				"items": []map[string]any{
					{"shard": "ops", "seq": 1, "text": "Postgres runs on port 5432."},
				},
			})
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer ts.Close()

	dir := t.TempDir()
	daemonMeta, _ := json.Marshal(server.DaemonInfo{PID: os.Getpid(), URL: ts.URL})
	if err := os.WriteFile(filepath.Join(dir, "daemon.json"), daemonMeta, 0o600); err != nil {
		t.Fatal(err)
	}

	// 1. Cursor beforeSubmitPrompt MUST output valid JSON {"continue":true} and propagate X-Nektar-Client: cursor!
	var curOut bytes.Buffer
	err := runHookPrefetchBytes(dir, "cursor", []byte(`{"hook_event":"beforeSubmitPrompt","prompt":"what port is postgres?"}`), false, &curOut)
	if err != nil {
		t.Fatalf("cursor prefetch err: %v", err)
	}
	var curResp map[string]any
	if uErr := json.Unmarshal(curOut.Bytes(), &curResp); uErr != nil || curResp["continue"] != true {
		t.Fatalf("cursor beforeSubmitPrompt must emit {\"continue\":true}, got: %q (err=%v)", curOut.String(), uErr)
	}
	if seenClient.Load() != "cursor" {
		t.Fatalf("expected X-Nektar-Client=cursor header, got %v", seenClient.Load())
	}

	// 2. Codex UserPromptSubmit emits compact memory bullets and propagates X-Nektar-Client: codex!
	var codexOut bytes.Buffer
	err = runHookPrefetchBytes(dir, "codex", []byte(`{"prompt":"what port is postgres?"}`), false, &codexOut)
	if err != nil {
		t.Fatalf("codex prefetch err: %v", err)
	}
	if !strings.Contains(codexOut.String(), "[ops:1] Postgres runs on port 5432.") {
		t.Fatalf("codex prefetch expected compact memory bullet, got: %q", codexOut.String())
	}
	if seenClient.Load() != "codex" {
		t.Fatalf("expected X-Nektar-Client=codex header, got %v", seenClient.Load())
	}
}

func TestHookVerifyReceiptCursorObservationalAndCodexError(t *testing.T) {
	fakeTok := "nektarr1.AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA"
	// Point at a blocking file as dataDir so offline verification fails cleanly.
	blockingFile := filepath.Join(t.TempDir(), "not-a-dir")
	if err := os.WriteFile(blockingFile, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}

	// Cursor afterAgentResponse is observational: warns to stderr and returns nil (never breaks Cursor JSON parser).
	var curStdout, curStderr bytes.Buffer
	err := runHookVerifyReceipt(hookVerifyInput{
		DataDir:    blockingFile,
		Client:     "cursor",
		StdinBytes: []byte(`{"hook_event":"afterAgentResponse","response":"receipt: ` + fakeTok + `"}`),
		Stdout:     &curStdout,
		Stderr:     &curStderr,
	})
	if err != nil {
		t.Fatalf("cursor afterAgentResponse must not return error, got: %v", err)
	}
	if curStdout.Len() != 0 {
		t.Fatalf("cursor afterAgentResponse must keep stdout empty, got: %q", curStdout.String())
	}
	if !strings.Contains(curStderr.String(), "receipt verification failed") {
		t.Fatalf("expected cursor stderr diagnostic, got: %q", curStderr.String())
	}

	// Claude Stop hook emits JSON {"decision":"block", "reason": "..."}.
	var claudeStdout, claudeStderr bytes.Buffer
	err = runHookVerifyReceipt(hookVerifyInput{
		DataDir:    blockingFile,
		Client:     "claude",
		StdinBytes: []byte(`{"last_assistant_message":"receipt: ` + fakeTok + `"}`),
		Stdout:     &claudeStdout,
		Stderr:     &claudeStderr,
	})
	if err != nil {
		t.Fatalf("claude Stop block returns nil after JSON output, got: %v", err)
	}
	var blockResp map[string]any
	if uErr := json.Unmarshal(claudeStdout.Bytes(), &blockResp); uErr != nil || blockResp["decision"] != "block" {
		t.Fatalf("expected claude block JSON, got: %q (err=%v)", claudeStdout.String(), uErr)
	}
}

func TestMarketEnabledByDefault(t *testing.T) {
	t.Setenv("NEKTAR_ENABLE_MARKET", "")
	t.Setenv("NEKTAR_TOOL_PROFILE", "")

	if !envMarketEnabled() {
		t.Fatal("expected envMarketEnabled() to default to true")
	}
	if got := resolveDefaultToolProfile(envMarketEnabled()); got != "agent" {
		t.Fatalf("expected default tool profile 'agent', got %q", got)
	}
	serveOpts, err := parseServeFlags(nil)
	if err != nil {
		t.Fatalf("parseServeFlags: %v", err)
	}
	if !serveOpts.enableMarket {
		t.Fatal("expected `nektar serve` to enable market by default")
	}
	upCfg, err := parseUpFlags(nil)
	if err != nil {
		t.Fatalf("parseUpFlags: %v", err)
	}
	if !upCfg.opts.EnableMarket {
		t.Fatal("expected `nektar up` to enable market by default")
	}

	// Explicit opt-out still works when NEKTAR_ENABLE_MARKET=0 or --enable-market=false.
	t.Setenv("NEKTAR_ENABLE_MARKET", "0")
	if envMarketEnabled() {
		t.Fatal("expected NEKTAR_ENABLE_MARKET=0 to disable market")
	}
	if got := resolveDefaultToolProfile(envMarketEnabled()); got != "memory" {
		t.Fatalf("expected memory profile when market explicitly disabled, got %q", got)
	}
}

func TestExperimentalZKDisabledByDefault(t *testing.T) {
	t.Setenv("NEKTAR_ENABLE_ZK", "")

	if envZKEnabled() {
		t.Fatal("expected envZKEnabled() to default to false")
	}
	serveOpts, err := parseServeFlags(nil)
	if err != nil {
		t.Fatalf("parseServeFlags: %v", err)
	}
	if serveOpts.enableZK {
		t.Fatal("expected `nektar serve` to disable experimental ZK by default")
	}
	upCfg, err := parseUpFlags(nil)
	if err != nil {
		t.Fatalf("parseUpFlags: %v", err)
	}
	if upCfg.opts.EnableZK {
		t.Fatal("expected `nektar up` to disable experimental ZK by default")
	}
	eng, err := buildZKEngineFromEnv(t.TempDir(), "testnet")
	if err != nil {
		t.Fatalf("buildZKEngineFromEnv: %v", err)
	}
	if eng.Enabled() || !eng.Status().Experimental {
		t.Fatalf("expected default ZK engine disabled & marked experimental, got %+v", eng.Status())
	}

	// Explicit opt-in via NEKTAR_ENABLE_ZK=1 or --enable-zk enables experimental ZK.
	t.Setenv("NEKTAR_ENABLE_ZK", "1")
	if !envZKEnabled() {
		t.Fatal("expected NEKTAR_ENABLE_ZK=1 to enable experimental ZK")
	}
	engOn, err := buildZKEngineFromEnv(t.TempDir(), "testnet")
	if err != nil {
		t.Fatalf("buildZKEngineFromEnv(enabled): %v", err)
	}
	if !engOn.Enabled() {
		t.Fatal("expected ZK engine enabled when NEKTAR_ENABLE_ZK=1")
	}
}
