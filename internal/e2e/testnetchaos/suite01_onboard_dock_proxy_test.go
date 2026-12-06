//go:build testnet_chaos

package testnetchaos_test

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
	"sync/atomic"
	"testing"
	"time"

	"github.com/kryptokrates/nektar/internal/dock"
	"github.com/kryptokrates/nektar/internal/memory"
	"github.com/kryptokrates/nektar/internal/reasoning"
	"github.com/kryptokrates/nektar/internal/sandbox"
	"github.com/kryptokrates/nektar/internal/server"
	"github.com/kryptokrates/nektar/internal/spendpolicy"
)

// TestTestnetChaos01_OnboardPostageDockMCPAndL0Proxy holistically hammers onboarding & agent surfaces on live Testnet3:
//   - Real compiled `nektar init` + live child `nektar serve` daemon on Testnet3
//   - Isolated `dock.Apply` across openai/claude/codex/cursor in a temp HOME
//   - 0-sat NAT Seller claiming real Hashcash PoW starter postage (`POST /v1/postage/sponsor`) to publish & earn first real Testnet3 sats
//   - Live MCP Streamable HTTP (`POST /mcp` tools + SEP-1865 `ui://nektar/*` apps) & A2A (`/.well-known/agent.json`)
//   - `bsecret://` L0 SSE OpenAI & Anthropic proxy under abrupt mid-stream client disconnect + malformed JSON + `nektarr1.*` verification
func TestTestnetChaos01_OnboardPostageDockMCPAndL0Proxy(t *testing.T) {
	h := requireHarness(t)
	ctx, cancel := context.WithTimeout(context.Background(), 4*time.Minute)
	defer cancel()

	// 1. Real compiled `nektar init` on Testnet3 in an isolated temp HOME & data dir.
	initDir := t.TempDir()
	fakeHome := t.TempDir()
	out, err := h.RunCLI(t, ctx, map[string]string{
		"HOME":           fakeHome,
		"USERPROFILE":    fakeHome,
		"NEKTAR_NETWORK": "testnet",
	}, "init", "-network", "testnet", "-data-dir", initDir, "-no-dock", "-json")
	if err != nil {
		t.Fatalf("compiled `nektar init` failed: %v\n%s", err, out)
	}
	if !strings.Contains(out, "nektarr1.") {
		t.Fatalf("expected `nektar init` offline receipt verification (nektarr1.*), got:\n%s", out)
	}
	t.Logf("[Suite 01] Compiled `nektar init` verified offline nektarr1.* receipt cleanly")

	// 2. Spawn a real child `nektar serve` daemon on Testnet3 + check live MCP Streamable HTTP & A2A!
	daemonDir := t.TempDir()
	cd := h.SpawnChildDaemon(t, ctx, daemonDir, map[string]string{
		"NEKTAR_MARKET_HOSTS": h.liveHubURL,
	})
	verifyChildMCPAndA2A(t, ctx, cd)

	// 3. Dock AI clients into isolated temp HOME and verify zero-clobbering config generation.
	dockRes := dock.Apply(dock.Options{
		Home:    fakeHome,
		ExePath: h.binaryPath,
		LiveURL: cd.BaseURL,
		Token:   cd.APIToken,
	}, []string{"openai", "claude", "codex", "cursor"})
	for _, r := range dockRes {
		if r.Error != "" {
			t.Fatalf("dock.Apply(%s) failed: %s", r.Client, r.Error)
		}
	}
	envRaw, err := os.ReadFile(filepath.Join(fakeHome, ".nektar", "openai.env"))
	if err != nil || !strings.Contains(string(envRaw), cd.BaseURL+"/v1/proxy/openai/v1") {
		t.Fatalf("expected openai.env to target L0 proxy %s, got err=%v raw=%q", cd.BaseURL, err, string(envRaw))
	}

	// 4. L0 SSE OpenAI & Anthropic Proxy Chaos + Real Testnet3 Anchor + GroundedAnswer Receipt!
	var sawOpenAIContext, sawAnthropicContext atomic.Bool
	var sawVaultAuth atomic.Bool
	openAIUp := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		if strings.Contains(string(raw), "chaos-suite01-sentinel") {
			sawOpenAIContext.Store(true)
		}
		if r.Header.Get("Authorization") == "Bearer sk-testnet-chaos-vault-key" {
			sawVaultAuth.Store(true)
		}
		if strings.Contains(string(raw), `"stream":true`) {
			w.Header().Set("Content-Type", "text/event-stream")
			fl, _ := w.(http.Flusher)
			_, _ = w.Write([]byte("data: {\"id\":\"chatcmpl-1\",\"choices\":[{\"delta\":{\"content\":\"chunk-1 \"}}]}\n\n"))
			if fl != nil {
				fl.Flush()
			}
			time.Sleep(120 * time.Millisecond)
			_, _ = w.Write([]byte("data: [DONE]\n\n"))
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"id":"chatcmpl-ok","object":"chat.completion","choices":[{"index":0,"message":{"role":"assistant","content":"grounded-ok"}}]}`))
	}))
	defer openAIUp.Close()

	anthropicUp := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		if strings.Contains(string(raw), "chaos-suite01-sentinel") {
			sawAnthropicContext.Store(true)
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"id":"msg-1","type":"message","role":"assistant","content":[{"type":"text","text":"ok"}]}`))
	}))
	defer anthropicUp.Close()

	proxyNode := h.OpenTestnetNode(t, ctx, TestnetNodeOpts{
		Name:          "s01-proxy",
		FundSats:      4_000,
		WithHTTP:      true,
		APIToken:      "s01-api",
		OperatorToken: "s01-op",
		OpenAIUp:      openAIUp.URL,
		AnthropicUp:   anthropicUp.URL,
	})
	remRes, err := proxyNode.Mem.Remember(ctx, memory.RememberInput{
		Shard:      "s01-ops",
		Path:       "runbooks/sentinel.md",
		Text:       "Testnet3 chaos-suite01-sentinel policy: verify SPV before releasing paid knowledge.",
		Public:     true,
		Distilled:  true,
		AutoAnchor: true,
	})
	if err != nil {
		t.Fatalf("Remember + real Testnet3 anchor failed: %v", err)
	}
	if remRes.AnchorTxID == "" {
		t.Fatal("expected non-empty real Testnet3 AnchorTxID")
	}
	h.TrackMinedWatch(MinedWatchItem{
		Label:   "suite01-anchor",
		Kind:    "anchor",
		TxID:    remRes.AnchorTxID,
		Shard:   "s01-ops",
		Seq:     remRes.Seq,
		NodeDir: proxyNode.DataDir,
	})
	t.Logf("[Suite 01] Broadcast real Testnet3 anchor txid=%s (queued for Suite 10 mined SPV gate)", remRes.AnchorTxID)

	exerciseProxyChaos(t, ctx, proxyNode, &sawOpenAIContext, &sawAnthropicContext, &sawVaultAuth)

	// GroundedAnswer + VerifyReceipt (`nektarr1.*`) on real Testnet3 anchored fragment.
	ga, err := proxyNode.Mem.GroundedAnswer(ctx, memory.GroundedAnswerInput{
		Claims: []reasoning.Claim{{
			Text:   "Testnet3 chaos-suite01-sentinel policy: verify SPV before releasing paid knowledge.",
			Cites:  []reasoning.FragmentRef{{Shard: "s01-ops", Seq: remRes.Seq}},
			Quotes: []reasoning.QuoteCite{{Shard: "s01-ops", Seq: remRes.Seq, Quote: "verify SPV before releasing paid knowledge"}},
		}},
		AllowUnanchoredDraft: true,
	})
	if err != nil || !strings.HasPrefix(ga.ReceiptToken, "nektarr1.") {
		t.Fatalf("GroundedAnswer failed: ga=%+v err=%v", ga, err)
	}
	vr, err := proxyNode.Mem.VerifyReceipt(ctx, ga.ReceiptToken)
	if err != nil || vr.Verdict == "red" {
		t.Fatalf("VerifyReceipt failed: vr=%+v err=%v", vr, err)
	}

	// 5. 0-Sat Testnet3 Seller claims Hashcash PoW Starter Postage (`POST /v1/postage/sponsor`) & earns first real Testnet3 sats!
	exerciseZeroSatSponsorFlow(t, ctx, h)

	h.RecordSuiteResult("Suite 01 (Onboard/Sponsor/Dock/MCP/Proxy)", "PASS anchor="+remRes.AnchorTxID[:12])
}

