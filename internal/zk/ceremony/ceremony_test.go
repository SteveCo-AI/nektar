package ceremony

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"path/filepath"
	"strings"
	"testing"

	"github.com/consensys/gnark-crypto/ecc/bn254/fr"
	"github.com/consensys/gnark/backend/groth16/bn254/mpcsetup"
	"github.com/consensys/gnark/std/math/uints"
	"github.com/lightwebinc/bcommon/keyed"

	"github.com/kryptokrates/nektar/internal/zk"
	"github.com/kryptokrates/nektar/internal/zk/circuits"
	"github.com/kryptokrates/nektar/internal/zk/poseidon2"
)

func TestManifestMainnetReadinessGate(t *testing.T) {
	validPTau := "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	cases := []struct {
		name  string
		m     Manifest
		ready bool
	}{
		{"unfinalized", Manifest{Finalized: false, VKSHA256: "aa", BeaconHex: "bb", Phase1Source: "ptau:hermez", PTauSHA256: validPTau, Contributions: make([]ContributionRecord, 4)}, false},
		{"too_few_contributors", Manifest{Finalized: true, VKSHA256: "aa", BeaconHex: "bb", Phase1Source: "ptau:hermez", PTauSHA256: validPTau, Contributions: make([]ContributionRecord, 3)}, false}, // genesis + 2 < 3
		{"missing_beacon", Manifest{Finalized: true, VKSHA256: "aa", BeaconHex: "", Phase1Source: "ptau:hermez", PTauSHA256: validPTau, Contributions: make([]ContributionRecord, 4)}, false},
		{"dev_single_phase1_blocked", Manifest{Finalized: true, VKSHA256: "aa", BeaconHex: "bb", Phase1Source: "dev-single", Phase1Contributors: 1, Contributions: make([]ContributionRecord, 4)}, false},
		{"legacy_unattributed_phase1_blocked", Manifest{Finalized: true, VKSHA256: "aa", BeaconHex: "bb", Contributions: make([]ContributionRecord, 4)}, false},
		{"ptau_missing_prefix_blocked", Manifest{Finalized: true, VKSHA256: "aa", BeaconHex: "bb", Phase1Source: "hermez", PTauSHA256: validPTau, Contributions: make([]ContributionRecord, 4)}, false},
		{"ptau_three_contributors_finalized", Manifest{Finalized: true, VKSHA256: "aa", BeaconHex: "bb", Phase1Source: "ptau:hermez-28", PTauSHA256: validPTau, Contributions: make([]ContributionRecord, 4)}, true},
		{"multiparty_phase1_and_phase2_finalized", Manifest{Finalized: true, VKSHA256: "aa", BeaconHex: "bb", Phase1Source: "mpc-phase1", Phase1Contributors: 3, Contributions: make([]ContributionRecord, 4)}, true},
	}
	for _, tc := range cases {
		if got := tc.m.IsMainnetReady(); got != tc.ready {
			t.Fatalf("%s: IsMainnetReady()=%v, want %v", tc.name, got, tc.ready)
		}
	}
}

