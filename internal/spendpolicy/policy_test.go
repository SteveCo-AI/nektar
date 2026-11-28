package spendpolicy

import (
	"errors"
	"path/filepath"
	"testing"

	"github.com/kryptokrates/nektar/internal/store"
)

func TestPolicySentinelErrors(t *testing.T) {
	var nilPol *Policy
	if err := nilPol.CanSpend("02abc", 10); !errors.Is(err, ErrNilPolicy) {
		t.Fatalf("nil policy CanSpend = %v, want ErrNilPolicy", err)
	}
	if err := nilPol.Refresh(); !errors.Is(err, ErrNilPolicy) {
		t.Fatalf("nil policy Refresh = %v, want ErrNilPolicy", err)
	}
	if err := nilPol.SetKillSwitchChecked(true); !errors.Is(err, ErrNilPolicy) {
		t.Fatalf("nil policy SetKillSwitchChecked = %v, want ErrNilPolicy", err)
	}

	p := DefaultPolicy()
	p.MaxSatsPerDeal = 100
	p.MaxSatsPerDay = 250
	p.DailySpentSats = 200
	p.AllowedDomains = map[string]bool{"ops": true}
	p.BlockedSellers["02blocked"] = true

	if err := p.CanSpend("02blocked", 10); !errors.Is(err, ErrSellerBlocked) {
		t.Fatalf("blocked seller CanSpend = %v, want ErrSellerBlocked", err)
	}
	if err := p.CanSpendForDomains("02ok", []string{"finance"}, 10); !errors.Is(err, ErrDomainNotAllowed) {
		t.Fatalf("disallowed domain CanSpendForDomains = %v, want ErrDomainNotAllowed", err)
	}
	if err := p.CanSpend("02ok", 101); !errors.Is(err, ErrExceedsMaxPerDeal) {
		t.Fatalf("over max per deal CanSpend = %v, want ErrExceedsMaxPerDeal", err)
	}
	if err := p.CanSpend("02ok", 60); !errors.Is(err, ErrExceedsDailyCap) {
		t.Fatalf("over daily cap CanSpend = %v, want ErrExceedsDailyCap", err)
	}
	if err := p.CanSpendForDomains("02ok", []string{"ops"}, 40); err != nil {
		t.Fatalf("valid CanSpendForDomains = %v, want nil", err)
	}

	p.SetKillSwitch(true)
	if err := p.CanSpend("02ok", 10); !errors.Is(err, ErrKillSwitchEngaged) {
		t.Fatalf("kill switch CanSpend = %v, want ErrKillSwitchEngaged", err)
	}
	if err := p.CanPayHubFee("submit:want", 1); !errors.Is(err, ErrKillSwitchEngaged) {
		t.Fatalf("kill switch CanPayHubFee = %v, want ErrKillSwitchEngaged", err)
	}
}

func TestSnapshotFailsClosedOnClosedDB(t *testing.T) {
	db, err := store.Open(filepath.Join(t.TempDir(), "policy.sqlite"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	p := DefaultPolicy()
	p.AttachDB(db)
	if err := db.Close(); err != nil {
		t.Fatalf("db.Close: %v", err)
	}
	kill, maxDeal, maxDay, _, _, buyerOK, sellerOK := p.Snapshot()
	if !kill || maxDeal != 0 || maxDay != 0 || buyerOK || sellerOK {
		t.Fatalf("expected Snapshot to fail closed on closed DB, got kill=%v maxDeal=%d maxDay=%d buyerOK=%v sellerOK=%v",
			kill, maxDeal, maxDay, buyerOK, sellerOK)
	}
}