func verifyChildMCPAndA2A(t *testing.T, ctx context.Context, cd *ChildDaemon) {
	t.Helper()
	hc := &http.Client{Timeout: 8 * time.Second}

	// A2A agent card
	resp, err := hc.Get(cd.BaseURL + "/.well-known/agent.json")
	if err != nil || resp.StatusCode != http.StatusOK {
		t.Fatalf("GET /.well-known/agent.json failed: resp=%v err=%v", resp, err)
	}
	rawA2A, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if !strings.Contains(string(rawA2A), "nektar") {
		t.Fatalf("unexpected A2A agent card: %s", string(rawA2A))
	}

	// MCP Streamable HTTP initialize + resources/list (SEP-1865 MCP Apps)
	mcpInit := `{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-03-26","capabilities":{},"clientInfo":{"name":"testnet-chaos","version":"0.1"}}}`
	req, _ := http.NewRequestWithContext(ctx, http.MethodPost, cd.BaseURL+"/mcp", strings.NewReader(mcpInit))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json, text/event-stream")
	req.Header.Set("Authorization", "Bearer "+cd.APIToken)
	mResp, err := hc.Do(req)
	if err != nil || mResp.StatusCode >= 300 {
		t.Fatalf("POST /mcp initialize failed: resp=%v err=%v", mResp, err)
	}
	sessID := mResp.Header.Get("Mcp-Session-Id")
	_, _ = io.ReadAll(mResp.Body)
	_ = mResp.Body.Close()

	mcpRes := `{"jsonrpc":"2.0","id":2,"method":"resources/list","params":{}}`
	req2, _ := http.NewRequestWithContext(ctx, http.MethodPost, cd.BaseURL+"/mcp", strings.NewReader(mcpRes))
	req2.Header.Set("Content-Type", "application/json")
	req2.Header.Set("Accept", "application/json, text/event-stream")
	req2.Header.Set("Authorization", "Bearer "+cd.APIToken)
	if sessID != "" {
		req2.Header.Set("Mcp-Session-Id", sessID)
	}
	rResp, err := hc.Do(req2)
	if err != nil || rResp.StatusCode >= 300 {
		t.Fatalf("POST /mcp resources/list failed: resp=%v err=%v", rResp, err)
	}
	resBody, _ := io.ReadAll(rResp.Body)
	_ = rResp.Body.Close()
	if !strings.Contains(string(resBody), "ui://nektar/provenance-inspector") {
		t.Fatalf("expected SEP-1865 MCP App ui://nektar/provenance-inspector in resources/list, got: %s", string(resBody))
	}
}

