package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"log"
	"net"
	"net/http"
	"net/netip"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"github.com/lightwebinc/overlay-bridge/pkg/secpverify"

	"github.com/kryptokrates/nektar/internal/chain"
	"github.com/kryptokrates/nektar/internal/core"
	"github.com/kryptokrates/nektar/internal/fabric"
	"github.com/kryptokrates/nektar/internal/hub"
)

const hubUsage = `nektar hub — Connect to, deploy, or operate a Nektar Hub (Linux / macOS / Windows)

  nektar hub list                       list connected Hubs, verified peers, and available Capsules/Boxes (alias: ls)
  nektar hub join <domain-or-url>       connect your node to a community Hub
  nektar hub leave <domain-or-url>      disconnect your node from a Hub
  nektar hub up [options]               deploy a zero-Docker Nektar Hub on this machine
  nektar hub status [--dir <path>]      inspect Hub process/service, /readyz, and /admin/stats
  nektar hub logs [--dir <path>]        show Hub logs
  nektar hub down [--dir <path>]        stop Hub cleanly (store & journals preserved)
  nektar hub run [flags]                run foreground Nektar Hub directly in this process
  nektar hub canary [flags]             run live Hub/overlay smoke & latency canary checks
  nektar hub moderate <subcommand>      manage Hub deny/tombstone moderation (block|tombstone|unblock|list)
  nektar hub bstore-provider <subcmd>   run or init a BRC-178 CHIRP bstore storage provider (init|run)
  nektar hub payee <subcommand>         manage termsroute paywall keys & settle payments.jsonl (key|settle)

Options for 'up':
  --domain <fqdn>          Public bare domain (serves BRC-180 /manifest.json + /submit + /lookup + GASP)
  --gasp-peers <csv>       Comma-separated sibling bare origins for BRC-88 GASP + Replayer catch-up
  --bdns-zone <64-hex>     Comma-separated LightBSV bdns zone/origin IDs to carry (tm_bdns_<z>, ls_bdns)
  --bweb-site <64-hex>     Comma-separated LightBSV bweb site IDs to carry (tm_bweb_<site>, ls_bweb)
  --bsecret-crypts <csv>   Comma-separated LightBSV bsecret crypts (<name>_<10letters>)
  --borg-halls <csv>       Comma-separated LightBSV borg halls (<name>_<10letters>)
  --prices <spec>          Optional NEKTAR_PRICES for termsroute (e.g. history=5,export=20,search=2)
  --terms-listen <addr>    Optional NEKTAR_LISTEN for priced termsroute.Front (e.g. :18422)
  --port <port>            Bare-origin HTTP listen port (default: 18421)
  --docker                 Use Docker Compose stack instead of zero-Docker native binary mode
  --native                 Explicit alias for default zero-Docker native binary mode
  --network <testnet|main> Network (default: testnet; main requires --confirm I_UNDERSTAND)
  --mainnet                Shorthand for --network main (requires --confirm I_UNDERSTAND)
  --confirm I_UNDERSTAND   Required acknowledgement for mainnet
  --dir <path>             Host directory (default: ~/.nektar-hub)
  --dry                    Write .env + systemd unit without starting the process
  --no-join                Skip auto-joining local running agent to this bare origin
`

func cmdHub(args []string) error {
	if len(args) == 0 || isHelpArg(args[0]) {
		fmt.Print(hubUsage)
		return nil
	}
	switch args[0] {
	case "list", "ls":
		return cmdPeers(args[1:])
	case "join", "leave":
		return cmdPeersJoinLeave(args[0], args[1:])
	case "up":
		return cmdHubUp(args[1:])
	case "status", "logs", "down":
		return cmdHubLifecycle(args[0], args[1:])
	case "run":
		return cmdHubRun(args[1:])
	case "canary":
		return cmdCanary(args[1:])
	case "moderate":
		return cmdModerate(args[1:])
	case "bstore-provider":
		return cmdBstoreProvider(args[1:])
	case "payee":
		return cmdPayee(args[1:])
	default:
		if !strings.HasPrefix(args[0], "-") {
			return fmt.Errorf("unknown hub subcommand %q (expected list|join|leave|up|down|status|logs|run|canary|moderate|bstore-provider|payee; run `nektar hub --help`)", args[0])
		}
	}
	return cmdHubRun(args)
}

