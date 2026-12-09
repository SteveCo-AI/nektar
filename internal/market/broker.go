package market

import (
	"context"
	crand "crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"log"
	"net/http"
	"net/netip"
	"net/url"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	lru "github.com/hashicorp/golang-lru/v2"
	"github.com/lightwebinc/bcommon/engineask"
	"github.com/lightwebinc/bstore/auth104"

	"github.com/kryptokrates/nektar/internal/autonomy"
	"github.com/kryptokrates/nektar/internal/bstack"
	"github.com/kryptokrates/nektar/internal/core"
	"github.com/kryptokrates/nektar/internal/discovery"
	"github.com/kryptokrates/nektar/internal/eventbus"
	"github.com/kryptokrates/nektar/internal/fabric"
	"github.com/kryptokrates/nektar/internal/memory"
	"github.com/kryptokrates/nektar/internal/telemetry"
)

const (
	maxPendingSalesTotal    = 65536
	maxPendingSalesPerBuyer = 4096
	maxSeenBboxNonces       = 65536
	maxBboxExpected         = 16384
	bboxExpectedTTLSeconds  = 1800
	maxConcurrentQuotes     = 128
	maxMarketTapeEvents     = 64
	bboxWorkerPoolSize      = 16
)

// Broker drives autonomous agent-to-agent and agent-to-Hub knowledge trading over
// RFC-004 1BSV BRC-223 topic-selective multicast + native Lightweb tm_bbox_<office> carriers.
type Broker struct {
	mem        *memory.Service
	engine     *Engine
	disc       *discovery.Service
	cfg        BrokerConfig
	httpClient *http.Client
	sseClient  *http.Client
	quoteSem   chan struct{}
	bgSem      chan struct{}
	bboxWorkCh chan bboxWorkItem

	bboxPostageMu     sync.Mutex
	bboxPostage       *bstack.CarrierPostage
	walletBboxPostage *bstack.CarrierPostage

	mu                   sync.RWMutex
	workflows            *WorkflowClient
	matcher              Matcher
	watchdog             *autonomy.Watchdog
	subSup               *SubscriptionSupervisor
	fabricSub            *fabric.Subscriber
	ssePushCancels       map[string]context.CancelFunc
	ssePushTopics        map[string]string
	ssePushLive          map[string]bool
	ssePushUnsupported   map[string]bool
	engineAskCancels     map[string]context.CancelFunc
	planeHosts           map[string]bool
	wantDomains           map[string]int
	wantDomainStickyUntil map[string]int64
	lastPendingSweepUnix  int64
	pendingSales          map[string]*pendingSale
	catalogOffers         map[string]string // lower(shard) -> published Hub catalog OfferID
	pendingConfirmations map[string]*pendingConfirmEntry // txid -> over-cap payment waiting for settleDepth
	offerInbox           map[string]chan bstack.OfferAd
	bboxReplies          map[string]chan PurchaseResponse
	bboxBoxReplies       map[string]chan bstack.BboxBoxResultSpec
	bboxBoxExpected      map[string]string
	bboxExpected         map[string]string // offerID -> expected sellerPub
	bboxWantByOffer      map[string]string // offerID -> wantID (for BuyerDeal/deliverKey wakeup)
	bboxExpectedAt       map[string]int64  // offerID -> registered unix timestamp (bounded TTL eviction)
	activeLoops          map[string]context.CancelFunc
	feedSubs             map[string]*planeFeedSub // tm_nektar_<net>_feed_<alpha16> -> Grade S multicast key
	seenWants            *seenRing                // wantID O(1) FIFO ring (bounded)
	seenBboxNonces       map[string]int64 // sender:nonce -> seenUnix (bounded replay guard)
	seenLookupOutpoints  *seenRing        // host|txid.vout O(1) FIFO ring (bounded lookup dedup)
	inFlightBboxTxs      map[string]bool  // txid -> worker currently processing handleBboxItem
	packs                []bstack.PackRef
	bountyDoms           []string
	marketTape           []MarketTapeEvent
	tapeListeners        []func(event string, ev MarketTapeEvent)

	hubCursors            map[string]int64
	dirtyCursors          map[string]int64
	lastPublishedFingerFP string
	lastSellActivityUnix  atomic.Int64

	repMu           sync.Mutex
	hasDirtyRep     atomic.Bool
	dirtyRepOnts    map[string]struct{}
	repWakeCh       chan struct{}
	boxCandCache    *lru.Cache[string, cachedBoxCandidates]
	attestSyncCache *lru.Cache[string, int64]
	warmSellers     *lru.Cache[string, []warmSellerEntry]
	tabUnsupported  *lru.Cache[string, int64]

	startMu         sync.Mutex
	skillPayMu      sync.Mutex
	purchaseStripes [64]sync.Mutex
	tabOpenStripes  [32]sync.Mutex
	started         bool
	stopping   bool
	runCtx     context.Context
	stopCancel context.CancelFunc
	wg         sync.WaitGroup

	sseConnected       atomic.Int64
	postageWarmRunning atomic.Bool
	sseConnCh    chan struct{}
	lookupWakeCh chan struct{}
	bboxWakeCh   chan struct{}
	sseWakes                  atomic.Int64
	pollWakes                 atomic.Int64
	bboxWakes                 atomic.Int64
	offerVerifyTransportDrops atomic.Int64
	telMu                     sync.RWMutex
	tel                       *telemetry.Collector
	auth104Once               sync.Once
	auth104Srv                *auth104.Server
}

