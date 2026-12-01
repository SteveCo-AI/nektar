package zk

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"math/big"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"

	"github.com/consensys/gnark-crypto/ecc/bn254/kzg"
	"github.com/consensys/gnark/backend/plonk"
	"github.com/consensys/gnark/constraint"

	"github.com/kryptokrates/nektar/internal/core"
)

const (
	// SchemePLONKBN254 identifies Gear 1 universal-SRS BN254 PLONK proofs.
	SchemePLONKBN254 = "plonk-bn254-v1"
	// SchemeGroth16BN254 identifies Gear 2 frozen BN254 Groth16 proofs verified by BSV miners.
	SchemeGroth16BN254 = "groth16-bn254-v1"

	// DefaultUniversalSRSFile is the cached canonical KZG SRS filename under <dataDir>/zk/.
	DefaultUniversalSRSFile = "bn254_kzg_universal.srs"
	// MaxSRSBytes caps downloaded SRS files (64 MiB).
	MaxSRSBytes = 64 << 20
)

var (
	// ErrMainnetDevSRSDisallowed refuses non-ceremony synthetic SRS on BSV Mainnet fail-closed.
	ErrMainnetDevSRSDisallowed = errors.New("zk: synthetic/dev SRS is forbidden on BSV mainnet; set NEKTAR_ZK_SRS_PATH or run `nektar zk init` with a verified universal SRS")
	// ErrSRSChecksumMismatch refuses any SRS whose SHA-256 fails the pinned digest.
	ErrSRSChecksumMismatch = errors.New("zk: universal SRS SHA-256 checksum mismatch")
)

// SRSConfig configures universal KZG SRS loading, lazy fetching, and mainnet enforcement.
type SRSConfig struct {
	DataDir          string // e.g. ~/.nektar (cache stored under <DataDir>/zk/)
	Network          string // memory | regtest | testnet | main
	SRSPath          string // explicit override (or NEKTAR_ZK_SRS_PATH)
	DownloadURL      string // optional HTTPS mirror for universal Powers-of-Tau SRS (or NEKTAR_ZK_SRS_URL)
	ExpectedSHA256   string // required when downloading remote SRS (or NEKTAR_ZK_SRS_SHA256)
	AllowSynthetic   bool   // permitted on memory/regtest/testnet dev; ALWAYS refused on main
	HTTPClient       *http.Client
}

// LoadedSRS bundles the canonical and Lagrange-basis BN254 KZG SRS for a constraint system plus its provenance digest.
type LoadedSRS struct {
	Canonical kzg.SRS
	Lagrange  kzg.SRS
	SHA256Hex string
	Synthetic bool
}

type srsManager struct {
	cfg      SRSConfig
	mu       sync.Mutex
	baseSRS  *kzg.SRS
	baseHash string
	synth    bool
}

func newSRSManager(cfg SRSConfig) *srsManager {
	if cfg.SRSPath == "" {
		cfg.SRSPath = strings.TrimSpace(os.Getenv("NEKTAR_ZK_SRS_PATH"))
	}
	if cfg.DownloadURL == "" {
		cfg.DownloadURL = strings.TrimSpace(os.Getenv("NEKTAR_ZK_SRS_URL"))
	}
	if cfg.ExpectedSHA256 == "" {
		cfg.ExpectedSHA256 = strings.ToLower(strings.TrimSpace(os.Getenv("NEKTAR_ZK_SRS_SHA256")))
	}
	return &srsManager{cfg: cfg}
}

func isMainnet(network string) bool {
	n := strings.ToLower(strings.TrimSpace(network))
	return n == "main" || n == "mainnet"
}

func (m *srsManager) cacheDir() string {
	if strings.TrimSpace(m.cfg.DataDir) == "" {
		return ""
	}
	return filepath.Join(m.cfg.DataDir, "zk")
}