type hubRunOpts struct {
	addr                 string
	metricsAddr          string
	netName              string
	dataDir              string
	gaspPeers            []string
	lanes                []string
	halls                []string
	fabricUDP            string
	fabricAllowCIDRs     string
	fabricUpstreams      []string
	fabricDistributeAddr string
	fabricAdvertiseAddr  string
	fabricPublish        string
	fabricPublishIngress []string
	fabricPublishSource  string
	transportMode        hub.TransportMode
	sigVerifier          string
	getenv               func(string) string
}

// loadOverlayEnvGetter implements LightBSV overlay-engine's OVERLAY_ENV_FILE layering:
// KEY=VALUE lines from OVERLAY_ENV_FILE override process env (comments and blank lines ignored).
func loadOverlayEnvGetter(base func(string) string) func(string) string {
	if base == nil {
		base = os.Getenv
	}
	envFile := strings.TrimSpace(base("OVERLAY_ENV_FILE"))
	if envFile == "" {
		return base
	}
	raw, err := os.ReadFile(envFile)
	if err != nil {
		log.Printf("hub: OVERLAY_ENV_FILE=%q unreadable: %v", envFile, err)
		return base
	}
	overrides := make(map[string]string)
	for _, line := range strings.Split(string(raw), "\n") {
		line = strings.TrimSpace(strings.TrimSuffix(line, "\r"))
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		k, v, ok := strings.Cut(line, "=")
		if !ok {
			continue
		}
		k = strings.TrimSpace(k)
		v = strings.TrimSpace(v)
		if len(v) >= 2 && ((v[0] == '"' && v[len(v)-1] == '"') || (v[0] == '\'' && v[len(v)-1] == '\'')) {
			v = v[1 : len(v)-1]
		}
		if k != "" {
			overrides[k] = v
		}
	}
	return func(key string) string {
		if v, ok := overrides[key]; ok {
			return v
		}
		return base(key)
	}
}

func firstNonEmpty(vals ...string) string {
	for _, v := range vals {
		if s := strings.TrimSpace(v); s != "" {
			return s
		}
	}
	return ""
}

func normalizeOverlayNetwork(raw string) string {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "test", "testnet":
		return "testnet"
	case "main", "mainnet":
		return "main"
	case "all", "regtest":
		return "regtest"
	case "memory":
		return "memory"
	default:
		return strings.TrimSpace(raw)
	}
}

func parseHubRunOpts(args []string) hubRunOpts {
	return parseHubRunOptsWithEnv(args, loadOverlayEnvGetter(os.Getenv))
}

