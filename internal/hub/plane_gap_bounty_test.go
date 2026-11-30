package hub

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	ec "github.com/bsv-blockchain/go-sdk/primitives/ec"
	"github.com/bsv-blockchain/go-sdk/script"
	"github.com/bsv-blockchain/go-sdk/transaction"

	"github.com/kryptokrates/nektar/internal/bstack"
	"github.com/kryptokrates/nektar/internal/chain"
)

// TestHubRiskDBErrorsFailClosed verifies RCA-RT-3:
// DB errors in IsPayerFlagged / UnminedFastExposure refuse 0-conf fast acceptance (503),
// and non-constraint DB errors in ClaimFeePaymentAtomic map to 503 instead of 409 conflict/replay.
func TestHubRiskDBErrorsFailClosed(t *testing.T) {
	ctx := context.Background()
	shared := chain.NewSharedMemoryChain()
	hubPort, err := chain.Open(ctx, chain.Config{Network: "memory", DataDir: t.TempDir(), SharedMemoryChain: shared})
	if err != nil {
		t.Fatal(err)
	}
	defer hubPort.Close()
	payerPort, err := chain.Open(ctx, chain.Config{Network: "memory", DataDir: t.TempDir(), SharedMemoryChain: shared})
	if err != nil {
		t.Fatal(err)
	}
	defer payerPort.Close()

	node, err := NewNode(Config{
		Network:      "memory",
		Fees:         FeeSchedule{Role: RoleLeaf, EgressSatsPer100Events: 10},
		FeeCollector: NewPortFeeCollector(hubPort),
	})
	if err != nil {
		t.Fatal(err)
	}
	defer node.Close()

	// Build a valid BRC-29 payment header for egress:topup.
	prefix := node.IssuePrefix(ActionEgressTopup, 20, time.Now())
	suffix := "dGVzdHN1ZmZpeA=="
	wantScript, err := node.feeCollector.DeriveBRC29Script(ctx, payerPort.IdentityPubHex(), prefix, suffix)
	if err != nil {
		t.Fatal(err)
	}
	tx := transaction.NewTransaction()
	tx.AddOutput(&transaction.TransactionOutput{Satoshis: 20, LockingScript: wantScript})
	// Add a dummy input so guard.ParseBEEF accepts it as a funded tx structure.
	_ = tx
	// Use ClaimFeePaymentAtomic directly on a broken table to verify non-constraint errors don't map to ErrFeePaymentConflict/Replayed.
	if _, err := node.store.sql.Exec(`DROP TABLE hub_fee_claim_inputs`); err != nil {
		t.Fatal(err)
	}
	claimErr := node.store.ClaimFeePaymentAtomic("deadbeef01", []string{"in0:0"}, ActionEgressTopup, payerPort.IdentityPubHex(), 20, "claimed")
	if claimErr == nil {
		t.Fatal("expected ClaimFeePaymentAtomic to fail when hub_fee_claim_inputs is missing")
	}
	out := mapClaimErr(claimErr, "deadbeef01")
	if out.HTTPStatus != http.StatusServiceUnavailable || out.Code != "ERR_HUB_STORE_UNAVAILABLE" {
		t.Fatalf("non-constraint SQLite error MUST map to 503 ERR_HUB_STORE_UNAVAILABLE, got %+v (err=%v)", out, claimErr)
	}

	// Verify IsPayerFlagged DB error refuses 0-conf fast acceptance (503) instead of failing open!
	if _, err := node.store.sql.Exec(`DROP TABLE hub_flagged_payers`); err != nil {
		t.Fatal(err)
	}
	_, _, fErr := node.store.IsPayerFlagged(payerPort.IdentityPubHex())
	if fErr == nil {
		t.Fatal("expected IsPayerFlagged error when hub_flagged_payers table is dropped")
	}
	// Construct a valid AtomicBEEF payment paying wantScript using payerPort.
	builtTx, builtBEEF, _, _, err := payerPort.BuildFundedTxWithBasket(ctx, []*transaction.TransactionOutput{{
		Satoshis:      20,
		LockingScript: wantScript,
	}}, "test hub fee", nil, nil)
	if err != nil {
		t.Fatalf("BuildFundedTxWithBasket: %v", err)
	}
	if len(builtBEEF) == 0 {
		builtBEEF, err = chain.SafeAtomicBEEF(builtTx)
		if err != nil {
			t.Fatalf("SafeAtomicBEEF: %v", err)
		}
	}
	payJSON, _ := json.Marshal(BRC105PaymentHeader{
		TxID:              builtTx.TxID().String(),
		BEEFHex:           hex.EncodeToString(builtBEEF),
		OutputIndex:       0,
		DerivationPrefix:  prefix,
		DerivationSuffix:  suffix,
		SenderIdentityKey: payerPort.IdentityPubHex(),
	})
	verOut := node.verifyAndCollectFee(ctx, ActionEgressTopup, ActionEgressTopup, 20, string(payJSON))
	if verOut.HTTPStatus != http.StatusServiceUnavailable || verOut.Code != "ERR_HUB_STORE_UNAVAILABLE" {
		t.Fatalf("expected 503 ERR_HUB_STORE_UNAVAILABLE when IsPayerFlagged fails, got %+v", verOut)
	}
}

