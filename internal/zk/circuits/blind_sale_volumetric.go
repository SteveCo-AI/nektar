package circuits

import (
	"math/big"

	"github.com/consensys/gnark/frontend"
	"github.com/consensys/gnark/std/math/bits"
	"github.com/consensys/gnark/std/math/cmp"
	"github.com/consensys/gnark/std/math/uints"

	"github.com/kryptokrates/nektar/internal/zk/aead"
	"github.com/kryptokrates/nektar/internal/zk/poseidon2"
)

const (
	// VolumetricTotalSamples is chunk 0 (capsule header) + 4 Fiat-Shamir challenged chunks = 5 chunks total.
	VolumetricTotalSamples = 1 + aead.VolumetricSampleCount
)

// BlindCapsuleSaleVolumetricCircuit proves for multi-MB (> 4,092 byte) CHIRP capsules that:
//  1. Seller knows BRC-369 content key k matching DisclosureSale.HWrapped.
//  2. PlainChunkRoot + fragment metadata form a ZKLeaf included in BSV-anchored ZKRoot at Index < BatchSize.
//  3. Fragment satisfies Distilled==1, Level==0, MinUnits, MinGrade, MinCreatedAt, and optional OntologyID match.
//  4. Chunk 0 (capsule header) PLUS 4 Fiat-Shamir-challenged chunks (derived deterministically in-circuit from
//     Poseidon2(DomZKChunk, CipherChunkRoot, OfferBindHash, s) mod NumChunks with sound quotient/remainder constraints)
//     all encrypt cleanly under (k, DeriveChunkNonce(NonceFr, chunkIdx)) and belong to BOTH PlainChunkRoot and CipherChunkRoot.
type BlindCapsuleSaleVolumetricCircuit struct {
	// --- Public Inputs ---
	HWrappedLo      frontend.Variable `gnark:",public"`
	HWrappedHi      frontend.Variable `gnark:",public"`
	ZKRoot          frontend.Variable `gnark:",public"`
	BatchSize       frontend.Variable `gnark:",public"`
	NonceFr         frontend.Variable `gnark:",public"`
	NumChunks       frontend.Variable `gnark:",public"`
	CipherChunkRoot frontend.Variable `gnark:",public"`
	WantOntLo       frontend.Variable `gnark:",public"`
	WantOntHi       frontend.Variable `gnark:",public"`
	RequireOntMatch frontend.Variable `gnark:",public"`
	MinUnits        frontend.Variable `gnark:",public"`
	MinGrade        frontend.Variable `gnark:",public"`
	MinCreatedAt    frontend.Variable `gnark:",public"`
	OfferBindHash   frontend.Variable `gnark:",public"`

	// --- Private Witnesses ---
	KeyBytes       [32]uints.U8
	PlainChunkRoot frontend.Variable
	SHALeafLo      frontend.Variable
	SHALeafHi      frontend.Variable
	OntLo          frontend.Variable
	OntHi          frontend.Variable
	EdgesLo        frontend.Variable
	EdgesHi        frontend.Variable
	UnitCount      frontend.Variable
	Grade          frontend.Variable
	Level          frontend.Variable
	Distilled      frontend.Variable
	CreatedAt      frontend.Variable
	Index          frontend.Variable
	Siblings       [poseidon2.TreeDepth]frontend.Variable

	// Sampled chunks (slot 0 = chunk 0 header; slots 1..4 = Fiat-Shamir challenged chunks).
	SampleIndex          [VolumetricTotalSamples]frontend.Variable
	SampleQuotient       [VolumetricTotalSamples]frontend.Variable
	SamplePlainLen       [VolumetricTotalSamples]frontend.Variable
	SamplePlainElems     [VolumetricTotalSamples][aead.CompactMaxElems]frontend.Variable
	SamplePlainSiblings  [VolumetricTotalSamples][poseidon2.TreeDepth]frontend.Variable
	SampleCipherSiblings [VolumetricTotalSamples][poseidon2.TreeDepth]frontend.Variable
}

