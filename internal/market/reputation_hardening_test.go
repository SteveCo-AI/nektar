package market

import (
	"context"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/kryptokrates/nektar/internal/bstack"
	"github.com/kryptokrates/nektar/internal/chain"
	"github.com/kryptokrates/nektar/internal/core"
	"github.com/kryptokrates/nektar/internal/discovery"
	"github.com/kryptokrates/nektar/internal/memory"
	"github.com/kryptokrates/nektar/internal/reputation"
	"github.com/kryptokrates/nektar/internal/sandbox"
	"github.com/kryptokrates/nektar/internal/store"
	nwallet "github.com/kryptokrates/nektar/internal/wallet"
)

func TestUnifiedUnilateralFaultWithDLEQPassesRemoteVerification(t *testing.T) {
	ctx := context.Background()
	shared := chain.NewSharedMemoryChain()
	buyerMem := newSharedMemoryNode(t, ctx, shared)
	sellerMem := newSharedMemoryNode(t, ctx, shared)
	observerMem := newSharedMemoryNode(t, ctx, shared)

	buyerEng := NewEngine(buyerMem, DefaultPolicy())
	sellerEng := NewEngine(sellerMem, DefaultPolicy())
	sellerPub := sellerEng.salePubHex()
	ontID := hex.EncodeToString(core.SHA256([]byte("ont-fault-dleq")))

	// Build a signed OfferAd from seller and persist its signature in buyer KV (as decodeVerifiedOfferEvent does).
	off := bstack.OfferAd{
		OfferID:    "off-dleq-1",
		WantID:     "want-dleq-1",
		Pub:        sellerPub,
		Net:        "memory",
		Domains:    []string{"ops"},
		OntologyID: ontID,
		PriceSats:  400,
		Leaf:       hex.EncodeToString(core.SHA256([]byte("leaf-dleq"))),
		Exp:        time.Now().Add(time.Hour).UnixMilli(),
	}
	offSig, err := bstack.SignArtifactWithSigner(sellerEng.signer, off)
	if err != nil {
		t.Fatalf("SignArtifactWithSigner: %v", err)
	}
	if err := buyerMem.DB().SetKV("offer_sig:"+off.OfferID, offSig); err != nil {
		t.Fatalf("SetKV offer_sig: %v", err)
	}
	offJSON, _ := json.Marshal(off)

	// Buyer sends real BRC-29 payment to seller.
	prefixB64 := base64.StdEncoding.EncodeToString([]byte("dleq-pref-000001"))
	suffixB64 := base64.StdEncoding.EncodeToString([]byte("dleq-suff-000001"))
	sendRes, err := buyerMem.Chain().Send(ctx, nwallet.SendArgs{
		ToIdentityKey:    sellerPub,
		Satoshis:         400,
		DerivationPrefix: prefixB64,
		DerivationSuffix: suffixB64,
		Description:      "test unilateral fault brc29 pay",
	})
	if err != nil {
		t.Fatalf("buyer Send BRC-29: %v", err)
	}
	payBEEF := sendRes.BEEF
	if len(payBEEF) == 0 && sendRes.Tx != nil {
		payBEEF, _ = chain.SafeAtomicBEEF(sendRes.Tx)
	}
	if err := buyerMem.DB().SaveDeal(store.DealRecord{
		DealID:             "deal-dleq-1",
		Role:               "buyer",
		Status:             "paid",
		CounterpartyPub:    sellerPub,
		PriceSats:          400,
		PaymentTxID:        sendRes.TxID,
		PaymentOutputIndex: sendRes.OutputIndex,
		PaymentBEEF:        payBEEF,
		PaymentDerivPrefix: prefixB64,
		PaymentDerivSuffix: suffixB64,
		ChosenOfferJSON:    offJSON,
	}); err != nil {
		t.Fatalf("SaveDeal: %v", err)
	}

	// Emit via unified EmitUnilateralFaultAttestation -> must attach DLEQ, pass strict remote verification, and slash locally!
	attTok, err := buyerEng.EmitUnilateralFaultAttestation(ctx, "deal-dleq-1", reputation.FaultNonDeliveryTimeout, "seller ghosted")
	if err != nil {
		t.Fatalf("EmitUnilateralFaultAttestation: %v", err)
	}
	att, err := reputation.DecodeAttestationToken(attTok)
	if err != nil {
		t.Fatalf("DecodeAttestationToken: %v", err)
	}
	fb, _, err := reputation.DecodeUnilateralFaultToken(att.DealReceiptToken)
	if err != nil {
		t.Fatalf("DecodeUnilateralFaultToken: %v", err)
	}
	if fb.ECDHSharedPoint == "" || fb.DLEQProof == "" {
		t.Fatalf("expected Chaum-Pedersen BRC-29 DLEQ proof attached, got %+v", fb)
	}
	if _, err := SaveVerifiedAttestationWithChain(ctx, observerMem.DB(), observerMem.Chain(), "memory", att, nil); err != nil {
		t.Fatalf("observer strict SaveVerifiedAttestationWithChain rejected unified DLEQ fault: %v", err)
	}
	tEval, _, err := EvaluateTrustForNetOntology(buyerMem.DB(), TrustEvalScope{Net: "memory", SelfPub: buyerEng.salePubHex(), OntologyID: ontID}, DefaultPolicy(), nil, nil)
	if err != nil || tEval == nil || !tEval.SybilOrSlashed[sellerPub] {
		t.Fatalf("expected buyer local EigenTrust to immediately slash seller %s, eval=%+v err=%v", sellerPub, tEval, err)
	}
}

