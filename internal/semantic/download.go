package semantic

import (
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/kryptokrates/nektar/internal/core"
)

const (
	downloadSizeSlackBytes = 4096
	maxSafetensorsAlignPad = 4096
	maxSafetensorsHdrCap   = 16 << 20
)

// ModelDir returns the go-potion-compatible cache directory for modelName under baseDir
// (e.g. <dataDir>/models/BASE8M), matching go-potion's <GO_POTION_HOME>/<Model> layout.
func ModelDir(baseDir, modelName string) string {
	if spec, ok := LookupModelSpec(modelName); ok {
		return filepath.Join(baseDir, string(spec.PotionModel))
	}
	clean := strings.TrimPrefix(strings.TrimSpace(modelName), "minishlab/")
	if clean == "" {
		clean = string(knownModels[0].PotionModel)
	}
	return filepath.Join(baseDir, clean)
}

// VerifyModelFiles verifies that every file pinned in spec exists in dir and matches its exact SHA-256 digest.
// For model.safetensors, this accepts either the exact raw HuggingFace SHA-256 or its mathematically equivalent
// 4096-byte space-padded aligned form written in-place by go-potion on first load.
func VerifyModelFiles(dir string, spec ModelSpec) error {
	for _, f := range spec.Files {
		p := filepath.Join(dir, f.Name)
		if f.Name == "model.safetensors" && f.SHA256 != "" {
			if err := verifySafetensorsFile(p, f); err != nil {
				return err
			}
			continue
		}
		got, err := fileSHA256Hex(p)
		if err != nil {
			return fmt.Errorf("semantic: missing or unreadable %s: %w", f.Name, err)
		}
		if f.SHA256 != "" && !strings.EqualFold(got, f.SHA256) {
			return fmt.Errorf("semantic: sha256 mismatch for %s: got %s want %s", f.Name, got, f.SHA256)
		}
	}
	return nil
}

// verifySafetensorsFile verifies model.safetensors against spec.SHA256.
// If go-potion padded the safetensors JSON header with trailing ASCII spaces (0x20) to align
// the embeddings tensor to a 4096-byte page boundary, this strips those exact padding bytes
// back to the original header length and verifies the original pinned SHA-256 over every byte.
func verifySafetensorsFile(path string, spec FileSpec) error {
	st, err := os.Stat(path)
	if err != nil {
		return fmt.Errorf("semantic: missing or unreadable %s: %w", spec.Name, err)
	}
	if spec.Size <= 0 || st.Size() == spec.Size {
		got, hErr := fileSHA256Hex(path)
		if hErr != nil {
			return fmt.Errorf("semantic: hash %s: %w", spec.Name, hErr)
		}
		if !strings.EqualFold(got, spec.SHA256) {
			return fmt.Errorf("semantic: sha256 mismatch for %s: got %s want %s", spec.Name, got, spec.SHA256)
		}
		return nil
	}
	pad := st.Size() - spec.Size
	if pad < 0 || pad >= maxSafetensorsAlignPad {
		return fmt.Errorf("semantic: unexpected size for %s: got %d want %d", spec.Name, st.Size(), spec.Size)
	}
	got, err := unalignedSafetensorsSHA256(path, pad)
	if err != nil {
		return fmt.Errorf("semantic: verify aligned %s: %w", spec.Name, err)
	}
	if !strings.EqualFold(got, spec.SHA256) {
		return fmt.Errorf("semantic: sha256 mismatch for aligned %s: got %s want %s", spec.Name, got, spec.SHA256)
	}
	return nil
}

