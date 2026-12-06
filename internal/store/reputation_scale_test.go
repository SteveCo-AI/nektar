package store

import (
	"fmt"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestReputationScale_CoveringIndexReplaceAndPrune(t *testing.T) {
	db, err := Open(filepath.Join(t.TempDir(), "rep_scale.sqlite"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	defer db.Close()

	now := time.Now().Unix()
	bigToken := "nektarrep2." + strings.Repeat("A", 8192)
	selfPub := "02" + strings.Repeat("1", 64)

	const totalRows = 2500
	for i := range totalRows {
		issuer := fmt.Sprintf("02%064x", (i%50)+10)
		if i < 20 {
			issuer = selfPub
		}
		subj := fmt.Sprintf("03%064x", (i%100)+1)
		ts := now - int64(i*60)
		if i >= totalRows-50 {
			ts = now - 400*24*3600 // older than 365d retention window
		}
		if err := db.SaveReputationAttestation(ReputationAttestationRow{
			Net:             "testnet",
			AttestHash:      fmt.Sprintf("%064x", i+1),
			Seq:             1,
			Role:            "buyer_rates_seller",
			SubjectRole:     RepSubjectSeller,
			EvidenceKind:    1,
			IssuerPub:       issuer,
			SubjectPub:      subj,
			IssuerLineage:   issuer,
			SubjectLineage:  subj,
			OntologyID:      "global",
			DealID:          fmt.Sprintf("deal-%d", i),
			DealReceiptHash: fmt.Sprintf("%064x", i+100000),
			PaymentTxID:     fmt.Sprintf("%064x", i+200000),
			SettledSats:     500,
			Token:           bigToken,
			AccBP:           8500,
			ConsBP:          8500,
			DispBP:          9500,
			PredBP:          8500,
			CollabBP:        8500,
			ProvBP:          8500,
			CompositeBP:     8700,
			CreatedAt:       ts,
		}); err != nil {
			t.Fatalf("SaveReputationAttestation(%d): %v", i, err)
		}
	}

	start := time.Now()
	rows, err := db.ListReputationAttestationsForCompute("testnet", "global", RepSubjectSeller, selfPub, nil, 2000)
	elapsed := time.Since(start)
	if err != nil {
		t.Fatalf("ListReputationAttestationsForCompute: %v", err)
	}
	if len(rows) < 800 {
		t.Fatalf("expected >=800 compute rows (self + bounded global pool), got %d", len(rows))
	}
	for _, r := range rows {
		if r.Token != "" {
			t.Fatalf("expected compute query to skip 8 KiB token blob, got len=%d", len(r.Token))
		}
	}
	t.Logf("ListReputationAttestationsForCompute (%d rows across 20 MiB tokens): %v", len(rows), elapsed)

	// Verify ReplaceReputation6DForScope purges stale rows cleanly.
	stalePub := "03" + strings.Repeat("9", 64)
	freshPub := "03" + strings.Repeat("8", 64)
	if err := db.ReplaceReputation6DForScope("testnet", "global", RepSubjectSeller, []Reputation6DRow{
		{Net: "testnet", SubjectPub: stalePub, OntologyID: "global", SubjectRole: RepSubjectSeller, CompositeBP: 9000, UpdatedAt: now},
	}); err != nil {
		t.Fatalf("ReplaceReputation6DForScope initial: %v", err)
	}
	if err := db.ReplaceReputation6DForScope("testnet", "global", RepSubjectSeller, []Reputation6DRow{
		{Net: "testnet", SubjectPub: freshPub, OntologyID: "global", SubjectRole: RepSubjectSeller, CompositeBP: 8000, UpdatedAt: now},
	}); err != nil {
		t.Fatalf("ReplaceReputation6DForScope replace: %v", err)
	}
	listed, err := db.ListReputation6DForRole("testnet", "global", RepSubjectSeller, 100)
	if err != nil {
		t.Fatalf("ListReputation6DForRole: %v", err)
	}
	if len(listed) != 1 || listed[0].SubjectPub != freshPub {
		t.Fatalf("expected stale row purged leaving only %s, got %+v", freshPub, listed)
	}

	// Verify PruneReputationStorage removes expired rows beyond cutoff.
	deleted, err := db.PruneReputationStorage(now, 365*24*3600, 16)
	if err != nil {
		t.Fatalf("PruneReputationStorage: %v", err)
	}
	if deleted != 50 {
		t.Fatalf("expected 50 expired attestation rows pruned, got %d", deleted)
	}
}
