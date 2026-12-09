package memory

import (
	"context"
	"strings"
	"testing"

	"github.com/kryptokrates/nektar/internal/core"
	"github.com/kryptokrates/nektar/internal/reasoning"
)

func TestRememberMultiClaimMPESelectiveDisclosure(t *testing.T) {
	ctx := context.Background()
	svc := newTestMemoryForChain(t)

	// Private CLKA-encrypted multi-claim episode (default Public: false).
	rem, err := svc.Remember(ctx, RememberInput{
		Shard:      "vertrag",
		Text:       "Kunde #42 nutzt Tarif Enterprise mit 99.95% SLA. Technischer Kontakt ist Max Mustermann. Unter 99.95% gilt 15% Gutschrift.",
		AutoAnchor: true,
	})
	if err != nil {
		t.Fatalf("Remember: %v", err)
	}
	if rem.AORGKind != core.AORGEpisode {
		t.Fatalf("AORGKind = %q, want %q", rem.AORGKind, core.AORGEpisode)
	}
	if len(rem.Claims) != 3 {
		t.Fatalf("expected 3 atomic claims, got %d: %+v", len(rem.Claims), rem.Claims)
	}

	// Verify zero plaintext at rest in SQLite fragment_claims for encrypted CLKA fragment.
	dbClaims, err := svc.DB().ListFragmentClaims("vertrag", rem.Seq)
	if err != nil || len(dbClaims) != 3 {
		t.Fatalf("ListFragmentClaims: err=%v len=%d", err, len(dbClaims))
	}
	for _, row := range dbClaims {
		if row.Text != "" || row.Literal != "" {
			t.Fatalf("CLKA encrypted claim leaked plaintext in SQLite: %+v", row)
		}
	}

	// Selectively prove ONLY claim index 2 (\text{Proof}_{M_i}) without revealing claims 0 or 1.
	fp, err := svc.ProveFragmentClaims(ctx, "vertrag", rem.Seq, []int{2})
	if err != nil {
		t.Fatalf("ProveFragmentClaims: %v", err)
	}
	if err := core.VerifySelectiveDisclosure(fp.FieldsRoot, fp.Proof); err != nil {
		t.Fatalf("VerifySelectiveDisclosure: %v", err)
	}
	if len(fp.DisclosedClaims) != 1 || fp.DisclosedClaims[0].Claim.Index != 2 {
		t.Fatalf("expected 1 disclosed claim opening at index 2, got %+v", fp.DisclosedClaims)
	}
	if fp.DisclosedClaims[0].BlindingTokenHex == "" {
		t.Fatal("expected non-empty PRF BlindingTokenHex for private CLKA claim opening")
	}
	if err := core.VerifyDisclosedClaimField(fp.Proof.Fields[0], fp.DisclosedClaims[0].Claim, fp.DisclosedClaims[0].BlindingTokenHex); err != nil {
		t.Fatalf("VerifyDisclosedClaimField: %v", err)
	}
}

