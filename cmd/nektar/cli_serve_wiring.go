package main

import (
	"context"
	"errors"
	"fmt"
	"log"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/bsv-blockchain/go-sdk/transaction"

	"github.com/kryptokrates/nektar/internal/core"
	"github.com/kryptokrates/nektar/internal/eventbus"
	"github.com/kryptokrates/nektar/internal/hub"
	"github.com/kryptokrates/nektar/internal/market"
	"github.com/kryptokrates/nektar/internal/memory"
	"github.com/kryptokrates/nektar/internal/server"
	nwallet "github.com/kryptokrates/nektar/internal/wallet"
)

func ensureHubDefaultSellerPolicy(rt *runtimeBundle) {
	if rt.mem.DB() == nil || rt.mkt == nil || rt.mkt.Policy() == nil {
		return
	}
	if pols, pErr := rt.mem.DB().ListOperatorPolicies(); pErr == nil {
		for _, p := range pols {
			if p.Active {
				return
			}
		}
	}
	prof, ok := market.PolicyProfileDefaults("standard")
	if !ok {
		return
	}
	ai := prof.AIMatching
	zc := prof.ZeroConfMax
	if _, pErr := market.ApprovePolicyCustom(rt.mem.DB(), rt.mkt.Policy(), "seller", nil, &market.PolicyLimitsOverride{
		MaxPerDeal:  prof.MaxPerDeal,
		MaxPerDay:   prof.MaxPerDay,
		ZeroConfMax: &zc,
	}, "hub-seller", &ai); pErr != nil {
		log.Printf("hub default seller policy warning: %v", pErr)
	}
}

func initEmbeddedHub(rt *runtimeBundle, opts serveOptions) (*hub.Node, error) {
	hostDir := ""
	if (rt.mem.Chain().Network() != "memory" || opts.dataDir != "" || os.Getenv("NEKTAR_DATA_DIR") != "") && !opts.ephemeral {
		hostDir = filepath.Join(rt.dataDir, "hub_host")
	}
	hubNode, err := hub.NewNode(hub.Config{
		Network:       rt.mem.Chain().Network(),
		DataDir:       hostDir,
		EnableFinger:  true,
		EnableBbox:    true,
		EnableBlogs:   true,
		EnableBorg:    true,
		EnableBsecret: true,
		EnableBstore:  true,
		EnableBdns:    true,
		EnableBweb:    true,
		EnableFabric:  os.Getenv("NEKTAR_HUB_BRC223_UDP") != "",
		Getenv:        os.Getenv,
		Wallet:        rt.mem.Chain().WalletInterface(),
		ChainTracker:  rt.mem.Chain().Tracker(),
		HeaderHandler: rt.mem.Chain().HeaderStoreHandler(),
	})
	if err != nil {
		return nil, err
	}
	ensureHubDefaultSellerPolicy(rt)
	return hubNode, nil
}

