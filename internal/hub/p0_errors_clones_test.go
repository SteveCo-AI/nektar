package hub

import (
	"bytes"
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/bsv-blockchain/go-sdk/chainhash"
	ec "github.com/bsv-blockchain/go-sdk/primitives/ec"
	"github.com/bsv-blockchain/go-sdk/script"
	"github.com/bsv-blockchain/go-sdk/transaction"
	"github.com/lightwebinc/bcommon/guard"

	"github.com/kryptokrates/nektar/internal/bstack"
	"github.com/kryptokrates/nektar/internal/chain"
	nwallet "github.com/kryptokrates/nektar/internal/wallet"
)

func TestHubSubmitHTTPStatusClassification(t *testing.T) {
	cases := []struct {
		name string
		err  error
		want int
	}{
		{
			name: "wrapped ErrRateLimited maps to 429",
			err:  fmt.Errorf("%w for pubkey", ErrRateLimited),
			want: http.StatusTooManyRequests,
		},
		{
			name: "wrapped ErrHubTransient maps to 503",
			err:  fmt.Errorf("%w: tracker timeout", ErrHubTransient),
			want: http.StatusServiceUnavailable,
		},
		{
			name: "wrapped chain.ErrTrackerUnavailable maps to 503",
			err:  fmt.Errorf("spv check: %w", chain.ErrTrackerUnavailable),
			want: http.StatusServiceUnavailable,
		},
		{
			name: "ErrHubRefused maps to 400",
			err:  fmt.Errorf("%w: invalid signature", ErrHubRefused),
			want: http.StatusBadRequest,
		},
		{
			name: "generic error maps to 400",
			err:  errors.New("bad input"),
			want: http.StatusBadRequest,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := hubSubmitHTTPStatus(tc.err); got != tc.want {
				t.Fatalf("hubSubmitHTTPStatus(%v) = %d, want %d", tc.err, got, tc.want)
			}
		})
	}

	// Verify HTTP /submit and /plane/publish return 429 when allowPubRate triggers ErrRateLimited.
	node, err := NewNode(Config{
		Network:         "regtest",
		MaxAdmitsPerMin: 1,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer node.Close()

	priv, err := ec.NewPrivateKey()
	if err != nil {
		t.Fatal(err)
	}
	lane := bstack.LaneOf("regtest", "ops")
	exp := time.Now().Add(time.Hour).UnixMilli()
	beef1 := buildSignedWantBEEF(t, priv, "rate-limit-1", exp)
	beef2 := buildSignedWantBEEF(t, priv, "rate-limit-2", exp)
	beef3 := buildSignedWantBEEF(t, priv, "rate-limit-3", exp)

	if _, err := node.Submit(context.Background(), beef1, []string{lane}); err != nil {
		t.Fatalf("first submit failed: %v", err)
	}

	// Second submit via /submit hits ErrRateLimited -> 429.
	req2 := httptest.NewRequest(http.MethodPost, "/submit", bytes.NewReader(beef2))
	req2.Header.Set("X-Topics", lane)
	rec2 := httptest.NewRecorder()
	node.Handler().ServeHTTP(rec2, req2)
	if rec2.Code != http.StatusTooManyRequests {
		t.Fatalf("POST /submit rate limit expected 429, got %d: %s", rec2.Code, rec2.Body.String())
	}

	// Third submit via /plane/publish also hits ErrRateLimited -> 429 via hubSubmitHTTPStatus.
	req3 := httptest.NewRequest(http.MethodPost, "/plane/publish", bytes.NewReader(beef3))
	req3.Header.Set("X-Topics", lane)
	rec3 := httptest.NewRecorder()
	node.Handler().ServeHTTP(rec3, req3)
	if rec3.Code != http.StatusTooManyRequests {
		t.Fatalf("POST /plane/publish rate limit expected 429, got %d: %s", rec3.Code, rec3.Body.String())
	}
}

func TestParseHubSubmitBEEFBoundaries(t *testing.T) {
	priv, err := ec.NewPrivateKey()
	if err != nil {
		t.Fatal(err)
	}
	inputlessBEEF := buildSignedWantBEEF(t, priv, "parse-test-1", time.Now().Add(time.Hour).UnixMilli())

	// 1. Disallowed when allowInputless=false (must wrap guard.ErrBEEF, no string fallback).
	if _, _, err := parseHubSubmitBEEF(inputlessBEEF, false); !errors.Is(err, guard.ErrBEEF) {
		t.Fatalf("expected guard.ErrBEEF when allowInputless=false, got %v", err)
	}

	// 2. Allowed when allowInputless=true.
	beef, tx, err := parseHubSubmitBEEF(inputlessBEEF, true)
	if err != nil || beef == nil || tx == nil || len(tx.Inputs) != 0 {
		t.Fatalf("expected inputless BEEF to parse when allowed, got beef=%v tx=%v err=%v", beef != nil, tx != nil, err)
	}

	// 3. Trailing bytes on inputless BEEF MUST be rejected even when allowInputless=true.
	withTrailing := append(append([]byte(nil), inputlessBEEF...), 0xde, 0xad, 0xbe, 0xef)
	if _, _, err := parseHubSubmitBEEF(withTrailing, true); err == nil {
		t.Fatal("expected inputless BEEF with trailing bytes to be rejected")
	}

	// 4. Inputless BEEF with >16 outputs MUST be rejected.
	manyOutTx := transaction.NewTransaction()
	for i := 0; i < 17; i++ {
		ls := &script.Script{}
		_ = ls.AppendOpcodes(script.OpFALSE, script.OpRETURN)
		manyOutTx.AddOutput(&transaction.TransactionOutput{Satoshis: 0, LockingScript: ls})
	}
	manyOutBEEF, err := manyOutTx.AtomicBEEF(false)
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := parseHubSubmitBEEF(manyOutBEEF, true); err == nil {
		t.Fatal("expected inputless BEEF with >16 outputs to be rejected")
	}

	// 5. Inputless BEEF >64 KiB MUST be rejected even with 1 output.
	bigTx := transaction.NewTransaction()
	bigLS := &script.Script{}
	_ = bigLS.AppendOpcodes(script.OpFALSE, script.OpRETURN)
	_ = bigLS.AppendPushData(bytes.Repeat([]byte{0xaa}, 65<<10))
	bigTx.AddOutput(&transaction.TransactionOutput{Satoshis: 0, LockingScript: bigLS})
	bigBEEF, err := bigTx.AtomicBEEF(false)
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := parseHubSubmitBEEF(bigBEEF, true); err == nil {
		t.Fatal("expected >64 KiB inputless BEEF to be rejected")
	}

	// 6. Standard funded BEEF from chain.Port parses cleanly with allowInputless=false.
	port, err := chain.Open(context.Background(), chain.Config{Network: "memory", DataDir: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	defer port.Close()
	addr, err := port.FundAddress()
	if err != nil {
		t.Fatal(err)
	}
	sendRes, err := port.Send(context.Background(), nwallet.SendArgs{
		ToAddress:   addr,
		Satoshis:    100,
		Description: "test funded beef",
	})
	if err != nil {
		t.Fatal(err)
	}
	validBEEF, err := hex.DecodeString(sendRes.BEEFHex)
	if err != nil {
		t.Fatal(err)
	}
	if b2, t2, err := parseHubSubmitBEEF(validBEEF, false); err != nil || b2 == nil || t2 == nil || len(t2.Inputs) == 0 {
		t.Fatalf("expected valid funded BEEF to parse, got err=%v", err)
	}
}

func TestHubStoreWriteErrorsSurfaceInsteadOfSilentDiscard(t *testing.T) {
	ctx := context.Background()

	// 1. OnFeePaymentLost joins MarkFeeLost + FlagPayer errors.
	node, err := NewNode(Config{Network: "regtest"})
	if err != nil {
		t.Fatal(err)
	}
	defer node.Close()
	if _, err := node.store.sql.Exec(`DROP TABLE hub_fee_ledger`); err != nil {
		t.Fatal(err)
	}
	if err := node.OnFeePaymentLost("tx1", "02aa", "double-spend"); err == nil {
		t.Fatal("expected OnFeePaymentLost to surface MarkFeeLost SQL error")
	}

	// 2. ReleaseFeeClaim surfaces SQL errors instead of returning nil.
	if _, err := node.store.sql.Exec(`DROP TABLE hub_fee_claims`); err != nil {
		t.Fatal(err)
	}
	if err := node.store.ReleaseFeeClaim("tx1"); err == nil {
		t.Fatal("expected ReleaseFeeClaim to surface SQL error")
	}

	// 3. CancelBountyClaim surfaces SQL error when hub_bounties update fails.
	if err := node.store.UpsertBounty(Bounty{ID: "b1", Domain: "ops", Question: "q", RewardSats: 10, MaxFills: 1, Active: true}); err != nil {
		t.Fatal(err)
	}
	if err := node.store.ReserveBountyClaim("b1", "hdp1", "pub1", 10); err != nil {
		t.Fatal(err)
	}
	if _, err := node.store.sql.Exec(`DROP TABLE hub_bounties`); err != nil {
		t.Fatal(err)
	}
	if err := node.store.CancelBountyClaim("b1", "hdp1"); err == nil {
		t.Fatal("expected CancelBountyClaim to surface SQL error")
	}

	// 4. SweepUnsettleableFees surfaces FlagPayer error.
	node2, err := NewNode(Config{Network: "regtest"})
	if err != nil {
		t.Fatal(err)
	}
	defer node2.Close()
	if err := node2.store.RecordFeeLedger(FeeLedgerEntry{
		TxID:      "tx-stale",
		Action:    ActionSubmitWant,
		PayerPub:  "02bb",
		Sats:      5,
		Decision:  "fast",
		Status:    "unmined",
		CreatedAt: time.Now().Add(-3 * time.Hour).Unix(),
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := node2.store.sql.Exec(`DROP TABLE hub_flagged_payers`); err != nil {
		t.Fatal(err)
	}
	if _, err := node2.SweepUnsettleableFees(3600); err == nil {
		t.Fatal("expected SweepUnsettleableFees to surface FlagPayer SQL error")
	}

	// 5. MarkCarrierFundingSwept surfaces SQLite write errors.
	node3, err := NewNode(Config{Network: "regtest"})
	if err != nil {
		t.Fatal(err)
	}
	defer node3.Close()
	if err := node3.store.ClaimCarrierFundingOutpoint("fop:0", "car1", "car1.0", "tm_nektar_regtest_0"); err != nil {
		t.Fatal(err)
	}
	if _, err := node3.store.sql.Exec(`DROP TABLE hub_events`); err != nil {
		t.Fatal(err)
	}
	if _, _, _, err := node3.store.MarkCarrierFundingSwept("fop:0", "sweep1"); err == nil {
		t.Fatal("expected SQLite MarkCarrierFundingSwept to surface hub_events UPDATE error")
	}

	// 6. CatchUpFromPeer fails closed if SetFedCursor fails.
	node4, err := NewNode(Config{Network: "regtest"})
	if err != nil {
		t.Fatal(err)
	}
	defer node4.Close()
	priv, _ := ec.NewPrivateKey()
	wantBEEF := buildSignedWantBEEF(t, priv, "catchup-cursor-1", time.Now().Add(time.Hour).UnixMilli())
	lane := bstack.LaneOf("regtest", "ops")
	peerSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// Drop hub_fed_cursors right before returning the lookup response so GetFedCursor ran,
		// admission succeeds, and SetFedCursor fails!
		_, _ = node4.store.sql.Exec(`DROP TABLE hub_fed_cursors`)
		_ = json.NewEncoder(w).Encode(map[string]any{
			"type": "freeform",
			"result": []bstack.MarketEvent{
				{
					Seq:   42,
					Topic: lane,
					BEEF:  wantBEEF,
				},
			},
		})
	}))
	defer peerSrv.Close()
	res, err := node4.CatchUpFromPeer(ctx, peerSrv.URL, 1)
	if err == nil {
		t.Fatalf("expected CatchUpFromPeer to fail closed when SetFedCursor fails, got res=%+v", res)
	}
	if res.LastSeq != 0 {
		t.Fatalf("expected CatchUpFromPeer LastSeq to remain 0 when SetFedCursor fails, got %d", res.LastSeq)
	}

	// 7. recordModuleOutput & markModuleOutpointSpent surface overlay store errors.
	node5, err := NewNode(Config{Network: "regtest", DBPath: t.TempDir() + "/hub.sqlite"})
	if err != nil {
		t.Fatal(err)
	}
	_ = node5.oeStore.Close()
	h, _ := chainhash.NewHashFromHex("0000000000000000000000000000000000000000000000000000000000000001")
	if err := node5.recordModuleOutput(ctx, moduleOutputRecord{topic: "tm_finger", txid: h, vout: 0, rawBEEF: []byte{0x01}}); err == nil {
		_ = node5.Close()
		t.Fatal("expected recordModuleOutput to return error when oeStore is closed")
	}
	if err := node5.markModuleOutpointSpent(ctx, transaction.Outpoint{Txid: *h, Index: 0}, "tm_finger"); err == nil {
		_ = node5.Close()
		t.Fatal("expected markModuleOutpointSpent to return error when oeStore is closed")
	}
	_ = node5.Close()
}
