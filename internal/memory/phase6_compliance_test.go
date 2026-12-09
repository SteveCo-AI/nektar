package memory

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/consensys/gnark-crypto/ecc/bn254/fr"

	"github.com/kryptokrates/nektar/internal/jev"
	"github.com/kryptokrates/nektar/internal/reasoning"
	"github.com/kryptokrates/nektar/internal/store"
	"github.com/kryptokrates/nektar/internal/vector"
	"github.com/kryptokrates/nektar/internal/zk"
	"github.com/kryptokrates/nektar/internal/zk/clearance"
	"github.com/kryptokrates/nektar/internal/zk/poseidon2"
)

type mockCountingEmbedder struct {
	modelID string
	calls   atomic.Int64
}

func (m *mockCountingEmbedder) ModelID() string { return m.modelID }
func (m *mockCountingEmbedder) Dims() int       { return 8 }
func (m *mockCountingEmbedder) Embed(_ context.Context, texts []string) ([][]float32, error) {
	m.calls.Add(1)
	out := make([][]float32, len(texts))
	for i := range texts {
		out[i] = []float32{0.5, 0.5, 0.5, 0.5, 0.0, 0.0, 0.0, 0.0}
	}
	return out, nil
}

type mockForbiddenJevEval struct {
	calls atomic.Int64
}

func (m *mockForbiddenJevEval) Evaluate(_ context.Context, _ jev.Request) (*jev.Response, error) {
	m.calls.Add(1)
	return &jev.Response{}, nil
}

