package market

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	ec "github.com/bsv-blockchain/go-sdk/primitives/ec"

	"github.com/kryptokrates/nektar/internal/bstack"
	"github.com/kryptokrates/nektar/internal/chain"
	"github.com/kryptokrates/nektar/internal/fabric"
	"github.com/kryptokrates/nektar/internal/hub"
	"github.com/kryptokrates/nektar/internal/memory"
)

func TestRFC004_ElectedPlaneTopicsExcludes16NibbleFirehose(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	shared := chain.NewSharedMemoryChain()

	var hosts []string
	hubNode, err := hub.NewNode(hub.Config{Network: "memory", EnableBbox: true, EnableFabric: true, ChainTracker: shared})
	if err != nil && !errors.Is(err, hub.ErrHubRequiresUnix) {
		t.Fatal(err)
	}
	if hubNode != nil {
		hubSrv := httptest.NewServer(hubNode.Handler())
		hosts = []string{hubSrv.URL}
		t.Cleanup(func() {
			cancel()
			hubSrv.CloseClientConnections()
			hubSrv.Close()
			_ = hubNode.Close()
		})
	}

	node := newAutonomyAgentNode(t, ctx, shared, hosts, true, false)

	firehose := bstack.MarketTopics("memory")
	initial := node.broker.electedPlaneTopics()
	for _, fh := range firehose {
		if slices.Contains(initial, fh) {
			t.Fatalf("RFC-004 violation: idle electedPlaneTopics() subscribed to unrelated nibble lane %q, got %v", fh, initial)
		}
	}

	// Arming a listing for domain "photonics" dynamically adds tm_nektar_reg_dom_photonics (and only its owning lane, never the 16-nibble firehose).
	if _, err := node.mem.Remember(ctx, memory.RememberInput{
		Shard:      "capsules/photonics",
		Text:       "Silicon photonics ring modulator waveguide loss is 0.8 dB/cm.",
		Public:     true,
		Distilled:  true,
		AutoAnchor: true,
	}); err != nil {
		t.Fatal(err)
	}
	armRes, err := node.broker.ArmSell(ctx, SellInput{
		Shard:     "capsules/photonics",
		Domains:   []string{"photonics"},
		PriceSats: 40,
		AllowRaw:  true,
	})
	if err != nil {
		t.Fatal(err)
	}
	after := node.broker.electedPlaneTopics()
	wantLanes := make(map[string]bool, len(armRes.Domains))
	for _, d := range armRes.Domains {
		wantLanes[bstack.LaneOf("memory", d)] = true
	}
	wantLane := bstack.LaneOf("memory", "photonics")
	if !slices.Contains(after, wantLane) {
		t.Fatalf("expected electedPlaneTopics() to include owning static shard lane %s after ArmSell, got %v", wantLane, after)
	}
	for _, fh := range firehose {
		if !wantLanes[fh] && slices.Contains(after, fh) {
			t.Fatalf("RFC-004 violation: electedPlaneTopics() subscribed to unrelated nibble lane %q after ArmSell: %v", fh, after)
		}
	}
}

// TestDEV03_PublicOneTopicDoorDeliversStaticShardLanes verifies Gate G3 (Paper 006 §4.1 & Paper 008 §5.1):
// topicsForMarketAd maps domains deterministically to static a..p shard lanes (with the primary domain's lane at index 0),
// and SubmitTopicBEEF emits per-topic chunks against a simulated 1-topic-ceiling open 1BSV door so every shard lane is routed.
func TestDEV03_PublicOneTopicDoorDeliversStaticShardLanes(t *testing.T) {
	ontHex := strings.Repeat("ab", 32)
	topics := topicsForMarketAd("main", []string{"photonics", "optics"}, ontHex)
	wantLane1 := bstack.LaneOf("main", "photonics")
	wantLane2 := bstack.LaneOf("main", "optics")
	if len(topics) == 0 || topics[0] != wantLane1 || !slices.Contains(topics, wantLane2) {
		t.Fatalf("expected static shard lanes starting with %s and containing %s, got %v", wantLane1, wantLane2, topics)
	}

	// Simulate an open 1BSV bridge door that ONLY delivers topics[0] of each POST /submit!
	var mu sync.Mutex
	var delivered []string
	openDoor := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var hdrTopics []string
		if err := json.Unmarshal([]byte(r.Header.Get("X-Topics")), &hdrTopics); err != nil || len(hdrTopics) == 0 {
			http.Error(w, "bad X-Topics", http.StatusBadRequest)
			return
		}
		mu.Lock()
		delivered = append(delivered, hdrTopics[0]) // Open 1BSV door delivers strictly index 0!
		mu.Unlock()
		w.WriteHeader(http.StatusOK)
	}))
	defer openDoor.Close()

	t.Setenv("NEKTAR_HUB_TRANSPORT", "plane")
	t.Setenv("NEKTAR_BRIDGE_URL", openDoor.URL)
	t.Setenv("NEKTAR_BRIDGE_AUTH_DOOR", "")
	t.Setenv("NEKTAR_PLANE_DOOR_TOPICS", "")

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	shared := chain.NewSharedMemoryChain()
	node := newAutonomyAgentNode(t, ctx, shared, nil, true, false)

	n, err := node.disc.SubmitTopicBEEF(ctx, "submit:want", nil, []byte{0x01, 0x00, 0xBE, 0xEF}, topics)
	if err != nil || n != 1 {
		t.Fatalf("SubmitTopicBEEF via open 1-topic door failed: n=%d err=%v", n, err)
	}
	mu.Lock()
	got := append([]string(nil), delivered...)
	mu.Unlock()
	for _, want := range topics {
		if !slices.Contains(got, want) {
			t.Fatalf("open 1-topic door missed static shard topic %q; delivered=%v", want, got)
		}
	}
}