// TestSubmitEnforcesStrictTopicBounds verifies RFC-004 / BRC-148/149 submission bounds:
// POST /submit with 0 topics or >15 topics MUST be rejected with HTTP 400.
func TestSubmitEnforcesStrictTopicBounds(t *testing.T) {
	leaf, err := NewNode(Config{Network: "memory"})
	if err != nil {
		t.Fatal(err)
	}
	defer leaf.Close()

	key, _ := ec.NewPrivateKey()
	w := bstack.WantAd{
		WantID:   "bounds-1",
		Pub:      hex.EncodeToString(key.PubKey().Compressed()),
		Net:      "memory",
		Domains:  []string{"ops"},
		Query:    "topic cap check",
		MaxSats:  10,
		Revision: 1,
		Exp:      time.Now().Add(time.Hour).UnixMilli(),
	}
	sig, err := bstack.SignArtifact(key, w)
	if err != nil {
		t.Fatal(err)
	}
	pWant, err := bstack.NewWantPayload(bstack.SignedWant{Want: w, Sig: sig})
	if err != nil {
		t.Fatal(err)
	}
	cborBytes, err := bstack.EncodePayload(pWant)
	if err != nil {
		t.Fatal(err)
	}
	var opRet script.Script
	_ = opRet.AppendOpcodes(script.OpFALSE, script.OpRETURN)
	_ = opRet.AppendPushData(cborBytes)
	tx := transaction.NewTransaction()
	tx.AddOutput(&transaction.TransactionOutput{Satoshis: 0, LockingScript: &opRet})
	beef, err := tx.AtomicBEEF(false)
	if err != nil {
		t.Fatal(err)
	}

	// 0 topics -> HTTP 400.
	req0 := httptest.NewRequest(http.MethodPost, "/submit", bytes.NewReader(beef))
	rec0 := httptest.NewRecorder()
	leaf.Handler().ServeHTTP(rec0, req0)
	if rec0.Code != http.StatusBadRequest {
		t.Fatalf("expected HTTP 400 for 0 X-Topics, got %d: %s", rec0.Code, rec0.Body.String())
	}

	// 16 topics -> HTTP 400 (exceeds objfmt.BEEFMaxTopics=15).
	sixteen := make([]string, 16)
	for i := range sixteen {
		sixteen[i] = bstack.DomainTopic("memory", "ops"+string(rune('a'+i)))
	}
	hdr16, _ := json.Marshal(sixteen)
	req16 := httptest.NewRequest(http.MethodPost, "/submit", bytes.NewReader(beef))
	req16.Header.Set("X-Topics", string(hdr16))
	rec16 := httptest.NewRecorder()
	leaf.Handler().ServeHTTP(rec16, req16)
	if rec16.Code != http.StatusBadRequest {
		t.Fatalf("expected HTTP 400 for 16 X-Topics, got %d: %s", rec16.Code, rec16.Body.String())
	}
}

