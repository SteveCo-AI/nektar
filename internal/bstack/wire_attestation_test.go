package bstack

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"strings"
	"testing"
	"time"

	ec "github.com/bsv-blockchain/go-sdk/primitives/ec"
	"github.com/bsv-blockchain/go-sdk/overlay/lookup"
	"github.com/bsv-blockchain/go-sdk/script"
	"github.com/bsv-blockchain/go-sdk/transaction"
	"github.com/lightwebinc/bcommon/module"

	"github.com/kryptokrates/nektar/internal/reputation"
)

func buildSignedTestAttestation(t *testing.T, issuerKey *ec.PrivateKey, issuerPub, subjectPub, ontHex, dealID, receiptHash string, seq uint32, compScore int64, now time.Time) (AttestationAd, MarketPayload) {
	t.Helper()
	att := reputation.Attestation{
		Version:         reputation.AttestationVersion,
		Net:             "memory",
		Seq:             seq,
		EvidenceKind:    reputation.EvidenceBilateralDeal,
		Role:            reputation.RoleBuyerRatesSeller,
		IssuerPub:       issuerPub,
		SubjectPub:      subjectPub,
		OntologyID:      ontHex,
		DealID:          dealID,
		DealReceiptHash: receiptHash,
		SettledSats:     250,
		Scores: reputation.Vector6D{
			AccBP:    compScore,
			ConsBP:   compScore,
			DispBP:   compScore,
			PredBP:   compScore,
			CollabBP: compScore,
			ProvBP:   compScore,
		},
		AdvisoryNote: reputation.AdvisoryReputationNote,
		Timestamp:    now.Unix(),
	}
	if err := reputation.SignAttestation(&att, issuerPub, func(d []byte) ([]byte, error) {
		sig, sErr := issuerKey.Sign(d)
		if sErr != nil {
			return nil, sErr
		}
		return sig.Serialize(), nil
	}); err != nil {
		t.Fatalf("SignAttestation: %v", err)
	}
	tok, err := reputation.EncodeAttestationToken(att)
	if err != nil {
		t.Fatalf("EncodeAttestationToken: %v", err)
	}
	ad := AttestationAd{
		AttestHash:      att.AttestHash,
		Role:            att.Role,
		Pub:             issuerPub,
		SubjectPub:      subjectPub,
		Net:             "memory",
		Domains:         []string{"ops"},
		OntologyID:      ontHex,
		DealID:          dealID,
		DealReceiptHash: receiptHash,
		Token:           tok,
		CompositeBP:     att.Scores.CompositeBP,
		Exp:             now.Add(24 * time.Hour).UnixMilli(),
	}
	sig, err := SignArtifact(issuerKey, ad)
	if err != nil {
		t.Fatalf("SignArtifact: %v", err)
	}
	payload, err := NewAttestationPayload(SignedAttestation{Attestation: ad, Sig: sig})
	if err != nil {
		t.Fatalf("NewAttestationPayload: %v", err)
	}
	return ad, payload
}

