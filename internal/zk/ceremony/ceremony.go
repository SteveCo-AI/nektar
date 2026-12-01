package ceremony

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"math/bits"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/consensys/gnark-crypto/ecc"
	"github.com/consensys/gnark/backend/groth16/bn254/mpcsetup"
	csbn254 "github.com/consensys/gnark/constraint/bn254"
	"github.com/consensys/gnark/frontend"
	"github.com/consensys/gnark/frontend/cs/r1cs"

	"github.com/kryptokrates/nektar/internal/zk"
	"github.com/kryptokrates/nektar/internal/zk/circuits"
)

const (
	// MinMainnetContributors enforces at least 3 independent Phase-2 contributors before mainnet activation.
	MinMainnetContributors = 3
)

// Manifest records the verifiable audit trail of a Nektar Gear 2 BN254 Groth16 MPC ceremony.
type Manifest struct {
	Version            int                  `json:"version"`
	CircuitID          string               `json:"circuitId"`
	DomainSize         uint64               `json:"domainSize"`
	Phase1Source       string               `json:"phase1Source,omitempty"`
	Phase1Contributors int                  `json:"phase1Contributors,omitempty"`
	PTauSHA256         string               `json:"ptauSha256,omitempty"`
	Phase1Digest       string               `json:"phase1Digest"`
	Contributions      []ContributionRecord `json:"contributions"`
	Finalized          bool                 `json:"finalized"`
	BeaconHex          string               `json:"beaconHex,omitempty"`
	VKSHA256           string               `json:"vkSha256,omitempty"`
	PKSHA256           string               `json:"pkSha256,omitempty"`
	CreatedAtUnix      int64                `json:"createdAtUnix"`
	FinalizedUnix      int64                `json:"finalizedUnix,omitempty"`
}

// ContributionRecord binds one participant's sequential Phase-2 contribution file and SHA-256 hash.
type ContributionRecord struct {
	Seq         int    `json:"seq"`
	Participant string `json:"participant"`
	File        string `json:"file"`
	SHA256      string `json:"sha256"`
	CreatedAt   int64  `json:"createdAt"`
}

func compileOnChainVerdictR1CS() (*csbn254.R1CS, uint64, error) {
	ccs, err := frontend.Compile(ecc.BN254.ScalarField(), r1cs.NewBuilder, &circuits.OnChainVerdictCircuit{})
	if err != nil {
		return nil, 0, fmt.Errorf("ceremony: compile OnChainVerdictCircuit: %w", err)
	}
	r1, ok := ccs.(*csbn254.R1CS)
	if !ok {
		return nil, 0, errors.New("ceremony: unexpected R1CS concrete type")
	}
	dom := ecc.NextPowerOfTwo(uint64(r1.GetNbConstraints()))
	return r1, dom, nil
}

// RequiredPhase1Power returns the minimum Powers-of-Tau exponent and domain size (2^power)
// required for the frozen OnChainVerdictCircuit R1CS constraint system.
func RequiredPhase1Power() (uint32, uint64, error) {
	_, dom, err := compileOnChainVerdictR1CS()
	if err != nil {
		return 0, 0, err
	}
	if dom == 0 {
		return 0, 0, errors.New("ceremony: empty constraint domain")
	}
	return uint32(bits.TrailingZeros64(dom)), dom, nil
}

// InitFromPTau initializes a production-grade Gear 2 BN254 Groth16 Phase-2 ceremony workspace in dir
// directly from an audited iden3/snarkjs/Hermez Powers-of-Tau (.ptau) file, eliminating single-party Phase-1 trust.
func InitFromPTau(dir, ptauPath, expectedPTauSHA256, phase1Label string) (*Manifest, error) {
	pow, _, err := RequiredPhase1Power()
	if err != nil {
		return nil, err
	}
	commons, info, err := zk.ImportPTauToPhase1Commons(ptauPath, expectedPTauSHA256, pow)
	if err != nil {
		return nil, fmt.Errorf("ceremony: import ptau Phase-1: %w", err)
	}
	label := strings.TrimSpace(phase1Label)
	if label == "" {
		label = filepath.Base(ptauPath)
	}
	source := label
	if !strings.HasPrefix(source, "ptau:") {
		source = "ptau:" + source
	}
	return InitFromCommons(dir, commons, source, info.SHA256Hex)
}

