package hub

import (
	"bufio"
	"bytes"
	"context"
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
)

func TestEmbeddedHubWithLightwebFingerAndSSE(t *testing.T) {
	node, err := NewNode(Config{
		Network:      "regtest",
		EnableFinger: true,
	})
	if err != nil {
		t.Fatalf("NewNode: %v", err)
	}
	// Verify both Nektar's 16 market lanes AND Lightweb's tm_finger + ls_finger mounted in ONE Go process!
	topics := node.Topics()
	if len(topics) != 17 {
		t.Fatalf("expected 17 mounted topics (16 nektar + tm_finger), got %d: %v", len(topics), topics)
	}
	lookups := node.Lookups()
	if len(lookups) != 2 {
		t.Fatalf("expected 2 mounted lookups (ls_finger + ls_nektar), got %v", lookups)
	}

	ts := httptest.NewServer(node.Handler())
	defer ts.Close()

	// Start SSE subscriber before submitting!
	sseCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	req, _ := http.NewRequestWithContext(sseCtx, http.MethodGet, ts.URL+"/events", nil)
	sseResp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("GET /events: %v", err)
	}
	defer sseResp.Body.Close()

	// Build & submit a signed WantAd BEEF to /submit.
	buyerKey, _ := ec.NewPrivateKey()
	want := bstack.WantAd{
		WantID:   "hub-want-1",
		Pub:      hex.EncodeToString(buyerKey.PubKey().Compressed()),
		Net:      "regtest",
		Domains:  []string{"ops"},
		Query:    "BSV Chronicle height",
		MaxSats:  1000,
		Revision: 1,
		Exp:      time.Now().Add(time.Hour).UnixMilli(),
	}
	sig, _ := bstack.SignArtifact(buyerKey, want)
	wPayload, _ := bstack.NewWantPayload(bstack.SignedWant{Want: want, Sig: sig})
	cborBytes, _ := bstack.EncodePayload(wPayload)

	ls := &script.Script{}
	_ = ls.AppendOpcodes(script.OpFALSE, script.OpRETURN)
	_ = ls.AppendPushData(cborBytes)
	tx := transaction.NewTransaction()
	tx.AddOutput(&transaction.TransactionOutput{Satoshis: 0, LockingScript: ls})
	beef, err := tx.AtomicBEEF(false)
	if err != nil {
		t.Fatalf("AtomicBEEF: %v", err)
	}

	lane := bstack.LaneOf("regtest", "ops")
	subReq, _ := http.NewRequest(http.MethodPost, ts.URL+"/submit", bytes.NewReader(beef))
	subReq.Header.Set("X-Topics", `["`+lane+`"]`)
	subResp, err := http.DefaultClient.Do(subReq)
	if err != nil || subResp.StatusCode != http.StatusOK {
		t.Fatalf("POST /submit failed: resp=%+v err=%v", subResp, err)
	}
	subResp.Body.Close()

	// Verify live SSE delivered the event immediately!
	sc := bufio.NewScanner(sseResp.Body)
	gotSSE := false
	for sc.Scan() {
		line := sc.Text()
		if strings.HasPrefix(line, "data: ") {
			var ev bstack.MarketEvent
			if json.Unmarshal([]byte(strings.TrimPrefix(line, "data: ")), &ev) == nil {
				if sw, err := bstack.DecodeWantPayload(ev.Payload.Body); err == nil && sw.Want.WantID == "hub-want-1" {
					gotSSE = true
					break
				}
			}
		}
	}
	if !gotSSE {
		t.Fatal("expected live SSE event for hub-want-1")
	}

	// Verify BRC-24 /lookup returns the admitted want!
	qBody, _ := json.Marshal(map[string]any{
		"service": bstack.LookupService,
		"query":   map[string]any{"domain": "ops", "wantId": "hub-want-1"},
	})
	lResp, err := http.Post(ts.URL+"/lookup", "application/json", bytes.NewReader(qBody))
	if err != nil || lResp.StatusCode != http.StatusOK {
		t.Fatalf("POST /lookup failed: resp=%+v err=%v", lResp, err)
	}
	defer lResp.Body.Close()
	var parsed map[string]any
	if err := json.NewDecoder(lResp.Body).Decode(&parsed); err != nil {
		t.Fatal(err)
	}
	resList, _ := parsed["result"].([]any)
	if len(resList) != 1 {
		t.Fatalf("expected 1 lookup result, got %#v", parsed)
	}
}