func TestBoxReceiptSPVAndPayeeProofPassesStrictRemoteVerification(t *testing.T) {
	ctx := context.Background()
	shared := chain.NewSharedMemoryChain()
	buyerMem := newSharedMemoryNode(t, ctx, shared)
	sellerMem := newSharedMemoryNode(t, ctx, shared)
	observerMem := newSharedMemoryNode(t, ctx, shared)

	buyerPub := strings.ToLower(buyerMem.Chain().IdentityPubHex())
	sellerPub := strings.ToLower(sellerMem.Chain().IdentityPubHex())
	prefixB64 := base64.StdEncoding.EncodeToString([]byte("box-pref-0000001"))
	suffixB64 := base64.StdEncoding.EncodeToString([]byte("box-suff-0000001"))

	sendRes, err := buyerMem.Chain().Send(ctx, nwallet.SendArgs{
		ToIdentityKey:    sellerPub,
		Satoshis:         150,
		DerivationPrefix: prefixB64,
		DerivationSuffix: suffixB64,
		Description:      "test box brc29 pay",
	})
	if err != nil {
		t.Fatalf("buyer Send: %v", err)
	}
	payBEEF := sendRes.BEEF
	if len(payBEEF) == 0 && sendRes.Tx != nil {
		payBEEF, _ = chain.SafeAtomicBEEF(sendRes.Tx)
	}
	execPub, _, err := sellerMem.SkillSignDigest(ctx, make([]byte, 32))
	if err != nil {
		t.Fatalf("SkillSignDigest: %v", err)
	}
	rec := sandbox.ExecutionReceipt{
		Version:        2,
		Network:        "memory",
		SkillName:      "demo-box",
		SkillVersion:   "1.0.0",
		WasmSHA256:     hex.EncodeToString(core.SHA256([]byte("wasm"))),
		ManifestSHA256: hex.EncodeToString(core.SHA256([]byte("man"))),
		InputSHA256:    hex.EncodeToString(core.SHA256([]byte("in"))),
		OutputSHA256:   hex.EncodeToString(core.SHA256([]byte("out"))),
		PaymentTxID:    sendRes.TxID,
		PaymentVout:    sendRes.OutputIndex,
		PaymentBEEFHex: hex.EncodeToString(payBEEF),
		PaidSats:       150,
		BuyerPubHex:    buyerPub,
		SellerPubHex:   sellerPub,
		Timestamp:      time.Now().Unix(),
		ExecutorPubHex: execPub,
	}
	digest, err := rec.SignableDigest()
	if err != nil {
		t.Fatalf("SignableDigest: %v", err)
	}
	_, execSig, err := sellerMem.SkillSignDigest(ctx, digest)
	if err != nil {
		t.Fatalf("SkillSignDigest real: %v", err)
	}
	rec.SignatureDERHex = hex.EncodeToString(execSig)
	pPub, pSig, err := sellerMem.Chain().SignBRC29PayeeDigest(ctx, buyerPub, prefixB64, suffixB64, digest)
	if err != nil {
		t.Fatalf("SignBRC29PayeeDigest: %v", err)
	}
	rec.PayeePubHex = pPub
	rec.PayeeSigDERHex = pSig

	tok, err := rec.EncodeToken()
	if err != nil {
		t.Fatalf("EncodeToken: %v", err)
	}
	if _, err := sandbox.VerifyExecutionReceiptForNetwork(tok, "memory"); err != nil {
		t.Fatalf("VerifyExecutionReceiptForNetwork failed after attaching PayeePubHex/PayeeSigDERHex: %v", err)
	}
	binding, err := VerifyEvidenceForReputation(ctx, tok, observerMem.Chain(), "memory", true)
	if err != nil {
		t.Fatalf("VerifyEvidenceForReputation strict Box SPV failed: %v", err)
	}
	if binding.SellerPub != sellerPub || binding.BuyerPub != buyerPub || binding.PriceSats != 150 {
		t.Fatalf("unexpected Box binding: %+v", binding)
	}

	// Tampered PayeeSigDERHex MUST fail verification.
	badRec := rec
	badRec.PayeeSigDERHex = strings.Repeat("00", 70)
	badTok, _ := badRec.EncodeToken()
	if _, err := VerifyEvidenceForReputation(ctx, badTok, observerMem.Chain(), "memory", true); err == nil {
		t.Fatal("expected tampered PayeeSigDERHex to fail Box evidence verification")
	}
}

