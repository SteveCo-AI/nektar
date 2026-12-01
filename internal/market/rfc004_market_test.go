package market

import (
	"context"
	"encoding/hex"
	"errors"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	ec "github.com/bsv-blockchain/go-sdk/primitives/ec"

	"github.com/kryptokrates/nektar/internal/bstack"
	"github.com/kryptokrates/nektar/internal/chain"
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
	if _, err := node.broker.ArmSell(ctx, SellInput{
		Shard:     "capsules/photonics",
		Domains:   []string{"photonics"},
		PriceSats: 40,
		AllowRaw:  true,
	}); err != nil {
		t.Fatal(err)
	}
	after := node.broker.electedPlaneTopics()
	wantDom := bstack.DomainTopic("memory", "photonics")
	if !slices.Contains(after, wantDom) {
		t.Fatalf("expected electedPlaneTopics() to include %s after ArmSell, got %v", wantDom, after)
	}
	allowedLanes := map[string]bool{}
	for _, d := range node.broker.activeListingDomains() {
		if lane := bstack.LaneOf("memory", d); lane != "" {
			allowedLanes[lane] = true
		}
	}
	nibbleCount := 0
	for _, fh := range firehose {
		if slices.Contains(after, fh) {
			nibbleCount++
			if !allowedLanes[fh] {
				t.Fatalf("RFC-004 violation: electedPlaneTopics() subscribed to unrelated nibble lane %q after ArmSell: %v", fh, after)
			}
		}
	}
	if nibbleCount >= len(firehose)/2 {
		t.Fatalf("RFC-004 violation: too many nibble lanes subscribed (%d/%d): %v", nibbleCount, len(firehose), after)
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

func TestRFC004_NativeBboxDealSettlementZeroPolling(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	shared := chain.NewSharedMemoryChain()

	hubNode, err := hub.NewNode(hub.Config{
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
		t.Fatal(err)
	}
	hubSrv := httptest.NewServer(hubNode.Handler())
	t.Cleanup(func() {
		cancel()
		hubSrv.CloseClientConnections()
		hubSrv.Close()
		_ = hubNode.Close()
	})

	// Both Seller and Buyer are behind NAT (PublicURL == ""), so 100% of purchase_beef + reveal_key
	// MUST flow over native Lightweb tm_bbox_<office> (boxrec.Envelope + carrier.Mint + bbox/reader).
	seller := newAutonomyAgentNode(t, ctx, shared, []string{hubSrv.URL}, true, false)
	buyer := newAutonomyAgentNode(t, ctx, shared, []string{hubSrv.URL}, true, false)
	seller.broker.WaitConnected(ctx, 1, 4*time.Second)
	buyer.broker.WaitConnected(ctx, 1, 4*time.Second)

	if _, err := seller.mem.Remember(ctx, memory.RememberInput{
		Shard:      "capsules/native-bbox",
		Text:       "BRC-169 native bbox carrier settlement uses boxrec.Envelope over tm_bbox_nektar.",
		Public:     true,
		Distilled:  true,
		AutoAnchor: true,
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := seller.broker.ArmSell(ctx, SellInput{
		Shard:     "capsules/native-bbox",
		Domains:   []string{"protocol"},
		PriceSats: 50,
		AllowRaw:  true,
	}); err != nil {
		t.Fatal(err)
	}

	wCtx, wCancel := context.WithTimeout(ctx, 15*time.Second)
	defer wCancel()
	deal, err := buyer.broker.Want(wCtx, WantRequest{
		Domains:     []string{"protocol"},
		Question:    "How does BRC-169 native bbox carrier settlement work?",
		MaxSats:     100,
		TargetShard: "bought/native-bbox",
	})
	if err != nil {
		t.Fatalf("native bbox Want failed: %v", err)
	}
	if deal == nil || deal.Status != "settled" || !strings.Contains(deal.DeliveredText, "boxrec.Envelope") {
		t.Fatalf("expected settled native bbox deal with boxrec.Envelope, got %+v", deal)
	}
}
