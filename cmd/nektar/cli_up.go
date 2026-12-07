package main

import (
	"bufio"
	"context"
	"errors"
	"flag"
	"fmt"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"github.com/kryptokrates/nektar/internal/core"
	"github.com/kryptokrates/nektar/internal/dock"
	"github.com/kryptokrates/nektar/internal/server"
	nwallet "github.com/kryptokrates/nektar/internal/wallet"
)

type backgroundDaemonOpts struct {
	Network       string
	Confirm       string
	WalletMode    string
	WalletWireURL string
	Listen        string
	DataDir       string
	WithHub       bool
	EnableMarket  bool
	Quiet         bool
}

func buildServeArgs(opts backgroundDaemonOpts) []string {
	args := []string{"serve"}
	if strings.TrimSpace(opts.Network) != "" {
		args = append(args, "--network", strings.TrimSpace(opts.Network))
	}
	if strings.TrimSpace(opts.Confirm) != "" {
		args = append(args, "--confirm", strings.TrimSpace(opts.Confirm))
	}
	if strings.TrimSpace(opts.WalletMode) != "" {
		args = append(args, "--wallet", strings.TrimSpace(opts.WalletMode))
	}
	if strings.TrimSpace(opts.WalletWireURL) != "" {
		args = append(args, "--wallet-wire-url", strings.TrimSpace(opts.WalletWireURL))
	}
	if strings.TrimSpace(opts.Listen) != "" {
		args = append(args, "--listen", strings.TrimSpace(opts.Listen))
	}
	if strings.TrimSpace(opts.DataDir) != "" {
		args = append(args, "--data-dir", strings.TrimSpace(opts.DataDir))
	}
	if opts.WithHub {
		args = append(args, "--hub")
	}
	if opts.EnableMarket {
		args = append(args, "--enable-market")
	}
	return args
}

// ensureBackgroundDaemon returns an already-running daemon or spawns a detached `nektar serve`
// child process and waits until /v1/health responds (survives terminal close!).
func ensureBackgroundDaemon(ctx context.Context, opts backgroundDaemonOpts) (*server.DaemonInfo, error) {
	effectiveNet := core.ResolveEffectiveNetwork(opts.Network, "")
	dir := strings.TrimSpace(opts.DataDir)
	if dir == "" {
		dir = defaultDataDirForNetwork(effectiveNet)
	}
	if info, ok := server.DetectLiveDaemon(dir); ok { //nolint:contextcheck // DetectLiveDaemon has no ctx
		reqWallet := strings.ToLower(strings.TrimSpace(opts.WalletMode))
		if reqWallet == "client" || reqWallet == "embedded" {
			_, liveMode, _ := fetchLiveWalletSummary(info)
			if liveMode != "" && !strings.EqualFold(liveMode, reqWallet) {
				if !opts.Quiet {
					fmt.Fprintf(os.Stderr, "• Switching running daemon wallet custody %s -> %s (pid %d)…\n", liveMode, reqWallet, info.PID)
				}
				restartLiveDaemonGracefully(info)
				info = nil
			}
		}
		if info != nil {
			return info, nil
		}
	}
	if effectiveNet == "main" {
		confirm := strings.TrimSpace(opts.Confirm)
		if confirm == "" {
			confirm = strings.TrimSpace(os.Getenv("NEKTAR_MAINNET_CONFIRM"))
		}
		if confirm == "" {
			if prof, ok := core.ReadActiveProfile(""); ok && prof.Network == "main" && prof.MainnetConfirm {
				confirm = "I_UNDERSTAND"
			}
		}
		if confirm != "I_UNDERSTAND" {
			return nil, errors.New("mainnet requires --confirm I_UNDERSTAND (e.g. `nektar up --network main --confirm I_UNDERSTAND`)")
		}
		opts.Confirm = confirm
	}
	opts.Network = effectiveNet
	if err := os.MkdirAll(dir, 0o750); err != nil {
		return nil, fmt.Errorf("create data dir %s: %w", dir, err)
	}
	exePath, err := os.Executable()
	if err != nil || exePath == "" {
		return nil, fmt.Errorf("resolve executable: %w", err)
	}
	logPath := filepath.Join(dir, "daemon.log")
	logFile, err := os.OpenFile(logPath, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		return nil, fmt.Errorf("open daemon log %s: %w", logPath, err)
	}
	_ = core.HardenSecretFileACL(logPath)

	serveArgs := buildServeArgs(opts)
	cmd := exec.CommandContext(context.WithoutCancel(ctx), exePath, serveArgs...)
	cmd.Env = os.Environ()
	cmd.Stdout = logFile
	cmd.Stderr = logFile
	cmd.Stdin = nil
	detachCmd(cmd)
	if err := cmd.Start(); err != nil {
		_ = logFile.Close()
		return nil, fmt.Errorf("start background daemon: %w", err)
	}
	_ = logFile.Close()

	exited := make(chan error, 1)
	go func() {
		exited <- cmd.Wait()
	}()

	const readyTimeout = 40 * time.Second
	deadline := time.Now().Add(readyTimeout)
	progressShown := false
	startWait := time.Now()
	for time.Now().Before(deadline) {
		if info, ok := server.DetectLiveDaemon(dir); ok { //nolint:contextcheck // DetectLiveDaemon has no ctx //nolint:contextcheck // DetectLiveDaemon has no ctx
			return info, nil
		}
		if !opts.Quiet && !progressShown && time.Since(startWait) >= 1500*time.Millisecond {
			fmt.Fprintf(os.Stderr, "• Starting nektar daemon (waiting up to %s for /v1/health)…\n", readyTimeout)
			progressShown = true
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case wErr := <-exited:
			tail := readTailText(logPath, 600)
			if tail != "" {
				return nil, fmt.Errorf("daemon exited early (%w):\n%s", wErr, tail)
			}
			return nil, fmt.Errorf("daemon exited early: %w (see %s)", wErr, logPath)
		case <-time.After(80 * time.Millisecond):
		}
	}
	tail := readTailText(logPath, 600)
	if tail != "" {
		return nil, fmt.Errorf("daemon did not become ready within %s (see %s):\n%s", readyTimeout, logPath, tail)
	}
	return nil, fmt.Errorf("daemon did not become ready within %s (see %s)", readyTimeout, logPath)
}

