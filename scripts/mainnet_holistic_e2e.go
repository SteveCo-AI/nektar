//go:build ignore

// Nektar v0.1 — Definitive Single-Command Live BSV Mainnet Holistic Acceptance Test
//
// Exercises EVERY core Nektar subsystem end-to-end on real BSV Mainnet against live
// production infrastructure (https://nektar.run + https://overlay.nektar.run) with ZERO
// mocked chain or Hub components, then sweeps 100% of remaining spendable satoshis back
// to the caller's return address (guaranteed via defer even on partial failure).
//
// Phases:
//   Phase 0: Live Mainnet Preflight (2-of-3 PoW quorum, nektar.run, overlay.nektar.run)
//   Phase 1: Boot Node A (Seller) + Node B (NAT-Only Buyer) & Real Mainnet Funding
//   Phase 2: Memories, Runar NektarAnchor, Green nektarr1.* Receipt & .nkt Capsule Merge
//   Phase 3: Live Mainnet Capsule Trade via overlay.nektar.run (OfferAd -> ls_nektar -> NAT bbox -> BRC-29/369)
//   Phase 4: Live Mainnet StandingOrder Bounty Posted & Verified on overlay.nektar.run
//   Phase 5: Mode 2 HTTP 402 WASM Box (Pre-Pay 400 -> 402 -> BRC-29 25 sats -> wazero -> nektarx1.* -> Replay 409)
//   Phase 6: AI Client Surfaces (Stdio MCP + Streamable HTTP /mcp + L0 OpenAI Proxy + A2A Card/RPC)
//   Phase 7: LightBSV Native Vault (bsecret KV v2 zero-plaintext) & bweb Check
//   Phase 8: Security (401 Auth + SpendGuard Cap) + BRC-42 Encrypted WAL Backup & Clean-Room Restore
//   Phase 9: Guaranteed Return Sweep (Node B + Node A -> -return-to) + WhatsOnChain Live Verification
//
// Usage:
//   NEKTAR_MAINNET_CONFIRM=I_UNDERSTAND go run ./scripts/mainnet_holistic_e2e.go \
//     -return-to 1N4DevjkraLveKYb4czQgm5nbvdgfT4HAR \
//     -report mainnet-acceptance-report.json
package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/kryptokrates/nektar/internal/backup"
	"github.com/kryptokrates/nektar/internal/bstack"
	"github.com/kryptokrates/nektar/internal/chain"
	"github.com/kryptokrates/nektar/internal/core"
	"github.com/kryptokrates/nektar/internal/discovery"
	"github.com/kryptokrates/nektar/internal/market"
	"github.com/kryptokrates/nektar/internal/memory"
	"github.com/kryptokrates/nektar/internal/reasoning"
	"github.com/kryptokrates/nektar/internal/sandbox"
	"github.com/kryptokrates/nektar/internal/server"
	"github.com/kryptokrates/nektar/internal/store"
	nwallet "github.com/kryptokrates/nektar/internal/wallet"
)

type phaseResult struct {
	Phase   string   `json:"phase"`
	Passed  bool     `json:"passed"`
	Elapsed string   `json:"elapsed"`
	Detail  string   `json:"detail"`
	TxIDs   []string `json:"txids,omitempty"`
}

type acceptanceReport struct {
	RunID         string        `json:"runId"`
	StartedAt     string        `json:"startedAt"`
	FinishedAt    string        `json:"finishedAt"`
	TotalElapsed  string        `json:"totalElapsed"`
	Network       string        `json:"network"`
	SpineURL      string        `json:"spineUrl"`
	OverlayURL    string        `json:"overlayUrl"`
	ReturnTo      string        `json:"returnTo"`
	PassedCount   int           `json:"passedCount"`
	TotalPhases   int           `json:"totalPhases"`
	AllPassed     bool          `json:"allPassed"`
	StartSats     uint64        `json:"startSats"`
	SweptBackSats uint64        `json:"sweptBackSats"`
	SweepTxIDs    []string      `json:"sweepTxids,omitempty"`
	AllTxIDs      []string      `json:"allTxids,omitempty"`
	Phases        []phaseResult `json:"phases"`
}

type liveNode struct {
	name          string
	dir           string
	apiToken      string
	operatorToken string
	db            *store.DB
	port          *chain.Port
	mem           *memory.Service
	mkt           *market.Engine
	disc          *discovery.Service
	broker        *market.Broker
	app           *server.App
	ts            *httptest.Server
}

func (n *liveNode) closeAll() {
	if n == nil {
		return
	}
	if n.broker != nil {
		n.broker.Stop()
	}
	if n.ts != nil {
		n.ts.Close()
	}
	if n.app != nil {
		n.app.Close()
	}
	if n.mem != nil {
		_ = n.mem.Close()
	}
	if n.port != nil {
		_ = n.port.Close()
	}
	if n.db != nil {
		_ = n.db.Close()
	}
}

