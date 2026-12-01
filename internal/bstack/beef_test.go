package bstack

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"testing"
	"time"

	ec "github.com/bsv-blockchain/go-sdk/primitives/ec"
	"github.com/bsv-blockchain/go-sdk/script"
	"github.com/bsv-blockchain/go-sdk/transaction"
	"github.com/lightwebinc/bcommon/chirp"
	"github.com/lightwebinc/bcommon/guard"
)

func TestParseCarrierBEEFRefusesInputlessAndAcceptsPushDropCarrier(t *testing.T) {
	tx := transaction.NewTransaction()
	ls, err := script.NewFromHex("006a046e6b7701")
	if err != nil {
		t.Fatalf("script.NewFromHex: %v", err)
	}
	tx.AddOutput(&transaction.TransactionOutput{Satoshis: 0, LockingScript: ls})
	raw, err := tx.AtomicBEEF(false)
	if err != nil {
		t.Fatalf("AtomicBEEF: %v", err)
	}

	// Inputless 0-input OP_RETURN transactions MUST always be refused (bcommon/docs/registry.md).
	if _, _, err := ParseCarrierBEEF(raw); !errors.Is(err, guard.ErrBEEF) {
		t.Fatalf("expected guard.ErrBEEF on 0-input tx, got %v", err)
	}

	// Funded PushDrop carrier ([1, "nektar"], key "record", tag "nk\x02") parses cleanly.
	priv, _ := ec.NewPrivateKey()
	pubHex := hex.EncodeToString(priv.PubKey().Compressed())
	want := WantAd{
		WantID:   "w-beef-1",
		Pub:      pubHex,
		Net:      "testnet",
		Domains:  []string{"ops"},
		Query:    "real pushdrop carrier",
		MaxSats:  100,
		Revision: 1,
		Exp:      time.Now().Add(time.Hour).UnixMilli(),
	}
	sig, _ := SignArtifact(priv, want)
	p, _ := NewWantPayload(SignedWant{Want: want, Sig: sig})
	_, carrierBEEF, err := BuildMarketCarrierTx(context.Background(), priv, p, nil, 0)
	if err != nil {
		t.Fatalf("BuildMarketCarrierTx: %v", err)
	}
	if _, parsed, err := ParseCarrierBEEF(carrierBEEF); err != nil || parsed == nil || len(parsed.Inputs) != 1 {
		t.Fatalf("expected valid 1-input PushDrop carrier parse, got parsed=%v err=%v", parsed, err)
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
		if len(hashes) == 0 {
			t.Fatal("expected collected hashes even when DeleteObject failed")
		}
	}
	_ = chirp.ErrMissing
}
