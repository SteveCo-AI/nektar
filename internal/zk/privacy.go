package zk

import (
	"context"
	"crypto/sha256"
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

// MembershipClearanceProveRequest holds private + public inputs for AnchoredMembershipAndClearanceCircuit.
type MembershipClearanceProveRequest struct {
	ZKRoot         fr.Element
	BatchSize      uint64
	ZKLeaf         fr.Element
	LeafMeta       poseidon2.LeafMeta
	InclusionProof *poseidon2.InclusionProof
	HolderSecret   *big.Int
	Credential     *clearance.Credential
	RequiredLevel  uint8
	NowUnix        uint64
	QueryID32      [32]byte
}

// MembershipClearanceExpectedPublic defines the verifier-side public statement for VerifyMembershipClearance.
type MembershipClearanceExpectedPublic struct {
	ZKRootHex       string
	BatchSize       uint64
	ShardScope      string
	AuthorityPubHex string
	RequiredLevel   uint8
	NowUnix         uint64
	QueryID32       [32]byte
	NullifierHex    string
}

// ProveMembershipClearance proves in BN254 PLONK that the holder has a valid authority-signed clearance
// credential >= RequiredLevel, unexpired at NowUnix, and knows an anchored leaf in ZKRoot,
// returning the ProofEnvelope and single-use anti-replay NullifierHex.
func (e *Engine) ProveMembershipClearance(ctx context.Context, req MembershipClearanceProveRequest) (*ProofEnvelope, string, error) {
	if !e.Enabled() {
		return nil, "", ErrZKExperimentalDisabled
	}
	if req.InclusionProof == nil || req.Credential == nil || req.HolderSecret == nil {
		return nil, "", errors.New("zk: ProveMembershipClearance missing required proof/credential/secret")
	}
	if err := clearance.Verify(req.Credential); err != nil {
		return nil, "", fmt.Errorf("zk: invalid clearance credential: %w", err)
	}
	authRaw, err := hex.DecodeString(req.Credential.AuthorityPubHex)
	if err != nil {
		return nil, "", fmt.Errorf("zk: decode authorityPubHex: %w", err)
	}
	var authPub ceddsa.PublicKey
	if _, err := authPub.SetBytes(authRaw); err != nil {
		return nil, "", fmt.Errorf("zk: parse authorityPub: %w", err)
	}
	sigRaw, err := hex.DecodeString(req.Credential.SigHex)
	if err != nil {
		return nil, "", fmt.Errorf("zk: decode credential sigHex: %w", err)
	}
	var sigObj ceddsa.Signature
	if _, err := sigObj.SetBytes(sigRaw); err != nil {
		return nil, "", fmt.Errorf("zk: parse credential signature: %w", err)
	}

	qLo, qHi, _ := poseidon2.Bytes32ToLimbs(req.QueryID32[:])
	var holderSecFr fr.Element
	holderSecFr.SetBigInt(req.HolderSecret)
	nullifier := poseidon2.Hash(poseidon2.DomZKQuery, holderSecFr, qLo, qHi)

	var cAuthPub stdeddsa.PublicKey
	cAuthPub.Assign(1, authRaw) // tedwards.BN254 = 1
	var cSig stdeddsa.Signature
	cSig.Assign(1, sigRaw)
	_ = authPub
	_ = sigObj

	shaLo, shaHi, _ := poseidon2.Bytes32ToLimbs(req.LeafMeta.SHALeaf[:])
	ontLo, ontHi, _ := poseidon2.Bytes32ToLimbs(req.LeafMeta.OntologyID[:])
	edgLo, edgHi, _ := poseidon2.Bytes32ToLimbs(req.LeafMeta.EdgesRoot[:])
	distilled := 0
	if req.LeafMeta.Distilled {
		distilled = 1
	}
	w := &circuits.AnchoredMembershipAndClearanceCircuit{
		ZKRoot:         req.ZKRoot,
		BatchSize:      req.BatchSize,
		ShardScopeHash: clearance.ScopeHash(req.Credential.ShardScope),
		AuthorityPub:   cAuthPub,
		RequiredLevel:  req.RequiredLevel,
		NowUnix:        req.NowUnix,
		QueryIdLo:      qLo,
		QueryIdHi:      qHi,
		Nullifier:      nullifier,
		PayloadHash:    req.LeafMeta.PayloadHash,
		SHALeafLo:      shaLo,
		SHALeafHi:      shaHi,
		OntLo:          ontLo,
		OntHi:          ontHi,
		EdgesLo:        edgLo,
		EdgesHi:        edgHi,
		UnitCount:      req.LeafMeta.UnitCount,
		Grade:          req.LeafMeta.Grade,
		FragLevel:      req.LeafMeta.Level,
		Distilled:      distilled,
		CreatedAt:      req.LeafMeta.CreatedAt,
		Index:          req.InclusionProof.Index,
		HolderSecret:   req.HolderSecret,
		IssuedLevel:    req.Credential.Level,
		ExpiryUnix:     req.Credential.ExpiryUnix,
		CredSig:        cSig,
	}
	for i := range poseidon2.TreeDepth {
		w.Siblings[i] = req.InclusionProof.Siblings[i]
	}

	env, err := e.ProvePLONK(ctx, CircuitMembershipClearance, w)
	if err != nil {
		return nil, "", err
	}
	return env, poseidon2.FrToHex(nullifier), nil
}

// VerifyMembershipClearance verifies a BN254 PLONK AnchoredMembershipAndClearanceCircuit ProofEnvelope
// against every verifier-expected public input (authority pubkey, shard scope, level floor, timestamp, queryId, nullifier).
func (e *Engine) VerifyMembershipClearance(ctx context.Context, env *ProofEnvelope, want MembershipClearanceExpectedPublic) error {
	if env == nil || env.CircuitID != CircuitMembershipClearance {
		return errors.New("zk: invalid membership+clearance proof envelope")
	}
	zkRootFr, err := poseidon2.HexToFr(want.ZKRootHex)
	if err != nil {
		return fmt.Errorf("zk: invalid expected zkRoot: %w", err)
	}
	authRaw, err := hex.DecodeString(want.AuthorityPubHex)
	if err != nil {
		return fmt.Errorf("zk: invalid expected authorityPubHex: %w", err)
	}
	var authPub ceddsa.PublicKey
	if _, err := authPub.SetBytes(authRaw); err != nil {
		return fmt.Errorf("zk: parse expected authorityPub: %w", err)
	}
	nullFr, err := poseidon2.HexToFr(want.NullifierHex)
	if err != nil {
		return fmt.Errorf("zk: invalid expected nullifier: %w", err)
	}
	qLo, qHi, _ := poseidon2.Bytes32ToLimbs(want.QueryID32[:])
	var bsFr, reqLvlFr, nowFr fr.Element
	bsFr.SetUint64(want.BatchSize)
	reqLvlFr.SetUint64(uint64(want.RequiredLevel))
	nowFr.SetUint64(want.NowUnix)

	expected := []fr.Element{
		zkRootFr,
		bsFr,
		clearance.ScopeHash(want.ShardScope),
		authPub.A.X,
		authPub.A.Y,
		reqLvlFr,
		nowFr,
		qLo,
		qHi,
		nullFr,
	}
	if len(env.PublicInputsHex) != len(expected) {
		return fmt.Errorf("zk: membership+clearance public input count %d != %d", len(env.PublicInputsHex), len(expected))
	}
	for i, exp := range expected {
		got, gErr := poseidon2.HexToFr(env.PublicInputsHex[i])
		if gErr != nil || !got.Equal(&exp) {
			return fmt.Errorf("zk: membership+clearance public input[%d] mismatch", i)
		}
	}
	return e.VerifyPLONK(ctx, env)
}

// PrivateDerivationExpectedPublic defines verifier-checked public inputs for VerifyPrivateDerivation.
type PrivateDerivationExpectedPublic struct {
	ZKRootHex         string
	BatchSize         uint64
	OntologyZKRootHex string
	OntologyRuleCount uint64
	PolicyHash32      [32]byte
	ConclusionAtomHex string
	MaxAllowedLevel   uint8
	QueryID32         [32]byte
}

// ProvePrivateDerivation proves in BN254 PLONK that ClaimedConclusionAtom follows in <= 8 Mangle/Policy-DAG steps
// from committed rules in OntologyZKRoot and private anchored facts in ZKRoot without revealing the private facts.
func (e *Engine) ProvePrivateDerivation(ctx context.Context, w *circuits.PrivateDerivationCircuit) (*ProofEnvelope, error) {
	if !e.Enabled() {
		return nil, ErrZKExperimentalDisabled
	}
	if w == nil {
		return nil, errors.New("zk: nil PrivateDerivationCircuit witness")
	}
	return e.ProvePLONK(ctx, CircuitPrivateDerivation, w)
}

// VerifyPrivateDerivation verifies a BN254 PLONK PrivateDerivationCircuit ProofEnvelope against expected public inputs.
func (e *Engine) VerifyPrivateDerivation(ctx context.Context, env *ProofEnvelope, want PrivateDerivationExpectedPublic) error {
	if env == nil || env.CircuitID != CircuitPrivateDerivation {
		return errors.New("zk: invalid private derivation proof envelope")
	}
	zkRootFr, err := poseidon2.HexToFr(want.ZKRootHex)
	if err != nil {
		return fmt.Errorf("zk: invalid zkRoot: %w", err)
	}
	ontRootFr, err := poseidon2.HexToFr(want.OntologyZKRootHex)
	if err != nil {
		return fmt.Errorf("zk: invalid ontologyZKRoot: %w", err)
	}
	concFr, err := poseidon2.HexToFr(want.ConclusionAtomHex)
	if err != nil {
		return fmt.Errorf("zk: invalid conclusionAtom: %w", err)
	}
	pLo, pHi, _ := poseidon2.Bytes32ToLimbs(want.PolicyHash32[:])
	qLo, qHi, _ := poseidon2.Bytes32ToLimbs(want.QueryID32[:])
	var bsFr, rcFr, lvlFr fr.Element
	bsFr.SetUint64(want.BatchSize)
	rcFr.SetUint64(want.OntologyRuleCount)
	lvlFr.SetUint64(uint64(want.MaxAllowedLevel))

	expected := []fr.Element{
		zkRootFr,
		bsFr,
		ontRootFr,
		rcFr,
		pLo,
		pHi,
		concFr,
		lvlFr,
		qLo,
		qHi,
	}
	if len(env.PublicInputsHex) != len(expected) {
		return fmt.Errorf("zk: private derivation public input count %d != %d", len(env.PublicInputsHex), len(expected))
	}
	for i, exp := range expected {
		got, gErr := poseidon2.HexToFr(env.PublicInputsHex[i])
		if gErr != nil || !got.Equal(&exp) {
			return fmt.Errorf("zk: private derivation public input[%d] mismatch", i)
		}
	}
	return e.VerifyPLONK(ctx, env)
}

// ComputePublicInputsHash computes a deterministic 32-byte SHA-256 hex digest over canonical public input hex strings.
func ComputePublicInputsHash(pubHex []string) string {
	h := sha256.New()
	h.Write([]byte("nektar:zk:pubinputs:v1\x00"))
	for _, s := range pubHex {
		h.Write([]byte(s))
		h.Write([]byte{','})
	}
	return hex.EncodeToString(h.Sum(nil))
}
