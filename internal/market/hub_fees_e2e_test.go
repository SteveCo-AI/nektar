package market_test

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	ec "github.com/bsv-blockchain/go-sdk/primitives/ec"
	"github.com/bsv-blockchain/go-sdk/transaction"
	bmodule "github.com/lightwebinc/bcommon/module"

	"github.com/kryptokrates/nektar/internal/bstack"
	"github.com/kryptokrates/nektar/internal/chain"
	"github.com/kryptokrates/nektar/internal/discovery"
	"github.com/kryptokrates/nektar/internal/hub"
	"github.com/kryptokrates/nektar/internal/market"
	"github.com/kryptokrates/nektar/internal/memory"
	"github.com/kryptokrates/nektar/internal/spendpolicy"
	"github.com/kryptokrates/nektar/internal/store"
	nektarmod "github.com/kryptokrates/nektar/module"
)

type noopModMetrics struct{}

func (noopModMetrics) Preset(string, map[string]string)        {}
func (noopModMetrics) Inc(string, map[string]string, float64)  {}
func (noopModMetrics) Observe(string, map[string]string, float64) {}
func (noopModMetrics) Gauge(string, func() float64)            {}

type testModHost struct{}

func (testModHost) Metrics() bmodule.Metrics { return noopModMetrics{} }
func (testModHost) Log(string, map[string]any) {}
func (testModHost) OutputBytes(context.Context, transaction.Outpoint) ([]byte, error) {
	return nil, nil
}

func newSharedTestNode(t *testing.T, ctx context.Context, shared *chain.SharedMemoryChain, envHosts []string, withPublicHTTP bool) (*memory.Service, *market.Broker) {
	t.Helper()
	db, err := store.Open(":memory:") //nolint:contextcheck // external non-ctx dependency
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() }) //nolint:contextcheck // external non-ctx dependency
	port, err := chain.Open(ctx, chain.Config{
		Network:           "memory",
		DataDir:           t.TempDir(),
		SharedMemoryChain: shared,
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = port.Close() }) //nolint:contextcheck // external non-ctx dependency
	mem, err := memory.New(db, port, nil, nil, memory.Config{}) //nolint:contextcheck // external non-ctx dependency
	if err != nil {
		t.Fatal(err)
	}
	disc := discovery.New(mem, envHosts, nil) //nolint:contextcheck // external non-ctx dependency
	pol := market.DefaultPolicy()
	disc.SetHubFeePolicy(pol.CanPayHubFee, pol.RecordHubFeeSpend)
	eng := market.NewEngine(mem, pol) //nolint:contextcheck // external non-ctx dependency
	broker := market.NewBroker(mem, eng, disc, market.BrokerConfig{ //nolint:contextcheck // external non-ctx dependency
		CollectTimeout: 3 * time.Second,
	})
	t.Cleanup(market.AttachTestWorkflows(broker)) //nolint:contextcheck // external non-ctx dependency
	if !withPublicHTTP {
		return mem, broker
	}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /chirp/v1/objects/{hash}", func(w http.ResponseWriter, r *http.Request) {
		raw, err := hex.DecodeString(r.PathValue("hash"))
		if err != nil || len(raw) != 32 {
			http.Error(w, "bad hash", http.StatusBadRequest)
			return
		}
		var h [32]byte
		copy(h[:], raw)
		b, err := mem.Objects().GetObject(h)
		if err != nil {
			http.Error(w, "not found", http.StatusNotFound)
			return
		}
		_, _ = w.Write(b)
	})
	mux.HandleFunc("POST /v1/market/purchase", func(w http.ResponseWriter, r *http.Request) {
		var req market.PurchaseRequest
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		resp, err := broker.HandlePurchase(r.Context(), req)
		if err != nil {
			w.WriteHeader(http.StatusBadRequest)
			_ = json.NewEncoder(w).Encode(market.PurchaseResponse{OK: false, Error: err.Error()})
			return
		}
		_ = json.NewEncoder(w).Encode(resp)
	})
	ts := httptest.NewServer(mux)
	t.Cleanup(ts.Close)
	broker.SetPublicURL(ts.URL)
	return mem, broker
}

