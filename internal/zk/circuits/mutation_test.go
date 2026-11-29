package circuits

import (
	"crypto/sha256"
	"encoding/hex"
	"math/big"
	"testing"

	"github.com/consensys/gnark-crypto/ecc"
	"github.com/consensys/gnark-crypto/ecc/bn254/fr"
	tedwards "github.com/consensys/gnark-crypto/ecc/twistededwards"
	"github.com/consensys/gnark/frontend"
	"github.com/consensys/gnark/std/math/uints"
	"github.com/consensys/gnark/test"
	"github.com/lightwebinc/bcommon/keyed"

	"github.com/kryptokrates/nektar/internal/zk/aead"
	"github.com/kryptokrates/nektar/internal/zk/clearance"
	"github.com/kryptokrates/nektar/internal/zk/poseidon2"
)

func assertSolved(t *testing.T, circuit, assignment frontend.Circuit) {
	t.Helper()
	if err := test.IsSolved(circuit, assignment, ecc.BN254.ScalarField()); err != nil {
		t.Fatalf("expected valid witness to satisfy constraints, got: %v", err)
	}
}

func assertUnsolved(t *testing.T, name string, circuit, assignment frontend.Circuit) {
	t.Helper()
	if err := test.IsSolved(circuit, assignment, ecc.BN254.ScalarField()); err == nil {
		t.Fatalf("SOUNDNESS FAILURE: adversarial mutation %q unexpectedly satisfied circuit constraints!", name)
	}
}

