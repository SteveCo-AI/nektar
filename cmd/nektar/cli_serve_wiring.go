package main

import (
	"context"
	"errors"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/bsv-blockchain/go-sdk/transaction"

	"github.com/kryptokrates/nektar/internal/discovery"
	"github.com/kryptokrates/nektar/internal/hub"
	"github.com/kryptokrates/nektar/internal/market"
	"github.com/kryptokrates/nektar/internal/memory"
	"github.com/kryptokrates/nektar/internal/server"
)

func resolveHubFeeAndSpines(network, hubRoleFlag, feePresetFlag, upstreamSpinesFlag string) (hub.FeeSchedule, []string) {
	feeSched := hub.LoadFeeSchedule(os.Getenv)
	if fp := strings.TrimSpace(feePresetFlag); fp != "" && fp != strings.TrimSpace(os.Getenv("NEKTAR_HUB_FEE_PRESET")) {
		feeSched = hub.DefaultFeeSchedule(fp)
	}
	if hr := strings.ToLower(strings.TrimSpace(hubRoleFlag)); hr == string(hub.RoleSpine) || hr == string(hub.RoleLeaf) {
		feeSched.Role = hub.HubRole(hr)
	}
	feeSched.Normalize()
	var upstreamSpines []string
	for s := range strings.SplitSeq(upstreamSpinesFlag, ",") {
		if s = strings.TrimSpace(s); s != "" {
			upstreamSpines = append(upstreamSpines, s)
		}
	}
	if len(upstreamSpines) == 0 && feeSched.Role == hub.RoleLeaf && os.Getenv("NEKTAR_UPSTREAM_SPINES") == "" {
		switch network {
		case "main":
			upstreamSpines = []string{"https://nektar.run/hub"}
		case "testnet":
			upstreamSpines = []string{"https://testnet.nektar.run/hub"}
		}
	}
	return feeSched, upstreamSpines
}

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

func initEmbeddedHub(ctx context.Context, rt *runtimeBundle, opts serveOptions) (*hub.Node, *hub.LiquidityState, []string, error) {
	hubDBPath := filepath.Join(rt.dataDir, "hub.sqlite")
	if rt.mem.Chain().Network() == "memory" && opts.dataDir == "" && os.Getenv("NEKTAR_DATA_DIR") == "" {
		hubDBPath = ":memory:"
	}
	feeSched, upstreamSpines := resolveHubFeeAndSpines(rt.mem.Chain().Network(), opts.hubRole, opts.feePreset, opts.upstreamSpines)
	isLiveNet := rt.mem.Chain().Network() == "main" || rt.mem.Chain().Network() == "testnet"
	hubNode, err := hub.NewNode(hub.Config{ //nolint:contextcheck // hub.NewNode has no context parameter
		Network:              rt.mem.Chain().Network(),
		DBPath:               hubDBPath,
		EnableFinger:         true,
		EnableBbox:           true,
		EnableBlogs:          true,
		EnableBorg:           true,
		EnableBsecret:        true,
		EnableBstore:         true,
		EnableFabric:         true,
		DemandDrivenUpstream: isLiveNet && feeSched.Role == hub.RoleLeaf,
		Getenv:               os.Getenv,
		ChainTracker:         rt.mem.Chain().Tracker(),
		HeaderHandler:        rt.mem.Chain().HeaderStoreHandler(),
		Fees:                 feeSched,
		FeeCollector:         hub.NewPortFeeCollector(rt.mem.Chain()),
		UpstreamSpines:       upstreamSpines,
		ZKTLSWitnessPubHex:   rt.mem.Chain().IdentityPubHex(),
		ZKTLSSignDigest: func(digest []byte) ([]byte, error) {
			return rt.mem.Chain().SignDigest(context.Background(), digest)
		},
	})
	if err != nil {
		return nil, nil, nil, err
	}
	ensureHubDefaultSellerPolicy(rt) //nolint:contextcheck // store/market policy calls have no context parameter
	liqState, lErr := hub.ArmHubLiquidity(ctx, hubNode, rt.mem, hub.LiquidityConfig{
		SeedStarterShards: true,
		ArmBounties:       opts.seedBounties,
		StarterPriceSats:  90,
		BountyRewardSats:  100,
	})
	if lErr != nil {
		log.Printf("hub liquidity warning: %v", lErr)
	}
	return hubNode, liqState, upstreamSpines, nil
}