// InitFromCommons initializes a Gear 2 BN254 Groth16 Phase-2 ceremony workspace in dir from a pre-verified
// Phase-1 mpcsetup.SrsCommons (e.g. imported from Hermez Powers of Tau).
func InitFromCommons(dir string, commons *mpcsetup.SrsCommons, phase1Source, ptauSHA256 string) (*Manifest, error) {
	if commons == nil {
		return nil, errors.New("ceremony: nil phase1 commons")
	}
	phase1Source = strings.TrimSpace(phase1Source)
	if phase1Source == "" {
		return nil, errors.New("ceremony: phase1Source is required")
	}
	if err := os.MkdirAll(dir, 0o750); err != nil {
		return nil, err
	}
	r1, dom, err := compileOnChainVerdictR1CS()
	if err != nil {
		return nil, err
	}
	wantTauG1 := int(2*dom - 1)
	if len(commons.G1.Tau) < wantTauG1 || len(commons.G1.AlphaTau) < int(dom) || len(commons.G1.BetaTau) < int(dom) || len(commons.G2.Tau) < int(dom) {
		return nil, fmt.Errorf("ceremony: phase1 commons too small for domain %d (tauG1=%d alphaTauG1=%d tauG2=%d)",
			dom, len(commons.G1.Tau), len(commons.G1.AlphaTau), len(commons.G2.Tau))
	}
	trimmed := mpcsetup.SrsCommons{}
	trimmed.G1.Tau = commons.G1.Tau[:wantTauG1]
	trimmed.G1.AlphaTau = commons.G1.AlphaTau[:dom]
	trimmed.G1.BetaTau = commons.G1.BetaTau[:dom]
	trimmed.G2.Tau = commons.G2.Tau[:dom]
	trimmed.G2.Beta = commons.G2.Beta

	p1Contributors := 0
	if phase1Source == "dev-single" {
		p1Contributors = 1
	}
	return writeInitialCeremonyState(dir, r1, dom, &trimmed, phase1Source, p1Contributors, strings.ToLower(strings.TrimSpace(ptauSHA256)))
}

// Init creates a dev/test single-party Phase-1 + Phase-2 ceremony workspace in dir for OnChainVerdictCircuit.
// Because Phase 1 uses a single local contributor, Manifest.IsMainnetReady() returns false; production
// mainnet ceremonies MUST use InitFromPTau / InitFromCommons backed by an audited Powers-of-Tau file.
func Init(dir string, phase1Beacon []byte) (*Manifest, error) {
	if err := os.MkdirAll(dir, 0o750); err != nil {
		return nil, err
	}
	r1, dom, err := compileOnChainVerdictR1CS()
	if err != nil {
		return nil, err
	}
	if len(phase1Beacon) == 0 {
		phase1Beacon = []byte("nektar:zk:phase1:bn254:v1")
	}

	var p1 mpcsetup.Phase1
	p1.Initialize(dom)
	p1.Contribute()
	var p1Buf bytes.Buffer
	if _, err := p1.WriteTo(&p1Buf); err != nil {
		return nil, fmt.Errorf("ceremony: encode phase1: %w", err)
	}
	var p1Check mpcsetup.Phase1
	if _, err := p1Check.ReadFrom(bytes.NewReader(p1Buf.Bytes())); err != nil {
		return nil, fmt.Errorf("ceremony: decode phase1: %w", err)
	}
	commons, err := mpcsetup.VerifyPhase1(dom, phase1Beacon, &p1Check)
	if err != nil {
		return nil, fmt.Errorf("ceremony: verify phase1: %w", err)
	}
	return writeInitialCeremonyState(dir, r1, dom, &commons, "dev-single", 1, "")
}