func TestConstraintMutationMatrix_BlindSaleCompact(t *testing.T) {
	var key [32]byte
	for i := range key {
		key[i] = byte(0x21 + i)
	}
	salt := [4]byte{1, 2, 3, 4}
	nonce := [16]byte{9, 8, 7, 6, 5, 4, 3, 2, 1, 0, 1, 2, 3, 4, 5, 6}
	plain := []byte("verified capsule runbook: always check SPV merkle proof before funding")

	ct, err := aead.SealCompact(key, salt, nonce, plain)
	if err != nil {
		t.Fatalf("SealCompact: %v", err)
	}
	plainElems, err := poseidon2.PackBytes31(plain, aead.CompactMaxElems)
	if err != nil {
		t.Fatalf("PackBytes31: %v", err)
	}
	var lenFr fr.Element
	lenFr.SetUint64(uint64(len(plain)))
	payloadHash := poseidon2.Hash(poseidon2.DomZKLeaf, append([]fr.Element{lenFr}, plainElems...)...)

	shaLeaf := sha256.Sum256([]byte("sha-leaf-compact"))
	ontID := sha256.Sum256([]byte("ont-ops"))
	edgesRoot := sha256.Sum256([]byte("edges-ops"))
	meta := poseidon2.LeafMeta{
		PayloadHash: payloadHash,
		SHALeaf:     shaLeaf,
		OntologyID:  ontID,
		EdgesRoot:   edgesRoot,
		UnitCount:   12,
		Grade:       3, // Grade A
		Level:       0,
		Distilled:   true,
		CreatedAt:   1760000100,
	}
	zkLeaf := poseidon2.ComputeZKLeaf(meta)
	// Test boundary: leaf at last index (index = batchSize - 1 = 2).
	tree, err := poseidon2.BuildTree([]fr.Element{
		poseidon2.HashTagToFr("l0"),
		poseidon2.HashTagToFr("l1"),
		zkLeaf,
	})
	if err != nil {
		t.Fatalf("BuildTree: %v", err)
	}
	prf, err := tree.Prove(2)
	if err != nil {
		t.Fatalf("Prove: %v", err)
	}

	hWrapped := keyed.Commitment(key)
	hwLo, hwHi, _ := poseidon2.Bytes32ToLimbs(hWrapped[:])
	shaLo, shaHi, _ := poseidon2.Bytes32ToLimbs(shaLeaf[:])
	ontLo, ontHi, _ := poseidon2.Bytes32ToLimbs(ontID[:])
	edgLo, edgHi, _ := poseidon2.Bytes32ToLimbs(edgesRoot[:])
	offerBind := poseidon2.HashOfferBind("want-mut-1", "buyer-pub", "seller-pub", nonce, 250)

	makeValid := func() *BlindCapsuleSaleCompactCircuit {
		w := &BlindCapsuleSaleCompactCircuit{
			HWrappedLo:       hwLo,
			HWrappedHi:       hwHi,
			ZKRoot:           tree.Root(),
			BatchSize:        tree.Size(),
			NonceFr:          poseidon2.PackNonce20(salt, nonce),
			ByteLen:          len(plain),
			CiphertextCommit: ct.Commit,
			WantOntLo:        ontLo,
			WantOntHi:        ontHi,
			RequireOntMatch:  1,
			MinUnits:         10,
			MinGrade:         2,
			MinCreatedAt:     1760000000,
			OfferBindHash:    offerBind,
			SHALeafLo:        shaLo,
			SHALeafHi:        shaHi,
			OntLo:            ontLo,
			OntHi:            ontHi,
			EdgesLo:          edgLo,
			EdgesHi:          edgHi,
			UnitCount:        12,
			Grade:            3,
			Level:            0,
			Distilled:        1,
			CreatedAt:        1760000100,
			Index:            2,
		}
		for i := range 32 {
			w.KeyBytes[i] = uints.NewU8(key[i])
		}
		for i := range aead.CompactMaxElems {
			w.PlainElems[i] = plainElems[i]
		}
		for i := range poseidon2.TreeDepth {
			w.Siblings[i] = prf.Siblings[i]
		}
		return w
	}

	var circ BlindCapsuleSaleCompactCircuit
	assertSolved(t, &circ, makeValid())

	cases := []struct {
		name   string
		mutate func(w *BlindCapsuleSaleCompactCircuit)
	}{
		{"key_bit_flip", func(w *BlindCapsuleSaleCompactCircuit) { w.KeyBytes[7] = uints.NewU8(key[7] ^ 0x01) }},
		{"swapped_hwrapped_limbs", func(w *BlindCapsuleSaleCompactCircuit) { w.HWrappedLo, w.HWrappedHi = w.HWrappedHi, w.HWrappedLo }},
		{"index_eq_batchSize_oob", func(w *BlindCapsuleSaleCompactCircuit) { w.BatchSize = 2 }},
		{"byteLen_overflow", func(w *BlindCapsuleSaleCompactCircuit) { w.ByteLen = aead.CompactMaxBytes + 1 }},
		{"ciphertext_commit_tamper", func(w *BlindCapsuleSaleCompactCircuit) { w.CiphertextCommit = 42 }},
		{"undistilled_pii_leak", func(w *BlindCapsuleSaleCompactCircuit) { w.Distilled = 0 }},
		{"nonzero_clearance_level", func(w *BlindCapsuleSaleCompactCircuit) { w.Level = 1 }},
		{"units_below_minUnits", func(w *BlindCapsuleSaleCompactCircuit) { w.MinUnits = 13 }},
		{"grade_below_minGrade", func(w *BlindCapsuleSaleCompactCircuit) { w.MinGrade = 4 }},
		{"stale_createdAt", func(w *BlindCapsuleSaleCompactCircuit) { w.MinCreatedAt = 1760000101 }},
		{"ontology_mismatch_when_required", func(w *BlindCapsuleSaleCompactCircuit) { w.WantOntLo = 999 }},
		{"non_boolean_requireOntMatch", func(w *BlindCapsuleSaleCompactCircuit) { w.RequireOntMatch = 2 }},
		{"zero_offerBindHash", func(w *BlindCapsuleSaleCompactCircuit) { w.OfferBindHash = 0 }},
		{"wrong_nonce_rebind", func(w *BlindCapsuleSaleCompactCircuit) { w.NonceFr = 12345 }},
	}
	for _, tc := range cases {
		w := makeValid()
		tc.mutate(w)
		assertUnsolved(t, tc.name, &circ, w)
	}
}

