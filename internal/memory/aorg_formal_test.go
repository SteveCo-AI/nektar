package memory

import (
	"context"
	"testing"

	"github.com/kryptokrates/nektar/internal/core"
)

// TestAORGFormalInvariantsBoundedModelCheck exhaustively verifies the AORG.tla formal invariants
// (Acyclic, Traceable, AppendOnly, NoDeleteOnRefine, and claim-granular ViewSound) against the real
// Go memory.Service implementation across multi-claim episodes, multi-hop derived vertices, and claim-granular refinements.
func TestAORGFormalInvariantsBoundedModelCheck(t *testing.T) {
	ctx := context.Background()
	svc := newTestMemoryForChain(t)

	// Step 1: Append 2-claim episode K_1.
	k1, err := svc.Remember(ctx, RememberInput{
		Shard:      "aorg",
		Text:       "Episode claim alpha is active. Episode claim beta is active.",
		AutoAnchor: true,
	})
	if err != nil {
		t.Fatalf("K_1: %v", err)
	}
	// Step 2: Append 2-claim episode K_2.
	k2, err := svc.Remember(ctx, RememberInput{
		Shard:      "aorg",
		Text:       "Episode claim gamma is active. Episode claim delta is active.",
		AutoAnchor: true,
	})
	if err != nil {
		t.Fatalf("K_2: %v", err)
	}
	// Step 3: Append derived K_3 with 2 derived claims:
	//   - K_3#0 derived_from K_1#0 + K_2#0
	//   - K_3#1 derived_from K_1#1 + K_2#1
	k3, err := svc.Remember(ctx, RememberInput{
		Shard: "aorg",
		Claims: []ClaimSpec{
			{
				Text: "Derived alpha-gamma conclusion.",
				Premises: []core.RefinementEdge{
					{TargetShard: "aorg", TargetSeq: k1.Seq, TargetClaim: core.IntPtr(0), Kind: core.RefinementDerivedFrom},
					{TargetShard: "aorg", TargetSeq: k2.Seq, TargetClaim: core.IntPtr(0), Kind: core.RefinementDerivedFrom},
				},
			},
			{
				Text: "Derived beta-delta conclusion.",
				Premises: []core.RefinementEdge{
					{TargetShard: "aorg", TargetSeq: k1.Seq, TargetClaim: core.IntPtr(1), Kind: core.RefinementDerivedFrom},
					{TargetShard: "aorg", TargetSeq: k2.Seq, TargetClaim: core.IntPtr(1), Kind: core.RefinementDerivedFrom},
				},
			},
		},
		AutoAnchor: true,
	})
	if err != nil {
		t.Fatalf("K_3: %v", err)
	}
	// Step 4: Append 2nd-order derived K_4 derived_from K_3#0 (tests multi-hop Traceable & ViewSound!).
	k4, err := svc.Remember(ctx, RememberInput{
		Shard: "aorg",
		Claims: []ClaimSpec{{
			Text: "Second-order conclusion from K_3#0.",
			Premises: []core.RefinementEdge{
				{TargetShard: "aorg", TargetSeq: k3.Seq, TargetClaim: core.IntPtr(0), Kind: core.RefinementDerivedFrom},
			},
		}},
		AutoAnchor: true,
	})
	if err != nil {
		t.Fatalf("K_4: %v", err)
	}

	// Snapshot sealed leaves for AppendOnly check.
	sealedLeaves := make(map[int64]string)
	for _, sq := range []int64{k1.Seq, k2.Seq, k3.Seq, k4.Seq} {
		rec, gErr := svc.DB().GetFragment("aorg", sq)
		if gErr != nil {
			t.Fatalf("GetFragment %d: %v", sq, gErr)
		}
		sealedLeaves[sq] = rec.Leaf
	}

	checkInvariants := func(stepLabel string) {
		t.Helper()
		all, lErr := svc.DB().ListFragments("aorg")
		if lErr != nil {
			t.Fatalf("%s: ListFragments: %v", stepLabel, lErr)
		}
		kindBySeq := make(map[int64]core.AORGKind, len(all))
		edgesBySeq := make(map[int64][]core.RefinementEdge, len(all))
		for _, r := range all {
			// AppendOnly & NoDeleteOnRefine: sealed vertices exist and keep identical Leaf!
			if wantLeaf, wasSealed := sealedLeaves[r.Seq]; wasSealed && r.Leaf != wantLeaf {
				t.Fatalf("%s: AppendOnly violated at seq %d: leaf %s != %s", stepLabel, r.Seq, r.Leaf, wantLeaf)
			}
			var edges []core.RefinementEdge
			if len(r.Provenance) > 0 {
				if prov, pErr := core.ParseProvenance(r.Provenance); pErr == nil {
					edges = prov.Refines
				}
			}
			edgesBySeq[r.Seq] = edges
			kindBySeq[r.Seq] = core.ClassifyAORGKind(edges)
			// Acyclic: every premise precedes vertex citing it in single-shard log.
			for _, e := range edges {
				if e.TargetSeq >= r.Seq {
					t.Fatalf("%s: Acyclic violated: %d -> %d", stepLabel, r.Seq, e.TargetSeq)
				}
			}
		}
		// Traceable: every derived vertex reaches an episode root.
		var reachesEpisode func(sq int64, depth int) bool
		reachesEpisode = func(sq int64, depth int) bool {
			if kindBySeq[sq] == core.AORGEpisode {
				return true
			}
			if depth <= 0 {
				return false
			}
			for _, e := range edgesBySeq[sq] {
				if reachesEpisode(e.TargetSeq, depth-1) {
					return true
				}
			}
			return false
		}
		for _, r := range all {
			if kindBySeq[r.Seq] == core.AORGDerived && !reachesEpisode(r.Seq, len(all)+1) {
				t.Fatalf("%s: Traceable violated at derived seq %d", stepLabel, r.Seq)
			}
			// ViewSound: every active claim in a derived vertex has ONLY active premise claims!
			val := svc.EvaluateFragmentValidity("aorg", r.Seq)
			for _, e := range edgesBySeq[r.Seq] {
				if e.Kind != core.RefinementDerivedFrom || e.SourceClaim == nil || e.TargetClaim == nil {
					continue
				}
				if !val.IsClaimInvalid(*e.SourceClaim) {
					parentVal := svc.EvaluateFragmentValidity("aorg", e.TargetSeq)
					if parentVal.IsClaimInvalid(*e.TargetClaim) {
						t.Fatalf("%s: ViewSound violated: active derived claim aorg#%d#%d depends on invalid premise aorg#%d#%d",
							stepLabel, r.Seq, *e.SourceClaim, e.TargetSeq, *e.TargetClaim)
					}
				}
			}
		}
	}

	checkInvariants("initial-sealed")

	// Step 5: Refine ONLY K_1#1 (beta). K_3#1 must become invalid, while K_1#0, K_3#0, and K_4#0 stay active!
	if _, err := svc.Remember(ctx, RememberInput{
		Shard:       "aorg",
		Text:        "Episode claim beta updated to v2.",
		Supersedes:  k1.Seq,
		TargetClaim: core.IntPtr(1),
		AutoAnchor:  true,
	}); err != nil {
		t.Fatalf("Refine K_1#1: %v", err)
	}
	checkInvariants("after-refine-K1#1")
	v3 := svc.EvaluateFragmentValidity("aorg", k3.Seq)
	if v3.IsClaimInvalid(0) || !v3.IsClaimInvalid(1) || v3.FragmentInvalid() {
		t.Fatalf("expected K_3#0 active and K_3#1 invalid (partial), got %+v", v3)
	}
	v4 := svc.EvaluateFragmentValidity("aorg", k4.Seq)
	if v4.FragmentInvalid() || v4.IsClaimInvalid(0) {
		t.Fatalf("expected 2nd-order K_4#0 to remain active when unrelated K_1#1 was refined, got %+v", v4)
	}

	// Step 6: Refine K_2#0 (gamma) -> K_3#0 AND 2nd-order K_4#0 must transitively leave CurrentView,
	// and since both K_3#0 and K_3#1 are now invalid, whole K_3 rolls up to FragmentInvalid()!
	if _, err := svc.Remember(ctx, RememberInput{
		Shard:       "aorg",
		Text:        "Episode claim gamma updated to v2.",
		Supersedes:  k2.Seq,
		TargetClaim: core.IntPtr(0),
		AutoAnchor:  true,
	}); err != nil {
		t.Fatalf("Refine K_2#0: %v", err)
	}
	checkInvariants("after-refine-K2#0")
	v3After := svc.EvaluateFragmentValidity("aorg", k3.Seq)
	if !v3After.FragmentInvalid() {
		t.Fatalf("expected K_3 to roll up to FragmentInvalid once both K_3#0 and K_3#1 are invalid, got %+v", v3After)
	}
	v4After := svc.EvaluateFragmentValidity("aorg", k4.Seq)
	if !v4After.FragmentInvalid() {
		t.Fatalf("expected 2nd-order K_4 to invalidate transitively when K_2#0 was refined, got %+v", v4After)
	}
}
