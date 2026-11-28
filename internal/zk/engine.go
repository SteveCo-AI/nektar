package zk

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"math/big"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/consensys/gnark-crypto/ecc"
	bn254 "github.com/consensys/gnark-crypto/ecc/bn254"
	"github.com/consensys/gnark-crypto/ecc/bn254/fr"
	"github.com/consensys/gnark/backend/groth16"
	groth16bn254 "github.com/consensys/gnark/backend/groth16/bn254"
	"github.com/consensys/gnark/backend/plonk"
	"github.com/consensys/gnark/backend/witness"
	"github.com/consensys/gnark/constraint"
	"github.com/consensys/gnark/frontend"
	"github.com/consensys/gnark/frontend/cs/r1cs"
	"github.com/consensys/gnark/frontend/cs/scs"

	"github.com/kryptokrates/nektar/internal/zk/circuits"
	"github.com/kryptokrates/nektar/internal/zk/poseidon2"
)

const (
	CircuitBlindSaleCompact    = "blind_sale_compact_v1"
	CircuitBlindSaleVolumetric = "blind_sale_volumetric_v1"
	CircuitMembershipClearance = "membership_clearance_v1"
	CircuitPrivateDerivation   = "private_derivation_v1"
	CircuitOnChainVerdict      = "onchain_verdict_v1"
)

var (
	// ErrUnknownCircuit indicates an unrecognized circuit identifier.
	ErrUnknownCircuit = errors.New("zk: unknown circuit id")
	// ErrMainnetDevGroth16VK refuses non-ceremony Groth16 keys on BSV mainnet.
	ErrMainnetDevGroth16VK = errors.New("zk: dev Groth16 verifying key is forbidden on mainnet; run `nektar zk ceremony` first")
)

// ProofEnvelope is the canonical self-describing ZK artifact carried in OfferAd, /v1/zkproof/{commit}, and receipts.
type ProofEnvelope struct {
	CircuitID        string   `json:"circuitId"`
	Scheme           string   `json:"scheme"` // plonk-bn254-v1 | groth16-bn254-v1
	ProofBytes       []byte   `json:"proofBytes"`
	PublicInputsHex  []string `json:"publicInputsHex"` // canonical 64-char BN254 Fr hex elements in exact circuit order
	CommitHex        string   `json:"commitHex"`       // 32B SHA-256 commitment over canonical envelope
	SRSProvenance    string   `json:"srsProvenance,omitempty"`
	ProveDurationMs  int64    `json:"proveDurationMs,omitempty"`
}

// ComputeProofCommit computes the canonical 32-byte SHA-256 commit hex of a ProofEnvelope (binding circuitID, scheme, proof, and public inputs).
func ComputeProofCommit(circuitID, scheme string, proofBytes []byte, pubHex []string) string {
	h := sha256.New()
	h.Write([]byte("nektar:zk:proof-commit:v1\x00"))
	h.Write([]byte(circuitID))
	h.Write([]byte{0})
	h.Write([]byte(scheme))
	h.Write([]byte{0})
	h.Write(proofBytes)
	h.Write([]byte{0})
	for _, p := range pubHex {
		h.Write([]byte(strings.ToLower(strings.TrimSpace(p))))
		h.Write([]byte{','})
	}
	return hex.EncodeToString(h.Sum(nil))
}

// ValidatePublicInputsCanonical checks every public input hex string parses strictly into BN254 Fr (< r) to prevent field aliasing.
func ValidatePublicInputsCanonical(pubHex []string) ([]fr.Element, error) {
	out := make([]fr.Element, len(pubHex))
	for i, s := range pubHex {
		e, err := poseidon2.HexToFr(s)
		if err != nil {
			return nil, fmt.Errorf("zk: public input %d non-canonical: %w", i, err)
		}
		out[i] = e
	}
	return out, nil
}

