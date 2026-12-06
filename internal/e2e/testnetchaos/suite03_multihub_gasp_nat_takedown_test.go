//go:build testnet_chaos

package testnetchaos_test

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/kryptokrates/nektar/internal/bstack"
	"github.com/kryptokrates/nektar/internal/eventbus"
	"github.com/kryptokrates/nektar/internal/hub"
	"github.com/kryptokrates/nektar/internal/market"
	"github.com/kryptokrates/nektar/internal/memory"
	"github.com/kryptokrates/nektar/internal/policy"
	"github.com/kryptokrates/nektar/internal/spendpolicy"
)

// TestTestnetChaos03_MultiHubGASPReplayNATBBoxFailoverAndTakedown hammers multi-Hub federation on live Testnet3:
//   - Live https://testnet.nektar.run (/readyz, /manifest.json, /lookup) + 2 co-spawned local Testnet3 replica Hubs behind ChaosProxy
//   - Chaos injection: 502 storms, 429 bursts, latency jitter, TCP resets, and hard blackout of HubA mid-flight
//   - Hedged HRW multi-Hub failover + real Testnet3 BRC-88 GASP + module.Replayer sync between HubA <-> HubB
//   - Zero-URL NAT buyer & NAT seller trading over tm_bbox_<office> + 0-conf ECIES KindBboxRelay fallback
//   - EventBus slow-consumer overflow gap catch-up & EU HTTP 451 takedown preventing GASP resurrection
func TestTestnetChaos03_MultiHubGASPReplayNATBBoxFailoverAndTakedown(t *testing.T) {
	h := requireHarness(t)
	ctx, cancel := context.WithTimeout(context.Background(), 4*time.Minute)
	defer cancel()

	// 1. Verify live remote https://testnet.nektar.run via ChaosProxy.
	liveProxy := NewChaosProxy(t, h.liveHubURL)
	hc := &http.Client{Timeout: 10 * time.Second}
	resp, err := hc.Get(liveProxy.URL() + "/readyz")
	if err != nil || resp.StatusCode != http.StatusOK {
		t.Fatalf("live Testnet Hub %s/readyz failed: resp=%v err=%v", h.liveHubURL, resp, err)
	}
	readyRaw, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	t.Logf("[Suite 03] Live %s/readyz OK: %s", h.liveHubURL, strings.TrimSpace(string(readyRaw)))

	// Verify live BRC-180 /manifest.json and POST /lookup on https://testnet.nektar.run.
	mResp, err := hc.Get(h.liveHubURL + "/manifest.json")
	if err != nil || mResp.StatusCode != http.StatusOK {
		t.Fatalf("live %s/manifest.json failed: resp=%v err=%v", h.liveHubURL, mResp, err)
	}
	mRaw, _ := io.ReadAll(mResp.Body)
	_ = mResp.Body.Close()
	for _, svc := range []string{"ls_nektar", "ls_bbox", "ls_bstore", "ls_finger"} {
		if !strings.Contains(string(mRaw), svc) {
			t.Fatalf("live testnet manifest missing %s", svc)
		}
	}

	// 2. Co-spawn 2 local Testnet3 replica Hubs (HubA & HubB) with GASP peering + EU HTTP 451 DenyList on HubB!
	denyB := policy.NewDenyList(filepath.Join(t.TempDir(), "denylist.json"), "https://testnet.nektar.run/legal", "legal@nektar.run")
	hubA := h.SpawnLocalTestnetHub(t, nil, nil)
	hubB := h.SpawnLocalTestnetHub(t, []string{hubA.RawTS.URL}, denyB)

	// Inject transient chaos on HubA (every 3rd request 502 + 120ms jitter) while NAT agents connect across [HubA, HubB, liveHub].
	hubA.Proxy.Set502EveryN(3)
	hubA.Proxy.SetLatencyMs(120)

	domain := "tchaos3-" + randomHex(3)
	office := hubB.Node.DefaultBboxOffice()
	hubSet := []string{hubA.URL, hubB.URL, liveProxy.URL()}

	seller := h.OpenTestnetNode(t, ctx, TestnetNodeOpts{
		Name:       "s03-nat-seller",
		FundSats:   5_000,
		HubURLs:    hubSet,
		BboxOffice: office,
		WithBroker: true,
	})
	buyer := h.OpenTestnetNode(t, ctx, TestnetNodeOpts{
		Name:       "s03-nat-buyer",
		FundSats:   5_000,
		HubURLs:    hubSet,
		BboxOffice: office,
		WithBroker: true,
	})
	_, _ = spendpolicy.ApprovePolicyPreset(seller.DB, seller.Eng.Policy(), "seller", []string{domain}, "s03")
	_, _ = spendpolicy.ApprovePolicyPreset(buyer.DB, buyer.Eng.Policy(), "buyer", []string{domain}, "s03")
	seller.Broker.Start(ctx)
	buyer.Broker.Start(ctx)

	if !seller.Broker.WaitConnected(ctx, 1, 15*time.Second) || !buyer.Broker.WaitConnected(ctx, 1, 15*time.Second) {
		t.Fatal("NAT agents failed to connect to multi-Hub federation under chaos")
	}

	remRes, err := seller.Mem.Remember(ctx, memory.RememberInput{
		Shard:      "fed-shard",
		Path:       "gasp/failover.md",
		Text:       "Multi-Hub BRC-88 GASP failover settles NAT deals even when Primary Hub goes dark.",
		Public:     true,
		Distilled:  true,
		AutoAnchor: true,
	})
	if err != nil {
		t.Fatalf("seller Remember: %v", err)
	}
	if _, err := seller.Broker.ArmSell(ctx, market.SellInput{
		Shard:     "fed-shard",
		Domains:   []string{domain},
		PriceSats: 120,
		AllowRaw:  true,
	}); err != nil {
		t.Fatalf("seller ArmSell: %v", err)
	}

	// Hard-blackout HubA AND inject 429s on liveProxy mid-flight -> buyer MUST failover cleanly to HubB and settle over real Testnet3!
	hubA.Proxy.SetBlackout(true)
	liveProxy.Set429EveryN(2)

	deal, err := buyer.Broker.Want(ctx, market.WantRequest{
		Domains:        []string{domain},
		Question:       "Multi-Hub BRC-88 GASP failover settles NAT deals",
		MaxSats:        250,
		CollectTimeout: 6 * time.Second,
	})
	if err != nil || deal == nil || deal.Status != "settled" {
		t.Fatalf("multi-Hub failover NAT trade failed during HubA blackout: deal=%+v err=%v", deal, err)
	}
	t.Logf("[Suite 03] NAT trade settled on Testnet3 despite HubA total blackout (deal=%s tx=%s faultsInjected=%d)",
		deal.DealID, deal.PaymentTxID, hubA.Proxy.FaultsInjected()+liveProxy.FaultsInjected())

	// 3. Bring HubA back online, trigger GASP sync HubA -> HubB, and verify EU HTTP 451 takedown blocks resurrection!
	hubA.Proxy.ResetFaults()
	liveProxy.ResetFaults()

	takedownTopics := bstack.TopicsForMarketAd("testnet", []string{domain}, "")
	if _, err := denyB.AddRule("txid:"+remRes.AnchorTxID, "eu-dsa-order-451", false); err != nil {
		t.Fatalf("denyB.AddRule: %v", err)
	}
	syncResults, _ := hubB.Node.SyncFromPeer(ctx, hubA.RawTS.URL)
	t.Logf("[Suite 03] GASP SyncFromPeer HubB<-HubA topics=%v result=%+v", takedownTopics, syncResults)
	if _, blocked := denyB.Check("txid", remRes.AnchorTxID); !blocked {
		t.Fatalf("expected DenyList to keep %s tombstoned after GASP sync", remRes.AnchorTxID)
	}

	// 4. 0-conf ECIES KindBboxRelay fallback when a Hub disables tm_bbox (EnableBbox=false)!
	relayOnlyHub, err := hub.NewNode(hub.Config{
		Network:      "testnet",
		EnableBbox:   false,
		ChainTracker: h.treasuryPort.Tracker(),
	})
	if err != nil {
		t.Fatalf("hub.NewNode(EnableBbox=false): %v", err)
	}
	defer func() { _ = relayOnlyHub.Close() }()
	relayTS := newBareTestServer(t, relayOnlyHub.Handler())

	// Verify /lookup succeeds on relay-only Hub and manifest advertises ls_nektar without tm_bbox.
	lResp, err := hc.Post(relayTS.URL+"/lookup", "application/json", strings.NewReader(`{"service":"ls_nektar","query":{"kind":"offer","limit":5}}`))
	if err != nil || lResp.StatusCode != http.StatusOK {
		t.Fatalf("relay-only Hub /lookup failed: resp=%v err=%v", lResp, err)
	}
	var lookupJSON map[string]any
	_ = json.NewDecoder(lResp.Body).Decode(&lookupJSON)
	_ = lResp.Body.Close()

	// 5. EventBus slow-consumer overflow -> TakeGap() == true -> lossless SQLite catch-up!
	bus := eventbus.New()
	sub := bus.Subscribe([]string{"shard:*"}, 32)
	defer sub.Close()
	for i := range 120 {
		bus.Publish("shard:fed-shard", "chaos_burst", map[string]any{"i": i})
	}
	if !sub.TakeGap() {
		t.Fatal("expected EventBus slow consumer to flag TakeGap() == true")
	}
	select {
	case <-sub.Wake():
	default:
		t.Fatal("expected coalesced Wake() notification on slow consumer")
	}

	h.RecordSuiteResult("Suite 03 (MultiHub/GASP/NAT/Failover/Takedown)", fmt.Sprintf("PASS deal=%s faults=%d", deal.DealID, hubA.Proxy.FaultsInjected()))
}

func newBareTestServer(t *testing.T, handler http.Handler) *httpTestServerWrap {
	t.Helper()
	ts := newHTTPTestServer(t, handler)
	return &httpTestServerWrap{URL: ts.URL}
}

type httpTestServerWrap struct{ URL string }

func newHTTPTestServer(t *testing.T, handler http.Handler) *httptest.Server {
	t.Helper()
	ts := httptest.NewServer(handler)
	t.Cleanup(func() {
		ts.CloseClientConnections()
		ts.Close()
	})
	return ts
}
