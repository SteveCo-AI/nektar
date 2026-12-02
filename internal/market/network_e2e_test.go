package market_test

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/kryptokrates/nektar/internal/chain"
	"github.com/kryptokrates/nektar/internal/discovery"
	"github.com/kryptokrates/nektar/internal/hub"
	"github.com/kryptokrates/nektar/internal/market"
	"github.com/kryptokrates/nektar/internal/memory"
	"github.com/kryptokrates/nektar/internal/spendpolicy"
	"github.com/kryptokrates/nektar/internal/store"
)

func newTestNode(t *testing.T, ctx context.Context, shared *chain.SharedMemoryChain, envHosts []string, isHub bool, withPublicHTTP bool) (*memory.Service, *market.Broker) {
	t.Helper()
	db, err := store.Open(":memory:") //nolint:contextcheck // external non-ctx dependency
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() }) //nolint:contextcheck // external non-ctx dependency
	port, err := chain.Open(ctx, chain.Config{Network: "memory", DataDir: t.TempDir(), SharedMemoryChain: shared})
	if err != nil {
		t.Fatal(err)
	}
	mem, err := memory.New(db, port, nil, nil, memory.Config{}) //nolint:contextcheck // external non-ctx dependency
	if err != nil {
		t.Fatal(err)
	}
	disc := discovery.New(mem, envHosts, nil) //nolint:contextcheck // external non-ctx dependency
	eng := market.NewEngine(mem, market.DefaultPolicy()) //nolint:contextcheck // external non-ctx dependency
	broker := market.NewBroker(mem, eng, disc, market.BrokerConfig{ //nolint:contextcheck // external non-ctx dependency
		IsHub:          isHub,
		CollectTimeout: 5 * time.Second,
		GraceTimeout:   1500 * time.Millisecond,
	})
	t.Cleanup(broker.Stop)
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

