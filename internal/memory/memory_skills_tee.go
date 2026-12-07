package memory

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	sdkwallet "github.com/bsv-blockchain/go-sdk/wallet"
	"github.com/google/go-sev-guest/verify/trust"

	"github.com/kryptokrates/nektar/internal/memrepo"
	"github.com/kryptokrates/nektar/internal/policy"
	"github.com/kryptokrates/nektar/internal/sandbox"
	"github.com/kryptokrates/nektar/internal/tee"
)

const (
	// EncryptedSkillWasmMediaType identifies AES-256-GCM encrypted WASM blobs sealed for Buyer-TEE unsealing.
	EncryptedSkillWasmMediaType = "application/vnd.nektar.wasm-enc"
	skillTEEKVPrefix            = "skill_tee_v2:"
	maxStoredSkillVersions      = 32
	maxSeenUnsealNonces         = 8192
	unsealNonceTTLSeconds       = 900
)

// PublishTEESkillInput configures publishing an AES-256-GCM encrypted Buyer-TEE WASM skill.
type PublishTEESkillInput struct {
	Shard                  string   `json:"shard,omitempty"`
	Name                   string   `json:"name"`
	Version                string   `json:"version,omitempty"`
	Description            string   `json:"description,omitempty"`
	WasmBytes              []byte   `json:"-"`
	Entrypoint             string   `json:"entrypoint,omitempty"`
	MaxMemoryPages         uint32   `json:"maxMemoryPages,omitempty"`
	MaxTimeoutMs           int64    `json:"maxTimeoutMs,omitempty"`
	IOFormat               string   `json:"ioFormat,omitempty"`
	MaxInputBytes          uint32   `json:"maxInputBytes,omitempty"`
	MaxOutputBytes         uint32   `json:"maxOutputBytes,omitempty"`
	InputRegex             string          `json:"inputRegex,omitempty"`
	OutputRegex            string          `json:"outputRegex,omitempty"`
	InputSchema            json.RawMessage `json:"inputSchema,omitempty"`
	OutputSchema           json.RawMessage `json:"outputSchema,omitempty"`
	CallPriceSats          uint64          `json:"callPriceSats"`
	ZeroConfMaxSats        uint64   `json:"zeroConfMaxSats,omitempty"`
	SellerBboxPubHex       string   `json:"sellerBboxPubHex,omitempty"`
	SellerBboxOffice       string   `json:"sellerBboxOffice,omitempty"`
	ExecutionMode          string   `json:"executionMode,omitempty"` // hosted | tee-only | both
	AllowedMeasurementsHex []string `json:"allowedMeasurementsHex,omitempty"`
	Domains                []string `json:"domains,omitempty"`
}

// PublishedSkillEntry represents one versioned Buyer-TEE skill published by this node.
type PublishedSkillEntry struct {
	Shard        string                `json:"shard"`
	Name         string                `json:"name"`
	Version      string                `json:"version"`
	CommitHash   string                `json:"commitHash"`
	ManifestPath string                `json:"manifestPath"`
	WasmPath     string                `json:"wasmPath"`
	Manifest     sandbox.SkillManifest `json:"manifest"`
	Domains      []string              `json:"domains,omitempty"`
	Active       bool                  `json:"active"`
	UpdatedAt    int64                 `json:"updatedAt"`
}

type publishedSkillBook struct {
	Latest   PublishedSkillEntry   `json:"latest"`
	Versions []PublishedSkillEntry `json:"versions"`
}

// UnsealTEESkillRequest is sent by a Buyer's AMD SEV-SNP enclave to `/v1/boxes/unseal`.
type UnsealTEESkillRequest struct {
	Box           string `json:"box,omitempty"`
	Skill         string `json:"skill,omitempty"`
	Version       string `json:"version,omitempty"`
	CommitHash    string `json:"commitHash,omitempty"`
	EnclavePubHex string `json:"enclavePubHex"`
	Nonce         string `json:"nonce"`
	SEVReportB64  string `json:"sevReportB64"`
}

// TargetName returns the requested box name (preferring Box with Skill fallback).
func (r UnsealTEESkillRequest) TargetName() string {
	if s := strings.TrimSpace(r.Box); s != "" {
		return s
	}
	return strings.TrimSpace(r.Skill)
}