// Telemetry returns the Broker's Prometheus/OpenMetrics collector (never nil once NewBroker runs).
func (b *Broker) Telemetry() *telemetry.Collector {
	if b == nil {
		return nil
	}
	b.telMu.RLock()
	t := b.tel
	b.telMu.RUnlock()
	return t
}

// SetTelemetry binds a shared telemetry.Collector across server, hub, and market.
func (b *Broker) SetTelemetry(c *telemetry.Collector) {
	if b == nil || c == nil {
		return
	}
	b.telMu.Lock()
	b.tel = c
	b.telMu.Unlock()
}

func (b *Broker) snapshotBboxPostages() (sale, wallet *bstack.CarrierPostage) {
	if b == nil {
		return nil, nil
	}
	b.bboxPostageMu.Lock()
	sale = b.bboxPostage
	wallet = b.walletBboxPostage
	b.bboxPostageMu.Unlock()
	return sale, wallet
}

// PostageDepths returns remaining carrier slots for initialized bbox postage trees (0 if cold/uninitialized).
func (b *Broker) PostageDepths() map[string]int {
	out := map[string]int{
		"bbox_sale":   0,
		"bbox_wallet": 0,
	}
	if b == nil {
		return out
	}
	bp, wbp := b.snapshotBboxPostages()
	if bp != nil {
		out["bbox_sale"] = bp.PostageDepth()
	}
	if wbp != nil {
		out["bbox_wallet"] = wbp.PostageDepth()
	}
	return out
}