func main() {
	home, _ := os.UserHomeDir()
	defaultDirA := filepath.Join(home, ".nektar", "main")

	spineURL := flag.String("spine", "https://nektar.run", "Live Mainnet Spine URL")
	overlayURL := flag.String("overlay", "https://overlay.nektar.run", "Live Mainnet Overlay Hub URL")
	nodeADir := flag.String("node-a-dir", defaultDirA, "Persistent funded Mainnet Node A data directory")
	returnTo := flag.String("return-to", "", "Required BSV Mainnet P2PKH address to sweep remaining sats back to")
	fundNodeBSats := flag.Uint64("fund-b-sats", 6000, "Satoshis transferred from Node A to NAT-only Node B")
	reportPath := flag.String("report", "", "Optional path to write JSON acceptance report")
	waitBweb := flag.Bool("wait-bweb", false, "Wait for 1 Mainnet block to publish a live bweb site (adds ~10 min)")
	sweepOnlyOnPass := flag.Bool("sweep-only-on-pass", false, "Only sweep Node A back to -return-to when all prior phases pass (always recovers ephemeral Node B back to Node A on failure)")
	flag.Parse()

	if strings.TrimSpace(os.Getenv("NEKTAR_MAINNET_CONFIRM")) != "I_UNDERSTAND" {
		fmt.Fprintln(os.Stderr, "ERROR: live Mainnet acceptance test requires NEKTAR_MAINNET_CONFIRM=I_UNDERSTAND")
		os.Exit(2)
	}
	retAddr := strings.TrimSpace(*returnTo)
	if retAddr == "" || !strings.HasPrefix(retAddr, "1") {
		fmt.Fprintln(os.Stderr, "ERROR: -return-to <BSV-Mainnet-1...-address> is required so remaining funds are always returned")
		os.Exit(2)
	}

	startedAt := time.Now()
	runID := fmt.Sprintf("main%d", startedAt.Unix()%1000000)
	spine := strings.TrimRight(strings.TrimSpace(*spineURL), "/")
	overlay := strings.TrimRight(strings.TrimSpace(*overlayURL), "/")

	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Minute)
	defer cancel()

	rep := acceptanceReport{
		RunID:      runID,
		StartedAt:  startedAt.UTC().Format(time.RFC3339),
		Network:    "main",
		SpineURL:   spine,
		OverlayURL: overlay,
		ReturnTo:   retAddr,
	}

	record := func(phase string, t0 time.Time, err error, detail string, txids ...string) bool {
		ok := err == nil
		if !ok {
			if detail != "" {
				detail = fmt.Sprintf("FAIL: %v (%s)", err, detail)
			} else {
				detail = fmt.Sprintf("FAIL: %v", err)
			}
		}
		var cleanTx []string
		for _, id := range txids {
			if s := strings.TrimSpace(id); s != "" {
				cleanTx = append(cleanTx, s)
				rep.AllTxIDs = append(rep.AllTxIDs, s)
			}
		}
		pr := phaseResult{
			Phase:   phase,
			Passed:  ok,
			Elapsed: time.Since(t0).Round(time.Millisecond).String(),
			Detail:  detail,
			TxIDs:   cleanTx,
		}
		rep.Phases = append(rep.Phases, pr)
		if ok {
			rep.PassedCount++
		}
		mark := "PASS"
		if !ok {
			mark = "FAIL"
		}
		fmt.Printf("[%s] %-42s (%8s) %s\n", mark, phase, pr.Elapsed, pr.Detail)
		return ok
	}

	fmt.Printf("=== NEKTAR v0.1 LIVE BSV MAINNET HOLISTIC ACCEPTANCE SUITE (run=%s) ===\n", runID)
	fmt.Printf("Spine   : %s\nOverlay : %s\nNode A  : %s\nReturn  : %s\n\n", spine, overlay, *nodeADir, retAddr)

	// Local mock OpenAI upstream for Phase 6 L0 proxy verification (zero external LLM API keys needed).
	var proxySawMemoryInjection bool
	var proxyLeakedSecret bool
	mockOpenAI := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(io.LimitReader(r.Body, 1<<20))
		bodyStr := string(raw)
		if strings.Contains(bodyStr, "Nektar") || strings.Contains(bodyStr, "canary") || strings.Contains(bodyStr, "Mainnet") {
			proxySawMemoryInjection = true
		}
		if strings.Contains(bodyStr, "sk-mainnet-vault-secret-") {
			proxyLeakedSecret = true
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"id":      "chatcmpl-nektar-mainnet-canary",
			"object":  "chat.completion",
			"created": time.Now().Unix(),
			"model":   "gpt-4o-mini",
			"choices": []map[string]any{
				{
					"index": 0,
					"message": map[string]any{
						"role":    "assistant",
						"content": "L0 proxy verified on live BSV Mainnet.",
					},
					"finish_reason": "stop",
				},
			},
		})
	}))
	defer mockOpenAI.Close()

	var nodeA, nodeB *liveNode
	tmpRoot, err := os.MkdirTemp("", "nektar-mainnet-holistic-*")
	if err != nil {
		fmt.Fprintf(os.Stderr, "mkdirtemp: %v\n", err)
		os.Exit(1)
	}
	defer os.RemoveAll(tmpRoot)

	// Guaranteed Phase 9 return sweep + report output via defer!
	sweepExecuted := false
	runReturnSweep := func() {
		if sweepExecuted {
			return
		}
		sweepExecuted = true
		t9 := time.Now()
		var sweepErrs []string
		var sweepTxs []string
		var totalSwept uint64

		sweepNode := func(label string, n *liveNode, destAddr string) {
			if n == nil || n.port == nil || destAddr == "" {
				return
			}
			// Stop broker first so no background worker reserves UTXOs during sweep.
			if n.broker != nil {
				n.broker.Stop()
				n.broker = nil
			}
			sCtx, sCancel := context.WithTimeout(context.Background(), 90*time.Second)
			defer sCancel()
			_, _ = n.port.SyncFull(sCtx)
			bal, bErr := n.port.Balance(sCtx)
			if bErr != nil {
				sweepErrs = append(sweepErrs, fmt.Sprintf("%s balance: %v", label, bErr))
				return
			}
			if bal.SpendableSats < 150 {
				return
			}
			res, sErr := n.port.Sweep(sCtx, nwallet.SweepArgs{
				ToAddress:     destAddr,
				Description:   fmt.Sprintf("nektar mainnet holistic sweep (%s %s)", runID, label),
				OverrideGuard: true,
			})
			if sErr != nil {
				sweepErrs = append(sweepErrs, fmt.Sprintf("%s sweep (%d sats): %v", label, bal.SpendableSats, sErr))
				return
			}
			totalSwept += res.SweptSats
			sweepTxs = append(sweepTxs, res.TxIDs...)
		}

		priorAllPassed := len(rep.Phases) > 0 && rep.PassedCount == len(rep.Phases)
		sweepTarget := retAddr
		if *sweepOnlyOnPass && !priorAllPassed {
			// Preserve funds on persistent Node A for immediate retry; always recover ephemeral Node B back into Node A.
			nodeAAddr := ""
			if nodeA != nil && nodeA.port != nil {
				nodeAAddr, _ = nodeA.port.FundAddress()
			}
			if nodeAAddr != "" {
				sweepNode("NodeB->NodeA", nodeB, nodeAAddr)
				sweepTarget = nodeAAddr
			}
		} else {
			sweepNode("NodeB", nodeB, retAddr)
			sweepNode("NodeA", nodeA, retAddr)
		}

		// Close both nodes cleanly after sweep.
		nodeB.closeAll()
		nodeA.closeAll()

		// Confirm sweep txids live on WhatsOnChain Mainnet.
		if len(sweepTxs) > 0 {
			time.Sleep(2 * time.Second)
			for _, txid := range sweepTxs {
				if err := verifyTxOnWoC(context.Background(), txid); err != nil {
					sweepErrs = append(sweepErrs, fmt.Sprintf("WoC check %s: %v", txid, err))
				}
			}
		}

		rep.SweptBackSats = totalSwept
		rep.SweepTxIDs = sweepTxs
		var err9 error
		if len(sweepErrs) > 0 {
			err9 = errors.New(strings.Join(sweepErrs, "; "))
		}
		sweepDetail := fmt.Sprintf("swept %d sats across %d tx(s) -> %s", totalSwept, len(sweepTxs), sweepTarget)
		if *sweepOnlyOnPass && !priorAllPassed {
			sweepDetail = fmt.Sprintf("held NodeA funds for retry (recovered %d sats from ephemeral NodeB -> %s)", totalSwept, sweepTarget)
		}
		record("Phase9_GuaranteedReturnSweep", t9, err9, sweepDetail, sweepTxs...)

		rep.TotalPhases = len(rep.Phases)
		rep.AllPassed = rep.TotalPhases > 0 && rep.PassedCount == rep.TotalPhases
		rep.FinishedAt = time.Now().UTC().Format(time.RFC3339)
		rep.TotalElapsed = time.Since(startedAt).Round(time.Millisecond).String()

		if rp := strings.TrimSpace(*reportPath); rp != "" {
			if raw, mErr := json.MarshalIndent(rep, "", "  "); mErr == nil {
				_ = os.WriteFile(rp, raw, 0o600)
			}
		}
		fmt.Printf("\n=== SCORECARD: %d/%d PHASES PASSED (allPassed=%v, elapsed=%s, start=%d sats, sweptBack=%d sats) ===\n",
			rep.PassedCount, rep.TotalPhases, rep.AllPassed, rep.TotalElapsed, rep.StartSats, rep.SweptBackSats)
	}
	defer runReturnSweep()

	hc := &http.Client{Timeout: 20 * time.Second}

	// =========================================================================
	// PHASE 0: LIVE MAINNET INFRASTRUCTURE & CONSENSUS PREFLIGHT
	// =========================================================================
	t0 := time.Now()
	tip, p0Err := runPhase0Preflight(ctx, hc, spine, overlay)
	if !record("Phase0_MainnetPreflight", t0, p0Err, fmt.Sprintf("2-of-3 PoW tip=%d, spine=%s, overlay=%s ready", tip, spine, overlay)) {
		runReturnSweep()
		os.Exit(1)
	}

	// =========================================================================
	// PHASE 1: BOOT NODE A (SELLER) + NODE B (NAT-ONLY BUYER) & REAL MAINNET FUNDING
	// =========================================================================
	t1 := time.Now()
	var fundTxID string
	var p1Detail string
	var p1Err error
	nodeA, err = bootLiveNode(ctx, "nodeA", *nodeADir, overlay, mockOpenAI.URL, false)
	if err != nil {
		p1Err = fmt.Errorf("boot Node A: %w", err)
	} else {
		_, _ = nodeA.port.SyncFull(ctx)
		balA, bErr := nodeA.port.Balance(ctx)
		if bErr != nil {
			p1Err = fmt.Errorf("Node A balance: %w", bErr)
		} else {
			rep.StartSats = balA.SpendableSats
			if balA.SpendableSats < (*fundNodeBSats + 4000) {
				addrA, _ := nodeA.port.FundAddress()
				p1Err = fmt.Errorf("Node A (%s) has %d spendable sats (need >= %d sats)", addrA, balA.SpendableSats, *fundNodeBSats+4000)
			}
		}
	}
	if p1Err == nil {
		dirB := filepath.Join(tmpRoot, "nodeB")
		nodeB, err = bootLiveNode(ctx, "nodeB", dirB, overlay, "", true)
		if err != nil {
			p1Err = fmt.Errorf("boot Node B: %w", err)
		}
	}
	if p1Err == nil {
		addrB, aErr := nodeB.port.FundAddress()
		if aErr != nil {
			p1Err = fmt.Errorf("Node B address: %w", aErr)
		} else {
			sendRes, sErr := nodeA.port.Send(ctx, nwallet.SendArgs{
				ToAddress:   addrB,
				Satoshis:    *fundNodeBSats,
				Description: fmt.Sprintf("nektar mainnet holistic fund NodeB (%s)", runID),
			})
			if sErr != nil {
				p1Err = fmt.Errorf("fund Node B (%d sats): %w", *fundNodeBSats, sErr)
			} else {
				fundTxID = sendRes.TxID
				// Wait briefly for WoC/indexer sync, falling back to direct live txid import if WoC address index lags.
				var balB nwallet.BalanceBreakdown
				for attempt := 0; attempt < 6; attempt++ {
					time.Sleep(2 * time.Second)
					_, _ = nodeB.port.SyncFull(ctx)
					balB, _ = nodeB.port.Balance(ctx)
					if balB.SpendableSats >= *fundNodeBSats-100 {
						break
					}
					if attempt == 2 {
						_, _ = nodeB.port.ImportTxID(ctx, fundTxID)
					}
				}
				if balB.SpendableSats == 0 {
					p1Err = fmt.Errorf("Node B balance still 0 after fund tx %s", fundTxID)
				} else {
					p1Detail = fmt.Sprintf("NodeA=%d sats -> funded NAT-only NodeB=%d sats (tx=%s)", rep.StartSats, balB.SpendableSats, fundTxID)
				}
			}
		}
	}
	if !record("Phase1_MultiAgentFunding", t1, p1Err, p1Detail, fundTxID) {
		runReturnSweep()
		os.Exit(1)
	}

	// Start both brokers connected to live https://overlay.nektar.run!
	nodeA.broker.Start(ctx)
	nodeB.broker.Start(ctx)

	// =========================================================================
	// PHASE 2: MEMORIES, RUNAR ANCHOR, GREEN nektarr1.* RECEIPT & .nkt CAPSULE MERGE
	// =========================================================================
	t2 := time.Now()
	p2Detail, p2Tx, p2Err := runPhase2MemoryReceiptsAndCapsule(ctx, hc, nodeA, nodeB, runID)
	record("Phase2_MemoryAnchorReceiptsAndCapsuleDAG", t2, p2Err, p2Detail, p2Tx)

	// =========================================================================
	// PHASE 3: LIVE MAINNET CAPSULE TRADE VIA https://overlay.nektar.run
	// =========================================================================
	t3 := time.Now()
	p3Detail, p3Txs, p3Err := runPhase3LiveOverlayCapsuleTrade(ctx, hc, nodeA, nodeB, overlay, runID)
	record("Phase3_LiveOverlayCapsuleTrade", t3, p3Err, p3Detail, p3Txs...)

	// =========================================================================
	// PHASE 4: LIVE MAINNET STANDING ORDER BOUNTY ON https://overlay.nektar.run
	// =========================================================================
	t4 := time.Now()
	p4Detail, p4Err := runPhase4StandingOrderBounty(ctx, hc, nodeB, overlay, runID)
	record("Phase4_LiveStandingOrderBounty", t4, p4Err, p4Detail)

	// =========================================================================
	// PHASE 5: MODE 2 HTTP 402 WASM BOX & nektarx1.* RECEIPT + REPLAY DEFENSE
	// =========================================================================
	t5 := time.Now()
	p5Detail, p5Txs, p5Err := runPhase5Mode2WasmBox(ctx, hc, nodeA, nodeB, runID)
	record("Phase5_Mode2HTTP402WasmBoxAndReceipt", t5, p5Err, p5Detail, p5Txs...)

	// =========================================================================
	// PHASE 6: HETEROGENEOUS AI CLIENT SURFACES (STDIO MCP + HTTP MCP + L0 PROXY + A2A)
	// =========================================================================
	t6 := time.Now()
	p6Detail, p6Err := runPhase6AIClientSurfaces(ctx, hc, nodeA, &proxySawMemoryInjection, &proxyLeakedSecret)
	record("Phase6_AIClientSurfaces", t6, p6Err, p6Detail)

	// =========================================================================
	// PHASE 7: LIGHTBSV NATIVE VAULT (bsecret KV v2) & bweb CHECK
	// =========================================================================
	t7 := time.Now()
	p7Detail, p7Err := runPhase7BsecretAndBweb(ctx, hc, nodeA, runID, *waitBweb)
	record("Phase7_BsecretVaultAndBweb", t7, p7Err, p7Detail)

	// =========================================================================
	// PHASE 8: SECURITY (401 AUTH + SPENDGUARD) + BRC-42 BACKUP & CLEAN-ROOM RESTORE
	// =========================================================================
	t8 := time.Now()
	p8Detail, p8Err := runPhase8SecurityAndBackupRestore(ctx, hc, nodeA, tmpRoot)
	record("Phase8_SecurityAndEncryptedBackupRestore", t8, p8Err, p8Detail)

	// Phase 9 runs automatically via runReturnSweep() (and we call it explicitly here so we can exit cleanly).
	runReturnSweep()
	if !rep.AllPassed {
		os.Exit(1)
	}
}

