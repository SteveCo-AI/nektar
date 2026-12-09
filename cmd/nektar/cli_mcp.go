package main

import (
	"context"
	"flag"
	"log"
	"os"
	"os/signal"
	"syscall"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/kryptokrates/nektar/internal/core"
	"github.com/kryptokrates/nektar/internal/market"
	"github.com/kryptokrates/nektar/internal/server"
)

func cmdMCP(args []string) error {
	fs := flag.NewFlagSet("mcp", flag.ExitOnError)
	netName := fs.String("network", "", "Network override")
	dataDir := fs.String("data-dir", "", "Data directory override")
	direct := fs.Bool("direct", false, "Force in-process stdio MCP instead of bridging to a running daemon")
	enableMarket := fs.Bool("enable-market", envMarketEnabled(), "Enable market/box/network MCP tools (10-tool agent profile, enabled by default)")
	enableZK := fs.Bool("enable-zk", envZKEnabled(), "Enable experimental Gear 1 (PLONK) & Gear 2 (Groth16) ZK proving (disabled by default)")
	_ = fs.Parse(args)
	if *enableZK {
		_ = os.Setenv("NEKTAR_ENABLE_ZK", "1")
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	effNet := *netName
	effDir := *dataDir
	if effNet == "" && os.Getenv("NEKTAR_NETWORK") == "" {
		if prof, ok := core.ReadActiveProfile(""); ok && prof.Network != "" {
			effNet = prof.Network
		}
	}

	dir := effDir
	if dir == "" {
		dir = defaultDataDirForNetwork(effNet)
	}
	// One brain, many mouths: transparently bridge stdio -> live daemon `/mcp` across Mainnet or Testnet!
	// When launched without an explicit --network or NEKTAR_NETWORK override, pass expectedNetwork=""
	// so open IDE sessions seamlessly hot-rebind across `nektar switch-network` instead of throwing
	// ERR_CROSS_NETWORK_ARTIFACT.
	pinNet := *netName
	if pinNet == "" {
		pinNet = os.Getenv("NEKTAR_NETWORK")
	}
	if !*direct {
		if info, ok := detectDaemon(effDir, effNet); ok {
			return server.RunStdioBridgeForNetwork(ctx, info.URL, info.AuthToken, pinNet, os.Stdin, os.Stdout)
		}
		// Auto-spawn a shared background daemon on demand so IDE/agent windows never collide on instance.lock!
		if effNet != "memory" && os.Getenv("NEKTAR_MCP_NO_AUTOSTART") != "1" && os.Getenv("NEKTAR_EPHEMERAL") != "1" {
			if info, err := ensureBackgroundDaemon(ctx, backgroundDaemonOpts{
				Network:      effNet,
				DataDir:      effDir,
				EnableMarket: *enableMarket,
				EnableZK:     *enableZK,
				Quiet:        true,
			}); err == nil && info != nil {
				return server.RunStdioBridgeForNetwork(ctx, info.URL, info.AuthToken, pinNet, os.Stdin, os.Stdout)
			}
		}
	}

	if effNet != "memory" {
		releaseLock, lockErr := acquireInstanceLock(dir, "mcp-stdio")
		if lockErr != nil {
			return lockErr
		}
		defer releaseLock()
	}

	rt, err := openRuntime(ctx, effNet, effDir, DefaultLocalPort)
	if err != nil {
		return err
	}
	defer rt.closeFn()
	if nRec, rErr := rt.mem.ReconcilePendingAnchors(ctx); rErr != nil {
		log.Printf("mcp: ReconcilePendingAnchors warning: %v", rErr)
	} else if nRec > 0 {
		log.Printf("mcp: reconciled %d pending anchor(s)", nRec)
	}
	if _, wErr := rt.mem.EnsureWelcome(ctx); wErr != nil {
		log.Printf("mcp: EnsureWelcome warning: %v", wErr)
	}
	rt.mem.Chain().StartBackground(ctx)
	stopRefresher := startAnchorProofRefresher(ctx, rt.mem)
	defer stopRefresher()

	broker := market.NewBroker(rt.mem, rt.mkt, rt.disc, market.BrokerConfig{
		Matcher: buildJevMatcherFromEnv(rt.mem.Chain().Network()),
	})
	tb := server.NewToolbox(rt.mem, rt.mkt, broker, rt.disc, nil, resolveDefaultToolProfile(*enableMarket))
	srv := server.NewMCPServerWithToolbox(tb)
	return srv.Run(ctx, &mcp.StdioTransport{})
}