func TestKindAttestationWireAndLookup(t *testing.T) {
	issuerKey, _ := ec.NewPrivateKey()
	subjectKey, _ := ec.NewPrivateKey()
	issuerPub := strings.ToLower(hex.EncodeToString(issuerKey.PubKey().Compressed()))
	subjectPub := strings.ToLower(hex.EncodeToString(subjectKey.PubKey().Compressed()))

	h2 := sha256.Sum256([]byte("deal-receipt-1"))
	ont := sha256.Sum256([]byte("ont-ops"))
	ontHex := hex.EncodeToString(ont[:])
	now := time.Now()

	ad, payload := buildSignedTestAttestation(t, issuerKey, issuerPub, subjectPub, ontHex, "deal-42", hex.EncodeToString(h2[:]), 1, 9100, now)

	// 1. Canonical CBOR nkt1 kind=4 round-trip.
	enc, err := EncodePayload(payload)
	if err != nil {
		t.Fatalf("EncodePayload: %v", err)
	}
	dec, err := DecodePayload(enc)
	if err != nil {
		t.Fatalf("DecodePayload: %v", err)
	}
	if dec.Kind != KindAttestation {
		t.Fatalf("expected kind %q, got %q", KindAttestation, dec.Kind)
	}

	// 2. ValidateMarketPayload accepts valid signed inner nektarrep2.* attestation on ops lane.
	topic := LaneOf("memory", "ops")
	if err := ValidateMarketPayload(dec, "memory", topic, now); err != nil {
		t.Fatalf("ValidateMarketPayload valid: %v", err)
	}

	// 2b. Reject garbage/forged inner token or outer/inner metadata mismatch at Hub admission!
	forgedAd := ad
	forgedAd.Token = "nektarrep2.AQIDBAUGBwgJCgsMDQ4PEBESExQ"
	forgedSig, _ := SignArtifact(issuerKey, forgedAd)
	forgedPayload, _ := NewAttestationPayload(SignedAttestation{Attestation: forgedAd, Sig: forgedSig})
	if err := ValidateMarketPayload(forgedPayload, "memory", topic, now); err == nil {
		t.Fatal("expected forged inner nektarrep2 token to be rejected at Hub admission")
	}

	mismatchAd := ad
	mismatchAd.CompositeBP = 1000 // disagrees with signed inner 9100
	mismatchSig, _ := SignArtifact(issuerKey, mismatchAd)
	mismatchPayload, _ := NewAttestationPayload(SignedAttestation{Attestation: mismatchAd, Sig: mismatchSig})
	if err := ValidateMarketPayload(mismatchPayload, "memory", topic, now); err == nil {
		t.Fatal("expected outer/inner CompositeBP mismatch to be rejected at Hub admission")
	}

	// 3. Reject self-rating attestation.
	selfAd := ad
	selfAd.SubjectPub = issuerPub
	selfSig, _ := SignArtifact(issuerKey, selfAd)
	selfPayload, _ := NewAttestationPayload(SignedAttestation{Attestation: selfAd, Sig: selfSig})
	if err := ValidateMarketPayload(selfPayload, "memory", topic, now); err == nil {
		t.Fatal("expected self-rating attestation to be rejected")
	}

	// 4. ls_nektar indexes bySubjectPub O(1), filters by OntologyID, and deduplicates (Pub, DealID, Role) by monotonic Seq!
	ls := NewMarketLookupService(nil, nil)
	attTx, _, err := BuildMarketCarrierTx(context.Background(), issuerKey, payload, nil, 0)
	if err != nil {
		t.Fatalf("BuildMarketCarrierTx: %v", err)
	}
	_ = script.OpFALSE
	if err := ls.OutputAdmittedByTopic(context.Background(), &module.OutputAdmittedByTopic{
		Topic:         topic,
		Outpoint:      transaction.Outpoint{Txid: *attTx.TxID(), Index: 0},
		LockingScript: attTx.Outputs[0].LockingScript,
	}); err != nil {
		t.Fatalf("OutputAdmittedByTopic: %v", err)
	}
	// Admit a Seq=2 revision for the exact same (issuer, deal-42, buyer_rates_seller) -> replaces Seq=1!
	_, payloadSeq2 := buildSignedTestAttestation(t, issuerKey, issuerPub, subjectPub, ontHex, "deal-42", hex.EncodeToString(h2[:]), 2, 4200, now.Add(time.Second))
	attTx2, _, err := BuildMarketCarrierTx(context.Background(), issuerKey, payloadSeq2, nil, 0)
	if err != nil {
		t.Fatalf("BuildMarketCarrierTx seq2: %v", err)
	}
	if err := ls.OutputAdmittedByTopic(context.Background(), &module.OutputAdmittedByTopic{
		Topic:         topic,
		Outpoint:      transaction.Outpoint{Txid: *attTx2.TxID(), Index: 0},
		LockingScript: attTx2.Outputs[0].LockingScript,
	}); err != nil {
		t.Fatalf("OutputAdmittedByTopic seq2: %v", err)
	}

	qRaw, _ := json.Marshal(MarketQuery{
		Kind:       KindAttestation,
		SubjectPub: subjectPub,
		OntologyID: ontHex,
	})
	ans, err := ls.Lookup(context.Background(), &lookup.LookupQuestion{Service: LookupService, Query: qRaw})
	if err != nil {
		t.Fatalf("Lookup: %v", err)
	}
	evs, _ := ans.Result.([]MarketEvent)
	if len(evs) != 1 || evs[0].Payload.Kind != KindAttestation {
		t.Fatalf("expected 1 deduplicated KindAttestation event from lookup, got %d", len(evs))
	}
	sat2, err := DecodeAttestationPayload(evs[0].Payload.Body)
	if err != nil || sat2.Attestation.CompositeBP != 4200 {
		t.Fatalf("expected Seq=2 attestation (CompositeBP=4200) to supersede Seq=1, got %+v err=%v", sat2.Attestation, err)
	}
}
