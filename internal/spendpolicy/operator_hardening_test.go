package spendpolicy

import (
	"errors"
	"path/filepath"
	"strings"
	"testing"

	"github.com/kryptokrates/nektar/internal/store"
)

func TestVerifyOperatorPolicyRejectsEmptyHashAndTamperedRowHaltsSpend(t *testing.T) {
	db, err := store.Open(filepath.Join(t.TempDir(), "op-policy.sqlite"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	defer db.Close()

	pol := DefaultPolicy()
	pol.AttachDB(db)

	validRec, err := ApprovePolicyPreset(db, pol, "buyer", []string{"ops"}, "test-operator")
	if err != nil {
		t.Fatalf("ApprovePolicyPreset: %v", err)
	}

	// Regression [F-7.1a]: empty PolicyHash MUST fail VerifyOperatorPolicy unconditionally.
	emptyHashRec := validRec
	emptyHashRec.PolicyID = "pol-empty-hash"
	emptyHashRec.PolicyHash = ""
	if err := VerifyOperatorPolicy(emptyHashRec, ""); err == nil {
		t.Fatal("expected VerifyOperatorPolicy to fail closed on empty PolicyHash")
	}

	// Regression [F-7.1b]: inserting a tampered active row alongside a valid row MUST halt spending!
	if err := db.SaveOperatorPolicy(emptyHashRec); err != nil {
		t.Fatalf("SaveOperatorPolicy tampered: %v", err)
	}
	if err := pol.Refresh(); err != nil {
		t.Fatalf("Refresh: %v", err)
	}
	if err := pol.CanSpendForDomains("02aaaa", []string{"ops"}, 10); err == nil {
		t.Fatal("expected tampered active policy row in SQLite to halt spending fail-closed")
	}
}

func TestCanSpendForDomainsBlocksUppercaseSellerAndEmptyDomains(t *testing.T) {
	pol := DefaultPolicy()
	pol.MaxSatsPerDeal = 100
	pol.MaxSatsPerDay = 500
	pol.AllowedDomains = map[string]bool{"ops": true}
	pol.BlockedSellers["02deadbeef"] = true

	// Regression [F-7.3a]: uppercase seller hex must still match BlockedSellers.
	if err := pol.CanSpendForDomains(strings.ToUpper("02deadbeef"), []string{"ops"}, 10); !errors.Is(err, ErrSellerBlocked) {
		t.Fatalf("expected uppercase blocked seller to return ErrSellerBlocked, got %v", err)
	}

	// Regression [F-7.3b]: untagged offer (empty domains) must NOT bypass a non-empty AllowedDomains whitelist.
	if err := pol.CanSpendForDomains("02good", nil, 10); !errors.Is(err, ErrDomainNotAllowed) {
		t.Fatalf("expected nil domains under AllowedDomains={'ops'} to return ErrDomainNotAllowed, got %v", err)
	}
	if err := pol.CanSpendForDomains("02good", []string{}, 10); !errors.Is(err, ErrDomainNotAllowed) {
		t.Fatalf("expected empty domains under AllowedDomains={'ops'} to return ErrDomainNotAllowed, got %v", err)
	}
}