// wireEmbeddedHub binds hubNode.Handler() onto its own bare-origin TCP listener (never a /hub subpath).
func wireEmbeddedHub(ctx context.Context, rt *runtimeBundle, hubNode *hub.Node, hubListen, pubURL string) (string, func(), error) {
	hubNode.SetEventBus(rt.mem.EventBus())
	if rt.disc != nil {
		rt.disc.SetLocalHandle(os.Getenv("NEKTAR_HANDLE"), pubURL, hubNode.DefaultBboxOffice())
		hubNode.SetHandleResolver(rt.disc.WellKnownHandleHandler("", hubNode.DefaultBboxOffice()))
		hubNode.SetHandleRegistrar(rt.disc.WellKnownHandleRegisterHandler("", hubNode.DefaultBboxOffice(), hubNode.BRC104Caller))
	}
	if rt.disc != nil && rt.mkt != nil && rt.mkt.Policy() != nil {
		rt.disc.SetHubFeePolicy(rt.mkt.Policy().CanPayHubFee, rt.mkt.Policy().RecordHubFeeSpend)
	}

	listenAddr := strings.TrimSpace(hubListen)
	if listenAddr == "" {
		listenAddr = "127.0.0.1:18421"
	}
	ln, err := (&net.ListenConfig{}).Listen(ctx, "tcp", listenAddr)
	if err != nil {
		return "", nil, fmt.Errorf("bind bare-origin overlay host (%s): %w", listenAddr, err)
	}
	actualPort := ln.Addr().(*net.TCPAddr).Port
	localOrigin := fmt.Sprintf("http://127.0.0.1:%d", actualPort)
	if ov := strings.TrimRight(strings.TrimSpace(os.Getenv("NEKTAR_OVERLAY_ORIGIN")), "/"); ov != "" {
		localOrigin = ov
	}

	engSrv := &http.Server{
		Handler:           hubNode.Handler(),
		ReadHeaderTimeout: 10 * time.Second,
		IdleTimeout:       90 * time.Second,
		MaxHeaderBytes:    1 << 20,
	}
	go func() {
		if lErr := engSrv.Serve(ln); lErr != nil && !errors.Is(lErr, http.ErrServerClosed) {
			log.Printf("bare-origin overlay host (%s) error: %v", listenAddr, lErr)
		}
	}()
	cleanup := func() {
		hubNode.CloseSSE()
		sCtx, sCancel := context.WithTimeout(context.WithoutCancel(ctx), 3*time.Second)
		defer sCancel()
		_ = engSrv.Shutdown(sCtx)
	}
	return localOrigin, cleanup, nil
}

// wireChainCallbacks wires Monitor verified-BUMP OnTxMined & WitnessedTracker OnReorg callbacks across memory, market broker, and hub.
func wireChainCallbacks(ctx context.Context, rt *runtimeBundle, broker *market.Broker, hubNode *hub.Node) {
	rt.mem.Chain().OnTxMined(func(txid string, height uint32, mp *transaction.MerklePath) {
		mCtx, cancel := context.WithTimeout(ctx, 15*time.Second)
		defer cancel()
		_, _ = rt.mem.RefreshAnchorProofByTxID(mCtx, txid, height, mp)
		if rt.disc != nil {
			rt.disc.CarrierTree(nil).OnTxMined(txid, height, mp)
		}
		market.CompactBondWithBUMP(mCtx, rt.mem.DB(), rt.mem.Chain(), txid, mp)
		market.CompactVaultWithBUMP(mCtx, rt.mem.DB(), rt.mem.Chain(), txid, mp)
		broker.OnPaymentTxMined(mCtx, txid, height, mp)
		broker.OnTipAdvanced(mCtx, height)
		if bus := rt.mem.EventBus(); bus != nil {
			bus.Publish("chain:tx_mined", "tx_mined", txid)
		}
	})
	rt.mem.Chain().OnReorg(func(forkHeight uint32, _ []string) {
		rCtx, cancel := context.WithTimeout(ctx, 15*time.Second)
		defer cancel()
		if _, rErr := rt.mem.HandleReorg(forkHeight); rErr != nil {
			log.Printf("serve: mem HandleReorg height=%d: %v", forkHeight, rErr)
		}
		if rt.disc != nil {
			rt.disc.CarrierTree(nil).HandleReorg(forkHeight)
		}
		broker.HandleReorg(rCtx, forkHeight)
		if hubNode != nil {
			if rErr := hubNode.HandleReorg(rCtx, forkHeight); rErr != nil {
				log.Printf("serve: hub HandleReorg height=%d: %v", forkHeight, rErr)
			}
		}
		if bus := rt.mem.EventBus(); bus != nil {
			bus.Publish("chain:reorg", "chain_reorg", forkHeight)
		}
	})
}

type dirtyShardQueue struct {
	mu       sync.Mutex
	shards   map[string]struct{}
	retryAt  map[string]time.Time
	failures map[string]int
	wake     chan struct{}
}

func newDirtyShardQueue() *dirtyShardQueue {
	return &dirtyShardQueue{
		shards:   make(map[string]struct{}, 16),
		retryAt:  make(map[string]time.Time, 16),
		failures: make(map[string]int, 16),
		wake:     make(chan struct{}, 1),
	}
}

