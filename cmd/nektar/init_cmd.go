package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"os"
	"strings"
	"time"

	"github.com/kryptokrates/nektar/internal/core"
	"github.com/kryptokrates/nektar/internal/dock"
	"github.com/kryptokrates/nektar/internal/market"
	"github.com/kryptokrates/nektar/internal/memory"
	"github.com/kryptokrates/nektar/internal/reasoning"
	"github.com/kryptokrates/nektar/internal/server"
)

// cmdInit executes <3s zero-daemon cold-start initialization:
//  1. Resolves isolated profile directory (~/.nektar/test vs ~/.nektar/main) and writes <dataDir>/NETWORK sentinel
//  2. Initializes SQLite WAL Memory store + embedded BRC-100 wallet + welcome Memory
//  3. Arms bounded trading policy (Testnet easy buyer+seller; Mainnet 0-risk seller)
//  4. Auto-docks installed AI clients to the profile's deterministic loopback port (:18430 test / :18420 main)
//  5. Verifies a live local nektarr1.* receipt offline in <10ms
func cmdInit(args []string) error {
	t0 := time.Now()
	fs := flag.NewFlagSet("init", flag.ContinueOnError)
	getNet := registerNetworkFlags(fs, "")
	confirmFlag := fs.String("confirm", os.Getenv("NEKTAR_MAINNET_CONFIRM"), "Required I_UNDERSTAND when initializing --network main")
	dataDirFlag := fs.String("data-dir", "", "Data directory override")
	dockTarget := fs.String("dock", "auto", "AI clients to dock (auto or comma-separated IDs)")
	noDock := fs.Bool("no-dock", false, "Skip auto-docking AI clients")
	enableMarket := fs.Bool("enable-market", envMarketEnabled(), "Enable experimental Capsule market & 10-tool MCP profile")
	asJSON := fs.Bool("json", false, "Machine-readable JSON output")
	if err := fs.Parse(args); err != nil {
		return err
	}

	effNet := core.ResolveEffectiveNetwork(getNet(), "")
	confirm := strings.TrimSpace(*confirmFlag)
	if effNet == "main" {
		if confirm == "" {
			if prof, ok := core.ReadActiveProfile(""); ok && prof.Network == "main" && prof.MainnetConfirm {
				confirm = "I_UNDERSTAND"
			}
		}
		if confirm != "I_UNDERSTAND" {
			return errors.New("mainnet requires --confirm I_UNDERSTAND (e.g. `nektar up --offline --network main --confirm I_UNDERSTAND`)")
		}
		_ = os.Setenv("NEKTAR_MAINNET_CONFIRM", confirm)
	}

	spec := core.SpecForNetwork(effNet)
	portStr := fmt.Sprintf("%d", spec.DefaultHTTPPort)

	// If a daemon is already live on this profile, reuse it instead of contending on instance.lock.
	if info, ok := detectDaemon(*dataDirFlag, effNet); ok && info != nil {
		if shouldPersistActiveProfile(*dataDirFlag, info.Network) {
			_ = persistActiveNetworkProfile(info.Network, confirm)
		}
		exePath, _ := os.Executable()
		if exePath == "" {
			exePath = "nektar"
		}
		home, _ := os.UserHomeDir()
		dockRes := applyUpDock(home, exePath, info, *dockTarget, *noDock, *enableMarket)
		fundAddr, walletMode, balSats := fetchLiveWalletSummary(info)
		out := map[string]any{
			"ok":          true,
			"elapsedMs":   time.Since(t0).Milliseconds(),
			"network":     info.Network,
			"dataDir":     info.DataDir,
			"daemonUrl":   info.URL,
			"running":     true,
			"walletMode":  walletMode,
			"fundAddress": fundAddr,
			"balanceSats": balSats,
			"dock":        dockRes,
		}
		if *asJSON {
			return printJSON(out)
		}
		fmt.Printf("✓ Nektar %s already initialized and running at %s (%dms)\n", info.Network, info.URL, out["elapsedMs"])
		return nil
	}

	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	rt, err := openRuntime(ctx, effNet, *dataDirFlag, portStr)
	if err != nil {
		return err
	}
	defer rt.closeFn()

	if shouldPersistActiveProfile(*dataDirFlag, rt.mem.Chain().Network()) {
		_ = persistActiveNetworkProfile(rt.mem.Chain().Network(), confirm)
	}

	if _, wErr := rt.mem.EnsureWelcome(ctx); wErr != nil {
		return fmt.Errorf("seed welcome memory: %w", wErr)
	}

	// Auto-arm bounded policy only when experimental market mode is enabled.
	policyStatus := "memory_only"
	if *enableMarket {
		policyStatus = maybeArmDefaultMarketPolicy(rt)
	}

	// Offline local nektarr1.* receipt self-verification (<10ms).
	receiptToken := ""
	receiptOK := false
	if recalled, rErr := rt.mem.Recall(ctx, memory.RecallInput{Shard: "welcome", Limit: 1, AllowUnanchoredDraft: true}); rErr == nil && len(recalled) > 0 {
		first := recalled[0]
		if ga, gErr := rt.mem.GroundedAnswer(ctx, memory.GroundedAnswerInput{
			Claims: []reasoning.Claim{{
				Text:   first.Text,
				Cites:  []reasoning.FragmentRef{{Shard: first.Shard, Seq: first.Seq}},
				Quotes: []reasoning.QuoteCite{{Quote: first.Text, Shard: first.Shard, Seq: first.Seq}},
			}},
			AllowUnanchoredDraft: true,
		}); gErr == nil && ga != nil && ga.ReceiptToken != "" {
			receiptToken = ga.ReceiptToken
			if vr, vErr := rt.mem.VerifyReceipt(ctx, ga.ReceiptToken); vErr == nil && vr != nil && vr.OK {
				receiptOK = true
			}
		}
	}

	liveURL := core.DefaultDaemonURLForNetwork(rt.mem.Chain().Network())
	apiTok, _, _, _ := server.ResolveOrGenerateTokens(rt.dataDir, server.EnvAPIToken(), os.Getenv("NEKTAR_OPERATOR_TOKEN"), false)
	var dockRes []dock.ApplyResult
	if !*noDock {
		exePath, _ := os.Executable()
		if exePath == "" {
			exePath = "nektar"
		}
		home, _ := os.UserHomeDir()
		var targets []string
		for part := range strings.SplitSeq(*dockTarget, ",") {
			if p := strings.TrimSpace(part); p != "" {
				targets = append(targets, p)
			}
		}
		dockRes = dock.Apply(dock.Options{
			Home:         home,
			ExePath:      exePath,
			LiveURL:      liveURL,
			Token:        apiTok,
			EnableMarket: *enableMarket,
		}, targets)
	}

	fundAddr, _ := rt.mem.Chain().FundAddress()
	balSats := rt.mem.Chain().BalanceSats()
	elapsedMs := time.Since(t0).Milliseconds()

	if *asJSON {
		return printJSON(map[string]any{
			"ok":            true,
			"elapsedMs":     elapsedMs,
			"network":       rt.mem.Chain().Network(),
			"dataDir":       rt.dataDir,
			"defaultUrl":    liveURL,
			"identityPub":   rt.mem.Chain().IdentityPubHex(),
			"fundAddress":   fundAddr,
			"balanceSats":   balSats,
			"walletMode":    rt.mem.Chain().WalletMode(),
			"policy":        policyStatus,
			"receiptOk":     receiptOK,
			"receiptSample": truncateStr(receiptToken, 48),
			"dock":          dockRes,
		})
	}

	fmt.Printf("✓ Initialized Nektar %s profile in %dms\n", rt.mem.Chain().Network(), elapsedMs)
	fmt.Printf("  DataDir  : %s (NETWORK sentinel locked)\n", rt.dataDir)
	fmt.Printf("  Endpoint : %s\n", liveURL)
	fmt.Printf("  Wallet   : %s (%d sats · %s)\n", fundAddr, balSats, rt.mem.Chain().WalletMode())
	fmt.Printf("  Semantic : %s\n", quickSemanticSummaryLine())
	fmt.Printf("  Receipt  : verified=%v\n", receiptOK)
	fmt.Printf("  Start    : `nektar up --network %s`\n", rt.mem.Chain().Network())
	return nil
}

