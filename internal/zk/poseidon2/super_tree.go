package poseidon2

import (
	"errors"
	"fmt"
	"math/big"
	"sync"

	"github.com/consensys/gnark-crypto/ecc/bn254/fr"
	"github.com/consensys/gnark/frontend"
	"github.com/consensys/gnark/std/math/bits"
	"github.com/consensys/gnark/std/math/cmp"
	stdp2 "github.com/consensys/gnark/std/permutation/poseidon2"
)

const (
	// SuperTreeDepth is the fixed depth of the shard-wide batch ZK accumulator tree (2^16 = 65,536 batches/shard).
	SuperTreeDepth = 16
	// MaxSuperBatches is 2^SuperTreeDepth.
	MaxSuperBatches = 1 << SuperTreeDepth
)

var (
	superZeroOnce   sync.Once
	superZeroHashes [SuperTreeDepth + 1]fr.Element
)

// SuperZeroHashes returns precomputed canonical empty-subtree hashes for levels 0..SuperTreeDepth.
func SuperZeroHashes() [SuperTreeDepth + 1]fr.Element {
	superZeroOnce.Do(func() {
		superZeroHashes[0] = Hash(DomZKBatch, fr.Element{})
		for lvl := 1; lvl <= SuperTreeDepth; lvl++ {
			superZeroHashes[lvl] = HashPair(superZeroHashes[lvl-1], superZeroHashes[lvl-1])
		}
	})
	return superZeroHashes
}

// ChainZKAccumulator computes the recursive Poseidon2 root R_n = Poseidon2(DomZKAcc, R_{n-1}, BatchZKRoot_n)
// (with R_{-1} = 0 on genesis batch n=0 per Paper §13).
func ChainZKAccumulator(prevAcc, batchZKRoot fr.Element) fr.Element {
	return Hash(DomZKAcc, prevAcc, batchZKRoot)
}

// ComputeBatchSuperLeaf binds (batchZKRoot, batchSize) into a single BN254 Fr super-leaf.
func ComputeBatchSuperLeaf(batchZKRoot fr.Element, batchSize uint64) fr.Element {
	var sz fr.Element
	sz.SetUint64(batchSize)
	return Hash(DomZKBatch, batchZKRoot, sz)
}

// ComputeBatchSuperLeafInCircuit is the exact in-circuit equivalent of ComputeBatchSuperLeaf.
func ComputeBatchSuperLeafInCircuit(api frontend.API, perm *stdp2.Permutation, batchZKRoot, batchSize frontend.Variable) frontend.Variable {
	_ = bits.ToBinary(api, batchSize, bits.WithNbDigits(TreeDepth+1))
	return HashInCircuit(api, perm, DomZKBatch, batchZKRoot, batchSize)
}

// SaltedScopeCommitment computes Poseidon2(DomZKScope, scopeHash, scopeSalt) hiding the shard name from observers.
func SaltedScopeCommitment(scopeHash, scopeSalt fr.Element) fr.Element {
	return Hash(DomZKScope, scopeHash, scopeSalt)
}

// SuperInclusionProof is a fixed-depth-16 Poseidon2 batch inclusion path into ZKSuperRoot.
type SuperInclusionProof struct {
	Index    uint64                     `json:"index"`
	Siblings [SuperTreeDepth]fr.Element `json:"-"`
}

// SuperTree is a sparse fixed-depth-16 BN254 Poseidon2 Merkle tree over batch super-leaves (0..n).
type SuperTree struct {
	size   uint64
	levels [SuperTreeDepth + 1]map[uint64]fr.Element
	root   fr.Element
}