// UnsealTEESkillResponse carries the BRC-78 wrapped K_wasm and encrypted .wasm blob to a verified SEV-SNP enclave.
type UnsealTEESkillResponse struct {
	OK                     bool                  `json:"ok"`
	Skill                  string                `json:"skill"`
	CommitHash             string                `json:"commitHash"`
	SellerIdentityPubHex   string                `json:"sellerIdentityPub,omitempty"`
	Manifest               sandbox.SkillManifest `json:"manifest"`
	WrappedKeyB64          string                `json:"wrappedKeyB64"`
	EncryptedWasmB64       string                `json:"encryptedWasmB64"`
	VerifiedMeasurementHex string                `json:"verifiedMeasurementHex"`
}

func (s *Service) sandboxEngine() *sandbox.Engine {
	s.sandboxOnce.Do(func() {
		s.sandboxEng = sandbox.NewEngine()
	})
	return s.sandboxEng
}

// SandboxEngine returns the shared wazero compilation-cached sandbox Engine.
func (s *Service) SandboxEngine() *sandbox.Engine {
	return s.sandboxEngine()
}

// SetTEEProvider injects an AMD SEV-SNP Provider (e.g. SimulatorProvider in tests).
func (s *Service) SetTEEProvider(p tee.Provider) {
	s.teeMu.Lock()
	s.teeProvider = p
	s.teeMu.Unlock()
}

// SetTEETrustedRoots overrides the AMD ARK/ASK root bundle used by UnsealTEESkillForEnclave in tests.
func (s *Service) SetTEETrustedRoots(roots map[string][]*trust.AMDRootCerts) {
	s.teeMu.Lock()
	s.teeTrustedRoots = roots
	s.teeMu.Unlock()
}

// TEETrustedRoots returns any test-configured AMD ARK/ASK root override (nil in production).
func (s *Service) TEETrustedRoots() map[string][]*trust.AMDRootCerts {
	s.teeMu.RLock()
	defer s.teeMu.RUnlock()
	return s.teeTrustedRoots
}

// TEEProvider returns the active AMD SEV-SNP Provider (defaulting to /dev/sev-guest hardware).
func (s *Service) TEEProvider() tee.Provider {
	s.teeMu.RLock()
	p := s.teeProvider
	s.teeMu.RUnlock()
	if p != nil {
		return p
	}
	s.teeMu.Lock()
	defer s.teeMu.Unlock()
	if s.teeProvider == nil {
		s.teeProvider = tee.NewHardwareProvider()
	}
	return s.teeProvider
}

// EnclaveVault returns this node's ephemeral in-RAM-only EnclaveVault (refused when TEE is unavailable).
func (s *Service) EnclaveVault() (*tee.EnclaveVault, error) {
	prov := s.TEEProvider()
	if prov == nil || !prov.Available() {
		return nil, tee.ErrTEENotAvailable
	}
	s.teeMu.Lock()
	defer s.teeMu.Unlock()
	if s.teeVault == nil {
		v, err := tee.NewEnclaveVault()
		if err != nil {
			return nil, err
		}
		s.teeVault = v
	}
	return s.teeVault, nil
}

func (s *Service) closeTEEEnclave() {
	s.teeMu.Lock()
	v := s.teeVault
	s.teeVault = nil
	s.teeMu.Unlock()
	if v != nil {
		v.Close()
	}
}

func (s *Service) deriveTEESkillWasmKey(ctx context.Context, skillName, wasmSHA256 string) ([32]byte, error) {
	var zero [32]byte
	if s == nil || s.port == nil || s.port.WalletInterface() == nil {
		return zero, errors.New("memory: BRC-100 wallet required to derive TEE skill encryption key")
	}
	normHash := strings.ToLower(strings.TrimSpace(wasmSHA256))
	normName := strings.ToLower(strings.TrimSpace(skillName))
	res, err := s.port.WalletInterface().CreateHMAC(ctx, sdkwallet.CreateHMACArgs{
		EncryptionArgs: sdkwallet.EncryptionArgs{
			ProtocolID: sdkwallet.Protocol{
				SecurityLevel: sdkwallet.SecurityLevelEveryApp,
				Protocol:      "nektar tee wasm key",
			},
			KeyID: normHash,
			Counterparty: sdkwallet.Counterparty{
				Type: sdkwallet.CounterpartyTypeSelf,
			},
		},
		Data: []byte("nektar/tee-wasm-key/v2|" + normName + "|" + normHash),
	}, "nektar")
	if err != nil {
		return zero, fmt.Errorf("memory: derive TEE skill HMAC key: %w", err)
	}
	return res.HMAC, nil
}

