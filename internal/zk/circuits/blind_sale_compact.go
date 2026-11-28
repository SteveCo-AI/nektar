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

// BlindCapsuleSaleCompactCircuit proves in zero knowledge BEFORE the buyer pays 1 sat that:
//  1. Seller knows the 32-byte BRC-369 content scalar k whose SHA256("metanet keyed content commitment v1" || k)
//     equals on-chain DisclosureSale.HWrapped (closing crypto/fair-exchange-mismatch).
//  2. The exact ciphertext committed in OfferAd (CiphertextCommit) is the Poseidon2-Duplex AEAD encryption of
//     PlainElems (<= 4,092 bytes) under (k, NonceFr).
//  3. PlainElems + metadata hash into a ZKLeaf included in the BSV-anchored ZKRoot at Index < BatchSize.
//  4. Fragment metadata satisfies PII-scrubbed (Distilled==1, Level==0), NMU quality (UnitCount>=MinUnits,
//     Grade>=MinGrade), freshness (CreatedAt>=MinCreatedAt), and optional OntologyID match.
//  5. The proof is bound to OfferBindHash (wantId, buyerPub, sellerPub, offerNonce, priceSats).
type BlindCapsuleSaleCompactCircuit struct {
	// --- Public Inputs ---
	HWrappedLo       frontend.Variable `gnark:",public"`
	HWrappedHi       frontend.Variable `gnark:",public"`
	ZKRoot           frontend.Variable `gnark:",public"`
	BatchSize        frontend.Variable `gnark:",public"`
	NonceFr          frontend.Variable `gnark:",public"`
	ByteLen          frontend.Variable `gnark:",public"`
	CiphertextCommit frontend.Variable `gnark:",public"`
	WantOntLo        frontend.Variable `gnark:",public"`
	WantOntHi        frontend.Variable `gnark:",public"`
	RequireOntMatch  frontend.Variable `gnark:",public"`
	MinUnits         frontend.Variable `gnark:",public"`
	MinGrade         frontend.Variable `gnark:",public"`
	MinCreatedAt     frontend.Variable `gnark:",public"`
	OfferBindHash    frontend.Variable `gnark:",public"`

	// --- Private Witnesses ---
	KeyBytes   [32]uints.U8
	PlainElems [aead.CompactMaxElems]frontend.Variable
	SHALeafLo  frontend.Variable
	SHALeafHi  frontend.Variable
	OntLo      frontend.Variable
	OntHi      frontend.Variable
	EdgesLo    frontend.Variable
	EdgesHi    frontend.Variable
	UnitCount  frontend.Variable
	Grade      frontend.Variable
	Level      frontend.Variable
	Distilled  frontend.Variable
	CreatedAt  frontend.Variable
	Index      frontend.Variable
	Siblings   [poseidon2.TreeDepth]frontend.Variable
}

func (c *BlindCapsuleSaleCompactCircuit) Define(api frontend.API) error {
	perm, err := poseidon2.NewCircuitPermutation(api)
	if err != nil {
		return err
	}

	// 1. Bind exact 32-byte BRC-369 content key k to DisclosureSale.HWrapped.
	keyLo, keyHi, err := AssertBRC369KeyCommitment(api, c.KeyBytes, c.HWrappedLo, c.HWrappedHi)
	if err != nil {
		return err
	}

	// 2. Range-check ByteLen <= CompactMaxBytes (4,092 bytes) and verify full-payload Poseidon2-Duplex AEAD encryption.
	_ = bits.ToBinary(api, c.ByteLen, bits.WithNbDigits(13))
	lenCmp := cmp.NewBoundedComparator(api, big.NewInt(aead.CompactMaxBytes), false)
	lenCmp.AssertIsLessEq(c.ByteLen, aead.CompactMaxBytes)

	gotCipherCommit, _ := aead.SealCompactInCircuit(api, perm, keyLo, keyHi, c.NonceFr, c.ByteLen, c.PlainElems)
	api.AssertIsEqual(gotCipherCommit, c.CiphertextCommit)

	// 3. Recompute canonical PayloadHash + ZKLeaf and verify depth-20 inclusion in BSV-anchored ZKRoot.
	payloadIn := make([]frontend.Variable, 0, aead.CompactMaxElems+1)
	payloadIn = append(payloadIn, c.ByteLen)
	payloadIn = append(payloadIn, c.PlainElems[:]...)
	payloadHash := poseidon2.HashInCircuit(api, perm, poseidon2.DomZKLeaf, payloadIn...)

	packMeta := poseidon2.PackLeafMetaInCircuit(api, c.UnitCount, c.Grade, c.Level, c.Distilled, c.CreatedAt)
	zkLeaf := poseidon2.ComputeZKLeafInCircuit(
		api, perm, payloadHash,
		c.SHALeafLo, c.SHALeafHi,
		c.OntLo, c.OntHi,
		c.EdgesLo, c.EdgesHi,
		packMeta,
	)
	poseidon2.VerifyInclusionInCircuit(api, perm, zkLeaf, c.ZKRoot, c.Index, c.BatchSize, c.Siblings)

	// 4. Enforce fail-closed PII/clearance, NMU quality, freshness, and optional ontology gates.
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

	// 5. Bind OfferBindHash into the constraint graph so proof cannot be replayed across offers/wants.
	api.AssertIsDifferent(c.OfferBindHash, 0)
	bindCheck := poseidon2.HashInCircuit(api, perm, poseidon2.DomZKQuery, c.OfferBindHash, c.CiphertextCommit)
	api.AssertIsDifferent(bindCheck, 0)
	return nil
}