func unalignedSafetensorsSHA256(path string, pad int64) (string, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer f.Close()

	var lenBuf [8]byte
	if _, err := io.ReadFull(f, lenBuf[:]); err != nil {
		return "", err
	}
	hdrLen := binary.LittleEndian.Uint64(lenBuf[:])
	if hdrLen > maxSafetensorsHdrCap || int64(hdrLen) <= pad {
		return "", fmt.Errorf("invalid aligned safetensors header length %d (pad=%d)", hdrLen, pad)
	}
	origHdrLen := hdrLen - uint64(pad)
	hdr := make([]byte, hdrLen)
	if _, err := io.ReadFull(f, hdr); err != nil {
		return "", err
	}
	for i := origHdrLen; i < hdrLen; i++ {
		if hdr[i] != ' ' {
			return "", fmt.Errorf("non-space byte 0x%02x in safetensors alignment padding", hdr[i])
		}
	}

	h := sha256.New()
	var origLenBuf [8]byte
	binary.LittleEndian.PutUint64(origLenBuf[:], origHdrLen)
	h.Write(origLenBuf[:])
	h.Write(hdr[:origHdrLen])
	if _, err := io.Copy(h, f); err != nil {
		return "", err
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

// IsModelCached checks whether modelName is already cached and SHA-256 verified under baseDir.
func IsModelCached(baseDir, modelName string) (string, bool) {
	spec, ok := LookupModelSpec(modelName)
	if !ok {
		return "", false
	}
	dir := ModelDir(baseDir, spec.Name)
	if err := VerifyModelFiles(dir, spec); err != nil {
		return dir, false
	}
	return dir, true
}

// EnsureModelDownloaded guarantees all pinned files for modelName exist under baseDir and match their SHA-256 digests.
// Downloads stream to temporary files over SafeHTTPClient and atomically rename only after checksum verification passes.
func EnsureModelDownloaded(ctx context.Context, baseDir, modelName string, client *http.Client) (string, error) {
	spec, ok := LookupModelSpec(modelName)
	if !ok {
		return "", fmt.Errorf("semantic: unknown Model2Vec model %q", modelName)
	}
	dir := ModelDir(baseDir, spec.Name)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return "", fmt.Errorf("semantic: mkdir %s: %w", dir, err)
	}
	if err := VerifyModelFiles(dir, spec); err == nil {
		return dir, nil
	}
	if client == nil {
		client = core.SafeHTTPClient(core.SafeHTTPOpts{
			Timeout:      5 * time.Minute,
			RequireHTTPS: true,
		})
	}
	for _, f := range spec.Files {
		dst := filepath.Join(dir, f.Name)
		if isFileAlreadyVerified(dst, f) {
			continue
		}
		if err := downloadVerifiedFile(ctx, client, spec.URLFor(f.Name), dst, f); err != nil {
			return "", err
		}
	}
	if err := VerifyModelFiles(dir, spec); err != nil {
		return "", err
	}
	return dir, nil
}

func isFileAlreadyVerified(dst string, f FileSpec) bool {
	if f.Name == "model.safetensors" && f.SHA256 != "" {
		return verifySafetensorsFile(dst, f) == nil
	}
	got, err := fileSHA256Hex(dst)
	return err == nil && (f.SHA256 == "" || strings.EqualFold(got, f.SHA256))
}

// DownloadModelFromBaseURL fetches a ModelSpec from a custom base URL (used by tests and mirrors),
// enforcing exact SHA-256 verification before committing files into baseDir.
func DownloadModelFromBaseURL(ctx context.Context, baseDir string, spec ModelSpec, baseURL string, client *http.Client) (string, error) {
	dir := ModelDir(baseDir, spec.Name)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return "", fmt.Errorf("semantic: mkdir %s: %w", dir, err)
	}
	if client == nil {
		client = core.SafeHTTPClient(core.SafeHTTPOpts{
			Timeout:      5 * time.Minute,
			RequireHTTPS: true,
		})
	}
	trimmed := strings.TrimRight(baseURL, "/")
	for _, f := range spec.Files {
		dst := filepath.Join(dir, f.Name)
		if err := downloadVerifiedFile(ctx, client, trimmed+"/"+f.Name, dst, f); err != nil {
			return "", err
		}
	}
	if err := VerifyModelFiles(dir, spec); err != nil {
		return "", err
	}
	return dir, nil
}

func downloadVerifiedFile(ctx context.Context, client *http.Client, url, dst string, spec FileSpec) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return fmt.Errorf("semantic: build download request for %s: %w", spec.Name, err)
	}
	req.Header.Set("User-Agent", "nektar/0.1")

	resp, err := client.Do(req)
	if err != nil {
		return fmt.Errorf("semantic: download %s: %w", spec.Name, err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("semantic: download %s: HTTP %d", spec.Name, resp.StatusCode)
	}

	tmp := dst + ".tmp"
	f, err := os.OpenFile(tmp, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o600)
	if err != nil {
		return fmt.Errorf("semantic: create temp %s: %w", tmp, err)
	}
	cleanup := func() {
		_ = f.Close()
		_ = os.Remove(tmp)
	}

	h := sha256.New()
	var reader io.Reader = resp.Body
	maxBytes := int64(0)
	if spec.Size > 0 {
		maxBytes = spec.Size + downloadSizeSlackBytes
		reader = io.LimitReader(resp.Body, maxBytes+1)
	}
	written, copyErr := io.Copy(io.MultiWriter(f, h), reader)
	if copyErr != nil {
		cleanup()
		return fmt.Errorf("semantic: stream %s: %w", spec.Name, copyErr)
	}
	if maxBytes > 0 && written > maxBytes {
		cleanup()
		return fmt.Errorf("semantic: %s exceeds maximum expected size %d bytes", spec.Name, maxBytes)
	}
	if err := f.Close(); err != nil {
		_ = os.Remove(tmp)
		return fmt.Errorf("semantic: close temp %s: %w", tmp, err)
	}
	gotHex := hex.EncodeToString(h.Sum(nil))
	if spec.SHA256 != "" && !strings.EqualFold(gotHex, spec.SHA256) {
		_ = os.Remove(tmp)
		return fmt.Errorf("semantic: sha256 mismatch downloading %s: got %s want %s", spec.Name, gotHex, spec.SHA256)
	}
	if err := os.Rename(tmp, dst); err != nil {
		_ = os.Remove(tmp)
		return fmt.Errorf("semantic: commit %s: %w", spec.Name, err)
	}
	return nil
}

func fileSHA256Hex(path string) (string, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer f.Close()
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return "", err
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}