func writeInitialCeremonyState(dir string, r1 *csbn254.R1CS, dom uint64, commons *mpcsetup.SrsCommons, phase1Source string, phase1Contributors int, ptauSHA256 string) (*Manifest, error) {
	var commonsBuf bytes.Buffer
	if _, err := commons.WriteTo(&commonsBuf); err != nil {
		return nil, fmt.Errorf("ceremony: encode commons: %w", err)
	}
	if err := os.WriteFile(filepath.Join(dir, "phase1_commons.bin"), commonsBuf.Bytes(), 0o600); err != nil {
		return nil, err
	}
	p1Hash := sha256.Sum256(commonsBuf.Bytes())

	var p2 mpcsetup.Phase2
	_ = p2.Initialize(r1, commons)

	var p2Buf bytes.Buffer
	if _, err := p2.WriteTo(&p2Buf); err != nil {
		return nil, fmt.Errorf("ceremony: encode phase2_0: %w", err)
	}
	initFile := "phase2_0000.bin"
	if err := os.WriteFile(filepath.Join(dir, initFile), p2Buf.Bytes(), 0o600); err != nil {
		return nil, err
	}
	p2Hash := sha256.Sum256(p2Buf.Bytes())

	m := &Manifest{
		Version:            1,
		CircuitID:          "onchain_verdict_v1",
		DomainSize:         dom,
		Phase1Source:       phase1Source,
		Phase1Contributors: phase1Contributors,
		PTauSHA256:         ptauSHA256,
		Phase1Digest:       hex.EncodeToString(p1Hash[:]),
		Contributions: []ContributionRecord{
			{Seq: 0, Participant: "genesis", File: initFile, SHA256: hex.EncodeToString(p2Hash[:]), CreatedAt: time.Now().Unix()},
		},
		CreatedAtUnix: time.Now().Unix(),
	}
	if err := saveManifest(dir, m); err != nil {
		return nil, err
	}
	return m, nil
}

// Contribute adds one independent participant's randomness to the Phase-2 ceremony in dir and verifies the update proof.
func Contribute(dir, participant string) (*ContributionRecord, error) {
	m, err := LoadManifest(dir)
	if err != nil {
		return nil, err
	}
	if m.Finalized {
		return nil, errors.New("ceremony: already finalized")
	}
	if len(m.Contributions) == 0 {
		return nil, errors.New("ceremony: empty contribution chain")
	}
	last := m.Contributions[len(m.Contributions)-1]
	prevRaw, err := os.ReadFile(filepath.Join(dir, last.File))
	if err != nil {
		return nil, err
	}
	var prev, cur mpcsetup.Phase2
	if _, err := prev.ReadFrom(bytes.NewReader(prevRaw)); err != nil {
		return nil, fmt.Errorf("ceremony: decode previous contribution: %w", err)
	}
	if _, err := cur.ReadFrom(bytes.NewReader(prevRaw)); err != nil {
		return nil, fmt.Errorf("ceremony: clone previous contribution: %w", err)
	}
	cur.Contribute()
	if err := prev.Verify(&cur); err != nil {
		return nil, fmt.Errorf("ceremony: self-verify contribution failed: %w", err)
	}
	var outBuf bytes.Buffer
	if _, err := cur.WriteTo(&outBuf); err != nil {
		return nil, fmt.Errorf("ceremony: encode contribution: %w", err)
	}
	nextSeq := last.Seq + 1
	fname := fmt.Sprintf("phase2_%04d.bin", nextSeq)
	if err := os.WriteFile(filepath.Join(dir, fname), outBuf.Bytes(), 0o600); err != nil {
		return nil, err
	}
	sum := sha256.Sum256(outBuf.Bytes())
	rec := ContributionRecord{
		Seq:         nextSeq,
		Participant: participant,
		File:        fname,
		SHA256:      hex.EncodeToString(sum[:]),
		CreatedAt:   time.Now().Unix(),
	}
	m.Contributions = append(m.Contributions, rec)
	if err := saveManifest(dir, m); err != nil {
		return nil, err
	}
	return &rec, nil
}

