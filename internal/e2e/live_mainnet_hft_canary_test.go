//go:build live_mainnet_trade

package e2e_test

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/kryptokrates/nektar/internal/bstack"
	"github.com/kryptokrates/nektar/internal/chain"
	"github.com/kryptokrates/nektar/internal/core"
	"github.com/kryptokrates/nektar/internal/discovery"
	"github.com/kryptokrates/nektar/internal/eventbus"
	"github.com/kryptokrates/nektar/internal/market"
	"github.com/kryptokrates/nektar/internal/memory"
	"github.com/kryptokrates/nektar/internal/reasoning"
	"github.com/kryptokrates/nektar/internal/sandbox"
	"github.com/kryptokrates/nektar/internal/server"
	"github.com/kryptokrates/nektar/internal/spendpolicy"
	"github.com/kryptokrates/nektar/internal/store"
	nwallet "github.com/kryptokrates/nektar/internal/wallet"
)

const (
	// Hard gross funding cap across both ephemeral Mainnet canary nodes (strictly <= 5,000 sats).
	maxCanaryGrossSats = uint64(5_000)
	sellerCanaryFund   = uint64(1_800)
	buyerCanaryFund    = uint64(3_000)

	mainnetEUHubURL = "https://overlay.nektar.run"
	mainnetUSHubURL = "https://overlay2.nektar.run"
)

type mainnetCanaryTreasury struct {
	daemonURL  string
	authToken  string
	directPort *chain.Port
	masterAddr string
	httpClient *http.Client
	mu         sync.Mutex
}

func openMainnetCanaryTreasury(t *testing.T, ctx context.Context, mainDir string) *mainnetCanaryTreasury {
	t.Helper()
	hc := &http.Client{Timeout: 45 * time.Second}

	// Probe live Mainnet daemon via server.DetectLiveDaemon(mainDir) so we never collide with its SQLite / instance locks.
	if info, ok := server.DetectLiveDaemon(mainDir); ok && info != nil {
		token := strings.TrimSpace(os.Getenv("NEKTAR_OPERATOR_TOKEN"))
		if token == "" {
			if rawOp, err := os.ReadFile(filepath.Join(mainDir, "operator-token")); err == nil && len(strings.TrimSpace(string(rawOp))) > 0 {
				token = strings.TrimSpace(string(rawOp))
			}
		}
		if token == "" {
			token = info.AuthToken
		}
		daemonURL := strings.TrimRight(info.URL, "/")
		req, _ := http.NewRequestWithContext(ctx, http.MethodGet, daemonURL+"/v1/wallet", nil)
		if token != "" {
			req.Header.Set("Authorization", "Bearer "+token)
		}
		if resp, err := hc.Do(req); err == nil && resp.StatusCode == http.StatusOK {
			var st struct {
				Network     string `json:"network"`
				FundAddress string `json:"fundAddress"`
				BalanceSats uint64 `json:"balanceSats"`
			}
			_ = json.NewDecoder(resp.Body).Decode(&st)
			_ = resp.Body.Close()
			if (st.Network == "main" || st.Network == "mainnet") && st.FundAddress != "" {
				if st.BalanceSats < maxCanaryGrossSats+1_000 {
					t.Fatalf("insufficient Mainnet balance on %s: have %d sats, need >= %d sats", st.FundAddress, st.BalanceSats, maxCanaryGrossSats+1_000)
				}
				t.Logf("[Mainnet Canary] Connected to live Mainnet daemon %s (master=%s balance=%d sats)", daemonURL, st.FundAddress, st.BalanceSats)
				return &mainnetCanaryTreasury{
					daemonURL:  daemonURL,
					authToken:  token,
					masterAddr: st.FundAddress,
					httpClient: hc,
				}
			}
		} else if resp != nil {
			_ = resp.Body.Close()
		}
	}

	// Fallback: open ~/.nektar/main directly when no Mainnet daemon is running.
	port, err := chain.Open(ctx, chain.Config{
		Network:        "main",
		DataDir:        mainDir,
		MainnetConfirm: "I_UNDERSTAND",
		SpendGuard: core.SpendGuardOpts{
			MaxFeeSatsPerTx: 1_000,
			MaxSpendSatsDay: maxCanaryGrossSats + 1_000,
		},
	})
	if err != nil {
		t.Fatalf("open Mainnet treasury (%s): %v", mainDir, err)
	}
	t.Cleanup(func() { _ = port.Close() })
	_, _ = port.SyncFull(ctx)
	addr, err := port.FundAddress()
	if err != nil {
		t.Fatalf("treasury FundAddress: %v", err)
	}
	if port.BalanceSats() < maxCanaryGrossSats+1_000 {
		t.Fatalf("insufficient Mainnet balance on %s: have %d sats, need >= %d sats", addr, port.BalanceSats(), maxCanaryGrossSats+1_000)
	}
	return &mainnetCanaryTreasury{
		directPort: port,
		masterAddr: addr,
		httpClient: hc,
	}
}