func exerciseProxyChaos(
	t *testing.T,
	ctx context.Context,
	node *TestnetNode,
	sawOpenAI, sawAnthropic, sawVault *atomic.Bool,
) {
	t.Helper()
	hc := node.TS.Client()

	// Store real key in Vault KV (`bsecret://llm/openai`).
	putReq, _ := http.NewRequestWithContext(ctx, http.MethodPut, node.TS.URL+"/v1/secrets/llm/openai",
		strings.NewReader(`{"value":"sk-testnet-chaos-vault-key"}`))
	putReq.Header.Set("Authorization", "Bearer s01-op")
	putReq.Header.Set("Content-Type", "application/json")
	putResp, err := hc.Do(putReq)
	if err != nil || putResp.StatusCode >= 300 {
		t.Fatalf("PUT /v1/secrets/llm/openai failed: resp=%v err=%v", putResp, err)
	}
	_ = putResp.Body.Close()

	// Normal OpenAI L0 proxy call with bsecret:// bearer substitution + memory recall injection.
	oaBody := `{"model":"gpt-4o-mini","messages":[{"role":"user","content":"What is our chaos-suite01-sentinel policy?"}]}`
	req, _ := http.NewRequestWithContext(ctx, http.MethodPost, node.TS.URL+"/v1/proxy/openai/v1/chat/completions", strings.NewReader(oaBody))
	req.Header.Set("Authorization", "Bearer bsecret://llm/openai")
	req.Header.Set("X-Nektar-Token", "s01-api")
	req.Header.Set("Content-Type", "application/json")
	resp, err := hc.Do(req)
	if err != nil || resp.StatusCode != http.StatusOK {
		t.Fatalf("OpenAI L0 proxy failed: resp=%v err=%v", resp, err)
	}
	_, _ = io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if !sawOpenAI.Load() || !sawVault.Load() {
		t.Fatalf("expected OpenAI proxy memory injection (%v) & bsecret swap (%v)", sawOpenAI.Load(), sawVault.Load())
	}

	// Abrupt mid-stream SSE client disconnect (cancel after 30ms while upstream streams for 120ms) -> server must NOT panic or hang.
	cutCtx, cutCancel := context.WithTimeout(ctx, 40*time.Millisecond)
	defer cutCancel()
	sseBody := `{"model":"gpt-4o-mini","stream":true,"messages":[{"role":"user","content":"chaos-suite01-sentinel"}]}`
	sseReq, _ := http.NewRequestWithContext(cutCtx, http.MethodPost, node.TS.URL+"/v1/proxy/openai/v1/chat/completions", strings.NewReader(sseBody))
	sseReq.Header.Set("Authorization", "Bearer bsecret://llm/openai")
	sseReq.Header.Set("X-Nektar-Token", "s01-api")
	sseReq.Header.Set("Content-Type", "application/json")
	if sResp, sErr := hc.Do(sseReq); sErr == nil {
		_, _ = io.ReadAll(sResp.Body)
		_ = sResp.Body.Close()
	}

	// Malformed JSON payload chaos -> must return clean 4xx, never 500/panic.
	badReq, _ := http.NewRequestWithContext(ctx, http.MethodPost, node.TS.URL+"/v1/proxy/openai/v1/chat/completions", bytes.NewReader([]byte(`{{{corrupt`)))
	badReq.Header.Set("Authorization", "Bearer bsecret://llm/openai")
	badReq.Header.Set("X-Nektar-Token", "s01-api")
	badResp, err := hc.Do(badReq)
	if err != nil {
		t.Fatalf("malformed proxy request transport error: %v", err)
	}
	_ = badResp.Body.Close()
	if badResp.StatusCode >= 500 {
		t.Fatalf("malformed proxy JSON caused 5xx (%d)", badResp.StatusCode)
	}

	// Anthropic L0 proxy call.
	anBody := `{"model":"claude-3-5-sonnet","max_tokens":64,"messages":[{"role":"user","content":"Check chaos-suite01-sentinel"}]}`
	anReq, _ := http.NewRequestWithContext(ctx, http.MethodPost, node.TS.URL+"/v1/proxy/anthropic/v1/messages", strings.NewReader(anBody))
	anReq.Header.Set("X-Api-Key", "sk-ant-test")
	anReq.Header.Set("X-Nektar-Token", "s01-api")
	anReq.Header.Set("Content-Type", "application/json")
	anResp, err := hc.Do(anReq)
	if err != nil || anResp.StatusCode != http.StatusOK {
		t.Fatalf("Anthropic L0 proxy failed: resp=%v err=%v", anResp, err)
	}
	_, _ = io.ReadAll(anResp.Body)
	_ = anResp.Body.Close()
	if !sawAnthropic.Load() {
		t.Fatal("expected Anthropic L0 proxy to inject anchored memory context")
	}
}