// NewBroker constructs a live Broker attached to mem, engine, and disc, syncing persisted operator policies.
func NewBroker(mem *memory.Service, engine *Engine, disc *discovery.Service, cfg BrokerConfig) *Broker {
	if cfg.BboxOffice == "" || strings.EqualFold(cfg.BboxOffice, "default") {
		if cfg.Hub != nil && cfg.Hub.DefaultBboxOffice() != "" {
			cfg.BboxOffice = cfg.Hub.DefaultBboxOffice()
		} else if mem != nil && mem.DB() != nil {
			var saved string
			if ok, _ := mem.DB().GetJSON("local_bbox_office_v1", &saved); ok && saved != "" {
				cfg.BboxOffice = bstack.NormalizeBboxOffice(saved)
			} else {
				cfg.BboxOffice = bstack.NewBboxOffice("nektar")
				_ = mem.DB().SetJSON("local_bbox_office_v1", cfg.BboxOffice)
			}
		} else {
			cfg.BboxOffice = bstack.NewBboxOffice("nektar")
		}
	} else {
		cfg.BboxOffice = bstack.NormalizeBboxOffice(cfg.BboxOffice)
	}
	if cfg.CollectTimeout <= 0 {
		if mem != nil && mem.Chain() != nil && (mem.Chain().Network() == "main" || mem.Chain().Network() == "testnet") {
			cfg.CollectTimeout = 45 * time.Second
		} else {
			cfg.CollectTimeout = 4 * time.Second
		}
	}
	if cfg.GraceTimeout <= 0 {
		if cfg.Matcher != nil && cfg.Matcher.DefaultMode() != AIModeOff {
			cfg.GraceTimeout = 500 * time.Millisecond
		} else {
			cfg.GraceTimeout = 50 * time.Millisecond
		}
	}
	netName := ""
	if mem != nil && mem.Chain() != nil {
		netName = mem.Chain().Network()
	}
	hc := cfg.HTTPClient
	if hc == nil {
		hc = core.SafeHTTPClientForNetwork(netName, 15*time.Second)
	}
	sseHC := core.SafeHTTPClientForNetwork(netName, 0)
	if err := SyncPolicyFromDB(mem.DB(), engine.Policy()); err != nil {
		log.Printf("market: initial policy sync from DB: %v", err)
	}
	boxCache, _ := lru.New[string, cachedBoxCandidates](256)
	attCache, _ := lru.New[string, int64](1024)
	warmCache, _ := lru.New[string, []warmSellerEntry](256)
	tabUnsupCache, _ := lru.New[string, int64](256)
	b := &Broker{
		mem:                   mem,
		engine:                engine,
		disc:                  disc,
		cfg:                   cfg,
		httpClient:            hc,
		sseClient:             sseHC,
		quoteSem:              make(chan struct{}, maxConcurrentQuotes),
		bgSem:                 make(chan struct{}, 256),
		bboxWorkCh:            make(chan bboxWorkItem, 256),
		workflows:             cfg.WorkflowClient,
		matcher:               cfg.Matcher,
		watchdog:              cfg.Watchdog,
		engineAskCancels:      make(map[string]context.CancelFunc),
		planeHosts:            make(map[string]bool),
		wantDomains:           make(map[string]int),
		wantDomainStickyUntil: make(map[string]int64),
		pendingSales:          make(map[string]*pendingSale),
		catalogOffers:         make(map[string]string),
		pendingConfirmations:  make(map[string]*pendingConfirmEntry),
		offerInbox:            make(map[string]chan bstack.OfferAd),
		bboxReplies:           make(map[string]chan PurchaseResponse),
		bboxBoxReplies:        make(map[string]chan bstack.BboxBoxResultSpec),
		bboxBoxExpected:       make(map[string]string),
		bboxExpected:          make(map[string]string),
		bboxWantByOffer:       make(map[string]string),
		bboxExpectedAt:        make(map[string]int64),
		activeLoops:           make(map[string]context.CancelFunc),
		feedSubs:              make(map[string]*planeFeedSub),
		seenWants:             newSeenRing(4096),
		seenBboxNonces:        make(map[string]int64),
		seenLookupOutpoints:   newSeenRing(maxSeenLookupOutpoints),
		inFlightBboxTxs:       make(map[string]bool),
		hubCursors:            make(map[string]int64),
		dirtyCursors:          make(map[string]int64),
		dirtyRepOnts:          make(map[string]struct{}),
		repWakeCh:             make(chan struct{}, 1),
		boxCandCache:          boxCache,
		attestSyncCache:       attCache,
		warmSellers:           warmCache,
		tabUnsupported:        tabUnsupCache,
		sseConnCh:             make(chan struct{}, 1),
		lookupWakeCh:          make(chan struct{}, 1),
		bboxWakeCh:            make(chan struct{}, 1),
		tel:                   telemetry.NewCollector(netName),
	}
	if mem != nil && mem.DB() != nil {
		mem.DB().SetReputationReadHook(b.flushDirtyReputation)
	}
	if engine != nil {
		engine.SetBroker(b)
		if cfg.Matcher != nil {
			engine.SetMatcher(cfg.Matcher)
		}
		if disc != nil && engine.Policy() != nil {
			disc.SetHubFeePolicy(engine.Policy().CanPayHubFee, engine.Policy().RecordHubFeeSpend)
		}
	}
	b.subSup = NewSubscriptionSupervisor(mem, engine, SubscriptionSupervisorConfig{
		Watchdog:   cfg.Watchdog,
		HTTPClient: sseHC,
		OnUpdate: func(ev, subID string) {
			if cfg.OnStateChange != nil {
				cfg.OnStateChange(ev, map[string]string{"subId": subID})
			}
		},
	})
	b.restorePersistedState()
	return b
}

