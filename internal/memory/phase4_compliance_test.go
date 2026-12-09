package memory

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/kryptokrates/nektar/internal/core"
	"github.com/kryptokrates/nektar/internal/policy"
	"github.com/kryptokrates/nektar/internal/reasoning"
)

func TestPhase4UnifiedCedarPolicyDAGAndDeonticProhibition(t *testing.T) {
	ctx := context.Background()
	svc, _ := newTestMemoryService(t)

	if svc.PolicyRef() == nil || svc.PolicyDAGRef() == nil {
		t.Fatalf("expected initial PolicyRef and PolicyDAGRef, got ref=%v dagRef=%v", svc.PolicyRef(), svc.PolicyDAGRef())
	}
	initJoint := svc.CombinedPolicyCommitmentHash()
	if len(initJoint) != 64 || strings.EqualFold(initJoint, svc.PolicyCommit().Hash) {
		t.Fatalf("expected 64-hex joint Cedar+PolicyDAG hash distinct from Cedar-only hash, got %q", initJoint)
	}

	// 1. Conflict(pi) rejects zero-permit lockout Cedar policy and !forbid-bypassing PolicyDAG rule.
	if _, err := svc.SetPolicy("lockout", `forbid (principal, action, resource);`); err == nil {
		t.Fatal("expected SetPolicy to reject total-lockout Cedar policy with zero permit rules")
	}
	badDAGRules := append([]string{
		`permit(P, "sell", R) :- requested_action(P, "sell", R), level_ok(P, R).`, // missing !forbid(P, "sell", R)
	}, policy.DefaultPolicyDAGRules...)
	if _, err := svc.SetPolicyDAG(badDAGRules); err == nil {
		t.Fatal("expected SetPolicyDAG to reject permit rule bypassing !forbid guard")
	}

	// 2. Valid SetPolicy records PolicyEdgeCommitment refinement lineage in __policies__.
	prevRef := svc.PolicyRef()
	prevHash := svc.PolicyCommit().Hash
	refinedCedar := policy.DefaultPolicySet + "\nforbid (principal == Agent::\"quarantined\", action, resource);\n"
	pc2, err := svc.SetPolicy("refined-v2", refinedCedar)
	if err != nil {
		t.Fatalf("SetPolicy(refined-v2): %v", err)
	}
	polFrag, err := svc.DB().GetFragment(PoliciesShard, svc.PolicyRef().Seq)
	if err != nil {
		t.Fatalf("GetFragment(__policies__): %v", err)
	}
	var polRec struct {
		PrevSeq         int64                       `json:"prevSeq"`
		PrevHash        string                      `json:"prevHash"`
		InheritanceEdge policy.PolicyEdgeCommitment `json:"inheritanceEdge"`
	}
	if err := json.Unmarshal(polFrag.Data, &polRec); err != nil {
		t.Fatalf("unmarshal policy audit record: %v", err)
	}
	if polRec.PrevSeq != prevRef.Seq || !strings.EqualFold(polRec.PrevHash, prevHash) || !strings.EqualFold(polRec.InheritanceEdge.ChildHash, pc2.Hash) || len(polRec.InheritanceEdge.EdgeHash) != 64 {
		t.Fatalf("expected signed PolicyEdgeCommitment lineage, got %+v", polRec)
	}

	// 3. Deontic prohibition committed into __ontology__ blocks AuthorizeAction & AuthorizeSell even when Cedar+PolicyDAG permit!
	contractor := policy.Principal{Type: "ExternalVendor", ID: "vendor:acme", Level: 50}
	res := policy.Resource{Type: "Fragment", ID: "sales#1", Level: 10, Shard: "sales", Class: "fact", Distilled: true}
	decBefore, err := svc.AuthorizeSell(contractor, res, false)
	if err != nil || !decBefore.Allow {
		t.Fatalf("expected AuthorizeSell to allow distilled fragment before deontic prohibition, got dec=%+v err=%v", decBefore, err)
	}
	if _, err := svc.CommitOntologyAxioms(ctx, []reasoning.OntologyAxiom{
		{ID: "no-vendor-sell", Kind: reasoning.AxiomDeonticProhibition, Subject: "ExternalVendor", Object: "sell"},
	}, false); err != nil {
		t.Fatalf("CommitOntologyAxioms(prohibition): %v", err)
	}
	decAfter, err := svc.AuthorizeSell(contractor, res, false)
	if err != nil || decAfter.Allow {
		t.Fatalf("expected AuthorizeSell to deny ExternalVendor under deontic prohibition, got dec=%+v err=%v", decAfter, err)
	}
	if len(decAfter.Reasons) == 0 || !strings.Contains(decAfter.Reasons[0], "deontic-ontology-prohibition") {
		t.Fatalf("expected deontic-ontology-prohibition reason, got %+v", decAfter.Reasons)
	}
}