func (tr *mainnetCanaryTreasury) FundNode(ctx context.Context, dstPort *chain.Port, sats uint64, chunks int, desc string) ([]string, uint64, error) {
	tr.mu.Lock()
	defer tr.mu.Unlock()

	if chunks <= 0 {
		chunks = 1
	}
	dstAddr, err := dstPort.FundAddress()
	if err != nil {
		return nil, 0, err
	}

	var txids []string
	var totalFees uint64
	part := sats / uint64(chunks)
	for i := range chunks {
		amt := part
		if i == chunks-1 {
			amt = sats - part*uint64(chunks-1)
		}
		txid, fee, fErr := tr.sendSingleChunkLocked(ctx, dstPort, dstAddr, amt, fmt.Sprintf("%s (%d/%d)", desc, i+1, chunks))
		if fErr != nil {
			return txids, totalFees, fErr
		}
		txids = append(txids, txid)
		totalFees += fee
	}
	return txids, totalFees, nil
}

func (tr *mainnetCanaryTreasury) sendSingleChunkLocked(ctx context.Context, dstPort *chain.Port, dstAddr string, sats uint64, desc string) (string, uint64, error) {
	if tr.directPort != nil {
		tx, txid, sErr := tr.directPort.SendToAddress(ctx, dstAddr, sats)
		if sErr != nil {
			return "", 0, sErr
		}
		if ab, aErr := nwallet.SafeAtomicBEEF(tx); aErr == nil && len(ab) > 0 {
			if _, iErr := dstPort.ImportBEEF(ctx, ab); iErr != nil {
				_, _ = dstPort.AdoptReceived(ctx, tx)
			}
		} else {
			_, _ = dstPort.AdoptReceived(ctx, tx)
		}
		return txid, 0, nil
	}

	body, _ := json.Marshal(map[string]any{
		"toAddress":   dstAddr,
		"sats":        sats,
		"description": desc,
		"confirm":     "I_UNDERSTAND",
	})
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, tr.daemonURL+"/v1/wallet/send", bytes.NewReader(body))
	if err != nil {
		return "", 0, err
	}
	req.Header.Set("Content-Type", "application/json")
	if tr.authToken != "" {
		req.Header.Set("Authorization", "Bearer "+tr.authToken)
	}
	resp, err := tr.httpClient.Do(req)
	if err != nil {
		return "", 0, err
	}
	defer func() { _ = resp.Body.Close() }()
	rawResp, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != http.StatusOK {
		return "", 0, fmt.Errorf("daemon /v1/wallet/send HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(rawResp)))
	}
	var sr nwallet.SendResult
	if err := json.Unmarshal(rawResp, &sr); err != nil {
		return "", 0, fmt.Errorf("decode SendResult: %w", err)
	}
	if sr.BEEFHex != "" {
		beefBytes, dErr := hex.DecodeString(sr.BEEFHex)
		if dErr != nil {
			return "", 0, dErr
		}
		if _, iErr := dstPort.ImportBEEF(ctx, beefBytes); iErr != nil {
			if _, txErr := dstPort.ImportTxID(ctx, sr.TxID); txErr != nil {
				return "", 0, fmt.Errorf("import funded BEEF (%v) and txid (%v)", iErr, txErr)
			}
		}
	} else if _, txErr := dstPort.ImportTxID(ctx, sr.TxID); txErr != nil {
		return "", 0, fmt.Errorf("import funded txid %s: %w", sr.TxID, txErr)
	}
	return sr.TxID, sr.FeeSats, nil
}