func TestConstraintMutationMatrix_BlindSaleVolumetric(t *testing.T) {
	var key [32]byte
	for i := range key {
		key[i] = byte(0x55 + i)
	}
	salt := [4]byte{4, 3, 2, 1}
	nonce := [16]byte{1, 1, 2, 2, 3, 3, 4, 4, 5, 5, 6, 6, 7, 7, 8, 8}
	// 3 chunks (> 2 * 4,092 bytes)
	plain := make([]byte, aead.CompactMaxBytes*2+500)
	for i := range plain {
		plain[i] = byte('A' + (i % 26))
	}
	vc, err := aead.SealVolumetric(key, salt, nonce, plain)
	if err != nil {
		t.Fatalf("SealVolumetric: %v", err)
	}

	shaLeaf := sha256.Sum256([]byte("sha-leaf-vol"))
	meta := poseidon2.LeafMeta{
		PayloadHash: vc.PlainChunkRoot,
		SHALeaf:     shaLeaf,
		UnitCount:   25,
		Grade:       3,
		Level:       0,
		Distilled:   true,
		CreatedAt:   1760000200,
	}
	zkLeaf := poseidon2.ComputeZKLeaf(meta)
	tree, err := poseidon2.BuildTree([]fr.Element{zkLeaf})
	if err != nil {
		t.Fatalf("BuildTree: %v", err)
	}
	prf, _ := tree.Prove(0)

	hWrapped := keyed.Commitment(key)
	hwLo, hwHi, _ := poseidon2.Bytes32ToLimbs(hWrapped[:])
	shaLo, shaHi, _ := poseidon2.Bytes32ToLimbs(shaLeaf[:])
	offerBind := poseidon2.HashOfferBind("want-vol-mut", "buyer", "seller", nonce, 1000)
	indices, quotients := ComputeVolumetricSampleIndices(
		poseidon2.FrToBigInt(vc.CipherChunkRoot),
		poseidon2.FrToBigInt(offerBind),
		uint64(vc.NumChunks),
	)

	makeValid := func() *BlindCapsuleSaleVolumetricCircuit {
		w := &BlindCapsuleSaleVolumetricCircuit{
			HWrappedLo:      hwLo,
			HWrappedHi:      hwHi,
			ZKRoot:          tree.Root(),
			BatchSize:       1,
			NonceFr:         poseidon2.PackNonce20(salt, nonce),
			NumChunks:       vc.NumChunks,
			CipherChunkRoot: vc.CipherChunkRoot,
			WantOntLo:       0,
			WantOntHi:       0,
			RequireOntMatch: 0,
			MinUnits:        10,
			MinGrade:        2,
			MinCreatedAt:    1760000000,
			OfferBindHash:   offerBind,
			PlainChunkRoot:  vc.PlainChunkRoot,
			SHALeafLo:       shaLo,
			SHALeafHi:       shaHi,
			OntLo:           0,
			OntHi:           0,
			EdgesLo:         0,
			EdgesHi:         0,
			UnitCount:       25,
			Grade:           3,
			Level:           0,
			Distilled:       1,
			CreatedAt:       1760000200,
			Index:           0,
		}
		for i := range 32 {
			w.KeyBytes[i] = uints.NewU8(key[i])
		}
		for i := range poseidon2.TreeDepth {
			w.Siblings[i] = prf.Siblings[i]
		}
		for s := range VolumetricTotalSamples {
			cIdx := indices[s]
			w.SampleIndex[s] = cIdx
			w.SampleQuotient[s] = quotients[s]
			start := int(cIdx) * aead.CompactMaxBytes
			end := min(start+aead.CompactMaxBytes, len(plain))
			chunkPlain := plain[start:end]
			w.SamplePlainLen[s] = len(chunkPlain)
			pe, _ := poseidon2.PackBytes31(chunkPlain, aead.CompactMaxElems)
			for j := range aead.CompactMaxElems {
				w.SamplePlainElems[s][j] = pe[j]
			}
			pPrf, _ := vc.PlainTree.Prove(cIdx)
			cPrf, _ := vc.CipherTree.Prove(cIdx)
			for lvl := range poseidon2.TreeDepth {
				w.SamplePlainSiblings[s][lvl] = pPrf.Siblings[lvl]
				w.SampleCipherSiblings[s][lvl] = cPrf.Siblings[lvl]
			}
		}
		return w
	}

	var circ BlindCapsuleSaleVolumetricCircuit
	assertSolved(t, &circ, makeValid())

	cases := []struct {
		name   string
		mutate func(w *BlindCapsuleSaleVolumetricCircuit)
	}{
		{"header_chunk_not_zero", func(w *BlindCapsuleSaleVolumetricCircuit) { w.SampleIndex[0] = 1 }},
		{"forged_fiat_shamir_quotient", func(w *BlindCapsuleSaleVolumetricCircuit) { w.SampleQuotient[1] = quotients[1] + 1 }},
		{"forged_fiat_shamir_sample_index", func(w *BlindCapsuleSaleVolumetricCircuit) { w.SampleIndex[1] = (indices[1] + 1) % uint64(vc.NumChunks) }},
		{"zero_numChunks", func(w *BlindCapsuleSaleVolumetricCircuit) { w.NumChunks = 0 }},
		{"tampered_cipherChunkRoot", func(w *BlindCapsuleSaleVolumetricCircuit) { w.CipherChunkRoot = 777 }},
		{"key_bit_flip", func(w *BlindCapsuleSaleVolumetricCircuit) { w.KeyBytes[0] = uints.NewU8(key[0] ^ 0x80) }},
	}
	for _, tc := range cases {
		w := makeValid()
		tc.mutate(w)
		assertUnsolved(t, tc.name, &circ, w)
	}
}

