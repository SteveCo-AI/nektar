package main

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"net/http"
	"os"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/kryptokrates/nektar/internal/core"
	"github.com/kryptokrates/nektar/internal/dock"
	"github.com/kryptokrates/nektar/internal/memory"
	"github.com/kryptokrates/nektar/internal/server"
)

// cmdDock detects installed AI agent clients, merges non-clobbering L1/L2/L3 Nektar config
// (MCP, hooks, embedded SKILL.md, embedded Hermes/OpenClaw plugins, or L0 Proxy env), and runs a live receipt probe.
// Subcommands: `nektar dock hook ...` and `nektar dock mcp ...`.
func cmdDock(args []string) error {
	if len(args) > 0 {
		switch strings.ToLower(strings.TrimSpace(args[0])) {
		case "hook":
			return cmdHook(args[1:])
		case "mcp":
			return cmdMCP(args[1:])
		case "status":
			return cmdDockStatus(args[1:])
		}
	}
	fs := flag.NewFlagSet("dock", flag.ContinueOnError)
	target := fs.String("client", "auto", "Target client(s): auto|claude|claude-desktop|antigravity|openai|cursor|windsurf|vscode|zed|cline|roo-code|continue|opencode|gemini|goose|codex|hermes|openclaw|copilot|openbot|open-webui|postman|proxy")
	dry := fs.Bool("dry", false, "Preview changes without writing files")
	dryRun := fs.Bool("dry-run", false, "Alias for -dry")
	uninstall := fs.Bool("uninstall", false, "Remove Nektar entries cleanly while leaving sibling configs untouched")
	noHooks := fs.Bool("no-hooks", false, "Keep MCP docked without installing lifecycle hooks (Claude/Codex/Cursor/Gemini)")
	projectMode := fs.Bool("project", false, "Dock repo-scoped .mcp.json + .agents/skills + .cursor/rules in current (or specified) project directory")
	nativeSlot := fs.Bool("native-slot", false, "OpenClaw: install exclusive plugins.slots.memory plugin instead of conflict-free mcp.servers")
	pinExe := fs.Bool("pin-exe", false, "Write absolute executable path even when `nektar` is on PATH")
	urlFlag := fs.String("url", "", "Override daemon HTTP base URL")
	tokFlag := fs.String("token", "", "Override bearer token")
	shardFlag := fs.String("shard", "", "Optional default shard hint for L0 proxy")
	asJSON := fs.Bool("json", false, "Machine-readable JSON output")
	dataDir := fs.String("data-dir", "", "Data directory override")
	netName := fs.String("network", "", "Network override")
	enableMarket := fs.Bool("enable-market", envMarketEnabled(), "Include --enable-market on docked MCP entries (enabled by default)")
	posArgs, err := parseInterspersedFlags(fs, args)
	if err != nil {
		return err
	}

	effNet := core.ResolveEffectiveNetwork(*netName, "")
	defPort := envOr("NEKTAR_HTTP_PORT", core.DefaultPortForNetwork(effNet))
	liveURL := "http://127.0.0.1:" + defPort
	var liveInfo *server.DaemonInfo
	tok := strings.TrimSpace(*tokFlag)
	if info, ok := detectDaemon(*dataDir, *netName); ok {
		liveInfo = info
		liveURL = strings.TrimRight(info.URL, "/")
		if tok == "" {
			tok = info.AuthToken
		}
	}
	if strings.TrimSpace(*urlFlag) != "" {
		liveURL = strings.TrimRight(strings.TrimSpace(*urlFlag), "/")
	}
	if tok == "" {
		tok = envOr("NEKTAR_HTTP_TOKEN", os.Getenv("NEKTAR_API_TOKEN"))
	}
	exePath, err := os.Executable()
	if err != nil || exePath == "" {
		exePath = "nektar"
	}
	home, _ := os.UserHomeDir()
	mcpURL := liveURL + "/mcp"
	dryMode := *dry || *dryRun
	dockOpts := dock.Options{
		Home:         home,
		ExePath:      exePath,
		LiveURL:      liveURL,
		Token:        tok,
		EnableMarket: *enableMarket,
		DisableHooks: *noHooks,
		NativeSlot:   *nativeSlot,
		PinExe:       *pinExe,
		Dry:          dryMode,
		Uninstall:    *uninstall,
	}

	if *projectMode {
		projectDir := ""
		if len(posArgs) > 0 {
			projectDir = posArgs[0]
		}
		res := dock.ApplyProject(projectDir, dockOpts)
		results := []dock.ApplyResult{res}
		if *asJSON {
			return printJSON(map[string]any{
				"project":   true,
				"dry":       dryMode,
				"uninstall": *uninstall,
				"clients":   results,
			})
		}
		printDockSummaryHeader(exePath, liveURL, liveInfo, dryMode, *uninstall)
		printDockResults(results, home, dryMode, *uninstall)
		if !*uninstall && !dryMode && res.Error == "" {
			fmt.Println("\nCommit .mcp.json, .agents/skills/nektar-memory/SKILL.md, and .cursor/rules/nektar-memory.mdc so teammates get Nektar automatically.")
		}
		return nil
	}

	var targets []string
	if len(posArgs) > 0 {
		for _, a := range posArgs {
			targets = append(targets, strings.ToLower(strings.TrimSpace(a)))
		}
	} else {
		targets = []string{strings.ToLower(strings.TrimSpace(*target))}
	}

	results := dock.Apply(dockOpts, targets)

	showProxy := false
	for _, t := range targets {
		if t == "proxy" || t == "openai" {
			showProxy = true
		}
	}

	var probe map[string]any
	if !*uninstall && liveInfo != nil {
		probe = runLiveDockProbe(liveInfo)
	}

	if *asJSON {
		return printJSON(map[string]any{
			"dry":       dryMode,
			"uninstall": *uninstall,
			"url":       liveURL,
			"mcpUrl":    mcpURL,
			"clients":   results,
			"probe":     probe,
		})
	}

	printDockSummaryHeader(exePath, liveURL, liveInfo, dryMode, *uninstall)
	printDockResults(results, home, dryMode, *uninstall)

	if showProxy || len(results) == 0 {
		printDockProxyInstructions(liveURL, tok, *shardFlag)
	}

	if !*uninstall {
		printDockProbe(probe)
		if len(results) > 0 && !*dry {
			fmt.Println("\nNext:")
			fmt.Println("  1. Restart your docked AI app (Claude / Codex / Hermes / OpenClaw / Cursor / VS Code…) to pick up the config.")
			fmt.Println(`  2. Try asking it: "Remember that our production API runs on port 8080, then recall it with a verified receipt."`)
			fmt.Println("  3. Revert anytime with: `nektar dock --uninstall`")
		}
	}
	return nil
}

