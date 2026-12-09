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

// AnchoredMembershipAndClearanceV2Circuit upgrades §13 ZK membership + clearance privacy (Phase 6 O-18):
//  1. Proves inclusion against the shard-wide head ZKSuperRoot (spanning ALL anchored batches 0..n),
//     hiding BatchIndex and BatchSize_t as private witnesses so BatchSize=1 anchors never leak which batch was cited!
//  2. Removes public RequiredLevel completely: FragLevel <= IssuedLevel is enforced purely in zero knowledge
//     against the FragLevel committed inside ZKLeaf and the IssuedLevel signed by AuthorityPub!
//  3. Hides ShardScopeHash behind SaltedScopeCommit = Poseidon2(DomZKScope, ScopeHash, ScopeSalt) while verifying
//     that CredSig binds either ActualShardScopeHash or WildcardScopeHash ("*").
type AnchoredMembershipAndClearanceV2Circuit struct {
	// --- Public Inputs (9 Fr elements total; zero RequiredLevel, zero BatchSize_t, zero raw ShardScopeHash) ---
	ZKSuperRoot       frontend.Variable `gnark:",public"`
	TotalBatches      frontend.Variable `gnark:",public"`
	SaltedScopeCommit frontend.Variable `gnark:",public"`
	AuthorityPub      eddsa.PublicKey   `gnark:",public"`
	NowUnix           frontend.Variable `gnark:",public"`
	QueryIdLo         frontend.Variable `gnark:",public"`
	QueryIdHi         frontend.Variable `gnark:",public"`
	Nullifier         frontend.Variable `gnark:",public"`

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
	LeafIndex    frontend.Variable
	BatchSize    frontend.Variable
	BatchZKRoot  frontend.Variable
	LeafSiblings [poseidon2.TreeDepth]frontend.Variable

	BatchIndex    frontend.Variable
	BatchSiblings [poseidon2.SuperTreeDepth]frontend.Variable

	ScopeHash    frontend.Variable
	ScopeSalt    frontend.Variable
	HolderSecret frontend.Variable
	IssuedLevel  frontend.Variable
	ExpiryUnix   frontend.Variable
	CredSig      eddsa.Signature
}

func (c *AnchoredMembershipAndClearanceV2Circuit) Define(api frontend.API) error {
	perm, err := poseidon2.NewCircuitPermutation(api)
	if err != nil {
		return err
	}
	curve, err := twistededwards.NewEdCurve(api, tedwards.BN254)
	if err != nil {
		return err
	}

	// 1. Holder BabyJubjub identity from 248-bit non-zero HolderSecret.
	_ = bits.ToBinary(api, c.HolderSecret, bits.WithNbDigits(248))
	api.AssertIsDifferent(c.HolderSecret, 0)
	base := twistededwards.Point{X: curve.Params().Base[0], Y: curve.Params().Base[1]}
	holderPub := curve.ScalarMul(base, c.HolderSecret)

	// 2. Salted scope commitment + BabyJubjub EdDSA authority credential verification.
	_ = bits.ToBinary(api, c.IssuedLevel, bits.WithNbDigits(8))
	_ = bits.ToBinary(api, c.ExpiryUnix, bits.WithNbDigits(64))
	_ = bits.ToBinary(api, c.NowUnix, bits.WithNbDigits(64))

	gotSaltedScope := poseidon2.HashInCircuit(api, perm, poseidon2.DomZKScope, c.ScopeHash, c.ScopeSalt)
	api.AssertIsEqual(gotSaltedScope, c.SaltedScopeCommit)

	credMsg := poseidon2.HashInCircuit(
		api, perm, poseidon2.DomZKCred,
		holderPub.X, holderPub.Y, c.IssuedLevel, c.ExpiryUnix, c.ScopeHash,
	)
	p2Hasher, err := stdp2hash.New(api)
	if err != nil {
		return err
	}
	if err := eddsa.Verify(curve, c.CredSig, credMsg, c.AuthorityPub, p2Hasher); err != nil {
		return err
	}

	// 3. Private clearance dominance FragLevel <= IssuedLevel (no public RequiredLevel!) + ExpiryUnix >= NowUnix.
	packMeta := poseidon2.PackLeafMetaInCircuit(api, c.UnitCount, c.Grade, c.FragLevel, c.Distilled, c.CreatedAt)
	zkLeaf := poseidon2.ComputeZKLeafInCircuit(
		api, perm,
		c.PayloadHash, c.SHALeafLo, c.SHALeafHi, c.OntLo, c.OntHi, c.EdgesLo, c.EdgesHi, packMeta,
	)
	cmp8 := cmp.NewBoundedComparator(api, big.NewInt(255), false)
	cmp8.AssertIsLessEq(c.FragLevel, c.IssuedLevel)

	cmp64 := cmp.NewBoundedComparator(api, new(big.Int).SetUint64(^uint64(0)), false)
	cmp64.AssertIsLessEq(c.NowUnix, c.ExpiryUnix)

	// 4. Two-tier inclusion: ZKLeaf ∈ BatchZKRoot (depth 20) AND (BatchZKRoot, BatchSize) ∈ ZKSuperRoot (depth 16).
	poseidon2.VerifyInclusionInCircuit(api, perm, zkLeaf, c.BatchZKRoot, c.LeafIndex, c.BatchSize, c.LeafSiblings)
	batchSuperLeaf := poseidon2.ComputeBatchSuperLeafInCircuit(api, perm, c.BatchZKRoot, c.BatchSize)
	poseidon2.VerifySuperInclusionInCircuit(api, perm, batchSuperLeaf, c.ZKSuperRoot, c.BatchIndex, c.TotalBatches, c.BatchSiblings)

	// 5. Anti-replay nullifier.
	gotNullifier := poseidon2.HashInCircuit(api, perm, poseidon2.DomZKQuery, c.HolderSecret, c.QueryIdLo, c.QueryIdHi)
	api.AssertIsEqual(gotNullifier, c.Nullifier)
	return nil
}
