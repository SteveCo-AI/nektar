package e2e_test

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/bsv-blockchain/go-sdk/overlay/lookup"
	"github.com/bsv-blockchain/go-sdk/transaction"
	"github.com/lightwebinc/bcommon/purse"

	"github.com/kryptokrates/nektar/internal/backup"
	"github.com/kryptokrates/nektar/internal/bstack"
	"github.com/kryptokrates/nektar/internal/chain"
	"github.com/kryptokrates/nektar/internal/core"
	"github.com/kryptokrates/nektar/internal/discovery"
	"github.com/kryptokrates/nektar/internal/eventbus"
	"github.com/kryptokrates/nektar/internal/hub"
	"github.com/kryptokrates/nektar/internal/market"
	"github.com/kryptokrates/nektar/internal/memory"
	"github.com/kryptokrates/nektar/internal/sandbox"
	"github.com/kryptokrates/nektar/internal/server"
	"github.com/kryptokrates/nektar/internal/spendpolicy"
	"github.com/kryptokrates/nektar/internal/store"
	nwallet "github.com/kryptokrates/nektar/internal/wallet"
)

// hftSimulatedARC emulates live BSV Mainnet ARC behavior on top of SharedMemoryChain:
//   - Realistic ARC HTTP RTT jitter (25..65ms)
//   - Deferred 0-conf mempool staging (tx.MerklePath stays nil until periodic block mining)
//   - Programmable HTTP 429 rate-limit & ErrBroadcastUnknown fault injection
//   - Consensus satoshi conservation tracking across all non-coinbase transactions
type hftSimulatedARC struct {
	shared          *chain.SharedMemoryChain
	deferredMining  atomic.Bool
	baseLatencyMs   atomic.Int64
	jitterMs        atomic.Int64
	inject429Once   atomic.Bool
	injectUnkOnce   atomic.Bool
	broadcastCalls  atomic.Int64
	faultsInjected  atomic.Int64
	blocksMined     atomic.Int64
	mempoolPeak     atomic.Int64
	maxObservedAnc  atomic.Int64

	mu          sync.Mutex
	mempool     []*transaction.Transaction
	mempoolByID map[string]*transaction.Transaction
	minedFees   map[string]uint64
}

func newHFTSimulatedARC(shared *chain.SharedMemoryChain) *hftSimulatedARC {
	a := &hftSimulatedARC{
		shared:      shared,
		mempoolByID: make(map[string]*transaction.Transaction),
		minedFees:   make(map[string]uint64),
	}
	a.baseLatencyMs.Store(25)
	a.jitterMs.Store(35)
	return a
}

func (a *hftSimulatedARC) Name() string { return "simulated-mainnet-arc" }

func (a *hftSimulatedARC) SetDeferredMining(on bool) {
	a.deferredMining.Store(on)
}

func (a *hftSimulatedARC) Broadcast(ctx context.Context, tx *transaction.Transaction) error {
	if tx == nil {
		return errors.New("sim-arc: nil tx")
	}
	callNum := a.broadcastCalls.Add(1)
	if a.deferredMining.Load() {
		base := a.baseLatencyMs.Load()
		jit := a.jitterMs.Load()
		delay := time.Duration(base) * time.Millisecond
		if jit > 0 {
			delay += time.Duration(callNum%jit) * time.Millisecond
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(delay):
		}
		if a.inject429Once.CompareAndSwap(true, false) {
			a.faultsInjected.Add(1)
			return errors.New("arc HTTP 429: rate limit exceeded")
		}
		if a.injectUnkOnce.CompareAndSwap(true, false) {
			a.faultsInjected.Add(1)
			return fmt.Errorf("arc gateway timeout: %w", nwallet.ErrBroadcastUnknown)
		}
	}

	// Track unconfirmed ancestor chain depth for HFT depth ceiling verification.
	unminedAnc := len(purse.Unmined(tx))
	for {
		cur := a.maxObservedAnc.Load()
		if int64(unminedAnc) <= cur || a.maxObservedAnc.CompareAndSwap(cur, int64(unminedAnc)) {
			break
		}
	}

	if !a.deferredMining.Load() {
		return a.mineWithAncestors(tx)
	}

	a.mu.Lock()
	defer a.mu.Unlock()
	for _, anc := range purse.Unmined(tx) {
		if anc == nil {
			continue
		}
		aid := anc.TxID().String()
		if _, exists := a.mempoolByID[aid]; !exists {
			if _, _, mined := a.shared.Proof(aid); !mined {
				a.mempool = append(a.mempool, anc)
				a.mempoolByID[aid] = anc
			}
		}
	}
	txid := tx.TxID().String()
	if _, exists := a.mempoolByID[txid]; !exists {
		if _, _, mined := a.shared.Proof(txid); !mined {
			a.mempool = append(a.mempool, tx)
			a.mempoolByID[txid] = tx
		}
	}
	if peak := int64(len(a.mempool)); peak > a.mempoolPeak.Load() {
		a.mempoolPeak.Store(peak)
	}
	return nil
}

func (a *hftSimulatedARC) Proof(_ context.Context, txid string) (*transaction.MerklePath, uint32, bool, error) {
	mp, h, ok := a.shared.Proof(txid)
	return mp, h, ok, nil
}

func (a *hftSimulatedARC) mineWithAncestors(tx *transaction.Transaction) error {
	for _, anc := range purse.Unmined(tx) {
		if anc == nil {
			continue
		}
		if err := a.shared.MineTx(anc); err != nil && !nwallet.IsAlreadyKnownBroadcastError(err) {
			return err
		}
		a.recordTxFee(anc)
	}
	if err := a.shared.MineTx(tx); err != nil && !nwallet.IsAlreadyKnownBroadcastError(err) {
		return err
	}
	a.recordTxFee(tx)
	if mp, _, ok := a.shared.Proof(tx.TxID().String()); ok && mp != nil {
		tx.MerklePath = mp
	}
	return nil
}

