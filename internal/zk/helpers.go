package zk

import (
	"bytes"
	"context"
	"encoding/hex"
	"errors"
	"fmt"

	"github.com/consensys/gnark-crypto/ecc/bn254/fr"
	"github.com/consensys/gnark/std/math/uints"
	"github.com/lightwebinc/bcommon/cbor"
	"github.com/lightwebinc/bcommon/keyed"

	"github.com/kryptokrates/nektar/internal/core"
	"github.com/kryptokrates/nektar/internal/store"
	"github.com/kryptokrates/nektar/internal/zk/aead"
	"github.com/kryptokrates/nektar/internal/zk/circuits"
	"github.com/kryptokrates/nektar/internal/zk/poseidon2"
)

// BlindSaleProveRequest bundles all private & public inputs needed for a seller to generate a Gear 1 BlindCapsuleSale proof.
type BlindSaleProveRequest struct {
	ContentKey      [32]byte
	Salt4           [4]byte
	OfferNonce16    [16]byte
	Plaintext       []byte
	LeafMeta        poseidon2.LeafMeta
	ZKTreeRoot      fr.Element
	BatchSize       uint64
	InclusionProof  *poseidon2.InclusionProof
	WantID          string
	BuyerPub        string
	SellerPub       string
	PriceSats       uint64
	WantOntologyHex string
	RequireOntMatch bool
	MinUnits        uint32
	MinGrade        uint8
	MinCreatedAt    uint64
}

// BlindSaleProveResult holds the sealed ZK ciphertext + proof envelope ready to attach to OfferAd.
type BlindSaleProveResult struct {
	CiphertextMode   string
	CompactCipher    *aead.CompactCiphertext
	VolumetricCipher *aead.VolumetricCiphertext
	Envelope         *ProofEnvelope
	CiphertextBytes  []byte
	CiphertextCommit string
	OfferBindHashHex string
}

// BlindSaleExpectedPublic specifies the buyer-verified public constraints that a seller's BlindSale proof MUST match.
type BlindSaleExpectedPublic struct {
	HWrappedHex      string
	ZKRootHex        string
	BatchSize        uint64
	Salt4            [4]byte
	OfferNonce16     [16]byte
	ByteLen          uint32 // compact mode only
	CiphertextCommit string // compact Commit or volumetric CipherChunkRoot
	NumChunks        uint32 // volumetric mode only
	WantOntologyHex  string
	RequireOntMatch  bool
	MinUnits         uint32
	MinGrade         uint8
	MinCreatedAt     uint64
	OfferBindHashHex string
}

type blindSaleCommonInputs struct {
	hwLo, hwHi   fr.Element
	shaLo, shaHi fr.Element
	ontLo, ontHi fr.Element
	edgLo, edgHi fr.Element
	wantOntLo    fr.Element
	wantOntHi    fr.Element
	reqOnt       int
	distilled    int
	nonceFr      fr.Element
	offerBind    fr.Element
}

func buildBlindSaleCommonInputs(req BlindSaleProveRequest) (blindSaleCommonInputs, error) {
	hWrapped := keyed.Commitment(req.ContentKey)
	hwLo, hwHi, _ := poseidon2.Bytes32ToLimbs(hWrapped[:])
	shaLo, shaHi, _ := poseidon2.Bytes32ToLimbs(req.LeafMeta.SHALeaf[:])
	ontLo, ontHi, _ := poseidon2.Bytes32ToLimbs(req.LeafMeta.OntologyID[:])
	edgLo, edgHi, _ := poseidon2.Bytes32ToLimbs(req.LeafMeta.EdgesRoot[:])
	wantOntLo, wantOntHi, err := poseidon2.Hex32ToLimbs(req.WantOntologyHex)
	if err != nil {
		return blindSaleCommonInputs{}, fmt.Errorf("zk: want ontology hex: %w", err)
	}
	reqOnt, distilled := 0, 0
	if req.RequireOntMatch {
		reqOnt = 1
	}
	if req.LeafMeta.Distilled {
		distilled = 1
	}
	return blindSaleCommonInputs{
		hwLo: hwLo, hwHi: hwHi, shaLo: shaLo, shaHi: shaHi,
		ontLo: ontLo, ontHi: ontHi, edgLo: edgLo, edgHi: edgHi,
		wantOntLo: wantOntLo, wantOntHi: wantOntHi, reqOnt: reqOnt, distilled: distilled,
		nonceFr:   poseidon2.PackNonce20(req.Salt4, req.OfferNonce16),
		offerBind: poseidon2.HashOfferBind(req.WantID, req.BuyerPub, req.SellerPub, req.OfferNonce16, req.PriceSats),
	}, nil
}

