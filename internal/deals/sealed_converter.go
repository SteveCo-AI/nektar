package deals

import (
	"bytes"
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"

	"github.com/cschleiden/go-workflows/backend/converter"
	"github.com/cschleiden/go-workflows/backend/payload"
)

var sealedWorkflowPrefix = []byte("nktwf1:")

// SealedConverter wraps go-workflows' DefaultConverter with AES-256-GCM authenticated encryption
// so sensitive saga inputs, ClaimSignal content keys, and DeliveredText payloads are never stored
// as plaintext JSON inside workflows.sqlite (`history`, `pending_events`, `attributes`).
type SealedConverter struct {
	inner converter.Converter
	gcm   cipher.AEAD
}

// NewSealedConverter constructs an AES-256-GCM payload converter from a 32-byte key.
func NewSealedConverter(key [32]byte) (*SealedConverter, error) {
	if key == ([32]byte{}) {
		return nil, errors.New("deals: zero workflow encryption key refused")
	}
	blk, err := aes.NewCipher(key[:])
	if err != nil {
		return nil, err
	}
	gcm, err := cipher.NewGCM(blk)
	if err != nil {
		return nil, err
	}
	return &SealedConverter{
		inner: converter.DefaultConverter,
		gcm:   gcm,
	}, nil
}

// To serializes v via DefaultConverter and seals the bytes with AES-256-GCM (`nktwf1:<base64(nonce||ct)>`).
func (s *SealedConverter) To(v any) (payload.Payload, error) {
	raw, err := s.inner.To(v)
	if err != nil {
		return nil, err
	}
	nonce := make([]byte, s.gcm.NonceSize())
	if _, err := io.ReadFull(rand.Reader, nonce); err != nil {
		return nil, fmt.Errorf("deals: workflow nonce: %w", err)
	}
	sealed := s.gcm.Seal(nonce, nonce, raw, sealedWorkflowPrefix)
	encoded := make([]byte, len(sealedWorkflowPrefix)+base64.StdEncoding.EncodedLen(len(sealed)))
	copy(encoded, sealedWorkflowPrefix)
	base64.StdEncoding.Encode(encoded[len(sealedWorkflowPrefix):], sealed)
	return encoded, nil
}

// From opens an `nktwf1:` AES-256-GCM payload (with transparent read fallback for pre-migration JSON rows).
func (s *SealedConverter) From(data payload.Payload, v any) error {
	if !bytes.HasPrefix(data, sealedWorkflowPrefix) {
		return s.inner.From(data, v)
	}
	b64 := data[len(sealedWorkflowPrefix):]
	rawSealed := make([]byte, base64.StdEncoding.DecodedLen(len(b64)))
	n, err := base64.StdEncoding.Decode(rawSealed, b64)
	if err != nil {
		return fmt.Errorf("deals: decode workflow envelope: %w", err)
	}
	rawSealed = rawSealed[:n]
	ns := s.gcm.NonceSize()
	if len(rawSealed) < ns+s.gcm.Overhead() {
		return errors.New("deals: truncated workflow ciphertext")
	}
	pt, err := s.gcm.Open(nil, rawSealed[:ns], rawSealed[ns:], sealedWorkflowPrefix)
	if err != nil {
		return fmt.Errorf("deals: workflow payload authentication failed: %w", err)
	}
	defer clear(pt)
	return s.inner.From(pt, v)
}

func loadOrCreateWorkflowKey(dataDir string, inMem bool) ([32]byte, error) {
	var key [32]byte
	if inMem {
		if _, err := io.ReadFull(rand.Reader, key[:]); err != nil {
			return [32]byte{}, err
		}
		return key, nil
	}
	keyPath := filepath.Join(dataDir, "workflows.key")
	existing, err := os.ReadFile(keyPath)
	if err == nil {
		decoded, dErr := hex.DecodeString(strings.TrimSpace(string(existing)))
		if dErr != nil || len(decoded) != 32 || [32]byte(decoded) == ([32]byte{}) {
			return [32]byte{}, fmt.Errorf("deals: corrupt workflows.key at %s (refusing fail-open overwrite)", keyPath)
		}
		return [32]byte(decoded), nil
	}
	if !errors.Is(err, os.ErrNotExist) {
		return [32]byte{}, fmt.Errorf("deals: read workflows.key: %w", err)
	}
	if _, err := io.ReadFull(rand.Reader, key[:]); err != nil {
		return [32]byte{}, err
	}
	tmpPath := keyPath + ".tmp"
	f, err := os.OpenFile(tmpPath, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o600)
	if err != nil {
		return [32]byte{}, fmt.Errorf("deals: create workflows.key: %w", err)
	}
	if _, err := f.WriteString(hex.EncodeToString(key[:]) + "\n"); err != nil {
		_ = f.Close()
		_ = os.Remove(tmpPath)
		return [32]byte{}, fmt.Errorf("deals: write workflows.key: %w", err)
	}
	if err := f.Sync(); err != nil {
		_ = f.Close()
		_ = os.Remove(tmpPath)
		return [32]byte{}, fmt.Errorf("deals: sync workflows.key: %w", err)
	}
	if err := f.Close(); err != nil {
		_ = os.Remove(tmpPath)
		return [32]byte{}, fmt.Errorf("deals: close workflows.key: %w", err)
	}
	if err := os.Rename(tmpPath, keyPath); err != nil {
		_ = os.Remove(tmpPath)
		return [32]byte{}, fmt.Errorf("deals: commit workflows.key: %w", err)
	}
	return key, nil
}