func readTailText(path string, maxBytes int) string {
	b, err := os.ReadFile(path)
	if err != nil || len(b) == 0 {
		return ""
	}
	if len(b) > maxBytes {
		b = b[len(b)-maxBytes:]
	}
	s := strings.TrimSpace(string(b))
	if idx := strings.Index(s, "/pair?code="); idx >= 0 {
		end := idx + len("/pair?code=")
		for end < len(s) && s[end] != ' ' && s[end] != '\n' && s[end] != '\r' && s[end] != '\t' {
			end++
		}
		s = s[:idx] + "/pair?code=[REDACTED]" + s[end:]
	}
	return s
}

type upFlags struct {
	opts       backgroundDaemonOpts
	handle     string
	dockTarget string
	noDock     bool
	noOpen     bool
	openOnly   bool
	offline    bool
	foreground bool
	installSvc bool
	asJSON     bool
}

func stripBoolFlag(args []string, names ...string) ([]string, bool) {
	out := make([]string, 0, len(args))
	found := false
	for _, a := range args {
		matched := false
		for _, n := range names {
			if a == "-"+n || a == "--"+n {
				matched = true
				found = true
				break
			}
		}
		if !matched {
			out = append(out, a)
		}
	}
	return out, found
}

func parseUpFlags(args []string) (upFlags, error) {
	fs := flag.NewFlagSet("up", flag.ContinueOnError)
	netName := fs.String("network", "", "Network: testnet (default) | main | memory")
	mainnetShort := fs.Bool("mainnet", false, "Shorthand for --network main (requires --confirm I_UNDERSTAND)")
	confirmFlag := fs.String("confirm", os.Getenv("NEKTAR_MAINNET_CONFIRM"), "Required I_UNDERSTAND when using --network main / --mainnet")
	walletMode := fs.String("wallet", os.Getenv("NEKTAR_WALLET"), "Wallet custody mode: embedded (default) | auto | client")
	walletWireURL := fs.String("wallet-wire-url", os.Getenv("NEKTAR_WALLET_WIRE_URL"), "BSV Desktop / BRC-100 wire URL (default http://127.0.0.1:3321)")
	listenAddr := fs.String("listen", "", "HTTP listen address override (default 127.0.0.1:18420)")
	dataDir := fs.String("data-dir", "", "Data directory override")
	withHub := fs.Bool("hub", false, "Also start bare-origin LightBSV Overlay Hub on :18421")
	enableMarket := fs.Bool("enable-market", envMarketEnabled(), "Enable experimental Capsule market, WASM Boxes, Hub discovery, and 10-tool MCP profile")
	handleFlag := fs.String("handle", "", "Optional LightBSV handle to claim (e.g. alice -> alice@nektar.run)")
	dockTarget := fs.String("dock", "auto", "Clients to dock (auto or comma-separated IDs: claude,codex,hermes,openclaw,antigravity,openai,cursor,vscode)")
	noDock := fs.Bool("no-dock", false, "Skip auto-docking AI clients")
	noOpen := fs.Bool("no-open", false, "Do not auto-open the Dashboard in your browser")
	openOnly := fs.Bool("open", false, "Open the Dashboard for an already-running daemon (starts one if stopped)")
	offline := fs.Bool("offline", false, "Initialize offline workspace + AI dock + local receipt check without starting a daemon")
	foreground := fs.Bool("foreground", false, "Run the Nektar daemon in the foreground instead of detaching")
	installSvc := fs.Bool("install-service", false, "Install supervised OS service (launchd / systemd --user / Windows Service)")
	asJSON := fs.Bool("json", false, "Machine-readable JSON output")
	if err := fs.Parse(args); err != nil {
		return upFlags{}, err
	}
	if *mainnetShort && strings.TrimSpace(*netName) == "" {
		*netName = "main"
	}
	return upFlags{
		opts: backgroundDaemonOpts{
			Network:       *netName,
			Confirm:       *confirmFlag,
			WalletMode:    *walletMode,
			WalletWireURL: *walletWireURL,
			Listen:        *listenAddr,
			DataDir:       *dataDir,
			WithHub:       *withHub,
			EnableMarket:  *enableMarket || *withHub,
			Quiet:         *asJSON,
		},
		handle:     strings.TrimSpace(*handleFlag),
		dockTarget: *dockTarget,
		noDock:     *noDock,
		noOpen:     *noOpen,
		openOnly:   *openOnly,
		offline:    *offline,
		foreground: *foreground,
		installSvc: *installSvc,
		asJSON:     *asJSON,
	}, nil
}