// ProveBlindSale seals plaintext under ContentKey (Compact <=4,092 B or Volumetric >4,092 B) and generates a Gear 1 BN254 PLONK proof.
func (e *Engine) ProveBlindSale(ctx context.Context, req BlindSaleProveRequest) (*BlindSaleProveResult, error) {
	if !e.Enabled() {
		return nil, ErrZKExperimentalDisabled
	}
	if req.InclusionProof == nil {
		return nil, errors.New("zk: ProveBlindSale requires non-nil InclusionProof")
	}
	ci, err := buildBlindSaleCommonInputs(req)
	if err != nil {
		return nil, err
	}
	if len(req.Plaintext) <= aead.CompactMaxBytes {
		return e.proveBlindSaleCompact(ctx, req, ci)
	}
	return e.proveBlindSaleVolumetric(ctx, req, ci)
}

func (e *Engine) proveBlindSaleCompact(ctx context.Context, req BlindSaleProveRequest, ci blindSaleCommonInputs) (*BlindSaleProveResult, error) {
	ct, err := aead.SealCompact(req.ContentKey, req.Salt4, req.OfferNonce16, req.Plaintext)
	if err != nil {
		return nil, err
	}
	plainElems, err := poseidon2.PackBytes31(req.Plaintext, aead.CompactMaxElems)
	if err != nil {
		return nil, err
	}
	w := &circuits.BlindCapsuleSaleCompactCircuit{
		HWrappedLo:       ci.hwLo,
		HWrappedHi:       ci.hwHi,
		ZKRoot:           req.ZKTreeRoot,
		BatchSize:        req.BatchSize,
		NonceFr:          ci.nonceFr,
		ByteLen:          len(req.Plaintext),
		CiphertextCommit: ct.Commit,
		WantOntLo:        ci.wantOntLo,
		WantOntHi:        ci.wantOntHi,
		RequireOntMatch:  ci.reqOnt,
		MinUnits:         req.MinUnits,
		MinGrade:         req.MinGrade,
		MinCreatedAt:     req.MinCreatedAt,
		OfferBindHash:    ci.offerBind,
		SHALeafLo:        ci.shaLo,
		SHALeafHi:        ci.shaHi,
		OntLo:            ci.ontLo,
		OntHi:            ci.ontHi,
		EdgesLo:          ci.edgLo,
		EdgesHi:          ci.edgHi,
		UnitCount:        req.LeafMeta.UnitCount,
		Grade:            req.LeafMeta.Grade,
		Level:            req.LeafMeta.Level,
		Distilled:        ci.distilled,
		CreatedAt:        req.LeafMeta.CreatedAt,
		Index:            req.InclusionProof.Index,
	}
	for i := range 32 {
		w.KeyBytes[i] = uints.NewU8(req.ContentKey[i])
	}
	for i := range aead.CompactMaxElems {
		w.PlainElems[i] = plainElems[i]
	}
	for i := range poseidon2.TreeDepth {
		w.Siblings[i] = req.InclusionProof.Siblings[i]
	}
	env, err := e.ProvePLONK(ctx, CircuitBlindSaleCompact, w)
	if err != nil {
		return nil, err
	}
	return &BlindSaleProveResult{
		CiphertextMode:   aead.CiphertextModeCompact,
		CompactCipher:    ct,
		Envelope:         env,
		CiphertextBytes:  ct.MarshalBinary(),
		CiphertextCommit: poseidon2.FrToHex(ct.Commit),
		OfferBindHashHex: poseidon2.FrToHex(ci.offerBind),
	}, nil
}

