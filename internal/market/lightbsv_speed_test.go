package market

import (
	"testing"
	"time"
)

func TestBrokerRecentSellActivityWindow(t *testing.T) {
	b := &Broker{}
	now := time.Now()
	if b.isRecentSellActivity(now) {
		t.Fatal("fresh broker should not report recent sell activity")
	}

	b.TouchSellActivity()
	if !b.isRecentSellActivity(time.Now()) {
		t.Fatal("expected recent sell activity immediately after TouchSellActivity")
	}
	if age, ok := b.sellActivityAge(time.Now()); !ok || age >= activeSellHotWindow {
		t.Fatalf("expected immediate sell activity age < %v, got ok=%v age=%v", activeSellHotWindow, ok, age)
	}
	if b.isRecentSellActivity(time.Now().Add(activeSellBurstWindow + time.Second)) {
		t.Fatal("expected recent sell activity to expire after burst window")
	}
}

func TestComputeFingerAnnounceFingerprintDeterministic(t *testing.T) {
	fpA := computeFingerAnnounceFingerprint(
		[]string{"https://overlay.nektar.run", "https://hub2.example"},
		map[string]string{"handle": "alice@nektar.run", "messagebox": "default", "sellDomains": "tech"},
	)
	fpB := computeFingerAnnounceFingerprint(
		[]string{"https://hub2.example", "https://overlay.nektar.run"},
		map[string]string{"sellDomains": "tech", "messagebox": "default", "handle": "alice@nektar.run"},
	)
	if fpA == "" || fpA != fpB {
		t.Fatalf("expected identical fingerprint regardless of slice/map order, got %q vs %q", fpA, fpB)
	}
	fpC := computeFingerAnnounceFingerprint(
		[]string{"https://overlay.nektar.run", "https://hub2.example"},
		map[string]string{"handle": "alice@nektar.run", "messagebox": "default", "sellDomains": "tech,finance"},
	)
	if fpA == fpC {
		t.Fatal("expected different fingerprint when sellDomains changes")
	}
}
