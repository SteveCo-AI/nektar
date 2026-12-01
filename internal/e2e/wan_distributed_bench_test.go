package e2e_test

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/kryptokrates/nektar/internal/bstack"
	"github.com/kryptokrates/nektar/internal/chain"
	"github.com/kryptokrates/nektar/internal/core"
	"github.com/kryptokrates/nektar/internal/discovery"
	"github.com/kryptokrates/nektar/internal/market"
	"github.com/kryptokrates/nektar/internal/memory"
	"github.com/kryptokrates/nektar/internal/store"
)

type wanRootReg struct {
	Height uint32 `json:"height"`
	Root   string `json:"root"`
}

func (m *fastMockBroadcaster) ExportRoots() []wanRootReg {
	m.rootsMu.RLock()
	defer m.rootsMu.RUnlock()
	var out []wanRootReg
	for h, set := range m.validRoots {
		for r := range set {
			out = append(out, wanRootReg{Height: h, Root: r})
		}
	}
	return out
}

func (m *fastMockBroadcaster) ImportRoots(roots []wanRootReg) {
	m.rootsMu.Lock()
	defer m.rootsMu.Unlock()
	for _, rr := range roots {
		if m.validRoots[rr.Height] == nil {
			m.validRoots[rr.Height] = make(map[string]bool)
		}
		m.validRoots[rr.Height][rr.Root] = true
	}
}

// TestWANBench_Seller runs an isolated multi-seller DirectBuy server for real 2-machine WAN
// benchmarks (e.g. Hetzner <-> Google Cloud Shell). Skipped unless NEKTAR_WAN_BENCH=1.
func TestWANBench_Seller(t *testing.T) {
	if os.Getenv("NEKTAR_WAN_BENCH") != "1" {
		t.Skip("set NEKTAR_WAN_BENCH=1 to run distributed WAN benchmark server")
	}
	listenAddr := strings.TrimSpace(os.Getenv("NEKTAR_WAN_LISTEN"))
	if listenAddr == "" {
		listenAddr = ":19420"
	}
	ttl := 90 * time.Second
	if raw := strings.TrimSpace(os.Getenv("NEKTAR_WAN_TTL")); raw != "" {
		if d, err := time.ParseDuration(raw); err == nil && d > 0 {
			ttl = d
		}
	}
	numSellers := 4
	if raw := strings.TrimSpace(os.Getenv("NEKTAR_WAN_SELLERS")); raw != "" {
		if n, err := strconv.Atoi(raw); err == nil && n > 0 && n <= 16 {
			numSellers = n
		}
	}

	ctx, cancel := context.WithTimeout(context.Background(), ttl+10*time.Second)
	defer cancel()

	mockARC := newFastMockBroadcaster()
	mux := http.NewServeMux()
	mux.HandleFunc("GET /wan/health", func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("ok"))
	})
	mux.HandleFunc("POST /wan/register-roots", func(w http.ResponseWriter, r *http.Request) {
		var roots []wanRootReg
		if err := json.NewDecoder(io.LimitReader(r.Body, 8<<20)).Decode(&roots); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		mockARC.ImportRoots(roots)
		w.WriteHeader(http.StatusOK)
		_, _ = fmt.Fprintf(w, `{"imported":%d}`, len(roots))
	})

	publicBase := strings.TrimRight(strings.TrimSpace(os.Getenv("NEKTAR_WAN_PUBLIC_URL")), "/")
	mockARC.autoMine.Store(true)
	for i := range numSellers {
		dom := fmt.Sprintf("wan-domain-%d", i)
		seller := openFastScaleNode(t, ctx, fmt.Sprintf("wan-seller-%d", i), mockARC, nil, nil, true, 0)
		prefix := fmt.Sprintf("/s/%d", i)
		if publicBase != "" {
			seller.broker.SetPublicURL(publicBase + prefix)
		}
		if _, err := seller.mem.Remember(ctx, memory.RememberInput{
			Shard:      "wan-kb",
			Text:       fmt.Sprintf("WAN distributed benchmark capsule for %s: real BRC-29 + BRC-369 settlement over public Internet.", dom),
			Class:      "ops",
			AutoAnchor: true,
		}); err != nil {
			t.Fatalf("seller[%d] Remember: %v", i, err)
		}
		if _, err := seller.broker.ArmSell(ctx, market.SellInput{
			Shard:       "wan-kb",
			Domains:     []string{dom},
			PriceSats:   50,
			AllowRaw:    true,
			Description: "WAN Direct-Buy capsule " + dom,
		}); err != nil {
			t.Fatalf("seller[%d] ArmSell: %v", i, err)
		}
		mux.Handle(prefix+"/", http.StripPrefix(prefix, seller.srv.Config.Handler))
	}
	mockARC.autoMine.Store(false)

	srv := &http.Server{
		Addr:              listenAddr,
		Handler:           mux,
		ReadHeaderTimeout: 10 * time.Second,
	}
	errCh := make(chan error, 1)
	go func() {
		if err := srv.ListenAndServe(); err != nil && err != http.ErrServerClosed {
			errCh <- err
		}
	}()
	t.Logf("WAN_SELLER_READY listen=%s sellers=%d ttl=%v", listenAddr, numSellers, ttl)

	select {
	case err := <-errCh:
		t.Fatalf("ListenAndServe: %v", err)
	case <-time.After(ttl):
	case <-ctx.Done():
	}
	shutCtx, shutCancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer shutCancel()
	_ = srv.Shutdown(shutCtx)
}