// cmdSwitchNetwork atomically toggles ~/.nektar/active-profile.json between BSV Mainnet (:18420, ~/.nektar/main)
// and BSV Testnet (:18430, ~/.nektar/test), re-docks installed AI apps to the target network's deterministic port,
// and optionally starts/attaches the target profile's background daemon (--start).
func cmdSwitchNetwork(args []string) error {
	fs := flag.NewFlagSet("switch-network", flag.ContinueOnError)
	getNet := registerNetworkFlags(fs, "")
	confirmFlag := fs.String("confirm", os.Getenv("NEKTAR_MAINNET_CONFIRM"), "Required I_UNDERSTAND when switching to main")
	startDaemon := fs.Bool("start", false, "Ensure the target network's background daemon is started immediately")
	noStart := fs.Bool("no-start", false, "Only switch active-profile.json without auto-starting the target daemon")
	noDock := fs.Bool("no-dock", false, "Do not update docked AI client URLs")
	asJSON := fs.Bool("json", false, "Machine-readable JSON output")
	posArgs, err := parseInterspersedFlags(fs, args)
	if err != nil {
		return err
	}

	rawTarget := getNet()
	if rawTarget == "" && len(posArgs) > 0 {
		rawTarget = strings.TrimSpace(posArgs[0])
	}
	if rawTarget == "" {
		// Toggle between main and testnet if no argument given!
		cur := core.ResolveEffectiveNetwork("", "")
		if cur == "main" {
			rawTarget = "testnet"
		} else {
			rawTarget = "main"
		}
	}
	targetNet := core.NormalizeNetwork(rawTarget)
	if targetNet != "main" && targetNet != "testnet" && targetNet != "regtest" {
		return fmt.Errorf("invalid target network %q (expected main, testnet, or regtest)", rawTarget)
	}

	confirm := strings.TrimSpace(*confirmFlag)
	if targetNet == "main" {
		if confirm == "" {
			if prof, ok := core.ReadActiveProfile(""); ok && prof.MainnetConfirm {
				confirm = "I_UNDERSTAND"
			}
		}
		if confirm != "I_UNDERSTAND" {
			return errors.New("switching to BSV Mainnet requires --confirm I_UNDERSTAND (e.g. `nektar wallet network main --confirm I_UNDERSTAND`)")
		}
	}

	prevNet := core.ResolveEffectiveNetwork("", "")
	otherDaemonLive := prevNet != targetNet && func() bool {
		_, ok := server.DetectLiveDaemon(defaultDataDirForNetwork(prevNet))
		return ok
	}()
	shouldStart := *startDaemon || (!*noStart && otherDaemonLive)

	targetDir := defaultDataDirForNetwork(targetNet)
	if err := core.VerifyOrInitDataDirSentinel(targetDir, targetNet); err != nil {
		return err
	}
	if err := persistActiveNetworkProfile(targetNet, confirm); err != nil {
		return err
	}

	spec := core.SpecForNetwork(targetNet)
	targetURL := core.DefaultDaemonURLForNetwork(targetNet)
	tok, _, _, _ := server.ResolveOrGenerateTokens(targetDir, server.EnvAPIToken(), os.Getenv("NEKTAR_OPERATOR_TOKEN"), false)

	var daemonInfo *server.DaemonInfo
	if info, ok := server.DetectLiveDaemon(targetDir); ok && info != nil {
		daemonInfo = info
		targetURL = info.URL
		if info.AuthToken != "" {
			tok = info.AuthToken
		}
		_ = server.WriteActiveDaemonPointer("", targetDir, *info)
	} else if shouldStart {
		ctx, cancel := context.WithTimeout(context.Background(), 45*time.Second)
		defer cancel()
		info, sErr := ensureBackgroundDaemon(ctx, backgroundDaemonOpts{
			Network: targetNet,
			Confirm: confirm,
			DataDir: targetDir,
			Quiet:   *asJSON,
		})
		if sErr != nil {
			return sErr
		}
		daemonInfo = info
		targetURL = info.URL
		if info.AuthToken != "" {
			tok = info.AuthToken
		}
	}

	var dockRes []dock.ApplyResult
	if !*noDock {
		exePath, _ := os.Executable()
		if exePath == "" {
			exePath = "nektar"
		}
		home, _ := os.UserHomeDir()
		dockRes = dock.Apply(dock.Options{
			Home:    home,
			ExePath: exePath,
			LiveURL: targetURL,
			Token:   tok,
		}, []string{"auto"})
	}

	if *asJSON {
		return printJSON(map[string]any{
			"ok":          true,
			"network":     targetNet,
			"port":        spec.DefaultHTTPPort,
			"url":         targetURL,
			"dataDir":     targetDir,
			"daemonLive":  daemonInfo != nil,
			"daemon":      daemonInfo,
			"dock":        dockRes,
			"profilePath": core.NektarBaseDir() + "/" + core.ActiveProfileFileName,
		})
	}
	badge := "TESTNET (Amber)"
	switch targetNet {
	case "main":
		badge = "MAINNET (Emerald)"
	case "regtest":
		badge = "REGTEST"
	}
	fmt.Printf("✓ Active Nektar profile switched -> %s\n", badge)
	fmt.Printf("  DataDir : %s\n", targetDir)
	fmt.Printf("  URL     : %s\n", targetURL)
	if daemonInfo != nil {
		fmt.Printf("  Daemon  : UP (pid %d)\n", daemonInfo.PID)
	} else {
		fmt.Printf("  Daemon  : stopped (run `nektar up --network %s` or pass `--start`)\n", targetNet)
	}
	return nil
}

func maybeArmDefaultMarketPolicy(rt *runtimeBundle) string {
	pols, err := rt.mem.DB().ListOperatorPolicies()
	if err != nil {
		return "already_armed"
	}
	for _, p := range pols {
		if p.Active {
			return "already_armed"
		}
	}
	profName, role := "easy", "both"
	if rt.mem.Chain().Mainnet() {
		profName, role = "standard", "seller"
	}
	prof, ok := market.PolicyProfileDefaults(profName)
	if !ok {
		return "already_armed"
	}
	ai := prof.AIMatching
	zc := prof.ZeroConfMax
	if _, aErr := market.ApprovePolicyCustom(rt.mem.DB(), rt.mkt.Policy(), role, nil, &market.PolicyLimitsOverride{
		MaxPerDeal:  prof.MaxPerDeal,
		MaxPerDay:   prof.MaxPerDay,
		ZeroConfMax: &zc,
	}, "init-"+profName, &ai); aErr == nil {
		return fmt.Sprintf("armed:%s:%s", profName, role)
	}
	return "already_armed"
}

func truncateStr(s string, max int) string {
	if len(s) <= max {
		return s
	}
	return s[:max] + "…"
}
