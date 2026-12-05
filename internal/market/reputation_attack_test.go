package market

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/bsv-blockchain/go-sdk/script"
	"github.com/bsv-blockchain/go-sdk/transaction"
	"github.com/bsv-blockchain/go-sdk/transaction/template/p2pkh"

	"github.com/kryptokrates/nektar/internal/bstack"
	"github.com/kryptokrates/nektar/internal/chain"
	"github.com/kryptokrates/nektar/internal/core"
	"github.com/kryptokrates/nektar/internal/memory"
	"github.com/kryptokrates/nektar/internal/reputation"
	"github.com/kryptokrates/nektar/internal/sandbox"
	"github.com/kryptokrates/nektar/internal/store"
)

func newSharedMemoryNode(t *testing.T, ctx context.Context, shared *chain.SharedMemoryChain) *memory.Service {
	t.Helper()
	db, err := store.Open(":memory:")
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })
	port, err := chain.Open(ctx, chain.Config{Network: "memory", DataDir: t.TempDir(), SharedMemoryChain: shared})
	if err != nil {
		t.Fatalf("chain.Open: %v", err)
	}
	mem, err := memory.New(db, port, bstack.NewGroupRegistry(), bstack.NewMemoryObjectStore(), memory.Config{})
	if err != nil {
		t.Fatalf("memory.New: %v", err)
	}
	return mem
}

func buildFundedTestPaymentBEEF(t *testing.T, ctx context.Context, payerPort, payeePort *chain.Port, sats uint64) (string, []byte) {
	t.Helper()
	addrStr, err := payeePort.FundAddress()
	if err != nil {
		t.Fatalf("FundAddress: %v", err)
	}
	addr, err := script.NewAddressFromString(addrStr)
	if err != nil {
		t.Fatalf("NewAddressFromString: %v", err)
	}
	lock, err := p2pkh.Lock(addr)
	if err != nil {
		t.Fatalf("p2pkh.Lock: %v", err)
	}
	tx, fee, spend, err := payerPort.BuildFundedTx(ctx, []*transaction.TransactionOutput{
		{Satoshis: sats, LockingScript: lock},
	})
	if err != nil {
		t.Fatalf("BuildFundedTx: %v", err)
	}
	txid, err := payerPort.Broadcast(ctx, tx, fee, spend)
	if err != nil {
		t.Fatalf("Broadcast: %v", err)
	}
	beef, err := chain.SafeAtomicBEEF(tx)
	if err != nil {
		t.Fatalf("SafeAtomicBEEF: %v", err)
	}
	return txid, beef
}

