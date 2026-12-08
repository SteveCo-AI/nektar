package bstack

import (
	"strings"
	"testing"

	"github.com/lightwebinc/bcommon/cbor"
)

func TestDecodePackRefBlindTradeExtensionsAndCaps(t *testing.T) {
	longDesc := strings.Repeat("a", 340)
	raw := cbor.Map{
		{Key: uint64(1), Val: "postgres-wal"},
		{Key: uint64(3), Val: "chirp://aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"},
		{Key: uint64(8), Val: "A"},
		{Key: uint64(12), Val: uint64(120)},
		{Key: uint64(14), Val: uint64(10)},
		{Key: uint64(111), Val: longDesc},
		{Key: uint64(113), Val: "Covers busy_timeout, WAL pooling, and recovery checkpoints."},
		{Key: uint64(115), Val: uint64(25000)},
		{Key: uint64(117), Val: "future-odd-ext"},
	}
	pk, err := decodePackRefCBOR(raw)
	if err != nil {
		t.Fatalf("decodePackRefCBOR: %v", err)
	}
	if len(pk.Description) != 280 {
		t.Fatalf("expected Description capped at 280 bytes, got %d", len(pk.Description))
	}
	if pk.PreviewSample != "Covers busy_timeout, WAL pooling, and recovery checkpoints." {
		t.Fatalf("unexpected PreviewSample: %q", pk.PreviewSample)
	}
	if pk.BondSats != 25000 {
		t.Fatalf("expected BondSats=25000, got %d", pk.BondSats)
	}
	if len(pk.Extra) != 1 {
		t.Fatalf("expected unknown future odd key 117 preserved in Extra, got %d", len(pk.Extra))
	}
}