func TestPhase4OWL2RLAxiomsTBoxWitnessModalIsolationAndOfflineNegation(t *testing.T) {
	ctx := context.Background()
	svc, _ := newTestMemoryService(t)

	// 1. Synthetic TBox witness check rejects unsatisfiable class hierarchy even with empty ABox!
	_, err := svc.CommitOntologyAxioms(ctx, []reasoning.OntologyAxiom{
		{Kind: reasoning.AxiomDisjointWith, Subject: "InternalOnly", Object: "PublicExport"},
		{Kind: reasoning.AxiomSubClassOf, Subject: "ParadoxDoc", Object: "InternalOnly"},
		{Kind: reasoning.AxiomSubClassOf, Subject: "ParadoxDoc", Object: "PublicExport"},
	}, false)
	if err == nil || !strings.Contains(err.Error(), "unsatisfiable_class") {
		t.Fatalf("expected CommitOntologyAxioms to reject unsatisfiable TBox class ParadoxDoc, got err=%v", err)
	}

	// 2. W3C OWL 2 RL sameAs + propertyChain + symmetricProperty + stratified negation.
	_, err = svc.CommitOntologyAxioms(ctx, []reasoning.OntologyAxiom{
		{ID: "chain-uncle", Kind: reasoning.AxiomPropertyChain, Subject: "hasParent,hasSibling", Object: "hasUncleOrAunt"},
		{ID: "sym-sibling", Kind: reasoning.AxiomSymmetricProperty, Subject: "hasSibling"},
		{ID: "same-bob", Kind: reasoning.AxiomSameAs, Subject: "person:robert", Object: "person:bob"},
		{ID: "neg-clear", Kind: reasoning.AxiomMangleRule, RuleText: `active_uncle(X, U) :- triple(X, "hasUncleOrAunt", U), !suspended(U).`},
	}, true)
	if err != nil {
		t.Fatalf("CommitOntologyAxioms(OWL 2 RL): %v", err)
	}

	// 3. Non-assertoric counterfactual triple must NOT emit unconditional triple/rdf_type!
	hypoAtoms, err := (reasoning.Triple{
		Subject:   "person:bob",
		Predicate: "rdf:type",
		Object:    "SuspendedActor",
		Modality:  &core.Modality{Kind: "hypothetical", Qualifier: "counterfactual"},
	}).ToMangleAtoms()
	if err != nil {
		t.Fatalf("ToMangleAtoms(hypothetical): %v", err)
	}
	for _, a := range hypoAtoms {
		if strings.HasPrefix(a, "rdf_type(") || strings.HasPrefix(a, "triple(") {
			t.Fatalf("counterfactual modality leaked unconditional ground assertion: %s", a)
		}
	}

	// 4. Remember ABox facts: Alice -> hasParent -> Carol; Robert (= Bob) -> hasSibling -> Carol (symmetric => Carol hasSibling Bob).
	f1, err := svc.Remember(ctx, RememberInput{
		Shard: "family",
		Triples: []reasoning.Triple{
			{Subject: "person:alice", Predicate: "hasParent", Object: "person:carol"},
			{Subject: "person:robert", Predicate: "hasSibling", Object: "person:carol"},
		},
		AutoAnchor: true,
	})
	if err != nil {
		t.Fatalf("Remember(family): %v", err)
	}

	ga, err := svc.GroundedAnswer(ctx, GroundedAnswerInput{
		RequireSettledSPV: true,
		AutoAnchor:        true,
		Claims: []reasoning.Claim{{
			Text:    "Bob is an active uncle/aunt of Alice",
			Literal: `active_uncle("person:alice", "person:bob")`,
			Cites:   []reasoning.FragmentRef{{Shard: "family", Seq: f1.Seq}},
		}},
	})
	if err != nil || ga.Ungrounded || ga.Receipt == nil {
		t.Fatalf("GroundedAnswer(OWL 2 RL + negation) failed: err=%v res=%+v", err, ga)
	}

	// 5. Export standalone AuditBundle -> carries SPV-complete NegationSnapshots and verifies GREEN offline!
	bundle, err := svc.ExportAuditBundleWithOpts(ctx, ga.ReceiptToken, ExportAuditOptions{AutoAnchorLaw: true})
	if err != nil {
		t.Fatalf("ExportAuditBundleWithOpts: %v", err)
	}
	if len(bundle.NegationSnapshots["family"]) != 1 {
		t.Fatalf("expected 1 SPV-complete NegationSnapshot batch for shard family, got %d", len(bundle.NegationSnapshots["family"]))
	}
	ver, err := VerifyAuditBundle(ctx, bundle, AuditVerifyOptions{Tracker: svc.Chain().ChainTracker()})
	if err != nil || !ver.OK || ver.Verdict != "green" {
		t.Fatalf("VerifyAuditBundle(valid negation snapshot) failed: ver=%+v err=%v", ver, err)
	}

	// 6. Adversarial: stripping NegationSnapshots from a negation-bearing receipt MUST fail closed offline!
	stripped := *bundle
	stripped.NegationSnapshots = nil
	stripped.BundleHash, _ = computeAuditBundleHash(stripped)
	verStripped, err := VerifyAuditBundle(ctx, &stripped, AuditVerifyOptions{Tracker: svc.Chain().ChainTracker()})
	if err != nil || verStripped.OK || verStripped.Verdict != "red" {
		t.Fatalf("expected stripped NegationSnapshots to fail closed offline, got ver=%+v err=%v", verStripped, err)
	}

	// 7. Remember counter-fact `suspended("person:bob")` in batch 1 -> online VerifyReceipt & new AuditBundle detect falsified negation!
	if _, err := svc.Remember(ctx, RememberInput{
		Shard:      "family",
		Text:       `suspended("person:bob").`,
		AutoAnchor: true,
	}); err != nil {
		t.Fatalf("Remember(suspended): %v", err)
	}
	onlineVer, err := svc.VerifyReceipt(ctx, ga.ReceiptToken)
	if err != nil || onlineVer.OK || onlineVer.Verdict != "red" {
		t.Fatalf("expected online VerifyReceipt to detect falsified !suspended(\"person:bob\"), got %+v err=%v", onlineVer, err)
	}
	bundleAfter, err := svc.ExportAuditBundleWithOpts(ctx, ga.ReceiptToken, ExportAuditOptions{AutoAnchorLaw: true})
	if err != nil {
		t.Fatalf("ExportAuditBundleWithOpts(after counter-fact): %v", err)
	}
	verAfter, err := VerifyAuditBundle(ctx, bundleAfter, AuditVerifyOptions{Tracker: svc.Chain().ChainTracker()})
	if err != nil || verAfter.OK || verAfter.Verdict != "red" {
		t.Fatalf("expected offline VerifyAuditBundle to detect falsified negation in batch 1, got %+v err=%v", verAfter, err)
	}
}