// RunarGroth16VKJSON matches the exact JSON schema accepted by Rúnar's `--groth16-wa-vk` / `bn254witness.LoadSP1VKFromFile`
// (pre-negated BetaNegG2, GammaNegG2, DeltaNegG2 in Rúnar (real, imag) Fp2 order).
type RunarGroth16VKJSON struct {
	CircuitID       string            `json:"circuitId"`
	NumPubInputs    int               `json:"numPubInputs"`
	ProductionReady bool              `json:"productionReady"`
	CeremonyDigest  string            `json:"ceremonyDigest,omitempty"`
	AlphaG1         [2]string         `json:"alphaG1"`
	BetaNegG2       [4]string         `json:"betaNegG2"`
	GammaNegG2      [4]string         `json:"gammaNegG2"`
	DeltaNegG2      [4]string         `json:"deltaNegG2"`
	IC              [][2]string       `json:"ic"`
	PinnedPublic    map[string]string `json:"pinnedPublicInputs,omitempty"`
}

// EngineConfig configures the goroutine-safe Nektar ZK prover/verifier engine.
type EngineConfig struct {
	DataDir             string
	Network             string
	MaxConcurrentProves int
	SRS                 SRSConfig
	Groth16PKPath       string // optional ceremony-finalized PK for OnChainVerdictCircuit
	Groth16VKPath       string // optional ceremony-finalized VK for OnChainVerdictCircuit
	Groth16IsProduction bool   // true iff Groth16 keys came from verified >=3-contributor MPC ceremony
}

// Status summarizes live ZK engine readiness for `nektar zk status`, `nektar doctor`, and `nektar check-mainnet`.
type Status struct {
	Network              string   `json:"network"`
	SRSProvenance        string   `json:"srsProvenance,omitempty"`
	SRSSynthetic         bool     `json:"srsSynthetic"`
	Groth16Production    bool     `json:"groth16Production"`
	CompiledCircuits     []string `json:"compiledCircuits"`
	CacheDir             string   `json:"cacheDir,omitempty"`
}

type compiledPLONK struct {
	ccs       constraint.ConstraintSystem
	pk        plonk.ProvingKey
	vk        plonk.VerifyingKey
	srsHash   string
	synthetic bool
}

type compiledGroth16 struct {
	ccs        constraint.ConstraintSystem
	pk         groth16.ProvingKey
	vk         groth16.VerifyingKey
	production bool
}

// Engine manages lazy compilation, caching, bounded proving, and instant verification for all 4 Nektar circuits.
type Engine struct {
	cfg      EngineConfig
	srs      *srsManager
	proveSem chan struct{}

	mu      sync.Mutex
	plonks  map[string]*compiledPLONK
	groth16 *compiledGroth16
}

// NewEngine constructs a goroutine-safe pure-Go gnark ZK engine.
func NewEngine(cfg EngineConfig) *Engine {
	if cfg.MaxConcurrentProves <= 0 {
		cfg.MaxConcurrentProves = 2
	}
	if cfg.SRS.DataDir == "" {
		cfg.SRS.DataDir = cfg.DataDir
	}
	if cfg.SRS.Network == "" {
		cfg.SRS.Network = cfg.Network
	}
	if !isMainnet(cfg.Network) {
		cfg.SRS.AllowSynthetic = true
	}
	return &Engine{
		cfg:      cfg,
		srs:      newSRSManager(cfg.SRS),
		proveSem: make(chan struct{}, cfg.MaxConcurrentProves),
		plonks:   make(map[string]*compiledPLONK),
	}
}

// Status reports current SRS, Groth16 ceremony readiness, and compiled circuit cache state.
func (e *Engine) Status() Status {
	e.mu.Lock()
	defer e.mu.Unlock()
	compiled := make([]string, 0, len(e.plonks)+1)
	var srsProv string
	var srsSynth bool
	for id, cp := range e.plonks {
		compiled = append(compiled, id)
		if srsProv == "" {
			srsProv = cp.srsHash
			srsSynth = cp.synthetic
		}
	}
	gProd := e.cfg.Groth16IsProduction
	if e.groth16 != nil {
		compiled = append(compiled, CircuitOnChainVerdict)
		gProd = e.groth16.production
	}
	return Status{
		Network:           e.cfg.Network,
		SRSProvenance:     srsProv,
		SRSSynthetic:      srsSynth,
		Groth16Production: gProd,
		CompiledCircuits:  compiled,
		CacheDir:          e.srs.cacheDir(),
	}
}