func validateUpTargetDir(opts backgroundDaemonOpts) (string, error) {
	effectiveNet := core.ResolveEffectiveNetwork(opts.Network, "")
	targetDir := strings.TrimSpace(opts.DataDir)
	if targetDir == "" {
		targetDir = defaultDataDirForNetwork(effectiveNet)
	}
	if effectiveNet == "main" {
		confirm := strings.TrimSpace(opts.Confirm)
		if confirm == "" {
			confirm = strings.TrimSpace(os.Getenv("NEKTAR_MAINNET_CONFIRM"))
		}
		if confirm == "" {
			if prof, ok := core.ReadActiveProfile(""); ok && prof.Network == "main" && prof.MainnetConfirm {
				confirm = "I_UNDERSTAND"
			}
		}
		if confirm != "I_UNDERSTAND" {
			return "", errors.New("mainnet requires --confirm I_UNDERSTAND (e.g. `nektar up --network main --confirm I_UNDERSTAND`)")
		}
	}
	return targetDir, nil
}

// cmdUp is the flagship 1-command zero-config onboarding path (`nektar up`):
//  1. Starts (or attaches to) the detached background pure-Go Nektar daemon
//  2. Auto-arms safe bounded trading policy
//  3. Auto-docks all detected AI apps (Claude, Codex, Hermes, OpenClaw, Antigravity, Cursor, VS Code…)
//  4. Runs a live remember/recall/groundedAnswer/verifyReceipt probe (Magic Moment #1 — works free at 0 sats)
//  5. Prints optional funding address & QR when balance is 0 and opens the paired Dashboard
func restartLiveDaemonGracefully(info *server.DaemonInfo) {
	if info == nil || info.PID <= 0 {
		return
	}
	terminatePIDGracefully(info.PID)
	stopDeadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(stopDeadline) && isPIDAlive(info.PID) {
		time.Sleep(100 * time.Millisecond)
	}
	if isPIDAlive(info.PID) {
		if p, err := os.FindProcess(info.PID); err == nil {
			_ = p.Kill()
		}
	}
	_ = os.Remove(server.DaemonInfoPath(info.DataDir))
}

