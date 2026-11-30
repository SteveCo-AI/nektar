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
	"syscall"
	"time"

	"github.com/bsv-blockchain/go-sdk/transaction"

	"github.com/kryptokrates/nektar/internal/chain"
	"github.com/kryptokrates/nektar/internal/core"
	"github.com/kryptokrates/nektar/internal/discovery"
	"github.com/kryptokrates/nektar/internal/fabric"
	"github.com/kryptokrates/nektar/internal/hub"
)

const hubUsage = `nektar hub — 1-command zero-Docker LightBSV Hub deployment & standalone overlay server

  nektar hub up [options]               start native single-binary Hub, peer with Spine & announce on dir
  nektar hub status [--dir <path>]      inspect hub process/service, health, fees & earnings
  nektar hub logs [--dir <path>]        show hub logs
  nektar hub down [--dir <path>]        stop hub cleanly (keys & SQLite preserved)
  nektar hub template <kind> [options]  print a 1-click template (coolify|dokploy|cloud-init|railway|render|fly|umbrel|casaos)
  nektar hub run [flags]                run foreground Go overlay hub directly in this process

Options for 'up':
  --domain <fqdn>          Public domain (serves BRC-180 /manifest.json + bfinger + bdns)
  --bdns-zone <64-hex>     Comma-separated LightBSV bdns zone/origin IDs to carry (tm_bdns_<z>, ls_bdns)
  --bweb-site <64-hex>     Comma-separated LightBSV bweb site IDs to carry (tm_bweb_<site>, ls_bweb)
  --bsecret-crypts <csv>   Comma-separated LightBSV bsecret crypts (default: nektar_nektarsecr)
  --borg-halls <csv>       Comma-separated LightBSV borg halls (default: nektar_nektarborg)
  --port <port>            Hub HTTP listen port in native mode (default: 18421)
  --docker                 Use Docker Compose stack instead of zero-Docker native binary mode
  --native                 Explicit alias for default zero-Docker native binary mode
  --network <testnet|main> Network (default: testnet; main requires --confirm I_UNDERSTAND)
  --mainnet                Shorthand for --network main (requires --confirm I_UNDERSTAND)
  --confirm I_UNDERSTAND   Required acknowledgement for mainnet
  --hub-role <leaf|spine>  Spine-and-Leaf topology role (default: leaf)
  --fee-preset <preset>    Monetization preset (free|spine_wholesale|lightbsv_egress|hybrid)
  --seed-bounties          Explicitly fund Hub-sponsored bounties out of Hub wallet (default: false)
  --dir <path>             Hub directory (default: ~/.nektar-hub)
  --dry                    Write .env + systemd unit without starting the Hub process
  --no-join                Skip auto-joining local running agent to this new hub
`

func cmdHub(args []string) error {
	if len(args) > 0 {
		switch args[0] {
		case "-h", "--help", "help":
			fmt.Print(hubUsage)
			return nil
		case "up":
			return cmdHubUp(args[1:])
		case "status", "logs", "down":
			return cmdHubLifecycle(args[0], args[1:])
		case "template":
			return cmdHubTemplate(args[1:])
		case "run":
			return cmdHubRun(args[1:])
		}
	}
	return cmdHubRun(args)
}

type hubRunOpts struct {
	addr           string
	netName        string
	dataDir        string
	upstreamSpines []string
	withLiquidity  bool
	seedBounties   bool
	lanes          string
	fabricUDP      string
	fabricPublish  string
	transportMode  hub.TransportMode
	feeSched       hub.FeeSchedule
}