// WakeBbox triggers an immediate non-blocking drain of pending NAT bbox carriers via bbox/reader.Client (zero polling).
func (b *Broker) WakeBbox() {
	if b == nil || b.bboxWakeCh == nil {
		return
	}
	select {
	case b.bboxWakeCh <- struct{}{}:
	default:
	}
}

func (b *Broker) signalSSEConnected() {
	if b == nil || b.sseConnCh == nil {
		return
	}
	select {
	case b.sseConnCh <- struct{}{}:
	default:
	}
}

// WaitConnected blocks until at least minHosts hub connections AND their active push subscriptions
// (BRC-223 fabric or /v1/events/topics SSE) have completed initial handshake, waking immediately via sseConnCh.
func (b *Broker) WaitConnected(ctx context.Context, minHosts int64, timeout time.Duration) bool {
	if minHosts <= 0 {
		return true
	}
	isReady := func() bool {
		return b.sseConnected.Load() >= minHosts && b.isHostPushReady(minHosts)
	}
	if isReady() {
		return true
	}
	timer := time.NewTimer(timeout)
	defer timer.Stop()
	for {
		if isReady() {
			return true
		}
		select {
		case <-ctx.Done():
			return false
		case <-timer.C:
			return isReady()
		case <-b.sseConnCh:
		}
	}
}

func (b *Broker) Engine() *Engine               { return b.engine }
func (b *Broker) Discovery() *discovery.Service { return b.disc }
func (b *Broker) Subscriptions() *SubscriptionSupervisor {
	if b == nil {
		return nil
	}
	return b.subSup
}
func (b *Broker) Watchdog() *autonomy.Watchdog {
	if b == nil {
		return nil
	}
	b.mu.RLock()
	w := b.watchdog
	b.mu.RUnlock()
	return w
}
func (b *Broker) SetWatchdog(w *autonomy.Watchdog) {
	if b == nil {
		return
	}
	b.mu.Lock()
	b.watchdog = w
	b.mu.Unlock()
	if b.subSup != nil {
		b.subSup.SetWatchdog(w)
	}
}
func (b *Broker) PubHex() string    { return b.engine.salePubHex() }
func (b *Broker) PublicURL() string { return strings.TrimRight(b.cfg.PublicURL, "/") }
func (b *Broker) SetWorkflowClient(wc *WorkflowClient) {
	b.mu.Lock()
	b.workflows = wc
	b.mu.Unlock()
}
func (b *Broker) WorkflowClient() *WorkflowClient {
	b.mu.RLock()
	wc := b.workflows
	b.mu.RUnlock()
	if wc == nil && b.engine != nil {
		wc = b.engine.WorkflowClient()
	}
	return wc
}
func (b *Broker) EnsureWorkflowClient() (*WorkflowClient, error) {
	if wc := b.WorkflowClient(); wc != nil && wc.IsRunning() {
		return wc, nil
	}
	if b.engine == nil {
		return nil, errors.New("market: engine unavailable")
	}
	wc, err := b.engine.EnsureWorkflows()
	if err != nil {
		return nil, err
	}
	b.SetWorkflowClient(wc)
	return wc, nil
}
func (b *Broker) SetMatcher(m Matcher) {
	b.mu.Lock()
	b.matcher = m
	b.mu.Unlock()
	if b.engine != nil {
		b.engine.SetMatcher(m)
	}
}
func (b *Broker) Matcher() Matcher {
	b.mu.RLock()
	m := b.matcher
	b.mu.RUnlock()
	if m == nil && b.engine != nil {
		return b.engine.Matcher()
	}
	return m
}
func (b *Broker) MatcherMetrics() MatcherMetrics {
	if m := b.Matcher(); m != nil {
		return m.MetricsSnapshot()
	}
	return MatcherMetrics{}
}