// PublishTEESkill encrypts a Tier-0 .wasm binary with AES-256-GCM (never storing plaintext .wasm or K_wasm
// in public blobs), signs a SkillManifest v2 with anchored Go-RE2 schemas & pinned SEV-SNP measurements,
// commits both into the shard's Git-DAG, and registers the versioned skill catalog entry.
func (s *Service) PublishTEESkill(ctx context.Context, in PublishTEESkillInput) (*PublishedSkillEntry, error) {
	if s == nil {
		return nil, errors.New("memory: nil service")
	}
	name := strings.TrimSpace(in.Name)
	if name == "" {
		return nil, errors.New("memory: skill name is required")
	}
	execMode := strings.ToLower(strings.TrimSpace(in.ExecutionMode))
	if execMode == "" {
		if len(in.AllowedMeasurementsHex) > 0 {
			execMode = sandbox.ExecutionModeTEEOnly
		} else {
			execMode = sandbox.ExecutionModeHosted
		}
	}
	switch execMode {
	case sandbox.ExecutionModeHosted, sandbox.ExecutionModeTEEOnly, sandbox.ExecutionModeBoth:
	default:
		return nil, fmt.Errorf("memory: invalid executionMode %q (want hosted, tee-only, or both)", execMode)
	}
	// Allow 0-sat free trial Boxes exclusively on Mode-2 hosted endpoints (protected by /64 IP rate limiting).
	if in.CallPriceSats == 0 && execMode != sandbox.ExecutionModeHosted {
		return nil, errors.New("memory: callPriceSats must be > 0 for tee-only or both execution modes")
	}
	if len(in.WasmBytes) == 0 || len(in.WasmBytes) > sandbox.MaxWasmModuleBytes {
		return nil, fmt.Errorf("memory: invalid wasm size %d", len(in.WasmBytes))
	}
	if len(in.WasmBytes) < 4 || string(in.WasmBytes[:4]) != "\x00asm" {
		return nil, errors.New("memory: invalid WebAssembly magic header")
	}
	inTrim := bytes.TrimSpace(in.InputSchema)
	if len(inTrim) == 0 || string(inTrim) == "null" {
		if bytes.Equal(in.WasmBytes, sandbox.DemoDecisionSkillWasm()) {
			in.InputSchema = sandbox.DemoDecisionSkillInputSchema()
			outTrim := bytes.TrimSpace(in.OutputSchema)
			if len(outTrim) == 0 || string(outTrim) == "null" {
				in.OutputSchema = sandbox.DemoDecisionSkillOutputSchema()
			}
		} else if strings.TrimSpace(in.InputRegex) == "" {
			return nil, errors.New("memory: inputSchema or inputRegex is required for custom WASM boxes (fail-closed pre-pay validation)")
		}
	}
	var normMeasurements []string
	if execMode != sandbox.ExecutionModeHosted || len(in.AllowedMeasurementsHex) > 0 {
		var mErr error
		normMeasurements, mErr = normalizeAllowedMeasurements(in.AllowedMeasurementsHex)
		if mErr != nil {
			return nil, mErr
		}
	}
	in.ExecutionMode = execMode

	shard := strings.TrimSpace(in.Shard)
	if shard == "" {
		shard = "skills"
	}
	version := strings.TrimSpace(in.Version)
	if version == "" {
		version = "1.0.0"
	}
	wasmSum := sha256.Sum256(in.WasmBytes)
	wasmHash := hex.EncodeToString(wasmSum[:])

	kWasm, err := s.deriveTEESkillWasmKey(ctx, name, wasmHash)
	if err != nil {
		return nil, err
	}
	defer clear(kWasm[:])

	encWasm, err := tee.EncryptWasmAESGCM(kWasm[:], wasmHash, in.WasmBytes)
	if err != nil {
		return nil, err
	}
	keyCommit := sha256.Sum256(kWasm[:])

	safeName := strings.NewReplacer("/", "_", "\\", "_", " ", "_").Replace(name)
	safeVer := strings.NewReplacer("/", "_", "\\", "_", " ", "_").Replace(version)
	wasmPath := fmt.Sprintf("skills/%s/%s-%s.wasm.enc", safeName, safeName, safeVer)
	manPath := fmt.Sprintf("skills/%s/%s-%s.manifest.json", safeName, safeName, safeVer)

	wasmCommit, err := s.Remember(ctx, RememberInput{
		Shard:         shard,
		Path:          wasmPath,
		MediaType:     EncryptedSkillWasmMediaType,
		Blob:          encWasm,
		Class:         "active_skill_wasm_enc",
		Public:        true,
		CommitMessage: fmt.Sprintf("skill(tee): seal encrypted wasm %s@%s", name, version),
	})
	if err != nil {
		return nil, fmt.Errorf("memory: commit encrypted skill wasm: %w", err)
	}
	if err := s.commitSkillSchemaFiles(ctx, skillSchemaFileParams{
		shard:        shard,
		safeName:     safeName,
		safeVer:      safeVer,
		name:         name,
		version:      version,
		inputSchema:  in.InputSchema,
		outputSchema: in.OutputSchema,
	}); err != nil {
		return nil, err
	}

	man, err := s.buildAndSignTEESkillManifest(ctx, manifestBuildParams{
		in:               in,
		name:             name,
		version:          version,
		wasmPath:         wasmPath,
		wasmHash:         wasmHash,
		wasmCommitHash:   wasmCommit.CommitHash,
		keyCommit:        keyCommit,
		normMeasurements: normMeasurements,
	})
	if err != nil {
		return nil, err
	}

	manBytes, err := json.MarshalIndent(man, "", "  ")
	if err != nil {
		return nil, err
	}
	manCommit, err := s.Remember(ctx, RememberInput{
		Shard:         shard,
		Path:          manPath,
		MediaType:     sandbox.SkillManifestMediaType,
		Text:          string(manBytes),
		Blob:          manBytes,
		Class:         "active_skill_manifest",
		Public:        true,
		CommitMessage: fmt.Sprintf("skill(tee): publish manifest %s@%s", name, version),
	})
	if err != nil {
		return nil, fmt.Errorf("memory: commit skill manifest: %w", err)
	}

	entry := PublishedSkillEntry{
		Shard:        shard,
		Name:         name,
		Version:      version,
		CommitHash:   manCommit.CommitHash,
		ManifestPath: manPath,
		WasmPath:     wasmPath,
		Manifest:     man,
		Domains:      in.Domains,
		Active:       true,
		UpdatedAt:    time.Now().Unix(),
	}
	if err := s.savePublishedSkillEntry(entry); err != nil {
		return nil, err
	}
	return &entry, nil
}