func parseHubRunOpts(args []string) hubRunOpts {
	fs := flag.NewFlagSet("hub run", flag.ExitOnError)
	addr := fs.String("listen", ":"+envOr("NEKTAR_HUB_PORT", "18421"), "Hub HTTP listen address")
	netName := fs.String("network", envOr("NEKTAR_NETWORK", "testnet"), "Network name (memory|regtest|testnet|main)")
	dataDir := fs.String("data-dir", "", "Data directory for hub.sqlite")
	upstreamFlag := fs.String("upstream-spines", os.Getenv("NEKTAR_UPSTREAM_SPINES"), "Comma-separated catch-up Spine Hub URLs for BRC-24 /lookup backfill")
	withLiquidity := fs.Bool("liquidity", true, "Seed curated Hub starter shards & packs")
	seedBounties := fs.Bool("seed-bounties", os.Getenv("NEKTAR_HUB_SEED_BOUNTIES") == "1", "Explicitly fund Hub-sponsored bounties out of Hub wallet (default: false)")
	hubRoleFlag := fs.String("hub-role", os.Getenv("NEKTAR_HUB_ROLE"), "Hub topology role (leaf|spine)")
	feePresetFlag := fs.String("fee-preset", os.Getenv("NEKTAR_HUB_FEE_PRESET"), "Hub fee preset (free|spine_wholesale|lightbsv_egress|hybrid)")
	egressFeeFlag := fs.Uint64("egress-sats-per-100", 0, "Metered egress fee in satoshis per 100 market events")
	lookupPricesFlag := fs.String("lookup-prices", os.Getenv("NEKTAR_HUB_LOOKUP_PRICES"), "Priced lookup classes (e.g. history=5,export=20)")
	spinePeersFlag := fs.String("spine-peer-pubs", os.Getenv("NEKTAR_SPINE_PEER_PUBS"), "Comma-separated bilateral Spine peer pubkeys (settlement-free peering)")
	lanesFlag := fs.String("lanes", os.Getenv("NEKTAR_HUB_LANES"), "Optional comma-separated hex nibble lanes to mount (e.g. 0,1,2,3; default all 0..f)")
	fabricUDPFlag := fs.String("brc223-udp", os.Getenv("NEKTAR_HUB_BRC223_UDP"), "UDP listen address for BRC-223 topic interest datagrams (e.g. :18423)")
	fabricPubFlag := fs.String("brc223-publish", os.Getenv("NEKTAR_HUB_BRC223_PUBLISH"), "TCP listen address for LAN relay BRC-223 record publish (lan-relay mode)")
	transportFlag := fs.String("transport", os.Getenv("NEKTAR_HUB_TRANSPORT"), "Hub transport mode (plane|lan-relay|unicast; default plane)")
	_ = fs.Parse(args)

	visited := make(map[string]bool)
	fs.Visit(func(f *flag.Flag) { visited[f.Name] = true })

	feeSched := hub.LoadFeeSchedule(os.Getenv)
	if visited["fee-preset"] {
		feeSched = hub.DefaultFeeSchedule(*feePresetFlag)
		if envRole := strings.ToLower(strings.TrimSpace(os.Getenv("NEKTAR_HUB_ROLE"))); envRole == string(hub.RoleSpine) || envRole == string(hub.RoleLeaf) {
			feeSched.Role = hub.HubRole(envRole)
		}
	}
	if visited["hub-role"] {
		if r := strings.ToLower(strings.TrimSpace(*hubRoleFlag)); r == string(hub.RoleSpine) || r == string(hub.RoleLeaf) {
			feeSched.Role = hub.HubRole(r)
		}
	}
	applyHubFeeOverrides(&feeSched, visited, hubFeeOverrides{
		egressFee:    *egressFeeFlag,
		lookupPrices: *lookupPricesFlag,
		spinePeers:   *spinePeersFlag,
	})
	feeSched.Normalize()

	var tMode hub.TransportMode
	switch strings.ToLower(strings.TrimSpace(*transportFlag)) {
	case string(hub.TransportLanRelay):
		tMode = hub.TransportLanRelay
	case string(hub.TransportUnicast):
		tMode = hub.TransportUnicast
	default:
		tMode = hub.TransportPlane
	}

	return hubRunOpts{
		addr:           *addr,
		netName:        *netName,
		dataDir:        *dataDir,
		upstreamSpines: splitCSV(*upstreamFlag),
		withLiquidity:  *withLiquidity,
		seedBounties:   *seedBounties,
		lanes:          *lanesFlag,
		fabricUDP:      strings.TrimSpace(*fabricUDPFlag),
		fabricPublish:  strings.TrimSpace(*fabricPubFlag),
		transportMode:  tMode,
		feeSched:       feeSched,
	}
}

