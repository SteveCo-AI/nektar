//go:build live_testnet_soak

package e2e_test

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/bsv-blockchain/go-sdk/script"
	"github.com/bsv-blockchain/go-sdk/transaction"
	"github.com/bsv-blockchain/go-sdk/transaction/template/p2pkh"

	"github.com/kryptokrates/nektar/internal/bstack"
	"github.com/kryptokrates/nektar/internal/chain"
	"github.com/kryptokrates/nektar/internal/core"
	"github.com/kryptokrates/nektar/internal/discovery"
	"github.com/kryptokrates/nektar/internal/eventbus"
	"github.com/kryptokrates/nektar/internal/hub"
	"github.com/kryptokrates/nektar/internal/market"
	"github.com/kryptokrates/nektar/internal/memory"
	"github.com/kryptokrates/nektar/internal/sandbox"
	"github.com/kryptokrates/nektar/internal/server"
	"github.com/kryptokrates/nektar/internal/spendpolicy"
	"github.com/kryptokrates/nektar/internal/store"
	nwallet "github.com/kryptokrates/nektar/internal/wallet"
)

type soakTestnetNode struct {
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

func soakRandHex(n int) string {
	b := make([]byte, n)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}

func resolveTestnetSoakTreasuryDir(t *testing.T) string {
	t.Helper()
	if d := strings.TrimSpace(os.Getenv("NEKTAR_TESTNET_TREASURY_DIR")); d != "" {
		return d
	}
	home, err := os.UserHomeDir()
	if err != nil {
		t.Fatalf("UserHomeDir: %v", err)
	}
	primary := filepath.Join(home, ".nektar", "testnet")
	if _, err := os.Stat(filepath.Join(primary, "wallet", "wallet.sqlite")); err == nil {
		return primary
	}
	return filepath.Join(home, ".nektar", "test")
}

// TestLiveTestnetHFTSoak runs a multi-wave, multi-hub HFT soak against live BSV Testnet3,
// pairing production https://testnet.nektar.run with a local GASP-peered Testnet3 replica Hub.
func TestLiveTestnetHFTSoak(t *testing.T) {
	t.Setenv("NEKTAR_ALLOW_LOCAL_PEERS", "1")
	ctx, cancel := context.WithTimeout(context.Background(), 9*time.Minute)
	defer cancel()

	liveHubURL := strings.TrimRight(strings.TrimSpace(os.Getenv("NEKTAR_TESTNET_HUB_URL")), "/")
	if liveHubURL == "" {
		liveHubURL = "https://testnet.nektar.run"
	}
	liveTestnetOffice := "nektar_vbssaqkmyh"
	if mReq, rErr := http.NewRequestWithContext(ctx, http.MethodGet, liveHubURL+"/manifest.json", nil); rErr == nil {
		if mResp, mErr := (&http.Client{Timeout: 8 * time.Second}).Do(mReq); mErr == nil && mResp != nil {
			var man struct {
				Metanet struct {
					Handles struct {
						Messagebox string `json:"messagebox"`
					} `json:"handles"`
				} `json:"metanet"`
			}
			if json.NewDecoder(mResp.Body).Decode(&man) == nil && strings.TrimSpace(man.Metanet.Handles.Messagebox) != "" {
				liveTestnetOffice = strings.TrimSpace(man.Metanet.Handles.Messagebox)
			}
			_ = mResp.Body.Close()
		}
	}

	treasuryDir := resolveTestnetSoakTreasuryDir(t)
	recoveryDir := filepath.Join(treasuryDir, "soak-recovery", time.Now().UTC().Format("20060102-150405"))
	if err := os.MkdirAll(recoveryDir, 0o700); err != nil {
		t.Fatalf("mkdir recoveryDir: %v", err)
	}

	treasury, err := chain.Open(ctx, chain.Config{
		Network:       "testnet",
		DataDir:       treasuryDir,
		WalletProfile: "throughput",
		SpendGuard: core.SpendGuardOpts{
			MaxFeeSatsPerTx: 50_000,
			MaxSpendSatsDay: 5_000_000,
		},
	})
	if err != nil {
		t.Fatalf("open Testnet3 treasury (%s): %v", treasuryDir, err)
	}
	defer func() { _ = treasury.Close() }()

	_, _ = treasury.SyncFull(ctx)
	_, _ = treasury.Tracker().CurrentHeight(ctx)
	treasuryAddr, err := treasury.FundAddress()
	if err != nil {
		t.Fatalf("treasury.FundAddress: %v", err)
	}
	startBal := treasury.BalanceSats()
	if startBal < 60_000 {
		t.Fatalf("insufficient Testnet3 treasury balance on %s: have %d sats, need >= 60,000", treasuryAddr, startBal)
	}
	t.Logf("[Testnet3 Soak] Treasury %s synced: balance=%d sats", treasuryAddr, startBal)

	// Co-spawn two GASP-peered Testnet3 replica Hubs (replicaA <-> replicaB) alongside live https://testnet.nektar.run
	// so we exercise both live production WAN Hub traffic AND Testnet3 cross-hub push/GASP without backfilling
	// months of historical testnet.nektar.run block heights over unkeyed WoC's 3 req/s rate limit.
	hubEnv := func(k string) string {
		if k == "BBOX_OFFICES" {
			return liveTestnetOffice
		}
		return os.Getenv(k)
	}
	lnA, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen replicaA: %v", err)
	}
	lnB, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		_ = lnA.Close()
		t.Fatalf("listen replicaB: %v", err)
	}
	urlA := "http://" + lnA.Addr().String()
	urlB := "http://" + lnB.Addr().String()

	replicaB, err := hub.NewNode(hub.Config{
		Network:      "testnet",
		DataDir:      filepath.Join(t.TempDir(), "replica_b"),
		EnableFinger: true,
		EnableBbox:   true,
		EnableBlogs:  true,
		EnableBstore: true,
		GASPPeers:    []string{urlA},
		ChainTracker: treasury.Tracker(),
		Getenv:       hubEnv,
	})
	if err != nil {
		_ = lnA.Close()
		_ = lnB.Close()
		t.Fatalf("spawn Testnet3 replicaB Hub: %v", err)
	}
	replicaBSrv := &http.Server{Handler: replicaB.Handler()}
	go func() { _ = replicaBSrv.Serve(lnB) }()

	replicaNode, err := hub.NewNode(hub.Config{
		Network:      "testnet",
		DataDir:      filepath.Join(t.TempDir(), "replica_a"),
		EnableFinger: true,
		EnableBbox:   true,
		EnableBlogs:  true,
		EnableBstore: true,
		GASPPeers:    []string{urlB},
		ChainTracker: treasury.Tracker(),
		Getenv:       hubEnv,
	})
	if err != nil {
		_ = replicaBSrv.Close()
		_ = replicaB.Close()
		_ = lnA.Close()
		t.Fatalf("spawn Testnet3 replicaA Hub: %v", err)
	}
	replicaASrv := &http.Server{Handler: replicaNode.Handler()}
	go func() { _ = replicaASrv.Serve(lnA) }()
	t.Cleanup(func() {
		_ = replicaASrv.Close()
		_ = replicaBSrv.Close()
		_ = replicaNode.Close()
		_ = replicaB.Close()
	})

	var (
		treasuryMu  sync.Mutex
		grossFunded atomic.Uint64
		sweptBack   atomic.Uint64
	)

	openSoakNode := func(name string, fundSats uint64, hubs []string, natOnly bool) *soakTestnetNode {
		dir := t.TempDir()
		db, oErr := store.Open(filepath.Join(dir, "nektar.sqlite"))
		if oErr != nil {
			t.Fatalf("%s store.Open: %v", name, oErr)
		}
		t.Cleanup(func() { _ = db.Close() })

		port, pErr := chain.Open(ctx, chain.Config{
			Network:                  "testnet",
			DataDir:                  dir,
			WalletProfile:            "throughput",
			TestTracker:              treasury.Tracker(),
			ZeroConfMaxSats:          1_000,
			ZeroConfMaxAggregateSats: 200_000,
			SpendGuard: core.SpendGuardOpts{
				StatePath:       filepath.Join(dir, "spend-guard.json"),
				MaxFeeSatsPerTx: 25_000,
				MaxSpendSatsDay: 500_000,
			},
		})
		if pErr != nil {
			t.Fatalf("%s chain.Open: %v", name, pErr)
		}
		t.Cleanup(func() { _ = port.Close() })

		// Persist durable WIF backup BEFORE funding so 0 Testnet3 sats can ever be stranded on crash!
		if idBytes, rErr := os.ReadFile(filepath.Join(dir, "wallet", "identity.json")); rErr == nil {
			_ = os.WriteFile(filepath.Join(recoveryDir, name+"-identity.json"), idBytes, 0o600)
		}

		dstAddr, fErr := port.FundAddress()
		if fErr != nil {
			t.Fatalf("%s FundAddress: %v", name, fErr)
		}
		treasuryMu.Lock()
		var fundTx *transaction.Transaction
		var fundTxID string
		if dst, aErr := script.NewAddressFromString(dstAddr); aErr == nil && fundSats >= 2_500 {
			if lock, lErr := p2pkh.Lock(dst); lErr == nil {
				const fanWay = 5
				chunk := fundSats / fanWay
				outs := make([]*transaction.TransactionOutput, fanWay)
				for k := range fanWay - 1 {
					outs[k] = &transaction.TransactionOutput{Satoshis: chunk, LockingScript: lock}
				}
				outs[fanWay-1] = &transaction.TransactionOutput{Satoshis: fundSats - chunk*(fanWay-1), LockingScript: lock}
				if tx, fee, spend, bErr := treasury.BuildFundedTx(ctx, outs); bErr == nil {
					if txid, brErr := treasury.Broadcast(ctx, tx, fee, spend); brErr == nil {
						fundTx, fundTxID = tx, txid
					}
				}
			}
		}
		if fundTx == nil {
			var sErr error
			fundTx, fundTxID, sErr = treasury.SendToAddress(ctx, dstAddr, fundSats)
			if sErr != nil {
				treasuryMu.Unlock()
				t.Fatalf("fund %s (%d sats): %v", name, fundSats, sErr)
			}
		}
		treasuryMu.Unlock()
		grossFunded.Add(fundSats)
		_ = fundTxID

		if ab, aErr := nwallet.SafeAtomicBEEF(fundTx); aErr == nil && len(ab) > 0 {
			if _, iErr := port.ImportBEEF(ctx, ab); iErr != nil {
				_, _ = port.AdoptReceived(ctx, fundTx)
			}
		} else {
			_, _ = port.AdoptReceived(ctx, fundTx)
		}

		t.Cleanup(func() {
			if port.BalanceSats() <= 600 {
				return
			}
			sCtx, sCancel := context.WithTimeout(context.Background(), 25*time.Second)
			defer sCancel()
			res, swErr := port.Sweep(sCtx, nwallet.SweepArgs{
				ToAddress:     treasuryAddr,
				OverrideGuard: true,
			})
			if swErr == nil && res != nil {
				sweptBack.Add(res.SweptSats)
				treasuryMu.Lock()
				for i, stx := range res.TxIDs {
					if i < len(res.BEEFs) && len(res.BEEFs[i]) > 0 {
						if _, iErr := treasury.ImportBEEF(sCtx, res.BEEFs[i]); iErr == nil {
							continue
						}
					}
					_, _ = treasury.ImportTxID(sCtx, stx)
				}
				treasuryMu.Unlock()
			}
		})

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
		pol.ZeroConfMaxSats = 1_000
		pol.ZeroConfMaxAggregateSats = 200_000
		eng := market.NewEngine(mem, pol)
		t.Cleanup(func() { _ = eng.CloseWorkflows() })
		_, _ = spendpolicy.ApprovePolicyPreset(db, pol, "both", nil, "testnet-soak")
		pol.ZeroConfMaxSats = 1_000
		pol.ZeroConfMaxAggregateSats = 200_000

		disc := discovery.New(mem, hubs, nil)
		br := market.NewBroker(mem, eng, disc, market.BrokerConfig{
			Handle:         name,
			BboxOffice:     liveTestnetOffice,
			CollectTimeout: 8 * time.Second,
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
		if !natOnly {
			br.SetPublicURL(ts.URL)
		}
		br.Start(ctx)
		t.Cleanup(br.Stop)
		// Pre-warm 32-slot nk\x02 & bb\x02 carrier postage trees directly from shallow depth-1 deposit UTXOs!
		br.WarmPostageTrees(ctx)

		return &soakTestnetNode{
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

	// Plane 1 (Live Production WAN + Multi-Hub Hedged Failover): seller + sellerNAT + buyer0 on [https://testnet.nektar.run, replicaA]!
	// Plane 2 (GASP-Peered Replica Cluster): sellerRep (replicaA) <-> buyer1 (replicaB) on real Testnet3!
	seller := openSoakNode("tsoak-seller", 4_500, []string{liveHubURL, urlA}, false)
	sellerNAT := openSoakNode("tsoak-nat-seller", 3_500, []string{liveHubURL, urlA}, true)
	buyer0 := openSoakNode("tsoak-buyer-0", 5_500, []string{liveHubURL, urlA}, false)
	sellerRep := openSoakNode("tsoak-seller-rep", 4_000, []string{urlA}, false)
	buyer1 := openSoakNode("tsoak-buyer-1", 5_000, []string{urlB}, false)
	nodes := []*soakTestnetNode{seller, sellerNAT, buyer0, sellerRep, buyer1}

	for _, n := range nodes {
		if !n.Broker.WaitConnected(ctx, 1, 15*time.Second) {
			t.Fatalf("%s failed to connect to Testnet3 Hub", n.Name)
		}
	}

	runTag := soakRandHex(3)
	dom0 := "tsoak-a-" + runTag
	dom1 := "tsoak-b-" + runTag
	repDom := "tsoak-rep-" + runTag
	natDom := "tsoak-nat-" + runTag
	bountyDom := "tsoak-bounty-" + runTag

	for idx, dom := range []string{dom0, dom1} {
		shard := fmt.Sprintf("soak-shard-%d", idx)
		if _, err := seller.Mem.Remember(ctx, memory.RememberInput{
			Shard:      shard,
			Path:       fmt.Sprintf("alpha/sig-%d.md", idx),
			Text:       fmt.Sprintf("Live Testnet3 HFT soak signal #%d (%s): spread compression 12 bps.", idx, runTag),
			Public:     true,
			Distilled:  true,
			AutoAnchor: true,
		}); err != nil {
			t.Fatalf("seller Remember(%s): %v", shard, err)
		}
		if _, err := seller.Broker.ArmSell(ctx, market.SellInput{
			Shard:     shard,
			Domains:   []string{dom},
			PriceSats: 45,
			AllowRaw:  true,
		}); err != nil {
			t.Fatalf("seller ArmSell(%s): %v", shard, err)
		}
	}

	if _, err := sellerRep.Mem.Remember(ctx, memory.RememberInput{
		Shard:      "soak-rep-shard",
		Path:       "alpha/rep.md",
		Text:       fmt.Sprintf("Live Testnet3 GASP replica HFT signal (%s): cross-hub settlement verified.", runTag),
		Public:     true,
		Distilled:  true,
		AutoAnchor: true,
	}); err != nil {
		t.Fatalf("sellerRep Remember: %v", err)
	}
		if _, err := sellerRep.Broker.ArmSell(ctx, market.SellInput{
		Shard:     "soak-rep-shard",
		Domains:   []string{repDom},
		PriceSats: 45,
		AllowRaw:  true,
	}); err != nil {
		t.Fatalf("sellerRep ArmSell: %v", err)
	}
	_, _ = replicaB.SyncFromPeer(ctx, urlA)

	if _, err := sellerNAT.Mem.Remember(ctx, memory.RememberInput{
		Shard:      "soak-nat-shard",
		Path:       "nat/book.md",
		Text:       fmt.Sprintf("Live Testnet3 NAT tm_bbox store-and-forward capsule (%s).", runTag),
		Public:     true,
		Distilled:  true,
		AutoAnchor: true,
	}); err != nil {
		t.Fatalf("sellerNAT Remember: %v", err)
	}
	if _, err := sellerNAT.Broker.ArmSell(ctx, market.SellInput{
		Shard:     "soak-nat-shard",
		Domains:   []string{natDom},
		PriceSats: 50,
		AllowRaw:  true,
	}); err != nil {
		t.Fatalf("sellerNAT ArmSell: %v", err)
	}

	boxName := "tsoak-box-" + runTag
	if _, err := seller.App.Toolbox().ExecPublishSkill(ctx, server.PublishSkillToolInput{
		Name:      boxName,
		Version:   "1.0.0",
		Demo:      true,
		PriceSats: 45,
	}); err != nil {
		t.Fatalf("ExecPublishSkill: %v", err)
	}

	capsuleTarget := 10
	if raw := strings.TrimSpace(os.Getenv("NEKTAR_SOAK_TRADES")); raw != "" {
		if n, pErr := strconv.Atoi(raw); pErr == nil && n >= 4 {
			capsuleTarget = n
		}
	}

	var (
		wg          sync.WaitGroup
		capsuleSett atomic.Int64
		boxSett     atomic.Int64
		natSett     atomic.Int64
		latMu       sync.Mutex
		lats        []time.Duration
		errMu       sync.Mutex
		errs        []error
	)
	recErr := func(e error) {
		if e == nil {
			return
		}
		errMu.Lock()
		errs = append(errs, e)
		errMu.Unlock()
	}

	soakStart := time.Now()
	perBuyer := capsuleTarget / 2
	for bIdx, bn := range []*soakTestnetNode{buyer0, buyer1} {
		wg.Add(1)
		go func(idx int, buyer *soakTestnetNode) {
			defer wg.Done()
			doms := []string{dom0, dom1}
			if idx == 1 {
				doms = []string{repDom}
			}
			for j := range perBuyer {
				dom := doms[(idx+j)%len(doms)]
				t0 := time.Now()
				deal, dErr := buyer.Broker.Want(ctx, market.WantRequest{
					Domains:        []string{dom},
					Question:       fmt.Sprintf("HFT signal #%d-%d %s", idx, j, runTag),
					MaxSats:        150,
					TargetShard:    fmt.Sprintf("acq-%d-%d", idx, j),
					CollectTimeout: 22 * time.Second,
				})
				dur := time.Since(t0)
				if dErr != nil || deal == nil || deal.Status != "settled" {
					recErr(fmt.Errorf("%s capsule %d: deal=%+v err=%w", buyer.Name, j, deal, dErr))
					continue
				}
				capsuleSett.Add(1)
				latMu.Lock()
				lats = append(lats, dur)
				latMu.Unlock()
			}
		}(bIdx, bn)
	}

	// Concurrent WASM Box calls (6 calls across buyer0 & buyer1)!
	for bIdx, bn := range []*soakTestnetNode{buyer0, buyer1} {
		wg.Add(1)
		go func(idx int, buyer *soakTestnetNode) {
			defer wg.Done()
			for c := range 3 {
				t0 := time.Now()
				res, cErr := buyer.App.Toolbox().ExecCallSkill(ctx, server.CallSkillToolInput{
					SellerURL: seller.TS.URL,
					Box:       boxName,
					Input:     server.FlexJSONInput(fmt.Sprintf(`{"claim":"testnet-soak-%d-%d","severity":%d}`, idx, c, 6+c)),
					MaxSats:   100,
				})
				dur := time.Since(t0)
				if cErr != nil || res == nil || !res.OK || !strings.HasPrefix(res.ReceiptToken, "nektarx1.") {
					recErr(fmt.Errorf("%s box %d: res=%+v err=%w", buyer.Name, c, res, cErr))
					continue
				}
				if _, vErr := sandbox.VerifyExecutionReceipt(res.ReceiptToken); vErr != nil {
					recErr(fmt.Errorf("%s VerifyExecutionReceipt: %w", buyer.Name, vErr))
					continue
				}
				boxSett.Add(1)
				latMu.Lock()
				lats = append(lats, dur)
				latMu.Unlock()
			}
		}(bIdx, bn)
	}

	wg.Wait()
	if len(errs) > 0 {
		t.Fatalf("live Testnet3 HFT soak burst had %d errors (first: %v)", len(errs), errs[0])
	}

	// NAT tm_bbox pre-broadcast safety & relay check across live https://testnet.nektar.run:
	// On a freshly funded 0-conf node whose bb\x02 tree has not yet mined in a block, PreflightNATDelivery
	// MUST fail closed BEFORE broadcasting 1 satoshi (0 sats lost, 0 false fault attestations); if a block
	// happened to mine during the soak, the NAT deal settles cleanly.
	balBeforeNAT := buyer0.Port.BalanceSats()
	t0NAT := time.Now()
	natDeal, natErr := buyer0.Broker.Want(ctx, market.WantRequest{
		Domains:        []string{natDom},
		Question:       fmt.Sprintf("NAT store and forward #0 %s", runTag),
		MaxSats:        150,
		TargetShard:    "nat-acq-0",
		CollectTimeout: 12 * time.Second,
	})
	if natErr == nil && natDeal != nil && natDeal.Status == "settled" {
		natSett.Add(1)
		lats = append(lats, time.Since(t0NAT))
	} else {
		combinedErr := ""
		if natErr != nil {
			combinedErr = natErr.Error()
		}
		if natDeal != nil && natDeal.Error != "" {
			combinedErr += " " + natDeal.Error
		}
		if !strings.Contains(combinedErr, market.ErrBboxTreeAwaitingBlock.Error()) {
			t.Fatalf("expected unmined 0-conf NAT buy to either settle (if mined) or fail pre-broadcast with ErrBboxTreeAwaitingBlock, got deal=%+v err=%v", natDeal, natErr)
		}
		if (natDeal != nil && natDeal.PaymentTxID != "") || buyer0.Port.BalanceSats() != balBeforeNAT {
			t.Fatalf("pre-broadcast NAT guard leaked buyer sats on unmined bb\\x02 tree: tx=%v bal %d -> %d", natDeal, balBeforeNAT, buyer0.Port.BalanceSats())
		}
		t.Logf("[Testnet3 Soak] Verified zero-stranded-sats NAT preflight shield on unmined bb\\x02 tree (bal=%d unchanged)", balBeforeNAT)
	}

	// Composable Memory -> WASM Box pipeline on Testnet3!
	if _, err := buyer0.Mem.Remember(ctx, memory.RememberInput{
		Shard:     "tsoak-pipe",
		Path:      "rules/triage.md",
		Text:      "Testnet3 HFT escalation rule: severity >= 8 triggers alert.",
		Public:    true,
		Distilled: true,
	}); err != nil {
		t.Fatalf("pipeline Remember: %v", err)
	}
	pipeRes, err := buyer0.Mem.RunPipeline(ctx, memory.PipelineInput{
		Shard:                "tsoak-pipe",
		Query:                "severity triggers alert",
		BoxName:              boxName,
		BoxInputExtra:        map[string]any{"severity": 9},
		AllowUnanchoredDraft: true,
	}, func(pCtx context.Context, bn string, inJSON []byte, _ string, _ []string) (*memory.PipelineBoxExecOutput, error) {
		res, cErr := buyer0.App.Toolbox().ExecCallSkill(pCtx, server.CallSkillToolInput{
			SellerURL: seller.TS.URL,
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
		return &memory.PipelineBoxExecOutput{
			SkillName:      bn,
			WasmSHA256:     wasmSHA,
			InputJSON:      inJSON,
			OutputJSON:     []byte(res.Output),
			ReceiptToken:   res.ReceiptToken,
			ExecutorPubHex: seller.Port.IdentityPubHex(),
			PaymentTxID:    res.PaymentTxID,
			PaidSats:       res.PaidSats,
		}, nil
	})
	if err != nil || !strings.HasPrefix(pipeRes.ReceiptToken, "nektarr1.") || !strings.HasPrefix(pipeRes.BoxReceiptToken, "nektarx1.") {
		t.Fatalf("Testnet3 Memory->Box pipeline failed: res=%+v err=%v", pipeRes, err)
	}

	// Cross-Hub StandingOrder auto-match (buyer0 on live https://testnet.nektar.run, seller pushes from replica)!
	soID := "so-tsoak-" + runTag
	if _, err := buyer0.Broker.StartStandingOrder(ctx, market.StandingOrderInput{
		OrderID:      soID,
		Domains:      []string{bountyDom},
		Query:        "late bounty testnet soak " + runTag,
		MaxSats:      50,
		MaxTotalSats: 50,
		TargetShard:  "soak-bounty-acq",
		TTL:          2 * time.Minute,
		WaitTimeout:  25 * time.Second,
	}); err != nil {
		t.Fatalf("StartStandingOrder: %v", err)
	}
	hc := &http.Client{Timeout: 8 * time.Second}
	qWant, _ := json.Marshal(map[string]any{
		"service": bstack.LookupService,
		"query":   map[string]any{"kind": bstack.KindWant, "domain": bountyDom, "limit": 5},
	})
	wantWait := time.Now().Add(15 * time.Second)
	for time.Now().Before(wantWait) {
		req, _ := http.NewRequestWithContext(ctx, http.MethodPost, liveHubURL+"/lookup", bytes.NewReader(qWant))
		req.Header.Set("Content-Type", "application/json")
		if resp, lErr := hc.Do(req); lErr == nil && resp != nil {
			var out struct {
				Result []any `json:"result"`
			}
			_ = json.NewDecoder(resp.Body).Decode(&out)
			_ = resp.Body.Close()
			if len(out.Result) > 0 {
				break
			}
		}
		time.Sleep(250 * time.Millisecond)
	}
	if _, err := seller.Mem.Remember(ctx, memory.RememberInput{
		Shard:      "soak-bounty-src",
		Path:       "bounty/ans.md",
		Text:       "Late bounty testnet soak " + runTag + " fulfilled across replica->live Hub.",
		Public:     true,
		Distilled:  true,
		AutoAnchor: true,
	}); err != nil {
		t.Fatalf("bounty Remember: %v", err)
	}
	if _, err := seller.Broker.ArmSell(ctx, market.SellInput{
		Shard:     "soak-bounty-src",
		Domains:   []string{bountyDom},
		PriceSats: 45,
		AllowRaw:  true,
	}); err != nil {
		t.Fatalf("bounty ArmSell: %v", err)
	}
	soDone := false
	soDeadline := time.Now().Add(20 * time.Second)
	for time.Now().Before(soDeadline) {
		for _, it := range buyer0.Broker.ListStandingOrders(ctx) {
			if it.OrderID == soID && (it.SpentSats > 0 || it.Status == "filled" || it.Status == "settled") {
				soDone = true
				break
			}
		}
		if soDone {
			break
		}
		time.Sleep(300 * time.Millisecond)
	}
	if !soDone {
		_, _ = buyer0.Broker.CancelStandingOrder(ctx, soID, "timeout")
		t.Fatalf("Testnet3 StandingOrder %s did not settle across replica <-> live Hub", soID)
	}

	for _, n := range nodes {
		if busy := n.DB.BusyErrorCount(); busy != 0 {
			t.Fatalf("%s had %d SQLITE_BUSY errors", n.Name, busy)
		}
	}

	soakDur := time.Since(soakStart)
	slices.Sort(lats)
	p50 := lats[len(lats)*50/100]
	p95 := lats[len(lats)*95/100]
	p99 := lats[len(lats)*99/100]
	totalTrades := capsuleSett.Load() + boxSett.Load() + natSett.Load() + 2
	pushSt := replicaNode.PeerPushStats()

	t.Logf(
		"LIVE TESTNET3 HFT SOAK PASS: trades=%d (capsules=%d boxes=%d nat=%d + pipeline + bounty) in %s | "+
			"WAN latency p50=%s p95=%s p99=%s | replica->liveHub push=%+v | grossFunded=%d sats (auto-sweep on cleanup) | SQLITE_BUSY=0",
		totalTrades, capsuleSett.Load(), boxSett.Load(), natSett.Load(), soakDur.Round(time.Millisecond),
		p50.Round(time.Millisecond), p95.Round(time.Millisecond), p99.Round(time.Millisecond),
		pushSt, grossFunded.Load(),
	)
}
