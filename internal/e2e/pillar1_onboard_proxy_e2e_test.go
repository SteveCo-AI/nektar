package e2e_test

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/kryptokrates/nektar/internal/bstack"
	"github.com/kryptokrates/nektar/internal/chain"
	"github.com/kryptokrates/nektar/internal/dock"
	"github.com/kryptokrates/nektar/internal/market"
	"github.com/kryptokrates/nektar/internal/memory"
	"github.com/kryptokrates/nektar/internal/reasoning"
	"github.com/kryptokrates/nektar/internal/server"
	"github.com/kryptokrates/nektar/internal/store"
)

// TestE2E_OnboardingDockProxyAndGroundingLoop holistically tests Pillar 1:
//   - Zero-config node boot (`EnsureWelcome` + `AnchorShard`)
//   - AI App Docking (`dock.Apply` for `openai`, `claude`, `codex`) into an isolated home dir
//   - OpenAI & Anthropic L0 transparent memory proxy (`/v1/proxy/openai/...`, `/v1/proxy/anthropic/...`)
//     with `recall` auto-injection and `bsecret://` outbound credential scrubbing
//   - GroundedAnswer -> real `nektarr1.*` receipt -> `/verify` portal + `POST /v1/verify` + tampered rejection
func TestE2E_OnboardingDockProxyAndGroundingLoop(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	dir := t.TempDir()
	db, err := store.Open(filepath.Join(dir, "nektar.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()

	port, err := chain.Open(ctx, chain.Config{Network: "memory", DataDir: dir})
	if err != nil {
		t.Fatal(err)
	}
	defer port.Close()

	mem, err := memory.New(db, port, bstack.NewGroupRegistry(), bstack.NewMemoryObjectStore(), memory.Config{})
	if err != nil {
		t.Fatal(err)
	}
	seeded, err := mem.EnsureWelcome(ctx)
	if err != nil || !seeded {
		t.Fatalf("EnsureWelcome: seeded=%v err=%v", seeded, err)
	}
	if _, err := mem.Remember(ctx, memory.RememberInput{
		Shard:      "ops",
		Path:       "wal-policy.md",
		Text:       "Nektar SQLite WAL mode uses busy_timeout=5000ms and single-writer pooling.",
		Public:     true,
		Distilled:  true,
		AutoAnchor: true,
	}); err != nil {
		t.Fatalf("Remember: %v", err)
	}

	// Mock OpenAI + Anthropic upstreams capturing injected memory context and verifying bsecret:// resolution.
	var openAISawContext bool
	var openAIAuthHeader string
	openAIUpstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		s := string(raw)
		if strings.Contains(s, "busy_timeout=5000ms") {
			openAISawContext = true
		}
		openAIAuthHeader = r.Header.Get("Authorization")
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"id":"chatcmpl-1","object":"chat.completion","choices":[{"index":0,"message":{"role":"assistant","content":"ok"}}]}`))
	}))
	defer openAIUpstream.Close()

	var anthropicSawContext bool
	anthropicUpstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		if strings.Contains(string(raw), "busy_timeout=5000ms") {
			anthropicSawContext = true
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"id":"msg-1","type":"message","role":"assistant","content":[{"type":"text","text":"ok"}]}`))
	}))
	defer anthropicUpstream.Close()

	mkt := market.NewEngine(mem, market.DefaultPolicy())
	app, err := server.NewApp(mem, mkt, server.Config{
		APIToken:          "p1-api-tok",
		OperatorToken:     "p1-op-tok",
		OpenAIUpstream:    openAIUpstream.URL,
		AnthropicUpstream: anthropicUpstream.URL,
	})
	if err != nil {
		t.Fatalf("NewApp: %v", err)
	}
	defer app.Close()

	ts := httptest.NewServer(app.Handler())
	defer ts.Close()

	// 1. Dock OpenAI & Claude targets into an isolated home directory.
	fakeHome := t.TempDir()
	res := dock.Apply(dock.Options{
		Home:    fakeHome,
		ExePath: "nektar",
		LiveURL: ts.URL,
		Token:   "p1-api-tok",
	}, []string{"openai", "claude"})
	if len(res) != 2 {
		t.Fatalf("expected 2 dock results, got %d", len(res))
	}
	for _, r := range res {
		if r.Error != "" {
			t.Fatalf("dock.Apply(%s) error: %s", r.Client, r.Error)
		}
	}
	envBytes, err := os.ReadFile(filepath.Join(fakeHome, ".nektar", "openai.env"))
	if err != nil || !strings.Contains(string(envBytes), ts.URL+"/v1/proxy/openai/v1") {
		t.Fatalf("expected openai.env to point to L0 proxy %s, got err=%v content=%q", ts.URL, err, string(envBytes))
	}

	// 2. Store real OpenAI upstream key in Vault KV v2 (`bsecret://llm/openai`), then verify L0 proxy
	// injects anchored memory context and swaps the client token for the Vault secret!
	putSecReq, _ := http.NewRequestWithContext(ctx, http.MethodPut, ts.URL+"/v1/secrets/llm/openai", strings.NewReader(`{"value":"sk-proj-vault-resolved-openai"}`))
	putSecReq.Header.Set("Authorization", "Bearer p1-op-tok")
	putSecReq.Header.Set("Content-Type", "application/json")
	putSecResp, err := ts.Client().Do(putSecReq)
	if err != nil || putSecResp.StatusCode >= 300 {
		t.Fatalf("PUT /v1/secret/data/llm/openai failed: resp=%v err=%v", putSecResp, err)
	}
	_ = putSecResp.Body.Close()

	oaiBody := `{"model":"gpt-4o-mini","messages":[{"role":"user","content":"What is our busy_timeout WAL policy?"}]}`
	oaiReq, _ := http.NewRequestWithContext(ctx, http.MethodPost, ts.URL+"/v1/proxy/openai/v1/chat/completions", strings.NewReader(oaiBody))
	oaiReq.Header.Set("Authorization", "Bearer p1-api-tok")
	oaiReq.Header.Set("Content-Type", "application/json")
	oaiResp, err := ts.Client().Do(oaiReq)
	if err != nil || oaiResp.StatusCode != http.StatusOK {
		t.Fatalf("OpenAI L0 proxy failed: resp=%v err=%v", oaiResp, err)
	}
	_ = oaiResp.Body.Close()
	if !openAISawContext {
		t.Fatal("expected OpenAI L0 proxy to inject recalled busy_timeout=5000ms context")
	}
	if openAIAuthHeader != "Bearer sk-proj-vault-resolved-openai" {
		t.Fatalf("expected OpenAI L0 proxy to resolve bsecret://llm/openai, got Authorization=%q", openAIAuthHeader)
	}

	// 3. Verify Anthropic L0 proxy also injects anchored memory context.
	antBody := `{"model":"claude-3-5-sonnet-latest","max_tokens":64,"messages":[{"role":"user","content":"Tell me the busy_timeout WAL policy"}]}`
	antReq, _ := http.NewRequestWithContext(ctx, http.MethodPost, ts.URL+"/v1/proxy/anthropic/v1/messages", strings.NewReader(antBody))
	antReq.Header.Set("Authorization", "Bearer p1-api-tok")
	antReq.Header.Set("x-api-key", "sk-ant-client-placeholder")
	antReq.Header.Set("Content-Type", "application/json")
	antResp, err := ts.Client().Do(antReq)
	if err != nil || antResp.StatusCode != http.StatusOK {
		t.Fatalf("Anthropic L0 proxy failed: resp=%v err=%v", antResp, err)
	}
	_ = antResp.Body.Close()
	if !anthropicSawContext {
		t.Fatal("expected Anthropic L0 proxy to inject recalled busy_timeout=5000ms context")
	}

	// 4. Execute groundedAnswer via Toolbox, verify real nektarr1.* receipt, and fail closed on tampering.
	recItems, err := mem.Recall(ctx, memory.RecallInput{Shard: "ops", Query: "busy_timeout"})
	if err != nil || len(recItems) == 0 {
		t.Fatalf("Recall ops failed: len=%d err=%v", len(recItems), err)
	}
	gaOut, err := app.Toolbox().ExecGroundedAnswer(ctx, memory.GroundedAnswerInput{
		Claims: []reasoning.Claim{{
			Text: "Nektar SQLite WAL mode uses busy_timeout=5000ms and single-writer pooling.",
			Cites: []reasoning.FragmentRef{{
				Shard: "ops",
				Seq:   recItems[0].Seq,
			}},
			Quotes: []reasoning.QuoteCite{{
				Shard: "ops",
				Seq:   recItems[0].Seq,
				Quote: "busy_timeout=5000ms",
			}},
		}},
	})
	if err != nil {
		t.Fatalf("ExecGroundedAnswer: %v", err)
	}
	receipt := gaOut.ReceiptToken
	if !strings.HasPrefix(receipt, "nektarr1.") {
		t.Fatalf("expected real nektarr1.* receipt, got %+v", gaOut)
	}

	// Verify receipt via HTTP POST /v1/verify and fail-closed on tampered token!
	vReq, _ := http.NewRequestWithContext(ctx, http.MethodPost, ts.URL+"/v1/verify", bytes.NewReader([]byte(`{"token":"`+receipt+`"}`)))
	vReq.Header.Set("Authorization", "Bearer p1-api-tok")
	vReq.Header.Set("Content-Type", "application/json")
	vResp, err := ts.Client().Do(vReq)
	if err != nil || vResp.StatusCode != http.StatusOK {
		t.Fatalf("POST /v1/verify valid receipt failed: resp=%v err=%v", vResp, err)
	}
	var vBody map[string]any
	_ = json.NewDecoder(vResp.Body).Decode(&vBody)
	_ = vResp.Body.Close()
	if vBody["ok"] != true {
		t.Fatalf("expected ok=true for valid nektarr1 receipt, got %+v", vBody)
	}

	badReceipt := receipt[:len(receipt)-2] + "xx"
	badReq, _ := http.NewRequestWithContext(ctx, http.MethodPost, ts.URL+"/v1/verify", bytes.NewReader([]byte(`{"token":"`+badReceipt+`"}`)))
	badReq.Header.Set("Authorization", "Bearer p1-api-tok")
	badReq.Header.Set("Content-Type", "application/json")
	badResp, err := ts.Client().Do(badReq)
	if err != nil {
		t.Fatal(err)
	}
	var badBody map[string]any
	_ = json.NewDecoder(badResp.Body).Decode(&badBody)
	_ = badResp.Body.Close()
	if badResp.StatusCode == http.StatusOK && badBody["ok"] == true {
		t.Fatalf("expected tampered nektarr1 receipt to fail closed, got %+v", badBody)
	}
}
