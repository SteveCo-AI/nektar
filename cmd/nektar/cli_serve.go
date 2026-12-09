package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"log"
	"net"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/kryptokrates/nektar/internal/autonomy"
	"github.com/kryptokrates/nektar/internal/backup"
	"github.com/kryptokrates/nektar/internal/core"
	"github.com/kryptokrates/nektar/internal/discovery"
	"github.com/kryptokrates/nektar/internal/hub"
	"github.com/kryptokrates/nektar/internal/market"
	"github.com/kryptokrates/nektar/internal/server"
	"github.com/kryptokrates/nektar/internal/vector"
)

func cmdServe(args []string) error {
	return cmdServeWithContext(context.Background(), args)
}

type serveOptions struct {
	addr         string
	withHub      bool
	enableMarket bool
	enableZK     bool
	hubListen    string
	netName      string
	dataDir      string
	ephemeral    bool
	publicURL    string
	hosts        string
}

func parseServeFlags(args []string) (serveOptions, error) {
	fs := flag.NewFlagSet("serve", flag.ContinueOnError)
	addr := fs.String("listen", "", "HTTP listen address (default 127.0.0.1:18420 main | 127.0.0.1:18430 testnet)")
	withHub := fs.Bool("hub", os.Getenv("NEKTAR_EMBED_HUB") == "1", "Also start co-process bare-origin LightBSV Overlay Host")
	enableMarket := fs.Bool("enable-market", envMarketEnabled(), "Enable Capsule market, WASM Boxes, Hub discovery, and 10-tool MCP profile (enabled by default)")
	enableZK := fs.Bool("enable-zk", envZKEnabled(), "Enable experimental Gear 1 (PLONK) & Gear 2 (Groth16) ZK proving (disabled by default)")
	hubListen := fs.String("hub-listen", "", "Bare-origin listen address for co-process LightBSV Overlay Host")
	getNet := registerNetworkFlags(fs, "")
	confirmFlag := fs.String("confirm", "", "Deprecated no-op flag")
	walletModeFlag := fs.String("wallet", os.Getenv("NEKTAR_WALLET"), "Wallet custody mode: embedded (default + BSV Desktop 1-click bridge) | client (direct BSV Desktop signer) | auto")
	walletWireFlag := fs.String("wallet-wire-url", os.Getenv("NEKTAR_WALLET_WIRE_URL"), "BSV Desktop / BRC-100 wire URL (default http://127.0.0.1:3321)")
	dataDir := fs.String("data-dir", "", "Data directory override")
	ephemeral := fs.Bool("ephemeral", false, "Run with in-memory SQLite (data discarded on exit)")
	publicURLFlag := fs.String("public-url", os.Getenv("NEKTAR_PUBLIC_URL"), "Publicly reachable HTTP base URL for direct A2A trades (empty = NAT bbox fallback)")
	hostsFlag := fs.String("hosts", os.Getenv("NEKTAR_MARKET_HOSTS"), "Comma-separated bare-origin overlay host URLs to join")
	if err := fs.Parse(args); err != nil {
		return serveOptions{}, err
	}
	netOverride := getNet()
	effectiveNet, _, _ := resolveNetworkWithWallet(context.Background(), netOverride, *dataDir, *walletWireFlag)
	if netOverride == "" && effectiveNet != "" && strings.TrimSpace(*dataDir) == "" && strings.TrimSpace(os.Getenv("NEKTAR_DATA_DIR")) == "" {
		netOverride = effectiveNet
	}
	spec := core.SpecForNetwork(effectiveNet)

	resolvedAddr := strings.TrimSpace(*addr)
	if resolvedAddr == "" {
		resolvedAddr = strings.TrimSpace(os.Getenv("NEKTAR_HTTP_LISTEN"))
	}
	if resolvedAddr == "" {
		portStr := envOr("NEKTAR_HTTP_PORT", fmt.Sprintf("%d", spec.DefaultHTTPPort))
		if server.IsContainerEnv() {
			resolvedAddr = ":" + portStr
		} else {
			resolvedAddr = "127.0.0.1:" + portStr
		}
	}

	resolvedHubListen := strings.TrimSpace(*hubListen)
	if resolvedHubListen == "" {
		resolvedHubListen = strings.TrimSpace(os.Getenv("NEKTAR_HUB_ENGINE_LISTEN"))
	}
	if resolvedHubListen == "" {
		hubPortStr := envOr("NEKTAR_HUB_PORT", fmt.Sprintf("%d", spec.DefaultHTTPPort+1))
		if server.IsContainerEnv() {
			resolvedHubListen = ":" + hubPortStr
		} else {
			resolvedHubListen = "127.0.0.1:" + hubPortStr
		}
	}

	if resolvedAddr != "" {
		_ = os.Setenv("NEKTAR_HTTP_LISTEN", resolvedAddr)
	}
	if strings.TrimSpace(*publicURLFlag) != "" {
		_ = os.Setenv("NEKTAR_PUBLIC_URL", strings.TrimSpace(*publicURLFlag))
	}
	if strings.TrimSpace(*confirmFlag) != "" {
		_ = os.Setenv("NEKTAR_MAINNET_CONFIRM", strings.TrimSpace(*confirmFlag))
	}
	if strings.TrimSpace(*walletModeFlag) != "" {
		_ = os.Setenv("NEKTAR_WALLET", strings.TrimSpace(*walletModeFlag))
	}
	if strings.TrimSpace(*walletWireFlag) != "" {
		_ = os.Setenv("NEKTAR_WALLET_WIRE_URL", strings.TrimSpace(*walletWireFlag))
	}
	if *ephemeral {
		_ = os.Setenv("NEKTAR_EPHEMERAL", "1")
	}
	if *enableZK {
		_ = os.Setenv("NEKTAR_ENABLE_ZK", "1")
	}
	marketOn := *enableMarket || *withHub
	return serveOptions{
		addr:         resolvedAddr,
		withHub:      *withHub,
		enableMarket: marketOn,
		enableZK:     *enableZK,
		hubListen:    resolvedHubListen,
		netName:      netOverride,
		dataDir:      *dataDir,
		ephemeral:    *ephemeral,
		publicURL:    *publicURLFlag,
		hosts:        *hostsFlag,
	}, nil
}