func newCircuitInstance(circuitID string) (frontend.Circuit, error) {
	switch circuitID {
	case CircuitBlindSaleCompact:
		return &circuits.BlindCapsuleSaleCompactCircuit{}, nil
	case CircuitBlindSaleVolumetric:
		return &circuits.BlindCapsuleSaleVolumetricCircuit{}, nil
	case CircuitMembershipClearance:
		return &circuits.AnchoredMembershipAndClearanceCircuit{}, nil
	case CircuitPrivateDerivation:
		return &circuits.PrivateDerivationCircuit{}, nil
	case CircuitOnChainVerdict:
		return &circuits.OnChainVerdictCircuit{}, nil
	default:
		return nil, fmt.Errorf("%w: %q", ErrUnknownCircuit, circuitID)
	}
}

func (e *Engine) ensurePLONK(ctx context.Context, circuitID string) (*compiledPLONK, error) {
	e.mu.Lock()
	if cp, ok := e.plonks[circuitID]; ok {
		e.mu.Unlock()
		return cp, nil
	}
	e.mu.Unlock()

	circ, err := newCircuitInstance(circuitID)
	if err != nil {
		return nil, err
	}
	ccs, err := frontend.Compile(ecc.BN254.ScalarField(), scs.NewBuilder, circ)
	if err != nil {
		return nil, fmt.Errorf("zk: compile PLONK %s: %w", circuitID, err)
	}
	loadedSRS, err := e.srs.ResolveForCS(ctx, ccs)
	if err != nil {
		return nil, err
	}

	// Try loading cached PK/VK from <dataDir>/zk/ keyed by (circuitID, srsHash).
	pk, vk, loaded := e.tryLoadPLONKCache(circuitID, loadedSRS.SHA256Hex)
	if !loaded {
		pk, vk, err = plonk.Setup(ccs, &loadedSRS.Canonical, &loadedSRS.Lagrange)
		if err != nil {
			return nil, fmt.Errorf("zk: PLONK setup %s: %w", circuitID, err)
		}
		e.savePLONKCache(circuitID, loadedSRS.SHA256Hex, pk, vk)
	}

	cp := &compiledPLONK{
		ccs:       ccs,
		pk:        pk,
		vk:        vk,
		srsHash:   loadedSRS.SHA256Hex,
		synthetic: loadedSRS.Synthetic,
	}
	e.mu.Lock()
	if existing, ok := e.plonks[circuitID]; ok {
		e.mu.Unlock()
		return existing, nil
	}
	e.plonks[circuitID] = cp
	e.mu.Unlock()
	return cp, nil
}

func (e *Engine) tryLoadPLONKCache(circuitID, srsHash string) (plonk.ProvingKey, plonk.VerifyingKey, bool) {
	dir := e.srs.cacheDir()
	if dir == "" || srsHash == "" {
		return nil, nil, false
	}
	short := srsHash
	if len(short) > 16 {
		short = short[:16]
	}
	pkPath := filepath.Join(dir, fmt.Sprintf("%s_%s.pk", circuitID, short))
	vkPath := filepath.Join(dir, fmt.Sprintf("%s_%s.vk", circuitID, short))
	pkRaw, err1 := os.ReadFile(pkPath)
	vkRaw, err2 := os.ReadFile(vkPath)
	if err1 != nil || err2 != nil {
		return nil, nil, false
	}
	pk := plonk.NewProvingKey(ecc.BN254)
	vk := plonk.NewVerifyingKey(ecc.BN254)
	if _, err := pk.ReadFrom(bytes.NewReader(pkRaw)); err != nil {
		return nil, nil, false
	}
	if _, err := vk.ReadFrom(bytes.NewReader(vkRaw)); err != nil {
		return nil, nil, false
	}
	return pk, vk, true
}

func (e *Engine) savePLONKCache(circuitID, srsHash string, pk plonk.ProvingKey, vk plonk.VerifyingKey) {
	dir := e.srs.cacheDir()
	if dir == "" || srsHash == "" {
		return
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return
	}
	short := srsHash
	if len(short) > 16 {
		short = short[:16]
	}
	var pkBuf, vkBuf bytes.Buffer
	if _, err := pk.WriteTo(&pkBuf); err == nil {
		tmp := filepath.Join(dir, fmt.Sprintf("%s_%s.pk.tmp", circuitID, short))
		dst := filepath.Join(dir, fmt.Sprintf("%s_%s.pk", circuitID, short))
		if os.WriteFile(tmp, pkBuf.Bytes(), 0o600) == nil {
			_ = os.Rename(tmp, dst)
		}
	}
	if _, err := vk.WriteTo(&vkBuf); err == nil {
		tmp := filepath.Join(dir, fmt.Sprintf("%s_%s.vk.tmp", circuitID, short))
		dst := filepath.Join(dir, fmt.Sprintf("%s_%s.vk", circuitID, short))
		if os.WriteFile(tmp, vkBuf.Bytes(), 0o600) == nil {
			_ = os.Rename(tmp, dst)
		}
	}
}

