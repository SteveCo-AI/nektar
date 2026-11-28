package circuits

import (
	"bytes"
	"crypto/rand"
	"crypto/sha256"
	"testing"

	"github.com/consensys/gnark-crypto/ecc"
	"github.com/consensys/gnark-crypto/ecc/bn254/fr"
	"github.com/consensys/gnark/backend"
	"github.com/consensys/gnark/std/math/uints"
	"github.com/consensys/gnark/test"
	"github.com/lightwebinc/bcommon/keyed"

	"github.com/kryptokrates/nektar/internal/zk/aead"
	"github.com/kryptokrates/nektar/internal/zk/poseidon2"
)

func TestBlindCapsuleSaleCompactSoundness(t *testing.T) {
	assert := test.NewAssert(t)
	k, err := keyed.SampleKey(rand.Reader)
	if err != nil {
		t.Fatalf("SampleKey: %v", err)
	}
	salt, err := keyed.SampleSalt(rand.Reader)
	if err != nil {
		t.Fatalf("SampleSalt: %v", err)
	}
	var offerNonce [16]byte
	_, _ = rand.Read(offerNonce[:])

	plaintext := []byte("NMU-1 Grade A: BSV Chronicle upgrade preserves OP_PUSH_TX + 64-bit arithmetic.")
	ct, err := aead.SealCompact(k, salt, offerNonce, plaintext)
	if err != nil {
		t.Fatalf("SealCompact: %v", err)
	}
	hWrapped := keyed.Commitment(k)
	hwLo, hwHi, _ := poseidon2.Bytes32ToLimbs(hWrapped[:])

	plainElems, _ := poseidon2.PackBytes31(plaintext, aead.CompactMaxElems)
	var lenFr fr.Element
	lenFr.SetUint64(uint64(len(plaintext)))
	payloadHash := poseidon2.Hash(poseidon2.DomZKLeaf, append([]fr.Element{lenFr}, plainElems...)...)

	shaLeaf := sha256.Sum256(plaintext)
	ontID := sha256.Sum256([]byte("ont-bsv-protocol"))
	edgesRoot := sha256.Sum256([]byte("edges-root-1"))
	meta := poseidon2.LeafMeta{
		PayloadHash: payloadHash,
		SHALeaf:     shaLeaf,
		OntologyID:  ontID,
		EdgesRoot:   edgesRoot,
		UnitCount:   42,
		Grade:       poseidon2.GradeToUint8("A"),
		Level:       0,
		Distilled:   true,
		CreatedAt:   1760000000,
	}
	zkLeaf := poseidon2.ComputeZKLeaf(meta)
	tree, err := poseidon2.BuildTree([]fr.Element{poseidon2.HashTagToFr("dummy"), zkLeaf, poseidon2.HashTagToFr("dummy2")})
	if err != nil {
		t.Fatalf("BuildTree: %v", err)
	}
	prf, err := tree.Prove(1)
	if err != nil {
		t.Fatalf("Prove: %v", err)
	}

	shaLo, shaHi, _ := poseidon2.Bytes32ToLimbs(shaLeaf[:])
	ontLo, ontHi, _ := poseidon2.Bytes32ToLimbs(ontID[:])
	edgLo, edgHi, _ := poseidon2.Bytes32ToLimbs(edgesRoot[:])
	offerBind := poseidon2.HashOfferBind("want-1", "02buyer", "03seller", offerNonce, 500)

	var circuit BlindCapsuleSaleCompactCircuit
	w := &BlindCapsuleSaleCompactCircuit{
		HWrappedLo:       hwLo,
		HWrappedHi:       hwHi,
		ZKRoot:           tree.Root(),
		BatchSize:        tree.Size(),
		NonceFr:          poseidon2.PackNonce20(salt, offerNonce),
		ByteLen:          len(plaintext),
		CiphertextCommit: ct.Commit,
		WantOntLo:        ontLo,
		WantOntHi:        ontHi,
		RequireOntMatch:  1,
		MinUnits:         20,
		MinGrade:         poseidon2.GradeToUint8("B"),
		MinCreatedAt:     1750000000,
		OfferBindHash:    offerBind,
		SHALeafLo:        shaLo,
		SHALeafHi:        shaHi,
		OntLo:            ontLo,
		OntHi:            ontHi,
		EdgesLo:          edgLo,
		EdgesHi:          edgHi,
		UnitCount:        42,
		Grade:            poseidon2.GradeToUint8("A"),
		Level:            0,
		Distilled:        1,
		CreatedAt:        1760000000,
		Index:            1,
	}
	for i := 0; i < 32; i++ {
		w.KeyBytes[i] = uints.NewU8(k[i])
	}
	for i := 0; i < aead.CompactMaxElems; i++ {
		w.PlainElems[i] = plainElems[i]
	}
	for i := 0; i < poseidon2.TreeDepth; i++ {
		w.Siblings[i] = prf.Siblings[i]
	}

	// Valid witness must pass BN254 PLONK!
	assert.ProverSucceeded(&circuit, w, test.WithCurves(ecc.BN254), test.WithBackends(backend.PLONK))

	// Adversarial 1: Seller tries to sell junk ciphertext under valid k (closes crypto/fair-exchange-mismatch!).
	badJunk := *w
	badJunk.CiphertextCommit = poseidon2.HashTagToFr("junk-ciphertext")
	assert.ProverFailed(&circuit, &badJunk, test.WithCurves(ecc.BN254), test.WithBackends(backend.PLONK))

	// Adversarial 2: Seller lies about grade (Grade B < MinGrade S).
	badGrade := *w
	badGrade.MinGrade = poseidon2.GradeToUint8("S")
	assert.ProverFailed(&circuit, &badGrade, test.WithCurves(ecc.BN254), test.WithBackends(backend.PLONK))

	// Adversarial 3: Seller tries to sell undistilled (unscrubbed) private fragment!
	badPII := *w
	badPII.Distilled = 0
	assert.ProverFailed(&circuit, &badPII, test.WithCurves(ecc.BN254), test.WithBackends(backend.PLONK))

	// Adversarial 4: Seller substitutes wrong ontology when RequireOntMatch == 1.
	badOnt := *w
	badOnt.WantOntLo = 12345
	assert.ProverFailed(&circuit, &badOnt, test.WithCurves(ecc.BN254), test.WithBackends(backend.PLONK))

	// Adversarial 5: Seller attempts out-of-bounds index >= BatchSize.
	badIdx := *w
	badIdx.BatchSize = 1
	assert.ProverFailed(&circuit, &badIdx, test.WithCurves(ecc.BN254), test.WithBackends(backend.PLONK))
}