type hubFeeOverrides struct {
	egressFee    uint64
	lookupPrices string
	spinePeers   string
}

func applyHubFeeOverrides(feeSched *hub.FeeSchedule, visited map[string]bool, ov hubFeeOverrides) {
	if visited["egress-sats-per-100"] {
		feeSched.EgressSatsPer100Events = ov.egressFee
	}
	if visited["lookup-prices"] {
		feeSched.LookupPrices = hub.ParseLookupPrices(ov.lookupPrices)
	}
	if visited["spine-peer-pubs"] {
		feeSched.SpinePeerPubs = nil
		for _, p := range splitCSV(ov.spinePeers) {
			feeSched.SpinePeerPubs = append(feeSched.SpinePeerPubs, strings.ToLower(p))
		}
	}
}

func openHubRunRuntime(ctx context.Context, opts hubRunOpts) (*runtimeBundle, func(), error) {
	if !opts.withLiquidity && !opts.seedBounties && !opts.feeSched.HasAnyFees() && len(opts.upstreamSpines) == 0 {
		return nil, func() {}, nil
	}
	rt, rErr := openRuntime(ctx, opts.netName, opts.dataDir, envOr("NEKTAR_HUB_PORT", "18421"))
	if rErr != nil {
		if opts.feeSched.HasAnyFees() {
			return nil, nil, fmt.Errorf("hub: wallet runtime required when fees are enabled: %w", rErr)
		}
		log.Printf("hub liquidity runtime skipped: %v", rErr)
		return nil, func() {}, nil
	}
	if nRec, recErr := rt.mem.ReconcilePendingAnchors(ctx); recErr != nil {
		log.Printf("hub: ReconcilePendingAnchors warning: %v", recErr)
	} else if nRec > 0 {
		log.Printf("hub: reconciled %d pending anchor(s)", nRec)
	}
	rt.mem.Chain().StartBackground(ctx)
	stopRefresher := startAnchorProofRefresher(ctx, rt.mem)
	if opts.withLiquidity || opts.seedBounties {
		ensureHubDefaultSellerPolicy(rt) //nolint:contextcheck // store/market policy calls have no context parameter
	}
	return rt, func() {
		stopRefresher()
		rt.closeFn()
	}, nil
}

func attachStandaloneHubTracker(hCfg *hub.Config, rt *runtimeBundle, netName string) error {
	if rt != nil {
		hCfg.ChainTracker = rt.mem.Chain().Tracker()
		hCfg.FeeCollector = hub.NewPortFeeCollector(rt.mem.Chain())
		return nil
	}
	if netName != "main" && netName != "testnet" {
		return nil
	}
	headerSpec := strings.TrimSpace(os.Getenv("NEKTAR_HEADERS_SOURCE"))
	if headerSpec == "" {
		headerSpec = chain.DefaultHeaderSources(netName)
	}
	chainSpec := strings.TrimSpace(os.Getenv("NEKTAR_CHAIN_SPEC"))
	if chainSpec == "" {
		if netName == "main" {
			chainSpec = "woc:main"
		} else {
			chainSpec = "woc:test"
		}
	}
	settleSpec := strings.TrimSpace(os.Getenv("NEKTAR_SETTLE_SPEC"))
	wt, wErr := chain.NewWitnessedTrackerFromSpec(netName, headerSpec, chainSpec, settleSpec, core.SafeHTTPClientForNetwork(netName, 15*time.Second))
	if wErr != nil {
		return fmt.Errorf("hub: live network %q requires independent witnessed ChainTracker: %w", netName, wErr)
	}
	hCfg.ChainTracker = wt
	return nil
}