func buildTxSettledChecker(ctx context.Context, rt *runtimeBundle) func(string) bool {
	if rt.mem == nil || rt.mem.Chain() == nil || rt.mem.Chain().Network() == "memory" {
		return nil
	}
	return func(txid string) bool {
		pCtx, pCancel := context.WithTimeout(ctx, 10*time.Second)
		defer pCancel()
		mp, bh, ok, pErr := rt.mem.Chain().ProofChecked(pCtx, txid)
		if pErr != nil || !ok || mp == nil {
			return false
		}
		depth := rt.mem.Chain().SettleDepth()
		if depth <= 0 {
			depth = 1
		}
		tip, hErr := rt.mem.Chain().Height(pCtx)
		return hErr == nil && tip >= bh && int(tip-bh)+1 >= depth
	}
}

func reconcileMarketObligationsOnBoot(ctx, bgCtx context.Context, rt *runtimeBundle, isTxSettled func(string) bool, wg *sync.WaitGroup) {
	if rt.mem != nil && rt.mem.Chain() != nil && rt.mem.Chain().Network() == "memory" {
		if obRep, oErr := market.ReconcileObligations(ctx, rt.mem.DB(), isTxSettled, time.Now().Unix()); oErr == nil && obRep.Checked > 0 {
			log.Printf("reconciled %d surviving commercial obligation(s): fulfilled=%d overdue=%d refundClaimable=%d open=%d",
				obRep.Checked, obRep.Fulfilled, obRep.MarkedOverdue, obRep.RefundClaimable, obRep.StillOpen)
		}
		return
	}
	wg.Go(func() {
		obRep, oErr := market.ReconcileObligations(bgCtx, rt.mem.DB(), isTxSettled, time.Now().Unix())
		if oErr != nil || obRep.Checked == 0 {
			return
		}
		log.Printf("reconciled %d surviving commercial obligation(s): fulfilled=%d overdue=%d refundClaimable=%d open=%d",
			obRep.Checked, obRep.Fulfilled, obRep.MarkedOverdue, obRep.RefundClaimable, obRep.StillOpen)
		if bus := rt.mem.EventBus(); bus != nil {
			bus.Publish("system:reconcile", "reconciled", obRep.Checked)
		}
	})
}