func TestGroundedAnswerPersistDerivedAndClaimGranularViewSound(t *testing.T) {
	ctx := context.Background()
	svc := newTestMemoryForChain(t)

	// 1. Store two episodes across two Memories; vertrag#1 has Level=2 and Tainted=true with 2 claims.
	epVertrag, err := svc.Remember(ctx, RememberInput{
		Shard:      "vertrag",
		Text:       "Kunde #42 nutzt Tarif Enterprise mit 99.95% SLA. Technischer Kontakt ist Max Mustermann.",
		Level:      2,
		Tainted:    true,
		AutoAnchor: true,
	})
	if err != nil {
		t.Fatalf("Remember vertrag: %v", err)
	}
	epPolicy, err := svc.Remember(ctx, RememberInput{
		Shard:      "policy",
		Text:       "Unter 99.95% SLA gilt 15% Gutschrift.",
		AutoAnchor: true,
	})
	if err != nil {
		t.Fatalf("Remember policy: %v", err)
	}

	// 2. Honesty Rule: ungrounded answer MUST NOT write a derived vertex!
	ungroundedRes, err := svc.GroundedAnswer(ctx, GroundedAnswerInput{
		Claims: []reasoning.Claim{{
			Text:  "Kunde #42 bekommt 99% Rabatt.",
			Cites: []reasoning.FragmentRef{{Shard: "vertrag", Seq: epVertrag.Seq, Claim: reasoning.ClaimAt(0)}},
		}},
		PersistDerived: true,
		DerivedMemory:  "entscheidung",
	})
	if err != nil {
		t.Fatalf("GroundedAnswer ungrounded: %v", err)
	}
	if !ungroundedRes.Ungrounded || ungroundedRes.DerivedVertex != nil {
		t.Fatalf("expected ungrounded answer with nil DerivedVertex, got %+v", ungroundedRes)
	}
	if cnt, _ := svc.DB().CountShardFragments("entscheidung"); cnt != 0 {
		t.Fatalf("Honesty Rule violated: expected 0 fragments in entscheidung, got %d", cnt)
	}

	// 3. Verified GroundedAnswer citing vertrag#1#0 and policy#1#0 persists a 'derived' AORG vertex!
	ga, err := svc.GroundedAnswer(ctx, GroundedAnswerInput{
		Claims: []reasoning.Claim{{
			Text: "Kunde #42 nutzt Tarif Enterprise mit 99.95% SLA und es gilt 15% Gutschrift.",
			Cites: []reasoning.FragmentRef{
				{Shard: "vertrag", Seq: epVertrag.Seq, Claim: reasoning.ClaimAt(0)},
				{Shard: "policy", Seq: epPolicy.Seq, Claim: reasoning.ClaimAt(0)},
			},
			Quotes: []reasoning.QuoteCite{
				{Quote: "Kunde #42 nutzt Tarif Enterprise mit 99.95% SLA", Shard: "vertrag", Seq: epVertrag.Seq, Claim: reasoning.ClaimAt(0)},
				{Quote: "Unter 99.95% SLA gilt 15% Gutschrift", Shard: "policy", Seq: epPolicy.Seq, Claim: reasoning.ClaimAt(0)},
			},
		}},
		AutoAnchor:     true,
		PersistDerived: true,
		DerivedMemory:  "entscheidung",
	})
	if err != nil {
		t.Fatalf("GroundedAnswer: %v", err)
	}
	if ga.Ungrounded || ga.DerivedVertex == nil {
		t.Fatalf("expected persisted DerivedVertex, got %+v", ga)
	}
	der := ga.DerivedVertex
	if der.AORGKind != core.AORGDerived {
		t.Fatalf("DerivedVertex.AORGKind = %q, want %q", der.AORGKind, core.AORGDerived)
	}
	// Verify Level floor (>= 2) and Tainted inheritance from vertrag#1!
	derRec, err := svc.DB().GetFragment("entscheidung", der.Seq)
	if err != nil {
		t.Fatalf("GetFragment derived: %v", err)
	}
	if derRec.Level < 2 || !derRec.Tainted {
		t.Fatalf("expected inherited Level>=2 and Tainted=true on derived vertex, got Level=%d Tainted=%v", derRec.Level, derRec.Tainted)
	}

	// Cross-shard Lineage from vertrag#1 discovers entscheidung#1 in Descendants!
	lin, err := svc.Lineage(ctx, "vertrag", epVertrag.Seq)
	if err != nil {
		t.Fatalf("Lineage: %v", err)
	}
	if len(lin.Descendants) != 1 || lin.Descendants[0].Shard != "entscheidung" || lin.Descendants[0].AORGKind != core.AORGDerived {
		t.Fatalf("expected cross-shard derived descendant entscheidung#1, got %+v", lin.Descendants)
	}

	// Mint a downstream receipt citing the derived vertex entscheidung#1#0.
	gaDownstream, err := svc.GroundedAnswer(ctx, GroundedAnswerInput{
		Claims: []reasoning.Claim{{
			Text:  "Kunde #42 nutzt Tarif Enterprise mit 99.95% SLA und es gilt 15% Gutschrift.",
			Cites: []reasoning.FragmentRef{{Shard: "entscheidung", Seq: der.Seq, Claim: reasoning.ClaimAt(0)}},
		}},
		AutoAnchor: true,
	})
	if err != nil || gaDownstream.Ungrounded {
		t.Fatalf("downstream GroundedAnswer: err=%v res=%+v", err, gaDownstream)
	}

	// 4. Case A: Supersede ONLY claim 1 (technical contact) of vertrag#1!
	if _, err := svc.Remember(ctx, RememberInput{
		Shard:       "vertrag",
		Text:        "Technischer Kontakt ist ab sofort Anna Schmidt.",
		Supersedes:  epVertrag.Seq,
		TargetClaim: core.IntPtr(1),
		AutoAnchor:  true,
	}); err != nil {
		t.Fatalf("Remember claim-1 update: %v", err)
	}

	// vertrag#1 stays in Recall with claim 0 active and claim 1 inactive!
	recVertrag, err := svc.Recall(ctx, RecallInput{Memory: "vertrag"})
	if err != nil {
		t.Fatalf("Recall vertrag: %v", err)
	}
	foundEp1 := false
	for _, rf := range recVertrag {
		if rf.Seq == epVertrag.Seq {
			foundEp1 = true
			if len(rf.Claims) != 2 || !rf.Claims[0].Active || rf.Claims[1].Active {
				t.Fatalf("expected claim 0 active and claim 1 superseded, got %+v", rf.Claims)
			}
		}
	}
	if !foundEp1 {
		t.Fatal("expected vertrag#1 to remain visible when only claim 1 was superseded")
	}

	// Derived vertex entscheidung#1 (which depended on vertrag#1#0, NOT #1!) and its downstream receipt MUST remain valid!
	vrAfterContactChange, err := svc.VerifyReceipt(ctx, gaDownstream.ReceiptToken)
	if err != nil || !vrAfterContactChange.OK {
		t.Fatalf("expected downstream receipt to stay valid after unrelated sibling claim update, got err=%v vr=%+v", err, vrAfterContactChange)
	}

	// Quoting old contact "Max Mustermann" from vertrag#1 MUST fail closed even without specifying claim index!
	staleQuoteGA, err := svc.GroundedAnswer(ctx, GroundedAnswerInput{
		Claims: []reasoning.Claim{{
			Text:  "Technischer Kontakt ist Max Mustermann.",
			Cites: []reasoning.FragmentRef{{Shard: "vertrag", Seq: epVertrag.Seq}},
		}},
	})
	if err != nil {
		t.Fatalf("staleQuoteGA: %v", err)
	}
	if !staleQuoteGA.Ungrounded {
		t.Fatal("expected superseded sub-claim text to be rejected during grounding")
	}

	// 5. Case B: Contradict claim 0 (SLA) of vertrag#1 -> entscheidung#1 & gaDownstream MUST transitively invalidate!
	if _, err := svc.Remember(ctx, RememberInput{
		Shard: "vertrag",
		Text:  "Vertrag #42 wurde auf Standard-SLA 99.0% herabgestuft.",
		Refines: []core.RefinementEdge{{
			TargetShard: "vertrag",
			TargetSeq:   epVertrag.Seq,
			TargetClaim: core.IntPtr(0),
			Kind:        core.RefinementContradicts,
			Reason:      "sla_downgraded",
		}},
		AutoAnchor: true,
	}); err != nil {
		t.Fatalf("Remember claim-0 contradiction: %v", err)
	}

	// entscheidung#1 leaves CurrentView (Recall returns 0 active items in entscheidung).
	recEnt, err := svc.Recall(ctx, RecallInput{Memory: "entscheidung"})
	if err != nil {
		t.Fatalf("Recall entscheidung: %v", err)
	}
	if len(recEnt) != 0 {
		t.Fatalf("ViewSound violated: expected invalidated derived vertex hidden from Recall, got %+v", recEnt)
	}

	// Downstream receipt citing entscheidung#1#0 turns RED!
	vrAfterSLAContra, err := svc.VerifyReceipt(ctx, gaDownstream.ReceiptToken)
	if err != nil {
		t.Fatalf("VerifyReceipt after contradiction: %v", err)
	}
	if vrAfterSLAContra.OK || vrAfterSLAContra.Verdict != "red" {
		t.Fatalf("expected downstream receipt invalidated (red), got %+v", vrAfterSLAContra)
	}
}