func (tr *mainnetCanaryTreasury) ImportSweepBack(ctx context.Context, res *nwallet.SweepResult) {
	if res == nil {
		return
	}
	tr.mu.Lock()
	defer tr.mu.Unlock()

	if tr.directPort != nil {
		for i, beef := range res.BEEFs {
			if len(beef) > 0 {
				if _, err := tr.directPort.ImportBEEF(ctx, beef); err == nil {
					continue
				}
			}
			if i < len(res.TxIDs) {
				_, _ = tr.directPort.ImportTxID(ctx, res.TxIDs[i])
			}
		}
		return
	}

	for i, txid := range res.TxIDs {
		payload := map[string]any{"txid": txid}
		if i < len(res.BEEFs) && len(res.BEEFs[i]) > 0 {
			payload["beefHex"] = hex.EncodeToString(res.BEEFs[i])
		}
		body, _ := json.Marshal(payload)
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, tr.daemonURL+"/v1/wallet/import", bytes.NewReader(body))
		if err != nil {
			continue
		}
		req.Header.Set("Content-Type", "application/json")
		if tr.authToken != "" {
			req.Header.Set("Authorization", "Bearer "+tr.authToken)
		}
		if resp, dErr := tr.httpClient.Do(req); dErr == nil && resp != nil {
			_, _ = io.Copy(io.Discard, resp.Body)
			_ = resp.Body.Close()
		}
	}
}

type mainnetCanaryNode struct {
	Name   string
	Dir    string
	DB     *store.DB
	Port   *chain.Port
	Mem    *memory.Service
	Eng    *market.Engine
	Disc   *discovery.Service
	Broker *market.Broker
	App    *server.App
	TS     *httptest.Server
}

func canaryRandHex(n int) string {
	b := make([]byte, n)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}

func fetchHubBboxOffice(ctx context.Context, hubURL string) string {
	hc := &http.Client{Timeout: 8 * time.Second}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, hubURL+"/manifest.json", nil)
	if err != nil {
		return ""
	}
	resp, err := hc.Do(req)
	if err != nil {
		return ""
	}
	defer func() { _ = resp.Body.Close() }()
	var doc struct {
		Metanet struct {
			Handles struct {
				Messagebox string `json:"messagebox"`
			} `json:"handles"`
		} `json:"metanet"`
	}
	_ = json.NewDecoder(resp.Body).Decode(&doc)
	return strings.TrimSpace(doc.Metanet.Handles.Messagebox)
}