func runPhase0Preflight(ctx context.Context, hc *http.Client, spine, overlay string) (uint32, error) {
	// 1. Live 2-of-3 Mainnet PoW header witness quorum (> 800,000).
	hdrSpec := chain.DefaultHeaderSources("main")
	settleSpec := chain.DefaultSettleSpec("main")
	wt, err := chain.NewWitnessedTrackerFromSpec("main", hdrSpec, "woc:main", settleSpec, nil)
	if err != nil {
		return 0, fmt.Errorf("witnessed tracker: %w", err)
	}
	tip, err := wt.CurrentHeight(ctx)
	if err != nil {
		return 0, fmt.Errorf("CurrentHeight: %w", err)
	}
	if tip < 800_000 {
		return 0, fmt.Errorf("implausible mainnet tip %d", tip)
	}

	// 2. Live Spine https://nektar.run checks.
	resp, err := hc.Get(spine + "/v1/health")
	if err != nil || resp.StatusCode != http.StatusOK {
		return tip, fmt.Errorf("%s/v1/health err=%v resp=%v", spine, err, resp)
	}
	var h struct {
		OK      bool   `json:"ok"`
		Network string `json:"network"`
	}
	_ = json.NewDecoder(resp.Body).Decode(&h)
	_ = resp.Body.Close()
	if !h.OK || h.Network != "main" {
		return tip, fmt.Errorf("unexpected spine health: %+v", h)
	}
	for _, docPath := range []string{"/docs/", "/llm.txt"} {
		r, err := hc.Get(spine + docPath)
		if err != nil || r.StatusCode != http.StatusOK {
			return tip, fmt.Errorf("%s%s failed: err=%v resp=%v", spine, docPath, err, r)
		}
		_ = r.Body.Close()
	}

	// 3. Live Overlay https://overlay.nektar.run checks (/healthz, /readyz, /manifest.json, POST /lookup).
	for _, path := range []string{"/healthz", "/readyz"} {
		r, err := hc.Get(overlay + path)
		if err != nil || r.StatusCode != http.StatusOK {
			return tip, fmt.Errorf("%s%s failed: err=%v resp=%v", overlay, path, err, r)
		}
		_ = r.Body.Close()
	}
	mResp, err := hc.Get(overlay + "/manifest.json")
	if err != nil || mResp.StatusCode != http.StatusOK {
		return tip, fmt.Errorf("%s/manifest.json failed: err=%v resp=%v", overlay, err, mResp)
	}
	rawMan, _ := io.ReadAll(io.LimitReader(mResp.Body, 256<<10))
	_ = mResp.Body.Close()
	for _, mod := range []string{"ls_nektar", "ls_bbox", "ls_bstore", "ls_bweb", "ls_finger", "tm_nektar_main_a"} {
		if !strings.Contains(string(rawMan), mod) {
			return tip, fmt.Errorf("%s/manifest.json missing %q", overlay, mod)
		}
	}
	lResp, err := hc.Post(overlay+"/lookup", "application/json", strings.NewReader(`{"service":"ls_nektar","query":{"class":"live","limit":5}}`))
	if err != nil || lResp.StatusCode != http.StatusOK {
		return tip, fmt.Errorf("POST %s/lookup failed: err=%v resp=%v", overlay, err, lResp)
	}
	_ = lResp.Body.Close()

	return tip, nil
}