func (q *dirtyShardQueue) mark(shard string) {
	shard = strings.TrimSpace(shard)
	if shard == "" {
		return
	}
	q.mu.Lock()
	q.shards[shard] = struct{}{}
	delete(q.retryAt, shard)
	q.mu.Unlock()
	select {
	case q.wake <- struct{}{}:
	default:
	}
}

func (q *dirtyShardQueue) drain() []string {
	now := time.Now()
	q.mu.Lock()
	defer q.mu.Unlock()
	if len(q.shards) == 0 {
		return nil
	}
	batch := make([]string, 0, len(q.shards))
	for sh := range q.shards {
		if due, ok := q.retryAt[sh]; ok && now.Before(due) {
			continue
		}
		batch = append(batch, sh)
		delete(q.shards, sh)
		delete(q.retryAt, sh)
	}
	return batch
}

func (q *dirtyShardQueue) requeue(shard string) {
	q.mu.Lock()
	q.shards[shard] = struct{}{}
	q.mu.Unlock()
}

func (q *dirtyShardQueue) requeueWithBackoff(shard string) time.Duration {
	q.mu.Lock()
	defer q.mu.Unlock()
	q.failures[shard]++
	n := q.failures[shard]
	delay := 30 * time.Second
	for i := 1; i < n && delay < 15*time.Minute; i++ {
		delay *= 2
	}
	if delay > 15*time.Minute {
		delay = 15 * time.Minute
	}
	q.shards[shard] = struct{}{}
	q.retryAt[shard] = time.Now().Add(delay)
	return delay
}

func (q *dirtyShardQueue) clearBackoff(shard string) {
	q.mu.Lock()
	delete(q.failures, shard)
	delete(q.retryAt, shard)
	q.mu.Unlock()
}

func isAutoAnchorMode(rt *runtimeBundle) bool {
	if rt == nil || rt.mem == nil || rt.mem.DB() == nil {
		return true
	}
	isClientWallet := rt.mem.Chain() != nil && rt.mem.Chain().WalletMode() == "client"
	var st struct {
		Mode string `json:"mode"`
	}
	if ok, err := rt.mem.DB().GetJSON("anchor_policy_v1", &st); err == nil && ok {
		switch strings.ToLower(strings.TrimSpace(st.Mode)) {
		case "manual":
			return false
		case "auto":
			return true
		}
	}
	// Interactive BRC-100 desktop wallets (BSV Desktop / Metanet Desktop) prompt on every
	// CreateAction — default to manual so background timers never spam spending popups.
	return !isClientWallet
}

func pauseAutoAnchorToManual(rt *runtimeBundle, cadenceSec int64, reason string) {
	if rt == nil || rt.mem == nil || rt.mem.DB() == nil {
		return
	}
	_ = rt.mem.DB().SetJSON("anchor_policy_v1", map[string]any{
		"mode":       "manual",
		"cadenceSec": max(cadenceSec, 20),
	})
	log.Printf("memory auto-anchor paused (switched to manual after BRC-100 wallet denial: %s); click 'Seal now' when ready to sign", reason)
}

func runDirtyAnchorFlusher(hCtx context.Context, rt *runtimeBundle, wfClient *market.WorkflowClient, q *dirtyShardQueue, anchorCadenceSec int64) {
	seedDirtyUnanchoredShards(hCtx, rt, q)
	tickDur := 5 * time.Second
	if anchorCadenceSec > 0 && anchorCadenceSec < 5 {
		tickDur = time.Duration(anchorCadenceSec) * time.Second
	}
	cadenceTick := time.NewTicker(tickDur)
	defer cadenceTick.Stop()
	for {
		select {
		case <-hCtx.Done():
			return
		case <-q.wake:
			select {
			case <-hCtx.Done():
				return
			case <-time.After(250 * time.Millisecond):
			}
			if isAutoAnchorMode(rt) {
				flushDirtyAnchorBatch(hCtx, rt, wfClient, q, anchorCadenceSec)
			}
		case <-cadenceTick.C:
			if isAutoAnchorMode(rt) {
				flushDirtyAnchorBatch(hCtx, rt, wfClient, q, anchorCadenceSec)
			}
		}
	}
}

