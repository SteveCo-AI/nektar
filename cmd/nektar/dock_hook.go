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
		}
	}
	fs := flag.NewFlagSet("dock", flag.ContinueOnError)
	target := fs.String("client", "auto", "Target client(s): auto|claude|claude-desktop|antigravity|openai|cursor|windsurf|vscode|zed|cline|roo-code|continue|opencode|gemini|goose|codex|hermes|openclaw|open-webui|postman|proxy")
	dry := fs.Bool("dry", false, "Preview changes without writing files")
	dryRun := fs.Bool("dry-run", false, "Alias for -dry")
	uninstall := fs.Bool("uninstall", false, "Remove Nektar entries cleanly while leaving sibling configs untouched")
	urlFlag := fs.String("url", "", "Override daemon HTTP base URL")
	tokFlag := fs.String("token", "", "Override bearer token")
	shardFlag := fs.String("shard", "", "Optional default shard hint for L0 proxy")
	asJSON := fs.Bool("json", false, "Machine-readable JSON output")
	dataDir := fs.String("data-dir", "", "Data directory override")
	netName := fs.String("network", "", "Network override")
	enableMarket := fs.Bool("enable-market", envMarketEnabled(), "Pass --enable-market to docked MCP entries to expose experimental market/box tools")
	posArgs, err := parseInterspersedFlags(fs, args)
	if err != nil {
		return err
	}

	var targets []string
	if len(posArgs) > 0 {
		for _, a := range posArgs {
			targets = append(targets, strings.ToLower(strings.TrimSpace(a)))
		}
	} else {
		targets = []string{strings.ToLower(strings.TrimSpace(*target))}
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
	results := dock.Apply(dock.Options{
		Home:         home,
		ExePath:      exePath,
		LiveURL:      liveURL,
		Token:        tok,
		EnableMarket: *enableMarket,
		Dry:          dryMode,
		Uninstall:    *uninstall,
	}, targets)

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
Zero-Code LLM Memory Proxy (works with ANY OpenAI/Anthropic agent):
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
		return
	}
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
			default:
				state = "docked ✓"
			}
		}
		fmt.Printf("  [%-14s] %-16s (%s)\n", tierDisplayName(r.Level), r.Label, state)
		for _, n := range r.Notes {
			fmt.Printf("                    %s\n", n)
		}
	}
}

func printDockProbe(probe map[string]any) {
	switch {
	case probe != nil && probe["ok"] == true:
		fmt.Printf("\nLive probe: ✓ PASS — recalled %v fragment(s) in %vms (shards=%v)\n", probe["count"], probe["ttfcMs"], probe["shards"])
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
		fmt.Println("\nLive probe: • daemon not running yet — start with `nektar up` (or `nektar up --network main --confirm I_UNDERSTAND`)")
	}
}

var receiptRe = regexp.MustCompile(`nektarr1\.[a-zA-Z0-9_-]{20,}`)

// cmdHook provides native zero-Node.js Claude Code / Codex hooks:
//   - `nektar hook session-start`: prints verified memory summary to stdout
//   - `nektar hook prefetch`: reads user prompt from stdin, recalls matching fragments
//   - `nektar hook verify-receipt [--codex]`: extracts any nektarr1.* token and blocks once on invalid/red receipts
func cmdHook(args []string) error {
	if len(args) == 0 || isHelpArg(args[0]) {
		fmt.Println("usage: nektar dock hook [session-start | prefetch | verify-receipt | outcome]")
		return nil
	}
	sub := args[0]
	fs := flag.NewFlagSet("hook", flag.ContinueOnError)
	dataDir := fs.String("data-dir", "", "Data directory override")
	codexMode := fs.Bool("codex", false, "Codex CLI notify hook formatting")
	verbose := fs.Bool("verbose", false, "Log hook diagnostics to stderr")
	if err := fs.Parse(args[1:]); err != nil {
		return err
	}

	switch sub {
	case "session-start":
		return cmdHookSessionStart(*dataDir, *verbose)
	case "prefetch":
		return cmdHookPrefetch(*dataDir, *verbose)
	case "verify-receipt":
		return cmdHookVerifyReceipt(*dataDir, *codexMode, fs.Args())
	case "outcome":
		return cmdHookOutcome(*dataDir, *verbose, fs.Args())
	default:
		return fmt.Errorf("unknown hook subcommand %q (use session-start, prefetch, verify-receipt, or outcome)", sub)
	}
}