// TestBountyBroadcastStateFailureSurfacesError verifies H2:
// If MarkBountyClaimBroadcast / FinalizeBountyClaim fails after payout, handleBountiesSubmit
// MUST NOT swallow the error and return 200 status="broadcast"/"paid".
func TestBountyBroadcastStateFailureSurfacesError(t *testing.T) {
	node, err := NewNode(Config{Network: "memory"})
	if err != nil {
		t.Fatal(err)
	}
	defer node.Close()

	if err := node.Store().UpsertBounty(Bounty{
		ID:         "b-h2",
		Domain:     "ops",
		Question:   "H2 test",
		RewardSats: 100,
		MaxFills:   5,
		Active:     true,
	}); err != nil {
		t.Fatal(err)
	}

	// Bounty handler simulates payout success AND injects a DB failure before FinalizeBountyClaim runs.
	node.SetBountyHandler(func(_ context.Context, b Bounty, sub BountySubmission) (*BountyPayoutResult, error) {
		// Install a trigger that rejects UPDATE on hub_bounty_claims to simulate a post-broadcast DB write error.
		_, _ = node.store.sql.Exec(`CREATE TRIGGER fail_bounty_update BEFORE UPDATE ON hub_bounty_claims BEGIN SELECT RAISE(ABORT, 'disk io error'); END`)
		return &BountyPayoutResult{
			Accepted:   true,
			BountyID:   b.ID,
			RewardSats: b.RewardSats,
			TxID:       "tx-h2-payout-001",
		}, nil
	})

	ts := httptest.NewServer(node.Handler())
	defer ts.Close()

	sellerKey, _ := ec.NewPrivateKey()
	sellerPub := hex.EncodeToString(sellerKey.PubKey().Compressed())
	hdp := strings.Repeat("ab", 32)
	sub := BountySubmission{
		BountyID:      "b-h2",
		SellerPub:     sellerPub,
		SellerAddress: "1A1zP1eP5QGefi2DMPTfTL5SLmv7DivfNa",
		HDP:           hdp,
		Text:          "verified fact for H2 test",
		TS:            time.Now().Unix(),
	}
	sub.Sig, err = bstack.SignArtifact(sellerKey, sub.Signable(hdp))
	if err != nil {
		t.Fatal(err)
	}
	raw, _ := json.Marshal(sub)
	resp, err := http.Post(ts.URL+"/bounties/submit", "application/json", bytes.NewReader(raw))
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusInternalServerError {
		t.Fatalf("H2 REGRESSION: expected HTTP 500 when FinalizeBountyClaim fails, got %d", resp.StatusCode)
	}
}

// TestHubStoreMigrationIdempotentAndFailClosed verifies RCA-RT-7:
// Hub SQLite migrations check PRAGMA table_info cleanly, upgrade legacy tables idempotently,
// and fail closed when schema migration cannot execute.
func TestHubStoreMigrationIdempotentAndFailClosed(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "legacy-hub.sqlite")
	rawDB, err := sql.Open("sqlite", dbPath)
	if err != nil {
		t.Fatal(err)
	}
	// Seed a legacy pre-migration hub_events schema lacking newer columns.
	if _, err := rawDB.Exec(`
		CREATE TABLE hub_events (
			seq INTEGER PRIMARY KEY AUTOINCREMENT,
			outpoint TEXT NOT NULL UNIQUE,
			topic TEXT NOT NULL,
			txid TEXT NOT NULL,
			vout INTEGER NOT NULL,
			kind TEXT NOT NULL,
			pub TEXT NOT NULL DEFAULT '',
			domains_json TEXT NOT NULL DEFAULT '[]',
			payload_json BLOB NOT NULL,
			beef BLOB,
			exp INTEGER NOT NULL DEFAULT 0,
			admitted_at INTEGER NOT NULL
		);
	`); err != nil {
		t.Fatal(err)
	}
	_ = rawDB.Close()

	// Opening via OpenStore MUST migrate missing columns cleanly and reopen idempotently.
	st, err := OpenStore(dbPath)
	if err != nil {
		t.Fatalf("OpenStore legacy migrate failed: %v", err)
	}
	_ = st.Close()
	st2, err := OpenStore(dbPath)
	if err != nil {
		t.Fatalf("OpenStore second open failed: %v", err)
	}
	// Verify migrated columns exist.
	if _, err := st2.sql.Exec(`SELECT spent, block_height FROM hub_events LIMIT 1`); err != nil {
		t.Fatalf("migrated hub_events columns missing: %v", err)
	}
	_ = st2.Close()

	// Fail-closed check: corrupt a table name into a VIEW so ALTER TABLE fails -> OpenStore MUST return an error!
	badPath := filepath.Join(t.TempDir(), "bad-hub.sqlite")
	badDB, err := sql.Open("sqlite", badPath)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := badDB.Exec(`CREATE VIEW hub_events AS SELECT 1 AS seq`); err != nil {
		t.Fatal(err)
	}
	_ = badDB.Close()
	if badSt, err := OpenStore(badPath); err == nil {
		_ = badSt.Close()
		t.Fatal("RCA-RT-7 REGRESSION: OpenStore silently ignored failed migration on invalid hub_events view")
	}
}