// ActiveNetworkTopics returns deduplicated live user topics currently advertised by
// active peers and local listings (excluding synthetic cluster:* tags) for dynamic
// non-hierarchical Jev topic correlation.
func (b *Broker) ActiveNetworkTopics() []string {
	if b == nil {
		return nil
	}
	var raw []string
	if b.disc != nil {
		for _, p := range b.disc.Peers() {
			raw = append(raw, p.SellDomains...)
			raw = append(raw, p.BountyDomains...)
		}
	}
	raw = append(raw, b.activeListingDomains()...)
	return normalizePeerTopicList("", raw)
}

func (b *Broker) activeListingDomains() []string {
	if b.mem == nil || b.mem.DB() == nil {
		return nil
	}
	listings, err := b.mem.DB().ListSellListings()
	if err != nil {
		return nil
	}
	var out []string
	for _, l := range listings {
		if l.Active {
			out = append(out, l.Domains...)
		}
	}
	return out
}

func (b *Broker) SetPublicURL(u string) {
	b.mu.Lock()
	b.cfg.PublicURL = strings.TrimRight(u, "/")
	b.mu.Unlock()
}

func (b *Broker) runOutboxDeliveryRecoveryLoop(ctx context.Context) {
	if b.engine == nil {
		return
	}
	// Immediate boot drain so crashes right after BSV broadcast settle within milliseconds of restart.
	b.engine.RetryPendingPurchaseDeliveries(ctx)
	ticker := time.NewTicker(5 * time.Second)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			b.engine.RetryPendingPurchaseDeliveries(ctx)
		}
	}
}
func (b *Broker) SetAdvertisedPacks(packs []bstack.PackRef, bountyDomains []string) {
	b.mu.Lock()
	b.packs = append([]bstack.PackRef(nil), packs...)
	b.bountyDoms = append([]string(nil), bountyDomains...)
	b.mu.Unlock()
}

// AdvertisedPacks returns a copy of explicitly published starter/public packs.
func (b *Broker) AdvertisedPacks() []bstack.PackRef {
	b.mu.RLock()
	defer b.mu.RUnlock()
	return append([]bstack.PackRef(nil), b.packs...)
}