func runLiveDockProbe(liveInfo *server.DaemonInfo) map[string]any {
	t0 := time.Now()
	out, err := callLiveAPI(liveInfo, http.MethodPost, "/v1/dock/probe", map[string]any{})
	if err != nil {
		return map[string]any{"ok": false, "note": err.Error()}
	}
	m, ok := out.(map[string]any)
	if !ok {
		return nil
	}
	if _, has := m["ttfcMs"]; !has {
		m["ttfcMs"] = time.Since(t0).Milliseconds()
	}
	return m
}

func printDockSummaryHeader(exePath, liveURL string, liveInfo *server.DaemonInfo, dry, uninstall bool) {
	modeTag := ""
	if dry {
		modeTag = " [dry]"
	}
	if uninstall {
		modeTag += " [uninstall]"
	}
	netTag := ""
	if liveInfo != nil && liveInfo.Network != "" {
		netTag = " · net: " + liveInfo.Network
	}
	fmt.Printf("Nektar v%s dock%s — binary: %s · daemon: %s%s\n", Version, modeTag, exePath, liveURL, netTag)
	fmt.Println("Docking wires your AI apps into this Nektar node so they share one encrypted, verifiable memory.")
	fmt.Println()
}

func printDockProxyInstructions(liveURL, tok, shardFlag string) {
	shardHint := shardFlag
	if shardHint == "" {
		shardHint = "welcome"
	}
	keyHint := "sk-..."
	antHint := "sk-ant-..."
	if tok != "" {
		keyHint = "nkt:" + tok + ":sk-..."
		antHint = "nkt:" + tok + ":sk-ant-..."
	}
	fmt.Printf(`
Zero-Code LLM Memory Proxy (for raw API-key SDKs & headless agents ONLY — do NOT export for OAuth CLIs like Claude Code/Codex/Cursor):
  export OPENAI_BASE_URL="%s/v1/proxy/openai/v1"
  export OPENAI_API_KEY="%s"
  export ANTHROPIC_BASE_URL="%s/v1/proxy/anthropic"
  export ANTHROPIC_API_KEY="%s"
  # Optional headers: X-Nektar-Shard: %s | X-Nektar-Grounding: strict | X-Nektar-Public-Only: 1 | X-Nektar-Recall: 0
`, liveURL, keyHint, liveURL, antHint, shardHint)
}