type skillSchemaFileParams struct {
	shard        string
	safeName     string
	safeVer      string
	name         string
	version      string
	inputSchema  json.RawMessage
	outputSchema json.RawMessage
}

func (s *Service) commitSkillSchemaFiles(ctx context.Context, p skillSchemaFileParams) error {
	commitOne := func(kind string, raw json.RawMessage) error {
		trimmed := strings.TrimSpace(string(raw))
		if trimmed == "" || trimmed == "null" {
			return nil
		}
		if err := sandbox.ValidateJSONSchemaDefinition(raw); err != nil {
			return fmt.Errorf("memory: invalid %s schema: %w", kind, err)
		}
		schemaPath := fmt.Sprintf("skills/%s/%s-%s.%s.schema.json", p.safeName, p.safeName, p.safeVer, kind)
		if _, err := s.Remember(ctx, RememberInput{
			Shard:         p.shard,
			Path:          schemaPath,
			MediaType:     "application/schema+json",
			Text:          trimmed,
			Blob:          []byte(trimmed),
			Class:         "active_skill_schema",
			Public:        true,
			CommitMessage: fmt.Sprintf("skill: commit %s schema %s@%s", kind, p.name, p.version),
		}); err != nil {
			return fmt.Errorf("memory: commit %s schema file: %w", kind, err)
		}
		return nil
	}
	if err := commitOne("input", p.inputSchema); err != nil {
		return err
	}
	return commitOne("output", p.outputSchema)
}

