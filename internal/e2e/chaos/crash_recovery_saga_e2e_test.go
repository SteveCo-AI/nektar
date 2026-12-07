package chaos_test

import (
	"bytes"
	"context"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/bsv-blockchain/go-sdk/script"
	"github.com/bsv-blockchain/go-sdk/transaction"

	"github.com/kryptokrates/nektar/internal/bstack"
	"github.com/kryptokrates/nektar/internal/chain"
	"github.com/kryptokrates/nektar/internal/contracts"
	"github.com/kryptokrates/nektar/internal/core"
	"github.com/kryptokrates/nektar/internal/market"
	"github.com/kryptokrates/nektar/internal/memory"
	"github.com/kryptokrates/nektar/internal/server"
	"github.com/kryptokrates/nektar/internal/spendpolicy"
	"github.com/kryptokrates/nektar/internal/store"
	nwallet "github.com/kryptokrates/nektar/internal/wallet"
)

type failingUncertainBroadcaster struct {
	calls atomic.Int32
}

func (b *failingUncertainBroadcaster) Name() string { return "chaos-uncertain" }

func (b *failingUncertainBroadcaster) Broadcast(_ context.Context, _ *transaction.Transaction) error {
	b.calls.Add(1)
	return nwallet.ErrBroadcastUnknown
}

func (b *failingUncertainBroadcaster) Proof(_ context.Context, _ string) (*transaction.MerklePath, uint32, bool, error) {
	return nil, 0, false, nil
}