func seedDirtyUnanchoredShards(hCtx context.Context, rt *runtimeBundle, q *dirtyShardQueue) {
	shards, err := rt.mem.DB().ListShards()
	if err != nil {
		return
	}
	for _, sh := range shards {
		if hCtx.Err() != nil {
			return
		}
		if un, uErr := rt.mem.DB().ListUnanchored(sh); uErr == nil && len(un) > 0 {
			q.mark(sh)
		}
	}
}

func flushDirtyAnchorBatch(hCtx context.Context, rt *runtimeBundle, wfClient *market.WorkflowClient, q *dirtyShardQueue, anchorCadenceSec int64) {
	isClientWallet := rt != nil && rt.mem != nil && rt.mem.Chain() != nil && rt.mem.Chain().WalletMode() == "client"
	for _, sh := range q.drain() {
		if hCtx.Err() != nil {
			return
		}
		pCtx, cancel := context.WithTimeout(hCtx, 15*time.Second)
		_, err := wfClient.TriggerAnchorCadence(pCtx, sh, anchorCadenceSec)
		st, _ := wfClient.GetAnchorCadenceStatus(pCtx, sh)
		cancel()
		if err != nil {
			if isClientWallet && nwallet.IsDesktopPromptRejected(err) {
				pauseAutoAnchorToManual(rt, anchorCadenceSec, err.Error())
				return
			}
			q.requeueWithBackoff(sh)
			continue
		}
		q.clearBackoff(sh)
		if st != nil && st.NextSlot > 0 {
			q.requeue(sh)
		}
	}
}

func runAutonomyLoops(hCtx context.Context, rt *runtimeBundle, wfClient *market.WorkflowClient, sleepSec int64) {
	sleepTicker := time.NewTicker(time.Duration(sleepSec) * time.Second)
	defer sleepTicker.Stop()
	for {
		select {
		case <-hCtx.Done():
			return
		case <-sleepTicker.C:
			sCtx, cancel := context.WithTimeout(hCtx, 30*time.Second)
			if _, sErr := wfClient.TriggerSleepCycleAsync(sCtx, market.SleepCycleInput{
				IdleThresholdSeconds: market.DefaultSleepIdleSeconds,
				AutoAnchor:           isAutoAnchorMode(rt),
			}); sErr != nil {
				log.Printf("autonomy sleep cycle warning: %v", sErr)
			}
			cancel()
		}
	}
}

type localAnchorFlushState struct {
	lastFuelAttempt time.Time
	loggedNoFunds   bool
}

func (st *localAnchorFlushState) flushBatch(hCtx context.Context, rt *runtimeBundle, q *dirtyShardQueue) {
	if !isAutoAnchorMode(rt) {
		return
	}
	batch := q.drain()
	if len(batch) == 0 || hCtx.Err() != nil {
		return
	}
	ch := rt.mem.Chain()
	if ch != nil && ch.Network() == "testnet" && ch.BalanceSats() == 0 && rt.disc != nil && time.Since(st.lastFuelAttempt) > 60*time.Second {
		st.lastFuelAttempt = time.Now()
		if txid, sats, fErr := rt.disc.EnsureTestnetStarterFuel(hCtx); fErr == nil && sats > 0 {
			log.Printf("auto-fueled testnet wallet with %d starter sats (tx %s)", sats, txid)
			st.loggedNoFunds = false
		} else if fErr != nil && !isSponsorExplicitlyDisabled() && !st.loggedNoFunds {
			log.Printf("testnet starter fuel unavailable (%v)", fErr)
		}
	}
	if ch != nil && ch.Network() != "memory" && ch.BalanceSats() == 0 {
		for _, sh := range batch {
			q.requeue(sh)
		}
		if !st.loggedNoFunds {
			addr, _ := ch.FundAddress()
			log.Printf("memory auto-anchor deferred (0 spendable sats on %s; memories remain signed locally until %s is funded)", ch.Network(), addr)
			st.loggedNoFunds = true
		}
		return
	}
	st.loggedNoFunds = false
	isClientWallet := ch != nil && ch.WalletMode() == "client"
	var flushed []core.SuperBatchEntry
	for _, sh := range batch {
		if hCtx.Err() != nil {
			return
		}
		pCtx, cancel := context.WithTimeout(hCtx, 20*time.Second)
		anchored, aErr := rt.mem.AnchorShard(pCtx, sh)
		cancel()
		if aErr != nil {
			if isClientWallet && nwallet.IsDesktopPromptRejected(aErr) {
				pauseAutoAnchorToManual(rt, 20, aErr.Error())
				return
			}
			delay := q.requeueWithBackoff(sh)
			log.Printf("memory auto-anchor %q warning (backing off %s): %v", sh, delay, aErr)
			continue
		}
		q.clearBackoff(sh)
		if anchored != nil && anchored.RootHex != "" {
			flushed = append(flushed, core.SuperBatchEntry{
				Shard:   sh,
				BatchN:  anchored.N,
				RootHex: anchored.RootHex,
			})
		}
	}
	if len(flushed) > 0 {
		if sb, sbErr := core.BuildSuperMerkleBatch(flushed); sbErr == nil && sb != nil {
			_ = rt.mem.DB().SetJSON("latest_super_merkle_batch_v1", sb)
			if bus := rt.mem.EventBus(); bus != nil {
				bus.Publish("anchor:super_batch", "super_batch_anchored", sb)
			}
		}
	}
}