// BuildSuperTree builds a sparse fixed-depth-16 Poseidon2 SuperTree over batch super-leaves.
func BuildSuperTree(batchLeaves []fr.Element) (*SuperTree, error) {
	if len(batchLeaves) == 0 {
		return nil, errors.New("zk/supertree: empty batch leaves")
	}
	if len(batchLeaves) > MaxSuperBatches {
		return nil, fmt.Errorf("zk/supertree: batch count %d > %d", len(batchLeaves), MaxSuperBatches)
	}
	zh := SuperZeroHashes()
	t := &SuperTree{size: uint64(len(batchLeaves))}
	t.levels[0] = make(map[uint64]fr.Element, len(batchLeaves))
	for i, lf := range batchLeaves {
		t.levels[0][uint64(i)] = lf
	}
	curCount := uint64(len(batchLeaves))
	for lvl := range SuperTreeDepth {
		nextCount := (curCount + 1) / 2
		t.levels[lvl+1] = make(map[uint64]fr.Element, nextCount)
		for idx := range nextCount {
			left, okL := t.levels[lvl][2*idx]
			if !okL {
				left = zh[lvl]
			}
			right, okR := t.levels[lvl][2*idx+1]
			if !okR {
				right = zh[lvl]
			}
			t.levels[lvl+1][idx] = HashPair(left, right)
		}
		curCount = nextCount
	}
	t.root = t.levels[SuperTreeDepth][0]
	return t, nil
}

// Root returns the depth-16 Poseidon2 shard super-root.
func (t *SuperTree) Root() fr.Element { return t.root }

// Size returns the total anchored batch count (n + 1).
func (t *SuperTree) Size() uint64 { return t.size }

// Prove constructs the depth-16 inclusion proof for batchIndex in [0, Size()).
func (t *SuperTree) Prove(batchIndex uint64) (*SuperInclusionProof, error) {
	if t == nil || batchIndex >= t.size {
		return nil, ErrIndexOutOfRange
	}
	zh := SuperZeroHashes()
	var prf SuperInclusionProof
	prf.Index = batchIndex
	pos := batchIndex
	for lvl := range SuperTreeDepth {
		sib, ok := t.levels[lvl][pos^1]
		if !ok {
			sib = zh[lvl]
		}
		prf.Siblings[lvl] = sib
		pos >>= 1
	}
	return &prf, nil
}

// VerifySuperInclusionInCircuit constrains batchSuperLeaf ∈ superRoot at 0 <= batchIndex < totalBatches.
//
//nolint:revive // in-circuit inclusion helper signature
func VerifySuperInclusionInCircuit(
	api frontend.API,
	perm *stdp2.Permutation,
	batchSuperLeaf, superRoot, batchIndex, totalBatches frontend.Variable,
	siblings [SuperTreeDepth]frontend.Variable,
) {
	idxBits := bits.ToBinary(api, batchIndex, bits.WithNbDigits(SuperTreeDepth))
	_ = bits.ToBinary(api, totalBatches, bits.WithNbDigits(SuperTreeDepth+1))
	bcmp := cmp.NewBoundedComparator(api, big.NewInt(MaxSuperBatches), false)
	bcmp.AssertIsLess(batchIndex, totalBatches)

	cur := batchSuperLeaf
	for lvl := range SuperTreeDepth {
		left := api.Select(idxBits[lvl], siblings[lvl], cur)
		right := api.Select(idxBits[lvl], cur, siblings[lvl])
		cur = HashPairInCircuit(perm, left, right)
	}
	api.AssertIsEqual(cur, superRoot)
}

// VerifyConditionalSuperInclusionInCircuit constrains batchSuperLeaf ∈ superRoot when checkFlag == 1.
//
//nolint:revive // in-circuit conditional inclusion helper signature
func VerifyConditionalSuperInclusionInCircuit(
	api frontend.API,
	perm *stdp2.Permutation,
	checkFlag, batchSuperLeaf, superRoot, batchIndex, totalBatches frontend.Variable,
	siblings [SuperTreeDepth]frontend.Variable,
) {
	idxBits := bits.ToBinary(api, batchIndex, bits.WithNbDigits(SuperTreeDepth))
	bcmp := cmp.NewBoundedComparator(api, big.NewInt(MaxSuperBatches), false)
	isLt := bcmp.IsLess(batchIndex, totalBatches)
	api.AssertIsEqual(api.Mul(checkFlag, api.Sub(1, isLt)), 0)

	cur := batchSuperLeaf
	for lvl := range SuperTreeDepth {
		left := api.Select(idxBits[lvl], siblings[lvl], cur)
		right := api.Select(idxBits[lvl], cur, siblings[lvl])
		cur = HashPairInCircuit(perm, left, right)
	}
	api.AssertIsEqual(api.Mul(checkFlag, api.Sub(cur, superRoot)), 0)
}
