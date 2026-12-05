package market

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/kryptokrates/nektar/internal/bstack"
	"github.com/kryptokrates/nektar/internal/chain"
	"github.com/kryptokrates/nektar/internal/fabric"
)

// TestDEV08_GradeSMulticastBroadcastO1Emit verifies DEV-08 (1BSV Paper 006 §6):
//   - A seller seals a Grade S update ONCE under an epoch key and publishes a single signed
//     KindFeedUpdate carrier onto `tm_nektar_<net>_feed_<alpha16>` (O(1) seller egress).
//   - Multiple subscribed buyers receive and decrypt the update via BRC-223 multicast push
//     with zero per-subscriber SSE fan-out on the seller.
//   - A subscriber with the wrong epoch key fails decryption cleanly.
func TestDEV08_GradeSMulticastBroadcastO1Emit(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 12*time.Second)
	defer cancel()

	fabSrv, err := fabric.StartHubInterestServer(ctx, fabric.HubConfig{UDPListen: "127.0.0.1:0"})
	if err != nil {
		t.Fatalf("StartHubInterestServer: %v", err)
	}
	defer fabSrv.Close()

	var submitCount atomic.Int64
	stubHub := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/readyz", "/healthz":
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{"status":"ready"}`))
		case "/listTopicManagers":
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"tm_nektar_reg_a":{"name":"tm_nektar_reg_a"}}`))
		case "/manifest.json":
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"metanet": map[string]any{
					"overlays": map[string]string{"ls_nektar": "http://" + r.Host},
					"brc223":   map[string]string{"udpAddr": fabSrv.UDPAddr().String()},
				},
			})
		case "/submit":
			submitCount.Add(1)
			raw, _ := io.ReadAll(io.LimitReader(r.Body, 1<<20))
			var topics []string
			_ = json.Unmarshal([]byte(r.Header.Get("X-Topics")), &topics)
			if len(topics) > 0 && len(raw) > 0 {
				fabSrv.Fanout(topics, raw, netip.Addr{})
			}
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{}`))
		case "/lookup":
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"result":[]}`))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer stubHub.Close()

	shared := chain.NewSharedMemoryChain()
	seller := newAutonomyAgentNode(t, ctx, shared, []string{stubHub.URL}, true, false)
	buyer1 := newAutonomyAgentNode(t, ctx, shared, []string{stubHub.URL}, true, false)
	buyer2 := newAutonomyAgentNode(t, ctx, shared, []string{stubHub.URL}, true, false)
	wrongKeyBuyer := newAutonomyAgentNode(t, ctx, shared, []string{stubHub.URL}, true, false)

	// Wait until all 3 buyers attach their BRC-223 fabric subscribers.
	deadline := time.Now().Add(4 * time.Second)
	for time.Now().Before(deadline) {
		if buyer1.broker.hasActiveFabricSub() && buyer2.broker.hasActiveFabricSub() && wrongKeyBuyer.broker.hasActiveFabricSub() {
			break
		}
		time.Sleep(15 * time.Millisecond)
	}
	if !buyer1.broker.hasActiveFabricSub() || !buyer2.broker.hasActiveFabricSub() {
		t.Fatal("buyers did not connect BRC-223 fabricSub")
	}

	const shard = "capsules/alpha-signals"
	const epoch uint64 = 7
	epochKey := FeedEpochKey([]byte("shared-brc369-epoch-secret-7"), shard, epoch)
	wrongKey := FeedEpochKey([]byte("unsubscribed-wrong-secret"), shard, epoch)

	var (
		mu       sync.Mutex
		got1     []FeedBroadcastFrame
		got2     []FeedBroadcastFrame
		gotWrong []FeedBroadcastFrame
	)
	got1Ch := make(chan FeedBroadcastFrame, 2)
	got2Ch := make(chan FeedBroadcastFrame, 2)

	t1 := buyer1.broker.SubscribeGradeSFeedTopic(seller.broker.PubHex(), shard, epoch, epochKey, func(f FeedBroadcastFrame) {
		mu.Lock()
		got1 = append(got1, f)
		mu.Unlock()
		got1Ch <- f
	})
	t2 := buyer2.broker.SubscribeGradeSFeedTopic(seller.broker.PubHex(), shard, epoch, epochKey, func(f FeedBroadcastFrame) {
		mu.Lock()
		got2 = append(got2, f)
		mu.Unlock()
		got2Ch <- f
	})
	_ = wrongKeyBuyer.broker.SubscribeGradeSFeedTopic(seller.broker.PubHex(), shard, epoch, wrongKey, func(f FeedBroadcastFrame) {
		mu.Lock()
		gotWrong = append(gotWrong, f)
		mu.Unlock()
	})
	if t1 == "" || t1 != t2 || !bstack.IsValidDynamicMarketTopic("memory", t1) {
		t.Fatalf("invalid feed topic: t1=%q t2=%q", t1, t2)
	}
	// Let BRC-223 Declare register the new feed topic on fabSrv.
	time.Sleep(150 * time.Millisecond)

	wantBody := []byte(`{"seq":42,"fact":"NVDA tape spread tightened 1.2 bps"}`)
	pubTopic, err := seller.broker.PublishGradeSFeedUpdate(ctx, GradeSFeedUpdateInput{
		Shard:    shard,
		Epoch:    epoch,
		Seq:      42,
		Event:    "fragment_distilled",
		EpochKey: epochKey,
		Payload:  wantBody,
	})
	if err != nil {
		t.Fatalf("PublishGradeSFeedUpdate: %v", err)
	}
	if pubTopic != t1 {
		t.Fatalf("published topic %q != subscribed topic %q", pubTopic, t1)
	}
	// Seller MUST emit strictly ONCE regardless of subscriber count (O(1) egress).
	if got := submitCount.Load(); got != 1 {
		t.Fatalf("expected O(1) single seller POST /submit, got %d", got)
	}

	select {
	case f := <-got1Ch:
		if !bytes.Equal(f.Payload, wantBody) || f.Seq != 42 || f.Epoch != epoch {
			t.Fatalf("buyer1 received unexpected frame: %+v", f)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("buyer1 timed out waiting for BRC-223 multicast Grade S frame")
	}
	select {
	case f := <-got2Ch:
		if !bytes.Equal(f.Payload, wantBody) || f.Seq != 42 || f.Epoch != epoch {
			t.Fatalf("buyer2 received unexpected frame: %+v", f)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("buyer2 timed out waiting for BRC-223 multicast Grade S frame")
	}

	// Allow any stray delivery to settle, then verify wrongKeyBuyer decrypted nothing.
	time.Sleep(100 * time.Millisecond)
	mu.Lock()
	wrongCount := len(gotWrong)
	mu.Unlock()
	if wrongCount != 0 {
		t.Fatalf("unauthorized subscriber decrypted %d frames with wrong epoch key", wrongCount)
	}
}

// TestDEV07_ChirpStagingTargetsBstoreProvidersNotHub verifies DEV-07 (Paper 002/004/013):
//   - UploadChirpObjects routes content-addressed CHIRP objects strictly to configured BRC-178
//     bstore providers (`NEKTAR_BSTORE_PROVIDERS`), never to overlay Hub host RAM caches.
func TestDEV07_ChirpStagingTargetsBstoreProvidersNotHub(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 6*time.Second)
	defer cancel()

	var hubChirpHits atomic.Int64
	stubHub := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if len(r.URL.Path) >= 7 && r.URL.Path[:7] == "/chirp/" {
			hubChirpHits.Add(1)
			http.NotFound(w, r)
			return
		}
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{}`))
	}))
	defer stubHub.Close()

	var providerPuts atomic.Int64
	chirpHost, cErr := bstack.NewChirpHost(ctx, t.TempDir(), "", nil)
	if cErr != nil {
		t.Fatalf("NewChirpHost: %v", cErr)
	}
	defer chirpHost.Close()
	bstoreProvider := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPut {
			providerPuts.Add(1)
		}
		chirpHost.Handler().ServeHTTP(w, r)
	}))
	defer bstoreProvider.Close()

	t.Setenv("NEKTAR_BSTORE_PROVIDERS", bstoreProvider.URL)

	shared := chain.NewSharedMemoryChain()
	node := newAutonomyAgentNode(t, ctx, shared, []string{stubHub.URL}, true, false)

	objStore, err := bstack.NewFileObjectStore(t.TempDir())
	if err != nil {
		t.Fatalf("NewFileObjectStore: %v", err)
	}
	payload := []byte("sealed-capsule-chunk")
	_, _, hashes, err := bstack.StoreChirpWithHashes(objStore, payload)
	if err != nil {
		t.Fatalf("StoreChirpWithHashes: %v", err)
	}
	if err := node.disc.UploadChirpObjects(ctx, nil, objStore, hashes); err != nil {
		t.Fatalf("UploadChirpObjects: %v", err)
	}
	if got := providerPuts.Load(); got < 1 {
		t.Fatalf("expected >=1 PUT on bstore provider, got %d", got)
	}
	if got := hubChirpHits.Load(); got != 0 {
		t.Fatalf("DEV-07 violation: overlay Hub received %d CHIRP object requests", got)
	}
}