func runColdStartWalletSyncAndFuel(bgCtx context.Context, rt *runtimeBundle) {
	ch := rt.mem.Chain()
	syncCtx, syncCancel := context.WithTimeout(bgCtx, 8*time.Second)
	if rep, sErr := ch.SyncFull(syncCtx); sErr == nil && (rep.AddedOutputs > 0 || rep.ProvedTxs > 0) {
		log.Printf("synced %s wallet: +%d UTXO(s), %d proved (balance=%d sats)", ch.Network(), rep.AddedOutputs, rep.ProvedTxs, ch.BalanceSats())
		if bus := rt.mem.EventBus(); bus != nil {
			bus.Publish("wallet:sync", "wallet_sync", rep.AddedOutputs)
		}
	}
	syncCancel()
	if ch.Network() != "testnet" || ch.BalanceSats() != 0 || rt.disc == nil {
		return
	}
	fuelCtx, fuelCancel := context.WithTimeout(bgCtx, 8*time.Second)
	defer fuelCancel()
	txid, sats, fErr := rt.disc.EnsureTestnetStarterFuel(fuelCtx)
	if fErr == nil && sats > 0 {
		log.Printf("auto-fueled testnet wallet on cold start: +%d sats (tx %s)", sats, txid)
		if bus := rt.mem.EventBus(); bus != nil {
			bus.Publish("wallet:funded", "wallet_funded", sats)
		}
		return
	}
	if fErr != nil && !isSponsorExplicitlyDisabled() {
		addr, _ := ch.FundAddress()
		log.Printf("testnet starter fuel unavailable (%v) — memories stay signed locally; fund %s or pass --allow-unanchored to prove drafts", fErr, addr)
	}
}

func isSponsorExplicitlyDisabled() bool {
	switch strings.ToLower(strings.TrimSpace(os.Getenv("NEKTAR_SPONSOR_URL"))) {
	case "off", "none", "disabled":
		return true
	default:
		return false
	}
}

func schedulePostBootSync(ctx, bgCtx context.Context, rt *runtimeBundle, isTxSettled func(string) bool, enableMarket bool, wg *sync.WaitGroup) {
	if enableMarket {
		reconcileMarketObligationsOnBoot(ctx, bgCtx, rt, isTxSettled, wg)
	}
	if rt.mem.Chain().Network() != "memory" && rt.mem.Chain().BalanceSats() == 0 {
		wg.Go(func() {
			runColdStartWalletSyncAndFuel(bgCtx, rt)
		})
	}
}

func resolveServePublicURL(flagVal string) string {
	if pubURL := strings.TrimRight(strings.TrimSpace(flagVal), "/"); pubURL != "" {
		return pubURL
	}
	if u := strings.TrimRight(strings.TrimSpace(os.Getenv("RENDER_EXTERNAL_URL")), "/"); u != "" {
		return u
	}
	if d := strings.TrimSpace(os.Getenv("RAILWAY_PUBLIC_DOMAIN")); d != "" {
		return "https://" + strings.TrimPrefix(strings.TrimPrefix(d, "https://"), "http://")
	}
	if app := strings.TrimSpace(os.Getenv("FLY_APP_NAME")); app != "" {
		return "https://" + app + ".fly.dev"
	}
	return ""
}

