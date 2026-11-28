package poseidon2

import (
	"errors"
	"fmt"
	"math/big"
	"strings"
	"sync"

	"github.com/consensys/gnark-crypto/ecc/bn254/fr"
	"github.com/consensys/gnark/frontend"
	"github.com/consensys/gnark/std/math/bits"
	"github.com/consensys/gnark/std/math/cmp"
	stdp2 "github.com/consensys/gnark/std/permutation/poseidon2"
)

const (
	// TreeDepth is the fixed depth of Nektar's BN254 Poseidon2 ZKTree (covers 2^20 = 1,048,576 leaves/batch).
	TreeDepth = 20
	// MaxTreeLeaves is 2^TreeDepth.
	MaxTreeLeaves = 1 << TreeDepth
	// PackedMetaBits is the exact bit-width of PackLeafMeta (32 + 8 + 8 + 1 + 64 = 113 bits < 254-bit Fr).
	PackedMetaBits = 113
)

var (
	// ErrTreeEmpty is returned when building a ZKTree with zero leaves.
	ErrTreeEmpty = errors.New("zk/tree: empty leaves")
	// ErrTreeOverflow is returned when leaf count exceeds MaxTreeLeaves.
	ErrTreeOverflow = errors.New("zk/tree: leaf count exceeds MaxTreeLeaves")
	// ErrIndexOutOfRange is returned when a requested proof index is outside [0, batchSize).
	ErrIndexOutOfRange = errors.New("zk/tree: index out of range")

	zeroHashesOnce sync.Once
	zeroHashes     [TreeDepth + 1]fr.Element
)

// ZeroHashes returns precomputed canonical empty-subtree hashes for levels 0..TreeDepth.
func ZeroHashes() [TreeDepth + 1]fr.Element {
	zeroHashesOnce.Do(func() {
		zeroHashes[0] = Hash(DomZKLeaf, fr.Element{})
		for lvl := 1; lvl <= TreeDepth; lvl++ {
			zeroHashes[lvl] = HashPair(zeroHashes[lvl-1], zeroHashes[lvl-1])
		}
	})
	return zeroHashes
}

// GradeToUint8 maps NMU-1 commodity grades to canonical sortable ordinals (0=unknown, 1=C, 2=B, 3=A, 4=S).
func GradeToUint8(grade string) uint8 {
	switch strings.ToUpper(strings.TrimSpace(grade)) {
	case "C":
		return 1
	case "B":
		return 2
	case "A":
		return 3
	case "S":
		return 4
	default:
		return 0
	}
}

// LeafMeta holds every fragment field committed into a ZKLeaf inside Nektar's Poseidon2 ZKTree.
type LeafMeta struct {
	PayloadHash fr.Element // Poseidon2 hash of packed plaintext or plainChunkRoot
	SHALeaf     [32]byte   // existing Nektar SHA-256 fragment leaf (links ZKTree <-> R_n)
	OntologyID  [32]byte   // 32B committed TBox ontology ID (zeros if none)
	EdgesRoot   [32]byte   // 32B accepted JevGraph edge Merkle root (zeros if none)
	UnitCount   uint32     // NMU-1 verified unit/triple count
	Grade       uint8      // 0=unknown, 1=C, 2=B, 3=A, 4=S
	Level       uint8      // Cedar clearance level (0..255)
	Distilled   bool       // true iff passed fail-closed PII/secret distillation gate
	CreatedAt   uint64     // unix seconds timestamp
}

// PackLeafMeta encodes (unitCount, grade, level, distilled, createdAt) injectively into a 113-bit BN254 Fr element:
// bits 0..31: unitCount | 32..39: grade | 40..47: level | 48: distilled | 49..112: createdAt.
func PackLeafMeta(unitCount uint32, grade, level uint8, distilled bool, createdAt uint64) fr.Element {
	v := new(big.Int).SetUint64(uint64(unitCount))
	v.Or(v, new(big.Int).Lsh(new(big.Int).SetUint64(uint64(grade)), 32))
	v.Or(v, new(big.Int).Lsh(new(big.Int).SetUint64(uint64(level)), 40))
	if distilled {
		v.Or(v, new(big.Int).Lsh(big.NewInt(1), 48))
	}
	v.Or(v, new(big.Int).Lsh(new(big.Int).SetUint64(createdAt), 49))
	var out fr.Element
	out.SetBigInt(v)
	return out
}

// PackLeafMetaInCircuit packs bit-checked witness components identically to PackLeafMeta.
func PackLeafMetaInCircuit(
	api frontend.API,
	unitCount, grade, level, distilled, createdAt frontend.Variable,
) frontend.Variable {
	// Explicit bit-width range checks prevent any field wrap-around forgery.
	_ = bits.ToBinary(api, unitCount, bits.WithNbDigits(32))
	_ = bits.ToBinary(api, grade, bits.WithNbDigits(8))
	_ = bits.ToBinary(api, level, bits.WithNbDigits(8))
	api.AssertIsBoolean(distilled)
	_ = bits.ToBinary(api, createdAt, bits.WithNbDigits(64))

	s32 := new(big.Int).Lsh(big.NewInt(1), 32)
	s40 := new(big.Int).Lsh(big.NewInt(1), 40)
	s48 := new(big.Int).Lsh(big.NewInt(1), 48)
	s49 := new(big.Int).Lsh(big.NewInt(1), 49)

	res := api.Add(unitCount, api.Mul(grade, s32))
	res = api.Add(res, api.Mul(level, s40))
	res = api.Add(res, api.Mul(distilled, s48))
	res = api.Add(res, api.Mul(createdAt, s49))
	return res
}