func wireStandaloneHubRuntime(ctx context.Context, node *hub.Node, rt *runtimeBundle, withLiquidity, seedBounties bool) {
	if rt == nil {
		return
	}
	node.SetEventBus(rt.mem.EventBus())
	if rt.disc != nil && rt.mkt != nil && rt.mkt.Policy() != nil {
		rt.disc.SetHubFeePolicy(rt.mkt.Policy().CanPayHubFee, rt.mkt.Policy().RecordHubFeeSpend)
	}
	if rt.disc != nil {
		node.SetHandleResolver(rt.disc.WellKnownHandleHandler("", node.DefaultBboxOffice()))
		node.SetEgressAuth(
			func(action, aud string, cursor int64, domainsCSV string) (string, string, string, string, error) {
				return discovery.SignEgressAuthHeaders(rt.disc.AnnounceKey(), action, aud, cursor, domainsCSV)
			},
			func(tCtx context.Context, spineURL string, minTopupSats uint64) error {
				_, tErr := rt.disc.TopUpHubEgressCredits(tCtx, spineURL, minTopupSats, rt.disc.AnnouncePubHex())
				return tErr
			},
		)
	}
	rt.mem.Chain().OnTxMined(func(txid string, height uint32, mp *transaction.MerklePath) {
		mCtx, cancel := context.WithTimeout(ctx, 15*time.Second)
		defer cancel()
		if _, aErr := rt.mem.RefreshAnchorProofByTxID(mCtx, txid, height, mp); aErr == nil {
			if _, lErr := hub.RefreshHubLiquidityStock(mCtx, rt.mem); lErr != nil {
				log.Printf("hub: RefreshHubLiquidityStock warning: %v", lErr)
			}
		}
		if bErr := node.OnBountyPayoutMined(txid); bErr != nil { //nolint:contextcheck // hub.Node.OnBountyPayoutMined has no context parameter
			log.Printf("hub: OnBountyPayoutMined %s: %v", txid, bErr)
		}
		if fErr := node.OnFeePaymentMined(txid, height); fErr != nil { //nolint:contextcheck // hub.Node.OnFeePaymentMined has no context parameter
			log.Printf("hub: OnFeePaymentMined %s: %v", txid, fErr)
		}
	})
	rt.mem.Chain().OnReorg(func(forkHeight uint32, _ []string) {
		rCtx, cancel := context.WithTimeout(ctx, 15*time.Second)
		defer cancel()
		if _, rErr := rt.mem.HandleReorg(forkHeight); rErr != nil { //nolint:contextcheck // memory.Service.HandleReorg has no context parameter
			log.Printf("hub: mem HandleReorg height=%d: %v", forkHeight, rErr)
		}
		if rErr := node.HandleReorg(rCtx, forkHeight); rErr != nil {
			log.Printf("hub: node HandleReorg height=%d: %v", forkHeight, rErr)
		}
	})
	if withLiquidity {
		if _, lErr := hub.ArmHubLiquidity(ctx, node, rt.mem, hub.LiquidityConfig{
			SeedStarterShards: true,
			ArmBounties:       seedBounties,
			StarterPriceSats:  90,
			BountyRewardSats:  100,
		}); lErr != nil {
			log.Printf("hub liquidity warning: %v", lErr)
		}
	}
}

func startHubCatchup(ctx context.Context, node *hub.Node) func() {
	catchupCtx, cancelCatchup := context.WithCancel(ctx)
	var catchupWG sync.WaitGroup
	if catchupPeers := parseCSVEnv("NEKTAR_CATCHUP_PEERS"); len(catchupPeers) > 0 {
		catchupWG.Add(1)
		go func(peers []string) {
			defer catchupWG.Done()
			cCtx, cCancel := context.WithTimeout(catchupCtx, 45*time.Second)
			defer cCancel()
			for _, cp := range peers {
				if _, cErr := node.CatchUpFromPeer(cCtx, cp, 10); cErr != nil {
					log.Printf("hub catchup from %s: %v", cp, cErr)
				}
			}
		}(catchupPeers)
	}
	return func() {
		cancelCatchup()
		catchupWG.Wait()
	}
}

