package memory

import (
	"context"
	"fmt"
	"testing"

	"github.com/kryptokrates/nektar/internal/bstack"
	"github.com/kryptokrates/nektar/internal/chain"
	"github.com/kryptokrates/nektar/internal/core"
	"github.com/kryptokrates/nektar/internal/policy"
	"github.com/kryptokrates/nektar/internal/reasoning"
	"github.com/kryptokrates/nektar/internal/store"
)

func TestRetractionContradictionOnRevisionAndInstanceDAG(t *testing.T) {
	ctx := context.Background()
	db, err := store.Open(":memory:")
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	defer db.Close()
	port, err := chain.Open(ctx, chain.Config{Network: "memory", DataDir: t.TempDir()})
	if err != nil {
		t.Fatalf("chain.Open: %v", err)
	}
	svc, err := New(db, port, bstack.NewGroupRegistry(), bstack.NewMemoryObjectStore(), Config{VerifyBaseURL: "http://127.0.0.1:18420/v1/verify"})
	if err != nil {
		t.Fatalf("memory.New: %v", err)
	}

	// 1. §11 Anchored CLKA retraction preserves ComputeLeaf + rotates CLKA epoch + appends __revocations__ vertex!
	rEnc, err := svc.Remember(ctx, RememberInput{
		Shard: "sec-ops",
		Text:  "classified deployment token alpha-9",
		Level: 2,
	})
	if err != nil {
		t.Fatalf("Remember(sec-ops): %v", err)
	}
	epochBefore := svc.Lattice().CurrentEpoch("sec-ops")
	if _, err := svc.AnchorShard(ctx, "sec-ops"); err != nil {
		t.Fatalf("AnchorShard(sec-ops): %v", err)
	}
	if err := svc.Forget(ctx, "sec-ops", rEnc.Seq); err != nil {
		t.Fatalf("Forget(sec-ops): %v", err)
	}
	epochAfter := svc.Lattice().CurrentEpoch("sec-ops")
	if epochAfter <= epochBefore {
		t.Fatalf("expected CLKA epoch rotation on Forget (§11), before=%d after=%d", epochBefore, epochAfter)
	}
	afterRow, err := db.GetFragment("sec-ops", rEnc.Seq)
	if err != nil {
		t.Fatalf("GetFragment after Forget: %v", err)
	}
	if len(afterRow.Data) != 0 || len(afterRow.KeyedMeta) != 0 || len(afterRow.Ciphertext) == 0 {
		t.Fatalf("expected anchored CLKA Forget to shred Data/KeyedMeta while preserving Ciphertext for ComputeLeaf: data=%d km=%d ct=%d",
			len(afterRow.Data), len(afterRow.KeyedMeta), len(afterRow.Ciphertext))
	}
	if reason, ok := verifyFragmentLeafCommitment(afterRow); !ok {
		t.Fatalf("anchored ComputeLeaf broke after Forget: %s", reason)
	}
	repChain, err := svc.VerifyShardChain("sec-ops")
	if err != nil || !repChain.OK {
		t.Fatalf("VerifyShardChain(sec-ops) after Forget failed: %+v err=%v", repChain, err)
	}
	revs, err := db.ListFragments(RevocationsShard)
	if err != nil || len(revs) == 0 {
		t.Fatalf("expected signed retraction vertex in __revocations__, got len=%d err=%v", len(revs), err)
	}

	// 2. §15 Contradiction guard + §8/§15 VerifyReceipt ("red" at tip, "green" at historical height) + receipt:withdrawal!
	f1, err := svc.Remember(ctx, RememberInput{
		Shard:  "science",
		Text:   "boiling_point(\"sampleA\", \"100C\").",
		Class:  "fact",
		Public: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	anc1, err := svc.AnchorShard(ctx, "science")
	if err != nil {
		t.Fatal(err)
	}
	ga1, err := svc.GroundedAnswer(ctx, GroundedAnswerInput{
		Claims: []reasoning.Claim{{
			Text:        "boiling_point(\"sampleA\", \"100C\").",
			Literal:    "boiling_point(\"sampleA\", \"100C\")",
			Cites:       []reasoning.FragmentRef{{Shard: "science", Seq: f1.Seq}},
		}},
		AutoAnchor: true,
	})
	if err != nil || ga1.Ungrounded {
		t.Fatalf("GroundedAnswer f1: err=%v ga=%+v", err, ga1)
	}
	vr0, err := svc.VerifyReceipt(ctx, ga1.ReceiptToken)
	if err != nil || !vr0.OK || vr0.Verdict != "green" {
		t.Fatalf("initial VerifyReceipt: %+v err=%v", vr0, err)
	}

	// Append a contradicting vertex f2 -> GroundedAnswer citing f1 MUST be rejected, and VerifyReceipt(ga1) turns RED!
	_, err = svc.Remember(ctx, RememberInput{
		Shard:  "science",
		Text:   "boiling_point(\"sampleA\", \"92C\").",
		Class:  "fact",
		Public: true,
		Refines: []core.RefinementEdge{{
			TargetShard: "science",
			TargetSeq:   f1.Seq,
			TargetHDP:   f1.HDP,
			TargetLeaf:  f1.Leaf,
			Kind:        core.RefinementContradicts,
			Reason:      "recalibrated sensor",
		}},
	})
	if err != nil {
		t.Fatalf("Remember contradicting f2: %v", err)
	}
	if _, err := svc.AnchorShard(ctx, "science"); err != nil {
		t.Fatal(err)
	}
	gaContra, err := svc.GroundedAnswer(ctx, GroundedAnswerInput{
		Claims: []reasoning.Claim{{
			Text:     "boiling_point(\"sampleA\", \"100C\").",
			Literal: "boiling_point(\"sampleA\", \"100C\")",
			Cites:    []reasoning.FragmentRef{{Shard: "science", Seq: f1.Seq}},
		}},
	})
	if err != nil {
		t.Fatalf("GroundedAnswer on contradicted citation: %v", err)
	}
	if !gaContra.Ungrounded {
		t.Fatal("expected contradicted citation to be stripped/rejected in GroundedAnswer (§15)")
	}
	vrTip, err := svc.VerifyReceipt(ctx, ga1.ReceiptToken)
	if err != nil || vrTip.OK || vrTip.Verdict != "red" || vrTip.CitationsContradicted == 0 {
		t.Fatalf("expected current-tip VerifyReceipt on contradicted citation to be RED/OK=false, got %+v err=%v", vrTip, err)
	}
	vrHist, err := svc.VerifyReceiptAtHeight(ctx, ga1.ReceiptToken, anc1.BlockHeight)
	if err != nil || !vrHist.OK || vrHist.Verdict != "green" {
		t.Fatalf("expected VerifyReceiptAtHeight(%d) before contradiction to remain GREEN, got %+v err=%v", anc1.BlockHeight, vrHist, err)
	}
	rcptFrags, _ := db.ListFragments(ReceiptsShard)
	foundWithdrawal := false
	for _, rf := range rcptFrags {
		if rf.Class == "receipt:withdrawal" {
			foundWithdrawal = true
			break
		}
	}
	if !foundWithdrawal {
		t.Fatal("expected OnRevision to record a signed receipt:withdrawal fragment in __receipts__")
	}

	// 3. Unbounded OnRevision (> 260 chain depth) finds receipt at tail without truncating at 256!
	var prev *RememberResult
	for i := range 270 {
		in := RememberInput{
			Shard:  "deep-dag",
			Text:   fmt.Sprintf("step_fact(\"n%d\", \"ok\").", i),
			Public: true,
		}
		if prev != nil {
			in.Refines = []core.RefinementEdge{{
				TargetShard: "deep-dag",
				TargetSeq:   prev.Seq,
				TargetHDP:   prev.HDP,
				TargetLeaf:  prev.Leaf,
				Kind:        core.RefinementRefines,
			}}
		}
		cur, rErr := svc.Remember(ctx, in)
		if rErr != nil {
			t.Fatalf("deep-dag step %d: %v", i, rErr)
		}
		prev = cur
	}
	if _, err := svc.AnchorShard(ctx, "deep-dag"); err != nil {
		t.Fatal(err)
	}
	gaTail, err := svc.GroundedAnswer(ctx, GroundedAnswerInput{
		Claims: []reasoning.Claim{{
			Text:     "step_fact(\"n269\", \"ok\").",
			Literal: "step_fact(\"n269\", \"ok\")",
			Cites:    []reasoning.FragmentRef{{Shard: "deep-dag", Seq: prev.Seq}},
		}},
	})
	if err != nil || gaTail.Ungrounded {
		t.Fatalf("GroundedAnswer tail: err=%v ga=%+v", err, gaTail)
	}
	impactedDeep, err := svc.OnRevision(ctx, "deep-dag", 1)
	if err != nil || len(impactedDeep) != 1 || impactedDeep[0] != gaTail.ReceiptHash {
		t.Fatalf("expected unbounded OnRevision(>256) to find tail receipt %s, got %v err=%v", gaTail.ReceiptHash, impactedDeep, err)
	}

	// 4. Appendix E PremiseRefs level floor + opt-in NEKTAR_ACCESS_LOG=1 __access__ logging + §17 InstanceDAG!
	highPremise, err := svc.Remember(ctx, RememberInput{Shard: "intel", Text: "tier4_premise(\"x\", \"y\").", Level: 4})
	if err != nil {
		t.Fatal(err)
	}
	derivedOut, err := svc.Remember(ctx, RememberInput{
		Shard:       "intel",
		Text:        "derived_conclusion(\"x\", \"z\").",
		Level:       1, // must be auto-floored to 4
		PremiseRefs: []reasoning.FragmentRef{{Shard: "intel", Seq: highPremise.Seq}},
	})
	if err != nil {
		t.Fatal(err)
	}
	derivedRow, _ := db.GetFragment("intel", derivedOut.Seq)
	if derivedRow.Level != 4 {
		t.Fatalf("expected PremiseRefs floor to elevate derived fragment to Level 4, got %d", derivedRow.Level)
	}
	if _, err := svc.Remember(ctx, RememberInput{
		Shard:       "intel",
		Text:        "unauthorized_derivation(\"x\", \"w\").",
		Level:       1,
		Principal:   &policy.Principal{Type: "Agent", ID: "low-agent", Level: 2},
		PremiseRefs: []reasoning.FragmentRef{{Shard: "intel", Seq: highPremise.Seq}},
	}); err == nil {
		t.Fatal("expected low-clearance agent write citing Level-4 premise to fail closed")
	}
	if _, err := svc.AnchorShard(ctx, "intel"); err != nil {
		t.Fatal(err)
	}

	t.Setenv("NEKTAR_ACCESS_LOG", "1")
	if _, err := svc.Recall(ctx, RecallInput{Shard: "intel"}); err != nil {
		t.Fatalf("Recall(intel): %v", err)
	}
	accessLogs, err := db.ListFragments(AccessLogShard)
	if err != nil || len(accessLogs) == 0 {
		t.Fatalf("expected opt-in NEKTAR_ACCESS_LOG=1 to append __access__ audit records, got len=%d err=%v", len(accessLogs), err)
	}

	idag, err := svc.InstanceDAG(ctx, "intel", []string{"derived_conclusion"})
	if err != nil {
		t.Fatalf("InstanceDAG: %v", err)
	}
	if len(idag.Vertices) != 1 || idag.Vertices[0].Seq != derivedOut.Seq {
		t.Fatalf("expected InstanceDAG predicate filter to select 1 vertex, got %+v", idag.Vertices)
	}
	if err := VerifyInstanceDAG(idag); err != nil {
		t.Fatalf("VerifyInstanceDAG failed: %v", err)
	}
	// Tamper vertex leaf deterministically (never a no-op if leaf already starts with "00") -> VerifyInstanceDAG MUST reject!
	origLeaf := idag.Vertices[0].Leaf
	flipped := "0"
	if len(origLeaf) > 0 && origLeaf[0] == '0' {
		flipped = "1"
	}
	idag.Vertices[0].Leaf = flipped + origLeaf[1:]
	if err := VerifyInstanceDAG(idag); err == nil {
		t.Fatal("expected VerifyInstanceDAG to reject tampered vertex leaf")
	}
}