// TestDEV05_ZeroSteadyStatePollingWithBRC223Push verifies Gate G4 (Paper 006 §5, Paper 009 §4.3):
//   - An idle agent with 0 listings and 0 wants issues ZERO POST /lookup requests.
//   - Once BRC-223 fabricSub is connected with an active listing, steady-state POST /lookup polling
//     drops strictly to ZERO (no periodic 60ms/500ms/2s/15s timer) while pushed BRC-149 objects arrive.
func TestDEV05_ZeroSteadyStatePollingWithBRC223Push(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	fabSrv, err := fabric.StartHubInterestServer(ctx, fabric.HubConfig{UDPListen: "127.0.0.1:0"})
	if err != nil {
		t.Fatalf("StartHubInterestServer: %v", err)
	}
	defer fabSrv.Close()

	var totalLookupHits atomic.Int64
	stubHub := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/readyz", "/healthz":
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{"status":"ready"}`))
		case "/listTopicManagers":
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"tm_nektar_reg_dom_photonics":{"name":"tm_nektar_reg_dom_photonics"}}`))
		case "/manifest.json":
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"metanet": map[string]any{
					"overlays": map[string]string{"ls_nektar": "http://" + r.Host},
					"brc223":   map[string]string{"udpAddr": fabSrv.UDPAddr().String()},
				},
			})
		case "/lookup":
			totalLookupHits.Add(1)
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"result":[]}`))
		default:
			w.WriteHeader(http.StatusOK)
		}
	}))
	defer stubHub.Close()

	shared := chain.NewSharedMemoryChain()
	node := newAutonomyAgentNode(t, ctx, shared, []string{stubHub.URL}, true, false)
	// Wait until BRC-223 fabricSub attaches and one-time boot discovery completes.
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if node.broker.hasActiveFabricSub() {
			break
		}
		time.Sleep(15 * time.Millisecond)
	}
	if !node.broker.hasActiveFabricSub() {
		t.Fatal("expected Broker to auto-discover and connect BRC-223 fabricSub from /manifest.json")
	}
	time.Sleep(150 * time.Millisecond)
	idleBaseline := totalLookupHits.Load()
	time.Sleep(300 * time.Millisecond)
	if hits := totalLookupHits.Load(); hits != idleBaseline {
		t.Fatalf("DEV-05 violation: idle agent made periodic POST /lookup polls (before=%d after=%d)", idleBaseline, hits)
	}

	// Arm a listing (triggers ONE initial wake/sync), then record steady-state lookupHits and verify ZERO periodic polling!
	if _, err := node.mem.Remember(ctx, memory.RememberInput{
		Shard:      "capsules/photonics",
		Text:       "Silicon photonics ring modulator waveguide loss is 0.8 dB/cm.",
		Public:     true,
		Distilled:  true,
		AutoAnchor: true,
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := node.broker.ArmSell(ctx, SellInput{
		Shard:     "capsules/photonics",
		Domains:   []string{"photonics"},
		PriceSats: 40,
		AllowRaw:  true,
	}); err != nil {
		t.Fatal(err)
	}
	// Let the single ArmSell wake settle.
	time.Sleep(150 * time.Millisecond)
	baselineTotal := totalLookupHits.Load()

	// Wait 400ms (which under the old 60ms/500ms memory polling timer would fire multiple polls!).
	time.Sleep(400 * time.Millisecond)
	if afterTotal := totalLookupHits.Load(); afterTotal != baselineTotal {
		t.Fatalf("DEV-05 violation: steady-state POST /lookup polling occurred while fabricSub is active (before=%d after=%d)", baselineTotal, afterTotal)
	}
}

func TestRFC004_TOFUHandlePinningAndKeyRotation(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	shared := chain.NewSharedMemoryChain()
	node := newAutonomyAgentNode(t, ctx, shared, nil, true, false)

	k1, _ := ec.NewPrivateKey()
	k2, _ := ec.NewPrivateKey()
	pub1 := hex.EncodeToString(k1.PubKey().Compressed())
	pub2 := hex.EncodeToString(k2.PubKey().Compressed())

	// 1. First sight pins handle -> pub1 via bcommon/knownkeys.
	if err := node.disc.VerifyOrPinHandle("alice@nektar.run", pub1, "nektar"); err != nil {
		t.Fatalf("initial TOFU pin failed: %v", err)
	}
	// 2. Unannounced key change to pub2 MUST fail closed!
	if err := node.disc.VerifyOrPinHandle("alice@nektar.run", pub2, "nektar"); err == nil {
		t.Fatal("expected TOFU mismatch error on unannounced key change")
	}
	// 3. Operator-approved RotateHandlePin transitions active key to pub2 cleanly!
	if err := node.disc.RotateHandlePin("alice@nektar.run", pub2, "nektar"); err != nil {
		t.Fatalf("RotateHandlePin failed: %v", err)
	}
	if err := node.disc.VerifyOrPinHandle("alice@nektar.run", pub2, "nektar"); err != nil {
		t.Fatalf("VerifyOrPinHandle after RotateHandlePin failed: %v", err)
	}
	pin, ok := node.disc.GetHandlePin("alice@nektar.run")
	if !ok || !strings.EqualFold(pin.IdentityPubHex, pub2) {
		t.Fatalf("expected active TOFU pin to be pub2, got ok=%v pin=%+v", ok, pin)
	}
}