type manifestBuildParams struct {
	in               PublishTEESkillInput
	name             string
	version          string
	wasmPath         string
	wasmHash         string
	wasmCommitHash   string
	keyCommit        [32]byte
	normMeasurements []string
}

func (s *Service) buildAndSignTEESkillManifest(ctx context.Context, p manifestBuildParams) (sandbox.SkillManifest, error) {
	authorSigningPub := s.commitAuthorPubHex(ctx)
	sellerIdentityPub := s.port.IdentityPubHex()
	zeroConfMax := p.in.ZeroConfMaxSats
	if zeroConfMax == 0 && s.port != nil {
		zeroConfMax = s.port.ZeroConfMaxSats()
	}
	if zeroConfMax == 0 {
		zeroConfMax = 1000
	}
	man := sandbox.SkillManifest{
		SchemaVersion:          sandbox.SkillSchemaVersionV2,
		Name:                   p.name,
		Version:                p.version,
		CommitHash:             p.wasmCommitHash,
		Description:            strings.TrimSpace(p.in.Description),
		Tier:                   0,
		WasmPath:               p.wasmPath,
		WasmSHA256:             p.wasmHash,
		EncryptedWasm:          true,
		KeyCommitHex:           hex.EncodeToString(p.keyCommit[:]),
		Entrypoint:             p.in.Entrypoint,
		MaxMemoryPages:         p.in.MaxMemoryPages,
		MaxTimeoutMs:           p.in.MaxTimeoutMs,
		IOFormat:               p.in.IOFormat,
		MaxInputBytes:          p.in.MaxInputBytes,
		MaxOutputBytes:         p.in.MaxOutputBytes,
		InputRegex:             p.in.InputRegex,
		OutputRegex:            p.in.OutputRegex,
		InputSchema:            p.in.InputSchema,
		OutputSchema:           p.in.OutputSchema,
		CallPriceSats:          p.in.CallPriceSats,
		ZeroConfMaxSats:        zeroConfMax,
		SellerPubHex:           sellerIdentityPub,
		SellerBboxPubHex:       strings.ToLower(strings.TrimSpace(p.in.SellerBboxPubHex)),
		SellerBboxOffice:       strings.TrimSpace(p.in.SellerBboxOffice),
		ExecutionMode:          p.in.ExecutionMode,
		AllowedMeasurementsHex: p.normMeasurements,
	}
	if err := man.Sign(authorSigningPub, func(digest []byte) ([]byte, error) {
		return s.port.SignDigest(ctx, digest)
	}); err != nil {
		return sandbox.SkillManifest{}, err
	}
	if err := sandbox.VerifyManifest(man, p.in.WasmBytes); err != nil {
		return sandbox.SkillManifest{}, err
	}
	return man, nil
}

func normalizeAllowedMeasurements(rawList []string) ([]string, error) {
	seen := make(map[string]bool)
	var out []string
	for _, raw := range rawList {
		for part := range strings.SplitSeq(raw, ",") {
			if strings.TrimSpace(part) == "" {
				continue
			}
			norm, err := tee.NormalizeMeasurementHex(part)
			if err != nil {
				return nil, err
			}
			if !seen[norm] {
				seen[norm] = true
				out = append(out, norm)
			}
		}
	}
	if len(out) == 0 {
		return nil, errors.New("memory: at least one 96-hex SHA-384 allowedMeasurementsHex is required for Buyer-TEE skill publish")
	}
	return out, nil
}

func (s *Service) savePublishedSkillEntry(entry PublishedSkillEntry) error {
	kvKey := skillTEEKVPrefix + strings.ToLower(strings.TrimSpace(entry.Name))
	var book publishedSkillBook
	_, _ = s.db.GetJSON(kvKey, &book)
	book.Latest = entry
	replaced := false
	for i := range book.Versions {
		if strings.EqualFold(book.Versions[i].Version, entry.Version) {
			book.Versions[i] = entry
			replaced = true
			break
		}
	}
	if !replaced {
		book.Versions = append(book.Versions, entry)
		if len(book.Versions) > maxStoredSkillVersions {
			book.Versions = book.Versions[len(book.Versions)-maxStoredSkillVersions:]
		}
	}
	return s.db.SetJSON(kvKey, book)
}

