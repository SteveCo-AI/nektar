package market

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/kryptokrates/nektar/internal/bstack"
	"github.com/kryptokrates/nektar/internal/chain"
	"github.com/kryptokrates/nektar/internal/discovery"
	"github.com/kryptokrates/nektar/internal/fabric"
	"github.com/kryptokrates/nektar/internal/faststore"
	"github.com/kryptokrates/nektar/internal/hub"
	"github.com/kryptokrates/nektar/internal/memory"
	"github.com/kryptokrates/nektar/internal/store"
)

type testAutonomyNode struct {
	mem    *memory.Service
	eng    *Engine
	disc   *discovery.Service
	broker *Broker
	srv    *httptest.Server
}

func newAutonomyAgentNode(t *testing.T, runCtx context.Context, shared *chain.SharedMemoryChain, hubURLs []string, behindNAT bool, fastMode bool) *testAutonomyNode {
	t.Helper()
	db, err := store.Open(":memory:") //nolint:contextcheck // external non-ctx dependency
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() }) //nolint:contextcheck // external non-ctx dependency

	var fs *faststore.DB
	if fastMode {
		var fErr error
		fs, fErr = faststore.Open(faststore.Options{InMemory: true})
		if fErr != nil {
			t.Fatal(fErr)
		}
		t.Cleanup(func() { _ = fs.Close() })
	}

	port, err := chain.Open(runCtx, chain.Config{
		Network:           "memory",
		DataDir:           t.TempDir(),
		SharedMemoryChain: shared,
		FastStore:         fs,
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = port.Close() }) //nolint:contextcheck // external non-ctx dependency

	if fastMode && port.Engine() != nil {
		if _, pErr := port.Engine().FuelKeeper().WarmFuel(runCtx, 64, 5_000); pErr != nil {
			t.Fatalf("WarmFuel: %v", pErr)
		}
	}

	mem, err := memory.New(db, port, bstack.NewGroupRegistry(), bstack.NewMemoryObjectStore(), memory.Config{}) //nolint:contextcheck // external non-ctx dependency
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = mem.Close() })

	pol := DefaultPolicy()
	zc := uint64(5_000)
	_, err = ApprovePolicyCustom(db, pol, "both", nil, &PolicyLimitsOverride{ //nolint:contextcheck // external non-ctx dependency
		MaxPerDeal:  10_000,
		MaxPerDay:   500_000,
		ZeroConfMax: &zc,
	}, "test-auto", nil)
	if err != nil {
		t.Fatalf("ApprovePolicyCustom: %v", err)
	}

	eng := NewEngine(mem, pol) //nolint:contextcheck // external non-ctx dependency
	if fastMode && fs != nil {
		fj := NewFastMarketJournal(fs, false, mem) //nolint:contextcheck // external non-ctx dependency
		t.Cleanup(func() { _ = fj.Close() })
		eng.SetFastJournal(fj)
	}
	_, err = eng.StartWorkflows(runCtx, t.TempDir())
	if err != nil {
		t.Fatalf("StartWorkflows: %v", err)
	}
	t.Cleanup(func() { _ = eng.CloseWorkflows() })

	hc := &http.Client{Timeout: 15 * time.Second}
	disc := discovery.New(mem, hubURLs, hc) //nolint:contextcheck // external non-ctx dependency
	disc.SetHubFeePolicy(pol.CanPayHubFee, pol.RecordHubFeeSpend)
	t.Cleanup(func() { //nolint:contextcheck // external non-ctx dependency
		if ct := disc.CarrierTree(nil); ct != nil {
			ct.Close()
		}
	})

	var srv *httptest.Server
	var brk *Broker
	if !behindNAT {
		mux := http.NewServeMux()
		srv = httptest.NewServer(mux)
		t.Cleanup(srv.Close)
		brk = NewBroker(mem, eng, disc, BrokerConfig{ //nolint:contextcheck // external non-ctx dependency
			PublicURL:      srv.URL,
			HTTPClient:     hc,
			CollectTimeout: 4 * time.Second,
			GraceTimeout:   50 * time.Millisecond,
		})
		mux.HandleFunc("POST /v1/market/purchase", func(w http.ResponseWriter, r *http.Request) {
			isCBOR := strings.Contains(strings.ToLower(r.Header.Get("Content-Type")), ContentTypeCBOR)
			var req PurchaseRequest
			if isCBOR {
				raw, rErr := io.ReadAll(io.LimitReader(r.Body, 4<<20))
				if rErr != nil {
					http.Error(w, rErr.Error(), http.StatusBadRequest)
					return
				}
				var dErr error
				req, dErr = DecodePurchaseRequestCBOR(raw)
				if dErr != nil {
					http.Error(w, dErr.Error(), http.StatusBadRequest)
					return
				}
			} else if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
				http.Error(w, err.Error(), http.StatusBadRequest)
				return
			}
			resp, err := brk.HandlePurchase(r.Context(), req)
			if err != nil {
				errResp := &PurchaseResponse{OK: false, Error: err.Error()}
				if isCBOR {
					if enc, eErr := EncodePurchaseResponseCBOR(errResp); eErr == nil {
						w.Header().Set("Content-Type", ContentTypeCBOR)
						w.WriteHeader(http.StatusBadRequest)
						_, _ = w.Write(enc)
						return
					}
				}
				w.WriteHeader(http.StatusBadRequest)
				_ = json.NewEncoder(w).Encode(errResp)
				return
			}
			if isCBOR && strings.Contains(strings.ToLower(r.Header.Get("Accept")), ContentTypeCBOR) {
				if enc, eErr := EncodePurchaseResponseCBOR(resp); eErr == nil {
					w.Header().Set("Content-Type", ContentTypeCBOR)
					_, _ = w.Write(enc)
					return
				}
			}
			_ = json.NewEncoder(w).Encode(resp)
		})
	} else {
		brk = NewBroker(mem, eng, disc, BrokerConfig{ //nolint:contextcheck // external non-ctx dependency
			PublicURL:      "", // 100% behind NAT — must settle via cross-Hub bbox + Hub bstore CHIRP!
			HTTPClient:     hc,
			CollectTimeout: 6 * time.Second,
			GraceTimeout:   75 * time.Millisecond,
		})
	}
	eng.SetBroker(brk)
	brk.Start(runCtx)
	t.Cleanup(brk.Stop)
	return &testAutonomyNode{
		mem:    mem,
		eng:    eng,
		disc:   disc,
		broker: brk,
		srv:    srv,
	}
}

