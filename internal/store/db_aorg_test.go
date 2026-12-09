package store

import (
	"strings"
	"testing"

	"github.com/kryptokrates/nektar/internal/core"
)

func TestAORGStoreEdgesAndClaimsPrivacyAndForget(t *testing.T) {
	db, err := Open(":memory:")
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer func() { _ = db.Close() }()

	// 1. Insert episode fragment in shard "vertrag" with 2 public claims.
	epText := "Tarif ist Enterprise (99.95% SLA). Kontakt ist Max Mustermann."
	epClaims := core.SegmentAtomicClaims(epText)
	if len(epClaims) != 2 {
		t.Fatalf("expected 2 claims, got %d", len(epClaims))
	}
	epProv := core.Provenance{Source: "test", Time: 1700000001, ModelID: "test/v1"}
	epHDP := core.ToHex(core.ComputeHDPV2([]byte(epText), epProv))
	epLeaf := strings.Repeat("1", 64)

	var epStored FragmentRecord
	if err := db.RunRepoTx(func(rtx *RepoTx) error {
		var aErr error
		epStored, _, aErr = rtx.AppendFragment(FragmentRecord{
			Shard:      "vertrag",
			HDP:        epHDP,
			Leaf:       epLeaf,
			Data:       []byte(epText),
			Provenance: core.SerializeProvenance(epProv),
			Public:     true,
			CreatedAt:  1700000001,
		})
		if aErr != nil {
			return aErr
		}
		return rtx.SaveFragmentClaims("vertrag", epStored.Seq, epClaims, false, 1700000001)
	}); err != nil {
		t.Fatalf("RunRepoTx episode: %v", err)
	}

	gotClaims, err := db.ListFragmentClaims("vertrag", epStored.Seq)
	if err != nil || len(gotClaims) != 2 {
		t.Fatalf("ListFragmentClaims: err=%v len=%d", err, len(gotClaims))
	}
	if gotClaims[0].Text != epClaims[0].Text {
		t.Fatalf("public claim text = %q, want %q", gotClaims[0].Text, epClaims[0].Text)
	}

	// 2. Insert cross-shard derived fragment in shard "entscheidung" citing vertrag#1#0, encrypted=true.
	derText := "Kunde hat Anspruch auf 15% Gutschrift."
	derClaims := core.SegmentAtomicClaims(derText)
	derEdge := core.RefinementEdge{
		TargetShard:     "vertrag",
		TargetSeq:       epStored.Seq,
		TargetHDP:       epHDP,
		TargetLeaf:      epLeaf,
		Kind:            core.RefinementDerivedFrom,
		TargetClaim:     core.IntPtr(0),
		TargetClaimHash: epClaims[0].ClaimHash,
		SourceClaim:     core.IntPtr(0),
		Reason:          "derived_from_receipt",
	}
	derProv := core.Provenance{
		Source:  "receipt:test",
		Time:    1700000002,
		ModelID: "test/v1",
		Refines: []core.RefinementEdge{derEdge},
	}
	derHDP := core.ToHex(core.ComputeHDPV2([]byte(derText), derProv))
	derLeaf := strings.Repeat("2", 64)

	var derStored FragmentRecord
	if err := db.RunRepoTx(func(rtx *RepoTx) error {
		var aErr error
		derStored, _, aErr = rtx.AppendFragment(FragmentRecord{
			Shard:        "entscheidung",
			HDP:          derHDP,
			Leaf:         derLeaf,
			Ciphertext:   []byte("sealed"),
			LatticeEpoch: 1,
			Provenance:   core.SerializeProvenance(derProv),
			CreatedAt:    1700000002,
		})
		if aErr != nil {
			return aErr
		}
		return rtx.SaveFragmentClaims("entscheidung", derStored.Seq, derClaims, true, 1700000002)
	}); err != nil {
		t.Fatalf("RunRepoTx derived: %v", err)
	}

	// Encrypted fragment MUST store zero plaintext in fragment_claims!
	privClaims, err := db.ListFragmentClaims("entscheidung", derStored.Seq)
	if err != nil || len(privClaims) != 1 {
		t.Fatalf("ListFragmentClaims encrypted: err=%v len=%d", err, len(privClaims))
	}
	if privClaims[0].Text != "" || privClaims[0].Literal != "" {
		t.Fatalf("encrypted claim leaked plaintext into SQLite: %+v", privClaims[0])
	}
	if privClaims[0].ClaimHash != derClaims[0].ClaimHash {
		t.Fatalf("encrypted claim hash mismatch: %q != %q", privClaims[0].ClaimHash, derClaims[0].ClaimHash)
	}

	// Cross-shard O(1) reverse lookup from vertrag#1 finds entscheidung#1 with exact claim indices 0 -> 0!
	children, err := db.ListAORGChildren("vertrag", epStored.Seq, epHDP)
	if err != nil {
		t.Fatalf("ListAORGChildren: %v", err)
	}
	if len(children) != 1 {
		t.Fatalf("expected 1 cross-shard child edge, got %d", len(children))
	}
	if children[0].FromShard != "entscheidung" || children[0].FromSeq != derStored.Seq ||
		children[0].FromClaimIdx != 0 || children[0].ToClaimIdx != 0 || children[0].Kind != string(core.RefinementDerivedFrom) {
		t.Fatalf("unexpected AORG child edge: %+v", children[0])
	}

	// 3. Right-to-Forget on vertrag#1 shreds fragment_claims!
	if err := db.RunRepoTx(func(rtx *RepoTx) error {
		return rtx.ForgetFragmentRow("vertrag", epStored.Seq)
	}); err != nil {
		t.Fatalf("ForgetFragmentRow: %v", err)
	}
	afterForget, err := db.ListFragmentClaims("vertrag", epStored.Seq)
	if err != nil || len(afterForget) != 0 {
		t.Fatalf("expected fragment_claims shredded on forget, got len=%d err=%v", len(afterForget), err)
	}
}