func bootLiveNode(ctx context.Context, name, dir, overlayURL, openAIUpstream string, natOnly bool) (*liveNode, error) {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, err
	}
	db, err := store.Open(filepath.Join(dir, "nektar.sqlite"))
	if err != nil {
		return nil, err
	}
	port, err := chain.Open(ctx, chain.Config{
		Network:        "main",
		MainnetConfirm: "I_UNDERSTAND",
		DataDir:        dir,
		WalletMode:     "embedded",
		SpendGuard: core.SpendGuardOpts{
			MaxFeeSatsPerTx: 5000,
			MaxSpendSatsDay: 50000,
		},
	})
	if err != nil {
		_ = db.Close()
		return nil, err
	}
	objStore, err := bstack.NewFileObjectStore(dir)
	if err != nil {
		_ = port.Close()
		_ = db.Close()
		return nil, err
	}
	mem, err := memory.New(db, port, bstack.NewGroupRegistry(), objStore, memory.Config{})
	if err != nil {
		_ = port.Close()
		_ = db.Close()
		return nil, err
	}
	mkt := market.NewEngine(mem, market.DefaultPolicy())
	if _, err := market.ApprovePolicyPresetWithAI(db, mkt.Policy(), "both", nil, "mainnet-holistic", nil); err != nil {
		_ = mem.Close()
		_ = port.Close()
		_ = db.Close()
		return nil, err
	}
	disc := discovery.New(mem, []string{overlayURL}, nil)
	brokerCfg := market.BrokerConfig{
		Handle:         name + "@nektar.run",
		CollectTimeout: 18 * time.Second,
	}
	if natOnly {
		// Allow local NAT-only Buyer to reach local Seller ts.URL after live overlay OfferAd discovery.
		brokerCfg.HTTPClient = &http.Client{Timeout: 20 * time.Second}
	}
	broker := market.NewBroker(mem, mkt, disc, brokerCfg)
	apiTok := "agent-tok-" + name
	opTok := "op-tok-" + name
	appCfg := server.Config{
		DataDir:        dir,
		APIToken:       apiTok,
		OperatorToken:  opTok,
		Discovery:      disc,
		Broker:         broker,
		OpenAIUpstream: openAIUpstream,
	}
	app, err := server.NewApp(mem, mkt, appCfg)
	if err != nil {
		_ = mem.Close()
		_ = port.Close()
		_ = db.Close()
		return nil, err
	}
	ts := httptest.NewServer(app.Handler())
	if !natOnly {
		// Node A (Seller) advertises its reachable endpoint; Node B stays strictly NAT-only (zero inbound URL).
		broker.SetPublicURL(ts.URL)
	}
	return &liveNode{
		name:          name,
		dir:           dir,
		apiToken:      apiTok,
		operatorToken: opTok,
		db:            db,
		port:          port,
		mem:           mem,
		mkt:           mkt,
		disc:          disc,
		broker:        broker,
		app:           app,
		ts:            ts,
	}, nil
}

func runPhase2MemoryReceiptsAndCapsule(ctx context.Context, hc *http.Client, nodeA, nodeB *liveNode, runID string) (string, string, error) {
	// 1. Commit + anchor a fresh unique fragment on live BSV Mainnet.
	shard := "holistic-" + runID
	fragText := fmt.Sprintf("Nektar v0.1 Mainnet holistic acceptance fact (%s): pure-Go Runar NektarAnchor covenant verified on BSV Mainnet.", runID)
	rem, err := nodeA.mem.Remember(ctx, memory.RememberInput{
		Shard:      shard,
		Path:       "acceptance.md",
		Text:       fragText,
		Public:     true,
		Distilled:  true,
		AutoAnchor: true,
	})
	if err != nil {
		return "", "", fmt.Errorf("Remember+Anchor: %w", err)
	}
	if rem.AnchorTxID == "" {
		return "", "", errors.New("Remember(AutoAnchor=true) returned empty AnchorTxID")
	}
	time.Sleep(2 * time.Second)
	if err := verifyTxOnWoC(ctx, rem.AnchorTxID); err != nil {
		return "", rem.AnchorTxID, fmt.Errorf("WoC check anchor tx %s: %w", rem.AnchorTxID, err)
	}

	// Verify fail-closed Unsettled check before block inclusion.
	_, verUnsettled, err := nodeA.mem.Prove(ctx, shard, rem.Seq)
	if err != nil {
		return "", rem.AnchorTxID, fmt.Errorf("Prove fresh anchor: %w", err)
	}
	if !verUnsettled.AncestryVerified {
		return "", rem.AnchorTxID, fmt.Errorf("expected AncestryVerified=true on fresh anchor, got %+v", verUnsettled)
	}

	// 2. Generate a GREEN nektarr1.* receipt citing an already-mined Mainnet block on Node A.
	minedShard, minedSeq, minedText, err := findMinedMainnetFragment(ctx, nodeA)
	if err != nil {
		return "", rem.AnchorTxID, fmt.Errorf("find mined Mainnet fragment on Node A: %w", err)
	}
	ans, err := nodeA.mem.GroundedAnswer(ctx, memory.GroundedAnswerInput{
		Claims: []reasoning.Claim{{
			Text:  minedText,
			Cites: []reasoning.FragmentRef{{Shard: minedShard, Seq: minedSeq}},
		}},
	})
	if err != nil || ans.ReceiptToken == "" {
		return "", rem.AnchorTxID, fmt.Errorf("GroundedAnswer on mined %s:%d failed: err=%v ans=%+v", minedShard, minedSeq, err, ans)
	}
	vr, err := nodeA.mem.VerifyReceipt(ctx, ans.ReceiptToken)
	if err != nil || !vr.OK || vr.Verdict != "green" || vr.CitationsMined < 1 {
		return "", rem.AnchorTxID, fmt.Errorf("offline VerifyReceipt not green: err=%v vr=%+v", err, vr)
	}

	// Verify via HTTP GET /v1/verify/{token} + adversarial tamper rejection.
	httpVr, err := getJSON(hc, nodeA.ts.URL+"/v1/verify/"+ans.ReceiptToken, nodeA.apiToken)
	if err != nil || httpVr["ok"] != true || httpVr["verdict"] != "green" {
		return "", rem.AnchorTxID, fmt.Errorf("HTTP /v1/verify not green: err=%v got=%+v", err, httpVr)
	}
	tampered := ans.ReceiptToken[:len(ans.ReceiptToken)-4] + "ZZZZ"
	tamperedVr, err := getJSON(hc, nodeA.ts.URL+"/v1/verify/"+tampered, nodeA.apiToken)
	if err != nil || tamperedVr["ok"] != false || tamperedVr["verdict"] != "red" {
		return "", rem.AnchorTxID, fmt.Errorf("tampered nektarr1 MUST fail closed, got err=%v resp=%+v", err, tamperedVr)
	}

	// 3. Export .nkt Capsule from Node A and 3-way merge import into Node B.
	_, _, nktBytes, err := nodeA.mem.ExportCapsule(ctx, shard, "main", "")
	if err != nil || len(nktBytes) == 0 {
		return "", rem.AnchorTxID, fmt.Errorf("ExportCapsule: err=%v len=%d", err, len(nktBytes))
	}
	imp, err := nodeB.mem.ImportCapsule(ctx, nktBytes, "", "imported-"+runID, "main", true)
	if err != nil || imp == nil || !imp.Verification.OK || imp.Verification.AnchorsVerified < 1 || !imp.Verification.TrailerVerified {
		return "", rem.AnchorTxID, fmt.Errorf("ImportCapsule into Node B failed: err=%v imp=%+v", err, imp)
	}

	detail := fmt.Sprintf("anchor=%s, green nektarr1 (%s:%d, tamper=red), .nkt=%dB merged into NodeB",
		shortID(rem.AnchorTxID), minedShard, minedSeq, len(nktBytes))
	return detail, rem.AnchorTxID, nil
}