// EnsureOnChainGroth16 compiles or loads the Gear 2 frozen OnChainVerdictCircuit Groth16 keys.
// Fails closed on mainnet unless ceremony-finalized production keys are provided.
func (e *Engine) EnsureOnChainGroth16() (*compiledGroth16, error) {
	e.mu.Lock()
	if e.groth16 != nil {
		g := e.groth16
		e.mu.Unlock()
		return g, nil
	}
	e.mu.Unlock()

	ccs, err := frontend.Compile(ecc.BN254.ScalarField(), r1cs.NewBuilder, &circuits.OnChainVerdictCircuit{})
	if err != nil {
		return nil, fmt.Errorf("zk: compile Groth16 OnChainVerdict: %w", err)
	}

	var pk groth16.ProvingKey
	var vk groth16.VerifyingKey
	production := e.cfg.Groth16IsProduction

	if e.cfg.Groth16PKPath != "" && e.cfg.Groth16VKPath != "" {
		pkRaw, err1 := os.ReadFile(e.cfg.Groth16PKPath)
		vkRaw, err2 := os.ReadFile(e.cfg.Groth16VKPath)
		if err1 != nil || err2 != nil {
			return nil, fmt.Errorf("zk: load ceremony Groth16 keys: pk=%v vk=%v", err1, err2)
		}
		pk = groth16.NewProvingKey(ecc.BN254)
		vk = groth16.NewVerifyingKey(ecc.BN254)
		if _, err := pk.ReadFrom(bytes.NewReader(pkRaw)); err != nil {
			return nil, fmt.Errorf("zk: decode ceremony Groth16 PK: %w", err)
		}
		if _, err := vk.ReadFrom(bytes.NewReader(vkRaw)); err != nil {
			return nil, fmt.Errorf("zk: decode ceremony Groth16 VK: %w", err)
		}
	} else {
		if isMainnet(e.cfg.Network) {
			return nil, ErrMainnetDevGroth16VK
		}
		pk, vk, err = groth16.Setup(ccs)
		if err != nil {
			return nil, fmt.Errorf("zk: dev Groth16 setup: %w", err)
		}
		production = false
	}

	g := &compiledGroth16{ccs: ccs, pk: pk, vk: vk, production: production}
	e.mu.Lock()
	if e.groth16 == nil {
		e.groth16 = g
	}
	res := e.groth16
	e.mu.Unlock()
	return res, nil
}

// ProvePLONK generates a Gear 1 BN254 PLONK ProofEnvelope under bounded concurrency.
func (e *Engine) ProvePLONK(ctx context.Context, circuitID string, assignment frontend.Circuit) (*ProofEnvelope, error) {
	select {
	case e.proveSem <- struct{}{}:
		defer func() { <-e.proveSem }()
	case <-ctx.Done():
		return nil, ctx.Err()
	}

	start := time.Now()
	cp, err := e.ensurePLONK(ctx, circuitID)
	if err != nil {
		return nil, err
	}
	fullW, err := frontend.NewWitness(assignment, ecc.BN254.ScalarField())
	if err != nil {
		return nil, fmt.Errorf("zk: build witness %s: %w", circuitID, err)
	}
	proof, err := plonk.Prove(cp.ccs, cp.pk, fullW)
	if err != nil {
		return nil, fmt.Errorf("zk: PLONK prove %s: %w", circuitID, err)
	}
	var pBuf bytes.Buffer
	if _, err := proof.WriteTo(&pBuf); err != nil {
		return nil, fmt.Errorf("zk: encode PLONK proof: %w", err)
	}
	pubW, err := fullW.Public()
	if err != nil {
		return nil, fmt.Errorf("zk: extract public witness: %w", err)
	}
	pubHex, err := witnessToHexSlice(pubW)
	if err != nil {
		return nil, err
	}
	proofBytes := pBuf.Bytes()
	commit := ComputeProofCommit(circuitID, SchemePLONKBN254, proofBytes, pubHex)
	return &ProofEnvelope{
		CircuitID:       circuitID,
		Scheme:          SchemePLONKBN254,
		ProofBytes:      proofBytes,
		PublicInputsHex: pubHex,
		CommitHex:       commit,
		SRSProvenance:   cp.srsHash,
		ProveDurationMs: time.Since(start).Milliseconds(),
	}, nil
}