// VerifyTranscript cryptographically verifies phase1_commons integrity and every sequential Phase-2 contribution link in dir.
func VerifyTranscript(dir string) (*Manifest, error) {
	m, err := LoadManifest(dir)
	if err != nil {
		return nil, err
	}
	if len(m.Contributions) < 2 {
		return nil, errors.New("ceremony: requires at least 1 contribution beyond genesis")
	}
	commonsRaw, err := os.ReadFile(filepath.Join(dir, "phase1_commons.bin"))
	if err != nil {
		return nil, fmt.Errorf("ceremony: read phase1_commons.bin: %w", err)
	}
	cSum := sha256.Sum256(commonsRaw)
	if hex.EncodeToString(cSum[:]) != m.Phase1Digest {
		return nil, errors.New("ceremony: phase1_commons.bin sha256 mismatch")
	}
	var commons mpcsetup.SrsCommons
	if _, err := commons.ReadFrom(bytes.NewReader(commonsRaw)); err != nil {
		return nil, fmt.Errorf("ceremony: decode phase1_commons.bin: %w", err)
	}
	r1, _, err := compileOnChainVerdictR1CS()
	if err != nil {
		return nil, err
	}
	var genesisCheck mpcsetup.Phase2
	_ = genesisCheck.Initialize(r1, &commons)
	var genBuf bytes.Buffer
	if _, err := genesisCheck.WriteTo(&genBuf); err != nil {
		return nil, err
	}
	genSum := sha256.Sum256(genBuf.Bytes())
	if hex.EncodeToString(genSum[:]) != m.Contributions[0].SHA256 {
		return nil, errors.New("ceremony: phase2 genesis does not match OnChainVerdictCircuit + phase1 commons")
	}
	var prev mpcsetup.Phase2
	for i, c := range m.Contributions {
		baseName := filepath.Base(c.File)
		if baseName == "." || baseName == ".." || baseName != c.File {
			return nil, fmt.Errorf("ceremony: invalid contribution filename %q", c.File)
		}
		raw, err := os.ReadFile(filepath.Join(dir, baseName))
		if err != nil {
			return nil, fmt.Errorf("ceremony: read %s: %w", c.File, err)
		}
		sum := sha256.Sum256(raw)
		if hex.EncodeToString(sum[:]) != c.SHA256 {
			return nil, fmt.Errorf("ceremony: sha256 mismatch on %s", c.File)
		}
		var cur mpcsetup.Phase2
		if _, err := cur.ReadFrom(bytes.NewReader(raw)); err != nil {
			return nil, fmt.Errorf("ceremony: decode %s: %w", c.File, err)
		}
		if i > 0 {
			if err := prev.Verify(&cur); err != nil {
				return nil, fmt.Errorf("ceremony: invalid transition %d -> %d (%s): %w", i-1, i, c.Participant, err)
			}
		}
		prev = cur
	}
	return m, nil
}

