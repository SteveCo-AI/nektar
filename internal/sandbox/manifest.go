package sandbox

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"strings"
	"unicode/utf8"

	"github.com/kryptokrates/nektar/internal/core"
	"github.com/kryptokrates/nektar/internal/policy"
)

const (
	// SkillManifestMediaType identifies a signed Active .nkt WASM skill manifest BlobObject.
	SkillManifestMediaType = "application/vnd.nektar.skill-manifest+json"
	// SkillWasmMediaType identifies a WebAssembly module BlobObject inside an Active .nkt capsule.
	SkillWasmMediaType = "application/wasm"
	// SkillSchemaVersion is the v1 Active .nkt skill manifest schema version.
	SkillSchemaVersion = "nektar-skill-v1"
	// SkillSchemaVersionV2 is the v2 Pay-Per-Call Active .nkt skill manifest schema version.
	SkillSchemaVersionV2 = "nektar-skill-v2"

	// IOFormatJSONObject enforces strict UTF-8 JSON object (`{...}` + json.Valid) input/output.
	IOFormatJSONObject = "json_object"
	// IOFormatUTF8Text enforces printable UTF-8 text without NUL/control bytes.
	IOFormatUTF8Text = "utf8_text"
	// IOFormatCustomRE2 enforces caller-supplied anchored Go-RE2 input/output patterns.
	IOFormatCustomRE2 = "custom_re2"

	// ExecutionModeHosted runs the blackbox WASM on the seller's node via HTTP 402 (zero TEE hardware needed).
	ExecutionModeHosted = "hosted"
	// ExecutionModeTEEOnly requires an attested AMD SEV-SNP buyer enclave (fails closed without /dev/sev-guest).
	ExecutionModeTEEOnly = "tee-only"
	// ExecutionModeBoth supports Buyer-TEE when SEV-SNP hardware is present and Seller-Hosted HTTP 402 otherwise.
	ExecutionModeBoth = "both"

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

	// DefaultMaxSkillInputBytes caps Pay-Per-Call skill stdin at 64 KiB by default.
	DefaultMaxSkillInputBytes uint32 = 64 << 10
	// HardMaxSkillInputBytes caps Pay-Per-Call skill stdin at 256 KiB maximum.
	HardMaxSkillInputBytes uint32 = 256 << 10
	// DefaultMaxSkillOutputBytes caps Pay-Per-Call skill stdout at 64 KiB by default.
	DefaultMaxSkillOutputBytes uint32 = 64 << 10
	// MaxSkillOutputBytes caps stdout/return bytes from a skill execution at 1 MiB.
	MaxSkillOutputBytes = 1 << 20
	// MaxSkillRegexPatternBytes caps declarative RE2 regex pattern length at 2 KiB.
	MaxSkillRegexPatternBytes = 2048

	// DefaultJSONObjectRegex matches a single UTF-8 JSON object from start to end of buffer.
	DefaultJSONObjectRegex = `\A\s*\{[\s\S]*\}\s*\z`
	// DefaultUTF8TextRegex matches non-empty printable UTF-8 text without control characters.
	DefaultUTF8TextRegex = `\A[\t\n\r -~\p{L}\p{N}\p{P}\p{S}\p{Zs}]+\z`
)

var (
	tagSkillManifestV1 = []byte("nektar/skill-manifest/v1")
	tagSkillManifestV2 = []byte("nektar/skill-manifest/v2")

	// ErrInputTooLarge indicates stdin exceeded the manifest's MaxInputBytes cap.
	ErrInputTooLarge = errors.New("sandbox: skill input exceeds maxInputBytes")
	// ErrInputValidation indicates stdin failed declarative Go-RE2 / JSON validation before execution.
	ErrInputValidation = errors.New("sandbox: skill input failed validation")
	// ErrOutputTooLarge indicates stdout exceeded the manifest's MaxOutputBytes cap.
	ErrOutputTooLarge = errors.New("sandbox: skill output exceeds maxOutputBytes")
	// ErrOutputValidation indicates stdout failed declarative Go-RE2 / JSON / PII-scrub validation.
	ErrOutputValidation = errors.New("sandbox: skill output failed validation")
)