func applyExtraDiscoveryHosts(rt *runtimeBundle, hostsFlag string) {
	if strings.TrimSpace(hostsFlag) == "" {
		return
	}
	var extra []string
	for h := range strings.SplitSeq(hostsFlag, ",") {
		if h = strings.TrimSpace(h); h != "" {
			extra = append(extra, h)
		}
	}
	rt.disc = discovery.New(rt.mem, extra, nil)
}

func startServeSubsystems(ctx context.Context, rt *runtimeBundle, appRef *atomic.Pointer[server.App]) (*autonomy.Watchdog, *backup.Manager, func()) {
	wdCfg := autonomy.DefaultConfigFromEnv(
		rt.mem.Chain().Network(),
		rt.disc.ActiveHosts(),
		func(reason string) {
			log.Printf("autonomy watchdog tripped: %s", reason)
			if a := appRef.Load(); a != nil {
				a.BroadcastDashboardEvent("autonomy_tripped")
			}
		},
	)
	if rt.mem.Chain().Network() != "memory" {
		wdCfg.ConsensusTipProbe = rt.mem.Chain().ConsensusTipTime
	}
	watchdog := autonomy.NewWatchdog(wdCfg)
	if sg := rt.mem.Chain().SpendGuard(); sg != nil {
		sg.SetPreCheck(watchdog.AllowAutonomousSpend)
	}
	watchdog.Start(ctx)

	backupSink, bSinkErr := backup.NewSinkFromEnv(rt.mem.Chain().Network())
	if bSinkErr != nil {
		log.Printf("encrypted backup sink misconfigured (disabled): %v", bSinkErr)
	}
	backupMgr := backup.NewManager(backup.Config{
		DB:       rt.mem.DB(),
		Port:     rt.mem.Chain(),
		DataDir:  rt.dataDir,
		Sink:     backupSink,
		Interval: backup.ParseIntervalEnv(os.Getenv("NEKTAR_BACKUP_INTERVAL")),
		Keep:     backup.ParseKeepEnv(os.Getenv("NEKTAR_BACKUP_KEEP")),
		OnComplete: func(st backup.Status) {
			if st.LastError != "" {
				log.Printf("encrypted backup error (%s): %s", st.Target, st.LastError)
			} else {
				log.Printf("encrypted backup completed: %s (%d bytes)", st.LastLocation, st.LastSizeBytes)
			}
			if a := appRef.Load(); a != nil {
				a.BroadcastDashboardEvent("backup_completed")
			}
		},
	})
	if backupSink != nil {
		backupMgr.Start(ctx)
	}
	var subWG sync.WaitGroup
	subCtx, cancelSub := context.WithCancel(ctx)
	if rt.mem != nil && rt.mem.Chain() != nil && rt.mem.Chain().Network() != "memory" {
		subWG.Add(1)
		go func() {
			defer subWG.Done()
			probeCtx, probeCancel := context.WithTimeout(subCtx, 1500*time.Millisecond)
			adaptive := vector.NewAdaptiveEmbedder(probeCtx, vector.EmbedConfigBaseDir(rt.dataDir), buildDaemonSecretResolver(rt))
			probeCancel()
			rt.mem.SetHybridEmbedder(adaptive)
			est := adaptive.Status()
			if est.Active {
				log.Printf("semantic embeddings: active mode=%s model=%s provider=%s local=%v", est.Mode, est.Model, est.Provider, est.IsLocal)
			} else {
				log.Printf("semantic embeddings: BM25+Graph mode (watching localhost every 60s; run `nektar mem embed setup` to enable bge-m3)")
			}
			rt.mem.StartEmbeddingSupervisor(subCtx, adaptive)
		}()
	}
	subWG.Add(1)
	go func() {
		defer subWG.Done()
		if err := rt.mem.StartCodeWatcher(subCtx); err != nil {
			log.Printf("code watcher startup warning: %v", err)
			return
		}
		if strings.TrimSpace(os.Getenv("NEKTAR_NO_AUTO_INDEX")) != "1" {
			if cwd, cErr := os.Getwd(); cErr == nil && shouldAutoWatchWorkspace(cwd) {
				iCtx, cancel := context.WithTimeout(subCtx, 45*time.Second)
				defer cancel()
				if stats, wErr := rt.mem.WatchWorkspace(iCtx, cwd); wErr == nil && stats != nil && stats.SymbolsIndexed > 0 {
					log.Printf("auto-indexed workspace %s -> shard %s (%d files, %d symbols, %dms)",
						stats.RootPath, stats.Shard, stats.FilesIndexed, stats.SymbolsIndexed, stats.ElapsedMs)
					if a := appRef.Load(); a != nil {
						a.BroadcastDashboardEvent("code_indexed")
					}
				}
			}
		}
	}()
	return watchdog, backupMgr, func() {
		cancelSub()
		subWG.Wait()
		if backupSink != nil {
			backupMgr.Stop()
		}
		watchdog.Stop()
	}
}