func wireEmbeddedHub(ctx context.Context, rt *runtimeBundle, hubNode *hub.Node, upstreamSpines []string, pubURL string) func() {
	var cleanup func()
	hubNode.SetEventBus(rt.mem.EventBus())
	// Exempt this node's own local discovery & market keys from paying BRC-105 fees to its own embedded Hub.
	if rt.disc != nil {
		hubNode.AddSpinePeerPub(rt.disc.AnnouncePubHex())
		rt.disc.SetLocalHandle(os.Getenv("NEKTAR_HANDLE"), pubURL, hubNode.DefaultBboxOffice())
		hubNode.SetHandleResolver(rt.disc.WellKnownHandleHandler("", hubNode.DefaultBboxOffice()))
	}
	if rt.mkt != nil {
		hubNode.AddSpinePeerPub(rt.mkt.SalePubHex()) //nolint:contextcheck // market.Engine.SalePubHex has no context parameter
	}
	if rt.disc != nil && rt.mkt != nil && rt.mkt.Policy() != nil {
		rt.disc.SetHubFeePolicy(rt.mkt.Policy().CanPayHubFee, rt.mkt.Policy().RecordHubFeeSpend)
	}
	hubNode.SetUpstreamSubmitter(rt.disc.SubmitBEEF)
	hubNode.SetEgressAuth(
		func(action, aud string, cursor int64, domainsCSV string) (string, string, string, string, error) {
			return discovery.SignEgressAuthHeaders(rt.disc.AnnounceKey(), action, aud, cursor, domainsCSV)
		},
		func(tCtx context.Context, spineURL string, minTopupSats uint64) error {
			_, tErr := rt.disc.TopUpHubEgressCredits(tCtx, spineURL, minTopupSats, rt.disc.AnnouncePubHex())
			return tErr
		},
	)
	var engSrv *http.Server
	// Optional bare-origin loopback engine listener for stock lightwebinc/overlay-bridge (Paper 008 §2).
	if engineListen := strings.TrimSpace(os.Getenv("NEKTAR_HUB_ENGINE_LISTEN")); engineListen != "" {
		engSrv = &http.Server{
			Addr:              engineListen,
			Handler:           hubNode.Handler(),
			ReadHeaderTimeout: 10 * time.Second,
		}
		go func() {
			if lErr := engSrv.ListenAndServe(); lErr != nil && !errors.Is(lErr, http.ErrServerClosed) {
				log.Printf("hub bare-origin engine listener (%s) error: %v", engineListen, lErr)
			}
		}()
	}
	// Hub-to-Hub transport wiring (1BSV Papers 006/008/010 — zero mesh gossip):
	//   - relay (default): Leaf connects to Spine's BRC-149 Application-Layer Object Plane (/plane/stream + /plane/nack)
	//   - plane:           External lightwebinc/overlay-bridge handles live propagation; Nektar propagation OFF
	//   - unicast:         Publisher unicast fan-out + explicit BRC-24 /lookup catch-up; Hub propagation OFF
	tMode := strings.ToLower(strings.TrimSpace(os.Getenv("NEKTAR_HUB_TRANSPORT")))
	switch tMode {
	case string(hub.TransportPlane), string(hub.TransportUnicast):
		// Propagation switched OFF by design (Paper 008 §5 / Paper 009 §4.5).
	default:
		if len(upstreamSpines) > 0 {
			hubNode.StartPlaneRelay(ctx, upstreamSpines)
		}
	}
	// Explicit offline catch-up backfill via BRC-24 /lookup (strictly separated from live propagation, Paper 008 §6).
	catchupCtx, cancelCatchup := context.WithCancel(ctx)
	var catchupWG sync.WaitGroup
	if catchupPeers := parseCSVEnv("NEKTAR_CATCHUP_PEERS"); len(catchupPeers) > 0 {
		catchupWG.Add(1)
		go func(peers []string) {
			defer catchupWG.Done()
			cCtx, cCancel := context.WithTimeout(catchupCtx, 45*time.Second)
			defer cCancel()
			for _, cp := range peers {
				if _, cErr := hubNode.CatchUpFromPeer(cCtx, cp, 10); cErr != nil {
					log.Printf("hub catchup from %s: %v", cp, cErr)
				}
			}
		}(catchupPeers)
	}
	cleanup = func() {
		cancelCatchup()
		catchupWG.Wait()
		if engSrv != nil {
			sCtx, sCancel := context.WithTimeout(context.WithoutCancel(ctx), 3*time.Second)
			defer sCancel()
			_ = engSrv.Shutdown(sCtx)
		}
	}
	return cleanup
}