// CapabilityReq declares one typed Tier-1 host capability requested by a WASM skill.
type CapabilityReq struct {
	Action      string `json:"action"` // cap_recall | cap_remember | cap_fs_read | cap_http
	TargetShard string `json:"targetShard,omitempty"`
	TargetHost  string `json:"targetHost,omitempty"`
	TargetPath  string `json:"targetPath,omitempty"`
}

// SkillManifest describes a signed WebAssembly module bundled inside an Active .nkt capsule.
type SkillManifest struct {
	SchemaVersion          string          `json:"schemaVersion"`
	Name                   string          `json:"name"`
	Version                string          `json:"version"`
	CommitHash             string          `json:"commitHash,omitempty"`
	Description            string          `json:"description,omitempty"`
	Tier                   int             `json:"tier"` // 0 = pure deterministic zero-IO, 1 = Cedar-gated hostcalls
	WasmPath               string          `json:"wasmPath"`
	WasmSHA256             string          `json:"wasmSha256"`
	EncryptedWasm          bool            `json:"encryptedWasm,omitempty"`          // Reserved for PR 2 Buyer-TEE
	KeyCommitHex           string          `json:"keyCommitHex,omitempty"`           // Reserved for PR 2 Buyer-TEE
	Entrypoint             string          `json:"entrypoint,omitempty"`             // default "_start" (WASI) or exported func name
	MaxMemoryPages         uint32          `json:"maxMemoryPages,omitempty"`         // 64 KiB/page
	MaxTimeoutMs           int64           `json:"maxTimeoutMs,omitempty"`           // ms
	IOFormat               string          `json:"ioFormat,omitempty"`               // json_object | utf8_text | custom_re2
	MaxInputBytes          uint32          `json:"maxInputBytes,omitempty"`          // pre-exec input byte limit
	MaxOutputBytes         uint32          `json:"maxOutputBytes,omitempty"`         // pre-receipt output byte limit
	InputRegex             string          `json:"inputRegex,omitempty"`             // linear-time Go-RE2 pattern
	OutputRegex            string          `json:"outputRegex,omitempty"`            // linear-time Go-RE2 pattern
	CallPriceSats          uint64          `json:"callPriceSats,omitempty"`          // Pay-Per-Call price in sats
	ZeroConfMaxSats        uint64          `json:"zeroConfMaxSats,omitempty"`        // max 0-conf price before mined escalation
	SellerPubHex           string            `json:"sellerPubHex,omitempty"`           // BRC-29 payee identity pubkey
	RoyaltySplits          []core.PayeeShare `json:"royaltySplits,omitempty"`          // optional multi-payee basis-point revenue splits
	SellerBboxPubHex       string            `json:"sellerBboxPubHex,omitempty"`       // tm_bbox recipient pubkey (MarketSigner)
	SellerBboxOffice       string          `json:"sellerBboxOffice,omitempty"`       // tm_bbox office name
	ExecutionMode          string          `json:"executionMode,omitempty"`          // hosted | tee-only | both
	AllowedMeasurementsHex []string        `json:"allowedMeasurementsHex,omitempty"` // AMD SEV-SNP SHA-384 pinning
	RequestedCaps          []CapabilityReq `json:"requestedCaps,omitempty"`
	InputSchema            json.RawMessage `json:"inputSchema,omitempty"`
	OutputSchema           json.RawMessage `json:"outputSchema,omitempty"`
	AuthorPubHex           string          `json:"authorPubHex"`
	SignatureDERHex        string          `json:"signatureDerHex,omitempty"`
}