func resolveLocalDebounceDuration(anchorCadenceSec int64) time.Duration {
	switch {
	case anchorCadenceSec == 0:
		return 250 * time.Millisecond
	case anchorCadenceSec > 0:
		return time.Duration(anchorCadenceSec) * time.Second
	default:
		return 20 * time.Second
	}
}

func runLocalDirtyAnchorFlusher(hCtx context.Context, rt *runtimeBundle, q *dirtyShardQueue, anchorCadenceSec int64) {
	seedDirtyUnanchoredShards(hCtx, rt, q)
	debounceDur := resolveLocalDebounceDuration(anchorCadenceSec)
	var walletEvCh <-chan eventbus.Event
	if bus := rt.mem.EventBus(); bus != nil {
		if sub := bus.Subscribe([]string{"wallet:sync", "wallet:funded"}, 8); sub != nil {
			walletEvCh = sub.Events()
			defer sub.Close()
		}
	}
	floorTick := time.NewTicker(max(debounceDur, 5*time.Second))
	defer floorTick.Stop()

	var st localAnchorFlushState
	var debounceTimer *time.Timer
	var debounceCh <-chan time.Time
	stopDebounce := func() {
		if debounceTimer == nil {
			return
		}
		if !debounceTimer.Stop() {
			select {
			case <-debounceTimer.C:
			default:
			}
		}
		debounceTimer = nil
		debounceCh = nil
	}
	defer stopDebounce()

	q.mu.Lock()
	hasInitial := len(q.shards) > 0
	q.mu.Unlock()
	if hasInitial {
		debounceTimer = time.NewTimer(debounceDur)
		debounceCh = debounceTimer.C
	}

	for {
		select {
		case <-hCtx.Done():
			return
		case <-q.wake:
			if debounceTimer == nil {
				debounceTimer = time.NewTimer(debounceDur)
				debounceCh = debounceTimer.C
			}
		case <-debounceCh:
			stopDebounce()
			st.flushBatch(hCtx, rt, q)
		case <-walletEvCh:
			stopDebounce()
			st.flushBatch(hCtx, rt, q)
		case <-floorTick.C:
			if debounceTimer == nil {
				st.flushBatch(hCtx, rt, q)
			}
		}
	}
}