func (c *BlindCapsuleSaleVolumetricCircuit) Define(api frontend.API) error {
	perm, err := poseidon2.NewCircuitPermutation(api)
	if err != nil {
		return err
	}

	// 1. Bind exact 32-byte BRC-369 content key k to DisclosureSale.HWrapped.
	keyLo, keyHi, err := AssertBRC369KeyCommitment(api, c.KeyBytes, c.HWrappedLo, c.HWrappedHi)
	if err != nil {
		return err
	}

	// 2. Verify PlainChunkRoot + metadata -> ZKLeaf ∈ ZKRoot.
	packMeta := poseidon2.PackLeafMetaInCircuit(api, c.UnitCount, c.Grade, c.Level, c.Distilled, c.CreatedAt)
	zkLeaf := poseidon2.ComputeZKLeafInCircuit(
		api, perm, c.PlainChunkRoot,
		c.SHALeafLo, c.SHALeafHi,
		c.OntLo, c.OntHi,
		c.EdgesLo, c.EdgesHi,
		packMeta,
	)
	poseidon2.VerifyInclusionInCircuit(api, perm, zkLeaf, c.ZKRoot, c.Index, c.BatchSize, c.Siblings)

	// 3. Quality, freshness & PII gates.
	api.AssertIsEqual(c.Distilled, 1)
	api.AssertIsEqual(c.Level, 0)

	_ = bits.ToBinary(api, c.MinUnits, bits.WithNbDigits(32))
	cmp32 := cmp.NewBoundedComparator(api, new(big.Int).SetUint64((1<<32)-1), false)
	cmp32.AssertIsLessEq(c.MinUnits, c.UnitCount)

	_ = bits.ToBinary(api, c.MinGrade, bits.WithNbDigits(8))
	cmp8 := cmp.NewBoundedComparator(api, big.NewInt(255), false)
	cmp8.AssertIsLessEq(c.MinGrade, c.Grade)

	_ = bits.ToBinary(api, c.MinCreatedAt, bits.WithNbDigits(64))
	cmp64 := cmp.NewBoundedComparator(api, new(big.Int).SetUint64(^uint64(0)), false)
	cmp64.AssertIsLessEq(c.MinCreatedAt, c.CreatedAt)

	api.AssertIsBoolean(c.RequireOntMatch)
	api.AssertIsEqual(api.Mul(c.RequireOntMatch, api.Sub(c.OntLo, c.WantOntLo)), 0)
	api.AssertIsEqual(api.Mul(c.RequireOntMatch, api.Sub(c.OntHi, c.WantOntHi)), 0)
	api.AssertIsDifferent(c.OfferBindHash, 0)

	// 4. Range-check 1 <= NumChunks <= MaxTreeLeaves.
	_ = bits.ToBinary(api, c.NumChunks, bits.WithNbDigits(poseidon2.TreeDepth+1))
	chunkCntCmp := cmp.NewBoundedComparator(api, big.NewInt(poseidon2.MaxTreeLeaves), false)
	chunkCntCmp.AssertIsLessEq(1, c.NumChunks)
	chunkCntCmp.AssertIsLessEq(c.NumChunks, poseidon2.MaxTreeLeaves)
	lenCmp := cmp.NewBoundedComparator(api, big.NewInt(aead.CompactMaxBytes), false)

	// 5. Verify chunk 0 (capsule header) + 4 Fiat-Shamir challenged chunks.
	for s := 0; s < VolumetricTotalSamples; s++ {
		if s == 0 {
			api.AssertIsEqual(c.SampleIndex[0], 0)
		} else {
			// Sound Fiat-Shamir index derivation: low 64 bits of challenge == SampleQuotient * NumChunks + SampleIndex,
			// with 0 <= SampleIndex < NumChunks and SampleQuotient < 2^64 (eliminates modulo-r overflow).
			ch := poseidon2.HashInCircuit(api, perm, poseidon2.DomZKChunk, c.CipherChunkRoot, c.OfferBindHash, s)
			chBits := bits.ToBinary(api, ch)
			low64 := bits.FromBinary(api, chBits[:64])
			_ = bits.ToBinary(api, c.SampleQuotient[s], bits.WithNbDigits(64))
			_ = bits.ToBinary(api, c.SampleIndex[s], bits.WithNbDigits(poseidon2.TreeDepth))
			chunkCntCmp.AssertIsLess(c.SampleIndex[s], c.NumChunks)
			api.AssertIsEqual(api.Add(api.Mul(c.SampleQuotient[s], c.NumChunks), c.SampleIndex[s]), low64)
		}

		_ = bits.ToBinary(api, c.SamplePlainLen[s], bits.WithNbDigits(13))
		lenCmp.AssertIsLessEq(c.SamplePlainLen[s], aead.CompactMaxBytes)

		chunkNonce := aead.DeriveChunkNonceInCircuit(perm, api, c.NonceFr, c.SampleIndex[s])
		cipherHash, _ := aead.SealCompactInCircuit(api, perm, keyLo, keyHi, chunkNonce, c.SamplePlainLen[s], c.SamplePlainElems[s])

		plainIn := make([]frontend.Variable, 0, aead.CompactMaxElems+1)
		plainIn = append(plainIn, c.SamplePlainLen[s])
		plainIn = append(plainIn, c.SamplePlainElems[s][:]...)
		plainHash := poseidon2.HashInCircuit(api, perm, poseidon2.DomZKChunk, plainIn...)

		poseidon2.VerifyInclusionInCircuit(api, perm, plainHash, c.PlainChunkRoot, c.SampleIndex[s], c.NumChunks, c.SamplePlainSiblings[s])
		poseidon2.VerifyInclusionInCircuit(api, perm, cipherHash, c.CipherChunkRoot, c.SampleIndex[s], c.NumChunks, c.SampleCipherSiblings[s])
	}
	return nil
}

// ComputeVolumetricSampleIndices computes the exact deterministic host-side (index, quotient) pairs
// matching BlindCapsuleSaleVolumetricCircuit's in-circuit Fiat-Shamir challenge derivation.
func ComputeVolumetricSampleIndices(cipherChunkRoot, offerBindHash *big.Int, numChunks uint64) (indices [VolumetricTotalSamples]uint64, quotients [VolumetricTotalSamples]uint64) {
	indices[0] = 0
	quotients[0] = 0
	cr := poseidon2.HashTagToFr("")
	ob := poseidon2.HashTagToFr("")
	sf := poseidon2.HashTagToFr("")
	cr.SetBigInt(cipherChunkRoot)
	ob.SetBigInt(offerBindHash)
	mask64 := new(big.Int).Sub(new(big.Int).Lsh(big.NewInt(1), 64), big.NewInt(1))
	for s := 1; s < VolumetricTotalSamples; s++ {
		sf.SetUint64(uint64(s))
		ch := poseidon2.Hash(poseidon2.DomZKChunk, cr, ob, sf)
		chBig := poseidon2.FrToBigInt(ch)
		low64 := new(big.Int).And(chBig, mask64).Uint64()
		indices[s] = low64 % numChunks
		quotients[s] = low64 / numChunks
	}
	return indices, quotients
}
