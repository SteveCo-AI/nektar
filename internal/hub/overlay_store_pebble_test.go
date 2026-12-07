//go:build !windows

package hub

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/bsv-blockchain/go-sdk/chainhash"
)

func TestOpenOverlayStoreWithEnv_PebbleV2(t *testing.T) {
	dir := t.TempDir()
	pebbleDir := filepath.Join(dir, "overlay", "pebble")
	blobsDir := filepath.Join(dir, "overlay", "blobs")
	env := map[string]string{
		"OVERLAY_STORE_INDEX":    "pebble://" + filepath.ToSlash(pebbleDir),
		"OVERLAY_STORE_CACHE_MB": "16",
	}
	st, err := OpenOverlayStoreWithEnv(context.Background(), filepath.Join(dir, "overlay", "index.sqlite"), blobsDir, func(k string) string {
		return env[k]
	})
	if err != nil {
		t.Fatalf("OpenOverlayStoreWithEnv(pebble): %v", err)
	}
	defer st.Close()

	var txid chainhash.Hash
	txid[0] = 0xab
	if err := st.PutRawBlob(context.Background(), txid, []byte{0x01, 0x02, 0x03}); err != nil {
		t.Fatalf("PutRawBlob: %v", err)
	}
	if err := st.TombstoneTx(context.Background(), txid, []string{"tm_nektar_reg_a"}); err != nil {
		t.Fatalf("TombstoneTx: %v", err)
	}
	if err := st.CheckpointTo(context.Background(), filepath.Join(dir, "ckpt"), false); err != nil {
		t.Fatalf("CheckpointTo: %v", err)
	}
}

func TestOpenOverlayStoreWithEnv_DefaultsToPebbleAndPreservesLegacySQLite(t *testing.T) {
	freshDir := t.TempDir()
	st, err := OpenOverlayStoreWithEnv(context.Background(), filepath.Join(freshDir, "overlay", "index.sqlite"), filepath.Join(freshDir, "overlay", "blobs"), nil)
	if err != nil {
		t.Fatalf("OpenOverlayStoreWithEnv(fresh default): %v", err)
	}
	_ = st.Close()
	if _, sErr := os.Stat(filepath.Join(freshDir, "overlay", "pebble", "CURRENT")); sErr != nil {
		t.Fatalf("expected fresh Unix overlay store to default to pebble://, missing CURRENT: %v", sErr)
	}

	legacyDir := t.TempDir()
	sqliteIdx := filepath.Join(legacyDir, "overlay", "index.sqlite")
	stSQL, err := OpenOverlayStoreWithEnv(context.Background(), sqliteIdx, filepath.Join(legacyDir, "overlay", "blobs"), func(k string) string {
		if k == "OVERLAY_STORE_INDEX" {
			return "sqlite://" + filepath.ToSlash(sqliteIdx)
		}
		return ""
	})
	if err != nil {
		t.Fatalf("OpenOverlayStoreWithEnv(seed sqlite): %v", err)
	}
	_ = stSQL.Close()

	stReopen, err := OpenOverlayStoreWithEnv(context.Background(), sqliteIdx, filepath.Join(legacyDir, "overlay", "blobs"), nil)
	if err != nil {
		t.Fatalf("OpenOverlayStoreWithEnv(reopen legacy sqlite): %v", err)
	}
	_ = stReopen.Close()
	if _, pErr := os.Stat(filepath.Join(legacyDir, "overlay", "pebble")); !os.IsNotExist(pErr) {
		t.Fatalf("expected existing sqlite directory to stay on sqlite:// without creating pebble dir, err=%v", pErr)
	}
}