func attachWorkflowClient(
	ctx context.Context,
	rt *runtimeBundle,
	broker *market.Broker,
	app *server.App,
	wfClient *market.WorkflowClient,
	wfAliveFn func() bool,
) func() {
	if wfClient != nil {
		broker.SetWorkflowClient(wfClient)
		app.SetWorkflowClient(wfClient, "embedded://workflows.sqlite")
		if wfAliveFn != nil {
			app.SetWorkflowLiveness(wfAliveFn)
		}
	}

	hookCtx, cancelHooks := context.WithCancel(ctx)
	var hookMu sync.Mutex
	var hookClosed bool
	var hookWG sync.WaitGroup
	spawnHook := func(fn func(context.Context)) {
		hookMu.Lock()
		if hookClosed {
			hookMu.Unlock()
			return
		}
		hookWG.Add(1)
		hookMu.Unlock()
		go func() {
			defer hookWG.Done()
			fn(hookCtx)
		}()
	}

	anchorCadenceSec := envInt64("NEKTAR_ANCHOR_CADENCE_SEC", 20)
	dirtyQ := newDirtyShardQueue()
	rt.mem.SetOnRemember(dirtyQ.mark)
	if wfClient != nil {
		spawnHook(func(hCtx context.Context) {
			runDirtyAnchorFlusher(hCtx, rt, wfClient, dirtyQ, anchorCadenceSec)
		})
		sleepSec := max(envInt64("NEKTAR_SLEEP_INTERVAL_SEC", market.DefaultSleepIntervalSec), 30)
		spawnHook(func(hCtx context.Context) {
			runAutonomyLoops(hCtx, rt, wfClient, sleepSec)
		})
	} else {
		spawnHook(func(hCtx context.Context) {
			runLocalDirtyAnchorFlusher(hCtx, rt, dirtyQ, anchorCadenceSec)
		})
	}
	return func() {
		hookMu.Lock()
		hookClosed = true
		hookMu.Unlock()
		cancelHooks()
		hookWG.Wait()
	}
}

func runPostBootDiscovery(ctx context.Context, rt *runtimeBundle, broker *market.Broker) {
	if rt.disc != nil && rt.mem != nil && rt.mem.Chain() != nil && rt.mem.Chain().Network() != "memory" && rt.mem.Chain().BalanceSats() > 1000 {
		wCtx, wCancel := context.WithTimeout(ctx, 20*time.Second)
		if wErr := rt.disc.CarrierTree(nil).WarmStock(wCtx); wErr != nil {
			log.Printf("discovery carrier tree warm warning: %v", wErr)
		}
		wCancel()
	}
	if _, aErr := broker.AnnounceSelf(ctx); aErr != nil {
		log.Printf("broker announce self warning: %v", aErr)
	}
	rawSeed := strings.TrimSpace(os.Getenv("NEKTAR_SEED_DOMAINS"))
	var seedDoms []string
	switch {
	case strings.EqualFold(rawSeed, "off"), strings.EqualFold(rawSeed, "none"), rawSeed == "0":
		seedDoms = nil
	case rawSeed != "":
		seedDoms = parseCSVEnv("NEKTAR_SEED_DOMAINS")
	case rt.mem.Chain().Network() == "testnet", rt.mem.Chain().Network() == "main":
		seedDoms = []string{"ops", "bsv", "agents"}
	}
	if len(seedDoms) > 0 && rt.disc != nil && len(rt.disc.ActiveHosts()) > 0 {
		seedCtx, seedCancel := context.WithTimeout(ctx, 15*time.Second)
		defer seedCancel()
		if n, sErr := rt.disc.SeedFromNetwork(seedCtx, seedDoms); sErr == nil && n > 0 {
			log.Printf("seeded %d verified fragment(s) from network CHIRP packs (%s)", n, strings.Join(seedDoms, ","))
		}
	}
	if bus := rt.mem.EventBus(); bus != nil {
		bus.Publish("system:discovery", "hosts_updated", nil)
	}
}