func findMinedMainnetFragment(ctx context.Context, nodeA *liveNode) (string, int64, string, error) {
	for _, cand := range []string{"mainnet-canary-dec2", "canary"} {
		frags, err := nodeA.mem.Recall(ctx, memory.RecallInput{Shard: cand, VerifySPV: true})
		if err != nil {
			continue
		}
		for _, f := range frags {
			if f.SPV != nil && f.SPV.OK && f.SPV.Settled && strings.TrimSpace(f.Text) != "" {
				return cand, f.Seq, f.Text, nil
			}
		}
	}
	return "", 0, "", errors.New("no mined Mainnet fragment found in mainnet-canary-dec2 or canary")
}

func runPhase3LiveOverlayCapsuleTrade(ctx context.Context, hc *http.Client, nodeA, nodeB *liveNode, overlay, runID string) (string, []string, error) {
	domain := "holistic" + runID
	sellShard := "market-" + runID
	secretFact := fmt.Sprintf("Live Mainnet Capsule secret payload (%s): atomic BRC-29 + BRC-369 delivery via overlay.nektar.run.", runID)

	rem, err := nodeA.mem.Remember(ctx, memory.RememberInput{
		Shard:      sellShard,
		Path:       "playbook.md",
		Text:       secretFact,
		Public:     true,
		Distilled:  true,
		AutoAnchor: true,
	})
	if err != nil {
		return "", nil, fmt.Errorf("seller Remember: %w", err)
	}

	if _, err := nodeA.broker.AnnounceSelf(ctx); err != nil {
		return "", []string{rem.AnchorTxID}, fmt.Errorf("Node A AnnounceSelf on %s: %w", overlay, err)
	}
	if _, err := nodeB.broker.AnnounceSelf(ctx); err != nil {
		return "", []string{rem.AnchorTxID}, fmt.Errorf("Node B AnnounceSelf on %s: %w", overlay, err)
	}

	armRes, err := nodeA.broker.ArmSell(ctx, market.SellInput{
		Shard:       sellShard,
		Domains:     []string{domain},
		PriceSats:   50,
		Description: "Live Mainnet holistic acceptance Capsule (" + runID + ")",
		AllowRaw:    true,
	})
	if err != nil {
		return "", []string{rem.AnchorTxID}, fmt.Errorf("ArmSell onto %s: %w", overlay, err)
	}
	if !armRes.QuotingReady {
		return "", []string{rem.AnchorTxID}, fmt.Errorf("ArmSell not quotingReady: blocked=%v", armRes.BlockedReasons)
	}

	// Verify Node A's LightBSV bfinger profile (tm_finger -> ls_finger) is live & cryptographically verified on overlay.nektar.run.
	var fingerVerified bool
	for attempt := 0; attempt < 6; attempt++ {
		if prof, _, fErr := nodeB.disc.LookupFingerProfileOnHostsCtx(ctx, []string{overlay}, nodeA.port.IdentityPubHex()); fErr == nil && prof != nil {
			fingerVerified = true
			break
		}
		time.Sleep(1500 * time.Millisecond)
	}
	if !fingerVerified {
		return "", []string{rem.AnchorTxID}, fmt.Errorf("Node A bfinger profile (%s) not verified via %s ls_finger", shortID(nodeA.port.IdentityPubHex()), overlay)
	}

	// Wake Node A's overlay listener and let NAT-only Node B buy Node A's Capsule through live overlay.nektar.run!
	// Flow: Node B broadcasts WantAd -> overlay ls_nektar -> Node A auto-quotes OfferAd -> NAT bbox BRC-29 + BRC-369 settlement.
	nodeA.broker.WakeLookup()
	deal, err := nodeB.broker.Want(ctx, market.WantRequest{
		Domains:        []string{domain},
		Question:       "Live Mainnet holistic acceptance Capsule " + runID,
		MaxSats:        100,
		TargetShard:    "bought/" + runID,
		CollectTimeout: 35 * time.Second,
	})
	if err != nil || deal == nil || deal.Status != "settled" {
		if deal != nil {
			return "", []string{rem.AnchorTxID, deal.PaymentTxID}, fmt.Errorf("live Mainnet Capsule trade failed: err=%v dealId=%s status=%s offer=%s payTx=%s dealErr=%q",
				err, deal.DealID, deal.Status, deal.ChosenOfferID, deal.PaymentTxID, deal.Error)
		}
		return "", []string{rem.AnchorTxID}, fmt.Errorf("live Mainnet Capsule trade failed: err=%v deal=<nil>", err)
	}
	if !strings.Contains(deal.DeliveredText, runID) {
		return "", []string{rem.AnchorTxID, deal.PaymentTxID}, fmt.Errorf("unexpected decrypted text: %q", deal.DeliveredText)
	}

	// Confirm the signed OfferAd was indexed live on https://overlay.nektar.run via POST /lookup (ls_nektar).
	offerLookupBody := fmt.Sprintf(`{"service":"ls_nektar","query":{"kind":"offer","domain":%q,"limit":10}}`, domain)
	var foundLiveOffer bool
	for attempt := 0; attempt < 4; attempt++ {
		lResp, lErr := hc.Post(overlay+"/lookup", "application/json", strings.NewReader(offerLookupBody))
		if lErr == nil && lResp.StatusCode == http.StatusOK {
			raw, _ := io.ReadAll(io.LimitReader(lResp.Body, 512<<10))
			_ = lResp.Body.Close()
			if strings.Contains(string(raw), `"kind":"offer"`) && strings.Contains(string(raw), `"beef"`) {
				foundLiveOffer = true
				break
			}
		} else if lResp != nil && lResp.Body != nil {
			_ = lResp.Body.Close()
		}
		time.Sleep(1 * time.Second)
	}
	if !foundLiveOffer {
		return "", []string{rem.AnchorTxID, deal.PaymentTxID}, fmt.Errorf("live OfferAd for domain %q not returned by %s/lookup after settlement", domain, overlay)
	}
	if deal.PaymentTxID != "" {
		time.Sleep(2 * time.Second)
		if err := verifyTxOnWoC(ctx, deal.PaymentTxID); err != nil {
			return "", []string{rem.AnchorTxID, deal.PaymentTxID}, fmt.Errorf("WoC check payment tx %s: %w", deal.PaymentTxID, err)
		}
	}

	txs := []string{rem.AnchorTxID, deal.PaymentTxID}
	detail := fmt.Sprintf("domain=%s, ls_finger+OfferAd live on overlay, NAT-only NodeB settled %d sats (tx=%s) & decrypted Capsule",
		domain, deal.PriceSats, shortID(deal.PaymentTxID))
	return detail, txs, nil
}