func tierDisplayName(lvl string) string {
	switch lvl {
	case "L3":
		return "Native + Hooks"
	case "L2":
		return "MCP + Hooks"
	case "L1":
		return "MCP Tools"
	case "L0":
		return "Zero-Code Proxy"
	default:
		return lvl
	}
}

func printDockResults(results []dock.ApplyResult, home string, dry, uninstall bool) {
	if len(results) == 0 {
		fmt.Printf("  No AI clients auto-detected in %s.\n", home)
		fmt.Println("  Pass an explicit app name: `nektar dock claude codex hermes antigravity openai openclaw cursor claude-desktop vscode proxy`")
		fmt.Println("  Or dock this repo for your team: `nektar dock --project`")
		return
	}
	var restartLabels []string
	for _, r := range results {
		state := "already docked"
		if r.Error != "" {
			state = "error"
		} else if r.Changed {
			switch {
			case dry:
				state = "would update"
			case uninstall:
				state = "removed"
			case r.Client == "openbot":
				state = "skill installed · import MCP in app"
			default:
				state = "docked ✓"
			}
		} else if r.Client == "openbot" && !uninstall {
			state = "skill installed · import MCP in app"
		}
		if r.RequiresRestart && !uninstall && !dry && r.Error == "" && r.Client != "openbot" {
			state += " · restart app"
			restartLabels = append(restartLabels, r.Label)
		}
		fmt.Printf("  [%-14s] %-18s (%s)\n", tierDisplayName(r.Level), r.Label, state)
		for _, n := range r.Notes {
			fmt.Printf("                    %s\n", n)
		}
	}
	if len(restartLabels) > 0 {
		fmt.Printf("\n  ↻ Restart required for GUI/IDE apps to reload MCP config: %s\n", strings.Join(restartLabels, ", "))
	}
}

func printDockProbe(probe map[string]any) {
	switch {
	case probe != nil && probe["ok"] == true:
		fmt.Printf("\nLive probe: ✓ PASS — recalled %v fragment(s) in %vms (shards=%v)\n", probe["count"], probe["ttfcMs"], probe["shards"])
		if stdio, ok := probe["stdio"].(map[string]any); ok && stdio["skipped"] != true {
			if stdio["ok"] == true {
				fmt.Printf("  stdio MCP: ✓ %v tools in %vms (%v)\n", stdio["toolCount"], stdio["handshakeMs"], stdio["groundedAppUri"])
			} else if errMsg, _ := stdio["error"].(string); errMsg != "" {
				fmt.Printf("  stdio MCP: ✗ %s\n", errMsg)
			}
		}
		if tok, _ := probe["receiptToken"].(string); tok != "" {
			verdict, _ := probe["verdict"].(string)
			verifyURL, _ := probe["verifyUrl"].(string)
			fmt.Printf("  receipt : %s (verdict=%s)\n", tok, verdict)
			if verifyURL != "" {
				fmt.Printf("  verify  : %s\n", verifyURL)
			}
		}
	case probe != nil:
		fmt.Printf("\nLive probe: ! WARN — daemon reachable but probe failed: %v\n", probe["note"])
	default:
		fmt.Println("\nLive probe: • daemon not running yet — start with `nektar up`")
	}
}

var receiptRe = regexp.MustCompile(`nektarr1\.[a-zA-Z0-9_-]{20,}`)

// cmdHook provides native zero-Node.js lifecycle hooks across Claude Code, Codex CLI, Cursor, and Gemini CLI:
//   - `nektar hook session-start [--client claude|codex|gemini]`: prints verified memory summary to stdout
//   - `nektar hook prefetch [--client auto|claude|codex|cursor|gemini]`: recalls matching fragments (<=250ms fail-open; prints {"continue":true} for Cursor)
//   - `nektar hook verify-receipt [--client auto|claude|codex|cursor|gemini] [--codex]`: verifies nektarr1.* tokens per client protocol
//   - `nektar hook outcome [--client auto|claude|cursor]`: reports task outcome to reputation engine
func cmdHook(args []string) error {
	if len(args) == 0 || isHelpArg(args[0]) {
		fmt.Println("usage: nektar dock hook [session-start | prefetch | verify-receipt | outcome] [--client auto|claude|codex|cursor|gemini]")
		return nil
	}
	sub := args[0]
	fs := flag.NewFlagSet("hook", flag.ContinueOnError)
	dataDir := fs.String("data-dir", "", "Data directory override")
	clientFlag := fs.String("client", "auto", "Hook protocol client (auto|claude|codex|cursor|gemini)")
	codexMode := fs.Bool("codex", false, "Codex CLI notify hook formatting (alias for --client codex)")
	verbose := fs.Bool("verbose", false, "Log hook diagnostics to stderr")
	posArgs, err := parseInterspersedFlags(fs, args[1:])
	if err != nil {
		return err
	}
	client := normalizeHookClient(*clientFlag, *codexMode)

	switch sub {
	case "session-start":
		return cmdHookSessionStart(*dataDir, client, *verbose)
	case "prefetch":
		return cmdHookPrefetch(*dataDir, client, *verbose)
	case "verify-receipt":
		return cmdHookVerifyReceipt(*dataDir, client, *codexMode, posArgs)
	case "outcome":
		return cmdHookOutcome(*dataDir, client, *verbose, posArgs)
	default:
		return fmt.Errorf("unknown hook subcommand %q (use session-start, prefetch, verify-receipt, or outcome)", sub)
	}
}

