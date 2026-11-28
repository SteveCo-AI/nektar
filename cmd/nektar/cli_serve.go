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
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/kryptokrates/nektar/internal/autonomy"
	"github.com/kryptokrates/nektar/internal/backup"
	"github.com/kryptokrates/nektar/internal/discovery"
	"github.com/kryptokrates/nektar/internal/hub"
	"github.com/kryptokrates/nektar/internal/market"
	"github.com/kryptokrates/nektar/internal/server"
)

func cmdServe(args []string) error {
	return cmdServeWithContext(context.Background(), args)
}

type serveOptions struct {
	addr           string
	withHub        bool
	seedBounties   bool
	hubRole        string
	feePreset      string
	upstreamSpines string
	netName        string
	dataDir        string
	ephemeral      bool
	publicURL      string
	hosts          string
}

func parseServeFlags(args []string) (serveOptions, error) {
	fs := flag.NewFlagSet("serve", flag.ContinueOnError)
	defaultListen := "127.0.0.1:" + envOr("NEKTAR_HTTP_PORT", DefaultLocalPort)
	if server.IsContainerEnv() {
		defaultListen = ":" + envOr("NEKTAR_HTTP_PORT", DefaultLocalPort)
	}
	addr := fs.String("listen", defaultListen, "HTTP listen address")
	withHub := fs.Bool("hub", os.Getenv("NEKTAR_EMBED_HUB") == "1", "Mount embedded durable SQLite Go Overlay Hub at /hub/")
	seedBountiesFlag := fs.Bool("seed-bounties", os.Getenv("NEKTAR_HUB_SEED_BOUNTIES") == "1", "Explicitly fund Hub-sponsored bounties out of Hub wallet (default: false)")
	hubRoleFlag := fs.String("hub-role", os.Getenv("NEKTAR_HUB_ROLE"), "Embedded Hub topology role (leaf|spine)")
	feePresetFlag := fs.String("fee-preset", os.Getenv("NEKTAR_HUB_FEE_PRESET"), "Embedded Hub fee preset (free|spine_wholesale|lightbsv_egress|hybrid)")
	upstreamSpinesFlag := fs.String("upstream-spines", os.Getenv("NEKTAR_UPSTREAM_SPINES"), "Comma-separated Spine Hub URLs for Leaf upstream forwarding")
	netName := fs.String("network", "", "Network override (memory|regtest|testnet|main)")
	confirmFlag := fs.String("confirm", "", "Mainnet acknowledgement (pass I_UNDERSTAND with --network main)")
	walletModeFlag := fs.String("wallet", os.Getenv("NEKTAR_WALLET"), "Wallet custody mode: auto (default: BSV Desktop if running on :3321, else embedded) | client | embedded")
	walletWireFlag := fs.String("wallet-wire-url", os.Getenv("NEKTAR_WALLET_WIRE_URL"), "BSV Desktop / BRC-100 wire URL (default http://127.0.0.1:3321)")
	dataDir := fs.String("data-dir", "", "Data directory override")
	ephemeral := fs.Bool("ephemeral", false, "Run with in-memory SQLite (data discarded on exit)")
	publicURLFlag := fs.String("public-url", os.Getenv("NEKTAR_PUBLIC_URL"), "Publicly reachable HTTP base URL for direct A2A trades (empty = NAT bbox fallback)")
	hostsFlag := fs.String("hosts", os.Getenv("NEKTAR_MARKET_HOSTS"), "Comma-separated market hub URLs to join")
	if err := fs.Parse(args); err != nil {
		return serveOptions{}, err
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
	return serveOptions{
		addr:           *addr,
		withHub:        *withHub,
		seedBounties:   *seedBountiesFlag,
		hubRole:        *hubRoleFlag,
		feePreset:      *feePresetFlag,
		upstreamSpines: *upstreamSpinesFlag,
		netName:        *netName,
		dataDir:        *dataDir,
		ephemeral:      *ephemeral,
		publicURL:      *publicURLFlag,
		hosts:          *hostsFlag,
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

func schedulePostBootSync(ctx, bgCtx context.Context, rt *runtimeBundle, isTxSettled func(string) bool, wg *sync.WaitGroup) {
	if rt.mem != nil && rt.mem.Chain() != nil && rt.mem.Chain().Network() == "memory" {
		if obRep, oErr := market.ReconcileObligations(ctx, rt.mem.DB(), isTxSettled, time.Now().Unix()); oErr == nil && obRep.Checked > 0 {
			log.Printf("reconciled %d surviving commercial obligation(s): fulfilled=%d overdue=%d refundClaimable=%d open=%d",
				obRep.Checked, obRep.Fulfilled, obRep.MarkedOverdue, obRep.RefundClaimable, obRep.StillOpen)
		}
	} else {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if obRep, oErr := market.ReconcileObligations(bgCtx, rt.mem.DB(), isTxSettled, time.Now().Unix()); oErr == nil && obRep.Checked > 0 {
				log.Printf("reconciled %d surviving commercial obligation(s): fulfilled=%d overdue=%d refundClaimable=%d open=%d",
					obRep.Checked, obRep.Fulfilled, obRep.MarkedOverdue, obRep.RefundClaimable, obRep.StillOpen)
			}
		}()
	}
	if rt.mem.Chain().Network() != "memory" && rt.mem.Chain().BalanceSats() == 0 { //nolint:contextcheck // chain.Port.BalanceSats has no context parameter
		wg.Add(1)
		go func() {
			defer wg.Done()
			syncCtx, syncCancel := context.WithTimeout(bgCtx, 8*time.Second)
			defer syncCancel()
			if rep, sErr := rt.mem.Chain().SyncFull(syncCtx); sErr == nil && (rep.AddedOutputs > 0 || rep.ProvedTxs > 0) {
				log.Printf("synced %s wallet: +%d UTXO(s), %d proved (balance=%d sats)", rt.mem.Chain().Network(), rep.AddedOutputs, rep.ProvedTxs, rt.mem.Chain().BalanceSats()) //nolint:contextcheck // chain.Port.BalanceSats has no context parameter
			}
		}()
	}
}

func resolveServePublicURL(flagVal string) string {
	if pubURL := strings.TrimRight(strings.TrimSpace(flagVal), "/"); pubURL != "" {
		return pubURL
	}
	// Derive public URL from standard PaaS platform env vars when present; NEVER advertise 127.0.0.1
	// on public market lanes (empty pubURL cleanly selects NAT/bbox fallback).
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
	for _, h := range strings.Split(hostsFlag, ",") {
		if h = strings.TrimSpace(h); h != "" {
			extra = append(extra, h)
		}
	}
	rt.disc = discovery.New(rt.mem, extra, nil)
}

func startServeSubsystems(ctx context.Context, rt *runtimeBundle, appRef *atomic.Pointer[server.App]) (*autonomy.Watchdog, *backup.Manager, func()) {
	watchdog := autonomy.NewWatchdog(autonomy.DefaultConfigFromEnv(
		rt.mem.Chain().Network(),
		rt.disc.ActiveHosts(), //nolint:contextcheck // discovery.ActiveHosts has no context parameter
		func(reason string) {
			log.Printf("autonomy watchdog tripped: %s", reason)
			if a := appRef.Load(); a != nil {
				a.BroadcastDashboardEvent("autonomy_tripped")
			}
		},
	))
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
	return watchdog, backupMgr, func() {
		if backupSink != nil {
			backupMgr.Stop()
		}
		watchdog.Stop()
	}
}

func cmdServeWithContext(parentCtx context.Context, args []string) error {
	if parentCtx == nil {
		parentCtx = context.Background()
	}
	bootStart := time.Now()
	opts, err := parseServeFlags(args)
	if err != nil {
		return err
	}

	ctx, stop := signal.NotifyContext(parentCtx, os.Interrupt, syscall.SIGTERM)
	defer stop()

	effectiveNet := opts.netName
	if effectiveNet == "" {
		effectiveNet = envOr("NEKTAR_NETWORK", "testnet")
	}
	lockDir := opts.dataDir
	if lockDir == "" {
		lockDir = defaultDataDirForNetwork(effectiveNet)
	}
	if !opts.ephemeral {
		releaseLock, lockErr := acquireInstanceLock(lockDir, opts.addr)
		if lockErr != nil {
			return lockErr
		}
		defer releaseLock()
	}

	portNum, portStr := extractPort(opts.addr)
	rt, err := openRuntime(ctx, opts.netName, opts.dataDir, portStr)
	if err != nil {
		return err
	}
	defer rt.closeFn()

	if nRec, rErr := rt.mem.ReconcilePendingAnchors(ctx); rErr == nil && nRec > 0 {
		log.Printf("reconciled %d pending shard anchor(s) from crash journal", nRec)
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
	schedulePostBootSync(ctx, bgCtx, rt, isTxSettled, &postBootWG)
	stopRefresher := startAnchorProofRefresher(ctx, rt.mem)
	defer stopRefresher()

	var hubNode *hub.Node
	var liqState *hub.LiquidityState
	var upstreamSpines []string
	if opts.withHub {
		hubNode, liqState, upstreamSpines, err = initEmbeddedHub(ctx, rt, opts.dataDir, opts.hubRole, opts.feePreset, opts.upstreamSpines, opts.seedBounties)
		if err != nil {
			return err
		}
		defer hubNode.Close()
	}

	localBase := fmt.Sprintf("http://127.0.0.1:%d", portNum)
	pubURL := resolveServePublicURL(opts.publicURL)
	applyExtraDiscoveryHosts(rt, opts.hosts) //nolint:contextcheck // discovery.New has no context parameter

	var appRef atomic.Pointer[server.App]
	watchdog, backupMgr, stopSubsystems := startServeSubsystems(ctx, rt, &appRef)
	defer stopSubsystems()

	requireAuth := server.IsContainerEnv() || server.IsNonLoopbackListen(opts.addr)
	apiTok, opTok, genTokens := server.ResolveOrGenerateTokens(rt.dataDir, os.Getenv("NEKTAR_API_TOKEN"), os.Getenv("NEKTAR_OPERATOR_TOKEN"), requireAuth)
	wfDataDir := rt.dataDir
	if opts.ephemeral {
		wfDataDir = ""
	}
	wfClient, err := rt.mkt.StartWorkflows(ctx, wfDataDir)
	if err != nil {
		return err
	}
	defer func() { _ = rt.mkt.CloseWorkflows() }()

	broker := market.NewBroker(rt.mem, rt.mkt, rt.disc, market.BrokerConfig{ //nolint:contextcheck // market.NewBroker has no context parameter
		PublicURL:  pubURL,
		BboxOffice: envOr("NEKTAR_BBOX_OFFICE", "default"),
		Handle:     os.Getenv("NEKTAR_HANDLE"),
		IsHub:      opts.withHub,
		Hub:        hubNode,
		Matcher:    buildJevMatcherFromEnv(rt.mem.Chain().Network()),
		Watchdog:   watchdog,
		OnStateChange: func(ev string, _ any) {
			if a := appRef.Load(); a != nil {
				a.BroadcastDashboardEvent(ev)
			}
		},
	})
	defer broker.Stop() //nolint:contextcheck // broker.Stop has no context parameter
	if liqState != nil {
		broker.SetAdvertisedPacks(liqState.Packs, liqState.BountyDomains)
	}
	if hubNode != nil {
		stopEngineSrv := wireEmbeddedHub(ctx, rt, hubNode, upstreamSpines, pubURL)
		defer stopEngineSrv()
	}
	stopReconcileFloor := startPeriodicReconciliationFloor(ctx, rt, hubNode, isTxSettled)
	defer stopReconcileFloor()

	app, err := server.NewApp(rt.mem, rt.mkt, server.Config{ //nolint:contextcheck // server.NewApp has no context parameter
		ListenAddr:        opts.addr,
		PublicURL:         pubURL,
		DataDir:           rt.dataDir,
		APIToken:          apiTok,
		OperatorToken:     opTok,
		ToolProfile:       envOr("NEKTAR_TOOL_PROFILE", "agent"),
		ToolPrices:        parseToolPricesEnv(os.Getenv("NEKTAR_TOOL_PRICES")),
		OpenAIUpstream:    os.Getenv("NEKTAR_OPENAI_UPSTREAM"),
		AnthropicUpstream: os.Getenv("NEKTAR_ANTHROPIC_UPSTREAM"),
		Hub:               hubNode,
		Discovery:         rt.disc,
		Broker:            broker,
		Watchdog:          watchdog,
		Backup:            backupMgr,
		WorkflowClient:    wfClient,
		WorkflowAdminURL:  "embedded://workflows.sqlite",
		ExposeWalletWire:  os.Getenv("NEKTAR_EXPOSE_WALLET_WIRE") == "1",
	})
	if err != nil {
		return err
	}
	appRef.Store(app)
	defer app.Close()

	stopWorkflowHooks := attachWorkflowClient(ctx, rt, broker, app, wfClient, "embedded://workflows.sqlite", wfClient.IsRunning)
	defer stopWorkflowHooks()
	wireChainCallbacks(ctx, rt, broker, hubNode, liqState)

	ln, err := (&net.ListenConfig{}).Listen(ctx, "tcp", opts.addr)
	if err != nil {
		return err
	}
	actualPort := ln.Addr().(*net.TCPAddr).Port
	actualURL := fmt.Sprintf("http://127.0.0.1:%d", actualPort)
	if opts.withHub && pubURL == localBase {
		broker.SetPublicURL(actualURL)
	}

	serveErrCh, shutdownDone, cancelDrain := startServeHTTPServer(ctx, ln, app, hubNode)
	defer cancelDrain()

	if opts.withHub {
		if _, _, jErr := rt.disc.JoinHost(ctx, actualURL+"/hub"); jErr != nil {
			log.Printf("hub self-join warning: %v", jErr)
		}
	}
	broker.Start(ctx)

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
	defer server.RemoveDaemonInfo(rt.dataDir)

	postBootWG.Add(1)
	go func() {
		defer postBootWG.Done()
		runPostBootDiscovery(bgCtx, rt, broker)
	}()

	printServeBanner(rt, app, bannerArgs{
		actualURL: actualURL,
		pubURL:    pubURL,
		apiTok:    apiTok,
		opTok:     opTok,
		withHub:   opts.withHub,
		genTokens: genTokens,
		bootStart: bootStart,
	})
	serveErr := <-serveErrCh
	if serveErr != nil && !errors.Is(serveErr, http.ErrServerClosed) {
		stop()
		<-shutdownDone
		return serveErr
	}
	<-shutdownDone
	return nil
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

func startServeHTTPServer(ctx context.Context, ln net.Listener, app *server.App, hubNode *hub.Node) (chan error, chan struct{}, context.CancelFunc) {
	drainCtx, cancelDrain := context.WithCancel(context.WithoutCancel(ctx))
	httpSrv := &http.Server{
		Handler:           app.Handler(),
		ReadHeaderTimeout: 15 * time.Second,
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
		if hubNode != nil {
			hubNode.CloseSSE()
		}
		shutCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 20*time.Second)
		defer cancel()
		_ = httpSrv.Shutdown(shutCtx)
		cancelDrain()
	}()
	return serveErrCh, shutdownDone, cancelDrain
}

func printServeBanner(rt *runtimeBundle, app *server.App, b bannerArgs) {
	pairCode := ""
	if b.apiTok != "" || b.opTok != "" {
		pairCode = app.CreatePairCode()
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