func runPhase4StandingOrderBounty(ctx context.Context, hc *http.Client, nodeB *liveNode, overlay, runID string) (string, error) {
	bountyDomain := "bounty" + runID
	so, err := nodeB.broker.StartStandingOrder(ctx, market.StandingOrderInput{
		Domains:    []string{bountyDomain},
		Query:      "Unmatched Mainnet standing-order bounty probe " + runID,
		MaxSats:    75,
		TTLSeconds: 600,
	})
	if err != nil {
		return "", fmt.Errorf("StartStandingOrder: %w", err)
	}

	lookupBody := fmt.Sprintf(`{"service":"ls_nektar","query":{"class":"live","domain":%q,"limit":10}}`, bountyDomain)
	var indexed bool
	for attempt := 0; attempt < 6; attempt++ {
		resp, err := hc.Post(overlay+"/lookup", "application/json", strings.NewReader(lookupBody))
		if err == nil && resp.StatusCode == http.StatusOK {
			raw, _ := io.ReadAll(io.LimitReader(resp.Body, 512<<10))
			_ = resp.Body.Close()
			if strings.Contains(string(raw), `"beef"`) {
				indexed = true
				break
			}
		} else if resp != nil && resp.Body != nil {
			_ = resp.Body.Close()
		}
		time.Sleep(1500 * time.Millisecond)
	}
	if !indexed {
		return "", fmt.Errorf("StandingOrder %s not indexed on %s/lookup for domain %s", so.OrderID, overlay, bountyDomain)
	}
	return fmt.Sprintf("order=%s (max 75 sats, 0 sats spent) indexed live on %s", so.OrderID, overlay), nil
}

func runPhase5Mode2WasmBox(ctx context.Context, hc *http.Client, nodeA, nodeB *liveNode, runID string) (string, []string, error) {
	boxName := "holistic-box-" + runID
	entry, err := nodeA.mem.PublishTEESkill(ctx, memory.PublishTEESkillInput{
		Name:          boxName,
		Version:       "1.0.0",
		Description:   "Mainnet holistic Mode 2 HTTP 402 deterministic WASM Box",
		WasmBytes:     sandbox.DemoDecisionSkillWasm(),
		CallPriceSats: 25,
		ExecutionMode: "hosted",
		Domains:       []string{"skills"},
	})
	if err != nil {
		return "", nil, fmt.Errorf("PublishTEESkill: %w", err)
	}

	invokeURL := nodeA.ts.URL + "/v1/boxes/invoke"

	// 1. Pre-pay invalid input MUST return 400 (0 sats spent).
	badBody, _ := json.Marshal(map[string]any{"box": boxName, "input": "NOT-JSON"})
	badResp, err := hc.Post(invokeURL, "application/json", bytes.NewReader(badBody))
	if err != nil {
		return "", nil, fmt.Errorf("bad input POST: %w", err)
	}
	_ = badResp.Body.Close()
	if badResp.StatusCode != http.StatusBadRequest {
		return "", nil, fmt.Errorf("expected HTTP 400 pre-pay rejection, got %d", badResp.StatusCode)
	}

	// 2. Valid input without payment MUST return HTTP 402 Payment Required.
	goodBody, _ := json.Marshal(map[string]any{"box": boxName, "input": map[string]any{"age": 42, "run": runID}})
	unpaidResp, err := hc.Post(invokeURL, "application/json", bytes.NewReader(goodBody))
	if err != nil {
		return "", nil, fmt.Errorf("unpaid POST: %w", err)
	}
	_ = unpaidResp.Body.Close()
	if unpaidResp.StatusCode != http.StatusPaymentRequired {
		return "", nil, fmt.Errorf("expected HTTP 402 Payment Required, got %d", unpaidResp.StatusCode)
	}

	// 3. Node B pays 25 real Mainnet sats via BRC-29 to Node A's identity pubkey.
	payRes, err := nodeB.port.Send(ctx, nwallet.SendArgs{
		ToIdentityKey: nodeA.port.IdentityPubHex(),
		Satoshis:      25,
		Description:   "nektar mainnet box call " + boxName,
	})
	if err != nil {
		return "", nil, fmt.Errorf("Node B BRC-29 pay 25 sats: %w", err)
	}

	hdrJSON, _ := json.Marshal(server.BRC105PaymentHeader{
		TxID:              payRes.TxID,
		AmountSats:        payRes.Satoshis,
		BEEFHex:           payRes.BEEFHex,
		OutputIndex:       payRes.OutputIndex,
		DerivationPrefix:  payRes.DerivationPrefix,
		DerivationSuffix:  payRes.DerivationSuffix,
		SenderIdentityKey: payRes.SenderIdentityKey,
	})

	// 4. Invoke Box with X-BSV-Payment header.
	req, _ := http.NewRequestWithContext(ctx, http.MethodPost, invokeURL, bytes.NewReader(goodBody))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-BSV-Payment", string(hdrJSON))
	paidResp, err := hc.Do(req)
	if err != nil {
		return "", []string{payRes.TxID}, fmt.Errorf("paid invoke POST: %w", err)
	}
	rawPaid, _ := io.ReadAll(io.LimitReader(paidResp.Body, 512<<10))
	_ = paidResp.Body.Close()
	if paidResp.StatusCode != http.StatusOK {
		return "", []string{payRes.TxID}, fmt.Errorf("paid invoke HTTP %d: %s", paidResp.StatusCode, string(rawPaid))
	}
	var boxOut server.HostedSkillInvokeResponse
	if err := json.Unmarshal(rawPaid, &boxOut); err != nil || !boxOut.OK || !strings.HasPrefix(boxOut.ReceiptToken, sandbox.ExecutionReceiptPrefix) {
		return "", []string{payRes.TxID}, fmt.Errorf("invalid box response: err=%v raw=%s", err, string(rawPaid))
	}
	if !strings.Contains(boxOut.Output, `"decision":"approved"`) {
		return "", []string{payRes.TxID}, fmt.Errorf("unexpected WASM output: %q", boxOut.Output)
	}

	// 5. Verify nektarx1.* offline AND via HTTP /v1/verify/{token} + tamper rejection.
	if _, err := sandbox.VerifyExecutionReceipt(boxOut.ReceiptToken); err != nil {
		return "", []string{payRes.TxID}, fmt.Errorf("offline VerifyExecutionReceipt: %w", err)
	}
	httpBoxVr, err := getJSON(hc, nodeA.ts.URL+"/v1/verify/"+boxOut.ReceiptToken, nodeA.apiToken)
	if err != nil || httpBoxVr["ok"] != true || httpBoxVr["verdict"] != "green" || httpBoxVr["kind"] != "box" {
		return "", []string{payRes.TxID}, fmt.Errorf("HTTP /v1/verify/nektarx1 failed: err=%v got=%+v", err, httpBoxVr)
	}
	tamperedBox := boxOut.ReceiptToken[:len(boxOut.ReceiptToken)-4] + "ZZZZ"
	httpBadBox, err := getJSON(hc, nodeA.ts.URL+"/v1/verify/"+tamperedBox, nodeA.apiToken)
	if err != nil || httpBadBox["ok"] != false || httpBadBox["verdict"] != "red" {
		return "", []string{payRes.TxID}, fmt.Errorf("tampered nektarx1 MUST fail closed, got err=%v resp=%+v", err, httpBadBox)
	}

	// 6. Idempotent retry (same tx + same input -> 200 OK) & replay attack (same tx + different input -> 409).
	retryReq, _ := http.NewRequestWithContext(ctx, http.MethodPost, invokeURL, bytes.NewReader(goodBody))
	retryReq.Header.Set("Content-Type", "application/json")
	retryReq.Header.Set("X-BSV-Payment", string(hdrJSON))
	retryResp, err := hc.Do(retryReq)
	if err != nil {
		return "", []string{payRes.TxID}, fmt.Errorf("idempotent retry: %w", err)
	}
	_ = retryResp.Body.Close()
	if retryResp.StatusCode != http.StatusOK {
		return "", []string{payRes.TxID}, fmt.Errorf("idempotent retry expected 200, got %d", retryResp.StatusCode)
	}

	diffBody, _ := json.Marshal(map[string]any{"box": boxName, "input": map[string]any{"age": 99, "attack": true}})
	replayReq, _ := http.NewRequestWithContext(ctx, http.MethodPost, invokeURL, bytes.NewReader(diffBody))
	replayReq.Header.Set("Content-Type", "application/json")
	replayReq.Header.Set("X-BSV-Payment", string(hdrJSON))
	replayResp, err := hc.Do(replayReq)
	if err != nil {
		return "", []string{payRes.TxID}, fmt.Errorf("replay check: %w", err)
	}
	_ = replayResp.Body.Close()
	if replayResp.StatusCode != http.StatusConflict {
		return "", []string{payRes.TxID}, fmt.Errorf("replay attack expected HTTP 409, got %d", replayResp.StatusCode)
	}

	time.Sleep(2 * time.Second)
	if err := verifyTxOnWoC(ctx, payRes.TxID); err != nil {
		return "", []string{payRes.TxID}, fmt.Errorf("WoC check box payment tx %s: %w", payRes.TxID, err)
	}

	detail := fmt.Sprintf("box=%s (commit=%s), 400->402->25sat BRC-29 (tx=%s)->wazero %dms->nektarx1 green, retry=200, replay=409",
		boxName, shortID(entry.CommitHash), shortID(payRes.TxID), boxOut.ElapsedMs)
	return detail, []string{payRes.TxID}, nil
}