func (e *Engine) proveBlindSaleVolumetric(ctx context.Context, req BlindSaleProveRequest, ci blindSaleCommonInputs) (*BlindSaleProveResult, error) {
	vc, err := aead.SealVolumetric(req.ContentKey, req.Salt4, req.OfferNonce16, req.Plaintext)
	if err != nil {
		return nil, err
	}
	indices, quotients := circuits.ComputeVolumetricSampleIndices(
		poseidon2.FrToBigInt(vc.CipherChunkRoot),
		poseidon2.FrToBigInt(ci.offerBind),
		uint64(vc.NumChunks),
	)
	w := &circuits.BlindCapsuleSaleVolumetricCircuit{
		HWrappedLo:      ci.hwLo,
		HWrappedHi:      ci.hwHi,
		ZKRoot:          req.ZKTreeRoot,
		BatchSize:       req.BatchSize,
		NonceFr:         ci.nonceFr,
		NumChunks:       vc.NumChunks,
		CipherChunkRoot: vc.CipherChunkRoot,
		WantOntLo:       ci.wantOntLo,
		WantOntHi:       ci.wantOntHi,
		RequireOntMatch: ci.reqOnt,
		MinUnits:        req.MinUnits,
		MinGrade:        req.MinGrade,
		MinCreatedAt:    req.MinCreatedAt,
		OfferBindHash:   ci.offerBind,
		PlainChunkRoot:  vc.PlainChunkRoot,
		SHALeafLo:       ci.shaLo,
		SHALeafHi:       ci.shaHi,
		OntLo:           ci.ontLo,
		OntHi:           ci.ontHi,
		EdgesLo:         ci.edgLo,
		EdgesHi:         ci.edgHi,
		UnitCount:       req.LeafMeta.UnitCount,
		Grade:           req.LeafMeta.Grade,
		Level:           req.LeafMeta.Level,
		Distilled:       ci.distilled,
		CreatedAt:       req.LeafMeta.CreatedAt,
		Index:           req.InclusionProof.Index,
	}
	for i := range 32 {
		w.KeyBytes[i] = uints.NewU8(req.ContentKey[i])
	}
	for i := range poseidon2.TreeDepth {
		w.Siblings[i] = req.InclusionProof.Siblings[i]
	}
	for s := range circuits.VolumetricTotalSamples {
		cIdx := indices[s]
		w.SampleIndex[s] = cIdx
		w.SampleQuotient[s] = quotients[s]
		start := int(cIdx) * aead.CompactMaxBytes
		end := min(start+aead.CompactMaxBytes, len(req.Plaintext))
		chunkPlain := req.Plaintext[start:end]
		w.SamplePlainLen[s] = len(chunkPlain)
		elems, _ := poseidon2.PackBytes31(chunkPlain, aead.CompactMaxElems)
		for j := range aead.CompactMaxElems {
			w.SamplePlainElems[s][j] = elems[j]
		}
		pPrf, _ := vc.PlainTree.Prove(cIdx)
		cPrf, _ := vc.CipherTree.Prove(cIdx)
		for lvl := range poseidon2.TreeDepth {
			w.SamplePlainSiblings[s][lvl] = pPrf.Siblings[lvl]
			w.SampleCipherSiblings[s][lvl] = cPrf.Siblings[lvl]
		}
	}
	env, err := e.ProvePLONK(ctx, CircuitBlindSaleVolumetric, w)
	if err != nil {
		return nil, err
	}
	return &BlindSaleProveResult{
		CiphertextMode:   aead.CiphertextModeVolumetric,
		VolumetricCipher: vc,
		Envelope:         env,
		CiphertextBytes:  vc.MarshalBinary(),
		CiphertextCommit: poseidon2.FrToHex(vc.CipherChunkRoot),
		OfferBindHashHex: poseidon2.FrToHex(ci.offerBind),
	}, nil
}