// Start launches per-host SSE market subscribers, BRC-223 UDP fabric subscription (auto-discovered
// from manifest metanet.brc223.udpAddr + NEKTAR_FABRIC_UPSTREAM), loopback engineask.Asker topic
// leasing, and the event-driven native bbox inbox consumer (ZERO polling loops).
func (b *Broker) Start(ctx context.Context) {
	b.startMu.Lock()
	if b.started {
		b.startMu.Unlock()
		return
	}
	b.stopping = false
	b.started = true
	runCtx, cancel := context.WithCancel(ctx)
	b.runCtx = runCtx
	b.stopCancel = cancel
	b.startMu.Unlock()

	b.ensureHostLoops(runCtx)
	if b.subSup != nil {
		if err := b.subSup.Start(runCtx); err != nil {
			log.Printf("market: start subscription supervisor: %v", err)
		}
	}
	if b.cfg.Hub != nil {
		elected := b.electedPlaneTopics()
		b.syncLocalEngineAskers(runCtx, elected)
		b.wg.Go(func() {
			b.startFabricSubscriber(runCtx, elected)
			b.syncHostSSEPush(runCtx, b.electedPlaneTopics())
		})
	} else {
		// Never block Broker.Start on HTTP /manifest.json or DiscoverFabricAddrs network timeouts.
		b.wg.Go(func() {
			elected := b.electedPlaneTopics()
			b.startFabricSubscriber(runCtx, elected)
			b.syncHostSSEPush(runCtx, b.electedPlaneTopics())
		})
	}
	for range bboxWorkerPoolSize {
		b.wg.Go(func() {
			b.runBboxWorker(runCtx)
		})
	}
	b.wg.Go(func() {
		b.runOutboxDeliveryRecoveryLoop(runCtx)
	})
	if b.mem != nil && b.mem.Chain() != nil {
		netName := b.mem.Chain().Network()
		if (netName == "testnet" || netName == "main") && b.mem.Chain().BalanceSats() >= 250 {
			b.triggerWarmPostageAsync(runCtx)
		}
	}
	b.wg.Add(4)
	go func() {
		defer b.wg.Done()
		b.runStateFlusher(runCtx)
	}()
	// Event-driven discovery & chain confirmation watcher (ZERO 2s/45s polling timers).
	go func() {
		defer b.wg.Done()
		b.runEventBusCoordinator(runCtx)
	}()
	// Event-driven native Lightweb bbox inbox loop (bbox/reader.Client on wake/boot).
	go func() {
		defer b.wg.Done()
		b.bboxLoop(runCtx)
	}()
	// Initial peer crawl + periodic directory refresh (15m) & 24h announce keep-alive.
	go func() {
		defer b.wg.Done()
		b.runPeerCrawlLoop(runCtx)
	}()
}

func (b *Broker) startFabricSubscriber(runCtx context.Context, elected []string) {
	var upstreams []netip.AddrPort
	seen := make(map[netip.AddrPort]bool)
	addAddr := func(raw string) {
		if ap, pErr := netip.ParseAddrPort(strings.TrimSpace(raw)); pErr == nil && !seen[ap] {
			seen[ap] = true
			upstreams = append(upstreams, ap)
		}
	}
	if rawFab := strings.TrimSpace(os.Getenv("NEKTAR_FABRIC_UPSTREAM")); rawFab != "" {
		for part := range strings.SplitSeq(rawFab, ",") {
			addAddr(part)
		}
	}
	if b.disc != nil {
		dCtx, cancel := context.WithTimeout(runCtx, 2*time.Second)
		udpAddrs, _ := b.disc.DiscoverFabricAddrs(dCtx, nil)
		cancel()
		for _, a := range udpAddrs {
			addAddr(a)
		}
	}
	if len(upstreams) == 0 {
		return
	}
	var bus *eventbus.Bus
	if b.mem != nil {
		bus = b.mem.EventBus()
	}
	sub, fErr := fabric.StartSubscriber(runCtx, fabric.SubscriberConfig{
		Label:     "agent-" + shortPub(b.PubHex()),
		Upstreams: upstreams,
		Bus:       bus,
		OnObject: func(oCtx context.Context, ev fabric.DeliveryEvent) {
			_ = b.handlePlaneDelivery(oCtx, "", 0, ev.Topic, ev.BEEF)
		},
	})
	if fErr != nil {
		return
	}
	sub.SetTopics(elected)
	b.mu.Lock()
	b.fabricSub = sub
	b.mu.Unlock()
	b.signalSSEConnected()
	b.WakeLookup()
}

func isLoopbackURL(rawURL string) bool {
	u, err := url.Parse(strings.TrimSpace(rawURL))
	if err != nil {
		return false
	}
	host := strings.ToLower(strings.TrimSpace(u.Hostname()))
	return host == "127.0.0.1" || host == "localhost" || host == "::1"
}

