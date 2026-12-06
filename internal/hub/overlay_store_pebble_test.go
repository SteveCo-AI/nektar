//go:build !windows

package hub

import (
	"context"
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