// VerifyBlindSale cross-checks that env's public inputs match every buyer-expected parameter AND verifies the BN254 PLONK proof.
func (e *Engine) VerifyBlindSale(ctx context.Context, env *ProofEnvelope, want BlindSaleExpectedPublic) error {
	if env == nil {
		return errors.New("zk: nil blind sale proof envelope")
	}
	hwLo, hwHi, err := poseidon2.Hex32ToLimbs(want.HWrappedHex)
	if err != nil {
		return fmt.Errorf("zk: invalid expected hWrapped: %w", err)
	}
	wantOntLo, wantOntHi, err := poseidon2.Hex32ToLimbs(want.WantOntologyHex)
	if err != nil {
		return fmt.Errorf("zk: invalid expected wantOntology: %w", err)
	}
	zkRootFr, err := poseidon2.HexToFr(want.ZKRootHex)
	if err != nil {
		return fmt.Errorf("zk: invalid expected zkRoot: %w", err)
	}
	ctCommitFr, err := poseidon2.HexToFr(want.CiphertextCommit)
	if err != nil {
		return fmt.Errorf("zk: invalid expected ciphertextCommit: %w", err)
	}
	bindFr, err := poseidon2.HexToFr(want.OfferBindHashHex)
	if err != nil {
		return fmt.Errorf("zk: invalid expected offerBindHash: %w", err)
	}
	nonceFr := poseidon2.PackNonce20(want.Salt4, want.OfferNonce16)

	var bsFr, reqOntFr, minUFr, minGFr, minCFr fr.Element
	bsFr.SetUint64(want.BatchSize)
	if want.RequireOntMatch {
		reqOntFr.SetUint64(1)
	}
	minUFr.SetUint64(uint64(want.MinUnits))
	minGFr.SetUint64(uint64(want.MinGrade))
	minCFr.SetUint64(want.MinCreatedAt)

	var expected []fr.Element
	switch env.CircuitID {
	case CircuitBlindSaleCompact:
		var blFr fr.Element
		blFr.SetUint64(uint64(want.ByteLen))
		expected = []fr.Element{
			hwLo, hwHi, zkRootFr, bsFr, nonceFr, blFr, ctCommitFr,
			wantOntLo, wantOntHi, reqOntFr, minUFr, minGFr, minCFr, bindFr,
		}
	case CircuitBlindSaleVolumetric:
		var ncFr fr.Element
		ncFr.SetUint64(uint64(want.NumChunks))
		expected = []fr.Element{
			hwLo, hwHi, zkRootFr, bsFr, nonceFr, ncFr, ctCommitFr,
			wantOntLo, wantOntHi, reqOntFr, minUFr, minGFr, minCFr, bindFr,
		}
	default:
		return fmt.Errorf("zk: unexpected circuit %q for blind sale", env.CircuitID)
	}
	if len(env.PublicInputsHex) != len(expected) {
		return fmt.Errorf("zk: blind sale public input count %d != expected %d", len(env.PublicInputsHex), len(expected))
	}
	for i, exp := range expected {
		got, err := poseidon2.HexToFr(env.PublicInputsHex[i])
		if err != nil || !got.Equal(&exp) {
			return fmt.Errorf("zk: blind sale public input[%d] mismatch", i)
		}
	}
	return e.VerifyPLONK(ctx, env)
}