func TestConstraintMutationMatrix_MembershipClearance(t *testing.T) {
	auth, err := clearance.GenerateKeyPair()
	if err != nil {
		t.Fatalf("GenerateKeyPair: %v", err)
	}
	holderSecret, err := clearance.SampleHolderSecret()
	if err != nil {
		t.Fatalf("SampleHolderSecret: %v", err)
	}
	holderPt, err := clearance.HolderKeyFromSecret(holderSecret)
	if err != nil {
		t.Fatalf("HolderKeyFromSecret: %v", err)
	}
	cred, err := clearance.Issue(auth, holderPt, "finance-vault", 4, 1800000000)
	if err != nil {
		t.Fatalf("Issue: %v", err)
	}
	payloadHash := poseidon2.HashTagToFr("classified-record")
	shaLeaf := sha256.Sum256([]byte("classified-sha-leaf"))
	meta := poseidon2.LeafMeta{
		PayloadHash: payloadHash,
		SHALeaf:     shaLeaf,
		UnitCount:   2,
		Grade:       3,
		Level:       4,
		Distilled:   true,
		CreatedAt:   1760000000,
	}
	leaf := poseidon2.ComputeZKLeaf(meta)
	tree, _ := poseidon2.BuildTree([]fr.Element{leaf})
	prf, _ := tree.Prove(0)
	shaLo, shaHi, _ := poseidon2.Bytes32ToLimbs(shaLeaf[:])
	queryID := sha256.Sum256([]byte("mut-query-1"))
	qLo, qHi, _ := poseidon2.Bytes32ToLimbs(queryID[:])
	nullifier := clearance.ComputeNullifier(holderSecret, queryID)
	authPubBytes, _ := hex.DecodeString(cred.AuthorityPubHex)
	sigBytes, _ := hex.DecodeString(cred.SigHex)

	makeValid := func() *AnchoredMembershipAndClearanceCircuit {
		w := &AnchoredMembershipAndClearanceCircuit{
			ZKRoot:         tree.Root(),
			BatchSize:      1,
			ShardScopeHash: clearance.ScopeHash("finance-vault"),
			RequiredLevel:  4,          // exact boundary IssuedLevel == RequiredLevel
			NowUnix:        1800000000, // exact boundary NowUnix == ExpiryUnix
			QueryIdLo:      qLo,
			QueryIdHi:      qHi,
			Nullifier:      nullifier,
			PayloadHash:    payloadHash,
			SHALeafLo:      shaLo,
			SHALeafHi:      shaHi,
			OntLo:          0,
			OntHi:          0,
			EdgesLo:        0,
			EdgesHi:        0,
			UnitCount:      2,
			Grade:          3,
			FragLevel:      4,
			Distilled:      1,
			CreatedAt:      1760000000,
			Index:          0,
			HolderSecret:   holderSecret,
			IssuedLevel:    4,
			ExpiryUnix:     1800000000,
		}
		w.AuthorityPub.Assign(tedwards.BN254, authPubBytes)
		w.CredSig.Assign(tedwards.BN254, sigBytes)
		for i := range poseidon2.TreeDepth {
			w.Siblings[i] = prf.Siblings[i]
		}
		return w
	}

	var circ AnchoredMembershipAndClearanceCircuit
	assertSolved(t, &circ, makeValid())

	highFragLeaf := poseidon2.ComputeZKLeaf(poseidon2.LeafMeta{
		PayloadHash: payloadHash,
		SHALeaf:     shaLeaf,
		UnitCount:   2,
		Grade:       3,
		Level:       5,
		Distilled:   true,
		CreatedAt:   1760000000,
	})
	highTree, _ := poseidon2.BuildTree([]fr.Element{highFragLeaf})

	cases := []struct {
		name   string
		mutate func(w *AnchoredMembershipAndClearanceCircuit)
	}{
		{"zero_holder_secret", func(w *AnchoredMembershipAndClearanceCircuit) { w.HolderSecret = 0 }},
		{"level_below_required", func(w *AnchoredMembershipAndClearanceCircuit) { w.RequiredLevel = 5 }},
		{"frag_level_above_issued", func(w *AnchoredMembershipAndClearanceCircuit) {
			w.FragLevel = 5
			w.ZKRoot = highTree.Root()
		}},
		{"expired_by_1_second", func(w *AnchoredMembershipAndClearanceCircuit) { w.NowUnix = 1800000001 }},
		{"wrong_shard_scope", func(w *AnchoredMembershipAndClearanceCircuit) { w.ShardScopeHash = clearance.ScopeHash("other-shard") }},
		{"forged_nullifier", func(w *AnchoredMembershipAndClearanceCircuit) { w.Nullifier = 1 }},
		{"index_eq_batchSize", func(w *AnchoredMembershipAndClearanceCircuit) { w.Index = 1 }},
		{"corrupted_eddsa_sig", func(w *AnchoredMembershipAndClearanceCircuit) {
			badSig := append([]byte(nil), sigBytes...)
			badSig[len(badSig)-1] ^= 0x01
			w.CredSig.Assign(tedwards.BN254, badSig)
		}},
	}
	for _, tc := range cases {
		w := makeValid()
		tc.mutate(w)
		assertUnsolved(t, tc.name, &circ, w)
	}
}

