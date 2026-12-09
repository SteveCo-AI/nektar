package zk

import (
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"math/big"

	"github.com/consensys/gnark-crypto/ecc/bn254/fr"
	ceddsa "github.com/consensys/gnark-crypto/ecc/bn254/twistededwards/eddsa"
	stdeddsa "github.com/consensys/gnark/std/signature/eddsa"

	"github.com/kryptokrates/nektar/internal/zk/circuits"
	"github.com/kryptokrates/nektar/internal/zk/clearance"
	"github.com/kryptokrates/nektar/internal/zk/poseidon2"
)

// MembershipClearanceV2ProveRequest holds private + public inputs for AnchoredMembershipAndClearanceV2Circuit.
type MembershipClearanceV2ProveRequest struct {
	ZKSuperRoot    fr.Element
	TotalBatches   uint64
	BatchZKRoot    fr.Element
	BatchSize      uint64
	LeafMeta       poseidon2.LeafMeta
	LeafProof      *poseidon2.InclusionProof
	SuperProof     *poseidon2.SuperInclusionProof
	ScopeSalt      fr.Element
	HolderSecret   *big.Int
	Credential     *clearance.Credential
	NowUnix        uint64
	QueryID32      [32]byte
}

// MembershipClearanceV2ExpectedPublic defines the 9 verifier-checked public inputs for VerifyMembershipClearanceV2
// (zero RequiredLevel, zero BatchSize_t, zero unsalted ShardScopeHash!).
type MembershipClearanceV2ExpectedPublic struct {
	ZKSuperRootHex       string
	TotalBatches         uint64
	SaltedScopeCommitHex string
	AuthorityPubHex      string
	NowUnix              uint64
	QueryID32            [32]byte
	NullifierHex         string
}

// ProveMembershipClearanceV2 generates a BN254 PLONK proof against the shard-wide head ZKSuperRoot with salted scope
// commitment and purely private FragLevel <= IssuedLevel verification (returning ProofEnvelope, nullifierHex, saltedScopeHex).
func (e *Engine) ProveMembershipClearanceV2(ctx context.Context, req MembershipClearanceV2ProveRequest) (*ProofEnvelope, string, string, error) {
	if !e.Enabled() {
		return nil, "", "", ErrZKExperimentalDisabled
	}
	if req.LeafProof == nil || req.SuperProof == nil || req.Credential == nil || req.HolderSecret == nil {
		return nil, "", "", errors.New("zk: ProveMembershipClearanceV2 missing required proof/credential/secret")
	}
	if err := clearance.Verify(req.Credential); err != nil {
		return nil, "", "", fmt.Errorf("zk: invalid clearance credential: %w", err)
	}
	authRaw, err := hex.DecodeString(req.Credential.AuthorityPubHex)
	if err != nil {
		return nil, "", "", err
	}
	var authPub ceddsa.PublicKey
	if _, err := authPub.SetBytes(authRaw); err != nil {
		return nil, "", "", err
	}
	sigRaw, err := hex.DecodeString(req.Credential.SigHex)
	if err != nil {
		return nil, "", "", err
	}
	var sigObj ceddsa.Signature
	if _, err := sigObj.SetBytes(sigRaw); err != nil {
		return nil, "", "", err
	}
	_ = authPub
	_ = sigObj

	qLo, qHi, _ := poseidon2.Bytes32ToLimbs(req.QueryID32[:])
	var holderSecFr fr.Element
	holderSecFr.SetBigInt(req.HolderSecret)
	nullifier := poseidon2.Hash(poseidon2.DomZKQuery, holderSecFr, qLo, qHi)

	scopeHash := clearance.ScopeHash(req.Credential.ShardScope)
	saltedScope := poseidon2.SaltedScopeCommitment(scopeHash, req.ScopeSalt)

	var cAuthPub stdeddsa.PublicKey
	cAuthPub.Assign(1, authRaw)
	var cSig stdeddsa.Signature
	cSig.Assign(1, sigRaw)

	shaLo, shaHi, _ := poseidon2.Bytes32ToLimbs(req.LeafMeta.SHALeaf[:])
	ontLo, ontHi, _ := poseidon2.Bytes32ToLimbs(req.LeafMeta.OntologyID[:])
	edgLo, edgHi, _ := poseidon2.Bytes32ToLimbs(req.LeafMeta.EdgesRoot[:])
	distilled := 0
	if req.LeafMeta.Distilled {
		distilled = 1
	}
	w := &circuits.AnchoredMembershipAndClearanceV2Circuit{
		ZKSuperRoot:       req.ZKSuperRoot,
		TotalBatches:      req.TotalBatches,
		SaltedScopeCommit: saltedScope,
		AuthorityPub:      cAuthPub,
		NowUnix:           req.NowUnix,
		QueryIdLo:         qLo,
		QueryIdHi:         qHi,
		Nullifier:         nullifier,
		PayloadHash:       req.LeafMeta.PayloadHash,
		SHALeafLo:         shaLo,
		SHALeafHi:         shaHi,
		OntLo:             ontLo,
		OntHi:             ontHi,
		EdgesLo:           edgLo,
		EdgesHi:           edgHi,
		UnitCount:         req.LeafMeta.UnitCount,
		Grade:             req.LeafMeta.Grade,
		FragLevel:         req.LeafMeta.Level,
		Distilled:         distilled,
		CreatedAt:         req.LeafMeta.CreatedAt,
		LeafIndex:         req.LeafProof.Index,
		BatchSize:         req.BatchSize,
		BatchZKRoot:       req.BatchZKRoot,
		BatchIndex:        req.SuperProof.Index,
		ScopeHash:         scopeHash,
		ScopeSalt:         req.ScopeSalt,
		HolderSecret:      req.HolderSecret,
		IssuedLevel:       req.Credential.Level,
		ExpiryUnix:        req.Credential.ExpiryUnix,
		CredSig:           cSig,
	}
	for i := range poseidon2.TreeDepth {
		w.LeafSiblings[i] = req.LeafProof.Siblings[i]
	}
	for i := range poseidon2.SuperTreeDepth {
		w.BatchSiblings[i] = req.SuperProof.Siblings[i]
	}
	env, err := e.ProvePLONK(ctx, CircuitMembershipClearanceV2, w)
	if err != nil {
		return nil, "", "", err
	}
	return env, poseidon2.FrToHex(nullifier), poseidon2.FrToHex(saltedScope), nil
}