// wireChainCallbacks wires Monitor verified-BUMP OnTxMined & WitnessedTracker OnReorg callbacks across memory, market broker, and hub.
func wireChainCallbacks(ctx context.Context, rt *runtimeBundle, broker *market.Broker, hubNode *hub.Node, liqState *hub.LiquidityState) {
	rt.mem.Chain().OnTxMined(func(txid string, height uint32, mp *transaction.MerklePath) {
		mCtx, cancel := context.WithTimeout(ctx, 15*time.Second)
		defer cancel()
		if _, err := rt.mem.RefreshAnchorProofByTxID(mCtx, txid, height, mp); err == nil && hubNode != nil {
			if packs, rErr := hub.RefreshHubLiquidityStock(mCtx, rt.mem); rErr == nil && len(packs) > 0 {
				var bountyDoms []string
				if liqState != nil {
					bountyDoms = liqState.BountyDomains
				}
				broker.SetAdvertisedPacks(packs, bountyDoms)
			}
		}
		if rt.disc != nil {
			rt.disc.CarrierTree(nil).OnTxMined(txid, height, mp) //nolint:contextcheck // CarrierTree has no context parameter
		}
		market.CompactBondWithBUMP(mCtx, rt.mem.DB(), rt.mem.Chain(), txid, mp)
		market.CompactVaultWithBUMP(mCtx, rt.mem.DB(), rt.mem.Chain(), txid, mp)
		broker.OnPaymentTxMined(mCtx, txid, height, mp)
		broker.OnTipAdvanced(mCtx, height)
		if hubNode != nil {
			if bErr := hubNode.OnBountyPayoutMined(txid); bErr != nil { //nolint:contextcheck // hub.Node.OnBountyPayoutMined has no context parameter
				log.Printf("serve: hub OnBountyPayoutMined %s: %v", txid, bErr)
			}
			if fErr := hubNode.OnFeePaymentMined(txid, height); fErr != nil { //nolint:contextcheck // hub.Node.OnFeePaymentMined has no context parameter
				log.Printf("serve: hub OnFeePaymentMined %s: %v", txid, fErr)
			}
		}
		if bus := rt.mem.EventBus(); bus != nil {
			bus.Publish("chain:tx_mined", "tx_mined", txid)
		}
	})
	rt.mem.Chain().OnReorg(func(forkHeight uint32, _ []string) {
		rCtx, cancel := context.WithTimeout(ctx, 15*time.Second)
		defer cancel()
		if _, rErr := rt.mem.HandleReorg(forkHeight); rErr != nil { //nolint:contextcheck // memory.Service.HandleReorg has no context parameter
			log.Printf("serve: mem HandleReorg height=%d: %v", forkHeight, rErr)
		}
		if rt.disc != nil {
			rt.disc.CarrierTree(nil).HandleReorg(forkHeight) //nolint:contextcheck // CarrierTree has no context parameter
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
	mu     sync.Mutex
	shards map[string]struct{}
	wake   chan struct{}
}

func newDirtyShardQueue() *dirtyShardQueue {
	return &dirtyShardQueue{
		shards: make(map[string]struct{}, 16),
		wake:   make(chan struct{}, 1),
	}
}

func (q *dirtyShardQueue) mark(shard string) {
	shard = strings.TrimSpace(shard)
	if shard == "" {
		return
	}
	q.mu.Lock()
	q.shards[shard] = struct{}{}
	q.mu.Unlock()
	select {
	case q.wake <- struct{}{}:
	default:
	}
}

func (q *dirtyShardQueue) drain() []string {
	q.mu.Lock()
	defer q.mu.Unlock()
	if len(q.shards) == 0 {
		return nil
	}
	batch := make([]string, 0, len(q.shards))
	for sh := range q.shards {
		batch = append(batch, sh)
	}
	clear(q.shards)
	return batch
}

func (q *dirtyShardQueue) requeue(shard string) {
	q.mu.Lock()
	q.shards[shard] = struct{}{}
	q.mu.Unlock()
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
			flushDirtyAnchorBatch(hCtx, wfClient, q, anchorCadenceSec)
		case <-cadenceTick.C:
			flushDirtyAnchorBatch(hCtx, wfClient, q, anchorCadenceSec)
		}
	}
}

func seedDirtyUnanchoredShards(hCtx context.Context, rt *runtimeBundle, q *dirtyShardQueue) {
	shards, err := rt.mem.DB().ListShards() //nolint:contextcheck // store.DB.ListShards has no context parameter
	if err != nil {
		return
	}
	for _, sh := range shards {
		if hCtx.Err() != nil {
			return
		}
		if un, uErr := rt.mem.DB().ListUnanchored(sh); uErr == nil && len(un) > 0 { //nolint:contextcheck // store.DB.ListUnanchored has no context parameter
			q.mark(sh)
		}
	}
}

func flushDirtyAnchorBatch(hCtx context.Context, wfClient *market.WorkflowClient, q *dirtyShardQueue, anchorCadenceSec int64) {
	for _, sh := range q.drain() {
		if hCtx.Err() != nil {
			return
		}
		pCtx, cancel := context.WithTimeout(hCtx, 15*time.Second)
		_, err := wfClient.TriggerAnchorCadence(pCtx, sh, anchorCadenceSec)
		st, _ := wfClient.GetAnchorCadenceStatus(pCtx, sh)
		cancel()
		if err != nil || (st != nil && st.NextSlot > 0) {
			q.requeue(sh)
		}
	}
}

func runAutonomyLoops(hCtx context.Context, rt *runtimeBundle, wfClient *market.WorkflowClient, sleepSec int64, targetFloat uint64) {
	sleepTicker := time.NewTicker(time.Duration(sleepSec) * time.Second)
	earnTicker := time.NewTicker(5 * time.Minute)
	defer sleepTicker.Stop()
	defer earnTicker.Stop()
	for {
		select {
		case <-hCtx.Done():
			return
		case <-sleepTicker.C:
			sCtx, cancel := context.WithTimeout(hCtx, 30*time.Second)
			if _, sErr := wfClient.TriggerSleepCycleAsync(sCtx, market.SleepCycleInput{
				IdleThresholdSeconds: market.DefaultSleepIdleSeconds,
				AutoAnchor:           true,
			}); sErr != nil {
				log.Printf("autonomy sleep cycle warning: %v", sErr)
			}
			cancel()
		case <-earnTicker.C:
			if rt.mem.Chain().WalletMode() == "embedded" && rt.mem.Chain().BalanceSats() < targetFloat { //nolint:contextcheck // chain.Port.BalanceSats has no context parameter
				eCtx, cancel := context.WithTimeout(hCtx, 30*time.Second)
				if _, eErr := wfClient.RunMicroEarner(eCtx, market.MicroEarnerInput{
					TargetFloatSats: targetFloat,
				}); eErr != nil {
					log.Printf("autonomy micro-earner warning: %v", eErr)
				}
				cancel()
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
	if wfClient == nil {
		return func() {}
	}
	broker.SetWorkflowClient(wfClient)
	app.SetWorkflowClient(wfClient, "embedded://workflows.sqlite")
	if wfAliveFn != nil {
		app.SetWorkflowLiveness(wfAliveFn)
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

	anchorCadenceSec := envInt64("NEKTAR_ANCHOR_CADENCE_SEC", 300)
	dirtyQ := newDirtyShardQueue()
	rt.mem.SetOnRemember(dirtyQ.mark)
	spawnHook(func(hCtx context.Context) {
		runDirtyAnchorFlusher(hCtx, rt, wfClient, dirtyQ, anchorCadenceSec)
	})

	sleepSec := max(envInt64("NEKTAR_SLEEP_INTERVAL_SEC", market.DefaultSleepIntervalSec), 30)
	targetFloat := uint64(envInt64("NEKTAR_MICROEARNER_TARGET_SATS", int64(market.DefaultMicroEarnerFloatSats)))
	spawnHook(func(hCtx context.Context) {
		runAutonomyLoops(hCtx, rt, wfClient, sleepSec, targetFloat)
	})
	return func() {
		hookMu.Lock()
		hookClosed = true
		hookMu.Unlock()
		cancelHooks()
		hookWG.Wait()
	}
}

func runPostBootDiscovery(ctx context.Context, rt *runtimeBundle, broker *market.Broker) {
	// Pre-warm M=16 carrier funding tree stock on live networks so the first Want/Offer never stalls.
	if rt.disc != nil && rt.mem != nil && rt.mem.Chain() != nil && rt.mem.Chain().Network() != "memory" && rt.mem.Chain().BalanceSats() > 1000 { //nolint:contextcheck // chain.Port.BalanceSats has no context parameter
		wCtx, wCancel := context.WithTimeout(ctx, 20*time.Second)
		if wErr := rt.disc.CarrierTree(nil).WarmStock(wCtx); wErr != nil { //nolint:contextcheck // CarrierTree has no context parameter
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
		// Layer-2 cold-start auto-seeding: discover & verify curated CHIRP packs automatically on live networks.
		seedDoms = []string{"ops", "bsv", "agents"}
	}
		if len(seedDoms) > 0 && rt.disc != nil && len(rt.disc.ActiveHosts()) > 0 { //nolint:contextcheck // discovery.ActiveHosts has no context parameter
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

// startAnchorProofRefresher runs one shared 45s proof-upgrade loop on live networks and returns a drainable stop function.
func startAnchorProofRefresher(ctx context.Context, mem *memory.Service) func() {
	if mem == nil || mem.Chain() == nil || mem.Chain().Network() == "memory" {
		return func() {}
	}
	rCtx, cancel := context.WithCancel(ctx)
	var wg sync.WaitGroup
	wg.Go(func() {
		ticker := time.NewTicker(45 * time.Second)
		defer ticker.Stop()
		for {
			select {
			case <-rCtx.Done():
				return
			case <-ticker.C:
				if n, rErr := mem.RefreshAnchorProofs(rCtx); rErr != nil && rCtx.Err() == nil {
					log.Printf("serve: RefreshAnchorProofs warning: %v", rErr)
				} else if n > 0 {
					if bus := mem.EventBus(); bus != nil {
						bus.Publish("anchor:settled", "anchor_settled", n)
					}
				}
			}
		}
	})
	return func() {
		cancel()
		wg.Wait()
	}
}

// startPeriodicReconciliationFloor runs a low-frequency 2-minute safety reconciliation floor on live networks
// for pending anchors, commercial obligations, settled 0-conf exposure, and aged unsettleable Hub fees (STATE-9).
func startPeriodicReconciliationFloor(
	ctx context.Context,
	rt *runtimeBundle,
	hubNode *hub.Node,
	isTxSettled func(txid string) bool,
) func() {
	if rt == nil || rt.mem == nil || rt.mem.Chain() == nil || rt.mem.Chain().Network() == "memory" {
		return func() {}
	}
	rCtx, cancel := context.WithCancel(ctx)
	var wg sync.WaitGroup
	wg.Go(func() {
		ticker := time.NewTicker(2 * time.Minute)
		defer ticker.Stop()
		for {
			select {
			case <-rCtx.Done():
				return
			case <-ticker.C:
				runReconciliationFloorTick(rCtx, rt, hubNode, isTxSettled)
			}
		}
	})
	return func() {
		cancel()
		wg.Wait()
	}
}

func runReconciliationFloorTick(rCtx context.Context, rt *runtimeBundle, hubNode *hub.Node, isTxSettled func(string) bool) {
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
	if tip, err := rt.mem.Chain().Height(rCtx); err == nil {
		rt.mem.Chain().ZeroConfWatch().SweepSettled(tip, rt.mem.Chain().SettleDepth())
	}
	if hubNode == nil || hubNode.Store() == nil {
		return
	}
	stale, sErr := hubNode.Store().SweepExpiredFastFees(7200) //nolint:contextcheck // hub.Store has no context parameter
	if sErr != nil {
		log.Printf("reconcile floor: SweepExpiredFastFees warning: %v", sErr)
		return
	}
	for _, e := range stale {
		if fErr := hubNode.Store().FlagPayer(e.PayerPub, e.TxID, "fast fee payment failed to mine within 2h"); fErr != nil { //nolint:contextcheck // hub.Store has no context parameter
			log.Printf("reconcile floor: flag payer %s tx=%s: %v", e.PayerPub, e.TxID, fErr)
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