func normalizeHookClient(raw string, codexMode bool) string {
	if codexMode {
		return "codex"
	}
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "claude", "claude-code":
		return "claude"
	case "codex":
		return "codex"
	case "cursor":
		return "cursor"
	case "gemini", "gemini-cli":
		return "gemini"
	default:
		return "auto"
	}
}

func detectHookClient(explicit string, stdinBytes []byte) string {
	if explicit != "" && explicit != "auto" {
		return explicit
	}
	var probe struct {
		HookEvent      string `json:"hook_event"`
		HookEventName  string `json:"hook_event_name"`
		GenerationID   string `json:"generation_id"`
		ConversationID string `json:"conversation_id"`
	}
	if json.Unmarshal(stdinBytes, &probe) == nil {
		if probe.HookEvent == "beforeSubmitPrompt" || probe.HookEvent == "afterAgentResponse" || probe.GenerationID != "" || probe.ConversationID != "" {
			return "cursor"
		}
		if probe.HookEventName == "BeforeAgent" || probe.HookEventName == "AfterAgent" {
			return "gemini"
		}
	}
	return "claude"
}

func callLiveHookTool(info *server.DaemonInfo, client, tool string, payload map[string]any, timeout time.Duration) (any, error) {
	if info == nil || strings.TrimSpace(info.URL) == "" {
		return nil, fmt.Errorf("no live daemon")
	}
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	body, err := json.Marshal(payload)
	if err != nil {
		return nil, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, strings.TrimRight(info.URL, "/")+"/v1/tools/"+tool, strings.NewReader(string(body)))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	if tok := strings.TrimSpace(info.AuthToken); tok != "" {
		req.Header.Set("Authorization", "Bearer "+tok)
	}
	if client != "" && client != "auto" {
		req.Header.Set("X-Nektar-Client", client)
	}
	resp, err := (&http.Client{Timeout: timeout}).Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, fmt.Errorf("HTTP %d", resp.StatusCode)
	}
	var out any
	if err := json.NewDecoder(io.LimitReader(resp.Body, 2<<20)).Decode(&out); err != nil {
		return nil, err
	}
	return out, nil
}

func cmdHookSessionStart(dataDir, client string, verbose bool) error {
	if client == "auto" {
		client = "claude"
	}
	if info, ok := detectDaemon(dataDir, ""); ok {
		if out, err := callLiveHookTool(info, client, "recall", map[string]any{"limit": 8}, 2*time.Second); err == nil {
			if txt := formatHookMemoryBullets("nektar session-start memory", out); txt != "" {
				fmt.Print(txt)
			}
			return nil
		}
	}
	dir := strings.TrimSpace(dataDir)
	if dir == "" {
		dir = defaultDataDir()
	}
	releaseLock, lockErr := acquireInstanceLock(dir, "hook-session-start")
	if lockErr != nil {
		if verbose {
			fmt.Fprintf(os.Stderr, "[nektar session-start] skipped offline fallback (daemon lock busy): %v\n", lockErr)
		}
		return nil
	}
	defer releaseLock()
	ctx := context.Background()
	rt, err := openRuntime(ctx, "", dataDir, DefaultLocalPort)
	if err != nil {
		if verbose {
			fmt.Fprintf(os.Stderr, "[nektar session-start] offline open skipped: %v\n", err)
		}
		return nil
	}
	defer rt.closeFn()
	_, _ = rt.mem.EnsureWelcome(ctx)
	shards, items, _ := rt.mem.RecallAllShards(ctx, memory.RecallInput{Limit: 8, AllowUnanchoredDraft: true})
	if txt := formatHookMemoryBullets("nektar session-start memory", map[string]any{"shards": shards, "items": items}); txt != "" {
		fmt.Print(txt)
	}
	return nil
}