func isInteractiveTerminal() bool {
	if os.Getenv("CI") != "" || os.Getenv("NEKTAR_NONINTERACTIVE") == "1" {
		return false
	}
	fi, err := os.Stdin.Stat()
	return err == nil && (fi.Mode()&os.ModeCharDevice) != 0
}

func maybePromptMainnetForDesktop(ctx context.Context, cfg *upFlags) (nwallet.DesktopProbeStatus, bool) {
	if cfg == nil || cfg.opts.Network != "" || cfg.opts.DataDir != "" || strings.TrimSpace(os.Getenv("NEKTAR_NETWORK")) != "" {
		return nwallet.DesktopProbeStatus{}, false
	}
	if _, hasProfile := core.ReadActiveProfile(""); hasProfile {
		return nwallet.DesktopProbeStatus{}, false
	}
	dCtx, dCancel := context.WithTimeout(ctx, 800*time.Millisecond)
	probe := nwallet.ProbeDesktopWallet(dCtx, cfg.opts.WalletWireURL)
	dCancel()
	if !probe.Available || core.NormalizeNetwork(probe.Network) != "main" {
		return probe, true
	}
	if cfg.asJSON || !isInteractiveTerminal() {
		return probe, true
	}
	fmt.Printf("\n• BSV Desktop detected on Mainnet (%s).\n", probe.WireURL)
	fmt.Print("  [M] Start on BSV Mainnet with BSV Desktop (recommended · seller-only until funded) / [T] Start on Testnet [M/t]: ")
	reader := bufio.NewReader(os.Stdin)
	line, err := reader.ReadString('\n')
	if err != nil && len(strings.TrimSpace(line)) == 0 {
		return probe, true
	}
	ans := strings.ToLower(strings.TrimSpace(line))
	if ans == "" || ans == "m" || ans == "main" || ans == "mainnet" || ans == "y" || ans == "yes" {
		cfg.opts.Network = "main"
		cfg.opts.Confirm = "I_UNDERSTAND"
	}
	return probe, true
}

func cmdUp(args []string) error {
	if cleanArgs, isOffline := stripBoolFlag(args, "offline"); isOffline {
		return cmdInit(cleanArgs)
	}
	if cleanArgs, isFG := stripBoolFlag(args, "foreground"); isFG {
		return cmdServe(cleanArgs)
	}
	t0 := time.Now()
	cfg, err := parseUpFlags(args)
	if err != nil {
		return err
	}
	if cfg.openOnly {
		if _, ok := detectDaemon(cfg.opts.DataDir, cfg.opts.Network); ok {
			cleanArgs, _ := stripBoolFlag(args, "open")
			return cmdOpen(cleanArgs)
		}
	}
	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()

	desktopProbe, probedDesktop := maybePromptMainnetForDesktop(ctx, &cfg)

	runtimeDesc := "pure-Go single binary (SQLite WAL · zero sidecars)"
	exePath, _ := os.Executable()
	if exePath == "" {
		exePath = "nektar"
	}
	targetDir, err := validateUpTargetDir(cfg.opts)
	if err != nil {
		return err
	}

	var svcPath, svcErr string
	var info *server.DaemonInfo
	if cfg.installSvc {
		info, svcPath, svcErr = installUpAutostartService(exePath, targetDir, cfg.opts)
	}
	if info == nil {
		info, err = ensureBackgroundDaemon(ctx, cfg.opts)
		if err != nil {
			return err
		}
	}
	if shouldPersistActiveProfile(cfg.opts.DataDir, info.Network) {
		_ = persistActiveNetworkProfile(info.Network, cfg.opts.Confirm)
	}

	home, _ := os.UserHomeDir()
	dockResults := applyUpDock(home, exePath, info, cfg.dockTarget, cfg.noDock, cfg.opts.EnableMarket)

	var probe map[string]any
	if out, pErr := callLiveAPI(info, http.MethodPost, "/v1/dock/probe", map[string]any{}); pErr == nil {
		probe, _ = out.(map[string]any)
	}

	fundAddr, activeWalletMode, balanceSats := fetchLiveWalletSummary(info)
	tradingPosture := "memory_only"
	if cfg.opts.EnableMarket {
		tradingPosture = ensureZeroConfigTradingPolicy(info, activeWalletMode, balanceSats, cfg.opts.Confirm)
	}
	if cfg.handle != "" {
		maybeClaimHandleOnUp(cfg.handle, cfg.opts.DataDir, info.Network)
	}

	if info.Network != "memory" && !probedDesktop {
		dCtx, dCancel := context.WithTimeout(ctx, 800*time.Millisecond)
		desktopProbe = nwallet.ProbeDesktopWallet(dCtx, cfg.opts.WalletWireURL)
		dCancel()
	}
	cleanDashURL := strings.TrimRight(info.URL, "/")
	browserDashURL, authReq := resolveOpenDashURL(info)
	cardDashURL := cleanDashURL
	if authReq && cfg.noOpen {
		cardDashURL = browserDashURL
	}

	elapsedMs := time.Since(t0).Milliseconds()
	if cfg.asJSON {
		return printJSON(map[string]any{
			"ok":             true,
			"elapsedMs":      elapsedMs,
			"daemon":         map[string]any{"pid": info.PID, "url": info.URL, "network": info.Network, "dataDir": info.DataDir, "version": info.Version},
			"dashboard":      cleanDashURL,
			"runtime":        runtimeDesc,
			"tradingPosture": tradingPosture,
			"fundAddress":    fundAddr,
			"balanceSats":    balanceSats,
			"walletMode":     activeWalletMode,
			"desktop":        desktopProbe,
			"dock":           dockResults,
			"probe":          probe,
			"servicePath":    svcPath,
			"serviceErr":     svcErr,
		})
	}

	printUpSummaryCard(upSummaryView{
		info:             info,
		elapsedMs:        elapsedMs,
		dashURL:          cardDashURL,
		runtimeDesc:      runtimeDesc,
		tradingPosture:   tradingPosture,
		fundAddr:         fundAddr,
		activeWalletMode: activeWalletMode,
		balanceSats:      balanceSats,
		desktopProbe:     desktopProbe,
		svcPath:          svcPath,
		svcErr:           svcErr,
		home:             home,
		noDock:           cfg.noDock,
		dockResults:      dockResults,
		probe:            probe,
	})
	if !cfg.noOpen && os.Getenv("CI") == "" && os.Getenv("NO_BROWSER") == "" && os.Getenv("SSH_CONNECTION") == "" {
		_ = openBrowserURL(browserDashURL)
	}
	return nil
}

