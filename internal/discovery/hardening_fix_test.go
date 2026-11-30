package discovery

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	ec "github.com/bsv-blockchain/go-sdk/primitives/ec"

	"github.com/kryptokrates/nektar/internal/bstack"
	"github.com/kryptokrates/nektar/internal/chain"
	"github.com/kryptokrates/nektar/internal/memory"
	"github.com/kryptokrates/nektar/internal/store"
	nwallet "github.com/kryptokrates/nektar/internal/wallet"
)

func TestHubTermsCacheEnforcesHardCap(t *testing.T) {
	c := NewHubTermsCache()
	for i := range maxHubTermsCache + 50 {
		c.Put(fmt.Sprintf("https://hub-%d.example", i), HubTerms{
			Network:         "regtest",
			PrefixExpiresAt: time.Now().Add(10 * time.Minute).Unix(),
		})
	}
	c.mu.RLock()
	n := len(c.items)
	c.mu.RUnlock()
	if n > maxHubTermsCache {
		t.Fatalf("expected HubTermsCache len <= %d, got %d", maxHubTermsCache, n)
	}
}

func TestBuildAndSubmitMarketAdPlaneSingleAndUnicastSet(t *testing.T) {
	ctx := context.Background()
	var submitCount atomic.Int32

	makeHub := func() *httptest.Server {
		return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case "/submit":
				submitCount.Add(1)
				var reqTopics []string
				hdr := r.Header.Get("X-Topics")
				if err := json.Unmarshal([]byte(hdr), &reqTopics); err != nil && hdr != "" {
					reqTopics = []string{hdr}
				}
				steak := make(map[string]any, len(reqTopics))
				for _, tp := range reqTopics {
					steak[tp] = map[string]any{"outputsToAdmit": []int{0}, "coinsToRetain": []int{}}
				}
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusOK)
				_ = json.NewEncoder(w).Encode(steak)
			default:
				w.WriteHeader(http.StatusNotFound)
			}
		}))
	}
	h1 := makeHub()
	defer h1.Close()
	h2 := makeHub()
	defer h2.Close()
	h3 := makeHub()
	defer h3.Close()

	svc := New(nil, nil, h1.Client())
	svc.network = "memory"

	priv, err := ec.NewPrivateKey()
	if err != nil {
		t.Fatal(err)
	}
	want := bstack.WantAd{
		WantID:  "w-plane-1",
		Pub:     svc.AnnouncePubHex(),
		Net:     "memory",
		Domains: []string{"ops"},
		Query:   "rfc004 transport check",
		MaxSats: 100,
		Exp:     time.Now().Add(10 * time.Minute).UnixMilli(),
	}
	sig, err := bstack.SignArtifact(priv, want)
	if err != nil {
		t.Fatal(err)
	}
	wantPayload, err := bstack.NewWantPayload(bstack.SignedWant{Want: want, Sig: sig})
	if err != nil {
		t.Fatal(err)
	}
	topics := []string{bstack.LaneOf("memory", "ops")}

	// 1. Default RFC-004 "plane" mode: publish ONCE (single submission, zero O(N) fanout).
	t.Setenv("NEKTAR_HUB_TRANSPORT", "plane")
	submitted, err := svc.BuildAndSubmitMarketAd(ctx, nwallet.NewMarketSigner(priv), wantPayload, []string{h1.URL, h2.URL, h3.URL}, topics)
	if err != nil {
		t.Fatalf("BuildAndSubmitMarketAd(plane): %v", err)
	}
	if submitted != 1 || submitCount.Load() != 1 {
		t.Fatalf("expected plane mode to submit exactly once, got submitted=%d calls=%d", submitted, submitCount.Load())
	}

	// 2. Explicit "unicast" mode: fans out concurrently via bcommon/unicast.Set to all 3 hosts.
	submitCount.Store(0)
	t.Setenv("NEKTAR_HUB_TRANSPORT", "unicast")
	submitted, err = svc.BuildAndSubmitMarketAd(ctx, nwallet.NewMarketSigner(priv), wantPayload, []string{h1.URL, h2.URL, h3.URL}, topics)
	if err != nil {
		t.Fatalf("BuildAndSubmitMarketAd(unicast): %v", err)
	}
	if submitted != 3 || submitCount.Load() != 3 {
		t.Fatalf("expected unicast.Set mode to submit to all 3 hosts, got submitted=%d calls=%d", submitted, submitCount.Load())
	}
}

func TestTopUpHubEgressCreditsRecordsSpendBeforeHTTPPost(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	db, err := store.Open(dir + "/nektar.db")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	port, err := chain.Open(ctx, chain.Config{Network: "memory", DataDir: dir})
	if err != nil {
		t.Fatal(err)
	}
	defer port.Close()
	mem, err := memory.New(db, port, bstack.NewGroupRegistry(), bstack.NewMemoryObjectStore(), memory.Config{})
	if err != nil {
		t.Fatal(err)
	}

	payeeKey, err := ec.NewPrivateKey()
	if err != nil {
		t.Fatal(err)
	}
	payeePub := fmt.Sprintf("%x", payeeKey.PubKey().Compressed())

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v1/terms":
			var terms HubTerms
			terms.Network = "memory"
			terms.PayeeIdentityKey = payeePub
			terms.Egress.MinTopupSats = 25
			terms.Egress.TopupPath = "/v1/credits/topup"
			terms.Prefixes = map[string]string{"egress:topup": "dGVzdC1wcmVmaXg="}
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(terms)
		case "/v1/credits/topup":
			// Simulate Hub 500 AFTER buyer already broadcast the on-chain BRC-29 payment!
			w.WriteHeader(http.StatusInternalServerError)
			_, _ = w.Write([]byte(`{"error":"hub transient db error"}`))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	svc := New(mem, nil, srv.Client())
	var recorded uint64
	svc.SetHubFeePolicy(func(_ string, _ uint64) error { return nil }, func(sats uint64) {
		recorded += sats
	})

	_, err = svc.TopUpHubEgressCredits(ctx, srv.URL, 25, svc.AnnouncePubHex())
	if err == nil {
		t.Fatal("expected HTTP 500 error from TopUpHubEgressCredits")
	}
	if recorded != 25 {
		t.Fatalf("expected recorder(25) called immediately after on-chain broadcast despite HTTP 500, got %d", recorded)
	}
}