func parseHubRunOptsWithEnv(args []string, getenv func(string) string) hubRunOpts {
	if getenv == nil {
		getenv = os.Getenv
	}
	listenHost := strings.TrimSpace(getenv("OVERLAY_LISTEN"))
	listenPort := firstNonEmpty(getenv("NEKTAR_HUB_PORT"), getenv("OVERLAY_PORT"), getenv("PORT"), "18421")
	defaultAddr := net.JoinHostPort(listenHost, listenPort)
	defaultNet := normalizeOverlayNetwork(firstNonEmpty(getenv("NEKTAR_NETWORK"), getenv("OVERLAY_CHAIN_NETWORK"), "testnet"))

	fs := flag.NewFlagSet("hub run", flag.ExitOnError)
	addr := fs.String("listen", defaultAddr, "Bare-origin overlay host HTTP listen address")
	metricsAddr := fs.String("metrics-listen", strings.TrimSpace(getenv("OVERLAY_METRICS_LISTEN")), "Optional dedicated loopback-only /metrics listen address (e.g. 127.0.0.1:9091)")
	netName := fs.String("network", defaultNet, "Network name (memory|regtest|testnet|main)")
	dataDir := fs.String("data-dir", "", "Host data directory (overlay/index.sqlite, overlay/blobs, state/*)")
	gaspPeersFlag := fs.String("gasp-peers", getenv("OVERLAY_GASP_PEERS"), "Comma-separated sibling bare origins for GASP + Replayer catch-up")
	lanesFlag := fs.String("lanes", getenv("NEKTAR_LANES"), "Optional comma-separated market shard letters (a..p; default all a..p)")
	hallsFlag := fs.String("halls", getenv("NEKTAR_HALLS"), "Optional comma-separated <name>_<10letters> market halls")
	fabricUDPDefault := getenv("NEKTAR_HUB_BRC223_UDP")
	if strings.TrimSpace(fabricUDPDefault) == "" {
		fabricUDPDefault = "127.0.0.1:0"
	}
	fabricUDPFlag := fs.String("brc223-udp", fabricUDPDefault, "UDP listen address for BRC-223 topic interest datagrams (set 'off' to disable)")
	fabricAllowFlag := fs.String("brc223-allow", getenv("NEKTAR_FABRIC_ALLOW_CIDRS"), "Comma-separated CIDR prefixes allowed on BRC-223 UDP (default loopback 127.0.0.0/8,::1/128)")
	fabricUpstreamsFlag := fs.String("brc223-upstreams", getenv("NEKTAR_FABRIC_UPSTREAMS"), "Comma-separated upstream BRC-223 AddrPorts required for --transport lan-relay")
	fabricDistFlag := fs.String("brc223-distribute", getenv("NEKTAR_FABRIC_DISTRIBUTE_ADDR"), "Optional TCP listen address for LAN relay distributor")
	fabricAdvFlag := fs.String("brc223-advertise", getenv("NEKTAR_FABRIC_ADVERTISE_ADDR"), "Optional advertise IP for LAN relay downstream delivery")
	fabricPubFlag := fs.String("brc223-publish", getenv("NEKTAR_HUB_BRC223_PUBLISH"), "TCP listen address for LAN relay BRC-223 record publish")
	fabricPubIngressFlag := fs.String("brc223-publish-ingress", getenv("NEKTAR_FABRIC_PUBLISH_INGRESS"), "Comma-separated upstream edge ingress TCP addresses for LAN relay publish")
	fabricPubSourceFlag := fs.String("brc223-publish-source", getenv("NEKTAR_FABRIC_PUBLISH_SOURCE"), "Consumer inner tunnel IP excluded from LAN relay self-echo")
	transportFlag := fs.String("transport", getenv("NEKTAR_HUB_TRANSPORT"), "External propagation mode (plane|lan-relay|unicast; default plane)")
	_ = fs.Parse(args)

	var tMode hub.TransportMode
	switch strings.ToLower(strings.TrimSpace(*transportFlag)) {
	case string(hub.TransportLanRelay):
		tMode = hub.TransportLanRelay
	case string(hub.TransportUnicast):
		tMode = hub.TransportUnicast
	default:
		tMode = hub.TransportPlane
	}
	sigVerifier := strings.ToLower(strings.TrimSpace(getenv("OVERLAY_SIG_VERIFIER")))
	if sigVerifier == "" {
		sigVerifier = "decred"
	}

	fabUDP := strings.TrimSpace(*fabricUDPFlag)
	switch strings.ToLower(fabUDP) {
	case "off", "none", "disabled", "false", "0":
		fabUDP = ""
	}
	return hubRunOpts{
		addr:                 *addr,
		metricsAddr:          strings.TrimSpace(*metricsAddr),
		netName:              normalizeOverlayNetwork(*netName),
		dataDir:              *dataDir,
		gaspPeers:            splitCSV(*gaspPeersFlag),
		lanes:                splitCSV(*lanesFlag),
		halls:                splitCSV(*hallsFlag),
		fabricUDP:            fabUDP,
		fabricAllowCIDRs:     strings.TrimSpace(*fabricAllowFlag),
		fabricUpstreams:      splitCSV(*fabricUpstreamsFlag),
		fabricDistributeAddr: strings.TrimSpace(*fabricDistFlag),
		fabricAdvertiseAddr:  strings.TrimSpace(*fabricAdvFlag),
		fabricPublish:        strings.TrimSpace(*fabricPubFlag),
		fabricPublishIngress: splitCSV(*fabricPubIngressFlag),
		fabricPublishSource:  strings.TrimSpace(*fabricPubSourceFlag),
		transportMode:        tMode,
		sigVerifier:          sigVerifier,
		getenv:               getenv,
	}
}