func TestAuditBundlePremiseAncestorsAndClaimProofsOffline(t *testing.T) {
	ctx := context.Background()
	svc := newTestMemoryForChain(t)

	// Private CLKA episode -> Derived AORG vertex -> Receipt citing derived#1#0 -> ExportAuditBundle.
	ep, err := svc.Remember(ctx, RememberInput{
		Shard:      "geheim-vertrag",
		Text:       "Geheimer Enterprise-Rahmenvertrag erlaubt 15% SLA-Gutschrift. Interner Code: XZ-99.",
		Public:     false, // private CLKA
		AutoAnchor: true,
	})
	if err != nil {
		t.Fatalf("Remember private episode: %v", err)
	}

	ga1, err := svc.GroundedAnswer(ctx, GroundedAnswerInput{
		Claims: []reasoning.Claim{{
			Text:  "Geheimer Enterprise-Rahmenvertrag erlaubt 15% SLA-Gutschrift.",
			Cites: []reasoning.FragmentRef{{Shard: "geheim-vertrag", Seq: ep.Seq, Claim: reasoning.ClaimAt(0)}},
		}},
		AutoAnchor:     true,
		PersistDerived: true,
		DerivedMemory:  "audit-entscheidung",
	})
	if err != nil || ga1.DerivedVertex == nil {
		t.Fatalf("GroundedAnswer 1: err=%v res=%+v", err, ga1)
	}

	ga2, err := svc.GroundedAnswer(ctx, GroundedAnswerInput{
		Claims: []reasoning.Claim{{
			Text:  "Geheimer Enterprise-Rahmenvertrag erlaubt 15% SLA-Gutschrift.",
			Cites: []reasoning.FragmentRef{{Shard: "audit-entscheidung", Seq: ga1.DerivedVertex.Seq, Claim: reasoning.ClaimAt(0)}},
		}},
		AutoAnchor: true,
	})
	if err != nil || ga2.Ungrounded {
		t.Fatalf("GroundedAnswer 2: err=%v res=%+v", err, ga2)
	}

	bundle, err := svc.ExportAuditBundleWithOpts(ctx, ga2.ReceiptToken, ExportAuditOptions{AutoAnchorLaw: true})
	if err != nil {
		t.Fatalf("ExportAuditBundleWithOpts: %v", err)
	}
	ancEv, hasAnc := bundle.PremiseAncestors["geheim-vertrag#1"]
	if !hasAnc {
		t.Fatalf("expected PremiseAncestors[\"geheim-vertrag#1\"], got keys: %+v", bundle.PremiseAncestors)
	}
	// Privacy check: private CLKA upstream ancestor MUST NOT leak plaintext Data in PremiseAncestors!
	if !ancEv.RedactedPlaintext || len(ancEv.Data) != 0 || strings.Contains(string(ancEv.Provenance), "XZ-99") {
		t.Fatalf("private ancestor leaked plaintext in AuditBundle: len(Data)=%d redacted=%v", len(ancEv.Data), ancEv.RedactedPlaintext)
	}

	// Standalone SQLite-free offline verification succeeds!
	ver, err := VerifyAuditBundle(ctx, bundle, AuditVerifyOptions{OfflineStructural: true})
	if err != nil {
		t.Fatalf("VerifyAuditBundle: %v", err)
	}
	if !ver.OK || ver.PremiseAncestorsVerified != 1 || ver.ClaimProofsVerified != 1 {
		t.Fatalf("unexpected VerifyAuditBundle result: %+v", ver)
	}

	// Tamper test: alter 1 character of ancestor HDP and recompute BundleHash -> MUST fail closed!
	tampered := *bundle
	tamperedAncs := make(map[string]AuditFragmentEvidence, len(bundle.PremiseAncestors))
	for k, v := range bundle.PremiseAncestors {
		tamperedAncs[k] = v
	}
	badAnc := tamperedAncs["geheim-vertrag#1"]
	if strings.HasPrefix(badAnc.HDP, "0") {
		badAnc.HDP = "1" + badAnc.HDP[1:]
	} else {
		badAnc.HDP = "0" + badAnc.HDP[1:]
	}
	tamperedAncs["geheim-vertrag#1"] = badAnc
	tampered.PremiseAncestors = tamperedAncs
	tampered.BundleHash, _ = computeAuditBundleHash(tampered)

	badVer, err := VerifyAuditBundle(ctx, &tampered, AuditVerifyOptions{OfflineStructural: true})
	if err != nil {
		t.Fatalf("VerifyAuditBundle tampered: %v", err)
	}
	if badVer.OK {
		t.Fatal("expected tampered PremiseAncestor HDP to fail VerifyAuditBundle")
	}
}

