package discovery

import (
	"fmt"
	"testing"
)

// TestDEV12_RendezvousHashingMinimalChurn verifies DEV-12:
// Adding one replica to an N-host ring moves roughly 1/(N+1) keys (~10-25% for N=5 -> 6)
// instead of ~83% under modulo hashing, and produces a deterministic full failover ordering.
func TestDEV12_RendezvousHashingMinimalChurn(t *testing.T) {
	ring5 := []string{
		"https://hub1.nektar.run",
		"https://hub2.nektar.run",
		"https://hub3.nektar.run",
		"https://hub4.nektar.run",
		"https://hub5.nektar.run",
	}
	ring6 := append(append([]string(nil), ring5...), "https://hub6.nektar.run")

	const total = 1200
	moved := 0
	for i := range total {
		key := fmt.Sprintf("tm_nektar_main_dom_topic_%04d", i)
		p5 := OrderHostsRendezvous(ring5, key)
		p6 := OrderHostsRendezvous(ring6, key)
		if len(p5) != 5 || len(p6) != 6 {
			t.Fatalf("unexpected ring lengths: %d %d", len(p5), len(p6))
		}
		// Determinism check against permuted input slice order.
		rev := []string{ring5[4], ring5[3], ring5[2], ring5[1], ring5[0]}
		p5Rev := OrderHostsRendezvous(rev, key)
		if p5[0] != p5Rev[0] {
			t.Fatalf("HRW primary depends on slice order: %s vs %s", p5[0], p5Rev[0])
		}
		if p5[0] != p6[0] {
			moved++
			if p6[0] != "https://hub6.nektar.run" {
				t.Fatalf("HRW moved key %s to existing host %s instead of newly added host", key, p6[0])
			}
		}
	}
	// Ideal churn is 1/6 = 200 out of 1200 (~16.7%); fail if outside [10%, 25%].
	if moved < 120 || moved > 300 {
		t.Fatalf("unexpected HRW churn: moved %d/%d keys (expected ~200)", moved, total)
	}
}