func TestGauntlet_FakeTxIDWashTradeCrossNetAndDuplicateOutpointRejected(t *testing.T) {
	ctx := context.Background()
	shared := chain.NewSharedMemoryChain()
	observerMem := newSharedMemoryNode(t, ctx, shared)
	colluderA := newSharedMemoryNode(t, ctx, shared)
	colluderB := newSharedMemoryNode(t, ctx, shared)
	engA := NewEngine(colluderA, DefaultPolicy())
	engB := NewEngine(colluderB, DefaultPolicy())

	pubA := engA.salePubHex()
	pubB := engB.salePubHex()
	ontID := hex.EncodeToString(core.SHA256([]byte("ont-wash-guard")))
	now := time.Now().Unix()

	// 1. Paper DealReceipt with a fake PaymentTxID and NO SPV PaymentBEEF MUST be rejected by observer!
	fakeDR := DealReceipt{
		Version:       DealReceiptVersion,
		Net:           "memory",
		DealID:        "wash-fake-tx-1",
		OfferID:       "off-wash-1",
		BuyerPub:      pubA,
		SellerPub:     pubB,
		PriceSats:     1_000_000,
		PaymentTxID:   strings.Repeat("ab", 32),
		KeyCommitment: strings.Repeat("cd", 32),
		SettledAt:     now,
	}
	if err := SignDealReceiptSeller(ctx, pubB, engB.signSaleDigest, &fakeDR); err != nil {
		t.Fatalf("SignDealReceiptSeller: %v", err)
	}
	if err := SignDealReceiptBuyer(ctx, pubA, engA.signSaleDigest, &fakeDR); err != nil {
		t.Fatalf("SignDealReceiptBuyer: %v", err)
	}
	fakeDRTok, err := EncodeDealReceiptToken(fakeDR)
	if err != nil {
		t.Fatalf("EncodeDealReceiptToken: %v", err)
	}
	fakeDigest, _ := DealReceiptDigest(fakeDR)
	fakeAtt := reputation.Attestation{
		Version:          reputation.AttestationVersion,
		Net:              "memory",
		Seq:              1,
		Role:             reputation.RoleBuyerRatesSeller,
		IssuerPub:        pubA,
		SubjectPub:       pubB,
		OntologyID:       ontID,
		DealID:           fakeDR.DealID,
		DealReceiptHash:  hex.EncodeToString(fakeDigest),
		DealReceiptToken: fakeDRTok,
		SettledSats:      1_000_000,
		Scores:           reputation.Vector6D{AccBP: 9500, ConsBP: 9500, DispBP: 10000, PredBP: 9500, CollabBP: 9500, ProvBP: 9500},
		Timestamp:        now,
	}
	if err := reputation.SignAttestation(&fakeAtt, pubA, func(d []byte) ([]byte, error) {
		return engA.signSaleDigest(ctx, d)
	}); err != nil {
		t.Fatalf("SignAttestation fake: %v", err)
	}
	if _, err := SaveVerifiedAttestationWithChain(ctx, observerMem.DB(), observerMem.Chain(), "memory", &fakeAtt, nil); err == nil {
		t.Fatal("CRITICAL: observer accepted paper DealReceipt with fake PaymentTxID and no SPV PaymentBEEF!")
	}

	// 2. Real funded SPV PaymentBEEF for 500 sats CANNOT be inflated to a 1,000,000-sat receipt!
	realTxID, realBEEF := buildFundedTestPaymentBEEF(t, ctx, colluderA.Chain(), colluderB.Chain(), 500)
	inflatedDR := fakeDR
	inflatedDR.DealID = "wash-inflated-sats"
	inflatedDR.PaymentTxID = realTxID
	inflatedDR.PaymentOutputIndex = 0
	inflatedDR.PaymentBEEF = realBEEF
	inflatedDR.PriceSats = 1_000_000
	inflatedDR.FieldsRoot = ""
	_ = SignDealReceiptSeller(ctx, pubB, engB.signSaleDigest, &inflatedDR)
	_ = SignDealReceiptBuyer(ctx, pubA, engA.signSaleDigest, &inflatedDR)
	infTok, _ := EncodeDealReceiptToken(inflatedDR)
	infDigest, _ := DealReceiptDigest(inflatedDR)
	infAtt := fakeAtt
	infAtt.DealID = inflatedDR.DealID
	infAtt.DealReceiptHash = hex.EncodeToString(infDigest)
	infAtt.DealReceiptToken = infTok
	_ = reputation.SignAttestation(&infAtt, pubA, func(d []byte) ([]byte, error) { return engA.signSaleDigest(ctx, d) })
	if _, err := SaveVerifiedAttestationWithChain(ctx, observerMem.DB(), observerMem.Chain(), "memory", &infAtt, nil); err == nil {
		t.Fatal("CRITICAL: observer accepted inflated 1,000,000-sat receipt backed by only 500-sat payment output!")
	}

	// 3. Honest 500-sat SPV-backed receipt succeeds ONCE, fails on Mainnet cross-replay, and fails on Outpoint recycling!
	honestDR := fakeDR
	honestDR.DealID = "real-500-sat-deal"
	honestDR.PaymentTxID = realTxID
	honestDR.PaymentOutputIndex = 0
	honestDR.PaymentBEEF = realBEEF
	honestDR.PriceSats = 500
	honestDR.FieldsRoot = ""
	_ = SignDealReceiptSeller(ctx, pubB, engB.signSaleDigest, &honestDR)
	_ = SignDealReceiptBuyer(ctx, pubA, engA.signSaleDigest, &honestDR)
	honTok, _ := EncodeDealReceiptToken(honestDR)
	honDigest, _ := DealReceiptDigest(honestDR)
	honAtt := fakeAtt
	honAtt.DealID = honestDR.DealID
	honAtt.DealReceiptHash = hex.EncodeToString(honDigest)
	honAtt.DealReceiptToken = honTok
	honAtt.SettledSats = 500
	_ = reputation.SignAttestation(&honAtt, pubA, func(d []byte) ([]byte, error) { return engA.signSaleDigest(ctx, d) })

	if _, err := SaveVerifiedAttestationWithChain(ctx, observerMem.DB(), observerMem.Chain(), "main", &honAtt, nil); !errors.Is(err, core.ErrCrossNetworkArtifact) {
		t.Fatalf("expected ErrCrossNetworkArtifact when replaying memory attestation onto main, got %v", err)
	}
	if _, err := SaveVerifiedAttestationWithChain(ctx, observerMem.DB(), observerMem.Chain(), "memory", &honAtt, nil); err != nil {
		t.Fatalf("expected valid 500-sat SPV-backed attestation to succeed, got %v", err)
	}

	// Recycle exact same (realTxID, vout=0) inside a second DealReceipt -> ErrDuplicatePaymentAttestation!
	recycledDR := honestDR
	recycledDR.DealID = "recycled-same-utxo-deal-2"
	recycledDR.FieldsRoot = ""
	_ = SignDealReceiptSeller(ctx, pubB, engB.signSaleDigest, &recycledDR)
	_ = SignDealReceiptBuyer(ctx, pubA, engA.signSaleDigest, &recycledDR)
	recTok, _ := EncodeDealReceiptToken(recycledDR)
	recDigest, _ := DealReceiptDigest(recycledDR)
	recAtt := honAtt
	recAtt.DealID = recycledDR.DealID
	recAtt.DealReceiptHash = hex.EncodeToString(recDigest)
	recAtt.DealReceiptToken = recTok
	_ = reputation.SignAttestation(&recAtt, pubA, func(d []byte) ([]byte, error) { return engA.signSaleDigest(ctx, d) })
	if _, err := SaveVerifiedAttestationWithChain(ctx, observerMem.DB(), observerMem.Chain(), "memory", &recAtt, nil); !errors.Is(err, store.ErrDuplicatePaymentAttestation) {
		t.Fatalf("expected ErrDuplicatePaymentAttestation on recycled payment outpoint, got %v", err)
	}
}