func TestBlindCapsuleSaleVolumetricSoundness(t *testing.T) {
	assert := test.NewAssert(t)
	k, _ := keyed.SampleKey(rand.Reader)
	salt, _ := keyed.SampleSalt(rand.Reader)
	var offerNonce [16]byte
	_, _ = rand.Read(offerNonce[:])

	bigPlain := bytes.Repeat([]byte("Large-Nektar-Memory-Capsule-Payload-Data-"), 300) // ~12.3 KiB -> 4 chunks
	vc, err := aead.SealVolumetric(k, salt, offerNonce, bigPlain)
	if err != nil {
		t.Fatalf("SealVolumetric: %v", err)
	}
	hWrapped := keyed.Commitment(k)
	hwLo, hwHi, _ := poseidon2.Bytes32ToLimbs(hWrapped[:])

	shaLeaf := sha256.Sum256(bigPlain)
	ontID := sha256.Sum256([]byte("ont-volumetric"))
	edgesRoot := sha256.Sum256([]byte("edges-vol"))
	meta := poseidon2.LeafMeta{
		PayloadHash: vc.PlainChunkRoot,
		SHALeaf:     shaLeaf,
		OntologyID:  ontID,
		EdgesRoot:   edgesRoot,
		UnitCount:   100,
		Grade:       poseidon2.GradeToUint8("A"),
		Level:       0,
		Distilled:   true,
		CreatedAt:   1760000100,
	}
	zkLeaf := poseidon2.ComputeZKLeaf(meta)
	tree, err := poseidon2.BuildTree([]fr.Element{zkLeaf})
	if err != nil {
		t.Fatalf("BuildTree: %v", err)
	}
	prf, _ := tree.Prove(0)

	shaLo, shaHi, _ := poseidon2.Bytes32ToLimbs(shaLeaf[:])
	ontLo, ontHi, _ := poseidon2.Bytes32ToLimbs(ontID[:])
	edgLo, edgHi, _ := poseidon2.Bytes32ToLimbs(edgesRoot[:])
	offerBind := poseidon2.HashOfferBind("want-vol", "02buyer", "03seller", offerNonce, 2500)

	indices, quotients := ComputeVolumetricSampleIndices(
		poseidon2.FrToBigInt(vc.CipherChunkRoot),
		poseidon2.FrToBigInt(offerBind),
		uint64(vc.NumChunks),
	)

	var circuit BlindCapsuleSaleVolumetricCircuit
	w := &BlindCapsuleSaleVolumetricCircuit{
		HWrappedLo:      hwLo,
		HWrappedHi:      hwHi,
		ZKRoot:          tree.Root(),
		BatchSize:       tree.Size(),
		NonceFr:         poseidon2.PackNonce20(salt, offerNonce),
		NumChunks:       vc.NumChunks,
		CipherChunkRoot: vc.CipherChunkRoot,
		WantOntLo:       ontLo,
		WantOntHi:       ontHi,
		RequireOntMatch: 1,
		MinUnits:        50,
		MinGrade:        poseidon2.GradeToUint8("B"),
		MinCreatedAt:    1750000000,
		OfferBindHash:   offerBind,
		PlainChunkRoot:  vc.PlainChunkRoot,
		SHALeafLo:       shaLo,
		SHALeafHi:       shaHi,
		OntLo:           ontLo,
		OntHi:           ontHi,
		EdgesLo:         edgLo,
		EdgesHi:         edgHi,
		UnitCount:       100,
		Grade:           poseidon2.GradeToUint8("A"),
		Level:           0,
		Distilled:       1,
		CreatedAt:       1760000100,
		Index:           0,
	}
	for i := 0; i < 32; i++ {
		w.KeyBytes[i] = uints.NewU8(k[i])
	}
	for i := 0; i < poseidon2.TreeDepth; i++ {
		w.Siblings[i] = prf.Siblings[i]
	}
	for s := 0; s < VolumetricTotalSamples; s++ {
		cIdx := indices[s]
		w.SampleIndex[s] = cIdx
		w.SampleQuotient[s] = quotients[s]
		start := int(cIdx) * aead.CompactMaxBytes
		end := start + aead.CompactMaxBytes
		if end > len(bigPlain) {
			end = len(bigPlain)
		}
		chunkPlain := bigPlain[start:end]
		w.SamplePlainLen[s] = len(chunkPlain)
		elems, _ := poseidon2.PackBytes31(chunkPlain, aead.CompactMaxElems)
		for j := 0; j < aead.CompactMaxElems; j++ {
			w.SamplePlainElems[s][j] = elems[j]
		}
		pPrf, _ := vc.PlainTree.Prove(cIdx)
		cPrf, _ := vc.CipherTree.Prove(cIdx)
		for lvl := 0; lvl < poseidon2.TreeDepth; lvl++ {
			w.SamplePlainSiblings[s][lvl] = pPrf.Siblings[lvl]
			w.SampleCipherSiblings[s][lvl] = cPrf.Siblings[lvl]
		}
	}

	assert.SolvingSucceeded(&circuit, w, test.WithCurves(ecc.BN254))

	// Forging sample index (trying to dodge Fiat-Shamir challenged chunk) must fail!
	badSample := *w
	badSample.SampleIndex[1] = 0
	assert.SolvingFailed(&circuit, &badSample, test.WithCurves(ecc.BN254))
}