func TestHubSQLiteRestartFederationBboxAndBounties(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "hub1.sqlite")
	node1, err := NewNode(Config{Network: "memory", DBPath: dbPath})
	if err != nil {
		t.Fatalf("NewNode 1: %v", err)
	}
	buyerKey, _ := ec.NewPrivateKey()
	want := bstack.WantAd{
		WantID:   "persist-want-1",
		Pub:      hex.EncodeToString(buyerKey.PubKey().Compressed()),
		Net:      "memory",
		Domains:  []string{"ops"},
		Query:    "durable hub check",
		MaxSats:  500,
		Revision: 1,
		Exp:      time.Now().Add(time.Hour).UnixMilli(),
	}
	sig, _ := bstack.SignArtifact(buyerKey, want)
	wPayload, _ := bstack.NewWantPayload(bstack.SignedWant{Want: want, Sig: sig})
	cborBytes, _ := bstack.EncodePayload(wPayload)
	ls := &script.Script{}
	_ = ls.AppendOpcodes(script.OpFALSE, script.OpRETURN)
	_ = ls.AppendPushData(cborBytes)
	tx := transaction.NewTransaction()
	tx.AddOutput(&transaction.TransactionOutput{Satoshis: 0, LockingScript: ls})
	beef, _ := tx.AtomicBEEF(false)

	lane := bstack.LaneOf("memory", "ops")
	if _, err := node1.Submit(context.Background(), beef, []string{lane}); err != nil {
		t.Fatalf("Submit to hub1: %v", err)
	}
	_ = node1.Close()

	// Reopen Hub 1 on the SAME SQLite file and assert event survives restart + replays over cursored SSE!
	node1Reopened, err := NewNode(Config{Network: "memory", DBPath: dbPath})
	if err != nil {
		t.Fatalf("Reopen hub1: %v", err)
	}
	defer node1Reopened.Close()
	ts1 := httptest.NewServer(node1Reopened.Handler())
	defer ts1.Close()

	// Verify /events?cursor=0 replays persisted seq=1 after restart!
	sseCtx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	req, _ := http.NewRequestWithContext(sseCtx, http.MethodGet, ts1.URL+"/events?cursor=0", nil)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("GET /events?cursor=0: %v", err)
	}
	sc := bufio.NewScanner(resp.Body)
	replayed := false
	for sc.Scan() {
		line := sc.Text()
		if strings.HasPrefix(line, "data: ") {
			var ev bstack.MarketEvent
			if json.Unmarshal([]byte(strings.TrimPrefix(line, "data: ")), &ev) == nil {
				if sw, err := bstack.DecodeWantPayload(ev.Payload.Body); err == nil && sw.Want.WantID == "persist-want-1" {
					replayed = true
					break
				}
			}
		}
	}
	resp.Body.Close()
	if !replayed {
		t.Fatal("expected SQLite-persisted want to replay over /events?cursor=0 after hub restart")
	}

	// Verify Hub 2 catches up persist-want-1 from Hub 1 via standard BRC-24 /lookup (no legacy /plane/stream relay!).
	node2, err := NewNode(Config{Network: "memory", EnableBbox: true})
	if err != nil {
		t.Fatalf("NewNode 2: %v", err)
	}
	defer node2.Close()
	res, err := node2.CatchUpFromPeer(context.Background(), ts1.URL, 10)
	if err != nil || res.Admitted == 0 {
		t.Fatalf("expected Hub 2 CatchUpFromPeer to admit persist-want-1, got res=%+v err=%v", res, err)
	}

	// Verify legacy custom /bbox/send and /bbox/inbox are deleted (404), while native Lightweb
	// tm_bbox_<office> and ls_bbox are mounted when EnableBbox is enabled.
	if r404, err := http.Post(ts1.URL+"/bbox/send", "application/json", strings.NewReader(`{}`)); err != nil || r404.StatusCode != http.StatusNotFound {
		t.Fatalf("expected HTTP 404 for deleted /bbox/send, got err=%v resp=%+v", err, r404)
	} else {
		r404.Body.Close()
	}
	if r404, err := http.Get(ts1.URL + "/bbox/inbox?pub=02deadbeef"); err != nil || r404.StatusCode != http.StatusNotFound {
		t.Fatalf("expected HTTP 404 for deleted /bbox/inbox, got err=%v resp=%+v", err, r404)
	} else {
		r404.Body.Close()
	}
	ts2 := httptest.NewServer(node2.Handler())
	defer ts2.Close()
	tmResp, err := http.Get(ts2.URL + "/listTopicManagers")
	if err != nil || tmResp.StatusCode != http.StatusOK {
		t.Fatalf("GET /listTopicManagers: err=%v resp=%+v", err, tmResp)
	}
	var tms map[string]any
	_ = json.NewDecoder(tmResp.Body).Decode(&tms)
	tmResp.Body.Close()
	if _, ok := tms["tm_bbox_"+node2.DefaultBboxOffice()]; !ok {
		t.Fatalf("expected native tm_bbox_%s in /listTopicManagers, got %v", node2.DefaultBboxOffice(), tms)
	}
	lsResp, err := http.Get(ts2.URL + "/listLookupServiceProviders")
	if err != nil || lsResp.StatusCode != http.StatusOK {
		t.Fatalf("GET /listLookupServiceProviders: err=%v resp=%+v", err, lsResp)
	}
	var lss map[string]any
	_ = json.NewDecoder(lsResp.Body).Decode(&lss)
	lsResp.Body.Close()
	if _, ok := lss["ls_bbox"]; !ok {
		t.Fatalf("expected native ls_bbox in /listLookupServiceProviders, got %v", lss)
	}

	// Verify bounty registration, payout handler, and duplicate-HDP rejection (HTTP 409) including mixed-case hex!
	_ = node1Reopened.Store().UpsertBounty(Bounty{ID: "b-test", Domain: "ops", Question: "test", RewardSats: 100, MaxFills: 5, Active: true})
	node1Reopened.SetBountyHandler(func(_ context.Context, b Bounty, sub BountySubmission) (*BountyPayoutResult, error) {
		return &BountyPayoutResult{Accepted: true, BountyID: b.ID, RewardSats: b.RewardSats, TxID: "deadbeef"}, nil
	})
	sellerKey, _ := ec.NewPrivateKey()
	sellerPub := hex.EncodeToString(sellerKey.PubKey().Compressed())
	canonHDP := strings.Repeat("ab", 32)
	sub := BountySubmission{
		BountyID:      "b-test",
		SellerPub:     sellerPub,
		SellerAddress: "1A1zP1eP5QGefi2DMPTfTL5SLmv7DivfNa",
		HDP:           canonHDP,
		Text:          "verified ops fact for hub bounty",
		TS:            time.Now().Unix(),
	}
	sub.Sig, err = bstack.SignArtifact(sellerKey, sub.Signable(canonHDP))
	if err != nil {
		t.Fatalf("SignArtifact bounty submit: %v", err)
	}
	subBody, _ := json.Marshal(sub)
	r1, err := http.Post(ts1.URL+"/bounties/submit", "application/json", bytes.NewReader(subBody))
	if err != nil || r1.StatusCode != http.StatusOK {
		t.Fatalf("first bounty submit failed: err=%v resp=%+v", err, r1)
	}
	r1.Body.Close()
	// Duplicate with uppercase hex variant must ALSO collide on canonical HDP (HTTP 409).
	subUpper := sub
	subUpper.HDP = strings.ToUpper(canonHDP)
	subBodyUpper, _ := json.Marshal(subUpper)
	r2, err := http.Post(ts1.URL+"/bounties/submit", "application/json", bytes.NewReader(subBodyUpper))
	if err != nil || r2.StatusCode != http.StatusConflict {
		t.Fatalf("expected HTTP 409 on duplicate HDP bounty submit, got err=%v code=%d", err, r2.StatusCode)
	}
	r2.Body.Close()
}

func TestHubCloseDrainsActiveSSEImmediately(t *testing.T) {
	node, err := NewNode(Config{Network: "memory"})
	if err != nil {
		t.Fatalf("NewNode: %v", err)
	}
	ts := httptest.NewServer(node.Handler())

	sseCtx := t.Context()
	req, _ := http.NewRequestWithContext(sseCtx, http.MethodGet, ts.URL+"/events", nil)
	resp, err := http.DefaultClient.Do(req)
	if err != nil || resp.StatusCode != http.StatusOK {
		t.Fatalf("GET /events failed: resp=%+v err=%v", resp, err)
	}
	defer resp.Body.Close()

	start := time.Now()
	node.CloseSSE()
	ts.CloseClientConnections()
	ts.Close()
	if err := node.Close(); err != nil {
		t.Fatalf("node.Close: %v", err)
	}
	if elapsed := time.Since(start); elapsed > 2*time.Second {
		t.Fatalf("expected active SSE drain & close in <2s, took %v", elapsed)
	}
}