// ResolveForCS returns canonical + Lagrange KZG SRS sized for ccs, caching on disk when DataDir is set.
func (m *srsManager) ResolveForCS(ctx context.Context, ccs constraint.ConstraintSystem) (*LoadedSRS, error) {
	sizeCanon, sizeLagrange := plonk.SRSSize(ccs)
	if sizeCanon < 2 {
		sizeCanon = 2
	}
	if sizeLagrange < 2 {
		sizeLagrange = 2
	}

	m.mu.Lock()
	defer m.mu.Unlock()

	if err := m.ensureBaseLocked(ctx, uint64(sizeCanon)); err != nil {
		return nil, err
	}
	if len(m.baseSRS.Pk.G1) < sizeCanon {
		// Re-expand synthetic SRS on non-mainnet if a larger circuit is compiled after a smaller one.
		if !m.synth || isMainnet(m.cfg.Network) {
			return nil, fmt.Errorf("zk: loaded universal SRS size %d < required %d", len(m.baseSRS.Pk.G1), sizeCanon)
		}
		if err := m.generateSyntheticLocked(uint64(sizeCanon)); err != nil {
			return nil, err
		}
	}

	// Slice canonical SRS to exact required power without mutating baseSRS.
	canon := kzg.SRS{
		Pk: kzg.ProvingKey{G1: append([]kzg.Digest(nil), m.baseSRS.Pk.G1[:sizeCanon]...)},
		Vk: m.baseSRS.Vk,
	}
	lagG1, err := kzg.ToLagrangeG1(canon.Pk.G1[:sizeLagrange])
	if err != nil {
		return nil, fmt.Errorf("zk: compute Lagrange SRS (%d): %w", sizeLagrange, err)
	}
	lag := kzg.SRS{
		Pk: kzg.ProvingKey{G1: lagG1},
		Vk: canon.Vk,
	}
	return &LoadedSRS{
		Canonical: canon,
		Lagrange:  lag,
		SHA256Hex: m.baseHash,
		Synthetic: m.synth,
	}, nil
}

func (m *srsManager) ensureBaseLocked(ctx context.Context, minSize uint64) error {
	if m.baseSRS != nil && uint64(len(m.baseSRS.Pk.G1)) >= minSize {
		return nil
	}

	// 1. Explicit SRSPath or existing cached file under <DataDir>/zk/bn254_kzg_universal.srs.
	path := m.cfg.SRSPath
	if path == "" && m.cacheDir() != "" {
		cand := filepath.Join(m.cacheDir(), DefaultUniversalSRSFile)
		if _, err := os.Stat(cand); err == nil {
			path = cand
		}
	}
	if path != "" {
		if err := m.loadSRSFileLocked(path, m.cfg.ExpectedSHA256); err == nil {
			if uint64(len(m.baseSRS.Pk.G1)) >= minSize {
				return nil
			}
		} else if m.cfg.SRSPath != "" {
			// Explicit override MUST fail closed.
			return err
		}
	}

	// 2. Lazy HTTPS download with mandatory SHA-256 verification when configured.
	if m.cfg.DownloadURL != "" {
		if m.cfg.ExpectedSHA256 == "" {
			return errors.New("zk: remote SRS download requires pinned ExpectedSHA256")
		}
		if err := m.downloadAndCacheSRSLocked(ctx); err != nil {
			return err
		}
		if uint64(len(m.baseSRS.Pk.G1)) >= minSize {
			return nil
		}
		return fmt.Errorf("zk: downloaded SRS size %d < required %d", len(m.baseSRS.Pk.G1), minSize)
	}

	// 3. On BSV Mainnet, synthetic/dev SRS is strictly forbidden (fail-closed).
	if isMainnet(m.cfg.Network) {
		return ErrMainnetDevSRSDisallowed
	}
	if !m.cfg.AllowSynthetic && m.cfg.Network != "memory" && m.cfg.Network != "regtest" && m.cfg.Network != "testnet" && m.cfg.Network != "" {
		return ErrMainnetDevSRSDisallowed
	}
	return m.generateSyntheticLocked(minSize)
}

func (m *srsManager) loadSRSFileLocked(path, expectedSHA256 string) error {
	if isMainnet(m.cfg.Network) && strings.TrimSpace(expectedSHA256) == "" {
		return fmt.Errorf("%w: NEKTAR_ZK_SRS_SHA256 must be pinned on mainnet", ErrMainnetDevSRSDisallowed)
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		return fmt.Errorf("zk: read SRS %s: %w", path, err)
	}
	sum := sha256.Sum256(raw)
	gotHex := hex.EncodeToString(sum[:])
	if expectedSHA256 != "" && !strings.EqualFold(gotHex, expectedSHA256) {
		return fmt.Errorf("%w: got %s want %s", ErrSRSChecksumMismatch, gotHex, expectedSHA256)
	}
	var s kzg.SRS
	if _, err := s.ReadFrom(bytes.NewReader(raw)); err != nil {
		return fmt.Errorf("zk: decode SRS %s: %w", path, err)
	}
	m.baseSRS = &s
	m.baseHash = gotHex
	m.synth = false
	return nil
}

