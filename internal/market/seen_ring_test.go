package market

import (
	"fmt"
	"testing"
)

func TestSeenRingFIFOEvictionAndDedup(t *testing.T) {
	r := newSeenRing(16)
	for i := range 16 {
		k := fmt.Sprintf("k-%d", i)
		if !r.MarkOnce(k) {
			t.Fatalf("expected first MarkOnce(%s) to succeed", k)
		}
		if r.MarkOnce(k) {
			t.Fatalf("expected duplicate MarkOnce(%s) to return false", k)
		}
		if !r.Has(k) {
			t.Fatalf("expected Has(%s) true", k)
		}
	}
	// Inserting a 17th key evicts k-0 in O(1) FIFO order.
	if !r.MarkOnce("k-16") {
		t.Fatal("expected k-16 to insert")
	}
	if r.Has("k-0") {
		t.Fatal("expected k-0 to be evicted FIFO")
	}
	if !r.Has("k-1") || !r.Has("k-16") {
		t.Fatal("expected k-1 and k-16 to remain present")
	}
}