func TestTaskOutcomeStrictSessionAttribution(t *testing.T) {
	ctx := context.Background()
	shared := chain.NewSharedMemoryChain()
	buyerMem := newSharedMemoryNode(t, ctx, shared)
	sellerMem := newSharedMemoryNode(t, ctx, shared)
	buyerEng := NewEngine(buyerMem, DefaultPolicy())
	sellerEng := NewEngine(sellerMem, DefaultPolicy())

	txid, beef := buildFundedTestPaymentBEEF(t, ctx, buyerMem.Chain(), sellerMem.Chain(), 300)
	dr := DealReceipt{
		Version:       DealReceiptVersion,
		Net:           "memory",
		DealID:        "deal-session-1",
		OfferID:       "off-session-1",
		BuyerPub:      buyerEng.salePubHex(),
		SellerPub:     sellerEng.salePubHex(),
		PriceSats:     300,
		PaymentTxID:   txid,
		PaymentBEEF:   beef,
		KeyCommitment: hex.EncodeToString(core.SHA256([]byte("k"))),
		SettledAt:     time.Now().Unix(),
	}
	if err := SignDealReceiptSeller(ctx, sellerEng.salePubHex(), sellerEng.signSaleDigest, &dr); err != nil {
		t.Fatalf("SignDealReceiptSeller: %v", err)
	}
	if err := SignDealReceiptBuyer(ctx, buyerEng.salePubHex(), buyerEng.signSaleDigest, &dr); err != nil {
		t.Fatalf("SignDealReceiptBuyer: %v", err)
	}
	drJSON, _ := json.Marshal(dr)
	if err := buyerMem.DB().SaveDeal(store.DealRecord{
		DealID:          dr.DealID,
		Role:            "buyer",
		Status:          "settled",
		CounterpartyPub: dr.SellerPub,
		PriceSats:       300,
		PaymentTxID:     txid,
		PaymentBEEF:     beef,
		DealReceiptJSON: drJSON,
	}); err != nil {
		t.Fatalf("SaveDeal: %v", err)
	}

	// 1. With NO session recall, implicit hook outcome MUST fail rather than spamming unrelated deals!
	if _, err := buyerEng.RecordTaskOutcomeAndReRate(ctx, "", 1, "unrelated bash fail"); err == nil {
		t.Fatal("expected implicit RecordTaskOutcomeAndReRate to refuse when SessionConsumedDeals is empty")
	}

	// 2. Remember a fragment with exact Source="market:<dealID>", Recall it -> SessionConsumedDeals records dealID -> outcome succeeds!
	if _, err := buyerMem.Remember(ctx, memory.RememberInput{
		Shard:  "ops",
		Text:   "Production redis maxmemory policy should be allkeys-lru.",
		Source: "market:" + dr.DealID,
	}); err != nil {
		t.Fatalf("Remember: %v", err)
	}
	if _, err := buyerMem.Recall(ctx, memory.RecallInput{
		Shard:                "ops",
		Query:                "redis maxmemory",
		AllowUnanchoredDraft: true,
	}); err != nil {
		t.Fatalf("Recall: %v", err)
	}
	row, err := buyerEng.RecordTaskOutcomeAndReRate(ctx, "", 0, "tests passed")
	if err != nil || row == nil {
		t.Fatalf("expected RecordTaskOutcomeAndReRate to succeed after recalling market:<dealID>, err=%v", err)
	}
}

