package circuits

import (
	"math/big"

	tedwards "github.com/consensys/gnark-crypto/ecc/twistededwards"
	"github.com/consensys/gnark/frontend"
	"github.com/consensys/gnark/std/algebra/native/twistededwards"
	stdp2hash "github.com/consensys/gnark/std/hash/poseidon2"
	"github.com/consensys/gnark/std/math/bits"
	"github.com/consensys/gnark/std/math/cmp"
	"github.com/consensys/gnark/std/signature/eddsa"

	"github.com/kryptokrates/nektar/internal/zk/poseidon2"
)

// AnchoredMembershipAndClearanceCircuit unifies legacy Wright §13 STARK membership and Bulletproof clearance
// into a single ~18k-constraint (<50 ms) BN254 PLONK circuit.
//
// Proves without revealing which fragment, holder identity, or exact clearance level that:
//  1. Prover knows HolderSecret deriving HolderPub = [HolderSecret]*G on BabyJubjub.
//  2. Trusted AuthorityPub signed (HolderPub, IssuedLevel, ExpiryUnix, ShardScopeHash) via BabyJubjub EdDSA.
//  3. IssuedLevel >= RequiredLevel AND ExpiryUnix >= NowUnix (bit-range checked).
//  4. Secret ZKLeaf is included in BSV-anchored ZKRoot at Index < BatchSize.
//  5. Nullifier == Poseidon2(DomZKQuery, HolderSecret, QueryIdLo, QueryIdHi) prevents replay.
type AnchoredMembershipAndClearanceCircuit struct {
	// --- Public Inputs ---
	ZKRoot         frontend.Variable `gnark:",public"`
	BatchSize      frontend.Variable `gnark:",public"`
	ShardScopeHash frontend.Variable `gnark:",public"`
	AuthorityPub   eddsa.PublicKey   `gnark:",public"`
	RequiredLevel  frontend.Variable `gnark:",public"`
	NowUnix        frontend.Variable `gnark:",public"`
	QueryIdLo      frontend.Variable `gnark:",public"`
	QueryIdHi      frontend.Variable `gnark:",public"`
	Nullifier      frontend.Variable `gnark:",public"`

	// --- Private Witnesses ---
	PayloadHash  frontend.Variable
	SHALeafLo    frontend.Variable
	SHALeafHi    frontend.Variable
	OntLo        frontend.Variable
	OntHi        frontend.Variable
	EdgesLo      frontend.Variable
	EdgesHi      frontend.Variable
	UnitCount    frontend.Variable
	Grade        frontend.Variable
	FragLevel    frontend.Variable
	Distilled    frontend.Variable
	CreatedAt    frontend.Variable
	Index        frontend.Variable
	Siblings     [poseidon2.TreeDepth]frontend.Variable
	HolderSecret frontend.Variable
	IssuedLevel  frontend.Variable
	ExpiryUnix   frontend.Variable
	CredSig      eddsa.Signature
}

func (c *AnchoredMembershipAndClearanceCircuit) Define(api frontend.API) error {
	perm, err := poseidon2.NewCircuitPermutation(api)
	if err != nil {
		return err
	}
	curve, err := twistededwards.NewEdCurve(api, tedwards.BN254)
	if err != nil {
		return err
	}

	// 1. Derive holder public key from HolderSecret (248-bit non-zero scalar).
	_ = bits.ToBinary(api, c.HolderSecret, bits.WithNbDigits(248))
	api.AssertIsDifferent(c.HolderSecret, 0)
	base := twistededwards.Point{
		X: curve.Params().Base[0],
		Y: curve.Params().Base[1],
	}
	holderPub := curve.ScalarMul(base, c.HolderSecret)

	// 2. Verify trusted authority BabyJubjub EdDSA signature over credential commitment.
	_ = bits.ToBinary(api, c.IssuedLevel, bits.WithNbDigits(8))
	_ = bits.ToBinary(api, c.RequiredLevel, bits.WithNbDigits(8))
	_ = bits.ToBinary(api, c.ExpiryUnix, bits.WithNbDigits(64))
	_ = bits.ToBinary(api, c.NowUnix, bits.WithNbDigits(64))

	credMsg := poseidon2.HashInCircuit(
		api, perm, poseidon2.DomZKCred,
		holderPub.X, holderPub.Y, c.IssuedLevel, c.ExpiryUnix, c.ShardScopeHash,
	)
	p2Hasher, err := stdp2hash.New(api)
	if err != nil {
		return err
	}
	if err := eddsa.Verify(curve, c.CredSig, credMsg, c.AuthorityPub, p2Hasher); err != nil {
		return err
	}

	// 3. Recompute canonical ZKLeaf and enforce BOTH RequiredLevel <= IssuedLevel AND FragLevel <= IssuedLevel.
	packMeta := poseidon2.PackLeafMetaInCircuit(api, c.UnitCount, c.Grade, c.FragLevel, c.Distilled, c.CreatedAt)
	zkLeaf := poseidon2.ComputeZKLeafInCircuit(
		api, perm,
		c.PayloadHash,
		c.SHALeafLo, c.SHALeafHi,
		c.OntLo, c.OntHi,
		c.EdgesLo, c.EdgesHi,
		packMeta,
	)

	cmp8 := cmp.NewBoundedComparator(api, big.NewInt(255), false)
	cmp8.AssertIsLessEq(c.RequiredLevel, c.IssuedLevel)
	cmp8.AssertIsLessEq(c.FragLevel, c.IssuedLevel)

	cmp64 := cmp.NewBoundedComparator(api, new(big.Int).SetUint64(^uint64(0)), false)
	cmp64.AssertIsLessEq(c.NowUnix, c.ExpiryUnix)

	// 4. Anchored ZKLeaf inclusion in BSV-anchored ZKRoot (with 0 <= Index < BatchSize).
	poseidon2.VerifyInclusionInCircuit(api, perm, zkLeaf, c.ZKRoot, c.Index, c.BatchSize, c.Siblings)

	// 5. Single-use anti-replay nullifier bound to (HolderSecret, QueryId).
	gotNullifier := poseidon2.HashInCircuit(api, perm, poseidon2.DomZKQuery, c.HolderSecret, c.QueryIdLo, c.QueryIdHi)
	api.AssertIsEqual(gotNullifier, c.Nullifier)
	return nil
}