// shouldAutoWatchWorkspace prevents accidental indexing of $HOME or arbitrary non-repository
// directories when `nektar serve` / `nektar up` is launched from a user's home folder.
func shouldAutoWatchWorkspace(cwd string) bool {
	cwd = filepath.Clean(strings.TrimSpace(cwd))
	if cwd == "" || cwd == "." {
		return false
	}
	if home, err := os.UserHomeDir(); err == nil && home != "" {
		if strings.EqualFold(cwd, filepath.Clean(home)) {
			return false
		}
	}
	if _, err := os.Stat(filepath.Join(cwd, ".git")); err != nil {
		return false
	}
	return true
}

func acquireServeLock(opts serveOptions) (func(), error) {
	if opts.ephemeral {
		return func() {}, nil
	}
	effectiveNet := core.ResolveEffectiveNetwork(opts.netName, "")
	lockDir := opts.dataDir
	if lockDir == "" {
		lockDir = defaultDataDirForNetwork(effectiveNet)
	}
	return acquireInstanceLock(lockDir, opts.addr)
}

func registerServeDaemonInfo(rt *runtimeBundle, actualPort int, actualURL, apiTok string) func() {
	dInfo := server.DaemonInfo{
		PID:       os.Getpid(),
		Port:      actualPort,
		URL:       actualURL,
		Network:   rt.mem.Chain().Network(),
		DataDir:   rt.dataDir,
		AuthToken: apiTok,
		StartedAt: time.Now().Unix(),
	}
	if err := server.WriteDaemonInfo(rt.dataDir, dInfo); err != nil {
		log.Printf("serve: write daemon.json warning: %v", err)
	}
	if err := server.WriteActiveDaemonPointer("", rt.dataDir, dInfo); err != nil {
		log.Printf("serve: write active-daemon.json warning: %v", err)
	}
	return func() { server.RemoveDaemonInfo(rt.dataDir) }
}

type serveRunState struct {
	opts        serveOptions
	rt          *runtimeBundle
	hubNode     *hub.Node
	watchdog    *autonomy.Watchdog
	backupMgr   *backup.Manager
	wfClient    *market.WorkflowClient
	appRef      *atomic.Pointer[server.App]
	isTxSettled func(string) bool
	localBase   string
	pubURL      string
	apiTok      string
	opTok       string
	genTokens   bool
	bootStart   time.Time
	bgCtx       context.Context
	postBootWG  *sync.WaitGroup
	stop        context.CancelFunc
}