// ListPublishedTEESkills returns all active versioned Buyer-TEE skills published on this node
// (newest version first per skill, never exposing .wasm or keys).
func (s *Service) ListPublishedTEESkills() ([]PublishedSkillEntry, error) {
	if s == nil || s.db == nil {
		return nil, nil
	}
	raws, err := s.db.ListKVPrefixRaw(skillTEEKVPrefix, 256)
	if err != nil {
		return nil, err
	}
	out := make([]PublishedSkillEntry, 0, len(raws))
	for _, raw := range raws {
		var book publishedSkillBook
		if json.Unmarshal(raw, &book) != nil {
			continue
		}
		if len(book.Versions) > 0 {
			for i := len(book.Versions) - 1; i >= 0; i-- {
				v := book.Versions[i]
				if v.Active && v.Name != "" {
					out = append(out, v)
				}
			}
		} else if book.Latest.Active && book.Latest.Name != "" {
			out = append(out, book.Latest)
		}
	}
	return out, nil
}

// ResolvePublishedTEESkill resolves a published skill by name and optional version or commitHash.
func (s *Service) ResolvePublishedTEESkill(name, version, commitHash string) (*PublishedSkillEntry, error) {
	kvKey := skillTEEKVPrefix + strings.ToLower(strings.TrimSpace(name))
	var book publishedSkillBook
	ok, err := s.db.GetJSON(kvKey, &book)
	if err != nil {
		return nil, err
	}
	if !ok || !book.Latest.Active {
		return nil, fmt.Errorf("skill %q not found", name)
	}
	wantVer := strings.TrimSpace(version)
	wantCommit := strings.ToLower(strings.TrimSpace(commitHash))
	if wantVer == "" && wantCommit == "" {
		cp := book.Latest
		return &cp, nil
	}
	for i := len(book.Versions) - 1; i >= 0; i-- {
		v := book.Versions[i]
		if !v.Active {
			continue
		}
		if wantVer != "" && !strings.EqualFold(v.Version, wantVer) {
			continue
		}
		if wantCommit != "" && !strings.EqualFold(v.CommitHash, wantCommit) && !strings.EqualFold(v.Manifest.CommitHash, wantCommit) {
			continue
		}
		cp := v
		return &cp, nil
	}
	return nil, fmt.Errorf("skill %q version=%q commit=%q not found", name, wantVer, wantCommit)
}

func (s *Service) claimUnsealNonce(enclavePubHex, nonce string, now int64) bool {
	nonce = strings.ToLower(strings.TrimSpace(nonce))
	if len(nonce) < 16 || len(nonce) > 128 {
		return false
	}
	key := strings.ToLower(strings.TrimSpace(enclavePubHex)) + "|" + nonce
	s.teeMu.Lock()
	defer s.teeMu.Unlock()
	if s.unsealNonces == nil {
		s.unsealNonces = make(map[string]int64)
	}
	cutoff := now - unsealNonceTTLSeconds
	if ts, seen := s.unsealNonces[key]; seen && ts >= cutoff {
		return false
	}
	if len(s.unsealNonces) >= maxSeenUnsealNonces {
		for k, ts := range s.unsealNonces {
			if ts < cutoff {
				delete(s.unsealNonces, k)
			}
		}
		for len(s.unsealNonces) >= maxSeenUnsealNonces {
			for k := range s.unsealNonces {
				delete(s.unsealNonces, k)
				break
			}
		}
	}
	s.unsealNonces[key] = now
	return true
}

