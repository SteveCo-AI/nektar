//go:build !windows

package hub

import (
	"context"
	"fmt"
	"os"
	"path/filepath"

	"github.com/bsv-blockchain/go-overlay-services/pkg/core/engine"
	"github.com/bsv-blockchain/go-sdk/chainhash"
	oestore "github.com/lightwebinc/overlay-engine/pkg/store"
)

// BlobStore is the content-addressed BEEF blob store interface (backed by Lightweb overlay-engine/pkg/store.Blobs).
type BlobStore interface {
	Put(ctx context.Context, txid chainhash.Hash, data []byte) error
	Get(ctx context.Context, txid chainhash.Hash) ([]byte, error)
	Has(ctx context.Context, txid chainhash.Hash) (bool, error)
	Delete(ctx context.Context, txid chainhash.Hash) error
	Close() error
}

// OverlayStore wraps Lightweb's stock `overlay-engine/pkg/store.Store` (SQLite/Pebble outpoint index +
// atomic fileblobs), satisfying `go-overlay-services/pkg/core/engine.Storage` and `DeleteAppliedTransaction`
// with zero hand-rolled SQLite or blob duplication (RFC-004 Phase 5).
type OverlayStore struct {
	*oestore.Store
	Blobs BlobStore
}

var _ engine.Storage = (*OverlayStore)(nil)

// OpenOverlayStore opens Lightweb's stock `overlay-engine/pkg/store.Store` with a SQLite outpoint index
// at idxPath and atomic sharded fileblobs at blobsDir.
func OpenOverlayStore(ctx context.Context, idxPath, blobsDir string) (*OverlayStore, error) {
	absIdx, err := filepath.Abs(idxPath)
	if err != nil {
		return nil, fmt.Errorf("hub overlay store: abs index path: %w", err)
	}
	absBlobs, err := filepath.Abs(blobsDir)
	if err != nil {
		return nil, fmt.Errorf("hub overlay store: abs blobs path: %w", err)
	}
	if err := os.MkdirAll(filepath.Dir(absIdx), 0o700); err != nil {
		return nil, fmt.Errorf("hub overlay store: mkdir index: %w", err)
	}
	if err := os.MkdirAll(absBlobs, 0o700); err != nil {
		return nil, fmt.Errorf("hub overlay store: mkdir blobs: %w", err)
	}
	st, err := oestore.Open(ctx, oestore.Config{
		IndexURL: "sqlite://" + filepath.ToSlash(absIdx),
		BlobsURL: "file://" + filepath.ToSlash(absBlobs),
	})
	if err != nil {
		return nil, fmt.Errorf("hub overlay store: open overlay-engine store: %w", err)
	}
	return &OverlayStore{
		Store: st,
		Blobs: st.Blobs,
	}, nil
}