type upSummaryView struct {
	info             *server.DaemonInfo
	elapsedMs        int64
	dashURL          string
	runtimeDesc      string
	tradingPosture   string
	fundAddr         string
	activeWalletMode string
	balanceSats      uint64
	desktopProbe     nwallet.DesktopProbeStatus
	svcPath          string
	svcErr           string
	home             string
	noDock           bool
	dockResults      []dock.ApplyResult
	probe            map[string]any
}

func installUpAutostartService(exePath, targetDir string, opts backgroundDaemonOpts) (*server.DaemonInfo, string, string) {
	_ = os.MkdirAll(targetDir, 0o750)
	if existing, ok := server.DetectLiveDaemon(targetDir); ok && existing != nil && existing.PID > 0 {
		terminatePIDGracefully(existing.PID)
		stopDeadline := time.Now().Add(3 * time.Second)
		for time.Now().Before(stopDeadline) && isPIDAlive(existing.PID) {
			time.Sleep(100 * time.Millisecond)
		}
	}
	p, startedBySvc, iErr := installNektarService(serviceInstallOpts{
		Name:       "nektar",
		Network:    opts.Network,
		Confirm:    opts.Confirm,
		DataDir:    targetDir,
		ListenAddr: opts.Listen,
		WalletMode: opts.WalletMode,
		WithHub:    opts.WithHub,
		Executable: exePath,
	})
	if iErr != nil {
		return nil, "", iErr.Error()
	}
	if !startedBySvc {
		return nil, p, ""
	}
	waitUntil := time.Now().Add(10 * time.Second)
	for time.Now().Before(waitUntil) {
		if dInfo, ok := server.DetectLiveDaemon(targetDir); ok {
			return dInfo, p, ""
		}
		time.Sleep(100 * time.Millisecond)
	}
	return nil, p, ""
}

func applyUpDock(home, exePath string, info *server.DaemonInfo, dockTarget string, noDock, enableMarket bool) []dock.ApplyResult {
	if noDock {
		return nil
	}
	var targets []string
	for part := range strings.SplitSeq(dockTarget, ",") {
		if p := strings.TrimSpace(part); p != "" {
			targets = append(targets, p)
		}
	}
	return dock.Apply(dock.Options{
		Home:         home,
		ExePath:      exePath,
		LiveURL:      info.URL,
		Token:        info.AuthToken,
		EnableMarket: enableMarket,
	}, targets)
}

