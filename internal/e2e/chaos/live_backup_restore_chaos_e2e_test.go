package chaos_test

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/kryptokrates/nektar/internal/backup"
	"github.com/kryptokrates/nektar/internal/bstack"
	"github.com/kryptokrates/nektar/internal/chain"
	"github.com/kryptokrates/nektar/internal/market"
	"github.com/kryptokrates/nektar/internal/memory"
	"github.com/kryptokrates/nektar/internal/policy"
	"github.com/kryptokrates/nektar/internal/reasoning"
	"github.com/kryptokrates/nektar/internal/spendpolicy"
)

func TestLiveUnderLoadBackupAndCleanRoomRestoreContinuesWorkflowsE2E(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	shared := chain.NewSharedMemoryChain()

	liveDir := t.TempDir()
	backupDir := t.TempDir()
	cleanRoomDir := t.TempDir()

	db1, port1, _, mem1 := openDiskNode(t, ctx, liveDir, shared)
	mkt1 := market.NewEngine(mem1, market.DefaultPolicy())
	br1 := market.NewBroker(mem1, mkt1, nil, market.BrokerConfig{})
	if _, err := spendpolicy.ApprovePolicyPreset(db1, mkt1.Policy(), "both", []string{"ops", "bsv"}, "backup-op"); err != nil {
		t.Fatal(err)
	}
	wc1, err := mkt1.StartWorkflows(ctx, liveDir)
	if err != nil {
		t.Fatalf("StartWorkflows live node: %v", err)
	}

	// 1. Seed CLKA-encrypted private memory + public anchored memory + verified nektarr1.* receipt.
	if _, err := mem1.Remember(ctx, memory.RememberInput{
		Shard: "private-vault",
		Text:  "CLKA-sealed disaster recovery runbook key rotation schedule: every 30 days.",
		Level: 2,
	}); err != nil {
		t.Fatalf("Remember private: %v", err)
	}
	pubFrag, err := mem1.Remember(ctx, memory.RememberInput{
		Shard:      "ops",
		Text:       "WAL-safe NKTBAK02 backups verify SHA-256 and SQLite integrity_check before restore.",
		Public:     true,
		Distilled:  true,
		AutoAnchor: true,
	})
	if err != nil {
		t.Fatalf("Remember public: %v", err)
	}
	ga, err := mem1.GroundedAnswer(ctx, memory.GroundedAnswerInput{
		Claims: []reasoning.Claim{{
			Text:  "WAL-safe NKTBAK02 backups verify SHA-256 and SQLite integrity_check before restore.",
			Cites: []reasoning.FragmentRef{{Shard: "ops", Seq: pubFrag.Seq}},
		}},
		AutoAnchor: true,
	})
	if err != nil || ga.ReceiptToken == "" {
		t.Fatalf("GroundedAnswer: ga=%+v err=%v", ga, err)
	}

	// 2. Start a live durable StandingOrderWorkflow inside sealed `workflows.sqlite` + `workflows.key`!
	orderID := "so-survive-backup-1"
	if _, err := wc1.StartStandingOrderAsync(ctx, orderID, market.StandingOrderInput{
		OrderID:     orderID,
		Domains:     []string{"bsv"},
		Query:       "post-restore standing order settlement",
		MaxSats:     300,
		TargetShard: "restored-acquired",
		TTL:         10 * time.Minute,
		WaitTimeout: 20 * time.Second,
	}); err != nil {
		t.Fatalf("StartStandingOrderAsync: %v", err)
	}
	for range 50 {
		if st, gErr := wc1.StandingOrderStatus(ctx, orderID); gErr == nil && st.Status == "watching" {
			break
		}
		time.Sleep(50 * time.Millisecond)
	}

	// 3. Regression [F-11.2]: Hammer `hub_modules/bbox/payments.jsonl` AND concurrent SQLite `Remember` writes
	// continuously while `BackupNow` snapshots and tars `liveDir`!
	paymentsPath := filepath.Join(liveDir, "hub_modules", "bbox", "payments.jsonl")
	if err := os.MkdirAll(filepath.Dir(paymentsPath), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(paymentsPath, []byte("{\"seq\":0}\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	var stopMutators atomic.Bool
	writerDone := make(chan struct{})
	go func() {
		defer close(writerDone)
		for i := 1; !stopMutators.Load(); i++ {
			f, oErr := os.OpenFile(paymentsPath, os.O_APPEND|os.O_WRONLY, 0o600)
			if oErr == nil {
				_, _ = fmt.Fprintf(f, "{\"seq\":%d,\"sats\":10}\n", i)
				_ = f.Close()
			}
			if i <= 8 {
				_, _ = mem1.Remember(ctx, memory.RememberInput{
					Shard: "ops",
					Text:  fmt.Sprintf("concurrent live write #%d during backup", i),
				})
			}
			time.Sleep(5 * time.Millisecond)
		}
	}()

	sink, err := backup.NewLocalDirSink(backupDir)
	if err != nil {
		t.Fatal(err)
	}
	mgr := backup.NewManager(backup.Config{
		DB:      db1,
		Port:    port1,
		DataDir: liveDir,
		Sink:    sink,
		Keep:    3,
	})

	bakRes, err := mgr.BackupNow(ctx)
	stopMutators.Store(true)
	<-writerDone
	if err != nil {
		t.Fatalf("BackupNow under concurrent load failed: %v", err)
	}
	if bakRes.Manifest.Files["nektar.sqlite"].Size == 0 || bakRes.Manifest.Files["wallet/wallet.sqlite"].Size == 0 {
		t.Fatalf("expected nektar.sqlite AND wallet/wallet.sqlite in backup manifest, got %+v", bakRes.Manifest.Files)
	}

	// VerifyArchive MUST succeed with zero T0-vs-T1 SHA-256 mismatch (`[F-11.2]`)!
	archiveBytes, err := os.ReadFile(bakRes.Location)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := backup.VerifyArchive(ctx, port1.WalletInterface(), archiveBytes); err != nil {
		t.Fatalf("Regression [F-11.2]: VerifyArchive failed after concurrent hub_modules writes: %v", err)
	}
	// Save operator identity.json (simulating offline recovery seed) BEFORE closing & wiping live node!
	idJSON, err := os.ReadFile(filepath.Join(liveDir, "wallet", "identity.json"))
	if err != nil {
		t.Fatalf("read identity.json: %v", err)
	}

	// Tear down live node completely before clean-room restore!
	br1.Stop()
	_ = mkt1.CloseWorkflows()
	_ = mem1.Close()
	_ = port1.Close()
	_ = db1.Close()

	// 4. Open recovery wallet from saved identity.json, unwrap & restore into empty `cleanRoomDir`, then boot clean-room node!
	recWalletDir := filepath.Join(t.TempDir(), "wallet")
	_ = os.MkdirAll(recWalletDir, 0o700)
	_ = os.WriteFile(filepath.Join(recWalletDir, "identity.json"), idJSON, 0o600)
	recPort, err := chain.Open(ctx, chain.Config{Network: "memory", DataDir: filepath.Dir(recWalletDir), SharedMemoryChain: shared})
	if err != nil {
		t.Fatalf("open recovery wallet: %v", err)
	}
	if _, err := backup.RestoreArchive(ctx, recPort.WalletInterface(), archiveBytes, cleanRoomDir); err != nil {
		_ = recPort.Close()
		t.Fatalf("RestoreArchive to cleanRoomDir: %v", err)
	}
	_ = recPort.Close()
	// Copy identity.json into cleanRoomDir/wallet/identity.json so clean-room node boots with exact same identity!
	_ = os.MkdirAll(filepath.Join(cleanRoomDir, "wallet"), 0o700)
	_ = os.WriteFile(filepath.Join(cleanRoomDir, "wallet", "identity.json"), idJSON, 0o600)

	sellerSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(market.PurchaseResponse{
			OK:     true,
			Status: "awaiting_confirmation",
		})
	}))
	defer sellerSrv.Close()

	db2, port2, _, mem2 := openDiskNode(t, ctx, cleanRoomDir, shared)
	defer func() {
		_ = mem2.Close()
		_ = port2.Close()
		_ = db2.Close()
	}()
	mkt2 := market.NewEngine(mem2, market.DefaultPolicy())
	br2 := market.NewBroker(mem2, mkt2, nil, market.BrokerConfig{HTTPClient: sellerSrv.Client()})
	defer br2.Stop()
	wc2, err := mkt2.StartWorkflows(ctx, cleanRoomDir)
	if err != nil {
		t.Fatalf("StartWorkflows on clean-room restored dir failed (SealedConverter key mismatch?): %v", err)
	}
	defer func() { _ = mkt2.CloseWorkflows() }()

	// Verify CLKA-encrypted shard decrypts cleanly for Level-2 owner (while Level-0 external peer stays isolated!) & `nektarr1.*` receipt verifies green in clean room!
	if l0, _ := mem2.Recall(ctx, memory.RecallInput{
		Shard:                "private-vault",
		Principal:            policy.Principal{Type: "Agent", ID: "external-peer", Level: 0},
		AllowUnanchoredDraft: true,
	}); len(l0) != 0 {
		t.Fatalf("expected Level-0 principal to be blocked from Level-2 CLKA vault, got %+v", l0)
	}
	privRecalled, err := mem2.Recall(ctx, memory.RecallInput{
		Shard:                "private-vault",
		Principal:            policy.Principal{Type: "Agent", ID: "owner", Level: 2},
		AllowUnanchoredDraft: true,
	})
	if err != nil || len(privRecalled) == 0 || !strings.Contains(privRecalled[0].Text, "every 30 days") {
		t.Fatalf("clean-room CLKA Recall failed: recalled=%+v err=%v", privRecalled, err)
	}
	vr, err := mem2.VerifyReceipt(ctx, ga.ReceiptToken)
	if err != nil || !vr.OK || vr.Verdict != "green" {
		t.Fatalf("clean-room VerifyReceipt failed: vr=%+v err=%v", vr, err)
	}

	// 5. Prove the restored `StandingOrderWorkflow` wakes up in `cleanRoomDir` and fills a live Seller offer!
	sellerDir := t.TempDir()
	sDB, sPort, sObj, sellerMem := openDiskNode(t, ctx, sellerDir, shared)
	defer func() {
		_ = sellerMem.Close()
		_ = sPort.Close()
		_ = sDB.Close()
	}()
	sellerMkt := market.NewEngine(sellerMem, market.DefaultPolicy())
	sFrag, err := sellerMem.Remember(ctx, memory.RememberInput{
		Shard:      "bsv-intel",
		Text:       "Clean-room restored StandingOrder filled seamlessly after NKTBAK02 disaster recovery!",
		Public:     true,
		Distilled:  true,
		AutoAnchor: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	sPB, _, err := sellerMem.Prove(ctx, "bsv-intel", sFrag.Seq)
	if err != nil {
		t.Fatal(err)
	}
	buyerPub := port2.IdentityPubHex()
	soOffer, soKey, soChirp, err := sellerMkt.PrepareDirectSale(ctx, "bsv-intel", sFrag.Seq, 180, buyerPub)
	if err != nil {
		t.Fatal(err)
	}
	soCTHex := soOffer.CiphertextHex
	if soChirp != "" && soCTHex == "" {
		if rawCT, rErr := bstack.ResolveChirp(sObj, soChirp); rErr == nil && len(rawCT) > 0 {
			soCTHex = hex.EncodeToString(rawCT)
		}
	}
	soOfferJSON, _ := json.Marshal(soOffer)

	if ok, err := wc2.SignalStandingOrderOffer(ctx, orderID, bstack.OfferAd{
		OfferID:        "off-post-restore-1",
		Pub:            soOffer.SellerPub,
		BuyerPub:       buyerPub,
		Net:            "memory",
		Domains:        []string{"bsv"},
		PriceSats:      180,
		PayIdentityKey: sPort.IdentityPubHex(),
		SellerURL:      sellerSrv.URL,
		Shard:          "bsv-intel",
		Leaf:           sFrag.Leaf,
		ChirpURL:       soChirp,
		KeyCommitHex:   soOffer.KeyCommitment,
		SaleOffer:      soOfferJSON,
		Direct:         true,
	}); err != nil || !ok {
		t.Fatalf("SignalStandingOrderOffer post-restore: ok=%v err=%v", ok, err)
	}

	childDealID := "so-" + orderID + "-1"
	for range 60 {
		if dst, gErr := wc2.BuyerDealStatus(ctx, childDealID); gErr == nil && (dst.Status == "offered" || dst.Status == "paid_awaiting_reveal") {
			break
		}
		time.Sleep(50 * time.Millisecond)
	}
	if ok, err := wc2.DeliverBuyerKey(ctx, childDealID, market.ClaimSignal{
		ClaimTxID:     "tx-restored-claim-1",
		ContentKeyHex: hex.EncodeToString(soKey[:]),
		CiphertextHex: soCTHex,
		ChirpURL:      soChirp,
		ProofBundle:   sPB,
	}); err != nil || !ok {
		t.Fatalf("DeliverBuyerKey on restored StandingOrder child deal: ok=%v err=%v", ok, err)
	}

	var filled *market.StandingOrderState
	for range 60 {
		if st, gErr := wc2.StandingOrderStatus(ctx, orderID); gErr == nil && st.Status == "filled" {
			filled = st
			break
		}
		time.Sleep(50 * time.Millisecond)
	}
	if filled == nil || !strings.Contains(filled.DeliveredText, "NKTBAK02 disaster recovery") {
		t.Fatalf("expected restored StandingOrderWorkflow to complete as filled, got %+v", filled)
	}
}