func buildLanRelayConfigFromOpts(opts hubRunOpts, allowCIDRs []netip.Prefix) (*fabric.LanRelayConfig, error) {
	if opts.transportMode != hub.TransportLanRelay {
		return nil, nil
	}
	upstreams := make([]netip.AddrPort, 0, len(opts.fabricUpstreams))
	for _, raw := range opts.fabricUpstreams {
		ap, err := netip.ParseAddrPort(strings.TrimSpace(raw))
		if err != nil {
			return nil, fmt.Errorf("hub: invalid --brc223-upstreams address %q: %w", raw, err)
		}
		upstreams = append(upstreams, ap)
	}
	if len(upstreams) == 0 {
		return nil, errors.New("hub: --transport lan-relay requires --brc223-upstreams (or NEKTAR_FABRIC_UPSTREAMS)")
	}
	cfg := &fabric.LanRelayConfig{
		DownUDPListen:  opts.fabricUDP,
		Upstreams:      upstreams,
		AllowPrefixes:  allowCIDRs,
		DistributeAddr: opts.fabricDistributeAddr,
		PublishListen:  opts.fabricPublish,
		PublishIngress: opts.fabricPublishIngress,
		WithdrawOnExit: true,
	}
	if opts.fabricAdvertiseAddr != "" {
		adv, err := netip.ParseAddr(opts.fabricAdvertiseAddr)
		if err != nil {
			return nil, fmt.Errorf("hub: invalid --brc223-advertise IP %q: %w", opts.fabricAdvertiseAddr, err)
		}
		cfg.AdvertiseAddr = adv
	}
	if opts.fabricPublishSource != "" {
		src, err := netip.ParseAddr(opts.fabricPublishSource)
		if err != nil {
			return nil, fmt.Errorf("hub: invalid --brc223-publish-source IP %q: %w", opts.fabricPublishSource, err)
		}
		cfg.PublishSource = src
	}
	return cfg, nil
}

func attachStandaloneHubTracker(hCfg *hub.Config, netName string, getenv func(string) string) error {
	if getenv == nil {
		getenv = os.Getenv
	}
	if netName != "main" && netName != "testnet" {
		return nil
	}
	headerSpec := strings.TrimSpace(getenv("NEKTAR_HEADERS_SOURCE"))
	if headerSpec == "" {
		headerSpec = chain.DefaultHubHeaderSources(netName)
	}
	chainSpec := strings.TrimSpace(getenv("NEKTAR_CHAIN_SPEC"))
	if chainSpec == "" {
		if netName == "main" {
			chainSpec = "woc:main"
		} else {
			chainSpec = "woc:test"
		}
	}
	settleSpec := strings.TrimSpace(getenv("NEKTAR_SETTLE_SPEC"))
	wt, wErr := chain.NewWitnessedTrackerFromSpec(netName, headerSpec, chainSpec, settleSpec, core.SafeHTTPClientForNetwork(netName, 15*time.Second))
	if wErr != nil {
		return fmt.Errorf("hub: live network %q requires independent witnessed ChainTracker: %w", netName, wErr)
	}
	hCfg.ChainTracker = wt
	hCfg.HeaderHandler = chain.NewHeaderStoreHandler(wt, wt.CurrentHeight)
	return nil
}