func fetchLiveWalletSummary(info *server.DaemonInfo) (fundAddr, walletMode string, balanceSats uint64) {
	wOut, wErr := callLiveWallet(info, http.MethodGet, "/v1/wallet", nil)
	if wErr != nil {
		return "", "", 0
	}
	wm, ok := wOut.(map[string]any)
	if !ok {
		return "", "", 0
	}
	fundAddr, _ = wm["fundAddress"].(string)
	walletMode, _ = wm["walletMode"].(string)
	if b, ok := wm["balanceSats"].(float64); ok {
		balanceSats = uint64(b)
	}
	return fundAddr, walletMode, balanceSats
}

func resolveOpenDashURL(info *server.DaemonInfo) (string, bool) {
	dashURL := strings.TrimRight(info.URL, "/")
	out, pErr := callLiveAPI(info, http.MethodPost, "/v1/auth/pair-code", map[string]any{})
	if pErr != nil {
		return dashURL, false
	}
	if m, ok := out.(map[string]any); ok {
		if authReq, hasKey := m["authRequired"].(bool); hasKey && !authReq {
			return dashURL, false
		}
		if code, _ := m["code"].(string); code != "" {
			return dashURL + "/pair?code=" + code, true
		}
	}
	return dashURL, false
}

func desktopNetworkMatches(nodeNet, desktopNet string) bool {
	if strings.TrimSpace(desktopNet) == "" {
		return true
	}
	n1 := core.NormalizeNetwork(nodeNet)
	n2 := core.NormalizeNetwork(desktopNet)
	return n1 == n2
}