// VerifyMembershipClearanceV2 verifies a BN254 PLONK AnchoredMembershipAndClearanceV2Circuit ProofEnvelope.
func (e *Engine) VerifyMembershipClearanceV2(ctx context.Context, env *ProofEnvelope, want MembershipClearanceV2ExpectedPublic) error {
	if env == nil || env.CircuitID != CircuitMembershipClearanceV2 {
		return errors.New("zk: invalid membership+clearance v2 proof envelope")
	}
	superRootFr, err := poseidon2.HexToFr(want.ZKSuperRootHex)
	if err != nil {
		return err
	}
	saltedFr, err := poseidon2.HexToFr(want.SaltedScopeCommitHex)
	if err != nil {
		return err
	}
	authRaw, err := hex.DecodeString(want.AuthorityPubHex)
	if err != nil {
		return err
	}
	var authPub ceddsa.PublicKey
	if _, err := authPub.SetBytes(authRaw); err != nil {
		return err
	}
	nullFr, err := poseidon2.HexToFr(want.NullifierHex)
	if err != nil {
		return err
	}
	qLo, qHi, _ := poseidon2.Bytes32ToLimbs(want.QueryID32[:])
	var tbFr, nowFr fr.Element
	tbFr.SetUint64(want.TotalBatches)
	nowFr.SetUint64(want.NowUnix)

	expected := []fr.Element{
		superRootFr,
		tbFr,
		saltedFr,
		authPub.A.X,
		authPub.A.Y,
		nowFr,
		qLo,
		qHi,
		nullFr,
	}
	if len(env.PublicInputsHex) != len(expected) {
		return fmt.Errorf("zk: membership+clearance v2 public input count %d != %d", len(env.PublicInputsHex), len(expected))
	}
	for i, exp := range expected {
		got, gErr := poseidon2.HexToFr(env.PublicInputsHex[i])
		if gErr != nil || !got.Equal(&exp) {
			return fmt.Errorf("zk: membership+clearance v2 public input[%d] mismatch", i)
		}
	}
	return e.VerifyPLONK(ctx, env)
}

// ProvePrivateDerivationV2 generates a BN254 PLONK cross-batch PrivateDerivationV2Circuit proof.
func (e *Engine) ProvePrivateDerivationV2(ctx context.Context, w *circuits.PrivateDerivationV2Circuit) (*ProofEnvelope, error) {
	if !e.Enabled() {
		return nil, ErrZKExperimentalDisabled
	}
	if w == nil {
		return nil, errors.New("zk: nil PrivateDerivationV2Circuit witness")
	}
	return e.ProvePLONK(ctx, CircuitPrivateDerivationV2, w)
}