func TestSellerCounterProofRefutesUnilateralFaultViaAttestationAd(t *testing.T) {
	ctx := context.Background()
	shared := chain.NewSharedMemoryChain()
	buyerMem := newSharedMemoryNode(t, ctx, shared)
	sellerMem := newSharedMemoryNode(t, ctx, shared)
	observerMem := newSharedMemoryNode(t, ctx, shared)

	buyerEng := NewEngine(buyerMem, DefaultPolicy())
	sellerEng := NewEngine(sellerMem, DefaultPolicy())
	observerEng := NewEngine(observerMem, DefaultPolicy())
	observerBroker := NewBroker(observerMem, observerEng, discovery.New(observerMem, nil, nil), BrokerConfig{})

	txid, beef := buildFundedTestPaymentBEEF(t, ctx, buyerMem.Chain(), sellerMem.Chain(), 350)
	dr := DealReceipt{
		Version:       DealReceiptVersion,
		Net:           "memory",
		DealID:        "deal-refute-1",
		OfferID:       "off-refute-1",
		BuyerPub:      buyerEng.salePubHex(),
		SellerPub:     sellerEng.salePubHex(),
		PriceSats:     350,
		PaymentTxID:   txid,
		PaymentBEEF:   beef,
		KeyCommitment: hex.EncodeToString(core.SHA256([]byte("k-refute"))),
		SettledAt:     time.Now().Unix(),
	}
	_ = SignDealReceiptSeller(ctx, sellerEng.salePubHex(), sellerEng.signSaleDigest, &dr)
	_ = SignDealReceiptBuyer(ctx, buyerEng.salePubHex(), buyerEng.signSaleDigest, &dr)
	drJSON, _ := json.Marshal(dr)
	_ = sellerMem.DB().SaveDeal(store.DealRecord{
		DealID:          dr.DealID,
		Role:            "seller",
		Status:          "settled",
		CounterpartyPub: dr.BuyerPub,
		PriceSats:       350,
		PaymentTxID:     txid,
		PaymentBEEF:     beef,
		DealReceiptJSON: drJSON,
	})

	cpTok, err := sellerEng.EmitSellerCounterProofIfHonest(ctx, dr.DealID)
	if err != nil || !strings.HasPrefix(cpTok, reputation.CounterProofTokenPrefix) {
		t.Fatalf("EmitSellerCounterProofIfHonest: tok=%q err=%v", cpTok, err)
	}
	drTok, _ := EncodeDealReceiptToken(dr)
	drDigest, _ := DealReceiptDigest(dr)
	att := reputation.Attestation{
		Version:          reputation.AttestationVersion,
		Net:              "memory",
		Seq:              1,
		EvidenceKind:     reputation.EvidenceBilateralDeal,
		Role:             reputation.RoleSellerRatesBuyer,
		IssuerPub:        dr.SellerPub,
		SubjectPub:       dr.BuyerPub,
		OntologyID:       reputation.GlobalOntologyID,
		DealID:           dr.DealID,
		DealReceiptHash:  hex.EncodeToString(drDigest),
		DealReceiptToken: drTok,
		SettledSats:      350,
		Scores:           reputation.Vector6D{AccBP: 9000, ConsBP: 9000, DispBP: 10000, PredBP: 9000, CollabBP: 9000, ProvBP: 9000},
		AdvisoryNote:     reputation.AdvisoryReputationNote,
		Timestamp:        time.Now().Unix(),
	}
	_ = reputation.SignAttestation(&att, dr.SellerPub, func(d []byte) ([]byte, error) { return sellerEng.signSaleDigest(ctx, d) })
	attTok, _ := reputation.EncodeAttestationToken(att)

	ad := bstack.AttestationAd{
		AttestHash:        att.AttestHash,
		Role:              att.Role,
		Pub:               att.IssuerPub,
		SubjectPub:        att.SubjectPub,
		Net:               "memory",
		Domains:           []string{"ops"},
		OntologyID:        reputation.GlobalOntologyID,
		DealID:            dr.DealID,
		DealReceiptHash:   att.DealReceiptHash,
		Token:             attTok,
		CompositeBP:       att.Scores.CompositeBP,
		Exp:               time.Now().Add(time.Hour).UnixMilli(),
		CounterProofToken: cpTok,
	}
	sig, err := bstack.SignArtifactWithSigner(sellerEng.signer, ad)
	if err != nil {
		t.Fatalf("SignArtifactWithSigner: %v", err)
	}
	mp, err := bstack.NewAttestationPayload(bstack.SignedAttestation{Attestation: ad, Sig: sig})
	if err != nil {
		t.Fatalf("NewAttestationPayload: %v", err)
	}
	nowMs := time.Now().UnixMilli()
	observerBroker.dispatchVerifiedAttestation(mp.Body, "memory", nowMs, nowMs+bstack.MaxLifetime.Milliseconds())

	got, err := observerMem.DB().GetUnilateralCounterProof("memory", dr.DealID)
	if err != nil || got == nil || got.ProofToken != cpTok {
		t.Fatalf("expected observer to verify and persist remote nektarcounter1.* proof, got=%+v err=%v", got, err)
	}
}

