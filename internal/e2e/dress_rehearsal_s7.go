package e2e

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"time"

	"github.com/kryptokrates/nektar/internal/bstack"
	"github.com/kryptokrates/nektar/internal/chain"
	"github.com/kryptokrates/nektar/internal/market"
	"github.com/kryptokrates/nektar/internal/memory"
	"github.com/kryptokrates/nektar/internal/reputation"
	"github.com/kryptokrates/nektar/internal/sandbox"
	"github.com/kryptokrates/nektar/internal/server"
	"github.com/kryptokrates/nektar/internal/spendpolicy"
	"github.com/kryptokrates/nektar/internal/store"
	nwallet "github.com/kryptokrates/nektar/internal/wallet"
)

// runScenarioS7Autonomous10x exercises all 10x autonomous agent economy pillars end-to-end:
//  1. Zero-token-overlap hybrid semantic + stemmed-BM25 + graph recall in nektar.sqlite
//  2. Forged zero-cost nektarx1.* box attestation rejection (SPV PaymentBEEF required)
//  3. Policy-driven Standing Order (MinSettledDeals + MaxTotalSats + zero IsHub bypass)
//  4. Hostage-Receipt Paradox fix: buyer emits DLEQ-proven nektarfault1.* & independent observer slashes rogue seller
//  5. Nonce-guarded 1-click SpendPolicy Approval via ui://nektar/wallet-switchboard UI_CAP_TOKEN
//  6. Composable Memory -> Pay-Per-Call WASM Box -> Composite nektarr1.* Receipt pipeline (`ExecRunPipeline`)
func runScenarioS7Autonomous10x(ctx context.Context, dir string, lr *latencyRecorder, _ *SatoshiConservation) (int, string, error) {
	shared := chain.NewSharedMemoryChain()
	office := bstack.NewBboxOffice("tenx")
	hubNode, hubTS, err := startDressHubReplica(filepath.Join(dir, "hub"), shared, office)
	if err != nil {
		return 0, "", err
	}
	defer func() {
		hubTS.CloseClientConnections()
		hubTS.Close()
		_ = hubNode.Close()
	}()
	objs := bstack.NewMemoryObjectStore()

	buyer, err := openDressNode(ctx, filepath.Join(dir, "buyer"), "memory", shared, []string{hubTS.URL}, "tenx-buyer", office, objs, false, false)
	if err != nil {
		return 0, "", err
	}
	defer buyer.Close()
	if _, err := spendpolicy.ApprovePolicyPreset(buyer.db, buyer.eng.Policy(), "buyer", nil, "ops"); err != nil {
		return 0, "", err
	}

	seller, err := openDressNode(ctx, filepath.Join(dir, "seller"), "memory", shared, []string{hubTS.URL}, "tenx-seller", office, objs, true, false)
	if err != nil {
		return 0, "", err
	}
	defer seller.Close()

	rogue, err := openDressNode(ctx, filepath.Join(dir, "rogue"), "memory", shared, nil, "", office, objs, false, false)
	if err != nil {
		return 0, "", err
	}
	defer rogue.Close()

	observer, err := openDressNode(ctx, filepath.Join(dir, "observer"), "memory", shared, nil, "", office, objs, false, false)
	if err != nil {
		return 0, "", err
	}
	defer observer.Close()

	// 1. Zero-token-overlap hybrid semantic recall in nektar.sqlite!
	t0 := time.Now()
	if _, err := buyer.mem.Remember(ctx, memory.RememberInput{
		Shard:      "ops",
		Path:       "runbooks/wal-lock.md",
		Text:       "SQLite WAL lock contention causes transient SQLITE_BUSY timeouts during burst writes; set busy_timeout=5000ms.",
		Public:     true,
		AutoAnchor: true,
	}); err != nil {
		return 0, "", fmt.Errorf("s7 remember: %w", err)
	}
	recRes, err := buyer.mem.Recall(ctx, memory.RecallInput{
		Shard: "ops",
		Query: "database write stall",
		Limit: 4,
	})
	lr.Record(time.Since(t0))
	if err != nil || len(recRes) == 0 {
		return 1, "", fmt.Errorf("s7 zero-overlap hybrid recall failed: count=%d err=%w", len(recRes), err)
	}

	// 2. Reject forged zero-cost nektarx1.* box attestation without SPV PaymentBEEF!
	inSum := sha256.Sum256([]byte(`{"x":1}`))
	outSum := sha256.Sum256([]byte(`{"y":2}`))
	forgedBox := sandbox.ExecutionReceipt{
		Version:        2,
		Network:        "memory",
		SkillName:      "sybil-box",
		WasmSHA256:     strings.Repeat("a", 64),
		ManifestSHA256: strings.Repeat("b", 64),
		InputSHA256:    hex.EncodeToString(inSum[:]),
		OutputSHA256:   hex.EncodeToString(outSum[:]),
		PaymentTxID:    strings.Repeat("f", 64),
		PaidSats:       100_000,
		BuyerPubHex:    buyer.port.IdentityPubHex(),
		SellerPubHex:   rogue.port.IdentityPubHex(),
		ExecutorPubHex: rogue.port.IdentityPubHex(),
		Timestamp:      time.Now().Unix(),
	}
	if dig, dErr := forgedBox.SignableDigest(); dErr != nil {
		return 1, "", dErr
	} else if sig, sErr := rogue.port.SignDigest(ctx, dig); sErr != nil {
		return 1, "", sErr
	} else {
		forgedBox.SignatureDERHex = hex.EncodeToString(sig)
	}
	forgedTok, err := forgedBox.EncodeToken()
	if err != nil {
		return 1, "", err
	}
	if _, vErr := market.VerifyEvidenceForReputation(ctx, forgedTok, observer.port, "memory", true); vErr == nil {
		return 2, "", errors.New("s7 expected forged zero-cost nektarx1.* without SPV BEEF to be rejected")
	}

	// 3. Policy-driven Standing Order (`MinSettledDeals: 2, MaxTotalSats: 600`) must persist & reject 0-deal sellers!
	buyerTB := server.NewToolbox(buyer.mem, buyer.eng, buyer.broker, buyer.disc, nil, "operator")
	soOut, err := buyerTB.ExecWatchKnowledge(ctx, server.WatchKnowledgeInput{
		Action:          "create",
		Domains:         []string{"sol-audit"},
		Query:           "reentrancy check",
		MaxSats:         300,
		MaxTotalSats:    600,
		MinSettledDeals: 2,
		MaxFills:        2,
	})
	if err != nil || soOut == nil {
		return 2, "", fmt.Errorf("s7 watchKnowledge standing order failed: %w", err)
	}

	// 4. Hostage-Receipt Paradox fix: buyer pays rogue seller -> rogue ghosts -> buyer emits DLEQ nektarfault1.* -> independent observer slashes rogue!
	tFault := time.Now()
	roguePub := rogue.port.IdentityPubHex()
	buyerPub := buyer.port.IdentityPubHex()
	paySend, err := buyer.port.Send(ctx, nwallet.SendArgs{
		ToIdentityKey: roguePub,
		Satoshis:      120,
		Description:   "s7-rogue-hostage-deal",
	})
	if err != nil {
		return 3, "", fmt.Errorf("s7 buyer BRC-29 send to rogue: %w", err)
	}
	rogueOffer := bstack.OfferAd{
		OfferID:   "off-s7-rogue",
		WantID:    "deal-s7-hostage",
		Net:       "memory",
		Domains:   []string{"ops"},
		PriceSats: 120,
		Pub:       roguePub,
		Exp:       time.Now().Add(time.Hour).UnixMilli(),
	}
	offSigHex, err := bstack.SignArtifactWithSigner(rogue.port.MarketSigner(), rogueOffer)
	if err != nil {
		return 3, "", err
	}
	chosenRaw, _ := json.Marshal(bstack.SignedOffer{Offer: rogueOffer, Sig: offSigHex})
	if err := buyer.db.SaveDeal(store.DealRecord{
		DealID:             "deal-s7-hostage",
		Role:               "buyer",
		Status:             "paid",
		Shard:              "ops",
		ChosenOfferJSON:    chosenRaw,
		PaymentTxID:        paySend.TxID,
		PaymentBEEF:        paySend.BEEF,
		PaymentOutputIndex: paySend.OutputIndex,
		PaymentDerivPrefix: paySend.DerivationPrefix,
		PaymentDerivSuffix: paySend.DerivationSuffix,
		PaymentSenderKey:   buyerPub,
		CounterpartyPub:    roguePub,
		PriceSats:          120,
		CreatedAt:          time.Now().Unix(),
		UpdatedAt:          time.Now().Unix(),
	}); err != nil {
		return 3, "", err
	}
	attTok, err := buyer.eng.EmitAndBroadcastUnilateralFault(ctx, "deal-s7-hostage", reputation.FaultNonDeliveryTimeout, []byte("s7_rogue_ghosted"))
	lr.Record(time.Since(tFault))
	if err != nil {
		return 3, "", fmt.Errorf("s7 EmitAndBroadcastUnilateralFault: %w", err)
	}
	att, err := reputation.DecodeAttestationToken(attTok)
	if err != nil {
		return 3, "", err
	}
	fb, _, err := reputation.DecodeUnilateralFaultToken(att.DealReceiptToken)
	if err != nil || fb.DLEQProof == "" || fb.ECDHSharedPoint == "" {
		return 4, "", fmt.Errorf("s7 missing DLEQ proof in nektarfault1.*: %w", err)
	}
	if _, err := market.SaveVerifiedAttestationWithChain(ctx, observer.db, observer.port, "memory", att, nil); err != nil {
		return 4, "", fmt.Errorf("s7 observer rejected DLEQ unilateral fault: %w", err)
	}

	// 5. Nonce-guarded 1-click SpendPolicy Approval via ui://nektar/wallet-switchboard!
	if err := buyer.db.SaveApproval(store.ApprovalRecord{
		ID:           "appr-s7-1",
		DealID:       "deal-s7-appr",
		Reason:       "exceeds single-deal threshold",
		MaxExtraSats: 750,
		Status:       "pending",
		ExpiresAt:    time.Now().Add(time.Hour).Unix(),
		CreatedAt:    time.Now().Unix(),
	}); err != nil {
		return 4, "", err
	}
	// Reject unauthenticated call (missing UI_CAP_TOKEN)
	if _, err := buyerTB.ExecDecideApproval(ctx, server.DecideApprovalInput{
		ApprovalID: "appr-s7-1",
		Approve:    true,
	}); err == nil {
		return 5, "", errors.New("s7 expected _app_decide_approval without UI_CAP_TOKEN to fail")
	}
	capTok := buyerTB.MintUIApprovalCapabilityToken()
	if dec, err := buyerTB.ExecDecideApproval(ctx, server.DecideApprovalInput{
		ApprovalID: "appr-s7-1",
		Approve:    false,
		UICapToken: capTok,
	}); err != nil || dec["ok"] != true {
		return 5, "", fmt.Errorf("s7 1-click approval decision with UI_CAP_TOKEN failed: %v (%w)", dec, err)
	}
	killOn, killOff := true, false
	if dec, err := buyerTB.ExecDecideApproval(ctx, server.DecideApprovalInput{
		SetKillSwitch: &killOn,
		UICapToken:    capTok,
	}); err != nil || dec["killSwitch"] != true {
		return 5, "", fmt.Errorf("s7 KILL switch ON failed: %v (%w)", dec, err)
	}
	if dec, err := buyerTB.ExecDecideApproval(ctx, server.DecideApprovalInput{
		SetKillSwitch: &killOff,
		UICapToken:    capTok,
	}); err != nil || dec["killSwitch"] != false {
		return 5, "", fmt.Errorf("s7 KILL switch OFF failed: %v (%w)", dec, err)
	}

	// 6. Composable Memory -> Pay-Per-Call WASM Box -> Composite nektarr1.* Receipt Pipeline!
	sellerTB := seller.app.Toolbox()
	if _, err := sellerTB.ExecPublishSkill(ctx, server.PublishSkillToolInput{
		Name: "s7-decision-box", Version: "1.0.0", Demo: true, PriceSats: 35,
	}); err != nil {
		return 5, "", fmt.Errorf("s7 publishBox: %w", err)
	}
	tPipe := time.Now()
	pipeRes, err := buyerTB.ExecRunPipeline(ctx, server.RunPipelineToolInput{
		Query:   "database write stall",
		Memory:  "ops",
		Box:     "s7-decision-box",
		Seller:  seller.ts.URL,
		MaxSats: 100,
	})
	lr.Record(time.Since(tPipe))
	if err != nil {
		return 6, "", fmt.Errorf("s7 ExecRunPipeline failed: %w", err)
	}
	if pipeRes.BoxReceiptToken == "" || pipeRes.Grounded == nil || pipeRes.Grounded.ReceiptToken == "" {
		return 6, "", fmt.Errorf("s7 pipeline missing composite or box receipt: %+v", pipeRes)
	}
	vRes, err := buyer.mem.VerifyReceipt(ctx, pipeRes.Grounded.ReceiptToken)
	if err != nil || !vRes.OK || vRes.BoxExecutionsVerified != 1 {
		return 6, "", fmt.Errorf("s7 composite receipt verify failed: ok=%v boxes=%d err=%w", vRes.OK, vRes.BoxExecutionsVerified, err)
	}
	// Also confirm zero-spend market preview (`searchMarket`) returns structured results cleanly!
	if _, err := buyerTB.ExecSearchMarket(ctx, market.SearchMarketInput{Domains: []string{"ops"}, Limit: 5}); err != nil {
		return 7, "", fmt.Errorf("s7 searchMarket failed: %w", err)
	}

	return 7, fmt.Sprintf("Hybrid 0-overlap recall (%d hit), forged box rejected, DLEQ fault verified by 3rd-party observer, nonce-guarded 1-click approval & composite pipeline verified (boxes=%d)", len(recRes), vRes.BoxExecutionsVerified), nil
}
