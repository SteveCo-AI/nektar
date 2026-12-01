//go:build !windows

package hub

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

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
	return OpenOverlayStoreWithEnv(ctx, idxPath, blobsDir, nil)
}

// OpenOverlayStoreWithEnv opens Lightweb's stock `overlay-engine/pkg/store.Store`, honoring
// LightBSV's OVERLAY_STORE_INDEX (pebble:///dir or sqlite:///file.db), OVERLAY_STORE_BLOBS (file:///dir),
// OVERLAY_STORE_WAL_SYNC_MS, OVERLAY_STORE_BLOB_FSYNC, and OVERLAY_STORE_CACHE_MB when set.
func OpenOverlayStoreWithEnv(ctx context.Context, defaultIdxPath, defaultBlobsDir string, getenv func(string) string) (*OverlayStore, error) {
	get := func(k string) string {
		if getenv == nil {
			return ""
		}
		return strings.TrimSpace(getenv(k))
	}

	idxURL := get("OVERLAY_STORE_INDEX")
	if idxURL == "" {
		absIdx, err := filepath.Abs(defaultIdxPath)
		if err != nil {
			return nil, fmt.Errorf("hub overlay store: abs index path: %w", err)
		}
		if err := os.MkdirAll(filepath.Dir(absIdx), 0o700); err != nil {
			return nil, fmt.Errorf("hub overlay store: mkdir index: %w", err)
		}
		idxURL = toOverlayStoreURL("sqlite", absIdx)
	} else if dirPath, ok := strings.CutPrefix(idxURL, "pebble://"); ok {
		if err := os.MkdirAll(filepath.FromSlash(dirPath), 0o700); err != nil {
			return nil, fmt.Errorf("hub overlay store: mkdir pebble index: %w", err)
		}
	} else if filePath, ok := strings.CutPrefix(idxURL, "sqlite://"); ok {
		if err := os.MkdirAll(filepath.Dir(filepath.FromSlash(filePath)), 0o700); err != nil {
			return nil, fmt.Errorf("hub overlay store: mkdir sqlite index: %w", err)
		}
	}

	blobsURL := get("OVERLAY_STORE_BLOBS")
	if blobsURL == "" {
		absBlobs, err := filepath.Abs(defaultBlobsDir)
		if err != nil {
			return nil, fmt.Errorf("hub overlay store: abs blobs path: %w", err)
		}
		if err := os.MkdirAll(absBlobs, 0o700); err != nil {
			return nil, fmt.Errorf("hub overlay store: mkdir blobs: %w", err)
		}
		blobsURL = toOverlayStoreURL("file", absBlobs)
	} else if dirPath, ok := strings.CutPrefix(blobsURL, "file://"); ok {
		if err := os.MkdirAll(filepath.FromSlash(dirPath), 0o700); err != nil {
			return nil, fmt.Errorf("hub overlay store: mkdir blobs: %w", err)
		}
	}

	storeCfg := oestore.Config{
		IndexURL: idxURL,
		BlobsURL: blobsURL,
	}
	if raw := get("OVERLAY_STORE_WAL_SYNC_MS"); raw != "" {
		if ms, err := strconv.Atoi(raw); err == nil && ms >= 0 {
			storeCfg.WALSync = time.Duration(ms) * time.Millisecond
		}
	}
	if raw := get("OVERLAY_STORE_BLOB_FSYNC"); strings.EqualFold(raw, "true") || raw == "1" {
		storeCfg.BlobFsync = true
	}
	if raw := get("OVERLAY_STORE_CACHE_MB"); raw != "" {
		if mb, err := strconv.Atoi(raw); err == nil && mb > 0 {
			storeCfg.CacheMB = mb
		}
	}

	st, err := oestore.Open(ctx, storeCfg)
	if err != nil {
		return nil, fmt.Errorf("hub overlay store: open overlay-engine store: %w", err)
	}
	return &OverlayStore{
		Store: st,
		Blobs: st.Blobs,
	}, nil
}