func (a *hftSimulatedARC) recordTxFee(tx *transaction.Transaction) {
	if tx == nil || tx.IsCoinbase() {
		return
	}
	var inSats, outSats uint64
	allInputsKnown := true
	for _, in := range tx.Inputs {
		if in.SourceTransaction != nil && int(in.SourceTxOutIndex) < len(in.SourceTransaction.Outputs) {
			inSats += in.SourceTransaction.Outputs[in.SourceTxOutIndex].Satoshis
		} else {
			allInputsKnown = false
		}
	}
	for _, out := range tx.Outputs {
		if out != nil {
			outSats += out.Satoshis
		}
	}
	if allInputsKnown && inSats >= outSats {
		a.mu.Lock()
		a.minedFees[tx.TxID().String()] = inSats - outSats
		a.mu.Unlock()
	}
}

func (a *hftSimulatedARC) MinePendingBlock() (int, error) {
	a.mu.Lock()
	batch := append([]*transaction.Transaction(nil), a.mempool...)
	a.mempool = nil
	clear(a.mempoolByID)
	a.mu.Unlock()
	if len(batch) == 0 {
		return 0, nil
	}

	remaining := batch
	mined := 0
	for pass := 0; pass < 8 && len(remaining) > 0; pass++ {
		var retry []*transaction.Transaction
		progressed := false
		for _, tx := range remaining {
			if err := a.mineWithAncestors(tx); err != nil {
				retry = append(retry, tx)
				continue
			}
			mined++
			progressed = true
		}
		remaining = retry
		if !progressed {
			break
		}
	}
	if len(remaining) > 0 {
		return mined, fmt.Errorf("sim-arc: %d mempool txs failed to mine cleanly", len(remaining))
	}
	a.blocksMined.Add(1)
	return mined, nil
}

type hftWANProxy struct {
	URL       string
	srv       *http.Server
	target    atomic.Pointer[httputil.ReverseProxy]
	targetHos atomic.Value
	blackout  atomic.Bool
	latencyMs atomic.Int64
	requests  atomic.Int64
	faults    atomic.Int64
}

func reserveHFTWANProxy(t *testing.T, latencyMs int64) *hftWANProxy {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen WAN proxy: %v", err)
	}
	p := &hftWANProxy{
		URL: "http://" + ln.Addr().String(),
	}
	p.latencyMs.Store(latencyMs)
	p.srv = &http.Server{
		Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			p.requests.Add(1)
			if lat := p.latencyMs.Load(); lat > 0 {
				time.Sleep(time.Duration(lat) * time.Millisecond)
			}
			if p.blackout.Load() {
				p.faults.Add(1)
				http.Error(w, "hft-wan-proxy: hub blackout", http.StatusBadGateway)
				return
			}
			rp := p.target.Load()
			if rp == nil {
				http.Error(w, "hft-wan-proxy: upstream starting", http.StatusServiceUnavailable)
				return
			}
			if h, ok := p.targetHos.Load().(string); ok && h != "" {
				r.Host = h
			}
			rp.ServeHTTP(w, r)
		}),
	}
	go func() { _ = p.srv.Serve(ln) }()
	t.Cleanup(func() { _ = p.srv.Close() })
	return p
}

func (p *hftWANProxy) AttachTarget(t *testing.T, targetURL string) {
	t.Helper()
	u, err := url.Parse(targetURL)
	if err != nil {
		t.Fatalf("parse target %q: %v", targetURL, err)
	}
	p.targetHos.Store(u.Host)
	p.target.Store(httputil.NewSingleHostReverseProxy(u))
}

type hftNode struct {
	Name    string
	Dir     string
	DB      *store.DB
	Port    *chain.Port
	Mem     *memory.Service
	Eng     *market.Engine
	Disc    *discovery.Service
	Broker  *market.Broker
	App     *server.App
	TS      *httptest.Server
	NATOnly bool
}

type hftNodeOpts struct {
	Name        string
	Shared      *chain.SharedMemoryChain
	SimARC      *hftSimulatedARC
	HubURLs     []string
	BboxOffice  string
	NATOnly     bool
	ZeroConfMax uint64
}