// TestLiveMainnetTwoNodeHFTCanary executes a strictly budget-capped (<= 5,000 sats gross)
// two-node Mainnet trading canary across real cross-continent production Hubs:
//   - SellerNodeA docked strictly on https://overlay.nektar.run (Hetzner EU)
//   - BuyerNodeB docked strictly on https://overlay2.nektar.run (GCP US)
//   - Pre-persists recovery WIFs before funding; sweeps 100% of remaining funds back to master wallet on cleanup
//   - Runs 10 sequential + 5 parallel Mainnet Capsule & WASM Box trades + Memory->Box pipeline
func TestLiveMainnetTwoNodeHFTCanary(t *testing.T) {
	if strings.TrimSpace(os.Getenv("NEKTAR_MAINNET_CONFIRM")) != "I_UNDERSTAND" {
		t.Fatal("Mainnet canary requires NEKTAR_MAINNET_CONFIRM=I_UNDERSTAND")
	}
	if sellerCanaryFund+buyerCanaryFund > maxCanaryGrossSats {
		t.Fatalf("canary gross funding %d exceeds hard cap %d", sellerCanaryFund+buyerCanaryFund, maxCanaryGrossSats)
	}
	// Permit BuyerNodeB to dial SellerNodeA's local HTTP server after discovering SellerNodeA across live EU->US HTTPS Hubs.
	t.Setenv("NEKTAR_ALLOW_LOCAL_PEERS", "1")

	ctx, cancel := context.WithTimeout(context.Background(), 9*time.Minute)
	defer cancel()

	home, err := os.UserHomeDir()
	if err != nil {
		t.Fatalf("UserHomeDir: %v", err)
	}
	mainDir := strings.TrimSpace(os.Getenv("NEKTAR_MAINNET_DIR"))
	if mainDir == "" {
		mainDir = filepath.Join(home, ".nektar", "main")
	}
	recoveryDir := filepath.Join(mainDir, "canary-recovery", time.Now().UTC().Format("20060102-150405"))
	if err := os.MkdirAll(recoveryDir, 0o700); err != nil {
		t.Fatalf("mkdir recoveryDir: %v", err)
	}

	treasury := openMainnetCanaryTreasury(t, ctx, mainDir)
	euOffice := fetchHubBboxOffice(ctx, mainnetEUHubURL)
	usOffice := fetchHubBboxOffice(ctx, mainnetUSHubURL)

	var (
		grossFunded    atomic.Uint64
		totalSweptBack atomic.Uint64
		sweepFees      atomic.Uint64
		fundFees       atomic.Uint64
	)

	openCanaryNode := func(name string, fundSats uint64, fundChunks int, hubURL, office string, fuelCount int, fuelDenom uint64) *mainnetCanaryNode {
		if grossFunded.Load()+fundSats > maxCanaryGrossSats {
			t.Fatalf("BUDGET GUARD TRIPPED: funding %s (%d sats) would exceed %d sat ceiling", name, fundSats, maxCanaryGrossSats)
		}
		dir := t.TempDir()
		db, oErr := store.Open(filepath.Join(dir, "nektar.sqlite"))
		if oErr != nil {
			t.Fatalf("%s store.Open: %v", name, oErr)
		}
		t.Cleanup(func() { _ = db.Close() })

		port, pErr := chain.Open(ctx, chain.Config{
			Network:                  "main",
			DataDir:                  dir,
			MainnetConfirm:           "I_UNDERSTAND",
			WalletProfile:            "throughput",
			ZeroConfMaxSats:          200,
			ZeroConfMaxAggregateSats: 5_000,
			SpendGuard: core.SpendGuardOpts{
				StatePath:       filepath.Join(dir, "spend-guard.json"),
				MaxFeeSatsPerTx: 500,
				MaxSpendSatsDay: maxCanaryGrossSats,
			},
		})
		if pErr != nil {
			t.Fatalf("%s chain.Open(main): %v", name, pErr)
		}
		t.Cleanup(func() { _ = port.Close() })

		// CRITICAL CUSTODY SAFETY: Persist identity.json recovery key BEFORE sending a single Mainnet satoshi!
		idBytes, rErr := os.ReadFile(filepath.Join(dir, "wallet", "identity.json"))
		if rErr != nil || len(idBytes) == 0 {
			t.Fatalf("refusing to fund %s: missing wallet/identity.json backup (%v)", name, rErr)
		}
		backupFile := filepath.Join(recoveryDir, name+"-identity.json")
		if wErr := os.WriteFile(backupFile, idBytes, 0o600); wErr != nil {
			t.Fatalf("refusing to fund %s: failed writing recovery backup %s: %v", name, backupFile, wErr)
		}

		// Register automatic sweep-back BEFORE funding so even partial initialization sweeps cleanly.
		t.Cleanup(func() {
			if port.BalanceSats() <= 150 {
				return
			}
			sCtx, sCancel := context.WithTimeout(context.Background(), 35*time.Second)
			defer sCancel()
			res, swErr := port.Sweep(sCtx, nwallet.SweepArgs{
				ToAddress:     treasury.masterAddr,
				OverrideGuard: true,
			})
			if swErr != nil {
				t.Logf("[Mainnet Canary] warning: %s sweep-back error (recovery key saved at %s): %v", name, backupFile, swErr)
				return
			}
			if res != nil && res.SweptSats > 0 {
				totalSweptBack.Add(res.SweptSats)
				sweepFees.Add(res.TotalFeeSats)
				treasury.ImportSweepBack(sCtx, res)
				t.Logf("[Mainnet Canary] Swept %d sats (fee=%d, txs=%v) from %s -> %s",
					res.SweptSats, res.TotalFeeSats, res.TxIDs, name, treasury.masterAddr)
			}
		})

		txids, fFee, fErr := treasury.FundNode(ctx, port, fundSats, fundChunks, "nektar mainnet hft canary "+name)
		if fErr != nil {
			t.Fatalf("fund %s (%d sats): %v", name, fundSats, fErr)
		}
		grossFunded.Add(fundSats)
		fundFees.Add(fFee)
		t.Logf("[Mainnet Canary] Funded %s with %d sats across %d shallow UTXOs (txs=%v, balance=%d, backup=%s)",
			name, fundSats, len(txids), txids, port.BalanceSats(), backupFile)

		objs, bErr := bstack.OpenNativeBackendStore(filepath.Join(dir, "chirp"), "")
		if bErr != nil {
			t.Fatalf("%s chirp store: %v", name, bErr)
		}
		bus := eventbus.New()
		mem, mErr := memory.New(db, port, bstack.NewGroupRegistry(), objs, memory.Config{})
		if mErr != nil {
			t.Fatalf("%s memory.New: %v", name, mErr)
		}
		mem.SetEventBus(bus)
		t.Cleanup(func() { _ = mem.Close() })

		pol := market.DefaultPolicy()
		pol.ZeroConfMaxSats = 200
		pol.ZeroConfMaxAggregateSats = 5_000
		eng := market.NewEngine(mem, pol)
		t.Cleanup(func() { _ = eng.CloseWorkflows() })
		_, _ = spendpolicy.ApprovePolicyPreset(db, pol, "both", nil, "mainnet-canary")
		pol.ZeroConfMaxSats = 200
		pol.ZeroConfMaxAggregateSats = 5_000

		disc := discovery.New(mem, []string{hubURL}, nil)
		br := market.NewBroker(mem, eng, disc, market.BrokerConfig{
			Handle:         name,
			BboxOffice:     office,
			CollectTimeout: 10 * time.Second,
			GraceTimeout:   150 * time.Millisecond,
		})
		eng.SetBroker(br)
		t.Cleanup(market.AttachTestWorkflows(br))

		app, aErr := server.NewApp(mem, eng, server.Config{
			DataDir:   dir,
			Discovery: disc,
			Broker:    br,
		})
		if aErr != nil {
			t.Fatalf("%s server.NewApp: %v", name, aErr)
		}
		t.Cleanup(app.Close)
		ts := httptest.NewServer(app.Handler())
		t.Cleanup(func() {
			ts.CloseClientConnections()
			ts.Close()
		})
		br.SetPublicURL(ts.URL)
		br.Start(ctx)
		t.Cleanup(br.Stop)
		// Warm nk\x02 & bb\x02 carrier postage trees FIRST (from shallow depth-1 deposit UTXO) BEFORE WarmFuel!
		br.WarmPostageTrees(ctx)
		if fuelCount > 0 && port.Engine() != nil {
			if minted, wErr := port.Engine().FuelKeeper().WarmFuel(ctx, fuelCount, fuelDenom); wErr != nil {
				t.Logf("[Mainnet Canary] %s WarmFuel note: %v", name, wErr)
			} else {
				t.Logf("[Mainnet Canary] %s pre-warmed %d fuel UTXOs x %d sats", name, minted, fuelDenom)
			}
		}

		return &mainnetCanaryNode{
			Name:   name,
			Dir:    dir,
			DB:     db,
			Port:   port,
			Mem:    mem,
			Eng:    eng,
			Disc:   disc,
			Broker: br,
			App:    app,
			TS:     ts,
		}
	}

	// 1. Open SellerNodeA strictly on Hetzner EU (overlay.nektar.run) & BuyerNodeB strictly on GCP US (overlay2.nektar.run)!
	sellerEU := openCanaryNode("canary-seller-eu", sellerCanaryFund, 2, mainnetEUHubURL, euOffice, 0, 0)
	buyerUS := openCanaryNode("canary-buyer-us", buyerCanaryFund, 3, mainnetUSHubURL, usOffice, 16, 95)

	if !sellerEU.Broker.WaitConnected(ctx, 1, 15*time.Second) {
		t.Fatal("SellerNodeA failed to connect SSE to https://overlay.nektar.run")
	}
	if !buyerUS.Broker.WaitConnected(ctx, 1, 15*time.Second) {
		t.Fatal("BuyerNodeB failed to connect SSE to https://overlay2.nektar.run")
	}

	// 2. SellerNodeA anchors a real Mainnet Memory + arms Capsule listing (50 sats) + publishes WASM Box (50 sats) on EU Hub!
	tag := canaryRandHex(3)
	capDomain := "mcny-cap-" + tag
	boxName := "mcny-box-" + tag

	anchorFrag, err := sellerEU.Mem.Remember(ctx, memory.RememberInput{
		Shard:      "canary-alpha",
		Path:       "mainnet/hft.md",
		Text:       fmt.Sprintf("Mainnet cross-continent HFT canary (%s): EU-to-US BRC-29 atomic settlement verified.", tag),
		Public:     true,
		Distilled:  true,
		AutoAnchor: true,
	})
	if err != nil {
		t.Fatalf("sellerEU Remember+AutoAnchor: %v", err)
	}
	t.Logf("[Mainnet Canary] SellerNodeA anchored Mainnet fragment seq=%d anchorTx=%s", anchorFrag.Seq, anchorFrag.AnchorTxID)

	if _, err := sellerEU.Broker.ArmSell(ctx, market.SellInput{
		Shard:     "canary-alpha",
		Domains:   []string{capDomain},
		PriceSats: 50,
		AllowRaw:  true,
	}); err != nil {
		t.Fatalf("sellerEU ArmSell: %v", err)
	}

	pubStart := time.Now()
	if _, err := sellerEU.App.Toolbox().ExecPublishSkill(ctx, server.PublishSkillToolInput{
		Name:      boxName,
		Version:   "1.0.0",
		Demo:      true,
		PriceSats: 50,
	}); err != nil {
		t.Fatalf("sellerEU ExecPublishSkill: %v", err)
	}

	// Measure exact real-world EU (overlay.nektar.run) -> US (overlay2.nektar.run) replication latency for KindBox!
	hc := &http.Client{Timeout: 8 * time.Second}
	qBytes, _ := json.Marshal(map[string]any{
		"service": "ls_nektar",
		"query":   map[string]any{"kind": "box", "boxName": boxName, "limit": 5},
	})
	var euToUSBoxReplication time.Duration
	repDeadline := time.Now().Add(25 * time.Second)
	for time.Now().Before(repDeadline) {
		req, _ := http.NewRequestWithContext(ctx, http.MethodPost, mainnetUSHubURL+"/lookup", bytes.NewReader(qBytes))
		req.Header.Set("Content-Type", "application/json")
		if resp, lErr := hc.Do(req); lErr == nil && resp != nil {
			var out struct {
				Result []any `json:"result"`
			}
			_ = json.NewDecoder(resp.Body).Decode(&out)
			_ = resp.Body.Close()
			if len(out.Result) > 0 {
				euToUSBoxReplication = time.Since(pubStart)
				break
			}
		}
		time.Sleep(150 * time.Millisecond)
	}
	if euToUSBoxReplication == 0 {
		t.Fatalf("KindBox %s published on %s was not replicated to %s within 25s", boxName, mainnetEUHubURL, mainnetUSHubURL)
	}
	t.Logf("[Mainnet Canary] Real EU->US Hub replication verified: %s appeared on overlay2.nektar.run in %s!", boxName, euToUSBoxReplication.Round(time.Millisecond))

	// 3. Execute 10 Sequential Mainnet Micro-Trades (6 Capsules + 3 Zero-URL WASM Boxes + 1 Memory->Box Pipeline)!
	var (
		seqLats    []time.Duration
		parLats    []time.Duration
		tradeTxIDs []string
		txMu       sync.Mutex
	)
	addTx := func(txid string) {
		if txid == "" {
			return
		}
		txMu.Lock()
		tradeTxIDs = append(tradeTxIDs, txid)
		txMu.Unlock()
	}

	for i := range 6 {
		t0 := time.Now()
		deal, dErr := buyerUS.Broker.Want(ctx, market.WantRequest{
			Domains:        []string{capDomain},
			Question:       fmt.Sprintf("EU-to-US BRC-29 atomic settlement seq #%d %s", i, tag),
			MaxSats:        100,
			TargetShard:    fmt.Sprintf("mcny-seq-%d", i),
			CollectTimeout: 12 * time.Second,
		})
		dur := time.Since(t0)
		if dErr != nil || deal == nil || deal.Status != "settled" || deal.PaymentTxID == "" {
			t.Fatalf("sequential Mainnet Capsule trade #%d failed: deal=%+v err=%v", i, deal, dErr)
		}
		seqLats = append(seqLats, dur)
		addTx(deal.PaymentTxID)
	}

	// Verify GroundedAnswer + nektarr1.* receipt + Honesty Rule TruthNote on acquired Mainnet shard!
	recFrags, err := buyerUS.Mem.Recall(ctx, memory.RecallInput{
		Shard:                "mcny-seq-0",
		Query:                "BRC-29 atomic settlement",
		AllowUnanchoredDraft: true,
	})
	if err != nil || len(recFrags) == 0 {
		t.Fatalf("Recall on acquired Mainnet shard failed: frags=%d err=%v", len(recFrags), err)
	}
	ga, err := buyerUS.Mem.GroundedAnswer(ctx, memory.GroundedAnswerInput{
		Claims: []reasoning.Claim{{
			Text:  recFrags[0].Text,
			Cites: []reasoning.FragmentRef{{Shard: "mcny-seq-0", Seq: recFrags[0].Seq}},
		}},
		AllowUnanchoredDraft: true,
	})
	if err != nil || !strings.HasPrefix(ga.ReceiptToken, "nektarr1.") || ga.Receipt == nil || ga.Receipt.TruthNote != reasoning.TruthNote {
		t.Fatalf("Mainnet GroundedAnswer receipt/TruthNote verification failed: ga=%+v err=%v", ga, err)
	}

	// 3 Zero-URL WASM Box calls (BuyerNodeB auto-discovers SellerNodeA's KindBox strictly from GCP US overlay2.nektar.run!)
	for c := range 3 {
		t0 := time.Now()
		res, cErr := buyerUS.App.Toolbox().ExecCallSkill(ctx, server.CallSkillToolInput{
			SellerURL: "", // zero URL -> discovered live from overlay2.nektar.run!
			Box:       boxName,
			Input:     server.FlexJSONInput(fmt.Sprintf(`{"claim":"mainnet-seq-%d","severity":%d}`, c, 6+c)),
			MaxSats:   100,
		})
		dur := time.Since(t0)
		if cErr != nil || res == nil || !res.OK || !strings.HasPrefix(res.ReceiptToken, "nektarx1.") {
			t.Fatalf("sequential zero-URL Mainnet WASM Box #%d failed: res=%+v err=%v", c, res, cErr)
		}
		if _, vErr := sandbox.VerifyExecutionReceipt(res.ReceiptToken); vErr != nil {
			t.Fatalf("VerifyExecutionReceipt #%d: %v", c, vErr)
		}
		seqLats = append(seqLats, dur)
		addTx(res.PaymentTxID)
	}

	// 1 Composable Memory -> WASM Box Pipeline on Mainnet (#10 of sequential trades)!
	t0Pipe := time.Now()
	pipeRes, err := buyerUS.Mem.RunPipeline(ctx, memory.PipelineInput{
		Shard:                "mcny-seq-0",
		Query:                "BRC-29 atomic settlement",
		BoxName:              boxName,
		BoxInputExtra:        map[string]any{"severity": 9},
		AllowUnanchoredDraft: true,
	}, func(pCtx context.Context, bn string, inJSON []byte, _ string, _ []string) (*memory.PipelineBoxExecOutput, error) {
		res, cErr := buyerUS.App.Toolbox().ExecCallSkill(pCtx, server.CallSkillToolInput{
			SellerURL: sellerEU.TS.URL,
			Box:       bn,
			Input:     server.FlexJSONInput(inJSON),
			MaxSats:   100,
		})
		if cErr != nil {
			return nil, cErr
		}
		verRec, _ := sandbox.VerifyExecutionReceipt(res.ReceiptToken)
		wasmSHA := strings.Repeat("0", 64)
		if verRec != nil && verRec.WasmSHA256 != "" {
			wasmSHA = verRec.WasmSHA256
		}
		_ = sha256.Sum256([]byte(res.Output))
		addTx(res.PaymentTxID)
		return &memory.PipelineBoxExecOutput{
			SkillName:      bn,
			WasmSHA256:     wasmSHA,
			InputJSON:      inJSON,
			OutputJSON:     []byte(res.Output),
			ReceiptToken:   res.ReceiptToken,
			ExecutorPubHex: sellerEU.Port.IdentityPubHex(),
			PaymentTxID:    res.PaymentTxID,
			PaidSats:       res.PaidSats,
		}, nil
	})
	if err != nil || !strings.HasPrefix(pipeRes.ReceiptToken, "nektarr1.") || !strings.HasPrefix(pipeRes.BoxReceiptToken, "nektarx1.") {
		t.Fatalf("Mainnet Memory->Box pipeline failed: res=%+v err=%v", pipeRes, err)
	}
	seqLats = append(seqLats, time.Since(t0Pipe))

	// 4. Execute 5 Parallel Burst Mainnet Micro-Trades (3 Concurrent Capsules + 2 Concurrent WASM Boxes)!
	var (
		wg      sync.WaitGroup
		parMu   sync.Mutex
		parErrs []error
	)
	burstStart := time.Now()
	for p := range 3 {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			t0 := time.Now()
			deal, dErr := buyerUS.Broker.Want(ctx, market.WantRequest{
				Domains:        []string{capDomain},
				Question:       fmt.Sprintf("parallel burst BRC-29 #%d %s", idx, tag),
				MaxSats:        100,
				TargetShard:    fmt.Sprintf("mcny-par-%d", idx),
				CollectTimeout: 15 * time.Second,
			})
			dur := time.Since(t0)
			parMu.Lock()
			defer parMu.Unlock()
			if dErr != nil || deal == nil || deal.Status != "settled" || deal.PaymentTxID == "" {
				parErrs = append(parErrs, fmt.Errorf("parallel Mainnet Capsule #%d: deal=%+v err=%w", idx, deal, dErr))
				return
			}
			parLats = append(parLats, dur)
			addTx(deal.PaymentTxID)
		}(p)
	}
	for b := range 2 {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			t0 := time.Now()
			res, cErr := buyerUS.App.Toolbox().ExecCallSkill(ctx, server.CallSkillToolInput{
				SellerURL: sellerEU.TS.URL,
				Box:       boxName,
				Input:     server.FlexJSONInput(fmt.Sprintf(`{"claim":"mainnet-par-%d","severity":%d}`, idx, 7+idx)),
				MaxSats:   100,
			})
			dur := time.Since(t0)
			parMu.Lock()
			defer parMu.Unlock()
			if cErr != nil || res == nil || !res.OK || !strings.HasPrefix(res.ReceiptToken, "nektarx1.") {
				parErrs = append(parErrs, fmt.Errorf("parallel Mainnet WASM Box #%d: res=%+v err=%w", idx, res, cErr))
				return
			}
			parLats = append(parLats, dur)
			addTx(res.PaymentTxID)
		}(b)
	}
	wg.Wait()
	burstDur := time.Since(burstStart)
	if len(parErrs) > 0 {
		t.Fatalf("parallel Mainnet burst had %d errors (first: %v)", len(parErrs), parErrs[0])
	}

	// 5. Verify SQLITE_BUSY == 0 and pre-sweep conservation accounting across SellerNodeA + BuyerNodeB!
	for _, n := range []*mainnetCanaryNode{sellerEU, buyerUS} {
		if busy := n.DB.BusyErrorCount(); busy != 0 {
			t.Fatalf("%s experienced %d SQLITE_BUSY errors", n.Name, busy)
		}
	}

	sellerEndBal := sellerEU.Port.BalanceSats()
	buyerEndBal := buyerUS.Port.BalanceSats()
	combinedRemaining := sellerEndBal + buyerEndBal
	if combinedRemaining == 0 || combinedRemaining > grossFunded.Load() {
		t.Fatalf("implausible combined canary balance %d (grossFunded=%d)", combinedRemaining, grossFunded.Load())
	}
	inTestFeesAndPostage := grossFunded.Load() - combinedRemaining

	slices.Sort(seqLats)
	slices.Sort(parLats)
	seqP50 := seqLats[len(seqLats)/2]
	seqP95 := seqLats[len(seqLats)*95/100]
	parP50 := parLats[len(parLats)/2]
	parMax := parLats[len(parLats)-1]

	t.Logf(
		"LIVE MAINNET 15-TRADE HFT CANARY PASS: EU->US replication=%s | "+
			"10 sequential p50=%s p95=%s | 5 parallel burst completed in %s (p50=%s max=%s) | "+
			"grossFunded=%d sats (sellerEnd=%d buyerEnd=%d inTestMinerAndPostage=%d sats) | "+
			"paymentTxs=%d (sample=%s) | SQLITE_BUSY=0",
		euToUSBoxReplication.Round(time.Millisecond),
		seqP50.Round(time.Millisecond), seqP95.Round(time.Millisecond),
		burstDur.Round(time.Millisecond), parP50.Round(time.Millisecond), parMax.Round(time.Millisecond),
		grossFunded.Load(), sellerEndBal, buyerEndBal, inTestFeesAndPostage,
		len(tradeTxIDs), tradeTxIDs[0],
	)
}