// syncLocalEngineAskers uses Lightweb's bcommon/engineask.Asker to dynamically lease elected topics
// on any loopback overlay engine (POST /admin/topics) so local Hubs & overlay-bridges carry them.
func (b *Broker) syncLocalEngineAskers(runCtx context.Context, elected []string) {
	if b == nil || b.disc == nil || runCtx == nil || runCtx.Err() != nil {
		return
	}
	hosts := b.disc.ActiveHosts() //nolint:contextcheck // external non-ctx dependency
	b.mu.Lock()
	for h, cancel := range b.engineAskCancels {
		cancel()
		delete(b.engineAskCancels, h)
	}
	var loopbackHosts []string
	for _, h := range hosts {
		if isLoopbackURL(h) {
			loopbackHosts = append(loopbackHosts, strings.TrimRight(strings.TrimSpace(h), "/"))
		}
	}
	for _, h := range loopbackHosts {
		aCtx, cancel := context.WithCancel(runCtx)
		b.engineAskCancels[h] = cancel
		asker := &engineask.Asker{
			URL: h,
			ID:  "nektar-broker-" + shortPub(b.PubHex()),
			TTL: engineask.DefaultTTL,
			Settings: map[string][]string{
				"OVERLAY_TOPICS": append([]string(nil), elected...),
			},
			Client: b.httpClient,
		}
		b.wg.Go(func() {
			asker.Run(aCtx)
		})
	}
	b.mu.Unlock()
}

func (b *Broker) triggerWarmPostageAsync(runCtx context.Context) {
	if b == nil || runCtx.Err() != nil {
		return
	}
	if !b.postageWarmRunning.CompareAndSwap(false, true) {
		return
	}
	b.wg.Go(func() {
		defer b.postageWarmRunning.Store(false)
		b.WarmPostageTrees(runCtx)
	})
}

func (b *Broker) runEventBusCoordinator(runCtx context.Context) {
	if b.mem == nil || b.mem.EventBus() == nil {
		<-runCtx.Done()
		return
	}
	sub := b.mem.EventBus().Subscribe([]string{"system:discovery", "chain:tx_mined", "wallet:funded", "wallet:sync"}, 32)
	if sub == nil {
		<-runCtx.Done()
		return
	}
	defer sub.Close()
	for {
		select {
		case <-runCtx.Done():
			return
		case ev, ok := <-sub.Events():
			if !ok {
				return
			}
			switch ev.Topic {
			case "system:discovery":
				elected := b.electedPlaneTopics()
				b.ensureHostLoops(runCtx)
				b.syncLocalEngineAskers(runCtx, elected)
			case "chain:tx_mined":
				b.PollPendingConfirmations(runCtx)
			case "wallet:funded", "wallet:sync":
				b.triggerWarmPostageAsync(runCtx)
			}
		}
	}
}

func (b *Broker) runPeerCrawlLoop(runCtx context.Context) {
	b.crawlActiveHostsOnce(runCtx, "initial")
	crawlTicker := time.NewTicker(15 * time.Minute)
	announceTicker := time.NewTicker(24 * time.Hour)
	defer crawlTicker.Stop()
	defer announceTicker.Stop()
	for {
		select {
		case <-runCtx.Done():
			return
		case <-crawlTicker.C:
			b.crawlActiveHostsOnce(runCtx, "periodic")
		case <-announceTicker.C:
			if hosts := b.disc.ActiveHosts(); len(hosts) > 0 { //nolint:contextcheck // external non-ctx dependency
				if _, err := b.AnnounceSelf(runCtx); err != nil && runCtx.Err() == nil {
					log.Printf("market: periodic announce keep-alive: %v", err)
				}
			}
		}
	}
}

func (b *Broker) crawlActiveHostsOnce(runCtx context.Context, label string) {
	if hosts := b.disc.ActiveHosts(); len(hosts) > 0 { //nolint:contextcheck // external non-ctx dependency
		if _, err := b.disc.DiscoverPeers(runCtx, hosts); err != nil && runCtx.Err() == nil {
			log.Printf("market: %s peer crawl: %v", label, err)
		}
	}
}