func TestPhase6RecursiveZKAccumulatorSuperRootLZKMemAndV2PrivateDerivation(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping BN254 PLONK v2 proof test under -short")
	}
	ctx := context.Background()
	svc, _ := newTestMemoryService(t)
	zkEng := zk.NewEngine(zk.EngineConfig{
		DataDir: t.TempDir(),
		Network: "memory",
		SRS:     zk.SRSConfig{Network: "memory", AllowSynthetic: true},
	})
	svc.SetZKEngine(zkEng)

	// 1. Anchor two single-fragment `zk_atom` batches (BatchSize=1 each) and verify recursive ZKAccumulatorRoot + ZKSuperRoot!
	f0, err := svc.Remember(ctx, RememberInput{
		Shard:      "zk-v2-vault",
		Text:       `parent("alice", "bob").`,
		Class:      "zk_atom",
		Level:      3,
		AutoAnchor: true,
	})
	if err != nil {
		t.Fatalf("Remember(f0): %v", err)
	}
	f1, err := svc.Remember(ctx, RememberInput{
		Shard:      "zk-v2-vault",
		Text:       `parent("bob", "charlie").`,
		Class:      "zk_atom",
		Level:      2,
		AutoAnchor: true,
	})
	if err != nil {
		t.Fatalf("Remember(f1): %v", err)
	}

	anc0, err := svc.DB().GetAnchor("zk-v2-vault", 0)
	if err != nil {
		t.Fatal(err)
	}
	anc1, err := svc.DB().GetAnchor("zk-v2-vault", 1)
	if err != nil {
		t.Fatal(err)
	}
	var meta0, meta1 store.BatchAnchorZKMeta
	_ = json.Unmarshal(anc0.BatchMetaJSON, &meta0)
	_ = json.Unmarshal(anc1.BatchMetaJSON, &meta1)

	r0Fr, _ := poseidon2.HexToFr(anc0.ZKRoot)
	r1Fr, _ := poseidon2.HexToFr(anc1.ZKRoot)
	wantAcc0 := poseidon2.ChainZKAccumulator(fr.Element{}, r0Fr)
	wantAcc1 := poseidon2.ChainZKAccumulator(wantAcc0, r1Fr)
	if !strings.EqualFold(meta0.ZKAccumulatorRoot, poseidon2.FrToHex(wantAcc0)) {
		t.Fatalf("batch 0 ZKAccumulatorRoot mismatch: got %s want %s", meta0.ZKAccumulatorRoot, poseidon2.FrToHex(wantAcc0))
	}
	if !strings.EqualFold(meta1.ZKAccumulatorRoot, poseidon2.FrToHex(wantAcc1)) {
		t.Fatalf("batch 1 recursive ZKAccumulatorRoot mismatch: got %s want %s", meta1.ZKAccumulatorRoot, poseidon2.FrToHex(wantAcc1))
	}
	superTree, gotAcc, err := svc.BuildShardZKSuperTree("zk-v2-vault")
	if err != nil || !gotAcc.Equal(&wantAcc1) || !strings.EqualFold(meta1.ZKSuperRoot, poseidon2.FrToHex(superTree.Root())) {
		t.Fatalf("BuildShardZKSuperTree mismatch: superRoot=%s meta1=%s err=%v", poseidon2.FrToHex(superTree.Root()), meta1.ZKSuperRoot, err)
	}

	// 2. Prove Batch 0's BatchSize=1 fragment against Batch 1's head ZKSuperRoot (TotalBatches=2, zero RequiredLevel leak)
	//    AND serialize/verify via the decidable formal grammar L_{ZKMem} (§13 Eq. 839)!
	auth, _ := clearance.GenerateKeyPair()
	sec, _ := clearance.SampleHolderSecret()
	hPt, _ := clearance.HolderKeyFromSecret(sec)
	cred, _ := clearance.Issue(auth, hPt, "zk-v2-vault", 5, uint64(time.Now().Add(time.Hour).Unix()))
	if err := svc.RegisterTrustedZKAuthority(cred.AuthorityPubHex); err != nil {
		t.Fatal(err)
	}

	env, nullHex, saltedScopeHex, err := svc.ProveMembershipClearanceV2(ctx, "zk-v2-vault", f0.Seq, sec, cred, "phase6-q1")
	if err != nil {
		t.Fatalf("ProveMembershipClearanceV2: %v", err)
	}
	if len(env.PublicInputsHex) != 9 {
		t.Fatalf("expected 9 public inputs (zero RequiredLevel), got %d", len(env.PublicInputsHex))
	}
	rawScopeHex := poseidon2.FrToHex(clearance.ScopeHash("zk-v2-vault"))
	if strings.EqualFold(saltedScopeHex, rawScopeHex) {
		t.Fatal("expected SaltedScopeCommit to hide raw ShardScopeHash")
	}
	wantPub := zk.MembershipClearanceV2ExpectedPublic{
		ZKSuperRootHex:       poseidon2.FrToHex(superTree.Root()),
		TotalBatches:         2,
		SaltedScopeCommitHex: saltedScopeHex,
		AuthorityPubHex:      cred.AuthorityPubHex,
		NowUnix:              mustParseFrUint64(t, env.PublicInputsHex[5]),
		QueryID32:            sha256.Sum256([]byte("nektar:zk:query:phase6-q1")),
		NullifierHex:         nullHex,
	}
	stmt, err := zk.NewLZKMemStatement(env, wantPub)
	if err != nil {
		t.Fatalf("NewLZKMemStatement: %v", err)
	}
	wff := stmt.Format()
	if !strings.HasPrefix(wff, "LZKMEM1(") {
		t.Fatalf("unexpected L_{ZKMem} format: %s", wff)
	}
	if _, err := zkEng.VerifyLZKMem(ctx, wff, cred.AuthorityPubHex); err != nil {
		t.Fatalf("VerifyLZKMem failed: %v", err)
	}
	if err := svc.VerifyAndConsumeMembershipClearanceV2(ctx, env, wantPub, "phase6-q1"); err != nil {
		t.Fatalf("VerifyAndConsumeMembershipClearanceV2: %v", err)
	}
	if err := svc.VerifyAndConsumeMembershipClearanceV2(ctx, env, wantPub, "phase6-q1"); err == nil {
		t.Fatal("expected replayed v2 ZK nullifier to be rejected")
	}

	// 3. GroundedAnswer(PrivateMode: true) over a cross-batch Mangle join emits BOTH zero-leakage
	//    `membership_clearance_v2` AND cross-batch `private_derivation_v2` attestations!
	if err := svc.AddRules(`grandparent(X, Z) :- parent(X, Y), parent(Y, Z).`); err != nil {
		t.Fatalf("AddRules: %v", err)
	}
	if _, err := svc.AnchorShard(ctx, OntologyShard); err != nil {
		t.Fatalf("AnchorShard(__ontology__): %v", err)
	}
	ga, err := svc.GroundedAnswer(ctx, GroundedAnswerInput{
		Claims: []reasoning.Claim{{
			Text:    "Alice is the grandparent of Charlie.",
			Literal: `grandparent("alice", "charlie")`,
			Cites: []reasoning.FragmentRef{
				{Shard: "zk-v2-vault", Seq: f0.Seq},
				{Shard: "zk-v2-vault", Seq: f1.Seq},
			},
		}},
		PrivateMode: true,
		AutoAnchor:  true,
		ZKClearance: &ZKClearanceInput{
			HolderSecretHex: hex.EncodeToString(sec.Bytes()),
			Credential:      cred,
		},
	})
	if err != nil {
		t.Fatalf("GroundedAnswer(PrivateMode=true cross-batch join): %v", err)
	}
	if ga.Receipt == nil || len(ga.Receipt.ZKAttestations) != 3 {
		t.Fatalf("expected 3 V2 ZKAttestations (2 membership_clearance_v2 + 1 private_derivation_v2), got %+v", ga.Receipt)
	}
	if ga.Receipt.ZKAttestations[0].CircuitID != zk.CircuitMembershipClearanceV2 ||
		ga.Receipt.ZKAttestations[2].CircuitID != zk.CircuitPrivateDerivationV2 {
		t.Fatalf("unexpected V2 circuit IDs: %+v", ga.Receipt.ZKAttestations)
	}
	vr, err := svc.VerifyReceipt(ctx, ga.ReceiptToken)
	if err != nil || !vr.OK || !vr.ZKVerified || vr.Verdict != "green" {
		t.Fatalf("VerifyReceipt(V2 PrivateMode join) failed: err=%v vr=%+v", err, vr)
	}
}

