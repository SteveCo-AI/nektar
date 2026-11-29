package sandbox

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/kryptokrates/nektar/internal/core"
)

const (
	// SkillManifestMediaType identifies a signed Active .nkt WASM skill manifest BlobObject.
	SkillManifestMediaType = "application/vnd.nektar.skill-manifest+json"
	// SkillWasmMediaType identifies a WebAssembly module BlobObject inside an Active .nkt capsule.
	SkillWasmMediaType = "application/wasm"
	// SkillSchemaVersion is the canonical Active .nkt skill manifest schema version.
	SkillSchemaVersion = "nektar-skill-v1"

	// DefaultMaxMemoryPages = 256 pages (16 MiB).
	DefaultMaxMemoryPages uint32 = 256
	// HardMaxMemoryPages = 1024 pages (64 MiB).
	HardMaxMemoryPages uint32 = 1024
	// DefaultMaxTimeoutMs = 2000ms.
	DefaultMaxTimeoutMs int64 = 2000
	// HardMaxTimeoutMs = 5000ms.
	HardMaxTimeoutMs int64 = 5000
	// MaxWasmModuleBytes caps a single Active .nkt WASM binary at 8 MiB.
	MaxWasmModuleBytes = 8 << 20
	// MaxSkillOutputBytes caps stdout/return bytes from a skill execution at 1 MiB.
	MaxSkillOutputBytes = 1 << 20
)

var tagSkillManifestV1 = []byte("nektar/skill-manifest/v1")

// CapabilityReq declares one typed Tier-1 host capability requested by a WASM skill.
type CapabilityReq struct {
	Action      string `json:"action"` // cap_recall | cap_remember | cap_fs_read | cap_http
	TargetShard string `json:"targetShard,omitempty"`
	TargetHost  string `json:"targetHost,omitempty"`
	TargetPath  string `json:"targetPath,omitempty"`
}

// SkillManifest describes a signed WebAssembly module bundled inside an Active .nkt capsule.
type SkillManifest struct {
	SchemaVersion   string          `json:"schemaVersion"`
	Name            string          `json:"name"`
	Version         string          `json:"version"`
	Description     string          `json:"description,omitempty"`
	Tier            int             `json:"tier"` // 0 = pure deterministic zero-IO, 1 = Cedar-gated hostcalls
	WasmPath        string          `json:"wasmPath"`
	WasmSHA256      string          `json:"wasmSha256"`
	Entrypoint      string          `json:"entrypoint,omitempty"` // default "_start" (WASI) or exported func name
	MaxMemoryPages  uint32          `json:"maxMemoryPages,omitempty"`
	MaxTimeoutMs    int64           `json:"maxTimeoutMs,omitempty"`
	RequestedCaps   []CapabilityReq `json:"requestedCaps,omitempty"`
	InputSchema     json.RawMessage `json:"inputSchema,omitempty"`
	OutputSchema    json.RawMessage `json:"outputSchema,omitempty"`
	AuthorPubHex    string          `json:"authorPubHex"`
	SignatureDERHex string          `json:"signatureDerHex,omitempty"`
}

// Normalize applies safe defaults for omitted limits.
func (m *SkillManifest) Normalize() {
	if m.SchemaVersion == "" {
		m.SchemaVersion = SkillSchemaVersion
	}
	if m.Entrypoint == "" {
		m.Entrypoint = "_start"
	}
	if m.MaxMemoryPages == 0 {
		m.MaxMemoryPages = DefaultMaxMemoryPages
	}
	if m.MaxTimeoutMs <= 0 {
		m.MaxTimeoutMs = DefaultMaxTimeoutMs
	}
	m.WasmSHA256 = strings.ToLower(strings.TrimSpace(m.WasmSHA256))
	m.AuthorPubHex = strings.ToLower(strings.TrimSpace(m.AuthorPubHex))
}