// TestWANBench_Buyer runs sustained DirectBuy over a real WAN link against TestWANBench_Seller.
// Skipped unless NEKTAR_WAN_BENCH=1 and NEKTAR_WAN_TARGET is set.
func TestWANBench_Buyer(t *testing.T) {
	if os.Getenv("NEKTAR_WAN_BENCH") != "1" {
		t.Skip("set NEKTAR_WAN_BENCH=1 to run distributed WAN benchmark buyer")
	}
	target := strings.TrimRight(strings.TrimSpace(os.Getenv("NEKTAR_WAN_TARGET")), "/")
	if target == "" {
		t.Skip("set NEKTAR_WAN_TARGET=http://<host>:19420")
	}
	numSellers := 4
	if raw := strings.TrimSpace(os.Getenv("NEKTAR_WAN_SELLERS")); raw != "" {
		if n, err := strconv.Atoi(raw); err == nil && n > 0 && n <= 16 {
			numSellers = n
		}
	}
	numBuyers := 4
	if raw := strings.TrimSpace(os.Getenv("NEKTAR_WAN_BUYERS")); raw != "" {
		if n, err := strconv.Atoi(raw); err == nil && n > 0 && n <= 16 {
			numBuyers = n
		}
	}
	workersPerBuyer := 16 // 64 concurrent WAN requests by default
	if raw := strings.TrimSpace(os.Getenv("NEKTAR_WAN_WORKERS")); raw != "" {
		if n, err := strconv.Atoi(raw); err == nil && n > 0 && n <= 64 {
			workersPerBuyer = n
		}
	}
	runDuration := 10 * time.Second
	if raw := strings.TrimSpace(os.Getenv("NEKTAR_WAN_DURATION")); raw != "" {
		if d, err := time.ParseDuration(raw); err == nil && d > 0 {
			runDuration = d
		}
	}

	ctx, cancel := context.WithTimeout(context.Background(), runDuration+30*time.Second)
	defer cancel()

	mockARC := newFastMockBroadcaster()
	buyers := make([]*fastScaleNode, numBuyers)
	for i := range numBuyers {
		buyers[i] = openFastScaleNode(t, ctx, fmt.Sprintf("wan-buyer-%d", i), mockARC, nil, nil, false, 512)
	}

	// Register all Buyer coinbase Merkle roots on the remote Seller host so remote spv.Verify passes!
	rootsJSON, err := json.Marshal(mockARC.ExportRoots())
	if err != nil {
		t.Fatalf("marshal roots: %v", err)
	}
	resp, err := http.Post(target+"/wan/register-roots", "application/json", bytes.NewReader(rootsJSON))
	if err != nil {
		t.Fatalf("register-roots on %s: %v", target, err)
	}
	_, _ = io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("register-roots HTTP %d", resp.StatusCode)
	}

	// Warmup TLS/TCP keep-alive connections across all sellers.
	for i := range numSellers {
		dom := fmt.Sprintf("wan-domain-%d", i)
		rec, wErr := buyers[i%numBuyers].broker.BuyDirect(ctx, market.DirectBuyRequest{
			SellerURL: fmt.Sprintf("%s/s/%d", target, i),
			Domains:   []string{dom},
			Question:  "WAN distributed benchmark capsule",
			MaxSats:   100,
		})
		if wErr != nil || rec == nil || rec.Status != "settled" {
			t.Fatalf("warmup WAN BuyDirect[%d] failed: rec=%+v err=%v", i, rec, wErr)
		}
	}

	baseBroadcasts := mockARC.broadcasts.Load()
	var (
		completed atomic.Int64
		failed    atomic.Int64
		firstErr  atomic.Value
		latMu     sync.Mutex
		latencies = make([]time.Duration, 0, 16384)
	)

	start := time.Now()
	deadline := start.Add(runDuration)
	var wg sync.WaitGroup
	for bi, buyer := range buyers {
		for w := range workersPerBuyer {
			wg.Add(1)
			go func(bIdx, wIdx int, b *fastScaleNode) {
				defer wg.Done()
				localLats := make([]time.Duration, 0, 512)
				step := 0
				for time.Now().Before(deadline) {
					sIdx := (bIdx + wIdx + step) % numSellers
					dom := fmt.Sprintf("wan-domain-%d", sIdx)
					step++
					t0 := time.Now()
					rec, bErr := b.broker.BuyDirect(ctx, market.DirectBuyRequest{
						SellerURL: fmt.Sprintf("%s/s/%d", target, sIdx),
						Domains:   []string{dom},
						Question:  "WAN distributed benchmark capsule",
						MaxSats:   100,
					})
					dt := time.Since(t0)
					if bErr != nil || rec == nil || rec.Status != "settled" {
						failed.Add(1)
						if firstErr.Load() == nil {
							firstErr.Store(fmt.Sprintf("buyer=%s seller=%d err=%v status=%v", b.name, sIdx, bErr, rec))
						}
						continue
					}
					completed.Add(1)
					localLats = append(localLats, dt)
				}
				latMu.Lock()
				latencies = append(latencies, localLats...)
				latMu.Unlock()
			}(bi, w, buyer)
		}
	}
	wg.Wait()
	elapsed := time.Since(start)

	totalDone := completed.Load()
	totalFail := failed.Load()
	totalTxs := mockARC.broadcasts.Load() - baseBroadcasts
	tps := float64(totalDone) / elapsed.Seconds()
	txPerSale := float64(totalTxs) / float64(max(int64(1), totalDone))
	p50, p95, p99 := computePercentiles(latencies)

	t.Logf("MEASURED WAN DIRECT-BUY (Google Cloud Shell -> Hetzner, workers=%d, ZERO extrapolation): completed=%d failed=%d elapsed=%v TPS=%.1f sales/sec tx/sale=%.4f (txs=%d) p50=%v p95=%v p99=%v",
		numBuyers*workersPerBuyer, totalDone, totalFail, elapsed.Round(time.Millisecond), tps, txPerSale, totalTxs, p50, p95, p99)

	if totalFail > 0 {
		t.Fatalf("WAN Direct-Buy had %d failed sales (first: %v)", totalFail, firstErr.Load())
	}
}

