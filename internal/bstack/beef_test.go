package bstack

import (
	"crypto/sha256"
	"errors"
	"testing"

	"github.com/bsv-blockchain/go-sdk/script"
	"github.com/bsv-blockchain/go-sdk/transaction"
	"github.com/lightwebinc/bcommon/chirp"
	"github.com/lightwebinc/bcommon/guard"
)

func TestParseCarrierBEEFInputlessBounds(t *testing.T) {
	tx := transaction.NewTransaction()
	ls, err := script.NewFromHex("006a046e6b7431")
	if err != nil {
		t.Fatalf("script.NewFromHex: %v", err)
	}
	tx.AddOutput(&transaction.TransactionOutput{Satoshis: 0, LockingScript: ls})
	raw, err := tx.AtomicBEEF(false)
	if err != nil {
		t.Fatalf("AtomicBEEF: %v", err)
	}

	if _, _, err := ParseCarrierBEEF(raw, false); !errors.Is(err, guard.ErrBEEF) {
		t.Fatalf("expected guard.ErrBEEF when allowInputless=false, got %v", err)
	}
	_, parsed, err := ParseCarrierBEEF(raw, true)
	if err != nil || parsed == nil || len(parsed.Inputs) != 0 {
		t.Fatalf("expected 0-input carrier parse when allowInputless=true, got parsed=%v err=%v", parsed, err)
	}
	trailing := append(append([]byte(nil), raw...), 0x00)
	if _, _, err := ParseCarrierBEEF(trailing, true); err == nil {
		t.Fatal("expected trailing bytes on 0-input BEEF to be rejected")
	}
}

type failingDeleteStore struct {
	ObjectStore
	failErr error
}

func (f failingDeleteStore) DeleteObject(_ [32]byte) error {
	return f.failErr
}

func TestDeleteChirpPropagatesDeleteErrors(t *testing.T) {
	obj := NewMemoryObjectStore()
	u, root, _, err := StoreChirpWithHashes(obj, []byte("shred me"))
	if err != nil {
		t.Fatalf("StoreChirpWithHashes: %v", err)
	}
	wantErr := errors.New("disk read-only")
	hashes, err := DeleteChirp(failingDeleteStore{ObjectStore: obj, failErr: wantErr}, u)
	if !errors.Is(err, wantErr) {
		t.Fatalf("DeleteChirp err = %v, want %v", err, wantErr)
	}
	if len(hashes) == 0 || hashes[len(hashes)-1] != root && sha256.Sum256([]byte("shred me")) != root {
		// Ensure hashes were still collected.
		if len(hashes) == 0 {
			t.Fatal("expected collected hashes even when DeleteObject failed")
		}
	}
	_ = chirp.ErrMissing
}