// Validate checks manifest structural, tier, capability, and resource-bound invariants.
func (m SkillManifest) Validate() error {
	if m.SchemaVersion != SkillSchemaVersion {
		return fmt.Errorf("sandbox: unsupported skill manifest schemaVersion %q", m.SchemaVersion)
	}
	if strings.TrimSpace(m.Name) == "" {
		return errors.New("sandbox: skill manifest missing name")
	}
	if m.Tier != 0 && m.Tier != 1 {
		return fmt.Errorf("sandbox: invalid skill tier %d (must be 0 or 1)", m.Tier)
	}
	if strings.TrimSpace(m.WasmPath) == "" {
		return errors.New("sandbox: skill manifest missing wasmPath")
	}
	if h, err := hex.DecodeString(strings.TrimSpace(m.WasmSHA256)); err != nil || len(h) != 32 {
		return errors.New("sandbox: skill manifest wasmSha256 must be 32-byte hex")
	}
	if m.MaxMemoryPages == 0 || m.MaxMemoryPages > HardMaxMemoryPages {
		return fmt.Errorf("sandbox: maxMemoryPages %d out of range [1..%d]", m.MaxMemoryPages, HardMaxMemoryPages)
	}
	if m.MaxTimeoutMs <= 0 || m.MaxTimeoutMs > HardMaxTimeoutMs {
		return fmt.Errorf("sandbox: maxTimeoutMs %d out of range [1..%d]", m.MaxTimeoutMs, HardMaxTimeoutMs)
	}
	if m.Tier == 0 && len(m.RequestedCaps) > 0 {
		return errors.New("sandbox: tier 0 pure deterministic skill must not declare requestedCaps")
	}
	for i, capReq := range m.RequestedCaps {
		switch capReq.Action {
		case "cap_recall", "cap_remember", "cap_fs_read", "cap_http":
		default:
			return fmt.Errorf("sandbox: requestedCaps[%d] unknown action %q", i, capReq.Action)
		}
	}
	if strings.TrimSpace(m.AuthorPubHex) == "" {
		return errors.New("sandbox: skill manifest missing authorPubHex")
	}
	return nil
}

// SignableDigest returns the domain-separated DSHA-256 digest over the canonical unsigned manifest.
func (m SkillManifest) SignableDigest() ([]byte, error) {
	unsigned := m
	unsigned.SignatureDERHex = ""
	canon, err := core.CanonicalJSON(unsigned)
	if err != nil {
		return nil, fmt.Errorf("sandbox: canonicalize manifest: %w", err)
	}
	return core.DSHA256(core.Concat(tagSkillManifestV1, canon)), nil
}

// ManifestSHA256Hex returns the canonical SHA-256 hex digest of the full signed manifest.
func (m SkillManifest) ManifestSHA256Hex() (string, error) {
	canon, err := core.CanonicalJSON(m)
	if err != nil {
		return "", err
	}
	sum := sha256.Sum256(canon)
	return hex.EncodeToString(sum[:]), nil
}

// Sign computes the canonical manifest digest and attaches SignatureDERHex using signFn.
func (m *SkillManifest) Sign(authorPubHex string, signFn func(digest []byte) ([]byte, error)) error {
	m.AuthorPubHex = strings.ToLower(strings.TrimSpace(authorPubHex))
	m.Normalize()
	if err := m.Validate(); err != nil {
		return err
	}
	digest, err := m.SignableDigest()
	if err != nil {
		return err
	}
	sig, err := signFn(digest)
	if err != nil {
		return fmt.Errorf("sandbox: sign skill manifest: %w", err)
	}
	m.SignatureDERHex = hex.EncodeToString(sig)
	return nil
}

// VerifyManifest validates m's schema, secp256k1 signature, and pinned WASM SHA-256 digest.
func VerifyManifest(m SkillManifest, wasmBytes []byte) error {
	if err := m.Validate(); err != nil {
		return err
	}
	if len(wasmBytes) == 0 || len(wasmBytes) > MaxWasmModuleBytes {
		return fmt.Errorf("sandbox: invalid wasm size %d (max %d)", len(wasmBytes), MaxWasmModuleBytes)
	}
	if len(wasmBytes) < 4 || string(wasmBytes[:4]) != "\x00asm" {
		return errors.New("sandbox: invalid WebAssembly magic header")
	}
	sum := sha256.Sum256(wasmBytes)
	if !strings.EqualFold(hex.EncodeToString(sum[:]), m.WasmSHA256) {
		return fmt.Errorf("sandbox: wasm sha256 mismatch: got %x want %s", sum, m.WasmSHA256)
	}
	if strings.TrimSpace(m.SignatureDERHex) == "" {
		return errors.New("sandbox: skill manifest signature missing")
	}
	digest, err := m.SignableDigest()
	if err != nil {
		return err
	}
	if err := verifyStrictECDSA(m.AuthorPubHex, digest, m.SignatureDERHex); err != nil {
		return fmt.Errorf("sandbox: manifest signature verification failed: %w", err)
	}
	return nil
}

func verifyStrictECDSA(pubHex string, digest []byte, sigHex string) error {
	pub, _, err := core.ParseStrictCompressedPubKey(strings.ToLower(strings.TrimSpace(pubHex)))
	if err != nil {
		return err
	}
	sig, err := core.ParseStrictLowSDER(strings.ToLower(strings.TrimSpace(sigHex)))
	if err != nil {
		return err
	}
	if !sig.Verify(digest, pub) {
		return errors.New("invalid ECDSA signature")
	}
	return nil
}