// UnsealTEESkillForEnclave verifies a Buyer enclave's AMD SEV-SNP extended quote via google/go-sev-guest/verify
// (VMPL==0, Debug==0, MigrateMA==0, Measurement ∈ AllowedMeasurementsHex, fresh nonce, bound EnclavePubHex),
// re-derives K_wasm via wallet HMAC, and wraps K_wasm to EnclavePubHex alongside the AES-256-GCM ciphertext.
func (s *Service) UnsealTEESkillForEnclave(ctx context.Context, req UnsealTEESkillRequest) (*UnsealTEESkillResponse, error) {
	entry, err := s.ResolvePublishedTEESkill(req.TargetName(), req.Version, req.CommitHash)
	if err != nil {
		return nil, err
	}
	if !entry.Manifest.AllowsTEEUnseal() {
		return nil, fmt.Errorf("%w: skill %q is hosted-only and does not permit TEE unsealing", tee.ErrAttestationRejected, entry.Name)
	}
	if !s.claimUnsealNonce(req.EnclavePubHex, req.Nonce, time.Now().Unix()) {
		return nil, fmt.Errorf("%w: invalid or replayed unseal nonce", tee.ErrAttestationRejected)
	}
	rawQuote, err := base64.StdEncoding.DecodeString(strings.TrimSpace(req.SEVReportB64))
	if err != nil || len(rawQuote) == 0 {
		return nil, fmt.Errorf("%w: invalid sevReportB64", tee.ErrAttestationRejected)
	}

	expectedRD := tee.UnsealReportData(req.EnclavePubHex, entry.Manifest.WasmSHA256, req.Nonce)
	roots := s.TEETrustedRoots()
	vq, err := tee.VerifyQuote(ctx, rawQuote, tee.VerifyOpts{
		ExpectedReportData:     expectedRD,
		AllowedMeasurementsHex: entry.Manifest.AllowedMeasurementsHex,
		TrustedRoots:           roots,
		DisableCertFetching:    roots != nil,
	})
	if err != nil {
		return nil, err
	}

	encWasm, err := s.loadEncryptedSkillBlob(ctx, entry.Shard, entry.WasmPath)
	if err != nil {
		return nil, err
	}
	kWasm, err := s.deriveTEESkillWasmKey(ctx, entry.Name, entry.Manifest.WasmSHA256)
	if err != nil {
		return nil, err
	}
	defer clear(kWasm[:])

	if s.port == nil || s.port.WalletInterface() == nil {
		return nil, errors.New("memory: seller BRC-100 wallet required to unseal TEE box")
	}
	wrappedKey, err := tee.WrapWasmKeyForEnclave(ctx, s.port.WalletInterface(), req.EnclavePubHex, entry.Manifest.WasmSHA256, kWasm[:])
	if err != nil {
		return nil, fmt.Errorf("%w: wrap key for enclave: %w", tee.ErrAttestationRejected, err)
	}

	return &UnsealTEESkillResponse{
		OK:                     true,
		Skill:                  entry.Name,
		CommitHash:             entry.CommitHash,
		SellerIdentityPubHex:   strings.ToLower(strings.TrimSpace(s.port.IdentityPubHex())),
		Manifest:               entry.Manifest,
		WrappedKeyB64:          base64.StdEncoding.EncodeToString(wrappedKey),
		EncryptedWasmB64:       base64.StdEncoding.EncodeToString(encWasm),
		VerifiedMeasurementHex: vq.MeasurementHex,
	}, nil
}

func (s *Service) loadEncryptedSkillBlob(ctx context.Context, shard, wasmPath string) ([]byte, error) {
	_, tr, blobs, err := s.RepoTreeAuthorized(ctx, shard, memrepo.DefaultBranch, "", ownerPrincipal(), false)
	if err != nil || tr == nil {
		return nil, fmt.Errorf("memory: load skill repo tree %q: %w", shard, err)
	}
	for _, e := range tr.Entries {
		if e.Path == wasmPath {
			if bObj, ok := blobs[e.BlobHash]; ok {
				if raw, okOpen := s.OpenBlobAuthorized(ctx, bObj, policy.Principal{Type: "Owner", ID: "owner", Level: 100}, false); okOpen && len(raw) > 0 {
					return raw, nil
				}
			}
		}
	}
	return nil, fmt.Errorf("memory: encrypted wasm blob %q not found in %q", wasmPath, shard)
}

// ErrSkillHostedInvokeDenied is returned when a caller requests Mode 2 hosted execution on a tee-only skill.
var ErrSkillHostedInvokeDenied = errors.New("memory: skill is tee-only and does not permit hosted execution")