// TestLiveTestnet_DirectBuyBurst executes real live BSV Testnet DirectBuy trades using an
// existing funded Testnet data directory (NEKTAR_DATA_DIR) against a real remote Testnet seller
// (NEKTAR_TESTNET_SELLER, default https://testnet.nektar.run). Skipped unless NEKTAR_LIVE_TESTNET_BURST=1.
func TestLiveTestnet_DirectBuyBurst(t *testing.T) {
	if os.Getenv("NEKTAR_LIVE_TESTNET_BURST") != "1" {
		t.Skip("set NEKTAR_LIVE_TESTNET_BURST=1 to run live BSV Testnet burst")
	}
	dataDir := strings.TrimSpace(os.Getenv("NEKTAR_DATA_DIR"))
	if dataDir == "" {
		t.Fatal("NEKTAR_DATA_DIR is required")
	}
	sellerURL := strings.TrimRight(strings.TrimSpace(os.Getenv("NEKTAR_TESTNET_SELLER")), "/")
	if sellerURL == "" {
		sellerURL = "https://testnet.nektar.run"
	}
	domain := strings.TrimSpace(os.Getenv("NEKTAR_TESTNET_DOMAIN"))
	if domain == "" {
		domain = "wan-testnet-burst"
	}
	count := 10
	if raw := strings.TrimSpace(os.Getenv("NEKTAR_TESTNET_COUNT")); raw != "" {
		if n, err := strconv.Atoi(raw); err == nil && n > 0 && n <= 50 {
			count = n
		}
	}
	conc := 5
	if raw := strings.TrimSpace(os.Getenv("NEKTAR_TESTNET_CONCURRENCY")); raw != "" {
		if n, err := strconv.Atoi(raw); err == nil && n > 0 && n <= 16 {
			conc = n
		}
	}

	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()

	db, err := store.Open(dataDir + "/nektar.sqlite")
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	defer func() { _ = db.Close() }()

	port, err := chain.Open(ctx, chain.Config{
		Network:         "testnet",
		DataDir:         dataDir,
		WalletProfile:   "throughput",
		ZeroConfMaxSats: 100_000,
		SpendGuard: core.SpendGuardOpts{
			MaxFeeSatsPerTx: 10_000,
			MaxSpendSatsDay: 200_000,
		},
	})
	if err != nil {
		t.Fatalf("chain.Open testnet: %v", err)
	}
	defer func() { _ = port.Close() }()

	objStore, err := bstack.NewFileObjectStore(dataDir)
	if err != nil {
		t.Fatalf("NewFileObjectStore: %v", err)
	}
	mem, err := memory.New(db, port, bstack.NewGroupRegistry(), objStore, memory.Config{})
	if err != nil {
		t.Fatalf("memory.New: %v", err)
	}
	disc := discovery.New(mem, []string{sellerURL + "/hub"}, nil)
	pol := market.DefaultPolicy()
	eng := market.NewEngine(mem, pol)
	broker := market.NewBroker(mem, eng, disc, market.BrokerConfig{
		Handle:         "cloudshell@nektar.run",
		BboxOffice:     "default",
		CollectTimeout: 10 * time.Second,
		GraceTimeout:   100 * time.Millisecond,
	})

	balBefore, _ := port.Balance(ctx)
	addr, _ := port.FundAddress()
	t.Logf("LIVE TESTNET BURST START: buyer=%s balance=%d sats -> seller=%s domain=%s count=%d concurrency=%d",
		addr, balBefore, sellerURL, domain, count, conc)

	questionBase := strings.TrimSpace(os.Getenv("NEKTAR_TESTNET_QUESTION"))
	if questionBase == "" {
		questionBase = "Cloud Shell to Hetzner live Testnet WAN verification capsule"
	}

	jobs := make(chan int, count)
	for i := range count {
		jobs <- i
	}
	close(jobs)

	var (
		completed atomic.Int64
		failed    atomic.Int64
		mu        sync.Mutex
		txids     []string
		latencies []time.Duration
		errs      []string
	)

	start := time.Now()
	var wg sync.WaitGroup
	for range conc {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for idx := range jobs {
				t0 := time.Now()
				rec, bErr := broker.BuyDirect(ctx, market.DirectBuyRequest{
					SellerURL: sellerURL,
					Domains:   []string{domain},
					Question:  questionBase,
					MaxSats:   100,
				})
				dt := time.Since(t0)
				mu.Lock()
				if bErr != nil || rec == nil || rec.Status != "settled" {
					failed.Add(1)
					errStr := fmt.Sprintf("trade#%d err=%v", idx+1, bErr)
					if rec != nil {
						errStr = fmt.Sprintf("trade#%d status=%s err=%s (%v)", idx+1, rec.Status, rec.Error, bErr)
					}
					errs = append(errs, errStr)
				} else {
					completed.Add(1)
					txids = append(txids, rec.PaymentTxID)
					latencies = append(latencies, dt)
					t.Logf("SETTLED trade#%d txid=%s price=%d sats latency=%v", idx+1, rec.PaymentTxID, rec.PriceSats, dt.Round(time.Millisecond))
				}
				mu.Unlock()
			}
		}()
	}
	wg.Wait()
	elapsed := time.Since(start)
	balAfter, _ := port.Balance(ctx)
	p50, p95, p99 := computePercentiles(latencies)
	tps := float64(completed.Load()) / elapsed.Seconds()

	t.Logf("MEASURED LIVE BSV TESTNET BURST (Google Cloud Shell -> Hetzner testnet.nektar.run): completed=%d/%d failed=%d elapsed=%v TPS=%.2f sales/sec p50=%v p95=%v p99=%v balance=%d->%d sats",
		completed.Load(), count, failed.Load(), elapsed.Round(time.Millisecond), tps, p50.Round(time.Millisecond), p95.Round(time.Millisecond), p99.Round(time.Millisecond), balBefore, balAfter)
	for _, e := range errs {
		t.Logf("FAILURE: %s", e)
	}
	if completed.Load() == 0 {
		t.Fatalf("all %d live Testnet trades failed", count)
	}
}