func TestGauntlet_HostageReceiptUnilateralSlashCountersigRollbackAndBoxReputation(t *testing.T) {
	ctx := context.Background()
	shared := chain.NewSharedMemoryChain()
	buyerMem := newSharedMemoryNode(t, ctx, shared)
	scamSellerMem := newSharedMemoryNode(t, ctx, shared)
	honestSellerMem := newSharedMemoryNode(t, ctx, shared)
	thirdPartyMem := newSharedMemoryNode(t, ctx, shared)

	buyerEng := NewEngine(buyerMem, DefaultPolicy())
	scamEng := NewEngine(scamSellerMem, DefaultPolicy())
	honestEng := NewEngine(honestSellerMem, DefaultPolicy())
	thirdPartyEng := NewEngine(thirdPartyMem, DefaultPolicy())

	buyerPub := buyerEng.salePubHex()
	scamPub := scamEng.salePubHex()
	honestPub := honestEng.salePubHex()
	ontID := hex.EncodeToString(core.SHA256([]byte("ont-hostage")))

	// === PART A: Hostage Receipt Unilateral Fault Proof ===
	// Scam seller signs a real OfferAd, takes Buyer's 200-sat BSV payment, delivers corrupt bytes, and refuses SellerSig!
	scamOffer := bstack.OfferAd{
		OfferID:    "off-scam-hostage-1",
		WantID:     "deal-scam-hostage-1",
		Pub:        scamPub,
		Net:        "memory",
		Domains:    []string{"sec"},
		OntologyID: ontID,
		PriceSats:  200,
		Shard:      "scam-shard",
		Leaf:       strings.Repeat("11", 32),
		Exp:        time.Now().Add(time.Hour).UnixMilli(),
	}
	scamOfferSig, err := bstack.SignArtifactWithSigner(scamEng.signer, scamOffer)
	if err != nil {
		t.Fatalf("SignArtifactWithSigner scamOffer: %v", err)
	}
	scamOfferJSON, _ := json.Marshal(scamOffer)
	scamPayTxID, scamPayBEEF := buildFundedTestPaymentBEEF(t, ctx, buyerMem.Chain(), scamSellerMem.Chain(), 200)

	_ = buyerMem.DB().SetKV("offer_sig:"+scamOffer.OfferID, scamOfferSig)
	if err := buyerMem.DB().SaveDeal(store.DealRecord{
		DealID:             "deal-scam-hostage-1",
		Role:               "buyer",
		Status:             "paid",
		ChosenOfferJSON:    scamOfferJSON,
		PaymentTxID:        scamPayTxID,
		PaymentOutputIndex: 0,
		PaymentBEEF:        scamPayBEEF,
		CounterpartyPub:    scamPub,
		PriceSats:          200,
	}); err != nil {
		t.Fatalf("SaveDeal scam: %v", err)
	}

	faultAttTok, err := buyerEng.EmitUnilateralFaultAttestation(ctx, "deal-scam-hostage-1", reputation.FaultCorruptPayload, "ciphertext tag mismatch")
	if err != nil {
		t.Fatalf("EmitUnilateralFaultAttestation: %v", err)
	}

	// Third-party node pins buyerPub, receives Buyer's unilateral fault token from overlay, and verifies SPV + OfferAd!
	tpPol := DefaultPolicy()
	tpPol.PreferredSellers = map[string]bool{buyerPub: true}
	thirdPartyEng = NewEngine(thirdPartyMem, tpPol)
	decodedFaultAtt, err := reputation.DecodeAttestationToken(faultAttTok)
	if err != nil {
		t.Fatalf("DecodeAttestationToken fault: %v", err)
	}
	if _, err := SaveVerifiedAttestationWithChain(ctx, thirdPartyMem.DB(), thirdPartyMem.Chain(), "memory", decodedFaultAtt, nil); err != nil {
		t.Fatalf("Third-party SaveVerifiedAttestationWithChain unilateral fault failed: %v", err)
	}
	_, _ = RecomputeReputationForNetOntology(thirdPartyMem.DB(), "memory", thirdPartyEng.salePubHex(), ontID, map[string]bool{buyerPub: true})
	tpEval, tpVecs, err := EvaluateTrustForOntology(thirdPartyMem.DB(), thirdPartyEng.salePubHex(), ontID, thirdPartyEng.Policy(), nil, nil)
	if err != nil {
		t.Fatalf("EvaluateTrustForOntology third-party: %v", err)
	}
	if !tpEval.SybilOrSlashed[scamPub] {
		t.Fatalf("expected third-party Mangle gate to classify scamSeller as sybil_or_slashed, got %+v", tpEval)
	}
	// Scam seller offering 1-sat bait MUST be completely filtered out of ranking!
	rankedAfterSlash := RankOffersWithTrustAnd6DAt(
		bstack.WantAd{WantID: "w-next", Net: "memory", Domains: []string{"sec"}, MaxSats: 500},
		[]bstack.OfferAd{{OfferID: "scam-bait", WantID: "w-next", Pub: scamPub, Net: "memory", Domains: []string{"sec"}, PriceSats: 1, Leaf: strings.Repeat("22", 32)}},
		thirdPartyEng.Policy(), tpEval, tpVecs, nil, time.Now().Unix(),
	)
	if len(rankedAfterSlash) != 0 {
		t.Fatalf("expected slashed scamSeller to be hard-dropped from ranking, got %+v", rankedAfterSlash)
	}

	// === PART B: Bilateral Countersig Loop + Seller CounterProof + Rollback Immunity ===
	honPayTxID, honPayBEEF := buildFundedTestPaymentBEEF(t, ctx, buyerMem.Chain(), honestSellerMem.Chain(), 1000)
	honDR := DealReceipt{
		Version:       DealReceiptVersion,
		Net:           "memory",
		DealID:        "deal-honest-1",
		OfferID:       "off-honest-1",
		BuyerPub:      buyerPub,
		SellerPub:     honestPub,
		Domains:       []string{"sec"},
		PriceSats:     1000,
		PaymentTxID:   honPayTxID,
		PaymentBEEF:   honPayBEEF,
		KeyCommitment: strings.Repeat("33", 32),
		SettledAt:     time.Now().Unix(),
	}
	if err := SignDealReceiptSeller(ctx, honestPub, honestEng.signSaleDigest, &honDR); err != nil {
		t.Fatalf("SignDealReceiptSeller honest: %v", err)
	}
	sellerInitJSON, _ := json.Marshal(honDR)
	_ = honestSellerMem.DB().SaveDeal(store.DealRecord{
		DealID:          "sell-off-honest-1",
		Role:            "seller",
		Status:          "settled",
		DealReceiptJSON: sellerInitJSON,
		PaymentTxID:     honPayTxID,
		PaymentBEEF:     honPayBEEF,
		CounterpartyPub: buyerPub,
		PriceSats:       1000,
	})
	_ = RecordCountersigOwed(honestSellerMem.DB(), "sell-off-honest-1", buyerPub, honPayTxID, 1000, sellerInitJSON)

	// Buyer countersigns and delivers DealCountersigMessage -> Seller fulfills countersig_owed & records CounterProof!
	if err := SignDealReceiptBuyer(ctx, buyerPub, buyerEng.signSaleDigest, &honDR); err != nil {
		t.Fatalf("SignDealReceiptBuyer honest: %v", err)
	}
	honDRTok, _ := EncodeDealReceiptToken(honDR)
	if err := honestEng.HandleDealCountersig(ctx, DealCountersigMessage{
		DealID:           honDR.DealID,
		OfferID:          honDR.OfferID,
		BuyerPub:         buyerPub,
		DealReceiptToken: honDRTok,
	}); err != nil {
		t.Fatalf("HandleDealCountersig: %v", err)
	}
	openOb, overdueOb, _ := honestSellerMem.DB().CountObligations()
	if openOb != 0 || overdueOb != 0 {
		t.Fatalf("expected countersig_owed obligation fulfilled (0 open/overdue), got open=%d overdue=%d", openOb, overdueOb)
	}
	cps, _ := honestSellerMem.DB().ListUnilateralCounterProofs("memory")
	if _, hasCP := cps["deal-honest-1"]; !hasCP {
		t.Fatal("expected SellerCounterProof persisted after bilateral countersignature")
	}

	// Buyer emits Seq=1 positive rating, then runs `RecordTaskOutcomeAndReRate` with exitCode=1 (Seq=2 downgrade).
	honDRJSON, _ := json.Marshal(honDR)
	honOfferJSON, _ := json.Marshal(bstack.OfferAd{OfferID: "off-honest-1", Pub: honestPub, OntologyID: ontID, PriceSats: 1000})
	_ = buyerMem.DB().SaveDeal(store.DealRecord{
		DealID:          "deal-honest-1",
		Role:            "buyer",
		Status:          "settled",
		ChosenOfferJSON: honOfferJSON,
		DealReceiptJSON: honDRJSON,
		PaymentTxID:     honPayTxID,
		PaymentBEEF:     honPayBEEF,
		CounterpartyPub: honestPub,
		PriceSats:       1000,
	})
	initScores := reputation.EvaluatePurchasedFragment(reputation.BuyerEvalInput{
		SellerPub: honestPub, OntologyID: ontID, SPVVerified: true, MPEVerified: true,
	})
	seq1Tok, err := buyerEng.EmitPostDealAttestation(ctx, reputation.RoleBuyerRatesSeller, honDR, ontID, initScores, []string{"sec"})
	if err != nil {
		t.Fatalf("EmitPostDealAttestation seq=1: %v", err)
	}
	afterOutcome, err := buyerEng.RecordTaskOutcomeAndReRate(ctx, "deal-honest-1", 1, "unit test failed downstream")
	if err != nil {
		t.Fatalf("RecordTaskOutcomeAndReRate: %v", err)
	}
	if afterOutcome.PredBP != 2000 {
		t.Fatalf("expected PredBP=2000 after failed task outcome, got %d", afterOutcome.PredBP)
	}
	// Replay of Seq=1 token MUST fail closed with ErrStaleOrConflictingAttestation!
	seq1Att, _ := reputation.DecodeAttestationToken(seq1Tok)
	if _, err := SaveVerifiedAttestationWithChain(ctx, buyerMem.DB(), buyerMem.Chain(), "memory", seq1Att, nil); !errors.Is(err, store.ErrStaleOrConflictingAttestation) {
		t.Fatalf("expected ErrStaleOrConflictingAttestation on Seq=1 rollback replay, got %v", err)
	}

	// === PART C: Paid WASM Box (`nektarx1.*`) Reputation + `blogs` Audit Chain ===
	boxTxID, _ := buildFundedTestPaymentBEEF(t, ctx, buyerMem.Chain(), honestSellerMem.Chain(), 5000)
	boxRcp := sandbox.ExecutionReceipt{
		Version:        2,
		Network:        "memory",
		SkillName:      "risk-scorer",
		SkillVersion:   "1.0.0",
		WasmSHA256:     strings.Repeat("44", 32),
		ManifestSHA256: strings.Repeat("55", 32),
		InputSHA256:    strings.Repeat("66", 32),
		OutputSHA256:   strings.Repeat("77", 32),
		PaymentTxID:    boxTxID,
		PaidSats:       5000,
		BuyerPubHex:    buyerPub,
		SellerPubHex:   honestPub,
		ExecutorPubHex: honestPub,
		TEEScheme:      "amd-sev-snp-v1",
		ElapsedMs:      120,
		Timestamp:      time.Now().Unix(),
	}
	boxDigest, _ := boxRcp.SignableDigest()
	boxSig, _ := honestEng.signSaleDigest(ctx, boxDigest)
	boxRcp.SignatureDERHex = hex.EncodeToString(boxSig)
	boxTok, err := boxRcp.EncodeToken()
	if err != nil {
		t.Fatalf("boxRcp.EncodeToken: %v", err)
	}
	boxAttTok, err := buyerEng.EmitPostBoxAttestation(ctx, boxTok, reputation.BoxEvalInput{
		SellerPub:          honestPub,
		OntologyID:         ontID,
		ReceiptVerified:    true,
		SchemaValid:        true,
		DeterministicMatch: true,
		TEEAttested:        true,
		ElapsedMs:          120,
	}, []string{"sec"})
	if err != nil || !strings.HasPrefix(boxAttTok, reputation.TokenPrefix) {
		t.Fatalf("EmitPostBoxAttestation failed: tok=%q err=%v", boxAttTok, err)
	}
	prevChainHash, ok, _ := buyerMem.DB().GetKV("rep_blogs_prev_hash")
	if !ok || len(prevChainHash) != 64 {
		t.Fatalf("expected LightBSV blogs attestation chain hash persisted, got %q (ok=%v)", prevChainHash, ok)
	}
}