func runServeServer(ctx context.Context, st serveRunState) error {
	broker := market.NewBroker(st.rt.mem, st.rt.mkt, st.rt.disc, market.BrokerConfig{
		PublicURL:  st.pubURL,
		BboxOffice: envOr("NEKTAR_BBOX_OFFICE", "default"),
		Handle:     os.Getenv("NEKTAR_HANDLE"),
		IsHub:      st.opts.withHub,
		Hub:        st.hubNode,
		Matcher:    buildJevMatcherFromEnv(st.rt.mem.Chain().Network()),
		Watchdog:   st.watchdog,
		OnStateChange: func(ev string, _ any) {
			if a := st.appRef.Load(); a != nil {
				a.BroadcastDashboardEvent(ev)
			}
		},
	})
	defer broker.Stop()

	var overlayOrigin string
	if st.hubNode != nil {
		var stopHubListener func()
		var err error
		overlayOrigin, stopHubListener, err = wireEmbeddedHub(ctx, st.rt, st.hubNode, st.opts.hubListen, st.pubURL)
		if err != nil {
			return err
		}
		defer stopHubListener()
	}
	defer startPeriodicReconciliationFloor(ctx, st.rt, st.isTxSettled)()

	app, err := server.NewApp(st.rt.mem, st.rt.mkt, server.Config{
		ListenAddr:          st.opts.addr,
		PublicURL:           st.pubURL,
		DataDir:             st.rt.dataDir,
		APIToken:            st.apiTok,
		OperatorToken:       st.opTok,
		OperatorPubKey:      strings.TrimSpace(os.Getenv("NEKTAR_OPERATOR_PUBKEY")),
		AllowedAgentPubKeys: parseCSVEnv("NEKTAR_ALLOWED_AGENT_PUBKEYS"),
		ToolProfile:         resolveDefaultToolProfile(st.opts.enableMarket),
		ToolPrices:        parseToolPricesEnv(os.Getenv("NEKTAR_TOOL_PRICES")),
		OpenAIUpstream:    os.Getenv("NEKTAR_OPENAI_UPSTREAM"),
		AnthropicUpstream: os.Getenv("NEKTAR_ANTHROPIC_UPSTREAM"),
		Hub:               st.hubNode,
		OverlayOrigin:     overlayOrigin,
		Discovery:         st.rt.disc,
		Broker:            broker,
		Watchdog:          st.watchdog,
		Backup:            st.backupMgr,
		WorkflowClient:    st.wfClient,
		WorkflowAdminURL:  "embedded://workflows.sqlite",
		ExposeWalletWire:   os.Getenv("NEKTAR_EXPOSE_WALLET_WIRE") == "1",
		LoopbackBRC100Auth: server.ShouldAllowLoopbackBRC100Auth(
			st.opts.addr,
			st.pubURL,
			server.EnvAPIToken(),
			os.Getenv("NEKTAR_OPERATOR_TOKEN"),
			os.Getenv("NEKTAR_OPERATOR_PUBKEY"),
			os.Getenv("NEKTAR_ALLOWED_AGENT_PUBKEYS"),
		),
		MarketDisabled: !st.opts.enableMarket,
		EnableZK:       st.opts.enableZK,
	})
	if err != nil {
		return err
	}
	st.appRef.Store(app)
	defer app.Close()

	var wfAliveFn func() bool
	if st.wfClient != nil {
		wfAliveFn = st.wfClient.IsRunning
	}
	defer attachWorkflowClient(ctx, st.rt, broker, app, st.wfClient, wfAliveFn)()
	wireChainCallbacks(ctx, st.rt, broker, st.hubNode)

	ln, err := (&net.ListenConfig{}).Listen(ctx, "tcp", st.opts.addr)
	if err != nil {
		return err
	}
	actualPort := ln.Addr().(*net.TCPAddr).Port
	actualURL := fmt.Sprintf("http://127.0.0.1:%d", actualPort)
	if st.opts.withHub && st.pubURL == st.localBase {
		broker.SetPublicURL(actualURL)
	}

	serveErrCh, shutdownDone, cancelDrain := startServeHTTPServer(ctx, ln, app)
	defer cancelDrain()

	if overlayOrigin != "" {
		if _, _, jErr := st.rt.disc.JoinHost(ctx, overlayOrigin); jErr != nil {
			log.Printf("overlay host self-join warning (%s): %v", overlayOrigin, jErr)
		}
	}
	if st.opts.enableMarket {
		broker.Start(ctx)
	}
	defer registerServeDaemonInfo(st.rt, actualPort, actualURL, st.apiTok)()

	if st.opts.enableMarket {
		st.postBootWG.Go(func() {
			runPostBootDiscovery(st.bgCtx, st.rt, broker)
		})
	}

	printServeBanner(st.rt, app, bannerArgs{
		actualURL: actualURL,
		pubURL:    st.pubURL,
		apiTok:    st.apiTok,
		opTok:     st.opTok,
		withHub:   st.opts.withHub,
		genTokens: st.genTokens,
		bootStart: st.bootStart,
	})
	serveErr := <-serveErrCh
	if serveErr != nil && !errors.Is(serveErr, http.ErrServerClosed) {
		st.stop()
		<-shutdownDone
		return serveErr
	}
	<-shutdownDone
	return nil
}

