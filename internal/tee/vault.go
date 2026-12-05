package tee

import (
	"bytes"
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"strings"
	"sync"

	dsecp "github.com/decred/dcrd/dcrec/secp256k1/v4"

	"github.com/kryptokrates/nektar/internal/core"
)

var (
	magicEncryptedWasm = []byte("NKTWASM1")
	magicECIESWrap     = []byte("NKTECIES")
	// RemitOPReturnTag is the 4-byte protocol tag embedded in atomic OP_FALSE OP_RETURN BRC-29 remittances.
	RemitOPReturnTag = []byte("nkr1")
)

// EncryptWasmAESGCM encrypts raw .wasm bytes under a 32-byte key using AES-256-GCM bound to wasmSHA256.
func EncryptWasmAESGCM(key32 []byte, wasmSHA256 string, plainWasm []byte) ([]byte, error) {
	if len(key32) != 32 {
		return nil, errors.New("tee: wasm encryption key must be 32 bytes")
	}
	if len(plainWasm) < 4 || string(plainWasm[:4]) != "\x00asm" {
		return nil, errors.New("tee: invalid plaintext WebAssembly magic header")
	}
	sum := sha256.Sum256(plainWasm)
	normHash := strings.ToLower(strings.TrimSpace(wasmSHA256))
	if hex.EncodeToString(sum[:]) != normHash {
		return nil, errors.New("tee: plaintext wasm sha256 mismatch before encryption")
	}
	blk, err := aes.NewCipher(key32)
	if err != nil {
		return nil, err
	}
	gcm, err := cipher.NewGCM(blk)
	if err != nil {
		return nil, err
	}
	var nonce [12]byte
	if _, err := rand.Read(nonce[:]); err != nil {
		return nil, err
	}
	aad := []byte("nektar/wasm-aead/v2:" + normHash)
	ct := gcm.Seal(nil, nonce[:], plainWasm, aad)
	out := make([]byte, 0, len(magicEncryptedWasm)+len(nonce)+len(ct))
	out = append(out, magicEncryptedWasm...)
	out = append(out, nonce[:]...)
	out = append(out, ct...)
	return out, nil
}

// DecryptWasmAESGCM decrypts an NKTWASM1 ciphertext and verifies its SHA-256 matches wasmSHA256.
func DecryptWasmAESGCM(key32 []byte, wasmSHA256 string, blob []byte) ([]byte, error) {
	if len(key32) != 32 {
		return nil, errors.New("tee: wasm decryption key must be 32 bytes")
	}
	if len(blob) < len(magicEncryptedWasm)+12+16 || !bytes.Equal(blob[:len(magicEncryptedWasm)], magicEncryptedWasm) {
		return nil, errors.New("tee: invalid NKTWASM1 encrypted wasm header")
	}
	normHash := strings.ToLower(strings.TrimSpace(wasmSHA256))
	nonce := blob[len(magicEncryptedWasm) : len(magicEncryptedWasm)+12]
	ct := blob[len(magicEncryptedWasm)+12:]
	blk, err := aes.NewCipher(key32)
	if err != nil {
		return nil, err
	}
	gcm, err := cipher.NewGCM(blk)
	if err != nil {
		return nil, err
	}
	aad := []byte("nektar/wasm-aead/v2:" + normHash)
	plain, err := gcm.Open(nil, nonce, ct, aad)
	if err != nil {
		return nil, fmt.Errorf("tee: decrypt wasm AES-256-GCM failed: %w", err)
	}
	sum := sha256.Sum256(plain)
	if hex.EncodeToString(sum[:]) != normHash {
		clear(plain)
		return nil, errors.New("tee: decrypted wasm sha256 mismatch")
	}
	return plain, nil
}