// VerifyPLONK verifies a Gear 1 BN254 PLONK ProofEnvelope against canonical BN254 Fr public inputs.
func (e *Engine) VerifyPLONK(ctx context.Context, env *ProofEnvelope) error {
	if env == nil || env.Scheme != SchemePLONKBN254 {
		return errors.New("zk: invalid or non-PLONK proof envelope")
	}
	wantCommit := ComputeProofCommit(env.CircuitID, env.Scheme, env.ProofBytes, env.PublicInputsHex)
	if env.CommitHex != "" && !strings.EqualFold(env.CommitHex, wantCommit) {
		return errors.New("zk: proof envelope commitHex mismatch")
	}
	elems, err := ValidatePublicInputsCanonical(env.PublicInputsHex)
	if err != nil {
		return err
	}
	cp, err := e.ensurePLONK(ctx, env.CircuitID)
	if err != nil {
		return err
	}
	proof := plonk.NewProof(ecc.BN254)
	if _, err := proof.ReadFrom(bytes.NewReader(env.ProofBytes)); err != nil {
		return fmt.Errorf("zk: decode PLONK proof: %w", err)
	}
	pubW, err := hexSliceToPublicWitness(elems)
	if err != nil {
		return err
	}
	if err := plonk.Verify(proof, cp.vk, pubW); err != nil {
		return fmt.Errorf("zk: PLONK verify %s failed: %w", env.CircuitID, err)
	}
	return nil
}

// ProveOnChainVerdict generates a Gear 2 frozen BN254 Groth16 proof (192 bytes) plus raw affine points for Rúnar bn254witness.
func (e *Engine) ProveOnChainVerdict(ctx context.Context, assignment *circuits.OnChainVerdictCircuit) (*ProofEnvelope, *groth16bn254.Proof, error) {
	select {
	case e.proveSem <- struct{}{}:
		defer func() { <-e.proveSem }()
	case <-ctx.Done():
		return nil, nil, ctx.Err()
	}

	start := time.Now()
	g, err := e.EnsureOnChainGroth16()
	if err != nil {
		return nil, nil, err
	}
	fullW, err := frontend.NewWitness(assignment, ecc.BN254.ScalarField())
	if err != nil {
		return nil, nil, fmt.Errorf("zk: build Groth16 witness: %w", err)
	}
	proof, err := groth16.Prove(g.ccs, g.pk, fullW)
	if err != nil {
		return nil, nil, fmt.Errorf("zk: Groth16 prove: %w", err)
	}
	var pBuf bytes.Buffer
	if _, err := proof.WriteTo(&pBuf); err != nil {
		return nil, nil, fmt.Errorf("zk: encode Groth16 proof: %w", err)
	}
	pubW, err := fullW.Public()
	if err != nil {
		return nil, nil, err
	}
	pubHex, err := witnessToHexSlice(pubW)
	if err != nil {
		return nil, nil, err
	}
	proofBytes := pBuf.Bytes()
	env := &ProofEnvelope{
		CircuitID:       CircuitOnChainVerdict,
		Scheme:          SchemeGroth16BN254,
		ProofBytes:      proofBytes,
		PublicInputsHex: pubHex,
		CommitHex:       ComputeProofCommit(CircuitOnChainVerdict, SchemeGroth16BN254, proofBytes, pubHex),
		ProveDurationMs: time.Since(start).Milliseconds(),
	}
	concreteProof, _ := proof.(*groth16bn254.Proof)
	return env, concreteProof, nil
}