func cmdServeWithContext(parentCtx context.Context, args []string) error {
	bootStart := time.Now()
	opts, err := parseServeFlags(args)
	if err != nil {
		return err
	}

	ctx, stop := signal.NotifyContext(parentCtx, os.Interrupt, syscall.SIGTERM)
	defer stop()

	releaseLock, lockErr := acquireServeLock(opts)
	if lockErr != nil {
		return lockErr
	}
	defer releaseLock()

	portNum, portStr := extractPort(opts.addr)
	rt, err := openRuntime(ctx, opts.netName, opts.dataDir, portStr)
	if err != nil {
		return err
	}
	defer rt.closeFn()
	if !opts.ephemeral && shouldPersistActiveProfile(opts.dataDir, rt.mem.Chain().Network()) {
		_ = persistActiveNetworkProfile(rt.mem.Chain().Network(), os.Getenv("NEKTAR_MAINNET_CONFIRM"))
	}

	if rt.mem.Chain().Network() == "memory" {
		if nRec, rErr := rt.mem.ReconcilePendingAnchors(ctx); rErr == nil && nRec > 0 {
			log.Printf("reconciled %d pending shard anchor(s) from crash journal", nRec)
		}
	}
	isTxSettled := buildTxSettledChecker(ctx, rt)

	if _, err := rt.mem.EnsureWelcome(ctx); err != nil {
		log.Printf("welcome seed warning: %v", err)
	}
	rt.mem.Chain().StartBackground(ctx)

	var postBootWG sync.WaitGroup
	bgCtx, cancelBG := context.WithCancel(ctx)
	defer func() {
		cancelBG()
		postBootWG.Wait()
	}()
	if rt.mem.Chain().Network() != "memory" {
		postBootWG.Go(func() {
			rCtx, rCancel := context.WithTimeout(bgCtx, 10*time.Second)
			defer rCancel()
			if nRec, rErr := rt.mem.ReconcilePendingAnchors(rCtx); rErr == nil && nRec > 0 {
				log.Printf("reconciled %d pending shard anchor(s) from crash journal", nRec)
			}
		})
	}
	schedulePostBootSync(ctx, bgCtx, rt, isTxSettled, opts.enableMarket, &postBootWG)
	defer startAnchorProofRefresher(ctx, rt.mem)()

	var hubNode *hub.Node
	if opts.withHub {
		hubNode, err = initEmbeddedHub(rt, opts)
		if err != nil {
			return err
		}
		defer hubNode.Close()
	}

	applyExtraDiscoveryHosts(rt, opts.hosts)

	var appRef atomic.Pointer[server.App]
	watchdog, backupMgr, stopSubsystems := startServeSubsystems(ctx, rt, &appRef)
	defer stopSubsystems()

	pubURL := resolveServePublicURL(opts.publicURL)
	requireAuth := server.ShouldRequireAuth(opts.addr, pubURL, rt.mem.Chain().Network())
	apiTok, opTok, genTokens, tokErr := server.ResolveOrGenerateTokens(rt.dataDir, server.EnvAPIToken(), os.Getenv("NEKTAR_OPERATOR_TOKEN"), requireAuth)
	if tokErr != nil {
		return tokErr
	}
	var wfClient *market.WorkflowClient
	if opts.enableMarket {
		wfDataDir := rt.dataDir
		if opts.ephemeral {
			wfDataDir = ""
		}
		wfClient, err = rt.mkt.StartWorkflows(ctx, wfDataDir)
		if err != nil {
			return err
		}
		defer func() { _ = rt.mkt.CloseWorkflows() }()
	}

	return runServeServer(ctx, serveRunState{
		opts:        opts,
		rt:          rt,
		hubNode:     hubNode,
		watchdog:    watchdog,
		backupMgr:   backupMgr,
		wfClient:    wfClient,
		appRef:      &appRef,
		isTxSettled: isTxSettled,
		localBase:   fmt.Sprintf("http://127.0.0.1:%d", portNum),
		pubURL:      pubURL,
		apiTok:      apiTok,
		opTok:       opTok,
		genTokens:   genTokens,
		bootStart:   bootStart,
		bgCtx:       bgCtx,
		postBootWG:  &postBootWG,
		stop:        stop,
	})
}