func TestGroth16Phase2MPCCeremonyEndToEnd(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping ~4m full BN254 Phase-1/Phase-2 MPC ceremony under -short (run without -short to execute full ceremony)")
	}
	dir := t.TempDir()
	_, dom, err := RequiredPhase1Power()
	if err != nil {
		t.Fatalf("RequiredPhase1Power: %v", err)
	}
	var p1 mpcsetup.Phase1
	p1.Initialize(dom)
	p1.Contribute()
	commons, err := mpcsetup.VerifyPhase1(dom, []byte("test-phase1-beacon"), &p1)
	if err != nil {
		t.Fatalf("VerifyPhase1: %v", err)
	}
	m, err := InitFromCommons(dir, &commons, "ptau:hermez-test", strings.Repeat("ab", 32))
	if err != nil {
		t.Fatalf("InitFromCommons: %v", err)
	}
	if m.IsMainnetReady() {
		t.Fatal("fresh unfinalized ceremony must not be mainnet ready")
	}

	// 3 independent contributors (meets MinMainnetContributors).
	for _, name := range []string{"alice", "bob", "charlie"} {
		if _, err := Contribute(dir, name); err != nil {
			t.Fatalf("Contribute %s: %v", name, err)
		}
	}
	if _, err := VerifyTranscript(dir); err != nil {
		t.Fatalf("VerifyTranscript: %v", err)
	}
	finalM, err := Finalize(dir, []byte("league-of-entropy-round-999999"))
	if err != nil {
		t.Fatalf("Finalize: %v", err)
	}
	if !finalM.IsMainnetReady() {
		t.Fatalf("expected IsMainnetReady() == true after 3 contributors + finalize")
	}

	// Load finalized ceremony keys into a MAINNET zk.Engine and verify prove/verify works cleanly!
	eng := zk.NewEngine(zk.EngineConfig{
		DataDir:             dir,
		Network:             "main",
		Groth16PKPath:       filepath.Join(dir, "onchain_verdict.pk"),
		Groth16VKPath:       filepath.Join(dir, "onchain_verdict.vk"),
		Groth16IsProduction: finalM.IsMainnetReady(),
	})

	k, _ := keyed.SampleKey(rand.Reader)
	hWrapped := keyed.Commitment(k)
	rcptHash := sha256.Sum256([]byte("mainnet-rcpt"))
	qID := sha256.Sum256([]byte("mainnet-q"))
	pkh := make([]byte, 20)
	_, _ = rand.Read(pkh)
	stmtHash, _ := circuits.ComputeVerdictStatementHash(rcptHash, hWrapped, qID, pkh)
	payloadHash := poseidon2.HashTagToFr("mainnet-payload")
	leaf := poseidon2.ComputeZKLeaf(poseidon2.LeafMeta{
		PayloadHash: payloadHash,
		SHALeaf:     rcptHash,
		UnitCount:   4,
		Grade:       3,
		Level:       0,
		Distilled:   true,
		CreatedAt:   1760000000,
	})
	tree, _ := poseidon2.BuildTree([]fr.Element{leaf})
	prf, _ := tree.Prove(0)

	hwLo, hwHi, _ := poseidon2.Bytes32ToLimbs(hWrapped[:])
	rLo, rHi, _ := poseidon2.Bytes32ToLimbs(rcptHash[:])
	qLo, qHi, _ := poseidon2.Bytes32ToLimbs(qID[:])
	pkhFr, _ := poseidon2.Bytes20ToFr(pkh)

	w := &circuits.OnChainVerdictCircuit{
		StatementHash: stmtHash,
		ZKRoot:        tree.Root(),
		BatchSize:     tree.Size(),
		HWrappedLo:    hwLo,
		HWrappedHi:    hwHi,
		ReceiptHashLo: rLo,
		ReceiptHashHi: rHi,
		QueryIdLo:     qLo,
		QueryIdHi:     qHi,
		SellerPkhFr:   pkhFr,
		PayloadHash:   payloadHash,
		OntLo:         0,
		OntHi:         0,
		EdgesLo:       0,
		EdgesHi:       0,
		UnitCount:     4,
		Grade:         3,
		Level:         0,
		Distilled:     1,
		CreatedAt:     1760000000,
		Index:         0,
	}
	for i := range 32 {
		w.KeyBytes[i] = uints.NewU8(k[i])
	}
	for i := range poseidon2.TreeDepth {
		w.Siblings[i] = prf.Siblings[i]
	}

	env, _, err := eng.ProveOnChainVerdict(context.Background(), w)
	if err != nil {
		t.Fatalf("mainnet ProveOnChainVerdict with ceremony keys: %v", err)
	}
	if err := eng.VerifyOnChainVerdict(env); err != nil {
		t.Fatalf("mainnet VerifyOnChainVerdict with ceremony keys: %v", err)
	}
}