func formatClientHealthLabel(c dock.ClientStatus) string {
	switch c.Health {
	case "verified":
		return "live"
	case "configured":
		if c.RequiresRestart {
			return "restart app"
		}
		return "configured"
	case "skill_only":
		return "skill only"
	case "needs_repair":
		return "needs repair"
	default:
		return c.Health
	}
}

func cmdDockStatus(args []string) error {
	fs := flag.NewFlagSet("dock status", flag.ContinueOnError)
	asJSON := fs.Bool("json", false, "Emit machine-readable JSON output")
	dataDir := fs.String("data-dir", "", "Data directory override")
	netName := fs.String("network", "", "Network override")
	if err := fs.Parse(args); err != nil {
		return err
	}
	home, _ := os.UserHomeDir()
	exePath, _ := os.Executable()
	var clients []dock.ClientStatus
	if info, ok := detectDaemon(*dataDir, *netName); ok && info != nil {
		if raw, err := callLiveAPI(info, http.MethodGet, "/v1/dock/detect", nil); err == nil {
			b, _ := json.Marshal(raw)
			var parsed struct {
				Clients []dock.ClientStatus `json:"clients"`
			}
			if json.Unmarshal(b, &parsed) == nil && len(parsed.Clients) > 0 {
				clients = parsed.Clients
			}
		}
	}
	if len(clients) == 0 {
		clients = dock.DetectAllWithOptions(dock.DetectOptions{
			Home:         home,
			ExpectedExe:  exePath,
			CheckMarket:  envMarketEnabled(),
			ExpectMarket: envMarketEnabled(),
		})
	}
	if *asJSON {
		return printJSON(map[string]any{"clients": clients})
	}
	fmt.Printf("%-18s %-14s %-16s %s\n", "CLIENT", "HEALTH", "LAST ACTIVE", "ISSUES / NOTES")
	for _, c := range clients {
		if !c.Detected && !c.Docked && c.Health != "skill_only" {
			continue
		}
		last := "—"
		if c.LastSeenAt > 0 {
			ago := time.Since(time.UnixMilli(c.LastSeenAt)).Truncate(time.Second)
			if c.LastTool != "" {
				last = fmt.Sprintf("%s ago (%s)", ago, c.LastTool)
			} else {
				last = fmt.Sprintf("%s ago", ago)
			}
		}
		note := ""
		switch {
		case len(c.Issues) > 0:
			note = strings.Join(c.Issues, "; ")
		case c.Health == "skill_only" && c.Note != "":
			note = c.Note
		case c.PluginManaged:
			note = "MCP + plugin hooks"
		case c.HooksEnabled != nil && *c.HooksEnabled:
			note = "MCP + hooks"
		case c.HooksEnabled != nil:
			note = "MCP only"
		}
		fmt.Printf("%-18s %-14s %-16s %s\n", c.Label, formatClientHealthLabel(c), last, note)
	}
	return nil
}

func hookPrefetchTimeout() time.Duration {
	if raw := strings.TrimSpace(os.Getenv("NEKTAR_HOOK_PREFETCH_TIMEOUT_MS")); raw != "" {
		if ms, err := strconv.Atoi(raw); err == nil && ms >= 50 && ms <= 5000 {
			return time.Duration(ms) * time.Millisecond
		}
	}
	return 250 * time.Millisecond
}

func runHookPrefetchBytes(dataDir, explicitClient string, stdinBytes []byte, verbose bool, out io.Writer) error {
	client := detectHookClient(explicitClient, stdinBytes)
	var payload struct {
		Prompt string `json:"prompt"`
		Query  string `json:"query"`
	}
	_ = json.Unmarshal(stdinBytes, &payload)
	q := strings.TrimSpace(payload.Prompt)
	if q == "" {
		q = strings.TrimSpace(payload.Query)
	}
	if q == "" {
		q = strings.TrimSpace(string(stdinBytes))
	}
	if info, ok := detectDaemon(dataDir, ""); ok {
		res, err := callLiveHookTool(info, client, "recall", map[string]any{"query": q, "limit": 6}, hookPrefetchTimeout())
		if client == "cursor" {
			// Cursor beforeSubmitPrompt strictly requires JSON {"continue": true} on stdout.
			_, _ = io.WriteString(out, `{"continue":true}`+"\n")
			return nil
		}
		if err == nil {
			if txt := formatHookMemoryBullets("nektar prefetch", res); txt != "" {
				_, _ = io.WriteString(out, txt)
			}
		}
		return nil
	}
	if client == "cursor" {
		_, _ = io.WriteString(out, `{"continue":true}`+"\n")
		return nil
	}
	if !runOfflineHookPrefetch(dataDir, q, out) && verbose {
		fmt.Fprintln(os.Stderr, "[nektar prefetch] no running daemon — start `nektar up`")
	}
	return nil
}

