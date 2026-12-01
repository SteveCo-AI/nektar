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
	"syscall"
	"time"

	"github.com/kryptokrates/nektar/internal/chain"
	"github.com/kryptokrates/nektar/internal/core"
	"github.com/kryptokrates/nektar/internal/fabric"
	"github.com/kryptokrates/nektar/internal/hub"
)

const hubUsage = `nektar hub — 1-command LightBSV bare-origin Overlay Host (Linux / macOS / Container)

  nektar hub up [options]               start native bare-origin LightBSV Overlay Host
  nektar hub status [--dir <path>]      inspect overlay host process/service, /readyz, and /admin/stats
  nektar hub logs [--dir <path>]        show overlay host logs
  nektar hub down [--dir <path>]        stop overlay host cleanly (store & journals preserved)
  nektar hub template <kind> [options]  print a 1-click template (coolify|dokploy|cloud-init|railway|render|fly|umbrel|casaos)
  nektar hub run [flags]                run foreground bare-origin LightBSV Overlay Host directly in this process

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
	addr          string
	netName       string
	dataDir       string
	gaspPeers     []string
	lanes         []string
	halls         []string
	fabricUDP     string
	fabricPublish string
	transportMode hub.TransportMode
}

func parseHubRunOpts(args []string) hubRunOpts {
	fs := flag.NewFlagSet("hub run", flag.ExitOnError)
	addr := fs.String("listen", ":"+envOr("NEKTAR_HUB_PORT", "18421"), "Bare-origin overlay host HTTP listen address")
	netName := fs.String("network", envOr("NEKTAR_NETWORK", "testnet"), "Network name (memory|regtest|testnet|main)")
	dataDir := fs.String("data-dir", "", "Host data directory (overlay/index.sqlite, overlay/blobs, state/*)")
	gaspPeersFlag := fs.String("gasp-peers", os.Getenv("OVERLAY_GASP_PEERS"), "Comma-separated sibling bare origins for GASP + Replayer catch-up")
	lanesFlag := fs.String("lanes", os.Getenv("NEKTAR_LANES"), "Optional comma-separated market shard letters (a..p; default all a..p)")
	hallsFlag := fs.String("halls", os.Getenv("NEKTAR_HALLS"), "Optional comma-separated <name>_<10letters> market halls")
	fabricUDPFlag := fs.String("brc223-udp", os.Getenv("NEKTAR_HUB_BRC223_UDP"), "UDP listen address for BRC-223 topic interest datagrams")
	fabricPubFlag := fs.String("brc223-publish", os.Getenv("NEKTAR_HUB_BRC223_PUBLISH"), "TCP listen address for LAN relay BRC-223 record publish")
	transportFlag := fs.String("transport", os.Getenv("NEKTAR_HUB_TRANSPORT"), "External propagation mode (plane|lan-relay|unicast; default plane)")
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

	return hubRunOpts{
		addr:          *addr,
		netName:       *netName,
		dataDir:       *dataDir,
		gaspPeers:     splitCSV(*gaspPeersFlag),
		lanes:         splitCSV(*lanesFlag),
		halls:         splitCSV(*hallsFlag),
		fabricUDP:     strings.TrimSpace(*fabricUDPFlag),
		fabricPublish: strings.TrimSpace(*fabricPubFlag),
		transportMode: tMode,
	}
}

func attachStandaloneHubTracker(hCfg *hub.Config, netName string) error {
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

func cmdHubRun(args []string) error {
	opts := parseHubRunOpts(args)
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

	hCfg := hub.Config{
		Network:         opts.netName,
		DataDir:         dir,
		Lanes:           opts.lanes,
		Halls:           opts.halls,
		EnableFinger:    true,
		EnableBbox:      true,
		EnableBlogs:     true,
		EnableBorg:      true,
		EnableBsecret:   true,
		EnableBstore:    true,
		EnableBdns:      true,
		EnableBweb:      true,
		EnableFabric:    opts.fabricUDP != "",
		FabricUDPListen: opts.fabricUDP,
		TransportMode:   opts.transportMode,
		GASPPeers:       opts.gaspPeers,
		Getenv:          os.Getenv,
	}
	if opts.transportMode == hub.TransportLanRelay && opts.fabricPublish != "" {
		hCfg.LanRelayConfig = &fabric.LanRelayConfig{
			DownUDPListen: opts.fabricUDP,
			PublishListen: opts.fabricPublish,
		}
	}
	if err := attachStandaloneHubTracker(&hCfg, opts.netName); err != nil {
		return err
	}
	node, err := hub.NewNode(hCfg)
	if err != nil {
		return err
	}
	defer node.Close()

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
		shutCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 15*time.Second)
		defer cancel()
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