// CompileAnchoredRE2 validates and compiles a declarative Go-RE2 pattern wrapped in `\A(?:...)\z`
// so partial matches, embedded NULs, or multiline trailing-byte smuggling are impossible.
func CompileAnchoredRE2(pattern string) (*regexp.Regexp, error) {
	if pattern == "" {
		return nil, errors.New("sandbox: empty regex pattern")
	}
	if len(pattern) > MaxSkillRegexPatternBytes {
		return nil, fmt.Errorf("sandbox: regex pattern length %d exceeds %d bytes", len(pattern), MaxSkillRegexPatternBytes)
	}
	if !utf8.ValidString(pattern) || strings.ContainsRune(pattern, '\x00') {
		return nil, errors.New("sandbox: regex pattern must be valid UTF-8 without NUL bytes")
	}
	anchored := `\A(?:` + pattern + `)\z`
	re, err := regexp.Compile(anchored)
	if err != nil {
		return nil, fmt.Errorf("sandbox: invalid RE2 regex %q: %w", pattern, err)
	}
	return re, nil
}

// EffectiveMaxInputBytes returns the enforced input byte ceiling for m.
func (m SkillManifest) EffectiveMaxInputBytes() uint32 {
	if m.MaxInputBytes > 0 {
		return m.MaxInputBytes
	}
	if m.SchemaVersion == SkillSchemaVersionV2 {
		return DefaultMaxSkillInputBytes
	}
	return HardMaxSkillInputBytes
}

// EffectiveMaxOutputBytes returns the enforced output byte ceiling for m.
func (m SkillManifest) EffectiveMaxOutputBytes() uint32 {
	if m.MaxOutputBytes > 0 {
		return m.MaxOutputBytes
	}
	if m.SchemaVersion == SkillSchemaVersionV2 {
		return DefaultMaxSkillOutputBytes
	}
	return MaxSkillOutputBytes
}

// EffectiveExecutionMode resolves the skill's execution policy:
// explicit ExecutionMode wins; otherwise measurements-pinned skills default to tee-only,
// and skills without pinned measurements default to hosted (zero-hardware HTTP 402).
func (m SkillManifest) EffectiveExecutionMode() string {
	switch strings.ToLower(strings.TrimSpace(m.ExecutionMode)) {
	case ExecutionModeHosted, ExecutionModeTEEOnly, ExecutionModeBoth:
		return strings.ToLower(strings.TrimSpace(m.ExecutionMode))
	}
	if len(m.AllowedMeasurementsHex) > 0 {
		return ExecutionModeTEEOnly
	}
	return ExecutionModeHosted
}

// AllowsHostedInvoke reports whether the seller permits Mode 2 (Seller-Hosted HTTP 402) calls.
func (m SkillManifest) AllowsHostedInvoke() bool {
	mode := m.EffectiveExecutionMode()
	return mode == ExecutionModeHosted || mode == ExecutionModeBoth
}

// AllowsTEEUnseal reports whether the seller permits Mode 3 (Buyer-TEE AMD SEV-SNP) unsealing.
func (m SkillManifest) AllowsTEEUnseal() bool {
	mode := m.EffectiveExecutionMode()
	return (mode == ExecutionModeTEEOnly || mode == ExecutionModeBoth) && len(m.AllowedMeasurementsHex) > 0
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
	m.CommitHash = strings.ToLower(strings.TrimSpace(m.CommitHash))
	m.SellerPubHex = strings.ToLower(strings.TrimSpace(m.SellerPubHex))
	m.SellerBboxPubHex = strings.ToLower(strings.TrimSpace(m.SellerBboxPubHex))
	m.KeyCommitHex = strings.ToLower(strings.TrimSpace(m.KeyCommitHex))
	m.SellerBboxOffice = strings.ToLower(strings.TrimSpace(m.SellerBboxOffice))
	m.ExecutionMode = strings.ToLower(strings.TrimSpace(m.ExecutionMode))

	if m.SchemaVersion == SkillSchemaVersionV2 {
		m.normalizeV2Defaults()
	}
}