func cmdHookPrefetch(dataDir, client string, verbose bool) error {
	stdinBytes, _ := io.ReadAll(io.LimitReader(os.Stdin, 256*1024))
	return runHookPrefetchBytes(dataDir, client, stdinBytes, verbose, os.Stdout)
}

func runOfflineHookPrefetch(dataDir, query string, out io.Writer) bool {
	dir := strings.TrimSpace(dataDir)
	if dir == "" {
		dir = defaultDataDir()
	}
	if _, sErr := os.Stat(dir + string(os.PathSeparator) + "nektar.sqlite"); sErr != nil {
		return false
	}
	releaseLock, lockErr := acquireInstanceLock(dir, "hook-prefetch")
	if lockErr != nil {
		return false
	}
	defer releaseLock()
	ctx := context.Background()
	rt, rErr := openRuntime(ctx, "", dataDir, DefaultLocalPort)
	if rErr != nil {
		return true
	}
	shards, items, _ := rt.mem.RecallAllShards(ctx, memory.RecallInput{Query: query, Limit: 6, AllowUnanchoredDraft: true})
	rt.closeFn()
	if txt := formatHookMemoryBullets("nektar prefetch", map[string]any{"shards": shards, "items": items}); txt != "" {
		_, _ = io.WriteString(out, txt)
	}
	return true
}

func extractUniqueReceipts(text string) []string {
	rawTokens := receiptRe.FindAllString(text, -1)
	if len(rawTokens) == 0 {
		return nil
	}
	seen := make(map[string]bool, len(rawTokens))
	tokens := make([]string, 0, len(rawTokens))
	for _, t := range rawTokens {
		if !seen[t] {
			seen[t] = true
			tokens = append(tokens, t)
		}
	}
	return tokens
}

func verifyHookReceiptToken(tok, dataDir, client string, info *server.DaemonInfo, live bool) (any, string) {
	var res any
	var vErr error
	if live {
		res, vErr = callLiveHookTool(info, client, "verifyReceipt", map[string]any{"token": tok}, 5*time.Second)
	} else {
		ctx := context.Background()
		rt, rErr := openRuntime(ctx, "", dataDir, DefaultLocalPort)
		if rErr != nil {
			vErr = fmt.Errorf("open runtime: %w", rErr)
		} else {
			res, vErr = rt.mem.VerifyReceipt(ctx, tok)
			rt.closeFn()
		}
	}
	if vErr != nil {
		return nil, fmt.Sprintf("%s: verification error (%v)", tok, vErr)
	}
	if res == nil {
		return nil, fmt.Sprintf("%s: empty verification response", tok)
	}
	b, mErr := json.Marshal(res)
	if mErr != nil {
		return res, fmt.Sprintf("%s: marshal verification response: %v", tok, mErr)
	}
	var v struct {
		OK      bool   `json:"ok"`
		Verdict string `json:"verdict"`
		Reason  string `json:"reason"`
	}
	if uErr := json.Unmarshal(b, &v); uErr != nil {
		return res, fmt.Sprintf("%s: invalid verification payload (%v)", tok, uErr)
	}
	if !v.OK || v.Verdict == "red" {
		reason := v.Reason
		if reason == "" {
			reason = "verdict=" + v.Verdict
		}
		return res, fmt.Sprintf("%s: %s", tok, reason)
	}
	return res, ""
}