func TestConstraintMutationMatrix_PrivateDerivation(t *testing.T) {
	p1Pred := poseidon2.HashTagToFr("nektar:zk:pred:parent")
	p2Pred := poseidon2.HashTagToFr("nektar:zk:pred:parent")
	headPred := poseidon2.HashTagToFr("nektar:zk:pred:grandparent")
	alice := poseidon2.HashTagToFr("nektar:zk:ent:alice")
	bob := poseidon2.HashTagToFr("nektar:zk:ent:bob")
	carol := poseidon2.HashTagToFr("nektar:zk:ent:carol")

	rule := RuleCommit(headPred, p1Pred, p2Pred, 1) // join rule
	ontRoot, ontSibs := buildDepth12RuleTree([]fr.Element{rule})

	atom1 := AtomCommit(p1Pred, alice, bob)
	atom2 := AtomCommit(p2Pred, bob, carol)
	conc := AtomCommit(headPred, alice, carol)

	leaf1 := poseidon2.ComputeZKLeaf(poseidon2.LeafMeta{PayloadHash: atom1, Level: 2, Distilled: true, CreatedAt: 100})
	leaf2 := poseidon2.ComputeZKLeaf(poseidon2.LeafMeta{PayloadHash: atom2, Level: 3, Distilled: true, CreatedAt: 100})
	tree, _ := poseidon2.BuildTree([]fr.Element{leaf1, leaf2})
	prf1, _ := tree.Prove(0)
	prf2, _ := tree.Prove(1)

	makeValid := func() *PrivateDerivationCircuit {
		w := &PrivateDerivationCircuit{
			ZKRoot:                tree.Root(),
			BatchSize:             2,
			OntologyZKRoot:        ontRoot,
			OntologyRuleCount:     1,
			PolicyHashLo:          11,
			PolicyHashHi:          22,
			ClaimedConclusionAtom: conc,
			MaxAllowedLevel:       3,
			QueryIdLo:             33,
			QueryIdHi:             44,
		}
		for i := range MaxDerivSteps {
			w.StepActive[i] = 0
			w.RuleHeadPred[i] = headPred
			w.RuleBody1Pred[i] = p1Pred
			w.RuleBody2Pred[i] = p2Pred
			w.RuleMode[i] = 1
			w.RuleIndex[i] = 0
			w.P1FromPrior[i] = 0
			w.P1PriorIdx[i] = 0
			w.P1Subj[i] = alice
			w.P1Obj[i] = bob
			w.P1Level[i] = 2
			w.P1SHALeafLo[i] = 0
			w.P1SHALeafHi[i] = 0
			w.P1OntLo[i] = 0
			w.P1OntHi[i] = 0
			w.P1EdgesLo[i] = 0
			w.P1EdgesHi[i] = 0
			w.P1UnitCount[i] = 0
			w.P1Grade[i] = 0
			w.P1Distilled[i] = 1
			w.P1CreatedAt[i] = 100
			w.P1LeafIndex[i] = 0
			w.P2FromPrior[i] = 0
			w.P2PriorIdx[i] = 0
			w.P2Subj[i] = bob
			w.P2Obj[i] = carol
			w.P2Level[i] = 3
			w.P2SHALeafLo[i] = 0
			w.P2SHALeafHi[i] = 0
			w.P2OntLo[i] = 0
			w.P2OntHi[i] = 0
			w.P2EdgesLo[i] = 0
			w.P2EdgesHi[i] = 0
			w.P2UnitCount[i] = 0
			w.P2Grade[i] = 0
			w.P2Distilled[i] = 1
			w.P2CreatedAt[i] = 100
			w.P2LeafIndex[i] = 1
			for l := range OntologyTreeDepth {
				w.RuleSiblings[i][l] = ontSibs[0][l]
			}
			for l := range poseidon2.TreeDepth {
				w.P1Siblings[i][l] = prf1.Siblings[l]
				w.P2Siblings[i][l] = prf2.Siblings[l]
			}
		}
		w.StepActive[0] = 1
		return w
	}

	var circ PrivateDerivationCircuit
	assertSolved(t, &circ, makeValid())

	cases := []struct {
		name   string
		mutate func(w *PrivateDerivationCircuit)
	}{
		{"step0_inactive", func(w *PrivateDerivationCircuit) { w.StepActive[0] = 0 }},
		{"step0_premise_from_prior", func(w *PrivateDerivationCircuit) { w.P1FromPrior[0] = 1 }},
		{"level_escalation_p2", func(w *PrivateDerivationCircuit) { w.MaxAllowedLevel = 2 }},
		{"unauthorized_rule", func(w *PrivateDerivationCircuit) { w.OntologyZKRoot = 999 }},
		{"broken_join_unification", func(w *PrivateDerivationCircuit) { w.P2Subj[0] = alice }},
		{"forged_conclusion", func(w *PrivateDerivationCircuit) { w.ClaimedConclusionAtom = 123 }},
	}
	for _, tc := range cases {
		w := makeValid()
		tc.mutate(w)
		assertUnsolved(t, tc.name, &circ, w)
	}
}