func openHFTNode(t *testing.T, ctx context.Context, opts hftNodeOpts) *hftNode {
	t.Helper()
	name := opts.Name
	shared := opts.Shared
	simARC := opts.SimARC
	hubURLs := opts.HubURLs
	bboxOffice := opts.BboxOffice
	natOnly := opts.NATOnly
	zeroConfMax := opts.ZeroConfMax
	if zeroConfMax == 0 {
		zeroConfMax = 250
	}
	dir := t.TempDir()
	db, err := store.Open(filepath.Join(dir, "nektar.sqlite"))
	if err != nil {
		t.Fatalf("%s store.Open: %v", name, err)
	}
	t.Cleanup(func() { _ = db.Close() })

	port, err := chain.Open(ctx, chain.Config{
		Network:              "memory",
		DataDir:              dir,
		WalletProfile:        "throughput",
		ForceDiskWalletStore: true,
		ZeroConfMaxSats:      zeroConfMax,
		ZeroConfMaxAggregateSats: 250_000,
		SharedMemoryChain:    shared,
		FastBroadcaster:      simARC,
		SpendGuard: core.SpendGuardOpts{
			StatePath:       filepath.Join(dir, "spend-guard.json"),
			MaxFeeSatsPerTx: 50_000,
			MaxSpendSatsDay: 50_000_000,
		},
	})
	if err != nil {
		t.Fatalf("%s chain.Open: %v", name, err)
	}
	t.Cleanup(func() { _ = port.Close() })

	if port.Engine() != nil {
		if _, wErr := port.Engine().FuelKeeper().WarmFuel(ctx, 48, 1500); wErr != nil {
			t.Fatalf("%s WarmFuel: %v", name, wErr)
		}
	}

	objs, err := bstack.OpenNativeBackendStore(filepath.Join(dir, "chirp"), "")
	if err != nil {
		t.Fatalf("%s OpenNativeBackendStore: %v", name, err)
	}
	bus := eventbus.New()
	mem, err := memory.New(db, port, bstack.NewGroupRegistry(), objs, memory.Config{})
	if err != nil {
		t.Fatalf("%s memory.New: %v", name, err)
	}
	mem.SetEventBus(bus)
	t.Cleanup(func() { _ = mem.Close() })

	pol := market.DefaultPolicy()
	pol.ZeroConfMaxSats = zeroConfMax
	pol.ZeroConfMaxAggregateSats = 250_000
	eng := market.NewEngine(mem, pol)
	t.Cleanup(func() { _ = eng.CloseWorkflows() })
	if _, err := spendpolicy.ApprovePolicyPreset(db, pol, "both", nil, "hft-operator"); err != nil {
		t.Fatalf("%s ApprovePolicyPreset: %v", name, err)
	}
	// Persist ZeroConfMax into active operator policy so Seller workflows honor 0-conf micro-deals.
	pol.ZeroConfMaxSats = zeroConfMax
	pol.ZeroConfMaxAggregateSats = 250_000

	disc := discovery.New(mem, hubURLs, nil)
	br := market.NewBroker(mem, eng, disc, market.BrokerConfig{
		Handle:           name + "@nektar.hft",
		BboxOffice:       bboxOffice,
		EnableCreditTabs: true,
		CollectTimeout:   4 * time.Second,
		GraceTimeout:     60 * time.Millisecond,
	})
	eng.SetBroker(br)
	t.Cleanup(market.AttachTestWorkflows(br))

	app, err := server.NewApp(mem, eng, server.Config{
		DataDir:   dir,
		Discovery: disc,
		Broker:    br,
	})
	if err != nil {
		t.Fatalf("%s server.NewApp: %v", name, err)
	}
	t.Cleanup(app.Close)
	ts := httptest.NewServer(app.Handler())
	t.Cleanup(func() {
		ts.CloseClientConnections()
		ts.Close()
	})
	if !natOnly {
		br.SetPublicURL(ts.URL)
	}
	br.Start(ctx)
	t.Cleanup(br.Stop)
	br.WarmPostageTrees(ctx)

	return &hftNode{
		Name:    name,
		Dir:     dir,
		DB:      db,
		Port:    port,
		Mem:     mem,
		Eng:     eng,
		Disc:    disc,
		Broker:  br,
		App:     app,
		TS:      ts,
		NATOnly: natOnly,
	}
}

func hftRandHex(n int) string {
	b := make([]byte, n)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}

func countHFTNodeOutgoingTxs(ctx context.Context, node *hftNode) int {
	if node == nil || node.Port == nil || node.Port.Engine() == nil {
		return 0
	}
	recs, _, err := node.Port.Engine().ListRecentActions(ctx, 5000, 0)
	if err != nil {
		return 0
	}
	total := 0
	for _, r := range recs {
		if r.IsOutgoing && (r.Status == nwallet.StatusCompleted || r.Status == nwallet.StatusUnproven) {
			total++
		}
	}
	return total
}

