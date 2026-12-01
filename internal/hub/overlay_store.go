//go:build !windows

package hub

import (
	"context"
	"fmt"
	"os"
	"path/filepath"

	"github.com/bsv-blockchain/go-overlay-services/pkg/core/engine"
	oestore "github.com/lightwebinc/overlay-engine/pkg/store"
)

// OverlayStore wraps Lightweb's stock `overlay-engine/pkg/store.Store` (SQLite/Pebble outpoint index +
// atomic fileblobs), satisfying `go-overlay-services/pkg/core/engine.Storage` and `DeleteAppliedTransaction`
// with zero hand-rolled SQLite or forked schemas.
type OverlayStore struct {
	*oestore.Store
	Blobs BlobStore
}

var _ engine.Storage = (*OverlayStore)(nil)

func toOverlayStoreURL(scheme, absPath string) string {
	slash := filepath.ToSlash(absPath)
	// On Windows ("C:/path/to/file"), encode as "scheme://C://path/to/file" so overlay-engine/pkg/store.parseURL
	// preserves the root slash in filepath.Join("C:", "/path/to/file") -> "C:\path\to\file".
	if len(slash) >= 2 && slash[1] == ':' {
		return scheme + "://" + slash[:2] + "/" + slash[2:]
	}
	return scheme + "://" + slash
}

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
		IndexURL: toOverlayStoreURL("sqlite", absIdx),
		BlobsURL: toOverlayStoreURL("file", absBlobs),
	})
	if err != nil {
		return nil, fmt.Errorf("hub overlay store: open overlay-engine store: %w", err)
	}
	return &OverlayStore{
		Store: st,
		Blobs: st.Blobs,
	}, nil
}