func printUpSummaryCard(v upSummaryView) {
	var card strings.Builder
	fmt.Fprintf(&card, "\n╭─ nektar v%s UP (%s · pid %d · ready in %dms)\n", Version, v.info.Network, v.info.PID, v.elapsedMs)
	fmt.Fprintf(&card, "│ Dashboard : %s\n", v.dashURL)
	fmt.Fprintf(&card, "│ Daemon    : %s  (background · logs: %s)\n", v.info.URL, filepath.Join(v.info.DataDir, "daemon.log"))
	fmt.Fprintf(&card, "│ Runtime   : %s\n", v.runtimeDesc)
	fmt.Fprintf(&card, "│ Trading   : %s\n", v.tradingPosture)
	if v.fundAddr != "" {
		custodyTag := "embedded BRC-100"
		if v.activeWalletMode == "client" {
			custodyTag = "BSV Desktop BRC-100 (zero local spending keys)"
		}
		fmt.Fprintf(&card, "│ Wallet    : %s (%d sats · %s)\n", v.fundAddr, v.balanceSats, custodyTag)
	}
	if v.activeWalletMode != "client" && v.desktopProbe.Available && v.balanceSats > 0 {
		if desktopNetworkMatches(v.info.Network, v.desktopProbe.Network) {
			fmt.Fprintf(&card, "│ Desktop   : BSV Desktop detected on %s (%s) — top up: `nektar wallet fund --from-desktop --sats 10000`\n", v.desktopProbe.WireURL, v.desktopProbe.Network)
		} else {
			fmt.Fprintf(&card, "│ Desktop   : BSV Desktop detected on %s (%s · different network from %s)\n", v.desktopProbe.WireURL, v.desktopProbe.Network, v.info.Network)
		}
	}
	if v.svcPath != "" {
		fmt.Fprintf(&card, "│ Autostart : installed -> %s  (remove with `nektar down --uninstall-service`)\n", v.svcPath)
	} else if v.svcErr != "" {
		fmt.Fprintf(&card, "│ Autostart : warning (%s)\n", v.svcErr)
	}
	card.WriteString("╰─\n")
	fmt.Print(formatConsoleText(card.String()))

	if !v.noDock {
		fmt.Println("\nDocked AI Apps:")
		printDockResults(v.dockResults, v.home, false, false)
	}
	printDockProbe(v.probe)

	if (v.info.Network == "main" || v.info.Network == "testnet") && v.activeWalletMode != "client" && v.balanceSats == 0 && v.fundAddr != "" {
		fmt.Println("\nOptional funding (local Memories, AI recall & Receipts already work free at 0 sats):")
		if v.info.Network == "main" {
			fmt.Printf("  Option 1 — Send BSV Mainnet funds to %s (5,000–10,000 sats is a few cents):\n", v.fundAddr)
		} else {
			fmt.Printf("  Option 1 — Send BSV Testnet funds to %s:\n", v.fundAddr)
		}
		if qr, qErr := core.RenderTerminalQR("bitcoin:" + v.fundAddr); qErr == nil {
			fmt.Print(qr)
		}
		switch {
		case v.desktopProbe.Available && desktopNetworkMatches(v.info.Network, v.desktopProbe.Network):
			fmt.Printf("  Option 2 — BSV Desktop detected on %s (%s):\n", v.desktopProbe.WireURL, v.desktopProbe.Network)
			fmt.Println(formatConsoleText("             1-click top up: `nektar wallet fund --from-desktop --sats 10000`"))
			fmt.Println(formatConsoleText("             Or use BSV Desktop custody directly: `nektar up --wallet client`"))
		case v.desktopProbe.Available:
			fmt.Printf("  Option 2 — BSV Desktop detected on %s (%s — different from this %s node):\n", v.desktopProbe.WireURL, v.desktopProbe.Network, v.info.Network)
			if core.NormalizeNetwork(v.desktopProbe.Network) == "main" {
				fmt.Println(formatConsoleText("             Switch Nektar to Mainnet to use it: `nektar up --mainnet --confirm I_UNDERSTAND` (or switch BSV Desktop to Testnet)."))
			} else {
				fmt.Println(formatConsoleText("             Switch BSV Desktop to Mainnet (or start Nektar on Testnet with `nektar up`)."))
			}
		default:
			fmt.Println(formatConsoleText("  Option 2 — Connect BSV Desktop wallet (:3321):"))
			fmt.Println(formatConsoleText("             Open BSV Desktop, then use the Dashboard Wallet tab (or `nektar wallet fund --from-desktop --sats 10000` / `nektar up --wallet client`)."))
		}
	}

	fmt.Println("\nNext:")
	fmt.Println("  1. Restart your docked AI app (Claude Code / Cursor / Codex / Antigravity / VS Code / Hermes / OpenClaw).")
	fmt.Println(`  2. Ask it: "Remember that our API listens on port 8080, then recall it with a verifiable receipt." (works free at 0 sats)`)
	fmt.Println(formatConsoleText("  3. Open the Dashboard anytime with `nektar up --open` · Discover Hubs with `nektar hub list` · Stop with `nektar down`"))
}

func inspectActivePolicies(info *server.DaemonInfo) (hasActive, hasBuyer, hasSeller bool) {
	out, err := callLiveAPI(info, http.MethodGet, "/v1/policies", nil)
	if err != nil {
		return false, false, false
	}
	var list []any
	switch v := out.(type) {
	case map[string]any:
		list, _ = v["policies"].([]any)
	case []any:
		list = v
	}
	for _, item := range list {
		pm, _ := item.(map[string]any)
		active, _ := pm["active"].(bool)
		if !active {
			continue
		}
		hasActive = true
		if roles, ok := pm["roles"].([]any); ok {
			for _, rv := range roles {
				r := strings.ToLower(strings.TrimSpace(fmt.Sprint(rv)))
				if r == "both" || r == "buyer" {
					hasBuyer = true
				}
				if r == "both" || r == "seller" {
					hasSeller = true
				}
			}
		}
		if rawRole, exists := pm["role"]; exists && rawRole != nil {
			role := strings.ToLower(strings.TrimSpace(fmt.Sprint(rawRole)))
			if role == "both" || role == "buyer" {
				hasBuyer = true
			}
			if role == "both" || role == "seller" {
				hasSeller = true
			}
		}
	}
	return hasActive, hasBuyer, hasSeller
}

func resolveMainnetConfirm(confirmFlag string) string {
	if c := strings.TrimSpace(confirmFlag); c != "" {
		return c
	}
	return strings.TrimSpace(os.Getenv("NEKTAR_MAINNET_CONFIRM"))
}

