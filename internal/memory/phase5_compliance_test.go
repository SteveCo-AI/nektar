package memory

import (
	"bytes"
	"context"
	"encoding/hex"
	"testing"

	ec "github.com/bsv-blockchain/go-sdk/primitives/ec"

	"github.com/kryptokrates/nektar/internal/core"
	"github.com/kryptokrates/nektar/internal/policy"
	"github.com/kryptokrates/nektar/internal/reasoning"
)

func TestPhase5NonDestructiveRetractAndInvertibleDeltaPatch(t *testing.T) {
	ctx := context.Background()
	svc, _ := newTestMemoryService(t)

	// 1. Remember + anchor v1 at height H1, issue green receipt.
	v1Text := "Server cluster eu-central-1 runs firmware v4.2.0."
	f1, err := svc.Remember(ctx, RememberInput{
		Shard:      "infra",
		Path:       "nodes/eu-central.md",
		Text:       v1Text,
		Public:     true,
		Modality:   &core.Modality{Kind: "epistemic", Qualifier: "verified-inventory"},
		AutoAnchor: true,
	})
	if err != nil {
		t.Fatalf("Remember(f1): %v", err)
	}
	anc0, err := svc.DB().GetAnchor("infra", 0)
	if err != nil || anc0.BlockHeight <= 0 {
		t.Fatalf("GetAnchor(0): anc=%+v err=%v", anc0, err)
	}
	h1 := anc0.BlockHeight

	ga, err := svc.GroundedAnswer(ctx, GroundedAnswerInput{
		AutoAnchor: true,
		Claims: []reasoning.Claim{{
			Text:  v1Text,
			Cites: []reasoning.FragmentRef{{Shard: "infra", Seq: f1.Seq}},
		}},
	})
	if err != nil || ga.Ungrounded {
		t.Fatalf("GroundedAnswer(f1): err=%v ga=%+v", err, ga)
	}
	vr0, err := svc.VerifyReceipt(ctx, ga.ReceiptToken)
	if err != nil || !vr0.OK || vr0.Verdict != "green" {
		t.Fatalf("expected green receipt at H1, got %+v err=%v", vr0, err)
	}

	// 2. Non-destructive Retract -> tip Recall omits f1 & tip VerifyReceipt is RED, while historical VerifyReceiptAtHeight(H1) stays GREEN!
	if err := svc.Retract(ctx, "infra", f1.Seq, "decommissioned"); err != nil {
		t.Fatalf("Retract(f1): %v", err)
	}
	if _, err := svc.AnchorShard(ctx, "infra"); err != nil {
		t.Fatalf("AnchorShard(after retract): %v", err)
	}
	recalledTip, err := svc.Recall(ctx, RecallInput{Shard: "infra", Query: "firmware"})
	if err != nil || len(recalledTip) != 0 {
		t.Fatalf("expected retracted fragment omitted from tip Recall, got len=%d err=%v", len(recalledTip), err)
	}
	vrTip, err := svc.VerifyReceipt(ctx, ga.ReceiptToken)
	if err != nil || vrTip.OK || vrTip.Verdict != "red" {
		t.Fatalf("expected tip VerifyReceipt RED after Retract, got %+v err=%v", vrTip, err)
	}
	vrHist, err := svc.VerifyReceiptAtHeight(ctx, ga.ReceiptToken, h1)
	if err != nil || !vrHist.OK || vrHist.Verdict != "green" {
		t.Fatalf("expected historical VerifyReceiptAtHeight(%d) GREEN after non-destructive Retract, got %+v err=%v", h1, vrHist, err)
	}

	// 3. Invertible DeltaPatch via EditFragment preserves Modality & Refines and reconstructs prior bytes losslessly!
	base, err := svc.Remember(ctx, RememberInput{
		Shard:    "notes",
		Path:     "spec.md",
		Text:     "Line 1: alpha\nLine 2: beta\nLine 3: gamma\n",
		Modality: &core.Modality{Kind: "epistemic", Qualifier: "reviewed"},
	})
	if err != nil {
		t.Fatalf("Remember(base): %v", err)
	}
	v2Text := "Line 1: alpha\nLine 2: beta-updated\nLine 3: gamma\nLine 4: delta\n"
	edited, patch, err := svc.EditFragment(ctx, EditFragmentInput{
		Shard:   "notes",
		Seq:     base.Seq,
		NewText: v2Text,
	})
	if err != nil {
		t.Fatalf("EditFragment: %v", err)
	}
	if edited.DeltaPatchHash == "" || patch == nil || edited.DeltaPatchHash != patch.PatchHash {
		t.Fatalf("expected persisted DeltaPatchHash, got res=%+v patch=%+v", edited, patch)
	}
	reconstructed, err := svc.ReconstructPriorFromDelta([]byte(v2Text), edited.DeltaPatchHash)
	if err != nil || !bytes.Equal(reconstructed, []byte("Line 1: alpha\nLine 2: beta\nLine 3: gamma\n")) {
		t.Fatalf("ReconstructPriorFromDelta mismatch: got=%q err=%v", string(reconstructed), err)
	}
	edRow, err := svc.DB().GetFragment("notes", edited.Seq)
	if err != nil {
		t.Fatalf("GetFragment(edited): %v", err)
	}
	edProv, err := core.ParseProvenance(edRow.Provenance)
	if err != nil || edProv.Modality == nil || edProv.Modality.Qualifier != "reviewed" {
		t.Fatalf("expected EditFragment to inherit Modality, got %+v err=%v", edProv.Modality, err)
	}
}