func startAnchorProofRefresher(ctx context.Context, mem *memory.Service) func() {
	if mem == nil || mem.Chain() == nil || mem.Chain().Network() == "memory" {
		return func() {}
	}
	rCtx, cancel := context.WithCancel(ctx)
	var wg sync.WaitGroup
	wg.Go(func() {
		// DEV-10 (Paper 008 §3): wake immediately on pushed block/tx-mined/admit events;
		// keep a wide 5-minute safety floor (RefreshAnchorProofs is a zero-network no-op when 0 anchors are unsettled).
		var evCh <-chan eventbus.Event
		if bus := mem.EventBus(); bus != nil {
			if sub := bus.Subscribe([]string{"chain:block", "chain:tx_mined", "hub:admit"}, 16); sub != nil {
				evCh = sub.Events()
				defer sub.Close()
			}
		}
		floor := time.NewTicker(5 * time.Minute)
		defer floor.Stop()
		refresh := func() {
			if n, rErr := mem.RefreshAnchorProofs(rCtx); rErr != nil && rCtx.Err() == nil {
				log.Printf("serve: RefreshAnchorProofs warning: %v", rErr)
			} else if n > 0 {
				if bus := mem.EventBus(); bus != nil {
					bus.Publish("anchor:settled", "anchor_settled", n)
				}
			}
		}
		for {
			select {
			case <-rCtx.Done():
				return
			case <-evCh:
				refresh()
			case <-floor.C:
				refresh()
			}
		}
	})
	return func() {
		cancel()
		wg.Wait()
	}
}

func startPeriodicReconciliationFloor(
	ctx context.Context,
	rt *runtimeBundle,
	isTxSettled func(txid string) bool,
) func() {
	if rt == nil || rt.mem == nil || rt.mem.Chain() == nil || rt.mem.Chain().Network() == "memory" {
		return func() {}
	}
	rCtx, cancel := context.WithCancel(ctx)
	var wg sync.WaitGroup
	wg.Go(func() {
		var evCh <-chan eventbus.Event
		if bus := rt.mem.EventBus(); bus != nil {
			if sub := bus.Subscribe([]string{"chain:block", "chain:tx_mined", "anchor:settled"}, 16); sub != nil {
				evCh = sub.Events()
				defer sub.Close()
			}
		}
		floor := time.NewTicker(5 * time.Minute)
		defer floor.Stop()
		for {
			select {
			case <-rCtx.Done():
				return
			case <-evCh:
				runReconciliationFloorTick(rCtx, rt, isTxSettled)
			case <-floor.C:
				runReconciliationFloorTick(rCtx, rt, isTxSettled)
			}
		}
	})
	return func() {
		cancel()
		wg.Wait()
	}
}

func runReconciliationFloorTick(rCtx context.Context, rt *runtimeBundle, isTxSettled func(string) bool) {
	changed := false
	if nRec, rErr := rt.mem.ReconcilePendingAnchors(rCtx); rErr != nil && rCtx.Err() == nil {
		log.Printf("reconcile floor: pending anchors warning: %v", rErr)
	} else if nRec > 0 {
		log.Printf("reconcile floor: recovered %d pending anchor(s)", nRec)
		changed = true
	}
	if rep, oErr := market.ReconcileObligations(rCtx, rt.mem.DB(), isTxSettled, time.Now().Unix()); oErr != nil && rCtx.Err() == nil {
		log.Printf("reconcile floor: obligations warning: %v", oErr)
	} else if rep.Fulfilled > 0 || rep.MarkedOverdue > 0 || rep.RefundsBroadcast > 0 || rep.RefundsSettled > 0 {
		log.Printf("reconcile floor: obligations fulfilled=%d overdue=%d refundsBroadcast=%d refundsSettled=%d", rep.Fulfilled, rep.MarkedOverdue, rep.RefundsBroadcast, rep.RefundsSettled)
		changed = true
	}
	if changed {
		if bus := rt.mem.EventBus(); bus != nil {
			bus.Publish("system:reconcile", "reconciled", nil)
		}
	}
	rt.mem.Chain().SweepZeroConf(rCtx)
	if rt.mem.DB() != nil {
		if _, wErr := rt.mem.DB().CheckpointWAL(rCtx); wErr != nil && rCtx.Err() == nil {
			log.Printf("reconcile floor: sqlite wal checkpoint warning: %v", wErr)
		}
	}
}

func envInt64(key string, def int64) int64 {
	raw := strings.TrimSpace(os.Getenv(key))
	if raw == "" {
		return def
	}
	v, err := strconv.ParseInt(raw, 10, 64)
	if err != nil {
		return def
	}
	return v
}