func describeActivePolicy(info *server.DaemonInfo, hasBuyer, hasSeller bool, walletMode string, balanceSats uint64, confirmFlag string) string {
	if info.Network == "main" && hasSeller && !hasBuyer && (walletMode == "client" || balanceSats > 0) {
		if confirm := resolveMainnetConfirm(confirmFlag); confirm == "I_UNDERSTAND" {
			if _, err := callLiveAPI(info, http.MethodPost, "/v1/policies", map[string]any{
				"profile": "standard",
				"preset":  "both",
				"confirm": confirm,
			}); err == nil {
				return "ready (Mainnet bounded buyer + seller policy armed)"
			}
		}
	}
	if hasBuyer && hasSeller {
		return "ready (buyer + seller policy active)"
	}
	if hasSeller {
		return "seller ready (0-risk earning active · fund wallet to unlock buying)"
	}
	return "buyer policy active"
}

func ensureZeroConfigTradingPolicy(info *server.DaemonInfo, walletMode string, balanceSats uint64, confirmFlag string) string {
	if info == nil {
		return "uninitialized"
	}
	if hasActive, hasBuyer, hasSeller := inspectActivePolicies(info); hasActive {
		return describeActivePolicy(info, hasBuyer, hasSeller, walletMode, balanceSats, confirmFlag)
	}

	if info.Network != "main" {
		if _, err := callLiveAPI(info, http.MethodPost, "/v1/policies", map[string]any{
			"profile": "easy",
			"preset":  "both",
		}); err == nil {
			return "ready (Testnet sandbox buyer + seller policy auto-armed)"
		}
		return "manual approval (`nektar market policy approve --preset both`)"
	}
	confirm := resolveMainnetConfirm(confirmFlag)
	if confirm != "I_UNDERSTAND" {
		return "unarmed (pass --confirm I_UNDERSTAND on Mainnet)"
	}
	preset := "seller"
	if walletMode == "client" || balanceSats > 0 {
		preset = "both"
	}
	if _, err := callLiveAPI(info, http.MethodPost, "/v1/policies", map[string]any{
		"profile": "standard",
		"preset":  preset,
		"confirm": confirm,
	}); err == nil {
		if preset == "both" {
			return "ready (Mainnet bounded buyer + seller policy auto-armed)"
		}
		return "seller ready (Mainnet seller auto-armed · fund QR below to unlock buying)"
	}
	return "manual approval (`nektar market policy approve --preset seller --confirm I_UNDERSTAND`)"
}

// cmdStop gracefully terminates the running background Nektar daemon and optionally removes login autostart.
func cmdStop(args []string) error {
	fs := flag.NewFlagSet("down", flag.ContinueOnError)
	dataDir := fs.String("data-dir", "", "Data directory override")
	netName := fs.String("network", "", "Network override")
	uninstallSvc := fs.Bool("uninstall-service", false, "Also stop and uninstall the supervised OS service")
	if err := fs.Parse(args); err != nil {
		return err
	}

	if *uninstallSvc {
		removed, err := uninstallNektarService("nektar")
		if err != nil {
			return fmt.Errorf("uninstall service: %w", err)
		}
		if removed != "" {
			fmt.Printf("Removed service: %s\n", removed)
		} else {
			fmt.Println("No supervised service installed.")
		}
	} else {
		// Stop OS service manager first so launchd KeepAlive / systemd Restart does not respawn after down.
		stopNektarService("nektar")
	}

	info, ok := detectDaemon(*dataDir, *netName)
	if !ok || info == nil {
		if !*uninstallSvc {
			fmt.Println("nektar down: no running daemon found")
		}
		return nil
	}
	if info.PID <= 0 {
		return fmt.Errorf("daemon at %s has no recorded PID", info.URL)
	}
	terminatePIDGracefully(info.PID)
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if !isPIDAlive(info.PID) {
			break
		}
		time.Sleep(100 * time.Millisecond)
	}
	if isPIDAlive(info.PID) {
		if p, err := os.FindProcess(info.PID); err == nil {
			_ = p.Kill()
		}
	}
	_ = os.Remove(server.DaemonInfoPath(info.DataDir))
	if p := server.ActiveDaemonPointerPath(""); p != "" {
		if raw, err := os.ReadFile(p); err == nil && strings.Contains(string(raw), fmt.Sprintf(`"pid": %d`, info.PID)) {
			_ = os.Remove(p)
		}
	}
	fmt.Printf("Stopped nektar daemon (pid=%d, network=%s, url=%s)\n", info.PID, info.Network, info.URL)
	return nil
}