// WrapKeyECIES wraps a secret payload to recipientPubHex (33-byte compressed secp256k1) using
// ephemeral ECDH + domain-separated SHA-256 KDF + AES-256-GCM.
func WrapKeyECIES(recipientPubHex string, plaintext []byte, aadLabel string) ([]byte, error) {
	pubBytes, err := hex.DecodeString(strings.ToLower(strings.TrimSpace(recipientPubHex)))
	if err != nil || len(pubBytes) != 33 {
		return nil, errors.New("tee: recipientPubHex must be 33-byte compressed pubkey hex")
	}
	recPub, err := dsecp.ParsePubKey(pubBytes)
	if err != nil {
		return nil, fmt.Errorf("tee: parse recipient pubkey: %w", err)
	}
	var ephemSeed [32]byte
	if _, err := rand.Read(ephemSeed[:]); err != nil {
		return nil, err
	}
	defer core.Zero32Array(&ephemSeed)
	ephemPriv := dsecp.PrivKeyFromBytes(ephemSeed[:])
	defer ephemPriv.Zero()

	shared, err := core.FastECDHSharedFromPub(ephemPriv, recPub)
	if err != nil {
		return nil, fmt.Errorf("tee: ECIES ECDH: %w", err)
	}
	defer core.ZeroBytes(shared[:])

	ephemPubBytes := ephemPriv.PubKey().SerializeCompressed()
	symKey := deriveECIESKey(shared[:], ephemPubBytes, pubBytes, aadLabel)
	defer core.Zero32Array(&symKey)

	blk, err := aes.NewCipher(symKey[:])
	if err != nil {
		return nil, err
	}
	gcm, err := cipher.NewGCM(blk)
	if err != nil {
		return nil, err
	}
	var nonce [12]byte
	if _, err := rand.Read(nonce[:]); err != nil {
		return nil, err
	}
	ct := gcm.Seal(nil, nonce[:], plaintext, []byte(aadLabel))
	out := make([]byte, 0, len(magicECIESWrap)+33+12+len(ct))
	out = append(out, magicECIESWrap...)
	out = append(out, ephemPubBytes...)
	out = append(out, nonce[:]...)
	out = append(out, ct...)
	return out, nil
}

func unwrapKeyECIES(priv *dsecp.PrivateKey, packet []byte, aadLabel string) ([]byte, error) {
	hdrLen := len(magicECIESWrap) + 33 + 12
	if priv == nil || len(packet) < hdrLen+16 || !bytes.Equal(packet[:len(magicECIESWrap)], magicECIESWrap) {
		return nil, errors.New("tee: invalid NKTECIES envelope")
	}
	ephemPubBytes := packet[len(magicECIESWrap) : len(magicECIESWrap)+33]
	nonce := packet[len(magicECIESWrap)+33 : hdrLen]
	ct := packet[hdrLen:]

	ephemPub, err := dsecp.ParsePubKey(ephemPubBytes)
	if err != nil {
		return nil, fmt.Errorf("tee: parse ephemeral pubkey: %w", err)
	}
	shared, err := core.FastECDHSharedFromPub(priv, ephemPub)
	if err != nil {
		return nil, fmt.Errorf("tee: ECIES unwrap ECDH: %w", err)
	}
	defer core.ZeroBytes(shared[:])

	recPubBytes := priv.PubKey().SerializeCompressed()
	symKey := deriveECIESKey(shared[:], ephemPubBytes, recPubBytes, aadLabel)
	defer core.Zero32Array(&symKey)

	blk, err := aes.NewCipher(symKey[:])
	if err != nil {
		return nil, err
	}
	gcm, err := cipher.NewGCM(blk)
	if err != nil {
		return nil, err
	}
	return gcm.Open(nil, nonce, ct, []byte(aadLabel))
}

func deriveECIESKey(shared, ephemPub, recPub []byte, aad string) [32]byte {
	h := sha256.New()
	_, _ = h.Write([]byte("nektar/ecies/v1|"))
	_, _ = h.Write(shared)
	_, _ = h.Write(ephemPub)
	_, _ = h.Write(recPub)
	_, _ = h.Write([]byte(aad))
	var out [32]byte
	copy(out[:], h.Sum(nil))
	return out
}

// CachedSkillBundle holds a verified manifest, commit hash, and decrypted .wasm module in enclave RAM.
type CachedSkillBundle struct {
	SkillName    string
	Version      string
	CommitHash   string
	WasmSHA256   string
	ManifestJSON []byte
}