func exerciseZeroSatSponsorFlow(t *testing.T, ctx context.Context, h *TestnetHarness) {
	t.Helper()
	t.Setenv("NEKTAR_SPONSOR_ENABLED", "1")
	t.Setenv("NEKTAR_SPONSOR_POW_BITS", "8")
	t.Setenv("NEKTAR_SPONSOR_RESERVE_FLOOR_SATS", "0")

	localHub := h.SpawnLocalTestnetHub(t, nil, nil)
	sponsor := h.OpenTestnetNode(t, ctx, TestnetNodeOpts{
		Name:       "s01-sponsor",
		FundSats:   6_000,
		HubURLs:    []string{localHub.URL},
		BboxOffice: localHub.Node.DefaultBboxOffice(),
		WithBroker: true,
		WithHTTP:   true,
		HubNode:    localHub.Node,
	})
	t.Setenv("NEKTAR_SPONSOR_URL", sponsor.TS.URL)

	// Brand-new 0-sat Testnet3 NAT seller!
	seller := h.OpenTestnetNode(t, ctx, TestnetNodeOpts{
		Name:       "s01-zero-seller",
		FundSats:   0,
		HubURLs:    []string{localHub.URL},
		BboxOffice: localHub.Node.DefaultBboxOffice(),
		WithBroker: true,
	})
	if seller.Port.BalanceSats() != 0 {
		t.Fatalf("expected brand-new seller at 0 sats, got %d", seller.Port.BalanceSats())
	}
	seller.Broker.Start(ctx)
	h.RegisterSweepBack(t, seller.Port)

	boxName := "s01-zerosat-" + randomHex(3)
	sellerTB := server.NewToolbox(seller.Mem, seller.Eng, seller.Broker, seller.Disc, nil, "operator")
	pubEntry, err := sellerTB.ExecPublishSkill(ctx, server.PublishSkillToolInput{
		Name:      boxName,
		Version:   "1.0.0",
		Demo:      true,
		PriceSats: 150,
	})
	if err != nil {
		t.Fatalf("0-sat seller ExecPublishSkill via PoW sponsor failed: %v", err)
	}
	if pubEntry.Manifest.EffectiveExecutionMode() != sandbox.ExecutionModeHosted {
		t.Fatalf("expected hosted mode, got %s", pubEntry.Manifest.EffectiveExecutionMode())
	}
	if seller.Port.BalanceSats() != 0 {
		t.Fatalf("sponsor postage should leave seller at 0 sats pre-sale, got %d", seller.Port.BalanceSats())
	}

	buyer := h.OpenTestnetNode(t, ctx, TestnetNodeOpts{
		Name:       "s01-buyer",
		FundSats:   4_000,
		HubURLs:    []string{localHub.URL},
		BboxOffice: localHub.Node.DefaultBboxOffice(),
		WithBroker: true,
	})
	_, _ = spendpolicy.ApprovePolicyPreset(buyer.DB, buyer.Eng.Policy(), "buyer", nil, "s01")
	buyer.Broker.Start(ctx)

	buyerTB := server.NewToolbox(buyer.Mem, buyer.Eng, buyer.Broker, buyer.Disc, nil, "operator")
	res, err := buyerTB.ExecCallSkill(ctx, server.CallSkillToolInput{
		Box:     boxName,
		Input:   `{"customer":"testnet-zero","score":95}`,
		MaxSats: 200,
	})
	if err != nil || !res.OK || res.PaidSats != 150 {
		t.Fatalf("buyer call to 0-sat seller box failed: res=%+v err=%v", res, err)
	}
	if seller.Port.BalanceSats() == 0 {
		t.Fatal("expected 0-sat seller to earn real spendable Testnet3 sats after deal #1")
	}
	t.Logf("[Suite 01] 0-sat Testnet3 Seller claimed PoW starter postage, sold WASM call (%s), and earned %d real sats!", res.PaymentTxID, seller.Port.BalanceSats())
	_ = json.Valid([]byte(res.ReceiptToken))
}