func TestPhase5MuSig2QuorumBoundedLineageSignedInstanceDAGAndStrictGrounding(t *testing.T) {
	ctx := context.Background()
	svc, _ := newTestMemoryService(t)

	// 1. Cross-quote splice hallucination ("Alice owes $500 to Carol" from "Alice paid $500 to Bob" + "Carol owes $10") MUST be rejected!
	q1, err := svc.Remember(ctx, RememberInput{Shard: "ledger", Text: "Alice paid $500 to Bob.", Public: true, AutoAnchor: true})
	if err != nil {
		t.Fatal(err)
	}
	q2, err := svc.Remember(ctx, RememberInput{Shard: "ledger", Text: "Carol owes $10.", Public: true, AutoAnchor: true})
	if err != nil {
		t.Fatal(err)
	}
	spliceGA, err := svc.GroundedAnswer(ctx, GroundedAnswerInput{
		Claims: []reasoning.Claim{{
			Text: "Alice owes $500 to Carol",
			Cites: []reasoning.FragmentRef{
				{Shard: "ledger", Seq: q1.Seq},
				{Shard: "ledger", Seq: q2.Seq},
			},
			Quotes: []reasoning.QuoteCite{
				{Shard: "ledger", Seq: q1.Seq, Quote: "Alice paid $500 to Bob"},
				{Shard: "ledger", Seq: q2.Seq, Quote: "Carol owes $10"},
			},
		}},
	})
	if err != nil || !spliceGA.Ungrounded || spliceGA.ReceiptToken != "" {
		t.Fatalf("expected cross-quote splice hallucination to be rejected ungrounded, got %+v err=%v", spliceGA, err)
	}

	// 2. Approximate quote-synthesis is capped at AMBER (never GREEN) and rejected in StrictFormalGrounding mode!
	synthGA, err := svc.GroundedAnswer(ctx, GroundedAnswerInput{
		AutoAnchor: true,
		Claims: []reasoning.Claim{{
			Text:   "Alice paid $500 in the recent transfer.",
			Cites:  []reasoning.FragmentRef{{Shard: "ledger", Seq: q1.Seq}},
			Quotes: []reasoning.QuoteCite{{Shard: "ledger", Seq: q1.Seq, Quote: "Alice paid $500 to Bob"}},
		}},
	})
	if err != nil || synthGA.Ungrounded || synthGA.Receipt == nil {
		t.Fatalf("expected non-strict synthesis to emit receipt, got %+v err=%v", synthGA, err)
	}
	if synthGA.Receipt.GroundingTier != "quote-synthesis" {
		t.Fatalf("expected GroundingTier=quote-synthesis, got %q", synthGA.Receipt.GroundingTier)
	}
	vrSynth, err := svc.VerifyReceipt(ctx, synthGA.ReceiptToken)
	if err != nil || !vrSynth.OK || vrSynth.Verdict != "amber" {
		t.Fatalf("expected quote-synthesis receipt to be capped at AMBER (§18), got %+v err=%v", vrSynth, err)
	}
	strictReject, err := svc.GroundedAnswer(ctx, GroundedAnswerInput{
		StrictFormalGrounding: true,
		Claims: []reasoning.Claim{{
			Text:   "Alice paid $500 in the recent transfer.",
			Cites:  []reasoning.FragmentRef{{Shard: "ledger", Seq: q1.Seq}},
			Quotes: []reasoning.QuoteCite{{Shard: "ledger", Seq: q1.Seq, Quote: "Alice paid $500 to Bob"}},
		}},
	})
	if err != nil || !strictReject.Ungrounded {
		t.Fatalf("expected StrictFormalGrounding to reject non-verbatim synthesis, got %+v err=%v", strictReject, err)
	}

	// 3. 3-of-3 BIP-327/BIP-340 MuSig2 Schnorr QuorumAttestation on strict verbatim Receipt + offline AuditBundle!
	k1, _ := ec.NewPrivateKey()
	k2, _ := ec.NewPrivateKey()
	k3, _ := ec.NewPrivateKey()
	musigGA, err := svc.GroundedAnswer(ctx, GroundedAnswerInput{
		StrictFormalGrounding: true,
		AutoAnchor:            true,
		QuorumSign: func(signDigest []byte) (*core.QuorumAttestation, error) {
			return core.SignMuSig2Quorum([]*ec.PrivateKey{k1, k2, k3}, signDigest)
		},
		Claims: []reasoning.Claim{{
			Text:  "Alice paid $500 to Bob.",
			Cites: []reasoning.FragmentRef{{Shard: "ledger", Seq: q1.Seq}},
		}},
	})
	if err != nil || musigGA.Ungrounded || musigGA.Receipt == nil || musigGA.Receipt.Quorum == nil {
		t.Fatalf("GroundedAnswer(MuSig2 quorum) failed: err=%v ga=%+v", err, musigGA)
	}
	vrMuSig, err := svc.VerifyReceipt(ctx, musigGA.ReceiptToken)
	if err != nil || !vrMuSig.OK || vrMuSig.Verdict != "green" {
		t.Fatalf("expected GREEN verdict on verbatim MuSig2 receipt, got %+v err=%v", vrMuSig, err)
	}
	bundle, err := svc.ExportAuditBundleWithOpts(ctx, musigGA.ReceiptToken, ExportAuditOptions{AutoAnchorLaw: true})
	if err != nil {
		t.Fatalf("ExportAuditBundleWithOpts(MuSig2): %v", err)
	}
	abVer, err := VerifyAuditBundle(ctx, bundle, AuditVerifyOptions{Tracker: svc.Chain().Tracker()})
	if err != nil || !abVer.OK || abVer.Verdict != "green" {
		t.Fatalf("VerifyAuditBundle(MuSig2) failed: %+v err=%v", abVer, err)
	}
	// Tampering 1 byte of MuSig2 Schnorr signature MUST fail VerifyReceiptSignature closed!
	tamperedRcp := *musigGA.Receipt
	qCopy := *tamperedRcp.Quorum
	sigBytes, _ := hex.DecodeString(qCopy.AggSignature)
	sigBytes[10] ^= 0x01
	qCopy.AggSignature = hex.EncodeToString(sigBytes)
	tamperedRcp.Quorum = &qCopy
	if err := reasoning.VerifyReceiptSignature(tamperedRcp); err == nil {
		t.Fatal("expected VerifyReceiptSignature to reject tampered MuSig2 AggSignature")
	}

	// 4. 2-of-3 Threshold ECDSA QuorumAttestation + <2 rejection.
	pubs := []string{
		hex.EncodeToString(k1.PubKey().Compressed()),
		hex.EncodeToString(k2.PubKey().Compressed()),
		hex.EncodeToString(k3.PubKey().Compressed()),
	}
	digest32 := core.DSHA256([]byte("threshold-test"))
	threshAtt, err := core.BuildThresholdQuorumAttestation(pubs, 2, digest32, map[string]func([]byte) ([]byte, error){
		pubs[0]: func(d []byte) ([]byte, error) { s, e := k1.Sign(d); return s.Serialize(), e },
		pubs[2]: func(d []byte) ([]byte, error) { s, e := k3.Sign(d); return s.Serialize(), e },
	})
	if err != nil || threshAtt == nil {
		t.Fatalf("BuildThresholdQuorumAttestation(2-of-3): %v", err)
	}
	if _, err := core.BuildThresholdQuorumAttestation(pubs, 2, digest32, map[string]func([]byte) ([]byte, error){
		pubs[0]: func(d []byte) ([]byte, error) { s, e := k1.Sign(d); return s.Serialize(), e },
	}); err == nil {
		t.Fatal("expected 1-of-3 signatures to fail 2-of-3 threshold quorum")
	}

	// 5. Depth-bounded Lineage G_i^k and upward-closed signed InstanceDAGAuthorized (§17)!
	n1, _ := svc.Remember(ctx, RememberInput{Shard: "dagtest", Text: `step("1").`, Public: true})
	n2, _ := svc.Remember(ctx, RememberInput{
		Shard:   "dagtest",
		Text:    `step("2").`,
		Public:  true,
		Refines: []core.RefinementEdge{{TargetShard: "dagtest", TargetSeq: n1.Seq, Kind: core.RefinementDerivedFrom}},
	})
	n3, _ := svc.Remember(ctx, RememberInput{
		Shard:   "dagtest",
		Text:    `step("3").`,
		Public:  true,
		Refines: []core.RefinementEdge{{TargetShard: "dagtest", TargetSeq: n2.Seq, Kind: core.RefinementDerivedFrom}},
	})
	// Add a classified premise in secret-shard (Level 50) and a cross-shard derived vertex in dagtest:
	secPrem, _ := svc.Remember(ctx, RememberInput{Shard: "secret-prem", Text: `classified("x").`, Level: 50, AutoAnchor: true})
	// Note: enforcePremiseLevelFloor elevates nSecretDerived to Level 50 automatically; also test signed InstanceDAG!
	_, _ = svc.Remember(ctx, RememberInput{
		Shard:      "dagtest",
		Text:       `step("secret_derived").`,
		Refines:    []core.RefinementEdge{{TargetShard: "secret-prem", TargetSeq: secPrem.Seq, Kind: core.RefinementDerivedFrom}},
		AutoAnchor: true,
	})

	lin1, err := svc.LineageAuthorizedWithDepth(ctx, "dagtest", n3.Seq, 1, ownerPrincipal())
	if err != nil || len(lin1.Ancestors) != 1 || lin1.Ancestors[0].Seq != n2.Seq {
		t.Fatalf("expected depth=1 lineage to return only immediate parent n2, got %+v err=%v", lin1, err)
	}
	idag, err := svc.InstanceDAGAuthorized(ctx, "dagtest", []string{"step"}, policy.Principal{Type: "Agent", ID: "public-reader", Level: 0})
	if err != nil {
		t.Fatalf("InstanceDAGAuthorized: %v", err)
	}
	if len(idag.Vertices) != 3 {
		t.Fatalf("expected exactly 3 public vertices (secret-derived excluded), got %d", len(idag.Vertices))
	}
	if err := VerifyInstanceDAGSigned(idag); err != nil {
		t.Fatalf("VerifyInstanceDAGSigned failed: %v", err)
	}
	tamperedIDAG := *idag
	tamperedIDAG.ContextTag = "forged"
	if err := VerifyInstanceDAGSigned(&tamperedIDAG); err == nil {
		t.Fatal("expected VerifyInstanceDAGSigned to reject tampered InstanceDAGBundle")
	}
}