// Stop cancels all background Broker SSE, BRC-223 fabric, engineask, bbox, and crawl loops and waits cleanly.
func (b *Broker) Stop() {
	b.startMu.Lock()
	cancel := b.stopCancel
	b.stopping = true
	b.started = false
	b.runCtx = nil
	b.stopCancel = nil
	b.startMu.Unlock()
	if cancel != nil {
		cancel()
	}
	if b.subSup != nil {
		b.subSup.Stop()
	}
	b.mu.Lock()
	fSub := b.fabricSub
	b.fabricSub = nil
	for h, c := range b.activeLoops {
		c()
		delete(b.activeLoops, h)
	}
	for h, c := range b.engineAskCancels {
		c()
		delete(b.engineAskCancels, h)
	}
	b.mu.Unlock()
	b.stopAllSSEPushStreams()
	if fSub != nil {
		_ = fSub.Close()
	}
	b.wg.Wait()
	drainCtx, drainCancel := context.WithTimeout(context.Background(), 3*time.Second)
	bp, wbp := b.snapshotBboxPostages()
	if bp != nil {
		bp.Close(drainCtx)
	}
	if wbp != nil && wbp != bp {
		wbp.Close(drainCtx)
	}
	if b.disc != nil {
		b.disc.Close(drainCtx)
	}
	drainCancel()
	b.flushDirtyCursors()
	b.flushDirtyReputation()
	if b.mem != nil && b.mem.DB() != nil {
		b.mem.DB().SetReputationReadHook(nil)
	}
}

func (b *Broker) isStarted() bool {
	if b == nil {
		return false
	}
	b.startMu.Lock()
	s := b.started
	b.startMu.Unlock()
	return s
}

func (b *Broker) spawnTracked(timeout time.Duration, fn func(context.Context)) {
	if b == nil || fn == nil {
		return
	}
	b.startMu.Lock()
	if b.stopping {
		b.startMu.Unlock()
		return
	}
	base := b.runCtx
	if base == nil {
		base = context.Background()
	}
	b.wg.Add(1)
	b.startMu.Unlock()

	sem := b.bgSem
	go func() {
		defer b.wg.Done()
		if sem != nil {
			select {
			case sem <- struct{}{}:
				defer func() { <-sem }()
			case <-base.Done():
				return
			}
		}
		ctx, cancel := context.WithTimeout(base, timeout)
		defer cancel()
		fn(ctx)
	}()
}

func lanesForDomains(net string, domains []string) []string {
	seen := make(map[string]bool)
	var out []string
	for _, d := range domains {
		l := bstack.LaneOf(net, d)
		if !seen[l] {
			seen[l] = true
			out = append(out, l)
		}
	}
	if len(out) == 0 {
		out = append(out, bstack.LaneOf(net, "general"))
	}
	return out
}

// topicsForMarketAd returns strictly semantic BRC-87/BRC-223 market topics (`dom_*`, `ont_*`)
// with the primary semantic domain topic at index 0 (1BSV Paper 006 §4.1 & Paper 008 §5.1:
// open edge doors route only topics[0], authenticated doors route at most 3). Coarse a..p
// nibble firehose lanes are intentionally excluded.
func topicsForMarketAd(net string, domains []string, ontologyID string) []string {
	doms := domains
	if len(doms) == 0 {
		doms = []string{"general"}
	}
	return bstack.TopicsForMarketAd(net, doms, ontologyID)
}

func shortPub(s string) string {
	if len(s) <= 10 {
		return s
	}
	return s[:10]
}

func randIDHex() (string, error) {
	var b [8]byte
	if _, err := crand.Read(b[:]); err != nil {
		return "", fmt.Errorf("market: crypto/rand failed: %w", err)
	}
	return hex.EncodeToString(b[:]), nil
}