func TestPhase6DeterministicEmbedderPinningAndExtractorBoundary(t *testing.T) {
	ctx := context.Background()
	svc, _ := newTestMemoryService(t)

	// 1. Pin embedder model -> rogue/hot-swapped model ID is refused fail-closed!
	rogueEmb := &mockCountingEmbedder{modelID: "unpinned-hot-swap-v9"}
	var _ vector.Embedder = rogueEmb
	svc.SetHybridEmbedder(rogueEmb)
	svc.PinEmbedderModel("pinned-bge-m3-v1")

	_, err := svc.Remember(ctx, RememberInput{
		Shard:  "det-ops",
		Text:   "Deterministic Consensus Threshold is 67% BFT Quorum.",
		Public: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	if rogueEmb.calls.Load() != 0 {
		t.Fatalf("expected unpinned embedder to receive 0 calls under PinEmbedderModel, got %d", rogueEmb.calls.Load())
	}

	recalled, err := svc.Recall(ctx, RecallInput{
		Shard:                    "det-ops",
		Query:                    "67% BFT Quorum",
		AllowUnanchoredDraft:     true,
		DeterministicLexicalOnly: true,
	})
	if err != nil || len(recalled) != 1 {
		t.Fatalf("DeterministicLexicalOnly Recall failed: len=%d err=%v", len(recalled), err)
	}
	if rogueEmb.calls.Load() != 0 {
		t.Fatalf("expected DeterministicLexicalOnly Recall to make 0 embedder calls, got %d", rogueEmb.calls.Load())
	}

	// 2. DeterministicExtractorOnly blocks external HTTP jev.Evaluator calls during ontology writes!
	ontYAML := `name: detcorp
namespace: https://nektar.run/ont/detcorp#
classes:
  - id: Service
    definition: "A deployed microservice or bus"
relations:
  - id: runs_on
    domain: Service
    range: Service
    definition: "Subject service runs on object service"
entities:
  - id: gateway
    type: Service
    aliases: ["Gateway"]
  - id: core_bus
    type: Service
    aliases: ["CoreBus"]
`
	if _, _, err := svc.CommitDomainOntology(ctx, "detcorp", []byte(ontYAML), false); err != nil {
		t.Fatalf("CommitDomainOntology: %v", err)
	}
	forbidEval := &mockForbiddenJevEval{}
	svc.SetJevEvaluator(forbidEval)
	svc.SetDeterministicExtractorOnly(true)

	if _, err := svc.Remember(ctx, RememberInput{
		Shard:    "det-ops",
		Ontology: "ont-detcorp",
		Text:     "Gateway runs_on CoreBus in production.",
		Public:   true,
	}); err != nil {
		t.Fatalf("Remember(DeterministicExtractorOnly): %v", err)
	}
	if forbidEval.calls.Load() != 0 {
		t.Fatalf("expected 0 external JevEvaluator HTTP calls when DeterministicExtractorOnly=true, got %d", forbidEval.calls.Load())
	}
}
