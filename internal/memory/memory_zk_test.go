package memory

import (
	"context"
	"crypto/sha256"
	"testing"
	"time"

	"github.com/kryptokrates/nektar/internal/bstack"
	"github.com/kryptokrates/nektar/internal/chain"
	"github.com/kryptokrates/nektar/internal/reasoning"
	"github.com/kryptokrates/nektar/internal/store"
	"github.com/kryptokrates/nektar/internal/zk"
	"github.com/kryptokrates/nektar/internal/zk/clearance"
)

func TestPrivateZKReceiptAndNullifierReplayProtection(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping heavy BN254 PLONK KZG FFT under -short (run separately without -race)")
	}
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
	zkEng := zk.NewEngine(zk.EngineConfig{
		DataDir: t.TempDir(),
		Network: "memory",
		SRS:     zk.SRSConfig{Network: "memory", AllowSynthetic: true},
	})
	svc.SetZKEngine(zkEng)

	// 1. Remember & anchor a sensitive record so it gets a BN254 Poseidon2 ZKLeaf + ZKRoot in NektarAnchor.StateHash.
	rec, err := svc.Remember(ctx, RememberInput{
		Shard:  "clinical-private",
		Text:   "patient cohort 7B responded with 94% remission under protocol v4",
		Class:  "fact",
		Level:  3,
		Public: false,
	})
	if err != nil {
		t.Fatalf("Remember: %v", err)
	}
	anchor, err := svc.AnchorShard(ctx, "clinical-private")
	if err != nil || anchor.ZKRoot == "" {
		t.Fatalf("AnchorShard: err=%v zkRoot=%q", err, anchor.ZKRoot)
	}

	// 2. Generate a private ZK-attested grounded receipt (redacts FragmentRefs, preserves TruthNote).
	ga, err := svc.GroundedAnswer(ctx, GroundedAnswerInput{
		Claims: []reasoning.Claim{{
			Text:  "Patient cohort 7B responded with 94% remission under protocol v4.",
			Cites: []reasoning.FragmentRef{{Shard: "clinical-private", Seq: rec.Seq}},
			Quotes: []reasoning.QuoteCite{{
				Quote: "patient cohort 7B responded with 94% remission under protocol v4",
				Shard: "clinical-private",
				Seq:   rec.Seq,
			}},
		}},
		PrivateMode: true,
	})
	if err != nil {
		t.Fatalf("GroundedAnswer(PrivateMode=true): %v", err)
	}
	if ga.Ungrounded || ga.Receipt == nil || ga.Receipt.ZKAttestation == nil {
		t.Fatalf("expected grounded private receipt with ZKAttestation, got %+v", ga)
	}
	if len(ga.Receipt.FragmentRefs) != 0 {
		t.Fatalf("expected private receipt to redact FragmentRefs, got %v", ga.Receipt.FragmentRefs)
	}
	if ga.Receipt.TruthNote != reasoning.TruthNote {
		t.Fatalf("Honesty Rule violated: TruthNote missing or altered")
	}

	// 3. VerifyReceipt verifies the real BN254 PLONK proof and returns green!
	vr, err := svc.VerifyReceipt(ctx, ga.ReceiptToken)
	if err != nil || !vr.OK || vr.Verdict != "green" || !vr.ZKVerified {
		t.Fatalf("VerifyReceipt(private ZK): err=%v vr=%+v", err, vr)
	}

	// 4. Tamper the stored ZK proof bytes -> VerifyReceipt MUST fail closed ("red")!
	pRec, err := db.GetZKProof(ga.Receipt.ZKAttestation.ProofCommit)
	if err != nil {
		t.Fatalf("GetZKProof: %v", err)
	}
	pRec.ProofBytes[0] ^= 0xFF
	if err := db.SaveZKProof(*pRec); err != nil {
		t.Fatalf("SaveZKProof tampered: %v", err)
	}
	vrBad, err := svc.VerifyReceipt(ctx, ga.ReceiptToken)
	if err != nil || vrBad.OK || vrBad.Verdict != "red" {
		t.Fatalf("expected red verdict on tampered ZK proof, got err=%v vr=%+v", err, vrBad)
	}

	// 5. Explicit Membership+Clearance with anti-replay nullifier enforcement.
	auth, err := clearance.GenerateKeyPair()
	if err != nil {
		t.Fatalf("GenerateKeyPair: %v", err)
	}
	sec, err := clearance.SampleHolderSecret()
	if err != nil {
		t.Fatalf("SampleHolderSecret: %v", err)
	}
	hPt, _ := clearance.HolderKeyFromSecret(sec)
	cred, err := clearance.Issue(auth, hPt, "clinical-private", 5, uint64(time.Now().Add(time.Hour).Unix()))
	if err != nil {
		t.Fatalf("clearance.Issue: %v", err)
	}
	env, nullHex, err := svc.ProveMembershipClearance(ctx, "clinical-private", rec.Seq, sec, cred, 3, "audit-query-99")
	if err != nil {
		t.Fatalf("ProveMembershipClearance: %v", err)
	}
	wantPub := zk.MembershipClearanceExpectedPublic{
		ZKRootHex:       anchor.ZKRoot,
		BatchSize:       uint64(anchor.Size),
		ShardScope:      "clinical-private",
		AuthorityPubHex: cred.AuthorityPubHex,
		RequiredLevel:   3,
		NowUnix:         uint64(time.Now().Unix()),
		QueryID32:       sha256.Sum256([]byte("nektar:zk:query:audit-query-99")),
		NullifierHex:    nullHex,
	}
	// Note: NowUnix inside env.PublicInputsHex[6] is exact timestamp captured during ProveMembershipClearance; extract it for exact match.
	wantPub.NowUnix = mustParseFrUint64(t, env.PublicInputsHex[6])
	if err := svc.VerifyAndConsumeMembershipClearance(ctx, env, wantPub, "audit-query-99"); err != nil {
		t.Fatalf("VerifyAndConsumeMembershipClearance first use: %v", err)
	}
	// Second submission of exact same proof MUST be rejected as nullifier replay!
	if err := svc.VerifyAndConsumeMembershipClearance(ctx, env, wantPub, "audit-query-99"); err == nil {
		t.Fatal("accepted replayed ZK nullifier on second verification")
	}
}

func mustParseFrUint64(t *testing.T, hexStr string) uint64 {
	t.Helper()
	elems, err := zk.ValidatePublicInputsCanonical([]string{hexStr})
	if err != nil {
		t.Fatalf("ValidatePublicInputsCanonical: %v", err)
	}
	return elems[0].Uint64()
}