// EnclaveVault holds an ephemeral in-RAM-only ECDH keypair and decrypted WASM modules inside an
// AMD SEV-SNP enclave. Plaintext keys and .wasm bytes NEVER touch disk and are zeroed on Close().
type EnclaveVault struct {
	mu      sync.RWMutex
	priv    *dsecp.PrivateKey
	pubHex  string
	modules map[string][]byte            // lower(wasmSHA256) -> plaintext .wasm in encrypted RAM
	bundles map[string]CachedSkillBundle // lower(skillName + "@" + version) & lower(skillName) -> bundle
	closed  bool
}

// NewEnclaveVault generates a fresh ephemeral in-RAM secp256k1 keypair for SEV-SNP key unsealing.
func NewEnclaveVault() (*EnclaveVault, error) {
	var seed [32]byte
	if _, err := rand.Read(seed[:]); err != nil {
		return nil, fmt.Errorf("tee: generate enclave ephemeral seed: %w", err)
	}
	defer core.Zero32Array(&seed)
	priv := dsecp.PrivKeyFromBytes(seed[:])
	pubHex := strings.ToLower(hex.EncodeToString(priv.PubKey().SerializeCompressed()))
	return &EnclaveVault{
		priv:    priv,
		pubHex:  pubHex,
		modules: make(map[string][]byte),
		bundles: make(map[string]CachedSkillBundle),
	}, nil
}

// EphemeralPubHex returns the 33-byte compressed hex public key bound into SEV-SNP UnsealReportData.
func (v *EnclaveVault) EphemeralPubHex() string {
	v.mu.RLock()
	defer v.mu.RUnlock()
	return v.pubHex
}

// GetWasm returns a defensive copy of an unsealed .wasm binary from enclave RAM if present.
func (v *EnclaveVault) GetWasm(wasmSHA256 string) ([]byte, bool) {
	key := strings.ToLower(strings.TrimSpace(wasmSHA256))
	v.mu.RLock()
	defer v.mu.RUnlock()
	if v.closed {
		return nil, false
	}
	raw, ok := v.modules[key]
	if !ok || len(raw) == 0 {
		return nil, false
	}
	return append([]byte(nil), raw...), true
}

const (
	maxEnclaveVaultModules     = 32
	maxEnclaveVaultModuleBytes = 128 << 20 // 128 MiB total in-RAM unsealed WASM cap
)

// UnsealAndCache unwraps wrappedKey via the enclave's ephemeral RAM key, decrypts encryptedWasm,
// verifies its SHA-256, zeroes the transient AES key, and caches the .wasm in enclave RAM.
func (v *EnclaveVault) UnsealAndCache(wasmSHA256 string, wrappedKey, encryptedWasm []byte) ([]byte, error) {
	normHash := strings.ToLower(strings.TrimSpace(wasmSHA256))
	v.mu.Lock()
	defer v.mu.Unlock()
	if v.closed || v.priv == nil {
		return nil, errors.New("tee: enclave vault is closed")
	}
	aad := "nektar/tee-unseal-key/v2:" + normHash
	kWasm, err := unwrapKeyECIES(v.priv, wrappedKey, aad)
	if err != nil {
		return nil, fmt.Errorf("tee: unwrap wasm key: %w", err)
	}
	defer clear(kWasm)

	plainWasm, err := DecryptWasmAESGCM(kWasm, normHash, encryptedWasm)
	if err != nil {
		return nil, err
	}
	if len(plainWasm) > maxEnclaveVaultModuleBytes {
		clear(plainWasm)
		return nil, fmt.Errorf("tee: unsealed wasm exceeds %d-byte enclave vault cap", maxEnclaveVaultModuleBytes)
	}
	if old, existed := v.modules[normHash]; existed {
		clear(old)
		delete(v.modules, normHash)
	}
	var totalBytes int
	for _, m := range v.modules {
		totalBytes += len(m)
	}
	for len(v.modules) >= maxEnclaveVaultModules || totalBytes+len(plainWasm) > maxEnclaveVaultModuleBytes {
		var victim string
		for k := range v.modules {
			victim = k
			break
		}
		if victim == "" {
			break
		}
		totalBytes -= len(v.modules[victim])
		clear(v.modules[victim])
		delete(v.modules, victim)
	}
	v.modules[normHash] = plainWasm
	return append([]byte(nil), plainWasm...), nil
}