func runPhase6AIClientSurfaces(ctx context.Context, hc *http.Client, nodeA *liveNode, proxySawMem, proxyLeakedSecret *bool) (string, error) {
	// 1. Stdio MCP bridge (initialize + tools/call recall).
	stdioIn := strings.Join([]string{
		`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-03-26","capabilities":{},"clientInfo":{"name":"mainnet-holistic","version":"0.1.0"}}}`,
		`{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"recall","arguments":{"memory":"canary"}}}`,
	}, "\n") + "\n"
	var stdioOut bytes.Buffer
	if err := server.RunStdioBridge(ctx, nodeA.ts.URL, nodeA.apiToken, strings.NewReader(stdioIn), &stdioOut); err != nil {
		return "", fmt.Errorf("Stdio MCP bridge: %w", err)
	}
	if !strings.Contains(stdioOut.String(), "NektarAnchor") && !strings.Contains(stdioOut.String(), "canary") {
		return "", fmt.Errorf("Stdio MCP recall missing expected memory: %s", stdioOut.String())
	}

	// 2. Streamable HTTP MCP (/mcp).
	mcpReq, _ := http.NewRequestWithContext(ctx, http.MethodPost, nodeA.ts.URL+"/mcp",
		strings.NewReader(`{"jsonrpc":"2.0","id":10,"method":"tools/call","params":{"name":"recall","arguments":{"memory":"canary"}}}`))
	mcpReq.Header.Set("Authorization", "Bearer "+nodeA.apiToken)
	mcpReq.Header.Set("Content-Type", "application/json")
	mcpReq.Header.Set("Accept", "application/json, text/event-stream")
	mcpResp, err := hc.Do(mcpReq)
	if err != nil {
		return "", fmt.Errorf("HTTP /mcp: %w", err)
	}
	mcpRaw, _ := io.ReadAll(io.LimitReader(mcpResp.Body, 512<<10))
	_ = mcpResp.Body.Close()
	if mcpResp.StatusCode != http.StatusOK || !strings.Contains(string(mcpRaw), "canary") {
		return "", fmt.Errorf("HTTP /mcp unexpected status=%d body=%s", mcpResp.StatusCode, string(mcpRaw))
	}

	// 3. L0 Transparent OpenAI LLM Proxy (/v1/proxy/openai/v1/chat/completions).
	proxyBody := `{"model":"gpt-4o-mini","messages":[{"role":"user","content":"What did our Mainnet canary verify?"}]}`
	pReq, _ := http.NewRequestWithContext(ctx, http.MethodPost, nodeA.ts.URL+"/v1/proxy/openai/v1/chat/completions", strings.NewReader(proxyBody))
	pReq.Header.Set("Authorization", "Bearer dummy-openai-key")
	pReq.Header.Set("X-Nektar-Token", nodeA.apiToken)
	pReq.Header.Set("Content-Type", "application/json")
	pResp, err := hc.Do(pReq)
	if err != nil {
		return "", fmt.Errorf("L0 OpenAI proxy: %w", err)
	}
	pRaw, _ := io.ReadAll(io.LimitReader(pResp.Body, 512<<10))
	_ = pResp.Body.Close()
	if pResp.StatusCode != http.StatusOK || !strings.Contains(string(pRaw), "L0 proxy verified") {
		return "", fmt.Errorf("L0 proxy HTTP %d: %s", pResp.StatusCode, string(pRaw))
	}
	if *proxyLeakedSecret {
		return "", errors.New("L0 proxy leaked vault secret to upstream LLM")
	}

	// 4. A2A AgentCard (/.well-known/agent.json) + POST /a2a.
	card, err := getJSON(hc, nodeA.ts.URL+"/.well-known/agent.json", "")
	if err != nil || card["identityPub"] == "" {
		return "", fmt.Errorf("A2A agent.json failed: err=%v card=%+v", err, card)
	}
	a2aBody := `{"jsonrpc":"2.0","id":1,"method":"tasks/send","params":{"id":"holistic-a2a-1","message":{"role":"user","parts":[{"type":"text","text":"recall canary"}]}}}`
	a2aReq, _ := http.NewRequestWithContext(ctx, http.MethodPost, nodeA.ts.URL+"/a2a", strings.NewReader(a2aBody))
	a2aReq.Header.Set("Authorization", "Bearer "+nodeA.apiToken)
	a2aReq.Header.Set("Content-Type", "application/json")
	a2aResp, err := hc.Do(a2aReq)
	if err != nil {
		return "", fmt.Errorf("POST /a2a: %w", err)
	}
	a2aRaw, _ := io.ReadAll(io.LimitReader(a2aResp.Body, 512<<10))
	_ = a2aResp.Body.Close()
	if a2aResp.StatusCode != http.StatusOK || !strings.Contains(string(a2aRaw), `"jsonrpc"`) {
		return "", fmt.Errorf("POST /a2a HTTP %d: %s", a2aResp.StatusCode, string(a2aRaw))
	}

	return fmt.Sprintf("Stdio MCP OK, HTTP /mcp OK, L0 OpenAI Proxy OK (memInjected=%v), A2A card+RPC OK", *proxySawMem), nil
}