func cmdHookSessionStart(dataDir string, verbose bool) error {
	if info, ok := detectDaemon(dataDir, ""); ok {
		if out, err := callLiveTool(info, "recall", map[string]any{"limit": 8}); err == nil {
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

func cmdHookPrefetch(dataDir string, verbose bool) error {
	stdinBytes, _ := io.ReadAll(io.LimitReader(os.Stdin, 256*1024))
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
		if out, err := callLiveTool(info, "recall", map[string]any{"query": q, "limit": 6}); err == nil {
			if txt := formatHookMemoryBullets("nektar prefetch", out); txt != "" {
				fmt.Print(txt)
			}
		}
		return nil
	}
	if !runOfflineHookPrefetch(dataDir, q) && verbose {
		fmt.Fprintln(os.Stderr, "[nektar prefetch] no running daemon — start `nektar up`")
	}
	return nil
}

func runOfflineHookPrefetch(dataDir, query string) bool {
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
		fmt.Print(txt)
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

func verifyHookReceiptToken(tok, dataDir string, info *server.DaemonInfo, live bool) (any, string) {
	var res any
	var vErr error
	if live {
		res, vErr = callLiveTool(info, "verifyReceipt", map[string]any{"token": tok})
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

func cmdHookVerifyReceipt(dataDir string, codexMode bool, extraArgs []string) error {
	stdinBytes, _ := io.ReadAll(io.LimitReader(os.Stdin, 512*1024))
	var hookEnv struct {
		StopHookActive       bool   `json:"stop_hook_active"`
		LastAssistantMessage string `json:"last_assistant_message"`
		TranscriptPath       string `json:"transcript_path"`
	}
	if json.Unmarshal(stdinBytes, &hookEnv) == nil && hookEnv.StopHookActive {
		return nil
	}
	text := strings.TrimSpace(hookEnv.LastAssistantMessage)
	if text == "" {
		text = string(stdinBytes)
	}
	if len(extraArgs) > 0 {
		text += " " + strings.Join(extraArgs, " ")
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
	info, live := detectDaemon(dataDir, "")
	var failedReasons []string
	results := make([]any, 0, len(tokens))
	for _, tok := range tokens {
		res, failReason := verifyHookReceiptToken(tok, dataDir, info, live)
		if res != nil {
			results = append(results, res)
		}
		if failReason != "" {
			failedReasons = append(failedReasons, failReason)
		}
	}
	if len(failedReasons) > 0 {
		if !codexMode {
			return printJSON(map[string]any{
				"decision": "block",
				"reason":   "Nektar receipt verification failed: " + strings.Join(failedReasons, "; ") + " — re-ground via groundedAnswer or state answer is ungrounded.",
			})
		}
		return fmt.Errorf("nektar receipt verification failed: %s", strings.Join(failedReasons, "; "))
	}
	if codexMode {
		return printJSON(map[string]any{"verified": results})
	}
	// Claude Code Stop hooks approve silently on exit 0 with empty stdout.
	return nil
}

func cmdHookOutcome(dataDir string, verbose bool, extraArgs []string) error {
	ofs := flag.NewFlagSet("hook outcome", flag.ExitOnError)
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
	code := *exitCode
	outNote := strings.TrimSpace(*note)
	// Parse Claude Code PostToolUse / Cursor stop JSON hook payloads from non-TTY stdin if present.
	if st, err := os.Stdin.Stat(); err == nil && (st.Mode()&os.ModeCharDevice) == 0 {
		if raw, rErr := io.ReadAll(io.LimitReader(os.Stdin, 256*1024)); rErr == nil && len(raw) > 0 {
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
			if json.Unmarshal(raw, &hookPayload) == nil {
				if !explicitExit {
					switch {
					case hookPayload.ExitCode != nil:
						code = *hookPayload.ExitCode
					case hookPayload.ExitCodeSnk != nil:
						code = *hookPayload.ExitCodeSnk
					case hookPayload.ToolResponse.ExitCode != nil:
						code = *hookPayload.ToolResponse.ExitCode
					case hookPayload.ToolResponse.IsError:
						code = 1
					case strings.EqualFold(hookPayload.Status, "error") || strings.EqualFold(hookPayload.Status, "failed"):
						code = 1
					}
				}
				if outNote == "" && hookPayload.ToolName != "" {
					outNote = "hook:" + hookPayload.ToolName
				}
			}
		}
	}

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