// WrapWasmKeyForEnclave wraps a 32-byte K_wasm for a verified enclave's ephemeral pubkey.
func WrapWasmKeyForEnclave(enclavePubHex, wasmSHA256 string, kWasm32 []byte) ([]byte, error) {
	if len(kWasm32) != 32 {
		return nil, errors.New("tee: kWasm32 must be 32 bytes")
	}
	aad := "nektar/tee-unseal-key/v2:" + strings.ToLower(strings.TrimSpace(wasmSHA256))
	return WrapKeyECIES(enclavePubHex, kWasm32, aad)
}

// StoreBundleMetadata indexes a verified skill manifest in enclave RAM so subsequent calls
// succeed with zero Seller contact even after the Seller goes completely offline.
func (v *EnclaveVault) StoreBundleMetadata(b CachedSkillBundle) {
	v.mu.Lock()
	defer v.mu.Unlock()
	if v.closed {
		return
	}
	nameKey := strings.ToLower(strings.TrimSpace(b.SkillName))
	cp := CachedSkillBundle{
		SkillName:    b.SkillName,
		Version:      b.Version,
		CommitHash:   strings.ToLower(strings.TrimSpace(b.CommitHash)),
		WasmSHA256:   strings.ToLower(strings.TrimSpace(b.WasmSHA256)),
		ManifestJSON: append([]byte(nil), b.ManifestJSON...),
	}
	v.bundles[nameKey] = cp
	if b.Version != "" {
		v.bundles[nameKey+"@"+strings.ToLower(strings.TrimSpace(b.Version))] = cp
	}
	if cp.CommitHash != "" {
		v.bundles[nameKey+"#"+cp.CommitHash] = cp
	}
}

// LookupBundle finds an unsealed skill bundle in enclave RAM by name and optional version/commitHash.
func (v *EnclaveVault) LookupBundle(skillName, version, commitHash string) (CachedSkillBundle, []byte, bool) {
	nameKey := strings.ToLower(strings.TrimSpace(skillName))
	verKey := strings.ToLower(strings.TrimSpace(version))
	comKey := strings.ToLower(strings.TrimSpace(commitHash))

	v.mu.RLock()
	defer v.mu.RUnlock()
	if v.closed {
		return CachedSkillBundle{}, nil, false
	}
	var (
		b  CachedSkillBundle
		ok bool
	)
	switch {
	case comKey != "":
		b, ok = v.bundles[nameKey+"#"+comKey]
	case verKey != "":
		b, ok = v.bundles[nameKey+"@"+verKey]
	default:
		b, ok = v.bundles[nameKey]
	}
	if !ok {
		return CachedSkillBundle{}, nil, false
	}
	if verKey != "" && !strings.EqualFold(b.Version, verKey) {
		return CachedSkillBundle{}, nil, false
	}
	if comKey != "" && !strings.EqualFold(b.CommitHash, comKey) {
		return CachedSkillBundle{}, nil, false
	}
	wasm, wOK := v.modules[b.WasmSHA256]
	if !wOK || len(wasm) == 0 {
		return CachedSkillBundle{}, nil, false
	}
	return b, append([]byte(nil), wasm...), true
}

// Close zeroes the ephemeral private key and every decrypted .wasm module in enclave RAM.
func (v *EnclaveVault) Close() {
	if v == nil {
		return
	}
	v.mu.Lock()
	defer v.mu.Unlock()
	if v.closed {
		return
	}
	v.closed = true
	if v.priv != nil {
		v.priv.Zero()
		v.priv = nil
	}
	for k, mod := range v.modules {
		clear(mod)
		delete(v.modules, k)
	}
	clear(v.bundles)
}