func TestLiveThreeNodeA2AAndNATBboxMarket(t *testing.T) {
	shared := chain.NewSharedMemoryChain()
	hubNode, err := hub.NewNode(hub.Config{Network: "memory", EnableFinger: true, EnableBbox: true, ChainTracker: shared})
	if err != nil {
		if errors.Is(err, hub.ErrHubRequiresUnix) {
			t.Skip(err)
		}
		t.Fatalf("hub.NewNode: %v", err)
	}
	defer hubNode.Close()
	hubTS := httptest.NewServer(hubNode.Handler())
	defer hubTS.Close()

	ctx, cancel := context.WithCancel(context.Background())
	defer func() {
		cancel()
		hubTS.CloseClientConnections()
	}()

	hubMem, hubBroker := newTestNode(t, ctx, shared, []string{hubTS.URL}, true, true)
	if _, err := hubMem.Remember(ctx, memory.RememberInput{
		Shard:      "starter-ops",
		Text:       "Fallback SRE starter shard on port 26379.",
		Source:     "hub:starter",
		AutoAnchor: true,
	}); err != nil {
		t.Fatal(err)
	}
	_, _ = hubBroker.ArmSell(ctx, market.SellInput{Shard: "starter-ops", Domains: []string{"ops"}, PriceSats: 90, AllowRaw: true})
	_, _ = hubBroker.AnnounceSelf(ctx)
	hubBroker.Start(ctx)

	// 2. Start Organic Seller Agent B (arms its own domain shard for 60 sats, beating 90-sat fallback!).
	sellerMem, sellerBroker := newTestNode(t, ctx, shared, []string{hubTS.URL}, false, true)
	if _, err := spendpolicy.ApprovePolicyPreset(sellerMem.DB(), sellerBroker.Engine().Policy(), "both", nil, "test"); err != nil {
		t.Fatalf("seller approve policy: %v", err)
	}
	if _, err := sellerMem.Remember(ctx, memory.RememberInput{
		Shard:      "ops-runbooks",
		Text:       "Production Redis failover sentinel runs on port 26379 with quorum 3.",
		Source:     "sre:alice",
		AutoAnchor: true,
	}); err != nil {
		t.Fatalf("seller Remember: %v", err)
	}
	if _, err := sellerBroker.ArmSell(ctx, market.SellInput{
		Shard:     "ops-runbooks",
		Domains:   []string{"ops"},
		PriceSats: 60,
		AllowRaw:  true,
	}); err != nil {
		t.Fatalf("seller ArmSell: %v", err)
	}
	_, _ = sellerBroker.AnnounceSelf(ctx)
	sellerBroker.Start(ctx)

	// 3. Start Cold-Start Buyer Agent A (tests policy gate, then buys A2A!).
	buyerMem, buyerBroker := newTestNode(t, ctx, shared, []string{hubTS.URL}, false, false)
	buyerBroker.Start(ctx)
	hubBroker.WaitConnected(ctx, 1, 5*time.Second)
	sellerBroker.WaitConnected(ctx, 1, 5*time.Second)
	buyerBroker.WaitConnected(ctx, 1, 5*time.Second)

	// 3a. Load-bearing friction check: BEFORE approving buyer policy, Want() MUST pause as approval_pending!
	pausedDeal, err := buyerBroker.Want(ctx, market.WantRequest{
		Domains:  []string{"ops"},
		Question: "What port does Redis sentinel run on?",
		MaxSats:  150,
	})
	if err != nil {
		t.Fatalf("paused Want error: %v", err)
	}
	if pausedDeal.Status != "approval_pending" {
		t.Fatalf("expected approval_pending before buyer policy approval, got %s", pausedDeal.Status)
	}
	pendingApprs, _ := buyerMem.DB().ListPendingApprovals()
	if len(pendingApprs) != 1 {
		t.Fatalf("expected 1 pending approval record, got %d", len(pendingApprs))
	}

	// 3b. Approve buyer policy preset, then execute live A2A purchase!
	if _, err := spendpolicy.ApprovePolicyPreset(buyerMem.DB(), buyerBroker.Engine().Policy(), "buyer", nil, "operator"); err != nil {
		t.Fatalf("buyer approve policy: %v", err)
	}
	deal, err := buyerBroker.Want(ctx, market.WantRequest{
		Domains:     []string{"ops"},
		Question:    "Redis failover sentinel port",
		MaxSats:     150,
		TargetShard: "bought/ops",
	})
	if err != nil {
		t.Fatalf("buyer Want A2A failed: %v", err)
	}
	if deal.Status != "settled" || !strings.Contains(deal.DeliveredText, "26379") {
		t.Fatalf("expected settled A2A deal with Redis port 26379, got %+v", deal)
	}
	if deal.CounterpartyPub != sellerBroker.PubHex() {
		t.Fatalf("expected organic seller B (%s) to beat 90-sat fallback seller, got %s", sellerBroker.PubHex(), deal.CounterpartyPub)
	}
	rep, _ := buyerMem.DB().GetReputation(sellerBroker.PubHex())
	if rep.SettledDeals != 1 || rep.TotalSats != 60 {
		t.Fatalf("expected seller reputation {settled:1, sats:60}, got %+v", rep)
	}
	bought, _ := buyerMem.Recall(ctx, memory.RecallInput{Shard: "bought/ops"})
	if len(bought) != 1 || !strings.Contains(bought[0].Text, "26379") {
		t.Fatalf("expected purchased fragment in bought/ops, got %+v", bought)
	}

	// 4. Start NAT-ed Seller Agent C (ZERO inbound HTTP port: PublicURL == "") & trade purely over Hub /bbox!
	natMem, natBroker := newTestNode(t, ctx, shared, []string{hubTS.URL}, false, false)
	_, _ = spendpolicy.ApprovePolicyPreset(natMem.DB(), natBroker.Engine().Policy(), "seller", nil, "test")
	_, err = natMem.Remember(ctx, memory.RememberInput{
		Shard:      "quantum-notes",
		Text:       "NAT-relayed secret: Lattice ring dimension n=1024 uses modulus q=12289.",
		Source:     "nat:carol",
		AutoAnchor: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := natBroker.ArmSell(ctx, market.SellInput{
		Shard:     "quantum-notes",
		Domains:   []string{"crypto"},
		PriceSats: 55,
		AllowRaw:  true,
	}); err != nil {
		t.Fatal(err)
	}
	natBroker.Start(ctx)
	time.Sleep(150 * time.Millisecond)

	natDeal, err := buyerBroker.Want(ctx, market.WantRequest{
		Domains:     []string{"crypto"},
		Question:    "Lattice ring dimension modulus",
		MaxSats:     100,
		TargetShard: "bought/crypto",
	})
	if err != nil {
		t.Fatalf("NAT bbox Want failed: %v", err)
	}
	if natDeal.Status != "settled" || !strings.Contains(natDeal.DeliveredText, "12289") {
		t.Fatalf("expected NAT bbox trade to settle with 12289, got %+v", natDeal)
	}

	metrics := buyerBroker.LiquidityMetrics()
	if metrics["fillRate"].(float64) <= 0 {
		t.Fatalf("expected positive fillRate, got %+v", metrics)
	}
}