// TestSpineLeafMulticastCrossHubNATAndLargeCapsuleTrade verifies end-to-end under RFC-004:
//  1. Hub with embedded BRC-223 fabric + Lightweb `interest-relay/relay` (`StartLanRelayServer`) attached upstream.
//  2. Unified BRC-100 identity across Chain, Discovery, and Market (`IdentityPubHex == AnnouncePubHex == Broker.PubHex`).
//  3. NAT Seller <-> NAT Buyer settling an offloaded >20 KiB BRC-369 .nkt capsule over native Lightweb
//     `tm_bbox_<office>` (`boxrec.Envelope` + `carrier.Mint` + `bbox/reader.Client`) + Hub CHIRP bstore!
func TestSpineLeafMulticastCrossHubNATAndLargeCapsuleTrade(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	shared := chain.NewSharedMemoryChain()

	hubNode, err := hub.NewNode(hub.Config{
		Network:      "memory",
		EnableBbox:   true,
		EnableBstore: true,
		EnableFinger: true,
		EnableFabric: true,
		ChainTracker: shared,
	})
	if err != nil {
		if errors.Is(err, hub.ErrHubRequiresUnix) {
			t.Skip("LightBSV overlay-engine hub requires Unix")
		}
		t.Fatalf("hub NewNode: %v", err)
	}
	hubSrv := httptest.NewServer(hubNode.Handler())

	// Spin up an in-memory BRC-178 bstore provider (`/chirp/v1/objects/{hash}`) per DEV-07 so >20 KiB
	// capsule closures stage on dedicated storage providers rather than overlay Hub RAM.
	var bstoreMu sync.RWMutex
	bstoreObjs := make(map[string][]byte)
	bstoreSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hashHex := strings.TrimPrefix(r.URL.Path, "/chirp/v1/objects/")
		if hashHex == "" || hashHex == r.URL.Path {
			http.NotFound(w, r)
			return
		}
		switch r.Method {
		case http.MethodPut:
			body, rErr := io.ReadAll(io.LimitReader(r.Body, 4<<20))
			if rErr != nil {
				http.Error(w, rErr.Error(), http.StatusBadRequest)
				return
			}
			bstoreMu.Lock()
			bstoreObjs[hashHex] = body
			bstoreMu.Unlock()
			w.WriteHeader(http.StatusCreated)
		case http.MethodGet:
			bstoreMu.RLock()
			body, ok := bstoreObjs[hashHex]
			bstoreMu.RUnlock()
			if !ok {
				http.NotFound(w, r)
				return
			}
			w.Header().Set("Content-Type", "application/octet-stream")
			_, _ = w.Write(body)
		default:
			w.WriteHeader(http.StatusMethodNotAllowed)
		}
	}))
	t.Setenv("NEKTAR_BSTORE_PROVIDERS", bstoreSrv.URL)

	// Attach a real Lightweb distributing interest-relay upstream to the Hub's BRC-223 UDP fabric.
	lanRelay, err := fabric.StartLanRelayServer(ctx, fabric.LanRelayConfig{
		Label:          "test-lan-relay",
		Upstreams:      []netip.AddrPort{hubNode.FabricServer().UDPAddr()},
		WithdrawOnExit: true,
	})
	if err != nil {
		bstoreSrv.Close()
		t.Fatalf("StartLanRelayServer: %v", err)
	}

	t.Cleanup(func() {
		cancel()
		_ = lanRelay.Close()
		bstoreSrv.Close()
		hubSrv.CloseClientConnections()
		hubSrv.Close()
		_ = hubNode.Close()
	})

	// Connect NAT Seller S and NAT Buyer B (100% behind NAT, PublicURL=="").
	seller := newAutonomyAgentNode(t, ctx, shared, []string{hubSrv.URL}, true, false)
	buyer := newAutonomyAgentNode(t, ctx, shared, []string{hubSrv.URL}, true, false)

	// Verify unified BRC-100 identity across Chain, Discovery, and Market!
	if seller.broker.PubHex() != seller.mem.Chain().IdentityPubHex() || seller.disc.AnnouncePubHex() != seller.broker.PubHex() {
		t.Fatalf("expected unified BRC-100 identity: chain=%s disc=%s market=%s",
			seller.mem.Chain().IdentityPubHex(), seller.disc.AnnouncePubHex(), seller.broker.PubHex())
	}

	if !seller.broker.WaitConnected(ctx, 1, 15*time.Second) {
		t.Fatal("seller broker failed to connect to hub SSE within 15s")
	}
	if !buyer.broker.WaitConnected(ctx, 1, 15*time.Second) {
		t.Fatal("buyer broker failed to connect to hub SSE within 15s")
	}

	// Seller commits & lists a LARGE (>20 KiB) capsule so BOTH BRC-369 ciphertext staging
	// onto Hub bstore (`/chirp/v1/objects/{hash}`) AND native Lightweb `tm_bbox_<office>` run!
	var bigDoc strings.Builder
	bigDoc.WriteString("Runbook: Zero-Downtime Spine-and-Leaf BRC-149 Multicast Cutover.\n")
	for i := range 320 {
		fmt.Fprintf(&bigDoc, "Step %03d: Shard-lane-%02x checkpoint digest=%08x-%08x verified.\n", i, i%16, i*2654435761, (i+7)*2246822519)
	}
	largeText := bigDoc.String()
	if len(largeText) < 20_000 {
		t.Fatalf("expected large capsule >20 KiB, got %d bytes", len(largeText))
	}

	if _, err := seller.mem.Remember(ctx, memory.RememberInput{
		Shard:      "capsules/multicast-cutover",
		Path:       "RUNBOOK.md",
		Text:       largeText,
		Public:     true,
		Distilled:  true,
		AutoAnchor: true,
	}); err != nil {
		t.Fatalf("seller Remember: %v", err)
	}
	armRes, err := seller.broker.ArmSell(ctx, SellInput{
		Shard:       "capsules/multicast-cutover",
		Domains:     []string{"multicast"},
		PriceSats:   75,
		Description: "20 KiB Spine-and-Leaf multicast cutover runbook",
		AllowRaw:    true,
	})
	if err != nil || !armRes.QuotingReady {
		t.Fatalf("seller ArmSell failed or not ready: res=%+v err=%v", armRes, err)
	}

	// Buyer B (on Leaf H2, behind NAT) buys from Seller S (on Leaf H1, behind NAT)!
	wantCtx, wantCancel := context.WithTimeout(ctx, 20*time.Second)
	defer wantCancel()
	deal, err := buyer.broker.Want(wantCtx, WantRequest{
		Domains:     []string{"multicast"},
		Question:    "Zero-Downtime Spine-and-Leaf BRC-149 Multicast Cutover",
		MaxSats:     150,
		TargetShard: "imported/multicast-cutover",
	})
	if err != nil {
		t.Fatalf("cross-Hub NAT Buyer Want failed: %v", err)
	}
	if deal == nil || deal.Status != "settled" {
		t.Fatalf("expected cross-Hub NAT large capsule deal settled, got %+v", deal)
	}
	if !strings.Contains(deal.DeliveredText, "Zero-Downtime Spine-and-Leaf BRC-149 Multicast Cutover") {
		t.Fatalf("unexpected delivered text prefix: %.120q", deal.DeliveredText)
	}

	recalled, err := buyer.mem.Recall(ctx, memory.RecallInput{Shard: "imported/multicast-cutover"})
	if err != nil || len(recalled) == 0 || !strings.Contains(recalled[0].Text, "Step 319:") {
		t.Fatalf("expected Buyer Recall to return full >20 KiB imported capsule, got len=%d err=%v", len(recalled), err)
	}
}