func TestMidDealDaemonCrashRestartZeroDoubleSpendAndUncertainBroadcastE2E(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	shared := chain.NewSharedMemoryChain()

	t.Run("MidDealCrashAfterPaymentBroadcastRebootsZeroDoublePayAndSettles", func(t *testing.T) {
		sellerDir := t.TempDir()
		sDB, sPort, sObj, sellerMem := openDiskNode(t, ctx, sellerDir, shared)
		defer func() {
			_ = sellerMem.Close()
			_ = sPort.Close()
			_ = sDB.Close()
		}()
		sellerMkt := market.NewEngine(sellerMem, market.DefaultPolicy())
		if _, err := spendpolicy.ApprovePolicyPreset(sDB, sellerMkt.Policy(), "both", []string{"ops"}, "seller-op"); err != nil {
			t.Fatal(err)
		}

		// Seller commits & anchors a verified SPV fragment on SharedMemoryChain.
		const paidFact = "Crash-safe durable saga verification: payment broadcasts strictly once across daemon restarts."
		rem, err := sellerMem.Remember(ctx, memory.RememberInput{
			Shard:     "seller-ops",
			Text:      paidFact,
			Class:     "ops",
			Public:    true,
			Distilled: true,
		})
		if err != nil {
			t.Fatalf("seller Remember: %v", err)
		}
		if _, err := sellerMem.AnchorShard(ctx, "seller-ops"); err != nil {
			t.Fatalf("seller AnchorShard: %v", err)
		}
		pb, vr, err := sellerMem.Prove(ctx, "seller-ops", rem.Seq)
		if err != nil || !vr.OK {
			t.Fatalf("seller Prove: vr=%+v err=%v", vr, err)
		}

		// Mount a real Seller server.App + market.Broker, wrapped with a fault-injection interceptor on
		// POST /v1/market/purchase that withholds key reveal (`awaiting_confirmation`) so Buyer crashes
		// in `paid_awaiting_reveal`.
		sellerBroker := market.NewBroker(sellerMem, sellerMkt, nil, market.BrokerConfig{})
		defer sellerBroker.Stop()
		sellerApp, err := server.NewApp(sellerMem, sellerMkt, server.Config{
			Broker: sellerBroker,
		})
		if err != nil {
			t.Fatalf("seller NewApp: %v", err)
		}
		defer sellerApp.Close()
		var purchaseCalls atomic.Int32
		var observedPaymentTxID atomic.Value
		faultMux := http.NewServeMux()
		sellerBroker.MountDirectPurchaseRoutes(faultMux)
		sellerSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == "/.well-known/auth" {
				faultMux.ServeHTTP(w, r)
				return
			}
			if r.URL.Path == "/v1/market/purchase" {
				sellerBroker.ServePurchaseHTTP(w, r, func(_ context.Context, req market.PurchaseRequest) (*market.PurchaseResponse, int, error) {
					purchaseCalls.Add(1)
					if req.TxID != "" {
						observedPaymentTxID.Store(req.TxID)
					}
					return &market.PurchaseResponse{
						OK:        true,
						Status:    "awaiting_confirmation",
						OfferID:   req.OfferID,
						ClaimTxID: req.TxID,
					}, http.StatusOK, nil
				})
				return
			}
			sellerApp.Handler().ServeHTTP(w, r)
		}))
		defer sellerSrv.Close()

		// Boot Buyer #1 with REAL disk-backed `workflows.sqlite` + `workflows.key` (never `:memory:`!).
		buyerDir := t.TempDir()
		bDB1, bPort1, bObj1, buyerMem1 := openDiskNode(t, ctx, buyerDir, shared)
		buyerPub := bPort1.IdentityPubHex()

		saleOffer, revealKey, chirpURL, err := sellerMkt.PrepareDirectSale(ctx, "seller-ops", rem.Seq, 220, buyerPub)
		if err != nil {
			t.Fatalf("PrepareDirectSale: %v", err)
		}
		// If CHIRP payload was offloaded on Seller, resolve raw ciphertext bytes from Seller's object store
		// so Seller can include CiphertextHex (or StoreChirpWithHashes into Buyer's store) on key reveal!
		deliveredCTHex := saleOffer.CiphertextHex
		if chirpURL != "" && deliveredCTHex == "" {
			if rawCT, rErr := bstack.ResolveChirp(sObj, chirpURL); rErr == nil && len(rawCT) > 0 {
				deliveredCTHex = hex.EncodeToString(rawCT)
				_, _, _, _ = bstack.StoreChirpWithHashes(bObj1, rawCT)
			}
		}
		saleOfferJSON, _ := json.Marshal(saleOffer)
		sellerPayAddr, err := sPort.FundAddress()
		if err != nil {
			t.Fatalf("seller FundAddress: %v", err)
		}

		buyerMkt1 := market.NewEngine(buyerMem1, market.DefaultPolicy())
		buyerBroker1 := market.NewBroker(buyerMem1, buyerMkt1, nil, market.BrokerConfig{
			HTTPClient: sellerSrv.Client(),
		})
		if _, err := spendpolicy.ApprovePolicyPreset(bDB1, buyerMkt1.Policy(), "buyer", []string{"ops"}, "buyer-op"); err != nil {
			t.Fatal(err)
		}
		wc1, err := buyerMkt1.StartWorkflows(ctx, buyerDir)
		if err != nil {
			t.Fatalf("StartWorkflows boot #1: %v", err)
		}
		boot1Closed := false
		closeBoot1 := func() {
			if boot1Closed {
				return
			}
			boot1Closed = true
			buyerBroker1.Stop()
			_ = buyerMkt1.CloseWorkflows()
			_ = buyerMem1.Close()
			_ = bPort1.Close()
			_ = bDB1.Close()
		}
		defer closeBoot1()

		wantID := "want-crash-reboot-1"
		offerAd := bstack.OfferAd{
			OfferID:        "off-crash-1",
			WantID:         wantID,
			Pub:            saleOffer.SellerPub,
			BuyerPub:       buyerPub,
			Net:            "memory",
			Domains:        []string{"ops"},
			PriceSats:      220,
			PayAddress:     sellerPayAddr,
			PayIdentityKey: sPort.IdentityPubHex(),
			SellerURL:      sellerSrv.URL,
			Shard:          "seller-ops",
			Leaf:           rem.Leaf,
			ChirpURL:       chirpURL,
			KeyCommitHex:   saleOffer.KeyCommitment,
			SaleOffer:      saleOfferJSON,
			Direct:         true,
		}
		if _, err := wc1.StartBuyerDealAsync(ctx, wantID, market.BuyerDealInput{
			Want:        bstack.WantAd{WantID: wantID, Pub: buyerPub, Net: "memory", Domains: []string{"ops"}, Query: "crash safe saga", MaxSats: 500},
			Offers:      []bstack.OfferAd{offerAd},
			TargetShard: "acquired-crash",
			WaitTimeout: 20 * time.Second,
		}); err != nil {
			t.Fatalf("StartBuyerDealAsync: %v", err)
		}

		// Wait until Buyer broadcasts the on-chain payment, delivers /v1/market/purchase, and enters `paid_awaiting_reveal`!
		var firstPayTxID string
		for range 160 {
			if st, gErr := wc1.BuyerDealStatus(ctx, wantID); gErr == nil && st.PaymentTxID != "" &&
				st.Status == "paid_awaiting_reveal" && purchaseCalls.Load() >= 1 {
				firstPayTxID = st.PaymentTxID
				break
			}
			time.Sleep(50 * time.Millisecond)
		}
		if firstPayTxID == "" {
			st, _ := wc1.BuyerDealStatus(ctx, wantID)
			t.Fatalf("BuyerDealWorkflow did not reach post-payment waiting state before crash (status=%+v)", st)
		}
		spentBeforeCrash, _, _, _ := bPort1.SpendGuard().Stats()

		// Verify secondary workflows.sqlite / workflows.key are retired and nektar.sqlite contains zero plaintext secrets.
		for _, legacyWF := range []string{"workflows.sqlite", "workflows.key"} {
			if _, err := os.Stat(filepath.Join(buyerDir, legacyWF)); err == nil {
				t.Fatalf("unexpected legacy %s created on disk", legacyWF)
			}
		}
		for _, dbFile := range []string{"nektar.sqlite", "nektar.sqlite-wal"} {
			if raw, rErr := os.ReadFile(filepath.Join(buyerDir, dbFile)); rErr == nil {
				if bytes.Contains(raw, []byte(hex.EncodeToString(revealKey[:]))) {
					t.Fatalf("SECURITY FAILURE: plaintext revealKey found in %s", dbFile)
				}
			}
		}

		// === SIMULATE DAEMON CRASH / RESTART MID-DEAL ===
		closeBoot1()

		// === REBOOT BUYER #2 FROM SAME DISK DIRECTORY ===
		bDB2, bPort2, _, buyerMem2 := openDiskNode(t, ctx, buyerDir, shared)
		defer func() {
			_ = buyerMem2.Close()
			_ = bPort2.Close()
			_ = bDB2.Close()
		}()
		spentAfterBoot2Init, _, _, _ := bPort2.SpendGuard().Stats()
		if spentAfterBoot2Init < spentBeforeCrash {
			t.Fatalf("SpendGuard lost pre-crash spend journal across reboot: before=%d afterInit=%d", spentBeforeCrash, spentAfterBoot2Init)
		}
		buyerMkt2 := market.NewEngine(buyerMem2, market.DefaultPolicy())
		buyerBroker2 := market.NewBroker(buyerMem2, buyerMkt2, nil, market.BrokerConfig{
			HTTPClient: sellerSrv.Client(),
		})
		defer buyerBroker2.Stop()
		wc2, err := buyerMkt2.StartWorkflows(ctx, buyerDir)
		if err != nil {
			t.Fatalf("StartWorkflows boot #2: %v", err)
		}
		defer func() { _ = buyerMkt2.CloseWorkflows() }()

		// Give go-workflows worker a moment to replay journaled history; assert ZERO duplicate payment!
		time.Sleep(250 * time.Millisecond)
		if gotCalls := purchaseCalls.Load(); gotCalls != 1 {
			t.Fatalf("CRITICAL DOUBLE-PAY REGRESSION: Seller purchase endpoint called %d times across restart (want 1)!", gotCalls)
		}
		if spentAfterReplay, _, _, _ := bPort2.SpendGuard().Stats(); spentAfterReplay != spentAfterBoot2Init {
			t.Fatalf("SpendGuard spent extra sats during workflow replay: afterInit=%d afterReplay=%d", spentAfterBoot2Init, spentAfterReplay)
		}

		// Now Seller delivers the revealed BRC-369 content key `k` + SPV ProofBundle to the rebooted Buyer!
		ok, err := wc2.DeliverBuyerKey(ctx, wantID, market.ClaimSignal{
			ClaimTxID:     firstPayTxID,
			ContentKeyHex: hex.EncodeToString(revealKey[:]),
			CiphertextHex: deliveredCTHex,
			ChirpURL:      chirpURL,
			ProofBundle:   pb,
		})
		if err != nil || !ok {
			t.Fatalf("DeliverBuyerKey after reboot failed: ok=%v err=%v", ok, err)
		}

		// Wait for rebooted BuyerDealWorkflow to finish SPV verification & commit into `acquired-crash`!
		var finalState *market.DealState
		for range 80 {
			if st, gErr := wc2.BuyerDealStatus(ctx, wantID); gErr == nil && st.Status == "settled" {
				finalState = st
				break
			}
			time.Sleep(50 * time.Millisecond)
		}
		if finalState == nil || finalState.Status != "settled" || finalState.PaymentTxID != firstPayTxID {
			st, _ := wc2.BuyerDealStatus(ctx, wantID)
			t.Fatalf("expected settled deal with original PaymentTxID %s after reboot, got %+v (latest=%+v)", firstPayTxID, finalState, st)
		}
		recalled, err := buyerMem2.Recall(ctx, memory.RecallInput{Shard: "acquired-crash", AllowUnanchoredDraft: true})
		if err != nil || len(recalled) == 0 || !strings.Contains(recalled[0].Text, "strictly once across daemon restarts") {
			t.Fatalf("expected purchased fragment committed into acquired-crash after reboot, got recalled=%+v err=%v", recalled, err)
		}
		_ = observedPaymentTxID.Load()
	})

	t.Run("UncertainBroadcast503NeverFailsOverToPaySecondSeller", func(t *testing.T) {
		sellerDir := t.TempDir()
		sDB, sPort, _, sellerMem := openDiskNode(t, ctx, sellerDir, shared)
		defer func() {
			_ = sellerMem.Close()
			_ = sPort.Close()
			_ = sDB.Close()
		}()
		sellerMkt := market.NewEngine(sellerMem, market.DefaultPolicy())
		r1, _ := sellerMem.Remember(ctx, memory.RememberInput{Shard: "s1", Text: "Seller 1 fact", Public: true, Distilled: true, AutoAnchor: true})
		r2, _ := sellerMem.Remember(ctx, memory.RememberInput{Shard: "s2", Text: "Seller 2 fact", Public: true, Distilled: true, AutoAnchor: true})

		// Boot Buyer on regtest with a funded wallet UTXO and a broadcaster that returns ErrBroadcastUnknown!
		buyerDir := t.TempDir()
		bDB, err := store.Open(filepath.Join(buyerDir, "nektar.sqlite"))
		if err != nil {
			t.Fatal(err)
		}
		defer bDB.Close()

		fb := &failingUncertainBroadcaster{}
		bPort, err := chain.Open(ctx, chain.Config{
			Network:         "regtest",
			DataDir:         buyerDir,
			FastBroadcaster: fb,
			TestTracker:     shared,
			SpendGuard:      core.SpendGuardOpts{MaxFeeSatsPerTx: 50_000, MaxSpendSatsDay: 50_000},
		})
		if err != nil {
			t.Fatalf("chain.Open regtest buyer: %v", err)
		}
		defer bPort.Close()

		// Seed a spendable UTXO into Buyer's embedded wallet via shared testchain coinbase!
		buyerAddr, err := bPort.FundAddress()
		if err != nil {
			t.Fatal(err)
		}
		addrObj, _ := script.NewAddressFromString(buyerAddr)
		p2pkhLock, _ := contracts.P2PKHLockingScript(addrObj.PublicKeyHash)
		seedTx := transaction.NewTransaction()
		seedTx.AddOutput(&transaction.TransactionOutput{Satoshis: 25_000, LockingScript: p2pkhLock})
		_, _ = bPort.AdoptReceived(ctx, seedTx)

		bObj, _ := bstack.NewFileObjectStore(buyerDir)
		buyerMem, err := memory.New(bDB, bPort, bstack.NewGroupRegistry(), bObj, memory.Config{})
		if err != nil {
			t.Fatal(err)
		}
		defer buyerMem.Close()

		buyerPub := bPort.IdentityPubHex()
		off1, _, ch1, err := sellerMkt.PrepareDirectSale(ctx, "s1", r1.Seq, 100, buyerPub)
		if err != nil {
			t.Fatal(err)
		}
		off2, _, ch2, err := sellerMkt.PrepareDirectSale(ctx, "s2", r2.Seq, 150, buyerPub)
		if err != nil {
			t.Fatal(err)
		}
		j1, _ := json.Marshal(off1)
		j2, _ := json.Marshal(off2)
		sAddr, _ := sPort.FundAddress()

		var seller2Hit atomic.Int32
		s2Srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			seller2Hit.Add(1)
			w.WriteHeader(http.StatusOK)
		}))
		defer s2Srv.Close()

		buyerMkt := market.NewEngine(buyerMem, market.DefaultPolicy())
		buyerBroker := market.NewBroker(buyerMem, buyerMkt, nil, market.BrokerConfig{HTTPClient: s2Srv.Client()})
		defer buyerBroker.Stop()
		_, _ = spendpolicy.ApprovePolicyPreset(bDB, buyerMkt.Policy(), "buyer", []string{"ops"}, "op")
		wc, err := buyerMkt.StartWorkflows(ctx, buyerDir)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = buyerMkt.CloseWorkflows() }()

		wantID := "want-uncertain-no-failover-1"
		_, err = wc.StartBuyerDealAsync(ctx, wantID, market.BuyerDealInput{
			Want: bstack.WantAd{WantID: wantID, Pub: buyerPub, Net: "regtest", Domains: []string{"ops"}, Query: "no failover on 503", MaxSats: 400},
			Offers: []bstack.OfferAd{
				{OfferID: "off-u1", WantID: wantID, Pub: off1.SellerPub, BuyerPub: buyerPub, Net: "regtest", Domains: []string{"ops"}, PriceSats: 100, PayAddress: sAddr, PayIdentityKey: sPort.IdentityPubHex(), SellerURL: s2Srv.URL, Shard: "s1", Leaf: r1.Leaf, ChirpURL: ch1, KeyCommitHex: off1.KeyCommitment, SaleOffer: j1, Direct: true},
				{OfferID: "off-u2", WantID: wantID, Pub: off2.SellerPub, BuyerPub: buyerPub, Net: "regtest", Domains: []string{"ops"}, PriceSats: 150, PayAddress: sAddr, PayIdentityKey: sPort.IdentityPubHex(), SellerURL: s2Srv.URL, Shard: "s2", Leaf: r2.Leaf, ChirpURL: ch2, KeyCommitHex: off2.KeyCommitment, SaleOffer: j2, Direct: true},
			},
			WaitTimeout: 2 * time.Second,
		})
		if err != nil {
			t.Fatal(err)
		}

		// Wait 600ms: Seller #1 broadcast hit 503 (ErrBroadcastUnknown); Seller #2 MUST NEVER be paid!
		time.Sleep(600 * time.Millisecond)
		if seller2Hit.Load() != 0 {
			t.Fatalf("CRITICAL SAFETY FAILURE: Buyer failed over to Seller #2 (%d hits) after uncertain broadcast on Seller #1!", seller2Hit.Load())
		}
	})
}