func (m *srsManager) downloadAndCacheSRSLocked(ctx context.Context) error {
	hc := m.cfg.HTTPClient
	if hc == nil {
		hc = core.SafeHTTPClientForNetwork(m.cfg.Network, 0)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, m.cfg.DownloadURL, nil)
	if err != nil {
		return fmt.Errorf("zk: build SRS download request: %w", err)
	}
	resp, err := hc.Do(req)
	if err != nil {
		return fmt.Errorf("zk: fetch universal SRS: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("zk: fetch universal SRS status %d", resp.StatusCode)
	}
	raw, err := io.ReadAll(io.LimitReader(resp.Body, MaxSRSBytes+1))
	if err != nil {
		return fmt.Errorf("zk: read universal SRS body: %w", err)
	}
	if len(raw) > MaxSRSBytes {
		return fmt.Errorf("zk: universal SRS exceeds %d byte cap", MaxSRSBytes)
	}
	sum := sha256.Sum256(raw)
	gotHex := hex.EncodeToString(sum[:])
	if !strings.EqualFold(gotHex, m.cfg.ExpectedSHA256) {
		return fmt.Errorf("%w: got %s want %s", ErrSRSChecksumMismatch, gotHex, m.cfg.ExpectedSHA256)
	}
	var s kzg.SRS
	if _, err := s.ReadFrom(bytes.NewReader(raw)); err != nil {
		return fmt.Errorf("zk: decode downloaded SRS: %w", err)
	}
	if dir := m.cacheDir(); dir != "" {
		if err := os.MkdirAll(dir, 0o700); err == nil {
			dst := filepath.Join(dir, DefaultUniversalSRSFile)
			tmp := dst + ".tmp"
			if wErr := os.WriteFile(tmp, raw, 0o600); wErr == nil {
				_ = os.Rename(tmp, dst)
			}
		}
	}
	m.baseSRS = &s
	m.baseHash = gotHex
	m.synth = false
	return nil
}

// generateSyntheticLocked constructs a deterministic non-mainnet BN254 KZG SRS so testnet/regtest/unit tests
// run zero-config out of the box without network access while keeping mainnet strictly fail-closed.
func (m *srsManager) generateSyntheticLocked(minSize uint64) error {
	sz := uint64(1 << 14) // 16384 minimum
	for sz < minSize {
		sz <<= 1
	}
	// Check local dev-only temp cache so repeated non-mainnet runs skip regenerating the identical deterministic SRS.
	devCacheDir := filepath.Join(os.TempDir(), "nektar-zk-dev-cache")
	devFile := filepath.Join(devCacheDir, fmt.Sprintf("dev_srs_%d_v1.bin", sz))
	if raw, err := os.ReadFile(devFile); err == nil && len(raw) > 0 {
		var s kzg.SRS
		if _, rErr := s.ReadFrom(bytes.NewReader(raw)); rErr == nil && uint64(len(s.Pk.G1)) >= sz {
			sum := sha256.Sum256(raw)
			m.baseSRS = &s
			m.baseHash = "dev-" + hex.EncodeToString(sum[:16])
			m.synth = true
			return nil
		}
	}
	// Deterministic non-mainnet seed (never accepted on mainnet).
	seedHash := sha256.Sum256([]byte("nektar:zk:dev-srs:bn254:v1"))
	alpha := new(big.Int).SetBytes(seedHash[:31])
	s, err := kzg.NewSRS(sz, alpha)
	if err != nil {
		return fmt.Errorf("zk: generate dev SRS (%d): %w", sz, err)
	}
	var buf bytes.Buffer
	if _, err := s.WriteTo(&buf); err != nil {
		return fmt.Errorf("zk: encode dev SRS: %w", err)
	}
	raw := buf.Bytes()
	if os.MkdirAll(devCacheDir, 0o700) == nil {
		tmp := devFile + ".tmp"
		if os.WriteFile(tmp, raw, 0o600) == nil {
			_ = os.Rename(tmp, devFile)
		}
	}
	sum := sha256.Sum256(raw)
	m.baseSRS = s
	m.baseHash = "dev-" + hex.EncodeToString(sum[:16])
	m.synth = true
	return nil
}