// readLastAssistantTranscriptText reads the tail of a Claude Code JSONL transcript file
// and returns the text of the final assistant message (if any).
func readLastAssistantTranscriptText(transcriptPath string) string {
	p := strings.TrimSpace(transcriptPath)
	if p == "" {
		return ""
	}
	f, err := os.Open(p)
	if err != nil {
		return ""
	}
	defer f.Close()
	const maxRead = 512 * 1024
	if st, sErr := f.Stat(); sErr == nil && st.Size() > maxRead {
		_, _ = f.Seek(st.Size()-maxRead, io.SeekStart)
	}
	raw, err := io.ReadAll(io.LimitReader(f, maxRead))
	if err != nil || len(raw) == 0 {
		return ""
	}
	lines := strings.Split(string(raw), "\n")
	for i := len(lines) - 1; i >= 0; i-- {
		ln := strings.TrimSpace(lines[i])
		if ln == "" {
			continue
		}
		var entry struct {
			Type    string `json:"type"`
			Role    string `json:"role"`
			Content any    `json:"content"`
			Message *struct {
				Role    string `json:"role"`
				Content any    `json:"content"`
			} `json:"message"`
		}
		if json.Unmarshal([]byte(ln), &entry) != nil {
			continue
		}
		isAssistant := strings.EqualFold(entry.Type, "assistant") || strings.EqualFold(entry.Role, "assistant")
		content := entry.Content
		if entry.Message != nil {
			if strings.EqualFold(entry.Message.Role, "assistant") {
				isAssistant = true
			}
			if entry.Message.Content != nil {
				content = entry.Message.Content
			}
		}
		if !isAssistant || content == nil {
			continue
		}
		if b, mErr := json.Marshal(content); mErr == nil {
			return string(b)
		}
	}
	return ""
}

type hookVerifyInput struct {
	DataDir    string
	Client     string
	CodexMode  bool
	StdinBytes []byte
	ExtraArgs  []string
	Stdout     io.Writer
	Stderr     io.Writer
}

func cmdHookVerifyReceipt(dataDir, client string, codexMode bool, extraArgs []string) error {
	stdinBytes, _ := io.ReadAll(io.LimitReader(os.Stdin, 512*1024))
	return runHookVerifyReceipt(hookVerifyInput{
		DataDir:    dataDir,
		Client:     client,
		CodexMode:  codexMode,
		StdinBytes: stdinBytes,
		ExtraArgs:  extraArgs,
		Stdout:     os.Stdout,
		Stderr:     os.Stderr,
	})
}

func runHookVerifyReceipt(in hookVerifyInput) error {
	client := detectHookClient(in.Client, in.StdinBytes)
	codexOut := in.CodexMode || client == "codex"
	var hookEnv struct {
		StopHookActive       bool   `json:"stop_hook_active"`
		LastAssistantMessage string `json:"last_assistant_message"`
		Response             string `json:"response"`
		AssistantResponse    string `json:"assistant_response"`
		LLMResponse          string `json:"llm_response"`
		TranscriptPath       string `json:"transcript_path"`
	}
	if json.Unmarshal(in.StdinBytes, &hookEnv) == nil && hookEnv.StopHookActive {
		return nil
	}
	text := firstNonEmptyString(hookEnv.LastAssistantMessage, hookEnv.Response, hookEnv.AssistantResponse, hookEnv.LLMResponse)
	if text == "" {
		text = string(in.StdinBytes)
	}
	if len(in.ExtraArgs) > 0 {
		text += " " + strings.Join(in.ExtraArgs, " ")
	}
	tokens := extractUniqueReceipts(text)
	if len(tokens) == 0 && strings.TrimSpace(hookEnv.TranscriptPath) != "" {
		if lastMsg := readLastAssistantTranscriptText(hookEnv.TranscriptPath); lastMsg != "" {
			tokens = extractUniqueReceipts(lastMsg)
		}
	}
	if len(tokens) == 0 {
		return nil
	}
	info, live := detectDaemon(in.DataDir, "")
	var failedReasons []string
	results := make([]any, 0, len(tokens))
	for _, tok := range tokens {
		res, failReason := verifyHookReceiptToken(tok, in.DataDir, client, info, live)
		if res != nil {
			results = append(results, res)
		}
		if failReason != "" {
			failedReasons = append(failedReasons, failReason)
		}
	}
	if len(failedReasons) > 0 {
		msg := "nektar receipt verification failed: " + strings.Join(failedReasons, "; ")
		switch {
		case client == "cursor":
			// Cursor afterAgentResponse is observational; log to stderr without corrupting stdout.
			fmt.Fprintf(in.Stderr, "[nektar cursor] %s\n", msg)
			return nil
		case codexOut:
			fmt.Fprintln(in.Stderr, msg)
			return fmt.Errorf("%s", msg)
		default:
			b, _ := json.Marshal(map[string]any{
				"decision": "block",
				"reason":   "Nektar receipt verification failed: " + strings.Join(failedReasons, "; ") + " — re-ground via groundedAnswer or state answer is ungrounded.",
			})
			_, _ = io.WriteString(in.Stdout, string(b)+"\n")
			return nil
		}
	}
	if codexOut {
		b, _ := json.Marshal(map[string]any{"verified": results})
		_, _ = io.WriteString(in.Stdout, string(b)+"\n")
	}
	return nil
}