// WasmDecryptCount returns the cumulative number of hosted `.wasm.enc` AES-GCM decryptions performed.
func (s *Service) WasmDecryptCount() int64 {
	if s == nil {
		return 0
	}
	return s.wasmDecryptCount.Load()
}

// ResolvePublishedSkillForHostedInvoke resolves and validates a published skill's manifest in RAM/KV
// without touching `.wasm.enc` blobs or wallet HMAC keys (zero-decrypt pre-402 shield).
func (s *Service) ResolvePublishedSkillForHostedInvoke(name, version, commitHash string) (*PublishedSkillEntry, error) {
	entry, err := s.ResolvePublishedTEESkill(name, version, commitHash)
	if err != nil {
		return nil, err
	}
	if !entry.Manifest.AllowsHostedInvoke() {
		return nil, fmt.Errorf("%w: %s@%s", ErrSkillHostedInvokeDenied, entry.Name, entry.Version)
	}
	return entry, nil
}

// DecryptPublishedSkillWasm loads and decrypts a resolved hosted skill's `.wasm.enc` blob ONLY after
// input validation and HTTP 402 BRC-105 payment settlement have succeeded.
func (s *Service) DecryptPublishedSkillWasm(ctx context.Context, entry *PublishedSkillEntry) ([]byte, error) {
	if entry == nil {
		return nil, errors.New("memory: nil skill entry")
	}
	if !entry.Manifest.AllowsHostedInvoke() {
		return nil, fmt.Errorf("%w: %s@%s", ErrSkillHostedInvokeDenied, entry.Name, entry.Version)
	}
	encWasm, err := s.loadEncryptedSkillBlob(ctx, entry.Shard, entry.WasmPath)
	if err != nil {
		return nil, err
	}
	kWasm, err := s.deriveTEESkillWasmKey(ctx, entry.Name, entry.Manifest.WasmSHA256)
	if err != nil {
		return nil, err
	}
	defer clear(kWasm[:])

	s.wasmDecryptCount.Add(1)
	plainWasm, err := tee.DecryptWasmAESGCM(kWasm[:], entry.Manifest.WasmSHA256, encWasm)
	if err != nil {
		return nil, fmt.Errorf("memory: decrypt hosted skill wasm: %w", err)
	}
	if err := sandbox.VerifyManifest(entry.Manifest, plainWasm); err != nil {
		clear(plainWasm)
		return nil, err
	}
	return plainWasm, nil
}

// LoadPublishedSkillForHostedInvoke loads a published skill for Mode 2 (Seller-Hosted HTTP 402) execution,
// decrypting the sealed .wasm.enc blob in seller RAM with the seller's wallet HMAC key and verifying its manifest.
func (s *Service) LoadPublishedSkillForHostedInvoke(ctx context.Context, name, version, commitHash string) (*PublishedSkillEntry, []byte, error) {
	entry, err := s.ResolvePublishedSkillForHostedInvoke(name, version, commitHash)
	if err != nil {
		return nil, nil, err
	}
	plainWasm, err := s.DecryptPublishedSkillWasm(ctx, entry)
	if err != nil {
		return nil, nil, err
	}
	return entry, plainWasm, nil
}

// SkillSignerPubHex returns the compressed hex public key used to sign hosted Box receipts
// without performing a dummy ECDSA signature on the hot path.
func (s *Service) SkillSignerPubHex(ctx context.Context) (string, error) {
	if s == nil || s.port == nil {
		return "", errors.New("memory: chain port unavailable for skill signing")
	}
	pub := s.commitAuthorPubHex(ctx)
	if pub == "" {
		return "", errors.New("memory: empty skill signer public key")
	}
	return pub, nil
}

// SkillSignDigest signs a digest using the node's manifest/receipt signing key (matching commitAuthorPubHex).
func (s *Service) SkillSignDigest(ctx context.Context, digest []byte) (string, []byte, error) {
	if s == nil || s.port == nil {
		return "", nil, errors.New("memory: chain port unavailable for skill signing")
	}
	pub := s.commitAuthorPubHex(ctx)
	sig, err := s.port.SignDigest(ctx, digest)
	return pub, sig, err
}