func runPhase7BsecretAndBweb(ctx context.Context, hc *http.Client, nodeA *liveNode, runID string, waitBweb bool) (string, error) {
	// 1. Store & read secret via bsecret Vault KV v2 API; assert zero plaintext on disk.
	secretVal := "sk-mainnet-vault-secret-" + runID
	putBody, _ := json.Marshal(map[string]string{"value": secretVal})
	putReq, _ := http.NewRequestWithContext(ctx, http.MethodPut, nodeA.ts.URL+"/v1/secrets/holistic/apikey", bytes.NewReader(putBody))
	putReq.Header.Set("Authorization", "Bearer "+nodeA.operatorToken)
	putReq.Header.Set("Content-Type", "application/json")
	putResp, err := hc.Do(putReq)
	if err != nil {
		return "", fmt.Errorf("PUT /v1/secrets: %w", err)
	}
	putRaw, _ := io.ReadAll(io.LimitReader(putResp.Body, 64<<10))
	_ = putResp.Body.Close()
	if putResp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("PUT /v1/secrets HTTP %d: %s", putResp.StatusCode, string(putRaw))
	}

	kvGot, err := getJSON(hc, nodeA.ts.URL+"/v1/vault/holistic/data/apikey", nodeA.operatorToken)
	if err != nil {
		return "", fmt.Errorf("GET /v1/vault: %w", err)
	}
	rawKV, _ := json.Marshal(kvGot)
	if !strings.Contains(string(rawKV), secretVal) {
		return "", fmt.Errorf("Vault KV v2 did not return stored secret: %s", string(rawKV))
	}

	// Assert secret plaintext does NOT appear in raw SQLite bytes.
	rawDB, err := os.ReadFile(filepath.Join(nodeA.dir, "nektar.sqlite"))
	if err == nil && bytes.Contains(rawDB, []byte(secretVal)) {
		return "", errors.New("bsecret plaintext leaked into nektar.sqlite on disk")
	}

	bwebNote := "bweb fast-mode (skip 1-block wait; pass -wait-bweb to publish live)"
	if waitBweb {
		pubBody, _ := json.Marshal(map[string]any{"memory": "holistic-" + runID, "hosts": []string{"holistic.nektar.run"}})
		pubReq, _ := http.NewRequestWithContext(ctx, http.MethodPost, nodeA.ts.URL+"/v1/bweb/publish", bytes.NewReader(pubBody))
		pubReq.Header.Set("Authorization", "Bearer "+nodeA.operatorToken)
		pubReq.Header.Set("Content-Type", "application/json")
		pubResp, pErr := hc.Do(pubReq)
		if pErr != nil {
			return "", fmt.Errorf("POST /v1/bweb/publish: %w", pErr)
		}
		pRaw, _ := io.ReadAll(io.LimitReader(pubResp.Body, 64<<10))
		_ = pubResp.Body.Close()
		if pubResp.StatusCode != http.StatusOK {
			return "", fmt.Errorf("POST /v1/bweb/publish HTTP %d: %s", pubResp.StatusCode, string(pRaw))
		}
		bwebNote = "bweb live Mainnet site published OK"
	}

	return fmt.Sprintf("bsecret Vault KV v2 OK (0 plaintext bytes in nektar.sqlite); %s", bwebNote), nil
}

func runPhase8SecurityAndBackupRestore(ctx context.Context, hc *http.Client, nodeA *liveNode, tmpRoot string) (string, error) {
	// 1. Unauthenticated access to operator-protected /v1/secrets MUST fail closed (401).
	unauthReq, _ := http.NewRequestWithContext(ctx, http.MethodGet, nodeA.ts.URL+"/v1/vault/holistic/data/apikey", nil)
	unauthResp, err := hc.Do(unauthReq)
	if err != nil {
		return "", fmt.Errorf("unauth check: %w", err)
	}
	_ = unauthResp.Body.Close()
	if unauthResp.StatusCode != http.StatusUnauthorized {
		return "", fmt.Errorf("expected HTTP 401 on unauthenticated vault read, got %d", unauthResp.StatusCode)
	}

	// 2. SpendGuard MUST block an over-cap send (999,999 sats > 50,000 daily cap) BEFORE broadcast.
	if _, sgErr := nodeA.port.Send(ctx, nwallet.SendArgs{
		ToAddress:   "1N4DevjkraLveKYb4czQgm5nbvdgfT4HAR",
		Satoshis:    999999,
		Description: "spendguard over-cap test",
	}); sgErr == nil {
		return "", errors.New("SpendGuard failed to block 999,999-sat over-cap spend")
	}

	// 3. BRC-42 encrypted WAL backup -> verify -> clean-room restore!
	archivePath := filepath.Join(tmpRoot, "holistic-mainnet.nktbak")
	man, _, _, err := backup.CreateEncryptedArchiveToFile(ctx, nodeA.db, nodeA.port, nodeA.dir, archivePath)
	if err != nil {
		return "", fmt.Errorf("CreateEncryptedArchiveToFile: %w", err)
	}
	verMan, err := backup.VerifyArchiveFile(ctx, nodeA.port.WalletInterface(), archivePath)
	if err != nil || verMan == nil || len(verMan.Files) == 0 {
		return "", fmt.Errorf("VerifyArchiveFile: err=%v man=%+v", err, verMan)
	}
	restoreDir := filepath.Join(tmpRoot, "clean-restore")
	restMan, err := backup.RestoreArchiveFile(ctx, nodeA.port.WalletInterface(), archivePath, restoreDir)
	if err != nil || restMan == nil {
		return "", fmt.Errorf("RestoreArchiveFile: err=%v", err)
	}
	restDB, err := store.Open(filepath.Join(restoreDir, "nektar.sqlite"))
	if err != nil {
		return "", fmt.Errorf("open restored nektar.sqlite: %w", err)
	}
	frags, err := restDB.ListFragments("canary")
	_ = restDB.Close()
	if err != nil || len(frags) == 0 {
		return "", fmt.Errorf("restored SQLite missing canary memory: err=%v count=%d", err, len(frags))
	}
	st, _ := os.Stat(archivePath)
	return fmt.Sprintf("401 auth OK, SpendGuard blocked over-cap OK, BRC-42 backup (%d files, %dB) verified & clean-room restored (%d canary frags)",
		len(man.Files), st.Size(), len(frags)), nil
}

func getJSON(hc *http.Client, url, bearer string) (map[string]any, error) {
	req, err := http.NewRequest(http.MethodGet, url, nil)
	if err != nil {
		return nil, err
	}
	if bearer != "" {
		req.Header.Set("Authorization", "Bearer "+bearer)
	}
	resp, err := hc.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	var out map[string]any
	if err := json.NewDecoder(io.LimitReader(resp.Body, 512<<10)).Decode(&out); err != nil {
		return nil, fmt.Errorf("HTTP %d decode: %w", resp.StatusCode, err)
	}
	return out, nil
}

func verifyTxOnWoC(ctx context.Context, txid string) error {
	hc := &http.Client{Timeout: 12 * time.Second}
	url := "https://api.whatsonchain.com/v1/bsv/main/tx/" + strings.TrimSpace(txid)
	var lastErr error
	for attempt := 0; attempt < 5; attempt++ {
		req, _ := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
		resp, err := hc.Do(req)
		if err == nil && resp.StatusCode == http.StatusOK {
			_ = resp.Body.Close()
			return nil
		}
		if resp != nil {
			lastErr = fmt.Errorf("WoC HTTP %d", resp.StatusCode)
			_ = resp.Body.Close()
		} else {
			lastErr = err
		}
		time.Sleep(1500 * time.Millisecond)
	}
	return lastErr
}

func shortID(s string) string {
	if len(s) <= 12 {
		return s
	}
	return s[:12]
}