func firstNonEmptyString(vals ...string) string {
	for _, v := range vals {
		if s := strings.TrimSpace(v); s != "" {
			return s
		}
	}
	return ""
}

func parseHookOutcomeStdin(explicitExit bool, code int, outNote, client string) (int, string, string) {
	st, err := os.Stdin.Stat()
	if err != nil || (st.Mode()&os.ModeCharDevice) != 0 {
		return code, outNote, client
	}
	raw, rErr := io.ReadAll(io.LimitReader(os.Stdin, 256*1024))
	if rErr != nil || len(raw) == 0 {
		return code, outNote, client
	}
	client = detectHookClient(client, raw)
	var hookPayload struct {
		ExitCode     *int   `json:"exitCode"`
		ExitCodeSnk  *int   `json:"exit_code"`
		Status       string `json:"status"`
		ToolName     string `json:"tool_name"`
		ToolResponse struct {
			ExitCode *int `json:"exit_code"`
			IsError  bool `json:"is_error"`
		} `json:"tool_response"`
	}
	if json.Unmarshal(raw, &hookPayload) != nil {
		return code, outNote, client
	}
	if !explicitExit {
		switch {
		case hookPayload.ExitCode != nil:
			code = *hookPayload.ExitCode
		case hookPayload.ExitCodeSnk != nil:
			code = *hookPayload.ExitCodeSnk
		case hookPayload.ToolResponse.ExitCode != nil:
			code = *hookPayload.ToolResponse.ExitCode
		case hookPayload.ToolResponse.IsError,
			strings.EqualFold(hookPayload.Status, "error"),
			strings.EqualFold(hookPayload.Status, "failed"):
			code = 1
		}
	}
	if outNote == "" && hookPayload.ToolName != "" {
		outNote = "hook:" + hookPayload.ToolName
	}
	return code, outNote, client
}

func cmdHookOutcome(dataDir, client string, verbose bool, extraArgs []string) error {
	ofs := flag.NewFlagSet("hook outcome", flag.ContinueOnError)
	exitCode := ofs.Int("exit-code", 0, "Task/test exit code (0 = success, non-zero = failure)")
	dealID := ofs.String("deal-id", "", "Optional settled deal ID (defaults to latest session-consumed buyer deal)")
	note := ofs.String("note", "", "Optional short note describing outcome")
	oDataDir := ofs.String("data-dir", dataDir, "Data directory override")
	_ = ofs.Parse(extraArgs)

	explicitExit := false
	ofs.Visit(func(f *flag.Flag) {
		if f.Name == "exit-code" {
			explicitExit = true
		}
	})
	code, outNote, client := parseHookOutcomeStdin(explicitExit, *exitCode, strings.TrimSpace(*note), client)

	info, live := detectDaemon(*oDataDir, "")
	if !live || info == nil {
		return nil
	}
	out, err := callLiveAPI(info, http.MethodPost, "/v1/reputation/outcome", map[string]any{
		"dealId":   strings.TrimSpace(*dealID),
		"exitCode": code,
		"note":     outNote,
	})
	if err != nil {
		if verbose {
			fmt.Fprintf(os.Stderr, "[nektar hook outcome] %v\n", err)
		}
		return nil
	}
	if client == "cursor" {
		return nil
	}
	return printJSON(out)
}

// formatHookMemoryBullets renders recalled fragments as compact, model-friendly `[shard:seq]` bullet lines
// (matching Hermes/OpenClaw ambient context framing) instead of dumping raw JSON blobs into prompt context.
func formatHookMemoryBullets(header string, raw any) string {
	b, err := json.Marshal(raw)
	if err != nil {
		return ""
	}
	var parsed struct {
		Items []struct {
			Shard string `json:"shard"`
			Seq   int64  `json:"seq"`
			Text  string `json:"text"`
		} `json:"items"`
	}
	if json.Unmarshal(b, &parsed) != nil || len(parsed.Items) == 0 {
		return ""
	}
	var sb strings.Builder
	fmt.Fprintf(&sb, "[%s — verified memory; recorded != true]\n", header)
	for _, it := range parsed.Items {
		txt := strings.Join(strings.Fields(strings.TrimSpace(it.Text)), " ")
		if len(txt) > 220 {
			txt = txt[:220] + "..."
		}
		if txt == "" {
			continue
		}
		fmt.Fprintf(&sb, "- [%s:%d] %s\n", it.Shard, it.Seq, txt)
	}
	return sb.String()
}