// ComputeZKLeaf computes the canonical BN254 Poseidon2 commitment for a fragment.
func ComputeZKLeaf(m LeafMeta) fr.Element {
	shaLo, shaHi, _ := Bytes32ToLimbs(m.SHALeaf[:])
	ontLo, ontHi, _ := Bytes32ToLimbs(m.OntologyID[:])
	edgLo, edgHi, _ := Bytes32ToLimbs(m.EdgesRoot[:])
	meta := PackLeafMeta(m.UnitCount, m.Grade, m.Level, m.Distilled, m.CreatedAt)
	return Hash(DomZKLeaf, m.PayloadHash, shaLo, shaHi, ontLo, ontHi, edgLo, edgHi, meta)
}

// ComputeZKLeafInCircuit is the exact in-circuit equivalent of ComputeZKLeaf.
//
//nolint:revive // exported circuit helper signature
func ComputeZKLeafInCircuit(
	api frontend.API,
	perm *stdp2.Permutation,
	payloadHash, shaLo, shaHi, ontLo, ontHi, edgLo, edgHi, packMeta frontend.Variable,
) frontend.Variable {
	return HashInCircuit(api, perm, DomZKLeaf, payloadHash, shaLo, shaHi, ontLo, ontHi, edgLo, edgHi, packMeta)
}

// InclusionProof is a fixed-depth-20 Poseidon2 Merkle inclusion path.
type InclusionProof struct {
	Index    uint64                  `json:"index"`
	Siblings [TreeDepth]fr.Element   `json:"-"`
}

// Tree is a sparse fixed-depth-20 BN254 Poseidon2 Merkle tree (only computes populated nodes).
type Tree struct {
	size   uint64
	levels [TreeDepth + 1]map[uint64]fr.Element
	root   fr.Element
}

// BuildTree builds a sparse fixed-depth-20 Poseidon2 ZKTree over leaves in O(len(leaves) + TreeDepth).
func BuildTree(leaves []fr.Element) (*Tree, error) {
	if len(leaves) == 0 {
		return nil, ErrTreeEmpty
	}
	if len(leaves) > MaxTreeLeaves {
		return nil, fmt.Errorf("%w: %d > %d", ErrTreeOverflow, len(leaves), MaxTreeLeaves)
	}
	zh := ZeroHashes()
	t := &Tree{size: uint64(len(leaves))}
	t.levels[0] = make(map[uint64]fr.Element, len(leaves))
	for i, lf := range leaves {
		t.levels[0][uint64(i)] = lf
	}
	curCount := uint64(len(leaves))
	for lvl := 0; lvl < TreeDepth; lvl++ {
		nextCount := (curCount + 1) / 2
		t.levels[lvl+1] = make(map[uint64]fr.Element, nextCount)
		for idx := uint64(0); idx < nextCount; idx++ {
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
	t.root = t.levels[TreeDepth][0]
	return t, nil
}

// Root returns the depth-20 Poseidon2 Merkle root.
func (t *Tree) Root() fr.Element { return t.root }

// Size returns the number of real leaves committed in the batch.
func (t *Tree) Size() uint64 { return t.size }

// Prove constructs the depth-20 inclusion proof for leaf index.
func (t *Tree) Prove(index uint64) (*InclusionProof, error) {
	if t == nil || index >= t.size {
		return nil, ErrIndexOutOfRange
	}
	zh := ZeroHashes()
	var prf InclusionProof
	prf.Index = index
	pos := index
	for lvl := 0; lvl < TreeDepth; lvl++ {
		sibIdx := pos ^ 1
		sib, ok := t.levels[lvl][sibIdx]
		if !ok {
			sib = zh[lvl]
		}
		prf.Siblings[lvl] = sib
		pos >>= 1
	}
	return &prf, nil
}

// VerifyInclusion verifies leaf ∈ root with explicit index < batchSize bound.
func VerifyInclusion(leaf, root fr.Element, batchSize uint64, proof *InclusionProof) bool {
	if proof == nil || batchSize == 0 || batchSize > MaxTreeLeaves || proof.Index >= batchSize {
		return false
	}
	cur := leaf
	pos := proof.Index
	for lvl := 0; lvl < TreeDepth; lvl++ {
		if pos&1 == 0 {
			cur = HashPair(cur, proof.Siblings[lvl])
		} else {
			cur = HashPair(proof.Siblings[lvl], cur)
		}
		pos >>= 1
	}
	return cur.Equal(&root)
}

// VerifyInclusionInCircuit enforces:
//  1. 0 <= index < batchSize <= MaxTreeLeaves (21-bit bounded integer comparison, zero field wrap-around),
//  2. depth-20 Poseidon2 fold of (leaf, siblings, indexBits) equals expectedRoot.
//
//nolint:revive // exported circuit helper signature
func VerifyInclusionInCircuit(
	api frontend.API,
	perm *stdp2.Permutation,
	leaf, expectedRoot, index, batchSize frontend.Variable,
	siblings [TreeDepth]frontend.Variable,
) {
	// Range-check index (20 bits) and batchSize (21 bits, allowing 2^20 inclusive).
	idxBits := bits.ToBinary(api, index, bits.WithNbDigits(TreeDepth))
	_ = bits.ToBinary(api, batchSize, bits.WithNbDigits(TreeDepth+1))
	bcmp := cmp.NewBoundedComparator(api, big.NewInt(MaxTreeLeaves), false)
	bcmp.AssertIsLess(index, batchSize)
	bcmp.AssertIsLessEq(batchSize, MaxTreeLeaves)

	cur := leaf
	for lvl := 0; lvl < TreeDepth; lvl++ {
		left := api.Select(idxBits[lvl], siblings[lvl], cur)
		right := api.Select(idxBits[lvl], cur, siblings[lvl])
		cur = HashPairInCircuit(perm, left, right)
	}
	api.AssertIsEqual(cur, expectedRoot)
}