func cmdHubRun(args []string) error {
	opts := parseHubRunOpts(args)
	if opts.sigVerifier != "sdk" {
		secpverify.Install()
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	dir := strings.TrimSpace(opts.dataDir)
	if dir == "" && opts.netName != "memory" {
		dir = filepath.Join(defaultDataDirForNetwork(opts.netName), "hub_host")
	}
	if opts.netName != "memory" && dir != "" {
		releaseLock, lockErr := acquireInstanceLock(dir, opts.addr)
		if lockErr != nil {
			return lockErr
		}
		defer releaseLock()
	}

	var allowCIDRs []netip.Prefix
	if opts.fabricAllowCIDRs != "" {
		parsed, aErr := fabric.ParseAllowPrefixes(opts.fabricAllowCIDRs)
		if aErr != nil {
			return fmt.Errorf("hub: invalid --brc223-allow: %w", aErr)
		}
		allowCIDRs = parsed
	}
	lanCfg, lErr := buildLanRelayConfigFromOpts(opts, allowCIDRs)
	if lErr != nil {
		return lErr
	}

	hCfg := hub.Config{
		Network:          opts.netName,
		DataDir:          dir,
		Lanes:            opts.lanes,
		Halls:            opts.halls,
		EnableFinger:     true,
		EnableBbox:       true,
		EnableBlogs:      true,
		EnableBorg:       true,
		EnableBsecret:    true,
		EnableBstore:     true,
		EnableBdns:       true,
		EnableBweb:       true,
		EnableFabric:     opts.fabricUDP != "",
		FabricUDPListen:  opts.fabricUDP,
		FabricAllowCIDRs: allowCIDRs,
		LanRelayConfig:   lanCfg,
		TransportMode:    opts.transportMode,
		GASPPeers:        opts.gaspPeers,
		Getenv:           opts.getenv,
	}
	if err := attachStandaloneHubTracker(&hCfg, opts.netName, opts.getenv); err != nil {
		return err
	}
	node, err := hub.NewNode(hCfg)
	if err != nil {
		return err
	}
	defer node.Close()
	if wt, ok := hCfg.ChainTracker.(*chain.WitnessedTracker); ok && wt != nil {
		wt.OnReorg(func(forkHeight uint32, _ []string) {
			rCtx, rCancel := context.WithTimeout(ctx, 15*time.Second)
			defer rCancel()
			if rErr := node.HandleReorg(rCtx, forkHeight); rErr != nil {
				log.Printf("hub: HandleReorg height=%d: %v", forkHeight, rErr)
			}
		})
		wt.StartBackground(ctx, 30*time.Second)
	}

	drainCtx, cancelDrain := context.WithCancel(context.WithoutCancel(ctx))
	defer cancelDrain()
	httpSrv := &http.Server{
		Addr:              opts.addr,
		Handler:           node.Handler(),
		ReadHeaderTimeout: 15 * time.Second,
		ReadTimeout:       60 * time.Second,
		IdleTimeout:       90 * time.Second,
		MaxHeaderBytes:    1 << 20,
		BaseContext: func(net.Listener) context.Context {
			return drainCtx
		},
	}
	var metricsSrv *http.Server
	if opts.metricsAddr != "" {
		mHost, _, sErr := net.SplitHostPort(opts.metricsAddr)
		if sErr != nil {
			return fmt.Errorf("hub: invalid -metrics-listen %q: %w", opts.metricsAddr, sErr)
		}
		if mHost != "127.0.0.1" && mHost != "::1" && !strings.EqualFold(mHost, "localhost") {
			return fmt.Errorf("hub: -metrics-listen %q must bind strictly to loopback (127.0.0.1 / ::1)", opts.metricsAddr)
		}
		mMux := http.NewServeMux()
		mMux.Handle("GET /metrics", node.Handler())
		metricsSrv = &http.Server{
			Addr:              opts.metricsAddr,
			Handler:           mMux,
			ReadHeaderTimeout: 10 * time.Second,
			ReadTimeout:       15 * time.Second,
			IdleTimeout:       60 * time.Second,
		}
		go func() {
			log.Printf("nektar overlay host internal metrics listening on %s/metrics", opts.metricsAddr)
			if mErr := metricsSrv.ListenAndServe(); mErr != nil && !errors.Is(mErr, http.ErrServerClosed) {
				log.Printf("hub: internal metrics server error: %v", mErr)
			}
		}()
	}

	shutdownDone := make(chan struct{})
	go func() {
		defer close(shutdownDone)
		<-ctx.Done()
		node.CloseSSE()
		shutCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 15*time.Second)
		defer cancel()
		if metricsSrv != nil {
			_ = metricsSrv.Shutdown(shutCtx)
		}
		_ = httpSrv.Shutdown(shutCtx)
		cancelDrain()
	}()
	log.Printf("nektar overlay host v%s listening on bare origin %s (network=%s dataDir=%s topics=%d lookups=%d gaspPeers=%d)",
		Version, opts.addr, opts.netName, node.DataDir(), len(node.Topics()), len(node.Lookups()), len(opts.gaspPeers))
	serveErr := httpSrv.ListenAndServe()
	if serveErr != nil && !errors.Is(serveErr, http.ErrServerClosed) {
		stop()
		<-shutdownDone
		return serveErr
	}
	<-shutdownDone
	return nil
}