func (m *SkillManifest) normalizeV2Defaults() {
	if m.IOFormat == "" {
		if m.InputRegex != "" || m.OutputRegex != "" {
			m.IOFormat = IOFormatCustomRE2
		} else {
			m.IOFormat = IOFormatJSONObject
		}
	}
	if m.MaxInputBytes == 0 {
		m.MaxInputBytes = DefaultMaxSkillInputBytes
	}
	if m.MaxOutputBytes == 0 {
		m.MaxOutputBytes = DefaultMaxSkillOutputBytes
	}
	switch m.IOFormat {
	case IOFormatJSONObject:
		if m.InputRegex == "" {
			m.InputRegex = DefaultJSONObjectRegex
		}
		if m.OutputRegex == "" {
			m.OutputRegex = DefaultJSONObjectRegex
		}
	case IOFormatUTF8Text:
		if m.InputRegex == "" {
			m.InputRegex = DefaultUTF8TextRegex
		}
		if m.OutputRegex == "" {
			m.OutputRegex = DefaultUTF8TextRegex
		}
	}
	if m.SellerPubHex == "" && m.AuthorPubHex != "" {
		m.SellerPubHex = m.AuthorPubHex
	}
}

// Validate checks manifest structural, tier, capability, RE2 regex, and resource-bound invariants.
func (m SkillManifest) Validate() error {
	if m.SchemaVersion != SkillSchemaVersion && m.SchemaVersion != SkillSchemaVersionV2 {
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
	if err := m.validateCapsAndAuthor(); err != nil {
		return err
	}
	return m.validateV2AndIOBounds()
}

func (m SkillManifest) validateCapsAndAuthor() error {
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

func (m SkillManifest) validateV2AndIOBounds() error {
	if m.CallPriceSats > 0 && (m.SchemaVersion != SkillSchemaVersionV2 || m.Tier != 0) {
		return errors.New("sandbox: paid per-call skills require nektar-skill-v2 and tier 0")
	}
	if m.MaxInputBytes > HardMaxSkillInputBytes {
		return fmt.Errorf("sandbox: maxInputBytes %d exceeds hard cap %d", m.MaxInputBytes, HardMaxSkillInputBytes)
	}
	if m.MaxOutputBytes > MaxSkillOutputBytes {
		return fmt.Errorf("sandbox: maxOutputBytes %d exceeds hard cap %d", m.MaxOutputBytes, MaxSkillOutputBytes)
	}
	if m.SchemaVersion == SkillSchemaVersionV2 {
		switch m.ExecutionMode {
		case "", ExecutionModeHosted, ExecutionModeTEEOnly, ExecutionModeBoth:
		default:
			return fmt.Errorf("sandbox: unsupported executionMode %q (want hosted, tee-only, or both)", m.ExecutionMode)
		}
		if (m.ExecutionMode == ExecutionModeTEEOnly || m.ExecutionMode == ExecutionModeBoth) && len(m.AllowedMeasurementsHex) == 0 {
			return fmt.Errorf("sandbox: executionMode %q requires at least one allowedMeasurementsHex", m.ExecutionMode)
		}
		switch m.IOFormat {
		case IOFormatJSONObject, IOFormatUTF8Text, IOFormatCustomRE2:
		default:
			return fmt.Errorf("sandbox: unsupported ioFormat %q", m.IOFormat)
		}
		if m.MaxInputBytes == 0 || m.MaxOutputBytes == 0 {
			return errors.New("sandbox: nektar-skill-v2 requires positive maxInputBytes and maxOutputBytes")
		}
		if m.InputRegex == "" || m.OutputRegex == "" {
			return errors.New("sandbox: nektar-skill-v2 requires inputRegex and outputRegex")
		}
	}
	if m.InputRegex != "" {
		if _, err := CompileAnchoredRE2(m.InputRegex); err != nil {
			return fmt.Errorf("inputRegex: %w", err)
		}
	}
	if m.OutputRegex != "" {
		if _, err := CompileAnchoredRE2(m.OutputRegex); err != nil {
			return fmt.Errorf("outputRegex: %w", err)
		}
	}
	if err := ValidateJSONSchemaDefinition(m.InputSchema); err != nil {
		return fmt.Errorf("inputSchema: %w", err)
	}
	if err := ValidateJSONSchemaDefinition(m.OutputSchema); err != nil {
		return fmt.Errorf("outputSchema: %w", err)
	}
	return nil
}

// ValidateSkillInput enforces byte limits, UTF-8/NUL hygiene, JSON-object syntax (when configured),
// anchored linear-time Go-RE2 validation, and optional JSON Schema validation BEFORE payment or WASM execution.
func ValidateSkillInput(m SkillManifest, input []byte) error {
	maxIn := m.EffectiveMaxInputBytes()
	if uint32(len(input)) > maxIn {
		return fmt.Errorf("%w (%d > %d bytes)", ErrInputTooLarge, len(input), maxIn)
	}
	if m.IOFormat != "" || m.InputRegex != "" {
		if err := validatePayloadFormatAndRegex(input, m.IOFormat, m.InputRegex); err != nil {
			return fmt.Errorf("%w: %w", ErrInputValidation, err)
		}
	}
	if len(bytes.TrimSpace(m.InputSchema)) > 0 {
		if err := ValidateAgainstJSONSchema(m.InputSchema, input); err != nil {
			return fmt.Errorf("%w: %w", ErrInputValidation, err)
		}
	}
	return nil
}

// ValidateSkillOutput enforces byte limits, UTF-8/NUL hygiene, JSON-object syntax, anchored Go-RE2,
// optional JSON Schema validation, and fail-closed PII/secret scrubbing BEFORE returning output or signing an ExecutionReceipt.
func ValidateSkillOutput(m SkillManifest, output []byte) error {
	maxOut := m.EffectiveMaxOutputBytes()
	if uint32(len(output)) > maxOut {
		return fmt.Errorf("%w (%d > %d bytes)", ErrOutputTooLarge, len(output), maxOut)
	}
	if m.IOFormat != "" || m.OutputRegex != "" {
		if err := validatePayloadFormatAndRegex(output, m.IOFormat, m.OutputRegex); err != nil {
			return fmt.Errorf("%w: %w", ErrOutputValidation, err)
		}
	}
	if len(bytes.TrimSpace(m.OutputSchema)) > 0 {
		if err := ValidateAgainstJSONSchema(m.OutputSchema, output); err != nil {
			return fmt.Errorf("%w: %w", ErrOutputValidation, err)
		}
	}
	if m.SchemaVersion == SkillSchemaVersionV2 && len(output) > 0 {
		if scrub := policy.Scrub(string(output)); scrub.Verdict == policy.ScrubBlocked {
			return fmt.Errorf("%w: output blocked by secret/PII scrubber (%s)", ErrOutputValidation, strings.Join(scrub.BlockedRules, ","))
		}
	}
	return nil
}

func validatePayloadFormatAndRegex(raw []byte, ioFormat, pattern string) error {
	if bytes.IndexByte(raw, 0) >= 0 {
		return errors.New("NUL byte is forbidden")
	}
	if !utf8.Valid(raw) {
		return errors.New("payload must be valid UTF-8")
	}
	if ioFormat == IOFormatJSONObject {
		trimmed := bytes.TrimSpace(raw)
		if len(trimmed) < 2 || trimmed[0] != '{' || trimmed[len(trimmed)-1] != '}' || !json.Valid(trimmed) {
			return errors.New("payload must be a valid JSON object ({...})")
		}
	}
	if pattern != "" {
		re, err := CompileAnchoredRE2(pattern)
		if err != nil {
			return err
		}
		if !re.Match(raw) {
			return errors.New("payload does not match required RE2 schema pattern")
		}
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
	tag := tagSkillManifestV1
	if m.SchemaVersion == SkillSchemaVersionV2 {
		tag = tagSkillManifestV2
	}
	return core.DSHA256(core.Concat(tag, canon)), nil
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

// VerifyManifestSignatureOnly validates m's schema, RE2 patterns, and secp256k1 author signature
// when the caller only inspects the public catalog (where raw .wasm bytes remain secret on the seller).
func VerifyManifestSignatureOnly(m SkillManifest) error {
	m.Normalize()
	if err := m.Validate(); err != nil {
		return err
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

// VerifyManifest validates m's schema, secp256k1 signature, and pinned WASM SHA-256 digest.
func VerifyManifest(m SkillManifest, wasmBytes []byte) error {
	if err := VerifyManifestSignatureOnly(m); err != nil {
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