// Finalize applies a public random beacon (e.g. League of Entropy / future BSV block hash), seals the Groth16 PK/VK,
// and writes `onchain_verdict.pk` and `onchain_verdict.vk` into dir.
func Finalize(dir string, beacon []byte) (*Manifest, error) {
	if len(beacon) == 0 {
		return nil, errors.New("ceremony: non-empty public beacon is required")
	}
	m, err := VerifyTranscript(dir)
	if err != nil {
		return nil, err
	}
	commonsRaw, err := os.ReadFile(filepath.Join(dir, "phase1_commons.bin"))
	if err != nil {
		return nil, err
	}
	cSum := sha256.Sum256(commonsRaw)
	if hex.EncodeToString(cSum[:]) != m.Phase1Digest {
		return nil, errors.New("ceremony: phase1_commons.bin sha256 mismatch")
	}
	lastRaw, err := os.ReadFile(filepath.Join(dir, m.Contributions[len(m.Contributions)-1].File))
	if err != nil {
		return nil, err
	}
	var commons mpcsetup.SrsCommons
	if _, err := commons.ReadFrom(bytes.NewReader(commonsRaw)); err != nil {
		return nil, err
	}
	r1, _, err := compileOnChainVerdictR1CS()
	if err != nil {
		return nil, err
	}
	var genesisCheck mpcsetup.Phase2
	evals := genesisCheck.Initialize(r1, &commons)
	var genBuf bytes.Buffer
	if _, err := genesisCheck.WriteTo(&genBuf); err != nil {
		return nil, err
	}
	genSum := sha256.Sum256(genBuf.Bytes())
	if hex.EncodeToString(genSum[:]) != m.Contributions[0].SHA256 {
		return nil, errors.New("ceremony: phase2 genesis does not match OnChainVerdictCircuit + phase1 commons")
	}
	var last mpcsetup.Phase2
	if _, err := last.ReadFrom(bytes.NewReader(lastRaw)); err != nil {
		return nil, err
	}

	pk, vk := last.Seal(&commons, &evals, beacon)
	var pkBuf, vkBuf bytes.Buffer
	if _, err := pk.WriteTo(&pkBuf); err != nil {
		return nil, err
	}
	if _, err := vk.WriteTo(&vkBuf); err != nil {
		return nil, err
	}
	if err := os.WriteFile(filepath.Join(dir, "onchain_verdict.pk"), pkBuf.Bytes(), 0o600); err != nil {
		return nil, err
	}
	if err := os.WriteFile(filepath.Join(dir, "onchain_verdict.vk"), vkBuf.Bytes(), 0o644); err != nil {
		return nil, err
	}
	pkSum := sha256.Sum256(pkBuf.Bytes())
	vkSum := sha256.Sum256(vkBuf.Bytes())
	m.Finalized = true
	m.BeaconHex = hex.EncodeToString(beacon)
	m.PKSHA256 = hex.EncodeToString(pkSum[:])
	m.VKSHA256 = hex.EncodeToString(vkSum[:])
	m.FinalizedUnix = time.Now().Unix()
	if err := saveManifest(dir, m); err != nil {
		return nil, err
	}
	return m, nil
}

// IsMainnetReady returns true iff m is finalized with at least MinMainnetContributors independent Phase-2
// participants beyond genesis AND Phase 1 is backed either by an audited Powers-of-Tau file (ptau:<label> + PTauSHA256)
// or by at least MinMainnetContributors independent Phase-1 contributors.
func (m *Manifest) IsMainnetReady() bool {
	if m == nil || !m.Finalized || m.VKSHA256 == "" || m.BeaconHex == "" {
		return false
	}
	if len(m.Contributions)-1 < MinMainnetContributors {
		return false
	}
	if m.PTauSHA256 != "" && strings.HasPrefix(m.Phase1Source, "ptau:") {
		return true
	}
	return m.Phase1Contributors >= MinMainnetContributors
}

// LoadManifest reads ceremony manifest.json from dir.
func LoadManifest(dir string) (*Manifest, error) {
	raw, err := os.ReadFile(filepath.Join(dir, "manifest.json"))
	if err != nil {
		return nil, err
	}
	var m Manifest
	if err := json.Unmarshal(raw, &m); err != nil {
		return nil, err
	}
	return &m, nil
}

func saveManifest(dir string, m *Manifest) error {
	raw, err := json.MarshalIndent(m, "", "  ")
	if err != nil {
		return err
	}
	return os.WriteFile(filepath.Join(dir, "manifest.json"), raw, 0o644)
}
