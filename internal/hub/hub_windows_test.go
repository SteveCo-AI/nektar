//go:build windows

package hub

import (
	"bytes"
	"errors"
	"testing"

	"github.com/lightwebinc/teranode-bridge/registry"

	"github.com/kryptokrates/nektar/internal/fabric"
)

func TestWindowsBoundaryAndBRC149Guard(t *testing.T) {
	if _, err := NewNode(Config{Network: "memory"}); !errors.Is(err, ErrHubRequiresUnix) {
		t.Fatalf("expected ErrHubRequiresUnix on Windows, got %v", err)
	}

	raw := []byte{0x01, 0x00, 0xBE, 0xEF, 0x42, 0x99}
	drec, ids, err := fabric.EncodeDeliveryRecord([]string{"tm_nektar_test_a"}, raw)
	if err != nil {
		t.Fatalf("EncodeDeliveryRecord: %v", err)
	}
	gotTID, gotNames, gotBEEF, err := fabric.DecodeDeliveryRecord(bytes.NewReader(drec), 1<<20)
	if err != nil {
		t.Fatalf("DecodeDeliveryRecord: %v", err)
	}
	if [32]byte(gotTID) != TopicIDOf("tm_nektar_test_a") || len(ids) != 1 || len(gotNames) != 1 || gotNames[0] != "tm_nektar_test_a" || !bytes.Equal(gotBEEF, raw) {
		t.Fatalf("BRC-149 delivery record roundtrip mismatch: names=%v beef=%x", gotNames, gotBEEF)
	}

	lg := newBridgeGuard()
	if !lg.MarkIfUnseen(raw, "tm_nektar_test_a", registry.Submitted) {
		t.Fatal("first sight must be unseen")
	}
	if lg.MarkIfUnseen(raw, "tm_nektar_test_a", registry.Delivered) {
		t.Fatal("byte-identical echo must be suppressed")
	}
}
