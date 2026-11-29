package circuits

import (
	"github.com/consensys/gnark-crypto/ecc/bn254/fr"
	"github.com/consensys/gnark/frontend"
	"github.com/consensys/gnark/std/math/uints"

	"github.com/kryptokrates/nektar/internal/zk/poseidon2"
)

// OnChainVerdictCircuit is Gear 2's frozen BN254 Groth16 circuit compiled into NektarGrothClaim.runar.go
// via Rúnar's witness-assisted Groth16 verifier with on-chain 5-input MSM public-input binding.
//
// Exactly 5 public inputs match Rúnar's groth16MSMArity=5 (mapped 1:1 to runar.Groth16PublicInput(0..4))
// with ZERO BSB22 Pedersen commitments (pure standard BN254 Groth16):
//  - Public 0: StatementHash = Poseidon2(DomZKVerdict, receiptHashLo, receiptHashHi, hWrappedLo, hWrappedHi, queryIdLo, queryIdHi, sellerPkhFr)
//  - Public 1: HWrappedLo (upper 128 bits of DisclosureSale.HWrapped)
//  - Public 2: HWrappedHi (lower 128 bits of DisclosureSale.HWrapped)
//  - Public 3: ZKRoot (BSV-anchored batch Poseidon2 Merkle root)
//  - Public 4: BatchSize (anchored leaf count; enforces 0 <= Index < BatchSize)
type OnChainVerdictCircuit struct {
	// --- 5 Frozen Public Inputs (mapped 1:1 to runar.Groth16PublicInput(0..4)) ---
	StatementHash frontend.Variable `gnark:",public"`
	HWrappedLo    frontend.Variable `gnark:",public"`
	HWrappedHi    frontend.Variable `gnark:",public"`
	ZKRoot        frontend.Variable `gnark:",public"`
	BatchSize     frontend.Variable `gnark:",public"`

	// --- Private Witnesses ---
	KeyBytes      [32]uints.U8
	ReceiptHashLo frontend.Variable
	ReceiptHashHi frontend.Variable
	QueryIdLo     frontend.Variable
	QueryIdHi     frontend.Variable
	SellerPkhFr   frontend.Variable
	PayloadHash   frontend.Variable
	OntLo         frontend.Variable
	OntHi         frontend.Variable
	EdgesLo       frontend.Variable
	EdgesHi       frontend.Variable
	UnitCount     frontend.Variable
	Grade         frontend.Variable
	Level         frontend.Variable
	Distilled     frontend.Variable
	CreatedAt     frontend.Variable
	Index         frontend.Variable
	Siblings      [poseidon2.TreeDepth]frontend.Variable
}

// ComputeVerdictStatementHash computes Public Input 0 of OnChainVerdictCircuit canonically on host.
func ComputeVerdictStatementHash(receiptHash32, hWrapped32, queryId32 [32]byte, sellerPkh20 []byte) (fr.Element, error) {
	rLo, rHi, err := poseidon2.Bytes32ToLimbs(receiptHash32[:])
	if err != nil {
		return fr.Element{}, err
	}
	hwLo, hwHi, err := poseidon2.Bytes32ToLimbs(hWrapped32[:])
	if err != nil {
		return fr.Element{}, err
	}
	qLo, qHi, err := poseidon2.Bytes32ToLimbs(queryId32[:])
	if err != nil {
		return fr.Element{}, err
	}
	pkhFr, err := poseidon2.Bytes20ToFr(sellerPkh20)
	if err != nil {
		return fr.Element{}, err
	}
	return poseidon2.Hash(poseidon2.DomZKVerdict, rLo, rHi, hwLo, hwHi, qLo, qHi, pkhFr), nil
}

func (c *OnChainVerdictCircuit) Define(api frontend.API) error {
	perm, err := poseidon2.NewCircuitPermutation(api)
	if err != nil {
		return err
	}

	// 1. Bind exact BRC-369 content key k to HWrapped (matching DisclosureSale.HWrapped on-chain).
	if _, _, err := AssertBRC369KeyCommitment(api, c.KeyBytes, c.HWrappedLo, c.HWrappedHi); err != nil {
		return err
	}

	// 2. Recompute structured ZKLeaf from (PayloadHash, SHALeaf == ReceiptHash, Ont, Edges, Meta),
	//    enforce PII-scrubbed public-sale invariants (Distilled == 1, Level == 0),
	//    and verify inclusion in ZKRoot with 0 <= Index < BatchSize.
	api.AssertIsEqual(c.Distilled, 1)
	api.AssertIsEqual(c.Level, 0)
	packMeta := poseidon2.PackLeafMetaInCircuit(api, c.UnitCount, c.Grade, c.Level, c.Distilled, c.CreatedAt)
	zkLeaf := poseidon2.ComputeZKLeafInCircuit(
		api, perm,
		c.PayloadHash,
		c.ReceiptHashLo, c.ReceiptHashHi,
		c.OntLo, c.OntHi,
		c.EdgesLo, c.EdgesHi,
		packMeta,
	)
	poseidon2.VerifyInclusionInCircuit(api, perm, zkLeaf, c.ZKRoot, c.Index, c.BatchSize, c.Siblings)

	// 3. Bind (receiptHash==SHALeaf, hWrapped, queryId, sellerPkh) into frozen Public Input 0 (StatementHash).
	gotStmt := poseidon2.HashInCircuit(
		api, perm, poseidon2.DomZKVerdict,
		c.ReceiptHashLo, c.ReceiptHashHi,
		c.HWrappedLo, c.HWrappedHi,
		c.QueryIdLo, c.QueryIdHi,
		c.SellerPkhFr,
	)
	api.AssertIsEqual(gotStmt, c.StatementHash)
	return nil
}
