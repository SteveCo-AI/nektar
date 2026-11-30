package bstack

import (
	"errors"
	"fmt"
	"os"
	"runtime"

	"github.com/lightwebinc/bstore/backend"
)

// NativeBackendStore adapts Lightweb's stock content-addressed `bstore/backend.Native`
// (atomic write-sync-chmod-rename + BRC-167 Profile 1 4 MiB objects + streaming Open)
// to Nektar's ObjectStore interface across Linux, macOS, and Windows (RFC-005 Phase 1).
type NativeBackendStore struct {
	native *backend.Native
}

var _ ObjectStore = (*NativeBackendStore)(nil)

// OpenNativeBackendStore opens Lightweb's stock `bstore/backend.Native` store under dir,
// advertising BRC-167 object URLs under baseURL.
func OpenNativeBackendStore(dir, baseURL string) (*NativeBackendStore, error) {
	n, err := backend.OpenNative(dir, baseURL)
	if err != nil {
		return nil, fmt.Errorf("bstore backend: open native store: %w", err)
	}
	return &NativeBackendStore{native: n}, nil
}

// Native exposes the underlying stock `bstore/backend.Native` hold backend.
func (s *NativeBackendStore) Native() *backend.Native {
	if s == nil {
		return nil
	}
	return s.native
}

// PutObject validates SHA-256 and persists data atomically via `bstore/backend.Native.Put`.
func (s *NativeBackendStore) PutObject(hash [32]byte, data []byte) error {
	if s == nil || s.native == nil {
		return errors.New("bstore backend: store unavailable")
	}
	err := s.native.Put(hash, data)
	if err != nil && runtime.GOOS == "windows" {
		// Upstream bstore/backend.Native.PutHashed writes, fsyncs, and atomically renames the file,
		// then calls syncDir() (os.Open(dir).Sync()), which Windows rejects with ERROR_ACCESS_DENIED
		// on directory handles. Verify the object landed intact at its canonical path before accepting.
		var pe *os.PathError
		if errors.As(err, &pe) && pe.Op == "sync" && s.native.Size(hash) == int64(len(data)) {
			return nil
		}
	}
	return err
}

// GetObject reads the full verified object from `bstore/backend.Native`.
func (s *NativeBackendStore) GetObject(hash [32]byte) ([]byte, error) {
	if s == nil || s.native == nil {
		return nil, ErrChirpObjectMissing
	}
	sz := s.native.Size(hash)
	if sz < 0 {
		return nil, ErrChirpObjectMissing
	}
	data, err := s.native.Get(hash, 0, uint64(sz))
	if errors.Is(err, backend.ErrMissing) {
		return nil, ErrChirpObjectMissing
	}
	return data, err
}

// Open opens the underlying read-only object file for streaming HTTP Range responses.
func (s *NativeBackendStore) Open(hash [32]byte) (*os.File, error) {
	if s == nil || s.native == nil {
		return nil, ErrChirpObjectMissing
	}
	f, err := s.native.Open(hash)
	if errors.Is(err, backend.ErrMissing) {
		return nil, ErrChirpObjectMissing
	}
	return f, err
}

// Has reports whether hash is held on disk.
func (s *NativeBackendStore) Has(hash [32]byte) bool {
	return s != nil && s.native != nil && s.native.Has(hash)
}

// ServeURL returns the canonical BRC-167 URL for root on this backend.
func (s *NativeBackendStore) ServeURL(root [32]byte) string {
	if s == nil || s.native == nil {
		return ""
	}
	return s.native.ServeURL(root)
}