func TestConstraintMutationMatrix_OnChainVerdict(t *testing.T) {
	var key [32]byte
	for i := range key {
		key[i] = byte(0x90 + i)
	}
	hWrapped := keyed.Commitment(key)
	rcptHash := sha256.Sum256([]byte("verdict-rcpt"))
	qID := sha256.Sum256([]byte("verdict-want"))
	sellerPKH := make([]byte, 20)
	for i := range sellerPKH {
		sellerPKH[i] = byte(i + 1)
	}
	stmtHash, err := ComputeVerdictStatementHash(rcptHash, hWrapped, qID, sellerPKH)
	if err != nil {
		t.Fatalf("ComputeVerdictStatementHash: %v", err)
	}
	hwLo, hwHi, _ := poseidon2.Bytes32ToLimbs(hWrapped[:])
	rLo, rHi, _ := poseidon2.Bytes32ToLimbs(rcptHash[:])
	qLo, qHi, _ := poseidon2.Bytes32ToLimbs(qID[:])
	pkhFr, _ := poseidon2.Bytes20ToFr(sellerPKH)

	payloadHash := poseidon2.HashTagToFr("verdict-payload")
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

	makeValid := func() *OnChainVerdictCircuit {
		w := &OnChainVerdictCircuit{
			StatementHash: stmtHash,
			HWrappedLo:    hwLo,
			HWrappedHi:    hwHi,
			ZKRoot:        tree.Root(),
			BatchSize:     1,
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
			w.KeyBytes[i] = uints.NewU8(key[i])
		}
		for i := range poseidon2.TreeDepth {
			w.Siblings[i] = prf.Siblings[i]
		}
		return w
	}

	var circ OnChainVerdictCircuit
	assertSolved(t, &circ, makeValid())

	undistLeaf := poseidon2.ComputeZKLeaf(poseidon2.LeafMeta{
		PayloadHash: payloadHash,
		SHALeaf:     rcptHash,
		UnitCount:   4,
		Grade:       3,
		Level:       0,
		Distilled:   false,
		CreatedAt:   1760000000,
	})
	undistTree, _ := poseidon2.BuildTree([]fr.Element{undistLeaf})

	privLeaf := poseidon2.ComputeZKLeaf(poseidon2.LeafMeta{
		PayloadHash: payloadHash,
		SHALeaf:     rcptHash,
		UnitCount:   4,
		Grade:       3,
		Level:       1,
		Distilled:   true,
		CreatedAt:   1760000000,
	})
	privTree, _ := poseidon2.BuildTree([]fr.Element{privLeaf})

	cases := []struct {
		name   string
		mutate func(w *OnChainVerdictCircuit)
	}{
		{"key_bit_flip", func(w *OnChainVerdictCircuit) { w.KeyBytes[31] = uints.NewU8(key[31] ^ 1) }},
		{"wrong_hWrappedLo", func(w *OnChainVerdictCircuit) { w.HWrappedLo = big.NewInt(1) }},
		{"wrong_hWrappedHi", func(w *OnChainVerdictCircuit) { w.HWrappedHi = big.NewInt(2) }},
		{"wrong_statementHash", func(w *OnChainVerdictCircuit) { w.StatementHash = big.NewInt(3) }},
		{"wrong_sellerPkh", func(w *OnChainVerdictCircuit) { w.SellerPkhFr = big.NewInt(4) }},
		{"wrong_zkRoot", func(w *OnChainVerdictCircuit) { w.ZKRoot = big.NewInt(5) }},
		{"index_eq_batchSize", func(w *OnChainVerdictCircuit) { w.Index = 1 }},
		{"undistilled_leaf", func(w *OnChainVerdictCircuit) {
			w.Distilled = 0
			w.ZKRoot = undistTree.Root()
		}},
		{"nonzero_level", func(w *OnChainVerdictCircuit) {
			w.Level = 1
			w.ZKRoot = privTree.Root()
		}},
	}
	for _, tc := range cases {
		w := makeValid()
		tc.mutate(w)
		assertUnsolved(t, tc.name, &circ, w)
	}
}