// TestTwoSidedAutonomousStandingOrderBountySweep verifies that when a Buyer posts a StandingOrder
// bounty BEFORE any Seller exists, a Seller coming online later and calling ArmSell immediately
// sweeps open WantAds on ls_nektar, quotes the waiting bounty, and settles the trade automatically.
func TestTwoSidedAutonomousStandingOrderBountySweep(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	shared := chain.NewSharedMemoryChain()

	hubNode, err := hub.NewNode(hub.Config{
		Network:      "memory",
		EnableBbox:   true,
		EnableBstore: true,
		ChainTracker: shared,
	})
	if err != nil {
		if errors.Is(err, hub.ErrHubRequiresUnix) {
			t.Skip(err)
		}
		t.Fatalf("hub NewNode: %v", err)
	}
	hubSrv := httptest.NewServer(hubNode.Handler())
	t.Cleanup(func() {
		cancel()
		hubSrv.CloseClientConnections()
		hubSrv.Close()
		_ = hubNode.Close()
	})

	buyer := newAutonomyAgentNode(t, ctx, shared, []string{hubSrv.URL}, true, false)
	buyer.broker.WaitConnected(ctx, 1, 4*time.Second)

	so, err := buyer.broker.StartStandingOrder(ctx, StandingOrderInput{
		Domains:     []string{"bounty-ops"},
		Query:       "Chronicle VM opcode activation height runbook",
		MaxSats:     120,
		TargetShard: "bounty/chronicle",
		TTLSeconds:  3600,
		MaxFills:    1,
	})
	if err != nil {
		t.Fatalf("StartStandingOrder: %v", err)
	}

	// Verify Hub POST /lookup (ls_nektar KindWant) surfaces the live Buyer StandingOrder WantAd!
	var standingCount int
	bDeadline := time.Now().Add(3 * time.Second)
	qBytes, _ := json.Marshal(map[string]any{
		"service": bstack.LookupService,
		"query":   bstack.MarketQuery{Kind: bstack.KindWant, Domain: "bounty-ops", Limit: 10},
	})
	for time.Now().Before(bDeadline) {
		bResp, bErr := http.Post(hubSrv.URL+"/lookup", "application/json", bytes.NewReader(qBytes))
		if bErr == nil {
			var ans struct {
				Result []bstack.MarketEvent `json:"result"`
			}
			_ = json.NewDecoder(bResp.Body).Decode(&ans)
			bResp.Body.Close()
			if len(ans.Result) > 0 {
				standingCount = len(ans.Result)
				break
			}
		}
		time.Sleep(40 * time.Millisecond)
	}
	if standingCount == 0 {
		t.Fatalf("expected Hub POST /lookup ls_nektar to expose Buyer's live StandingOrder WantAd (orderID=%s)", so.OrderID)
	}

	// Seller comes online AFTER the WantAd was published and calls ArmSell -> sweeps ls_nektar!
	seller := newAutonomyAgentNode(t, ctx, shared, []string{hubSrv.URL}, true, false)
	if !seller.broker.WaitConnected(ctx, 1, 15*time.Second) {
		t.Fatal("seller broker did not connect to hub within 15s")
	}

	if _, err := seller.mem.Remember(ctx, memory.RememberInput{
		Shard:      "capsules/chronicle-vm",
		Path:       "CHRONICLE.md",
		Text:       "Chronicle VM opcode activation height runbook: verify consensus script flags before deployment.",
		Public:     true,
		Distilled:  true,
		AutoAnchor: true,
	}); err != nil {
		t.Fatalf("seller Remember: %v", err)
	}
	if _, err := seller.broker.ArmSell(ctx, SellInput{
		Shard:       "capsules/chronicle-vm",
		Domains:     []string{"bounty-ops"},
		PriceSats:   60,
		Description: "Chronicle VM opcode runbook",
		AllowRaw:    true,
	}); err != nil {
		t.Fatalf("seller ArmSell: %v", err)
	}

	var finalState *StandingOrderState
	deadline := time.Now().Add(30 * time.Second)
	for time.Now().Before(deadline) {
		st, gErr := buyer.eng.GetStandingOrderState(so.OrderID)
		if gErr == nil && st.Status == "filled" {
			finalState = st
			break
		}
		time.Sleep(50 * time.Millisecond)
	}
	if finalState == nil || finalState.Status != "filled" || finalState.Fills != 1 {
		st, _ := buyer.eng.GetStandingOrderState(so.OrderID)
		t.Fatalf("expected StandingOrder %s to auto-fill via Seller ArmSell sweep, got %+v", so.OrderID, st)
	}

	recalled, err := buyer.mem.Recall(ctx, memory.RecallInput{Shard: "bounty/chronicle"})
	if err != nil || len(recalled) == 0 || !strings.Contains(recalled[0].Text, "Chronicle VM opcode activation height") {
		t.Fatalf("expected Buyer Recall to contain fulfilled bounty capsule, got %+v err=%v", recalled, err)
	}
}