func cmdHubRun(args []string) error {
	opts := parseHubRunOpts(args)
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	dir := opts.dataDir
	if dir == "" {
		dir = defaultDataDirForNetwork(opts.netName)
	}
	dbPath := filepath.Join(dir, "hub.sqlite")
	if opts.netName == "memory" && opts.dataDir == "" && os.Getenv("NEKTAR_DATA_DIR") == "" {
		dbPath = ":memory:"
	}
	if opts.netName != "memory" {
		releaseLock, lockErr := acquireInstanceLock(dir, opts.addr)
		if lockErr != nil {
			return lockErr
		}
		defer releaseLock()
	}

	rt, closeRT, err := openHubRunRuntime(ctx, opts)
	if err != nil {
		return err
	}
	defer closeRT()

	isLiveNet := opts.netName == "main" || opts.netName == "testnet"
	hCfg := hub.Config{
		Network:              opts.netName,
		DBPath:               dbPath,
		Lanes:                []string{opts.lanes},
		EnableFinger:         true,
		EnableBbox:           true,
		EnableBlogs:          true,
		EnableBorg:           true,
		EnableBsecret:        true,
		EnableBstore:         true,
		EnableBdns:           true,
		EnableBweb:           true,
		EnableFabric:         true,
		FabricUDPListen:      opts.fabricUDP,
		TransportMode:        opts.transportMode,
		DemandDrivenUpstream: isLiveNet && opts.feeSched.Role == hub.RoleLeaf,
		Getenv:               os.Getenv,
		Fees:                 opts.feeSched,
		UpstreamSpines:       opts.upstreamSpines,
	}
	if opts.transportMode == hub.TransportLanRelay && opts.fabricPublish != "" {
		hCfg.LanRelayConfig = &fabric.LanRelayConfig{
			DownUDPListen: opts.fabricUDP,
			PublishListen: opts.fabricPublish,
		}
	}
	if err := attachStandaloneHubTracker(&hCfg, rt, opts.netName); err != nil {
		return err
	}
	node, err := hub.NewNode(hCfg) //nolint:contextcheck // hub.NewNode has no context parameter
	if err != nil {
		return err
	}
	defer node.Close()

	wireStandaloneHubRuntime(ctx, node, rt, opts.withLiquidity, opts.seedBounties)

	stopCatchup := startHubCatchup(ctx, node)
	defer stopCatchup()

	drainCtx, cancelDrain := context.WithCancel(context.WithoutCancel(ctx))
	defer cancelDrain()
	httpSrv := &http.Server{
		Addr:              opts.addr,
		Handler:           node.Handler(),
		ReadHeaderTimeout: 15 * time.Second,
		IdleTimeout:       90 * time.Second,
		MaxHeaderBytes:    1 << 20,
		BaseContext: func(net.Listener) context.Context {
			return drainCtx
		},
	}
	shutdownDone := make(chan struct{})
	go func() {
		defer close(shutdownDone)
		<-ctx.Done()
		node.CloseSSE()
		shutCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 15*time.Second)
		defer cancel()
		_ = httpSrv.Shutdown(shutCtx)
		cancelDrain()
	}()
	log.Printf("nektar hub v%s listening on %s (network=%s role=%s fees=%s db=%s topics=%d lookups=%d liquidity=%v)",
		Version, opts.addr, opts.netName, opts.feeSched.Role, opts.feeSched.Preset, dbPath, len(node.Topics()), len(node.Lookups()), rt != nil && opts.withLiquidity)
	serveErr := httpSrv.ListenAndServe()
	if serveErr != nil && !errors.Is(serveErr, http.ErrServerClosed) {
		stop()
		<-shutdownDone
		return serveErr
	}
	<-shutdownDone
	return nil
}