func TestCoreSubsystemWiringCapsuleRecallAndInstanceDAG(t *testing.T) {
	ctx := context.Background()
	seller := newTestMemoryForChain(t)

	// 1. Seller creates a public multi-claim episode and supersedes ONLY claim 1.
	ep, err := seller.Remember(ctx, RememberInput{
		Shard:      "seller-sla",
		Text:       "Tarif Platinum garantiert 99.99% Uptime. Alter Kontakt ist Karl Heinz.",
		Public:     true,
		AutoAnchor: true,
	})
	if err != nil {
		t.Fatalf("Remember seller episode: %v", err)
	}
	if _, err := seller.Remember(ctx, RememberInput{
		Shard:       "seller-sla",
		Text:        "Neuer Kontakt ist Clara Schulz.",
		Public:      true,
		Supersedes:  ep.Seq,
		TargetClaim: core.IntPtr(1),
		AutoAnchor:  true,
	}); err != nil {
		t.Fatalf("Remember seller claim-1 supersede: %v", err)
	}

	// Verify Recall active-text projection hides superseded claim 1 from Text & keyword search unless IncludeSuperseded=true.
	activeHits, err := seller.Recall(ctx, RecallInput{Memory: "seller-sla"})
	if err != nil || len(activeHits) != 2 {
		t.Fatalf("Recall active: err=%v hits=%+v", err, activeHits)
	}
	if strings.Contains(activeHits[0].Text, "Karl Heinz") || !strings.Contains(activeHits[0].Text, "99.99% Uptime") {
		t.Fatalf("expected Recall Text projected strictly to active claims, got %q", activeHits[0].Text)
	}
	staleSearch, err := seller.Recall(ctx, RecallInput{Memory: "seller-sla", Query: "Karl Heinz"})
	if err != nil || len(staleSearch) != 0 {
		t.Fatalf("expected 0 hits when searching superseded sub-claim, got %+v (err=%v)", staleSearch, err)
	}

	// Verify QuoteCite.Claim preserves selective ClaimProof in ExportAuditBundle (no duplicate whole-fragment ref!).
	gaQuote, err := seller.GroundedAnswer(ctx, GroundedAnswerInput{
		Claims: []reasoning.Claim{{
			Text:  "Tarif Platinum garantiert 99.99% Uptime.",
			Cites: []reasoning.FragmentRef{{Shard: "seller-sla", Seq: ep.Seq, Claim: reasoning.ClaimAt(0)}},
			Quotes: []reasoning.QuoteCite{{
				Quote: "Tarif Platinum garantiert 99.99% Uptime",
				Shard: "seller-sla",
				Seq:   ep.Seq,
				Claim: reasoning.ClaimAt(0),
			}},
		}},
		AutoAnchor: true,
	})
	if err != nil || gaQuote.Ungrounded {
		t.Fatalf("GroundedAnswer with QuoteCite.Claim: err=%v res=%+v", err, gaQuote)
	}
	if len(gaQuote.Receipt.FragmentRefs) != 1 || !gaQuote.Receipt.FragmentRefs[0].Claim.HasIndex() {
		t.Fatalf("expected single claim-scoped FragmentRef in receipt, got %+v", gaQuote.Receipt.FragmentRefs)
	}
	quoteBundle, err := seller.ExportAuditBundleWithOpts(ctx, gaQuote.ReceiptToken, ExportAuditOptions{})
	if err != nil {
		t.Fatalf("ExportAuditBundle quote: %v", err)
	}
	if quoteBundle.Citations["seller-sla#1"].ClaimProof == nil {
		t.Fatal("expected selective MPE ClaimProof on seller-sla#1 even when QuoteCite is present")
	}

	// 2. Export .nkt Capsule from seller-sla and import into a pre-populated buyer Memory (shifting sequence numbers 1,2 -> 2,3!).
	var capBuf strings.Builder
	_, err = seller.ExportCapsuleStream(ctx, &capBuf, "seller-sla", "main", "", nil)
	if err != nil {
		t.Fatalf("ExportCapsuleStream: %v", err)
	}
	buyer := newTestMemoryForChain(t)
	if _, err := buyer.Remember(ctx, RememberInput{
		Shard:      "buyer-sla",
		Text:       "Lokaler Vorab-Eintrag im Buyer-Memory.",
		Public:     true,
		AutoAnchor: true,
	}); err != nil {
		t.Fatalf("Remember buyer seed: %v", err)
	}
	impRes, err := buyer.ImportCapsule(ctx, []byte(capBuf.String()), "", "buyer-sla", "main", true)
	if err != nil || impRes.ImportedFrags < 2 {
		t.Fatalf("ImportCapsule: err=%v res=%+v", err, impRes)
	}

	// Imported fragments MUST have fragment_claims indexed AND intra-capsule claim-1 supersession rebound to shifted seq!
	importedClaims, err := buyer.DB().ListFragmentClaims("buyer-sla", impRes.ImportedSeqs[0])
	if err != nil || len(importedClaims) != 2 {
		t.Fatalf("expected 2 indexed claims on imported capsule fragment, got len=%d err=%v", len(importedClaims), err)
	}
	buyerRecalled, err := buyer.Recall(ctx, RecallInput{Memory: "buyer-sla", AllowUnanchoredDraft: true})
	if err != nil {
		t.Fatalf("buyer Recall: %v", err)
	}
	foundImportedEp := false
	for _, rf := range buyerRecalled {
		if rf.Seq == impRes.ImportedSeqs[0] {
			foundImportedEp = true
			if strings.Contains(rf.Text, "Karl Heinz") || len(rf.Claims) != 2 || !rf.Claims[0].Active || rf.Claims[1].Active {
				t.Fatalf("expected imported capsule fragment to rebind intra-capsule claim-1 supersession, got Text=%q Claims=%+v", rf.Text, rf.Claims)
			}
		}
	}
	if !foundImportedEp {
		t.Fatalf("imported episode seq=%d missing from buyer Recall: %+v", impRes.ImportedSeqs[0], buyerRecalled)
	}

	// 3. InstanceDAG exposes AORGKind and claim-scoped edge metadata.
	p1, err := seller.Remember(ctx, RememberInput{
		Shard:      "dag-atoms",
		Text:       "premise_fact(\"a\", \"1\").\npremise_fact(\"b\", \"2\").",
		Public:     true,
		AutoAnchor: true,
	})
	if err != nil {
		t.Fatalf("Remember dag-atoms p1: %v", err)
	}
	_, err = seller.Remember(ctx, RememberInput{
		Shard: "dag-atoms",
		Claims: []ClaimSpec{{
			Text: "derived_fact(\"a\", \"ok\").",
			Premises: []core.RefinementEdge{{
				TargetShard: "dag-atoms",
				TargetSeq:   p1.Seq,
				TargetClaim: core.IntPtr(0),
				Kind:        core.RefinementDerivedFrom,
			}},
		}},
		Public:     true,
		AutoAnchor: true,
	})
	if err != nil {
		t.Fatalf("Remember dag-atoms p2: %v", err)
	}
	idag, err := seller.InstanceDAG(ctx, "dag-atoms", []string{"derived_fact"})
	if err != nil {
		t.Fatalf("InstanceDAG: %v", err)
	}
	if len(idag.Vertices) != 2 || idag.Vertices[1].AORGKind != core.AORGDerived {
		t.Fatalf("expected 2 InstanceDAG vertices with derived AORGKind, got %+v", idag.Vertices)
	}
	if len(idag.Edges) != 1 || idag.Edges[0].TargetClaim == nil || *idag.Edges[0].TargetClaim != 0 {
		t.Fatalf("expected claim-scoped LineageGraphEdge in InstanceDAG, got %+v", idag.Edges)
	}
}