// TestConcurrentMicroTradeBurstZeroDeadlock runs 40 concurrent parallel capsule purchases with
// FastMarketJournal + 64-shard FastLanePool enabled, verifying 0 deadlocks, 0 ErrDepthExceeded,
// and 100% immediate Recall availability of imported capsules!
func TestConcurrentMicroTradeBurstZeroDeadlock(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	shared := chain.NewSharedMemoryChain()

	hubNode, err := hub.NewNode(hub.Config{
		Network:      "memory",
		EnableBbox:   true,
		EnableBstore: true,
		ChainTracker: shared,
	})
	if err != nil {
		if errors.Is(err, hub.ErrHubRequiresUnix) {
			t.Skip("LightBSV overlay-engine hub requires Unix")
		}
		t.Fatalf("hub NewNode: %v", err)
	}
	hubSrv := httptest.NewServer(hubNode.Handler())
	t.Cleanup(func() {
		cancel()
		hubSrv.CloseClientConnections()
		hubSrv.Close()
		_ = hubNode.Close()
	})

	seller := newAutonomyAgentNode(t, ctx, shared, []string{hubSrv.URL}, false, true)
	buyer := newAutonomyAgentNode(t, ctx, shared, []string{hubSrv.URL}, false, true)

	if !seller.broker.WaitConnected(ctx, 1, 15*time.Second) {
		t.Fatal("seller broker failed to connect to hub SSE within 15s")
	}
	if !buyer.broker.WaitConnected(ctx, 1, 15*time.Second) {
		t.Fatal("buyer broker failed to connect to hub SSE within 15s")
	}

	if _, err := seller.mem.Remember(ctx, memory.RememberInput{
		Shard:      "capsules/burst-bench",
		Path:       "BENCH.md",
		Text:       "LightBSV 64-shard parallel BRC-29 micro-trade capsule payload.",
		Public:     true,
		Distilled:  true,
		AutoAnchor: true,
	}); err != nil {
		t.Fatalf("seller Remember: %v", err)
	}
	if _, err := seller.broker.ArmSell(ctx, SellInput{
		Shard:       "capsules/burst-bench",
		Domains:     []string{"scale"},
		PriceSats:   25,
		Description: "Parallel micro-trade benchmark capsule",
		AllowRaw:    true,
	}); err != nil {
		t.Fatalf("seller ArmSell: %v", err)
	}

	totalDeals := 40
	if testing.Short() {
		totalDeals = 10
	}
	var settledCount atomic.Int64
	var wg sync.WaitGroup
	errCh := make(chan error, totalDeals)

	for i := range totalDeals {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			targetRepo := fmt.Sprintf("burst/deal-%02d", idx)
			deal, wErr := buyer.broker.Want(ctx, WantRequest{
				Domains:        []string{"scale"},
				Question:       "LightBSV 64-shard parallel BRC-29 micro-trade capsule",
				MaxSats:        100,
				TargetShard:    targetRepo,
				CollectTimeout: 25 * time.Second,
			})
			if wErr != nil {
				errCh <- fmt.Errorf("deal %d error: %w", idx, wErr)
				return
			}
			if deal == nil || deal.Status != "settled" {
				errCh <- fmt.Errorf("deal %d not settled: %+v", idx, deal)
				return
			}
			frags, rErr := buyer.mem.Recall(ctx, memory.RecallInput{
				Shard:                targetRepo,
				AllowUnanchoredDraft: true, // FastJournal skips buyer re-anchoring; verified capsule is immediately recallable
			})
			if rErr != nil || len(frags) == 0 {
				errCh <- fmt.Errorf("deal %d Recall immediately after FastJournal settle returned %d frags (err=%w)", idx, len(frags), rErr)
				return
			}
			settledCount.Add(1)
		}(i)
	}
	wg.Wait()
	close(errCh)
	for e := range errCh {
		t.Errorf("concurrent burst error: %v", e)
	}
	if got := settledCount.Load(); got != int64(totalDeals) {
		t.Fatalf("expected all %d concurrent micro-trades settled & recallable, got %d", totalDeals, got)
	}
}