func TestPureBuyerSyncAttestationsBlocksSlashedSeller(t *testing.T) {
	ctx := context.Background()
	shared := chain.NewSharedMemoryChain()
	victimMem := newSharedMemoryNode(t, ctx, shared)
	badSellerMem := newSharedMemoryNode(t, ctx, shared)
	pureBuyerMem := newSharedMemoryNode(t, ctx, shared)

	victimEng := NewEngine(victimMem, DefaultPolicy())
	badSellerEng := NewEngine(badSellerMem, DefaultPolicy())
	badSellerPub := badSellerEng.salePubHex()

	// Victim pays bad seller and produces a signed DLEQ unilateral fault attestation.
	off := bstack.OfferAd{
		OfferID:    "off-bad-1",
		WantID:     "want-bad-1",
		Pub:        badSellerPub,
		Net:        "memory",
		Domains:    []string{"ops"},
		OntologyID: reputation.GlobalOntologyID,
		PriceSats:  500,
		Leaf:       hex.EncodeToString(core.SHA256([]byte("leaf-bad"))),
		Exp:        time.Now().Add(time.Hour).UnixMilli(),
	}
	offSig, _ := bstack.SignArtifactWithSigner(badSellerEng.signer, off)
	_ = victimMem.DB().SetKV("offer_sig:"+off.OfferID, offSig)
	offJSON, _ := json.Marshal(off)

	prefixB64 := base64.StdEncoding.EncodeToString([]byte("sync-pref-000001"))
	suffixB64 := base64.StdEncoding.EncodeToString([]byte("sync-suff-000001"))
	sendRes, err := victimMem.Chain().Send(ctx, nwallet.SendArgs{
		ToIdentityKey:    badSellerPub,
		Satoshis:         500,
		DerivationPrefix: prefixB64,
		DerivationSuffix: suffixB64,
		Description:      "victim pays bad seller",
	})
	if err != nil {
		t.Fatalf("victim Send: %v", err)
	}
	payBEEF := sendRes.BEEF
	if len(payBEEF) == 0 && sendRes.Tx != nil {
		payBEEF, _ = chain.SafeAtomicBEEF(sendRes.Tx)
	}
	_ = victimMem.DB().SaveDeal(store.DealRecord{
		DealID:             "deal-bad-1",
		Role:               "buyer",
		Status:             "paid",
		CounterpartyPub:    badSellerPub,
		PriceSats:          500,
		PaymentTxID:        sendRes.TxID,
		PaymentOutputIndex: sendRes.OutputIndex,
		PaymentBEEF:        payBEEF,
		PaymentDerivPrefix: prefixB64,
		PaymentDerivSuffix: suffixB64,
		ChosenOfferJSON:    offJSON,
	})
	attTok, err := victimEng.EmitUnilateralFaultAttestation(ctx, "deal-bad-1", reputation.FaultNonDeliveryTimeout, "scam")
	if err != nil {
		t.Fatalf("victim EmitUnilateralFaultAttestation: %v", err)
	}
	att, _ := reputation.DecodeAttestationToken(attTok)

	// Index the fault attestation inside an in-process ls_nektar HTTP Hub.
	ad := bstack.AttestationAd{
		AttestHash:      att.AttestHash,
		Role:            att.Role,
		Pub:             att.IssuerPub,
		SubjectPub:      att.SubjectPub,
		Net:             "memory",
		Domains:         []string{"ops"},
		OntologyID:      att.OntologyID,
		DealID:          att.DealID,
		DealReceiptHash: att.DealReceiptHash,
		Token:           attTok,
		CompositeBP:     att.Scores.CompositeBP,
		Exp:             time.Now().Add(time.Hour).UnixMilli(),
	}
	adSig, _ := bstack.SignArtifactWithSigner(victimEng.signer, ad)
	mp, err := bstack.NewAttestationPayload(bstack.SignedAttestation{Attestation: ad, Sig: adSig})
	if err != nil {
		t.Fatalf("NewAttestationPayload: %v", err)
	}

	hubSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			Service string             `json:"service"`
			Query   bstack.MarketQuery `json:"query"`
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		var res []bstack.MarketEvent
		if body.Query.Kind == bstack.KindAttestation && strings.EqualFold(body.Query.SubjectPub, badSellerPub) {
			res = append(res, bstack.MarketEvent{
				Topic:   bstack.LaneOf("memory", "ops"),
				Payload: mp,
			})
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"result": res})
	}))
	defer hubSrv.Close()

	// Pure buyer (0 local history, victim pinned as trusted peer) calls SyncAttestationsForSubjects!
	purePol := DefaultPolicy()
	purePol.PreferredSellers = map[string]bool{victimEng.salePubHex(): true}
	pureBuyerEng := NewEngine(pureBuyerMem, purePol)
	pureBroker := NewBroker(pureBuyerMem, pureBuyerEng, discovery.New(pureBuyerMem, nil, nil), BrokerConfig{})
	pureBroker.httpClient = hubSrv.Client()

	ingested := pureBroker.SyncAttestationsForSubjects(ctx, []string{hubSrv.URL}, []string{badSellerPub})
	if ingested != 1 {
		t.Fatalf("expected pure buyer to pull 1 attestation on demand, got %d", ingested)
	}
	tEval, _, err := EvaluateTrustForNetOntology(pureBuyerMem.DB(), TrustEvalScope{Net: "memory", SelfPub: pureBuyerEng.salePubHex(), OntologyID: reputation.GlobalOntologyID}, purePol, nil, nil)
	if err != nil || tEval == nil || !tEval.SybilOrSlashed[badSellerPub] {
		t.Fatalf("expected pure buyer to block slashed seller %s after on-demand sync, eval=%+v err=%v", badSellerPub, tEval, err)
	}
}