// TestTermsRouteBRC104And105PaidLookupEndToEnd verifies stock LightBSV `bcommon/termsroute.Front` +
// `bcommon/payee` monetization (`GET /ls_nektar/terms`, BRC-104 `/.well-known/auth`, and BRC-105
// `x-bsv-payment` base64 AtomicBEEF -> `payments.jsonl`) end-to-end across Windows & Linux.
func TestTermsRouteBRC104And105PaidLookupEndToEnd(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()

	shared := chain.NewSharedMemoryChain()
	stateDir := t.TempDir()
	payeePriv, err := ec.NewPrivateKey()
	if err != nil {
		t.Fatal(err)
	}
	payeeKeyPath := filepath.Join(stateDir, "nektar.key")
	if err := os.WriteFile(payeeKeyPath, []byte(hex.EncodeToString(payeePriv.Serialize())+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	mockNodeMux := http.NewServeMux()
	mockNodeMux.HandleFunc("POST /tx", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"txStatus":"SEEN_ON_NETWORK"}`))
	})
	mockNodeMux.HandleFunc("GET /tx/{txid}", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"txid":     r.PathValue("txid"),
			"txStatus": "SEEN_ON_NETWORK",
		})
	})
	mockNodeMux.HandleFunc("GET /api/v1/utxos/{txid}/json", func(w http.ResponseWriter, r *http.Request) {
		txid := r.PathValue("txid")
		type utxoAns struct {
			TxID   string `json:"txid"`
			Vout   uint32 `json:"vout"`
			Status string `json:"status"`
		}
		outs := make([]utxoAns, 8)
		for i := range outs {
			outs[i] = utxoAns{TxID: txid, Vout: uint32(i), Status: "OK"}
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(outs)
	})
	mockARC := httptest.NewServer(mockNodeMux)
	defer mockARC.Close()

	env := map[string]string{
		"NEKTAR_NETWORK":               "memory",
		"NEKTAR_LANES":                 "a,b,c,d,e,f,g,h,i,j,k,l,m,n,o,p",
		"NEKTAR_STATE_DIR":             stateDir,
		"NEKTAR_LISTEN":                "127.0.0.1:19421",
		"NEKTAR_PRICES":                "history=5",
		"NEKTAR_PAYEE_KEY_FILE":        payeeKeyPath,
		"NEKTAR_HEADERS_URL":           "http://127.0.0.1:19999",
		"NEKTAR_ARCADE_URL":            mockARC.URL,
		"NEKTAR_ASSET_URL":             mockARC.URL,
		"NEKTAR_ACCEPT_THRESHOLD_SATS": "100",
	}
	modCfg, err := nektarmod.ParseConfig(func(k string) string { return env[k] })
	if err != nil {
		t.Fatalf("ParseConfig: %v", err)
	}
	mounted, err := nektarmod.Mount(testModHost{}, modCfg, nil, nil, shared, nil)
	if err != nil {
		t.Fatalf("Mount: %v", err)
	}
	if mounted.Front == nil {
		_ = mounted.Close()
		t.Fatal("expected termsroute.Front mounted")
	}

	frontSrv := httptest.NewServer(mounted.Front)
	defer func() {
		frontSrv.CloseClientConnections()
		frontSrv.Close()
		_ = mounted.Close()
	}()

	// 1. Unauthenticated / unpaid priced history lookup MUST challenge via BRC-104/105 (401 or 402)!
	histBody, _ := json.Marshal(map[string]any{
		"service": bstack.LookupService,
		"query":   bstack.MarketQuery{SinceSeq: 0, SinceMs: 1},
	})
	unpaidResp, err := frontSrv.Client().Post(frontSrv.URL+"/lookup", "application/json", strings.NewReader(string(histBody)))
	if err != nil {
		t.Fatalf("unpaid POST /lookup: %v", err)
	}
	unpaidResp.Body.Close()
	if unpaidResp.StatusCode != http.StatusUnauthorized && unpaidResp.StatusCode != http.StatusPaymentRequired {
		t.Fatalf("expected 401 or 402 on unpaid priced history lookup, got %d", unpaidResp.StatusCode)
	}

	// 2. Funded Buyer Agent discovers GET /ls_nektar/terms and pays automatically via BRC-104 + BRC-105 AtomicBEEF!
	buyerMem, buyerBroker := newSharedTestNode(t, ctx, shared, []string{frontSrv.URL}, false)
	if _, err := spendpolicy.ApprovePolicyPreset(buyerMem.DB(), buyerBroker.Engine().Policy(), "buyer", nil, "test"); err != nil {
		t.Fatalf("approve buyer policy: %v", err)
	}
	terms, err := buyerBroker.Discovery().FetchHubTerms(ctx, frontSrv.URL, true)
	if err != nil || terms.Fees["history"] != 5 {
		t.Fatalf("FetchHubTerms expected history=5 sats, got terms=%+v err=%v", terms, err)
	}

	paidResp, err := buyerBroker.Discovery().PostLookupWithTermsRoute(ctx, frontSrv.URL, "lookup:history", histBody)
	if err != nil {
		t.Fatalf("PostLookupWithTermsRoute failed: %v", err)
	}
	rawAns, _ := io.ReadAll(paidResp.Body)
	paidResp.Body.Close()
	if paidResp.StatusCode != http.StatusOK {
		t.Fatalf("expected 200 OK after BRC-104/105 payment, got %d: %s", paidResp.StatusCode, string(rawAns))
	}

	// 3. Verify termsroute Ledger persisted the accepted BRC-29 payment in payments.jsonl!
	paymentsRaw, err := os.ReadFile(filepath.Join(stateDir, "payments.jsonl"))
	if err != nil || len(strings.TrimSpace(string(paymentsRaw))) == 0 {
		t.Fatalf("expected non-empty payments.jsonl in %s, err=%v", stateDir, err)
	}
}

func TestOverlayHostMultiAgentAndNATBboxEndToEnd(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	shared := chain.NewSharedMemoryChain()

	node, err := hub.NewNode(hub.Config{
		Network:      "memory",
		EnableBbox:   true,
		EnableBstore: true,
		EnableFabric: true,
		ChainTracker: shared,
	})
	if err != nil {
		if errors.Is(err, hub.ErrHubRequiresUnix) {
			t.Skip(err)
		}
		t.Fatalf("hub.NewNode: %v", err)
	}
	ts := httptest.NewServer(node.Handler())
	t.Cleanup(func() {
		cancel()
		ts.CloseClientConnections()
		ts.Close()
		_ = node.Close()
	})

	sellerMem, sellerBroker := newSharedTestNode(t, ctx, shared, []string{ts.URL}, true)
	if _, err := spendpolicy.ApprovePolicyPreset(sellerMem.DB(), sellerBroker.Engine().Policy(), "both", nil, "test"); err != nil {
		t.Fatalf("seller approve policy: %v", err)
	}
	if _, err := sellerMem.Remember(ctx, memory.RememberInput{
		Shard:      "spine-ops",
		Text:       "LightBSV overlay quorum uses 4096 deterministic multicast shard slices.",
		Source:     "architect:bob",
		AutoAnchor: true,
	}); err != nil {
		t.Fatalf("seller Remember: %v", err)
	}
	if _, err := sellerBroker.ArmSell(ctx, market.SellInput{
		Shard:     "spine-ops",
		Domains:   []string{"ops"},
		PriceSats: 60,
		AllowRaw:  true,
	}); err != nil {
		t.Fatalf("seller ArmSell: %v", err)
	}
	sellerBroker.Start(ctx)

	buyerMem, buyerBroker := newSharedTestNode(t, ctx, shared, []string{ts.URL}, false)
	if _, err := spendpolicy.ApprovePolicyPreset(buyerMem.DB(), buyerBroker.Engine().Policy(), "buyer", nil, "test"); err != nil {
		t.Fatalf("buyer approve policy: %v", err)
	}
	buyerBroker.Start(ctx)
	buyerBroker.WaitConnected(ctx, 1, 3*time.Second)
	sellerBroker.WaitConnected(ctx, 1, 3*time.Second)

	deal, err := buyerBroker.Want(ctx, market.WantRequest{
		Domains:        []string{"ops"},
		Question:       "How many shard slices does LightBSV overlay use?",
		MaxSats:        100,
		TargetShard:    "bought/ops",
		CollectTimeout: 5 * time.Second,
	})
	if err != nil || deal.Status != "settled" || !strings.Contains(deal.DeliveredText, "4096") {
		t.Fatalf("expected settled deal with 4096, got deal=%+v err=%v", deal, err)
	}
	recalled, rErr := buyerMem.Recall(ctx, memory.RecallInput{Shard: "bought/ops"})
	if rErr != nil || len(recalled) == 0 || !strings.Contains(recalled[0].Text, "4096") {
		t.Fatalf("expected Buyer memory to contain Seller's verified fact, got %+v err=%v", recalled, rErr)
	}
}