// VerifyAnchorMetaV2 cryptographically verifies that zkRoot inside meta is consensus-committed in anchorStateHash
// via ChainStateQ(prevStateQ, batchRootR, ComputeBatchMetaHashV2(treeHash, policyHash, ontologyHash, zkRoot), mmrRoot).
func VerifyAnchorMetaV2(meta store.BatchAnchorZKMeta, batchRootRHex, anchorStateHashHex string) error {
	if meta.Version != 2 && meta.Version != 3 {
		return fmt.Errorf("zk: unsupported batch anchor meta version %d", meta.Version)
	}
	decOpt32 := func(h string) ([]byte, error) {
		if h == "" {
			return nil, nil
		}
		b, err := hex.DecodeString(h)
		if err != nil || len(b) != 32 {
			return nil, fmt.Errorf("invalid 32-byte hex %q", h)
		}
		return b, nil
	}
	zkRoot, err := decOpt32(meta.ZKRoot)
	if err != nil || len(zkRoot) != 32 {
		return errors.New("zk: anchor meta missing 32-byte zkRoot")
	}
	treeH, err := decOpt32(meta.TreeHash)
	if err != nil {
		return err
	}
	polH, err := decOpt32(meta.PolicyHash)
	if err != nil {
		return err
	}
	ontH, err := decOpt32(meta.OntologyHash)
	if err != nil {
		return err
	}
	stepQ, err := decOpt32(meta.HeadStepStateQ)
	if err != nil {
		return err
	}
	prevQ, err := decOpt32(meta.PrevStateQ)
	if err != nil {
		return err
	}
	mmrR, err := decOpt32(meta.MmrRoot)
	if err != nil {
		return err
	}
	rootR, err := decOpt32(batchRootRHex)
	if err != nil || len(rootR) != 32 {
		return errors.New("zk: invalid 32-byte batch root R")
	}
	wantQ, err := decOpt32(anchorStateHashHex)
	if err != nil || len(wantQ) != 32 {
		return errors.New("zk: invalid 32-byte anchor stateHash")
	}
	smtR, err := decOpt32(meta.RevocationSMTRoot)
	if err != nil {
		return err
	}
	var metaHash []byte
	if meta.Version >= 3 || len(smtR) == 32 {
		metaHash = core.ComputeBatchMetaHashV3(treeH, polH, ontH, zkRoot, stepQ, smtR)
	} else {
		metaHash = core.ComputeBatchMetaHashV2WithStepQ(treeH, polH, ontH, zkRoot, stepQ)
	}
	gotQ := core.ChainStateQ(prevQ, rootR, metaHash, mmrR)
	if !bytes.Equal(gotQ, wantQ) {
		return errors.New("zk: zkRoot does not match consensus-committed NektarAnchor.StateHash")
	}
	return nil
}

// EncodeProofEnvelopeCBOR encodes ProofEnvelope deterministically in RFC 8949 CDE CBOR for OfferAd extension key 103.
func EncodeProofEnvelopeCBOR(env *ProofEnvelope) ([]byte, error) {
	if env == nil {
		return nil, errors.New("zk: nil envelope")
	}
	m := cbor.Map{
		{Key: uint64(1), Val: env.CircuitID},
		{Key: uint64(2), Val: env.Scheme},
		{Key: uint64(3), Val: env.ProofBytes},
		{Key: uint64(4), Val: core.CBORStringsVal(env.PublicInputsHex)},
		{Key: uint64(5), Val: env.CommitHex},
	}
	if env.SRSProvenance != "" {
		m = append(m, cbor.Pair{Key: uint64(6), Val: env.SRSProvenance})
	}
	return core.EncodeCBOR(m)
}

var proofEnvKnownKeys = core.KnownKeyRange(1, 6)

// DecodeProofEnvelopeCBOR decodes a canonical CBOR ProofEnvelope fail-closed.
func DecodeProofEnvelopeCBOR(raw []byte) (*ProofEnvelope, error) {
	v, err := core.DecodeCBOR(raw)
	if err != nil {
		return nil, err
	}
	m, _, err := core.SplitCBORMap(v, proofEnvKnownKeys)
	if err != nil {
		return nil, err
	}
	env := &ProofEnvelope{}
	if env.CircuitID, err = core.CBORText(m, 1); err != nil {
		return nil, err
	}
	if env.Scheme, err = core.CBORText(m, 2); err != nil {
		return nil, err
	}
	if env.ProofBytes, err = core.CBORBytes(m, 3); err != nil {
		return nil, err
	}
	if env.PublicInputsHex, err = core.CBORStrings(m, 4); err != nil {
		return nil, err
	}
	if env.CommitHex, err = core.CBORText(m, 5); err != nil {
		return nil, err
	}
	if env.SRSProvenance, err = core.CBORText(m, 6); err != nil {
		return nil, err
	}
	return env, nil
}
