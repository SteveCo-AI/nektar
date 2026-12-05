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
	"github.com/bsv-blockchain/go-sdk/chainhash"
	"github.com/bsv-blockchain/go-sdk/transaction"
	oestore "github.com/lightwebinc/overlay-engine/pkg/store"

	"github.com/kryptokrates/nektar/internal/core"
)

const latestOverlayStoreEpoch = 1

type prestagedBlobKey struct{}

type prestagedBlobs struct {
	oestore.Blobs
}

func (p *prestagedBlobs) Put(ctx context.Context, txid chainhash.Hash, data []byte) error {
	if ctx != nil {
		if done, ok := ctx.Value(prestagedBlobKey{}).(chainhash.Hash); ok && done == txid {
			return nil
		}
	}
	return p.Blobs.Put(ctx, txid, data)
}

// OverlayStore wraps Lightweb's stock `overlay-engine/pkg/store.Store` (SQLite/Pebble outpoint index +
// atomic fileblobs), satisfying `go-overlay-services/pkg/core/engine.Storage` and `DeleteAppliedTransaction`
// with zero hand-rolled SQLite or forked schemas.
type OverlayStore struct {
	*oestore.Store
	Blobs BlobStore
}

// PrestageBlob writes the immutable `<txid>.beef` blob once BEFORE acquiring per-topic locks
// (honoring LightBSV's "blob written BEFORE index rows" invariant) and marks ctx so subsequent
// per-topic InsertOutputs calls skip redundant CreateTemp+Write+Chmod+Rename syscalls.
func (s *OverlayStore) PrestageBlob(ctx context.Context, txid chainhash.Hash, atomicBytes []byte) (context.Context, error) {
	if s == nil || s.Store == nil || s.Store.Blobs == nil || len(atomicBytes) == 0 {
		return ctx, nil
	}
	if err := s.PutRawBlob(ctx, txid, atomicBytes); err != nil {
		return ctx, err
	}
	return context.WithValue(ctx, prestagedBlobKey{}, txid), nil
}

// PutRawBlob writes or overwrites `<txid>.beef` bypassing the per-request prestage memo.
func (s *OverlayStore) PutRawBlob(ctx context.Context, txid chainhash.Hash, atomicBytes []byte) error {
	if s == nil || s.Store == nil || s.Store.Blobs == nil {
		return nil
	}
	if pb, ok := s.Store.Blobs.(*prestagedBlobs); ok {
		return pb.Blobs.Put(ctx, txid, atomicBytes)
	}
	return s.Store.Blobs.Put(ctx, txid, atomicBytes)
}

// WithAppliedMemo attaches a request-scoped applied-tx cache to ctx.
func (s *OverlayStore) WithAppliedMemo(ctx context.Context) context.Context {
	return oestore.WithAppliedMemo(ctx)
}

// RememberApplied caches an applied-tx lookup result on ctx.
func (s *OverlayStore) RememberApplied(ctx context.Context, txid chainhash.Hash, topic string, applied bool) {
	oestore.RememberApplied(ctx, txid, topic, applied)
}

// CheckpointTo writes an atomic snapshot of the index and optionally BEEF blobs into destDir.
func (s *OverlayStore) CheckpointTo(ctx context.Context, destDir string, includeBlobs bool) error {
	if s == nil || s.Store == nil {
		return nil
	}
	if err := s.Store.Index.Flush(); err != nil {
		return err
	}
	if err := s.Store.Index.Checkpoint(ctx, filepath.Join(destDir, "index")); err != nil {
		return err
	}
	if includeBlobs {
		if _, err := s.Store.Blobs.Snapshot(ctx, filepath.Join(destDir, "blobs")); err != nil {
			return err
		}
	}
	return nil
}

// TryGC runs an online garbage-collection pass if no maintenance pass is active.
func (s *OverlayStore) TryGC(ctx context.Context, dryRun, rowless bool) (any, bool, error) {
	if s == nil || s.Store == nil {
		return nil, false, nil
	}
	return s.Store.TryGC(ctx, oestore.GCOptions{DryRun: dryRun, Rowless: rowless})
}

// StatsJSON returns current index & blob storage statistics.
func (s *OverlayStore) StatsJSON(ctx context.Context, includeFiles bool) (any, error) {
	if s == nil || s.Store == nil {
		return map[string]any{}, nil
	}
	return s.Store.Stats(ctx, includeFiles)
}

// TombstoneTx removes all indexed topic outpoints for txid and unlinks `<txid>.beef` from disk
// while preserving the blobless `TxMeta` + `applied` markers so BRC-88 GASP never resurrects it.
func (s *OverlayStore) TombstoneTx(ctx context.Context, txid chainhash.Hash, topics []string) error {
	if s == nil || s.Store == nil {
		return nil
	}
	for _, topic := range topics {
		for vout := uint32(0); vout < 32; vout++ {
			op := &transaction.Outpoint{Txid: txid, Index: vout}
			_ = s.DeleteOutput(ctx, op, topic)
		}
	}
	_ = s.Store.Index.SetTxBlob(ctx, txid, false, 0)
	if s.Blobs != nil {
		_ = s.Blobs.Delete(ctx, txid)
	}
	return nil
}

var _ engine.Storage = (*OverlayStore)(nil)

func toOverlayStoreURL(scheme, absPath string) string {
	slash := filepath.ToSlash(absPath)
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
// LightBSV's OVERLAY_STORE_INDEX, OVERLAY_STORE_BLOBS, OVERLAY_STORE_WAL_SYNC_MS,
// OVERLAY_STORE_BLOB_FSYNC, and OVERLAY_STORE_CACHE_MB when set.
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

	if filePath, ok := strings.CutPrefix(idxURL, "sqlite://"); ok {
		nativeIdx := filepath.FromSlash(filePath)
		metaPath := filepath.Join(filepath.Dir(nativeIdx), "nektar-overlay-schema.json")
		if err := core.GuardAndSnapshotDirEpoch(metaPath, nativeIdx, "overlay/index.sqlite", latestOverlayStoreEpoch); err != nil {
			return nil, err
		}
	} else if dirPath, ok := strings.CutPrefix(idxURL, "pebble://"); ok {
		metaPath := filepath.Join(filepath.FromSlash(dirPath), "nektar-overlay-schema.json")
		if err := core.GuardAndSnapshotDirEpoch(metaPath, "", "overlay/pebble", latestOverlayStoreEpoch); err != nil {
			return nil, err
		}
	}

	st, err := oestore.Open(ctx, storeCfg)
	if err != nil {
		return nil, fmt.Errorf("hub overlay store: open overlay-engine store: %w", err)
	}
	pb := &prestagedBlobs{Blobs: st.Blobs}
	st.Blobs = pb
	return &OverlayStore{
		Store: st,
		Blobs: pb,
	}, nil
}