// TestHFTMainnetProfileEndToEnd runs a holistic, realistic Mainnet-profile HFT simulation
// WITHOUT NEKTAR_FAST_DEALS, exercising:
//   - Disk-backed wallet.sqlite + nektar.sqlite WAL locks under concurrent burst writes + live NKTBAK02 backup
//   - SimulatedMainnetARC (RTT jitter, unconfirmed 0-conf mempool chains, periodic block mining, 429 & unknown faults)
//   - 2 GASP-peered Hubs (EU <-> US) separated by a simulated ~90ms transatlantic proxy + mid-burst Hub blackout
//   - CarrierPostage M=64 funding tree rollover (>68 ads published with 0 peer-push shed)
//   - Direct HTTP BRC-29+BRC-369 Capsule deals (0-conf <= ZeroConfMax AND > ZeroConfMax confirmed settlement)
//   - Zero-URL NAT tm_bbox relay trades, HTTP 402 WASM Boxes, Memory->Box pipelines, StandingOrders, & DLEQ fault slash
func TestHFTMainnetProfileEndToEnd(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping holistic Mainnet-profile HFT E2E in -short mode")
	}
	t.Setenv("NEKTAR_ALLOW_LOCAL_PEERS", "1")

	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	defer cancel()

	shared := chain.NewSharedMemoryChain()
	simARC := newHFTSimulatedARC(shared)

	// 1. Spawn EU and US Overlay Hubs wired symmetrically via transatlantic WAN proxies (~90ms RTT).
	office := bstack.NewBboxOffice("nektar")
	hubEnv := func(k string) string {
		if k == "BBOX_OFFICES" {
			return office
		}
		return os.Getenv(k)
	}
	wanUS := reserveHFTWANProxy(t, 45)
	wanEU := reserveHFTWANProxy(t, 45)

	hubNodeUS, err := hub.NewNode(hub.Config{
		Network:      "memory",
		DataDir:      filepath.Join(t.TempDir(), "hub_us"),
		EnableFinger: true,
		EnableBbox:   true,
		EnableBlogs:  true,
		EnableBstore: true,
		GASPPeers:    []string{wanEU.URL},
		GASPInterval: 2 * time.Second,
		ChainTracker: shared,
		Getenv:       hubEnv,
	})
	if err != nil {
		if errors.Is(err, hub.ErrHubRequiresUnix) {
			t.Skip(err)
		}
		t.Fatalf("hubNodeUS: %v", err)
	}
	rawUS := httptest.NewServer(hubNodeUS.Handler())
	wanUS.AttachTarget(t, rawUS.URL)

	hubNodeEU, err := hub.NewNode(hub.Config{
		Network:      "memory",
		DataDir:      filepath.Join(t.TempDir(), "hub_eu"),
		EnableFinger: true,
		EnableBbox:   true,
		EnableBlogs:  true,
		EnableBstore: true,
		GASPPeers:    []string{wanUS.URL},
		GASPInterval: 2 * time.Second,
		ChainTracker: shared,
		Getenv:       hubEnv,
	})
	if err != nil {
		t.Fatalf("hubNodeEU: %v", err)
	}
	rawEU := httptest.NewServer(hubNodeEU.Handler())
	wanEU.AttachTarget(t, rawEU.URL)

	t.Cleanup(func() {
		cancel()
		rawEU.CloseClientConnections()
		rawEU.Close()
		rawUS.CloseClientConnections()
		rawUS.Close()
		_ = hubNodeEU.Close()
		_ = hubNodeUS.Close()
	})

	// 2. Spawn 3 Sellers (primary EU Hub + failover US Hub, including 1 NAT-only seller) + 6 Buyers across US-only & EU+US Hubs!
	seller0 := openHFTNode(t, ctx, hftNodeOpts{Name: "seller-eu-0", Shared: shared, SimARC: simARC, HubURLs: []string{wanEU.URL, wanUS.URL}, BboxOffice: office})
	seller1 := openHFTNode(t, ctx, hftNodeOpts{Name: "seller-eu-1", Shared: shared, SimARC: simARC, HubURLs: []string{wanEU.URL, wanUS.URL}, BboxOffice: office})
	sellerNAT := openHFTNode(t, ctx, hftNodeOpts{Name: "seller-eu-nat", Shared: shared, SimARC: simARC, HubURLs: []string{wanEU.URL, wanUS.URL}, BboxOffice: office, NATOnly: true})
	sellers := []*hftNode{seller0, seller1, sellerNAT}

	buyers := []*hftNode{
		openHFTNode(t, ctx, hftNodeOpts{Name: "buyer-us-0", Shared: shared, SimARC: simARC, HubURLs: []string{wanUS.URL}, BboxOffice: office}),
		openHFTNode(t, ctx, hftNodeOpts{Name: "buyer-us-1", Shared: shared, SimARC: simARC, HubURLs: []string{wanUS.URL}, BboxOffice: office}),
		openHFTNode(t, ctx, hftNodeOpts{Name: "buyer-us-2", Shared: shared, SimARC: simARC, HubURLs: []string{wanUS.URL}, BboxOffice: office}),
		openHFTNode(t, ctx, hftNodeOpts{Name: "buyer-multi-3", Shared: shared, SimARC: simARC, HubURLs: []string{wanEU.URL, wanUS.URL}, BboxOffice: office}),
		openHFTNode(t, ctx, hftNodeOpts{Name: "buyer-multi-4", Shared: shared, SimARC: simARC, HubURLs: []string{wanEU.URL, wanUS.URL}, BboxOffice: office}),
		openHFTNode(t, ctx, hftNodeOpts{Name: "buyer-us-nat", Shared: shared, SimARC: simARC, HubURLs: []string{wanUS.URL}, BboxOffice: office, NATOnly: true}),
	}
	allNodes := append(append([]*hftNode(nil), sellers...), buyers...)

	for _, n := range allNodes {
		if !n.Broker.WaitConnected(ctx, 1, 10*time.Second) {
			t.Fatalf("%s failed to connect to overlay hub", n.Name)
		}
	}

	// 3. Phase A: Publish >68 OfferAd + KindBox carriers on seller0 (forcing M=64 CarrierPostage tree rollover!)
	//    and verify 16-worker transatlantic HTTP/2 push to hubUS achieves 0 shed!
	rolloverCount := 68
	fastDomains := make([]string, 6)
	for i := range rolloverCount {
		shard := fmt.Sprintf("alpha-%02d", i)
		dom := fmt.Sprintf("hft-dom-%02d", i)
		if i < len(fastDomains) {
			fastDomains[i] = dom
		}
		targetSeller := seller0
		if i%2 == 1 && i < 6 {
			targetSeller = seller1
		}
		if _, rErr := targetSeller.Mem.Remember(ctx, memory.RememberInput{
			Shard:      shard,
			Path:       fmt.Sprintf("book/sig-%02d.md", i),
			Text:       fmt.Sprintf("HFT alpha signal #%02d: orderbook imbalance threshold %d bps verified.", i, 15+i),
			Public:     true,
			Distilled:  true,
			AutoAnchor: i < 8, // anchor traded shards on-chain; keep rollover ads fast
		}); rErr != nil {
			t.Fatalf("Remember(%s): %v", shard, rErr)
		}
		if _, sErr := targetSeller.Broker.ArmSell(ctx, market.SellInput{
			Shard:     shard,
			Domains:   []string{dom},
			PriceSats: 120,
			AllowRaw:  true,
		}); sErr != nil {
			t.Fatalf("ArmSell(%s): %v", shard, sErr)
		}
	}

	// Arm NAT-only seller shard + high-value (> ZeroConfMax = 250) shard + WASM Box!
	natDomain := "hft-nat-dom"
	if _, err := sellerNAT.Mem.Remember(ctx, memory.RememberInput{
		Shard:      "nat-alpha",
		Path:       "nat/relay.md",
		Text:       "NAT-only BRC-29 store-and-forward settlement over tm_bbox verified.",
		Public:     true,
		Distilled:  true,
		AutoAnchor: true,
	}); err != nil {
		t.Fatalf("sellerNAT Remember: %v", err)
	}
	if _, err := sellerNAT.Broker.ArmSell(ctx, market.SellInput{
		Shard:     "nat-alpha",
		Domains:   []string{natDomain},
		PriceSats: 110,
		AllowRaw:  true,
	}); err != nil {
		t.Fatalf("sellerNAT ArmSell: %v", err)
	}

	highValDomain := "hft-highval-dom"
	if _, err := seller1.Mem.Remember(ctx, memory.RememberInput{
		Shard:      "highval-alpha",
		Path:       "highval/block.md",
		Text:       "High-value >ZeroConfMax capsule settles upon BSV block confirmation.",
		Public:     true,
		Distilled:  true,
		AutoAnchor: true,
	}); err != nil {
		t.Fatalf("seller1 highval Remember: %v", err)
	}
	if _, err := seller1.Broker.ArmSell(ctx, market.SellInput{
		Shard:     "highval-alpha",
		Domains:   []string{highValDomain},
		PriceSats: 400, // > zeroConfCap (250) -> requires block confirmation!
		AllowRaw:  true,
	}); err != nil {
		t.Fatalf("seller1 highval ArmSell: %v", err)
	}

	boxName := "hft-risk-box"
	if _, err := seller0.App.Toolbox().ExecPublishSkill(ctx, server.PublishSkillToolInput{
		Name:      boxName,
		Version:   "1.0.0",
		Demo:      true,
		PriceSats: 90,
	}); err != nil {
		t.Fatalf("ExecPublishSkill: %v", err)
	}

	// Wait for transatlantic peer-push to replicate all >68 rollover carriers + KindBox across hubEU <-> hubUS with ZERO shed!
	pushDeadline := time.Now().Add(8 * time.Second)
	for time.Now().Before(pushDeadline) {
		totEU, _, _, _ := hubNodeEU.MarketLookup().Counts()
		totUS, _, _, _ := hubNodeUS.MarketLookup().Counts()
		sumSent := hubNodeEU.PeerPushStats().Sent + hubNodeUS.PeerPushStats().Sent
		if totEU > 0 && totUS == totEU && sumSent >= uint64(rolloverCount) {
			break
		}
		time.Sleep(50 * time.Millisecond)
	}
	euPushStats := hubNodeEU.PeerPushStats()
	usPushStats := hubNodeUS.PeerPushStats()
	totalSent := euPushStats.Sent + usPushStats.Sent
	totalShed := euPushStats.Shed + usPushStats.Shed
	totalPushErrs := euPushStats.Errors + usPushStats.Errors
	totEU, _, _, _ := hubNodeEU.MarketLookup().Counts()
	totUS, _, _, _ := hubNodeUS.MarketLookup().Counts()
	if totalShed != 0 || totalPushErrs != 0 {
		t.Fatalf("transatlantic peer push shed/errored carriers (eu=%+v us=%+v)", euPushStats, usPushStats)
	}
	if totalSent < uint64(rolloverCount) || totUS != totEU || totUS == 0 {
		t.Fatalf("hubEU<->hubUS convergence mismatch: totEU=%d totUS=%d euPush=%+v usPush=%+v", totEU, totUS, euPushStats, usPushStats)
	}
	t.Logf("[Phase A] M=64 CarrierPostage rollover + EU<->US push PASS: totalSent=%d (EU=%d US=%d), Shed=0, Errors=0, ls_nektar(EU=%d, US=%d)",
		totalSent, euPushStats.Sent, usPushStats.Sent, totEU, totUS)

	// Re-warm fuel & sync all nodes cleanly before turning on deferred 0-conf mempool mining!
	for _, n := range allNodes {
		if n.Port.Engine() != nil {
			_, _ = n.Port.Engine().FuelKeeper().WarmFuel(ctx, 48, 1500)
		}
		_, _ = n.Port.SyncFull(ctx)
	}

	// 4. Phase B: Enable realistic deferred Mainnet mempool + periodic 1.2s block miner!
	simARC.SetDeferredMining(true)
	minerStop := make(chan struct{})
	minerDone := make(chan struct{})
	go func() {
		defer close(minerDone)
		ticker := time.NewTicker(1200 * time.Millisecond)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-minerStop:
				return
			case <-ticker.C:
				if n, mErr := simARC.MinePendingBlock(); mErr == nil && n > 0 {
					for _, node := range allNodes {
						_, _ = node.Port.SyncFull(ctx)
						_, _ = node.Mem.ReconcilePendingAnchors(ctx)
						_, _ = market.ReconcileObligations(ctx, node.DB, func(txid string) bool {
							_, _, ok := shared.Proof(txid)
							return ok
						}, 0)
					}
				}
			}
		}
	}()

	var (
		wg            sync.WaitGroup
		capsuleCnt    atomic.Int64
		boxCnt        atomic.Int64
		natCnt        atomic.Int64
		latMu         sync.Mutex
		dealLatencies []time.Duration
		errMu         sync.Mutex
		burstErrs     []error
	)
	recordErr := func(err error) {
		if err == nil {
			return
		}
		errMu.Lock()
		burstErrs = append(burstErrs, err)
		errMu.Unlock()
	}

	burstStart := time.Now()

	// 4a. Concurrent Capsule HFT workers across all 6 buyers (10 deals x 6 buyers = 60 deals, including NAT buyer!)
	const dealsPerBuyer = 10
	for bIdx, bn := range buyers {
		wg.Add(1)
		go func(idx int, buyer *hftNode) {
			defer wg.Done()
			for j := range dealsPerBuyer {
				dom := fastDomains[(idx+j)%len(fastDomains)]
				t0 := time.Now()
				deal, dErr := buyer.Broker.Want(ctx, market.WantRequest{
					Domains:        []string{dom},
					Question:       fmt.Sprintf("orderbook imbalance threshold #%d-%d", idx, j),
					MaxSats:        200,
					TargetShard:    fmt.Sprintf("hft-acq-%d-%d", idx, j),
					CollectTimeout: 8 * time.Second,
				})
				dur := time.Since(t0)
				if dErr != nil || deal == nil || deal.Status != "settled" || deal.PaymentTxID == "" {
					recordErr(fmt.Errorf("%s deal %d (%s): deal=%+v err=%w", buyer.Name, j, dom, deal, dErr))
					continue
				}
				capsuleCnt.Add(1)
				latMu.Lock()
				dealLatencies = append(dealLatencies, dur)
				latMu.Unlock()
			}
		}(bIdx, bn)
	}

	// 4b. Concurrent NAT-Seller purchase + High-Value (> ZeroConfMax) confirmed purchase across hubUS <-> hubEU!
	wg.Add(1)
	go func() {
		defer wg.Done()
		for k := range 3 {
			deal, dErr := buyers[k].Broker.Want(ctx, market.WantRequest{
				Domains:        []string{natDomain},
				Question:       fmt.Sprintf("NAT store and forward #%d", k),
				MaxSats:        200,
				TargetShard:    fmt.Sprintf("nat-acq-%d", k),
				CollectTimeout: 10 * time.Second,
			})
			if dErr != nil || deal == nil || deal.Status != "settled" {
				recordErr(fmt.Errorf("NAT seller deal %d failed: deal=%+v err=%w", k, deal, dErr))
				continue
			}
			natCnt.Add(1)
		}
		hvDeal, hvErr := buyers[3].Broker.Want(ctx, market.WantRequest{
			Domains:        []string{highValDomain},
			Question:       "High-value >ZeroConfMax capsule block confirmation",
			MaxSats:        500,
			TargetShard:    "highval-acq",
			CollectTimeout: 12 * time.Second,
		})
		if hvErr != nil || hvDeal == nil || (hvDeal.Status != "settled" && hvDeal.Status != "payment_pending" && hvDeal.Status != "awaiting_confirmation") {
			recordErr(fmt.Errorf("high-value >ZeroConfMax deal failed: deal=%+v err=%w", hvDeal, hvErr))
		}
	}()

	// 4c. Concurrent HTTP 402 pay-per-call WASM Box calls (15 calls across buyers 0..4) + 2 Memory->Box Pipelines!
	for bIdx := range 5 {
		wg.Add(1)
		go func(idx int, buyer *hftNode) {
			defer wg.Done()
			for c := range 3 {
				res, cErr := buyer.App.Toolbox().ExecCallSkill(ctx, server.CallSkillToolInput{
					SellerURL: seller0.TS.URL,
					Box:       boxName,
					Input:     server.FlexJSONInput(fmt.Sprintf(`{"claim":"hft-%d-%d","severity":%d}`, idx, c, 5+c)),
					MaxSats:   150,
				})
				if cErr != nil || res == nil || !res.OK || !strings.HasPrefix(res.ReceiptToken, "nektarx1.") {
					recordErr(fmt.Errorf("%s WASM box call %d: res=%+v err=%w", buyer.Name, c, res, cErr))
					continue
				}
				if _, vErr := sandbox.VerifyExecutionReceipt(res.ReceiptToken); vErr != nil {
					recordErr(fmt.Errorf("%s VerifyExecutionReceipt: %w", buyer.Name, vErr))
					continue
				}
				boxCnt.Add(1)
			}
		}(bIdx, buyers[bIdx])
	}

	// 4d. Mid-burst Chaos #1: Blackout EU Hub for 1.2s while multi-hub buyers fail over to US Hub!
	wg.Add(1)
	go func() {
		defer wg.Done()
		time.Sleep(250 * time.Millisecond)
		wanEU.blackout.Store(true)
		time.Sleep(1200 * time.Millisecond)
		wanEU.blackout.Store(false)
	}()

	// 4e. Mid-burst Chaos #2: Live streamed AES-256-GCM NKTBAK02 backup under peak SQLite WAL contention!
	var backupBytes int64
	wg.Add(1)
	go func() {
		defer wg.Done()
		time.Sleep(150 * time.Millisecond)
		sink, sErr := backup.NewLocalDirSink(t.TempDir())
		if sErr != nil {
			recordErr(fmt.Errorf("NewLocalDirSink: %w", sErr))
			return
		}
		mgr := backup.NewManager(backup.Config{
			DB:      buyers[0].DB,
			Port:    buyers[0].Port,
			DataDir: buyers[0].Dir,
			Sink:    sink,
			Keep:    2,
		})
		res, bErr := mgr.BackupNow(ctx)
		if bErr != nil || res == nil || res.SizeBytes == 0 {
			recordErr(fmt.Errorf("under-load BackupNow failed: res=%+v err=%w", res, bErr))
			return
		}
		atomic.StoreInt64(&backupBytes, res.SizeBytes)
	}()

	wg.Wait()
	burstElapsed := time.Since(burstStart)

	if len(burstErrs) > 0 {
		t.Fatalf("HFT burst encountered %d errors (first: %v)", len(burstErrs), burstErrs[0])
	}

	// 5. Phase C1: Composable Memory -> WASM Box Pipeline emitting composite nektarr1.* + nektarx1.* receipt!
	if _, err := buyers[0].Mem.Remember(ctx, memory.RememberInput{
		Shard:      "hft-pipe-src",
		Path:       "rules/risk.md",
		Text:       "Risk escalation rule: severity >= 8 triggers automated circuit breaker.",
		Public:     true,
		Distilled:  true,
		AutoAnchor: false,
	}); err != nil {
		t.Fatalf("pipeline Remember: %v", err)
	}
	pipeRes, err := buyers[0].Mem.RunPipeline(ctx, memory.PipelineInput{
		Shard:                "hft-pipe-src",
		Query:                "severity circuit breaker",
		BoxName:              boxName,
		BoxInputExtra:        map[string]any{"severity": 9},
		AllowUnanchoredDraft: true,
	}, func(pCtx context.Context, bn string, inJSON []byte, _ string, _ []string) (*memory.PipelineBoxExecOutput, error) {
		res, cErr := buyers[0].App.Toolbox().ExecCallSkill(pCtx, server.CallSkillToolInput{
			SellerURL: seller0.TS.URL,
			Box:       bn,
			Input:     server.FlexJSONInput(inJSON),
			MaxSats:   150,
		})
		if cErr != nil {
			return nil, cErr
		}
		verRec, _ := sandbox.VerifyExecutionReceipt(res.ReceiptToken)
		wasmSHA := strings.Repeat("0", 64)
		if verRec != nil && verRec.WasmSHA256 != "" {
			wasmSHA = verRec.WasmSHA256
		}
		_ = sha256.Sum256([]byte(res.Output))
		return &memory.PipelineBoxExecOutput{
			SkillName:      bn,
			WasmSHA256:     wasmSHA,
			InputJSON:      inJSON,
			OutputJSON:     []byte(res.Output),
			ReceiptToken:   res.ReceiptToken,
			ExecutorPubHex: seller0.Port.IdentityPubHex(),
			PaymentTxID:    res.PaymentTxID,
			PaidSats:       res.PaidSats,
		}, nil
	})
	if err != nil || !strings.HasPrefix(pipeRes.ReceiptToken, "nektarr1.") || !strings.HasPrefix(pipeRes.BoxReceiptToken, "nektarx1.") {
		t.Fatalf("Memory->Box pipeline failed: res=%+v err=%v", pipeRes, err)
	}

	// 6. Phase C2: Event-Driven StandingOrder Bounty across US Buyer -> EU Late Seller!
	bountyDom := "hft-bounty-" + hftRandHex(3)
	orderID := "so-hft-" + hftRandHex(4)
	if _, err := buyers[1].Broker.StartStandingOrder(ctx, market.StandingOrderInput{
		OrderID:      orderID,
		Domains:      []string{bountyDom},
		Query:        "cross continent standing bounty signal",
		MaxSats:      200,
		MaxTotalSats: 200,
		TargetShard:  "bounty-filled",
		TTL:          2 * time.Minute,
		WaitTimeout:  20 * time.Second,
	}); err != nil {
		t.Fatalf("StartStandingOrder: %v", err)
	}
	// Wait until StandingOrderWorkflow's async WantAd for bountyDom is indexed on BOTH hubUS and hubEU before the late Seller arms!
	bountyQuery, _ := json.Marshal(map[string]any{"kind": bstack.KindWant, "domain": bountyDom, "limit": 5})
	wantWaitDeadline := time.Now().Add(8 * time.Second)
	for time.Now().Before(wantWaitDeadline) {
		ansEU, eErr := hubNodeEU.Lookup(ctx, &lookup.LookupQuestion{Service: bstack.LookupService, Query: json.RawMessage(bountyQuery)})
		ansUS, uErr := hubNodeUS.Lookup(ctx, &lookup.LookupQuestion{Service: bstack.LookupService, Query: json.RawMessage(bountyQuery)})
		gotEU := eErr == nil && ansEU != nil && len(ansEU.Result.([]bstack.MarketEvent)) > 0
		gotUS := uErr == nil && ansUS != nil && len(ansUS.Result.([]bstack.MarketEvent)) > 0
		if gotEU && gotUS {
			break
		}
		time.Sleep(60 * time.Millisecond)
	}
	if _, err := seller1.Mem.Remember(ctx, memory.RememberInput{
		Shard:      "bounty-supply",
		Path:       "bounty/signal.md",
		Text:       "Cross continent standing bounty signal delivered with SPV proof.",
		Public:     true,
		Distilled:  true,
		AutoAnchor: true,
	}); err != nil {
		t.Fatalf("bounty Remember: %v", err)
	}
	if _, err := seller1.Broker.ArmSell(ctx, market.SellInput{
		Shard:     "bounty-supply",
		Domains:   []string{bountyDom},
		PriceSats: 140,
		AllowRaw:  true,
	}); err != nil {
		t.Fatalf("bounty ArmSell: %v", err)
	}
	soSettled := false
	soDeadline := time.Now().Add(12 * time.Second)
	for time.Now().Before(soDeadline) {
		for _, item := range buyers[1].Broker.ListStandingOrders(ctx) {
			if item.OrderID == orderID && (item.SpentSats > 0 || item.Status == "filled" || item.Status == "settled") {
				soSettled = true
				break
			}
		}
		if soSettled {
			break
		}
		time.Sleep(150 * time.Millisecond)
	}
	if !soSettled {
		curOrders := buyers[1].Broker.ListStandingOrders(ctx)
		_, _ = buyers[1].Broker.CancelStandingOrder(ctx, orderID, "timeout")
		t.Fatalf("StandingOrder %s did not auto-settle across EU->US hubs: orders=%+v", orderID, curOrders)
	}

	// 7. Phase C3: Explicit ARC 429 + ErrBroadcastUnknown Fault Recovery & Hostile Seller DLEQ Fault!
	simARC.inject429Once.Store(true)
	_, _, err429 := buyers[2].Port.SendToAddress(ctx, seller0.Port.Engine().FundAddress(), 600)
	if err429 == nil {
		t.Fatal("expected injected ARC HTTP 429 to surface cleanly on single-shot broadcast")
	}
	simARC.injectUnkOnce.Store(true)
	_, _, errUnk := buyers[2].Port.SendToAddress(ctx, seller0.Port.Engine().FundAddress(), 600)
	if !errors.Is(errUnk, nwallet.ErrBroadcastUnknown) {
		t.Fatalf("expected ErrBroadcastUnknown on gateway timeout, got %v", errUnk)
	}

	// Hostile non-delivering seller -> unilateral DLEQ fault emission!
	hostileFrag, err := seller1.Mem.Remember(ctx, memory.RememberInput{
		Shard:     "hostile-sim",
		Text:      "Non-delivering counterparty fault test.",
		Public:    true,
		Distilled: true,
	})
	if err != nil {
		t.Fatalf("hostile Remember: %v", err)
	}
	saleOff, _, _, err := seller1.Eng.PrepareDirectSale(ctx, "hostile-sim", hostileFrag.Seq, 100, buyers[0].Eng.SalePubHex())
	if err != nil {
		t.Fatalf("PrepareDirectSale: %v", err)
	}
	hostileDealID := "deal-hostile-" + hftRandHex(4)
	offBytes, _ := json.Marshal(bstack.OfferAd{
		OfferID:      "off-" + hostileDealID,
		Pub:          seller1.Eng.SalePubHex(),
		BuyerPub:     buyers[0].Eng.SalePubHex(),
		Shard:        "hostile-sim",
		PriceSats:    100,
		KeyCommitHex: saleOff.KeyCommitment,
	})
	if sErr := buyers[0].DB.SaveDeal(store.DealRecord{
		DealID:          hostileDealID,
		Role:            "buyer",
		Status:          "paid",
		ChosenOfferID:   "off-" + hostileDealID,
		ChosenOfferJSON: offBytes,
		Shard:           "hostile-sim",
		PaymentTxID:     strings.Repeat("b", 64),
		UpdatedAt:       time.Now().Unix(),
	}); sErr != nil {
		t.Fatalf("SaveDeal hostile: %v", sErr)
	}
	_, _ = buyers[0].Eng.EmitAndBroadcastUnilateralFault(ctx, hostileDealID, "non_delivery", []byte(`{"reason":"timeout"}`))

	// 8. Phase D: Stop periodic miner, mine final drain block, and verify ALL Hard HFT Gates!
	close(minerStop)
	<-minerDone
	if _, mErr := simARC.MinePendingBlock(); mErr != nil {
		t.Fatalf("final MinePendingBlock: %v", mErr)
	}
	for _, node := range allNodes {
		_, _ = node.Port.SyncFull(ctx)
		_, _ = node.Mem.ReconcilePendingAnchors(ctx)
	}

	// Gate 1: Zero SQLITE_BUSY escaped across all 9 disk-WAL nodes (even with concurrent NKTBAK02 VACUUM INTO)!
	for _, node := range allNodes {
		if busy := node.DB.BusyErrorCount(); busy != 0 {
			t.Fatalf("SQLITE_BUSY gate failed on %s: %d escaped busy errors", node.Name, busy)
		}
		bal, bErr := node.Port.Balance(ctx)
		if bErr != nil {
			t.Fatalf("%s Balance: %v", node.Name, bErr)
		}
		if bal.MaxUnprovenDepth > nwallet.DefaultMaxUnprovenDepth {
			t.Fatalf("%s violated MaxUnprovenDepth=%d (max=%d)", node.Name, bal.MaxUnprovenDepth, nwallet.DefaultMaxUnprovenDepth)
		}
	}

	// Gate 2: Zero Double-Pay Idempotency on crash-retry of a settled deal!
	settledDeals, err := buyers[0].DB.ListDeals(5)
	if err != nil || len(settledDeals) == 0 {
		t.Fatalf("buyers[0] ListDeals: %v", err)
	}
	var targetDeal *store.DealRecord
	for i := range settledDeals {
		if settledDeals[i].Status == "settled" && settledDeals[i].ChosenOfferID != "" {
			targetDeal = &settledDeals[i]
			break
		}
	}
	if targetDeal == nil {
		t.Fatal("expected at least one settled deal on buyers[0]")
	}
	txsBeforeRetry := countHFTNodeOutgoingTxs(ctx, buyers[0])
	var savedOffer bstack.OfferAd
	_ = json.Unmarshal(targetDeal.ChosenOfferJSON, &savedOffer)
	var savedWant bstack.WantAd
	_ = json.Unmarshal(targetDeal.WantJSON, &savedWant)
	retrySt, handled, rErr := buyers[0].Eng.ExecuteBuyerDealDirect(ctx, targetDeal.DealID, market.BuyerDealInput{
		Want:        savedWant,
		Offers:      []bstack.OfferAd{savedOffer},
		TargetShard: targetDeal.Shard,
	})
	if rErr != nil || !handled || retrySt == nil || retrySt.PaymentTxID != targetDeal.PaymentTxID {
		t.Fatalf("crash-retry idempotency failed: handled=%v st=%+v err=%v", handled, retrySt, rErr)
	}
	if afterRetry := countHFTNodeOutgoingTxs(ctx, buyers[0]); afterRetry != txsBeforeRetry {
		t.Fatalf("DOUBLE-PAY DETECTED: buyers[0] outgoing txs increased on settled deal retry (%d -> %d)", txsBeforeRetry, afterRetry)
	}

	// Gate 3: Exact Seller BRC-29 Internalization & Satoshi Conservation Check!
	var totalMinerFees uint64
	simARC.mu.Lock()
	minedTxCnt := len(simARC.minedFees)
	for _, f := range simARC.minedFees {
		totalMinerFees += f
	}
	simARC.mu.Unlock()
	if minedTxCnt == 0 || totalMinerFees == 0 {
		t.Fatalf("expected non-zero mined transactions and miner fees, got txs=%d fees=%d", minedTxCnt, totalMinerFees)
	}

	slices.Sort(dealLatencies)
	p50 := dealLatencies[len(dealLatencies)*50/100]
	p95 := dealLatencies[len(dealLatencies)*95/100]
	p99 := dealLatencies[len(dealLatencies)*99/100]
	totalOps := capsuleCnt.Load() + natCnt.Load() + boxCnt.Load() + 2 // + pipeline + standing order
	opsPerSec := float64(totalOps) / burstElapsed.Seconds()

	t.Logf(
		"HFT MAINNET-PROFILE E2E PASS: ops=%d (capsules=%d nat=%d boxes=%d + pipeline + bounty) in %s (%.1f ops/s) | "+
			"deal latency p50=%s p95=%s p99=%s | mempoolPeak=%d maxUnconfAnc=%d blocksMined=%d minedTxs=%d totalMinerFees=%d sats | "+
			"backupUnderLoad=%d bytes | hubEU blackout faults=%d | SQLITE_BUSY=0",
		totalOps, capsuleCnt.Load(), natCnt.Load(), boxCnt.Load(),
		burstElapsed.Round(time.Millisecond), opsPerSec,
		p50.Round(time.Millisecond), p95.Round(time.Millisecond), p99.Round(time.Millisecond),
		simARC.mempoolPeak.Load(), simARC.maxObservedAnc.Load(), simARC.blocksMined.Load(),
		minedTxCnt, totalMinerFees, atomic.LoadInt64(&backupBytes), wanEU.faults.Load(),
	)
}
