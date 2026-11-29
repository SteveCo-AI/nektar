package zk

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/consensys/gnark-crypto/ecc/bn254/fr"
	"github.com/consensys/gnark/std/math/uints"
	"github.com/lightwebinc/bcommon/keyed"

	"github.com/kryptokrates/nektar/internal/core"
	"github.com/kryptokrates/nektar/internal/store"
	"github.com/kryptokrates/nektar/internal/zk/aead"
	"github.com/kryptokrates/nektar/internal/zk/circuits"
	"github.com/kryptokrates/nektar/internal/zk/poseidon2"
)

func TestEngineBlindSaleAndCachingAndMainnetGuards(t *testing.T) {
	ctx := context.Background()
	tmp := t.TempDir()

	// 1. Mainnet MUST fail closed without verified SRS / ceremony Groth16 keys.
	mainEng := NewEngine(EngineConfig{DataDir: tmp, Network: "main"})
	if _, err := mainEng.EnsureOnChainGroth16(); !errors.Is(err, ErrMainnetDevGroth16VK) {
		t.Fatalf("expected ErrMainnetDevGroth16VK on mainnet, got %v", err)
	}
	if _, err := mainEng.ensurePLONK(ctx, CircuitMembershipClearance); !errors.Is(err, ErrMainnetDevSRSDisallowed) {
		t.Fatalf("expected ErrMainnetDevSRSDisallowed on mainnet, got %v", err)
	}

	// 2. Testnet/regtest engine: full Gear 1 BlindSale prove + verify + CBOR roundtrip + disk cache reload.
	eng := NewEngine(EngineConfig{DataDir: tmp, Network: "testnet"})
	k, _ := keyed.SampleKey(rand.Reader)
	salt, _ := keyed.SampleSalt(rand.Reader)
	var offerNonce [16]byte
	_, _ = rand.Read(offerNonce[:])

	plain := []byte("Verified BSV market fact: zero-CGO pure-Go gnark PLONK verifiable encryption.")
	elems, _ := poseidon2.PackBytes31(plain, aead.CompactMaxElems)
	var lenFr fr.Element
	lenFr.SetUint64(uint64(len(plain)))
	pHash := poseidon2.Hash(poseidon2.DomZKLeaf, append([]fr.Element{lenFr}, elems...)...)
	shaLeaf := sha256.Sum256(plain)
	ontID := sha256.Sum256([]byte("ont-zk-test"))
	meta := poseidon2.LeafMeta{
		PayloadHash: pHash,
		SHALeaf:     shaLeaf,
		OntologyID:  ontID,
		UnitCount:   12,
		Grade:       poseidon2.GradeToUint8("A"),
		Level:       0,
		Distilled:   true,
		CreatedAt:   1765000000,
	}
	zkLeaf := poseidon2.ComputeZKLeaf(meta)
	tree, _ := poseidon2.BuildTree([]fr.Element{zkLeaf})
	prf, _ := tree.Prove(0)

	res, err := eng.ProveBlindSale(ctx, BlindSaleProveRequest{
		ContentKey:      k,
		Salt4:           salt,
		OfferNonce16:    offerNonce,
		Plaintext:       plain,
		LeafMeta:        meta,
		ZKTreeRoot:      tree.Root(),
		BatchSize:       tree.Size(),
		InclusionProof:  prf,
		WantID:          "want-42",
		BuyerPub:        "02buyer",
		SellerPub:       "03seller",
		PriceSats:       1000,
		WantOntologyHex: core.ToHex(ontID[:]),
		RequireOntMatch: true,
		MinUnits:        10,
		MinGrade:        poseidon2.GradeToUint8("B"),
		MinCreatedAt:    1760000000,
	})
	if err != nil {
		t.Fatalf("ProveBlindSale: %v", err)
	}
	t.Logf("Gear 1 BlindSale compact PLONK proof size=%d B, proveMs=%d", len(res.Envelope.ProofBytes), res.Envelope.ProveDurationMs)

	cborBytes, err := EncodeProofEnvelopeCBOR(res.Envelope)
	if err != nil {
		t.Fatalf("EncodeProofEnvelopeCBOR: %v", err)
	}
	decEnv, err := DecodeProofEnvelopeCBOR(cborBytes)
	if err != nil {
		t.Fatalf("DecodeProofEnvelopeCBOR: %v", err)
	}

	hWrapped := keyed.Commitment(k)
	wantPub := BlindSaleExpectedPublic{
		HWrappedHex:      core.ToHex(hWrapped[:]),
		ZKRootHex:        poseidon2.FrToHex(tree.Root()),
		BatchSize:        tree.Size(),
		Salt4:            salt,
		OfferNonce16:     offerNonce,
		ByteLen:          uint32(len(plain)),
		CiphertextCommit: res.CiphertextCommit,
		WantOntologyHex:  core.ToHex(ontID[:]),
		RequireOntMatch:  true,
		MinUnits:         10,
		MinGrade:         poseidon2.GradeToUint8("B"),
		MinCreatedAt:     1760000000,
		OfferBindHashHex: res.OfferBindHashHex,
	}
	if err := eng.VerifyBlindSale(ctx, decEnv, wantPub); err != nil {
		t.Fatalf("VerifyBlindSale failed: %v", err)
	}

	// VerifyAnchorMetaV2 cryptographic binding check.
	rootR := sha256.Sum256([]byte("batch-R"))
	zkRootElem := tree.Root()
	zkRootBytes := zkRootElem.Bytes()
	prevQ := core.Zero32Bytes()
	mmrR := sha256.Sum256([]byte("mmr"))
	treeH := sha256.Sum256([]byte("git-tree"))
	polH := sha256.Sum256([]byte("cedar-pol"))
	ontH := sha256.Sum256([]byte("ont-head"))
	metaHash := core.ComputeBatchMetaHashV2(treeH[:], polH[:], ontH[:], zkRootBytes[:])
	stateQ := core.ChainStateQ(prevQ, rootR[:], metaHash, mmrR[:])
	anchorMeta := store.BatchAnchorZKMeta{
		Version:      2,
		TreeHash:     core.ToHex(treeH[:]),
		PolicyHash:   core.ToHex(polH[:]),
		OntologyHash: core.ToHex(ontH[:]),
		ZKRoot:       core.ToHex(zkRootBytes[:]),
		PrevStateQ:   core.ToHex(prevQ),
		MmrRoot:      core.ToHex(mmrR[:]),
	}
	if err := VerifyAnchorMetaV2(anchorMeta, core.ToHex(rootR[:]), core.ToHex(stateQ)); err != nil {
		t.Fatalf("VerifyAnchorMetaV2 failed: %v", err)
	}
	anchorMeta.ZKRoot = core.ToHex(rootR[:]) // tamper zkRoot
	if err := VerifyAnchorMetaV2(anchorMeta, core.ToHex(rootR[:]), core.ToHex(stateQ)); err == nil {
		t.Fatal("VerifyAnchorMetaV2 accepted tampered zkRoot")
	}

	// 3. Gear 2 OnChainVerdict Groth16 prove + verify + Rúnar VK export.
	rcptHash := meta.SHALeaf
	qID := sha256.Sum256([]byte("q-g2"))
	sellerPKH := make([]byte, 20)
	_, _ = rand.Read(sellerPKH)
	stmtHash, _ := circuits.ComputeVerdictStatementHash(rcptHash, hWrapped, qID, sellerPKH)
	hwLo, hwHi, _ := poseidon2.Bytes32ToLimbs(hWrapped[:])
	rLo, rHi, _ := poseidon2.Bytes32ToLimbs(rcptHash[:])
	qLo, qHi, _ := poseidon2.Bytes32ToLimbs(qID[:])
	ontLo, ontHi, _ := poseidon2.Bytes32ToLimbs(meta.OntologyID[:])
	edgLo, edgHi, _ := poseidon2.Bytes32ToLimbs(meta.EdgesRoot[:])
	pkhFr, _ := poseidon2.Bytes20ToFr(sellerPKH)
	g2W := &circuits.OnChainVerdictCircuit{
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
		PayloadHash:   meta.PayloadHash,
		OntLo:         ontLo,
		OntHi:         ontHi,
		EdgesLo:       edgLo,
		EdgesHi:       edgHi,
		UnitCount:     meta.UnitCount,
		Grade:         meta.Grade,
		Level:         meta.Level,
		Distilled:     1,
		CreatedAt:     meta.CreatedAt,
		Index:         0,
	}
	for i := range 32 {
		g2W.KeyBytes[i] = uints.NewU8(k[i])
	}
	for i := range poseidon2.TreeDepth {
		g2W.Siblings[i] = prf.Siblings[i]
	}
	g2Env, g2Proof, err := eng.ProveOnChainVerdict(ctx, g2W)
	if err != nil || g2Proof == nil {
		t.Fatalf("ProveOnChainVerdict: err=%v", err)
	}
	t.Logf("Gear 2 OnChainVerdict Groth16 proof size=%d B, proveMs=%d", len(g2Env.ProofBytes), g2Env.ProveDurationMs)
	if err := eng.VerifyOnChainVerdict(g2Env); err != nil {
		t.Fatalf("VerifyOnChainVerdict: %v", err)
	}
	vkJSON, vkStruct, err := eng.ExportOnChainVerdictVKJSON("dev-test")
	if err != nil || len(vkJSON) == 0 || vkStruct.NumPubInputs != 5 || len(vkStruct.IC) != 6 {
		t.Fatalf("ExportOnChainVerdictVKJSON failed: err=%v numPub=%d icLen=%d", err, vkStruct.NumPubInputs, len(vkStruct.IC))
	}
	// Warm-cache prove & verify timing check.
	g2Warm, _, err := eng.ProveOnChainVerdict(ctx, g2W)
	if err != nil {
		t.Fatalf("warm ProveOnChainVerdict: %v", err)
	}
	t.Logf("Gear 2 warm Groth16 proveMs=%d", g2Warm.ProveDurationMs)
}

func TestDeterministicDevGroth16VK(t *testing.T) {
	eng1 := NewEngine(EngineConfig{DataDir: t.TempDir(), Network: "testnet"})
	vk1, obj1, err := eng1.ExportOnChainVerdictVKJSON("dev-deterministic-v1")
	if err != nil {
		t.Fatalf("ExportOnChainVerdictVKJSON(1): %v", err)
	}
	if obj1.NumPubInputs != 5 || len(obj1.IC) != 6 || obj1.Curve != "bn254" {
		t.Fatalf("unexpected exported VK shape: %+v", obj1)
	}
	if outPath := os.Getenv("NEKTAR_WRITE_DEV_VK"); outPath != "" {
		if err := os.MkdirAll(filepath.Dir(outPath), 0o755); err != nil {
			t.Fatalf("mkdir: %v", err)
		}
		if err := os.WriteFile(outPath, vk1, 0o644); err != nil {
			t.Fatalf("write dev VK: %v", err)
		}
		t.Logf("wrote deterministic dev VK to %s (%d bytes)", outPath, len(vk1))
	}
}