// VerifyOnChainVerdict verifies a Gear 2 BN254 Groth16 ProofEnvelope off-chain in pure Go.
func (e *Engine) VerifyOnChainVerdict(env *ProofEnvelope) error {
	if env == nil || env.Scheme != SchemeGroth16BN254 || env.CircuitID != CircuitOnChainVerdict {
		return errors.New("zk: invalid Gear 2 Groth16 envelope")
	}
	elems, err := ValidatePublicInputsCanonical(env.PublicInputsHex)
	if err != nil {
		return err
	}
	g, err := e.EnsureOnChainGroth16()
	if err != nil {
		return err
	}
	proof := groth16.NewProof(ecc.BN254)
	if _, err := proof.ReadFrom(bytes.NewReader(env.ProofBytes)); err != nil {
		return fmt.Errorf("zk: decode Groth16 proof: %w", err)
	}
	pubW, err := hexSliceToPublicWitness(elems)
	if err != nil {
		return err
	}
	if err := groth16.Verify(proof, g.vk, pubW); err != nil {
		return fmt.Errorf("zk: Groth16 verify failed: %w", err)
	}
	return nil
}

// ExportOnChainVerdictVKJSON exports the Gear 2 BN254 Groth16 verifying key in Rúnar's `--groth16-wa-vk` JSON format
// with pre-negated G2 points (BetaNegG2, GammaNegG2, DeltaNegG2) matching bn254witness conventions.
func (e *Engine) ExportOnChainVerdictVKJSON(ceremonyDigest string) ([]byte, *RunarGroth16VKJSON, error) {
	g, err := e.EnsureOnChainGroth16()
	if err != nil {
		return nil, nil, err
	}
	vk, ok := g.vk.(*groth16bn254.VerifyingKey)
	if !ok {
		return nil, nil, errors.New("zk: unexpected Groth16 VK concrete type")
	}
	var negBeta, negGamma, negDelta bn254.G2Affine
	negBeta.Neg(&vk.G2.Beta)
	negGamma.Neg(&vk.G2.Gamma)
	negDelta.Neg(&vk.G2.Delta)

	g1Str := func(p bn254.G1Affine) [2]string {
		var x, y big.Int
		p.X.BigInt(&x)
		p.Y.BigInt(&y)
		return [2]string{x.String(), y.String()}
	}
	g2Str := func(p bn254.G2Affine) [4]string {
		var x0, x1, y0, y1 big.Int
		p.X.A0.BigInt(&x0)
		p.X.A1.BigInt(&x1)
		p.Y.A0.BigInt(&y0)
		p.Y.A1.BigInt(&y1)
		return [4]string{x0.String(), x1.String(), y0.String(), y1.String()}
	}
	ic := make([][2]string, len(vk.G1.K))
	for i, pt := range vk.G1.K {
		ic[i] = g1Str(pt)
	}
	out := &RunarGroth16VKJSON{
		CircuitID:       CircuitOnChainVerdict,
		NumPubInputs:    len(vk.G1.K) - 1,
		ProductionReady: g.production,
		CeremonyDigest:  ceremonyDigest,
		AlphaG1:         g1Str(vk.G1.Alpha),
		BetaNegG2:       g2Str(negBeta),
		GammaNegG2:      g2Str(negGamma),
		DeltaNegG2:      g2Str(negDelta),
		IC:              ic,
	}
	raw, err := json.MarshalIndent(out, "", "  ")
	if err != nil {
		return nil, nil, err
	}
	return raw, out, nil
}

func witnessToHexSlice(pubW witness.Witness) ([]string, error) {
	vec, ok := pubW.Vector().(fr.Vector)
	if !ok {
		return nil, errors.New("zk: unexpected public witness vector type")
	}
	out := make([]string, len(vec))
	for i := range vec {
		out[i] = poseidon2.FrToHex(vec[i])
	}
	return out, nil
}

func hexSliceToPublicWitness(elems []fr.Element) (witness.Witness, error) {
	w, err := witness.New(ecc.BN254.ScalarField())
	if err != nil {
		return nil, err
	}
	ch := make(chan any, len(elems))
	for i := range elems {
		ch <- elems[i]
	}
	close(ch)
	if err := w.Fill(len(elems), 0, ch); err != nil {
		return nil, fmt.Errorf("zk: fill public witness: %w", err)
	}
	return w, nil
}
