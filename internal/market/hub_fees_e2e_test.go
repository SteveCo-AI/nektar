package market_test

import (
	"context"
	"encoding/hex"
	"encoding/json"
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
	nwallet "github.com/kryptokrates/nektar/internal/wallet"
)

type paidHubHarness struct {
	node     *hub.Node
	ts       *httptest.Server
	port     *chain.Port
	disc     *discovery.Service
	startBal uint64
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
	eng := market.NewEngine(mem, market.DefaultPolicy()) //nolint:contextcheck // external non-ctx dependency
	broker := market.NewBroker(mem, eng, disc, market.BrokerConfig{ //nolint:contextcheck // external non-ctx dependency
		CollectTimeout: 3 * time.Second,
	})
	t.Cleanup(market.AttachTestWorkflows(broker)) //nolint:contextcheck // external non-ctx dependency
	if !withPublicHTTP {
		return mem, broker
	}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /v1/chirp/{hash}", func(w http.ResponseWriter, r *http.Request) {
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

func newPaidHubHarness(t *testing.T, ctx context.Context, shared *chain.SharedMemoryChain, fs hub.FeeSchedule) *paidHubHarness {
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
	disc := discovery.New(mem, nil, nil) //nolint:contextcheck // external non-ctx dependency
	pol := market.DefaultPolicy()
	disc.SetHubFeePolicy(pol.CanPayHubFee, pol.RecordHubFeeSpend)

	node, err := hub.NewNode(hub.Config{ //nolint:contextcheck // external non-ctx dependency
		Network:      "memory",
		EnableBbox:   true,
		EnableBstore: true,
		EnableFabric: true,
		Fees:         fs,
		FeeCollector: hub.NewPortFeeCollector(port),
		ChainTracker: shared,
	})
	if err != nil {
		t.Fatalf("hub.NewNode: %v", err)
	}
	ts := httptest.NewServer(node.Handler())
	t.Cleanup(func() { //nolint:contextcheck // external non-ctx dependency
		ts.CloseClientConnections()
		ts.Close()
		_ = node.Close()
	})
	return &paidHubHarness{
		node:     node,
		ts:       ts,
		port:     port,
		disc:     disc,
		startBal: port.BalanceSats(), //nolint:contextcheck // external non-ctx dependency
	}
}

func TestSpineAndLeafHubFeesMultiHubEndToEnd(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	shared := chain.NewSharedMemoryChain()

	// 1. Metered Hub S (RFC-004 Free-at-the-Edge):
	//    POST /submit and tm_bbox_<office> ingress are ALWAYS 0 sats;
	//    Valve 2 metered egress (1 sat / event, 5 sat min topup) + Valve 4 priced history /lookup.
	spine := newPaidHubHarness(t, ctx, shared, hub.FeeSchedule{
		Role:                   hub.RoleSpine,
		EgressSatsPer100Events: 100, // 1000 msats = 1 sat/event
		EgressMinTopupSats:     5,
		LookupPrices:           map[string]uint64{"history": 5},
	})

	t.Cleanup(func() {
		cancel()
		spine.ts.CloseClientConnections()
	})

	// 2. Direct Seller Agent + Buyer Agent trading across metered Hub S (auto-topup Valve 2 egress!).
	sellerMem, sellerBroker := newSharedTestNode(t, ctx, shared, []string{spine.ts.URL}, true)
	if _, err := spendpolicy.ApprovePolicyPreset(sellerMem.DB(), sellerBroker.Engine().Policy(), "both", nil, "test"); err != nil {
		t.Fatalf("seller approve policy: %v", err)
	}
	if _, err := sellerMem.Remember(ctx, memory.RememberInput{
		Shard:      "spine-ops",
		Text:       "Spine-and-Leaf BSV overlay quorum uses 4096 deterministic multicast shard slices.",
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

	buyerMem, buyerBroker := newSharedTestNode(t, ctx, shared, []string{spine.ts.URL}, false)
	if _, err := spendpolicy.ApprovePolicyPreset(buyerMem.DB(), buyerBroker.Engine().Policy(), "buyer", nil, "test"); err != nil {
		t.Fatalf("buyer approve policy: %v", err)
	}
	buyerBroker.Start(ctx)
	buyerBroker.WaitConnected(ctx, 1, 3*time.Second)
	sellerBroker.WaitConnected(ctx, 1, 3*time.Second)

	deal, err := buyerBroker.Want(ctx, market.WantRequest{
		Domains:        []string{"ops"},
		Question:       "How many shard slices does Spine-and-Leaf BSV overlay use?",
		MaxSats:        100,
		TargetShard:    "bought/ops",
		CollectTimeout: 5 * time.Second,
	})
	if err != nil {
		t.Fatalf("Want across metered Hub failed: %v", err)
	}
	if deal.Status != "settled" || !strings.Contains(deal.DeliveredText, "4096") {
		t.Fatalf("expected deal to settle with 4096, got status=%s text=%q err=%s", deal.Status, deal.DeliveredText, deal.Error)
	}
	recalled, rErr := buyerMem.Recall(ctx, memory.RecallInput{Shard: "bought/ops"})
	if rErr != nil {
		t.Fatalf("buyerMem.Recall(bought/ops) failed: %v", rErr)
	}
	if len(recalled) == 0 || !strings.Contains(recalled[0].Text, "4096") {
		t.Fatalf("expected Buyer memory to contain Seller's verified fact, got %+v", recalled)
	}

	// 3. NAT-behind-NAT trade over native Lightweb tm_bbox_<office> (0 sats ingress; BRC-169 + BRC-78 carrier!).
	natSellerMem, natSellerBroker := newSharedTestNode(t, ctx, shared, []string{spine.ts.URL}, false)
	if _, err := spendpolicy.ApprovePolicyPreset(natSellerMem.DB(), natSellerBroker.Engine().Policy(), "both", nil, "test"); err != nil {
		t.Fatalf("natSeller approve policy: %v", err)
	}
	if _, err := natSellerMem.Remember(ctx, memory.RememberInput{
		Shard:      "nat-sec",
		Text:       "Hardware HSM attestation slot 7 rotates every 24 hours via BRC-369.",
		Source:     "nat-seller",
		AutoAnchor: true,
	}); err != nil {
		t.Fatalf("natSeller Remember: %v", err)
	}
	if _, err := natSellerBroker.ArmSell(ctx, market.SellInput{
		Shard:     "nat-sec",
		Domains:   []string{"security"},
		PriceSats: 55,
		AllowRaw:  true,
	}); err != nil {
		t.Fatalf("natSeller ArmSell: %v", err)
	}
	natSellerBroker.Start(ctx)

	natBuyerMem, natBuyerBroker := newSharedTestNode(t, ctx, shared, []string{spine.ts.URL}, false)
	if _, err := spendpolicy.ApprovePolicyPreset(natBuyerMem.DB(), natBuyerBroker.Engine().Policy(), "buyer", nil, "test"); err != nil {
		t.Fatalf("natBuyer approve policy: %v", err)
	}
	natBuyerBroker.Start(ctx)
	natSellerBroker.WaitConnected(ctx, 1, 3*time.Second)
	natBuyerBroker.WaitConnected(ctx, 1, 3*time.Second)

	natDeal, err := natBuyerBroker.Want(ctx, market.WantRequest{
		Domains:        []string{"security"},
		Question:       "How often does HSM attestation slot 7 rotate?",
		MaxSats:        100,
		TargetShard:    "bought/security",
		CollectTimeout: 5 * time.Second,
	})
	if err != nil {
		t.Fatalf("NAT native tm_bbox Want failed: %v", err)
	}
	if natDeal.Status != "settled" || !strings.Contains(natDeal.DeliveredText, "slot 7") {
		t.Fatalf("expected NAT native bbox deal to settle, got status=%s text=%q err=%s", natDeal.Status, natDeal.DeliveredText, natDeal.Error)
	}
	natRecalled, _ := natBuyerMem.Recall(ctx, memory.RecallInput{Shard: "bought/security"})
	if len(natRecalled) == 0 || !strings.Contains(natRecalled[0].Text, "slot 7") {
		t.Fatalf("expected NAT Buyer memory to contain NAT Seller fact, got %+v", natRecalled)
	}

	// 4. Free-riding subscriber (0 credits) attempting GET /sync?cursor=0 -> MUST be blocked with HTTP 402!
	freeriderSigner, _ := nwallet.NewEphemeralMarketSigner()
	pub, tsStr, nonce, sig, err := discovery.SignEgressAuthHeaders(freeriderSigner, "hub_sync", spine.ts.URL, 0, "")
	if err != nil {
		t.Fatal(err)
	}
	frReq, _ := http.NewRequestWithContext(ctx, http.MethodGet, spine.ts.URL+"/sync?cursor=0", nil)
	frReq.Header.Set("X-Nektar-Pub", pub)
	frReq.Header.Set("X-Nektar-Ts", tsStr)
	frReq.Header.Set("X-Nektar-Nonce", nonce)
	frReq.Header.Set("X-Nektar-Sig", sig)
	frResp, err := http.DefaultClient.Do(frReq)
	if err != nil {
		t.Fatal(err)
	}
	frResp.Body.Close()
	if frResp.StatusCode != http.StatusPaymentRequired {
		t.Fatalf("expected Free-Rider to receive HTTP 402 on Spine S, got %d", frResp.StatusCode)
	}

	// 5. Verify Free-at-the-Edge + Valve 2 metered egress earnings & Hub wallet balance increase!
	spineEarn, _ := spine.node.Store().FeeEarningsSummary(0)
	if spineEarn.ByActionSats[hub.ActionSubmitWant] != 0 ||
		spineEarn.ByActionSats[hub.ActionSubmitOffer] != 0 ||
		spineEarn.ByActionSats[hub.ActionBboxSend] != 0 {
		t.Fatalf("RFC-004 Free-at-the-Edge violation: expected 0 submit/bbox earnings, got %+v", spineEarn)
	}
	if spineEarn.ByActionSats[hub.ActionEgressTopup] < 10 || spineEarn.TotalEgressDelivered < 2 {
		t.Fatalf("expected metered Valve 2 egress earnings, got %+v", spineEarn)
	}
	if spine.port.BalanceSats() <= spine.startBal {
		t.Fatalf("expected Hub wallet balance to increase (start=%d now=%d)", spine.startBal, spine.port.BalanceSats())
	}
}