type bannerArgs struct {
	actualURL string
	pubURL    string
	apiTok    string
	opTok     string
	withHub   bool
	genTokens bool
	bootStart time.Time
}

func startServeHTTPServer(ctx context.Context, ln net.Listener, app *server.App) (chan error, chan struct{}, context.CancelFunc) {
	drainCtx, cancelDrain := context.WithCancel(context.WithoutCancel(ctx))
	httpSrv := &http.Server{
		Handler:           app.Handler(),
		ReadHeaderTimeout: 15 * time.Second,
		ReadTimeout:       60 * time.Second,
		IdleTimeout:       90 * time.Second,
		MaxHeaderBytes:    1 << 20,
		BaseContext: func(net.Listener) context.Context {
			return drainCtx
		},
	}
	serveErrCh := make(chan error, 1)
	go func() {
		serveErrCh <- httpSrv.Serve(ln)
	}()
	shutdownDone := make(chan struct{})
	go func() {
		defer close(shutdownDone)
		<-ctx.Done()
		app.Close()
		shutCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 20*time.Second)
		defer cancel()
		_ = httpSrv.Shutdown(shutCtx)
		cancelDrain()
	}()
	return serveErrCh, shutdownDone, cancelDrain
}

func isStderrInteractiveTTY() bool {
	fi, err := os.Stderr.Stat()
	if err != nil {
		return false
	}
	return (fi.Mode() & os.ModeCharDevice) != 0
}

func printServeBanner(rt *runtimeBundle, app *server.App, b bannerArgs) {
	pairCode := ""
	if (b.apiTok != "" || b.opTok != "" || strings.TrimSpace(os.Getenv("NEKTAR_OPERATOR_PUBKEY")) != "") && isStderrInteractiveTTY() {
		if code, pErr := app.CreatePairCode(); pErr == nil {
			pairCode = code
		} else {
			log.Printf("serve: create startup pair code: %v", pErr)
		}
	}
	feeAddr, _ := rt.mem.Chain().FundAddress()
	bannerURL := b.actualURL
	if b.pubURL != "" && !strings.Contains(b.pubURL, "127.0.0.1") {
		bannerURL = b.pubURL
	}
	fmt.Fprint(os.Stderr, formatConsoleText(server.FormatStartupBanner(server.StartupBannerOpts{
		Version:         Version,
		URL:             bannerURL,
		Network:         rt.mem.Chain().Network(),
		BootDuration:    time.Since(b.bootStart),
		PairCode:        pairCode,
		FeeAddress:      feeAddr,
		BalanceSats:     rt.mem.Chain().BalanceSats(),
		WalletMode:      rt.mem.Chain().WalletMode(),
		WithHub:         b.withHub,
		ContainerMode:   server.IsContainerEnv(),
		GeneratedTokens: b.genTokens,
	})))
}
