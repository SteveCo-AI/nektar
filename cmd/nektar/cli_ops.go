package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"time"

	"github.com/lightwebinc/bcommon/sanitize"
	"github.com/lightwebinc/bcommon/termsafe"

	"github.com/kryptokrates/nektar/internal/buildinfo"
	"github.com/kryptokrates/nektar/internal/core"
	"github.com/kryptokrates/nektar/internal/market"
	"github.com/kryptokrates/nektar/internal/server"
)

func callLiveAPI(info *server.DaemonInfo, method, path string, body any) (any, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	return callLiveAPIWithContext(ctx, info, method, path, body)
}

func callLiveAPIWithContext(ctx context.Context, info *server.DaemonInfo, method, path string, body any) (any, error) {
	if info == nil || !core.IsLoopbackEndpointURL(info.URL) {
		return nil, fmt.Errorf("refusing non-loopback daemon URL in daemon.json")
	}
	if _, hasDeadline := ctx.Deadline(); !hasDeadline {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, 20*time.Second)
		defer cancel()
	}
	var rdr io.Reader
	if body != nil {
		b, _ := json.Marshal(body)
		rdr = bytes.NewReader(b)
	}
	req, err := http.NewRequestWithContext(ctx, method, strings.TrimRight(info.URL, "/")+path, rdr)
	if err != nil {
		return nil, err
	}
	req.Header.Set("X-Nektar-Client-Version", buildinfo.CleanVersion())
	req.Header.Set("X-Nektar-Protocol-Version", fmt.Sprintf("%d", buildinfo.APIProtocolVersion))
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	tok := info.AuthToken
	if tok == "" {
		tok = info.Token
	}
	if opTok := strings.TrimSpace(os.Getenv("NEKTAR_OPERATOR_TOKEN")); opTok != "" {
		tok = opTok
	} else if rawOp, rErr := os.ReadFile(filepath.Join(info.DataDir, "operator-token")); rErr == nil {
		if s := strings.TrimSpace(string(rawOp)); s != "" {
			tok = s
		}
	}
	if tok != "" {
		req.Header.Set("Authorization", "Bearer "+tok)
	}
	resp, err := (&http.Client{}).Do(req) //nolint:gosec // info.URL is verified loopback by core.IsLoopbackEndpointURL above
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
	if resp.StatusCode >= 300 {
		skewHint := ""
		if info.Version != "" && info.Version != buildinfo.CleanVersion() {
			skewHint = fmt.Sprintf(" (running daemon is v%s while CLI is v%s — run `nektar down && nektar up`)", info.Version, buildinfo.CleanVersion())
		}
		var errBody struct {
			Error string `json:"error"`
		}
		if json.Unmarshal(raw, &errBody) == nil && strings.TrimSpace(errBody.Error) != "" {
			return nil, fmt.Errorf("%s%s", strings.TrimSpace(errBody.Error), skewHint)
		}
		return nil, fmt.Errorf("daemon HTTP %d%s: %s", resp.StatusCode, skewHint, strings.TrimSpace(string(raw)))
	}
	var out any
	_ = json.Unmarshal(raw, &out)
	return out, nil
}

func defaultToolTimeout(tool string) time.Duration {
	switch tool {
	case "buyCapsule", "want", "callBox", "runPipeline", "proveZK", "importCapsule", "ingest":
		return 5 * time.Minute
	case "sellCapsule", "sell", "anchor", "publishBox", "peers", "handle":
		return 60 * time.Second
	default:
		return 20 * time.Second
	}
}

func callLiveToolWithTimeout(info *server.DaemonInfo, tool string, args any, timeout time.Duration) (any, error) {
	if timeout <= 0 {
		timeout = defaultToolTimeout(tool)
	}
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	return callLiveAPIWithContext(ctx, info, http.MethodPost, "/v1/tools/"+tool, args)
}

func callLiveTool(info *server.DaemonInfo, tool string, args any) (any, error) {
	return callLiveToolWithTimeout(info, tool, args, defaultToolTimeout(tool))
}

func cmdDoctor(args []string) error {
	fs := flag.NewFlagSet("doctor", flag.ContinueOnError)
	dataDir := fs.String("data-dir", "", "Data directory override")
	netName := fs.String("network", "", "Network override (testnet|main|memory)")
	mainnetFlag := fs.Bool("mainnet", false, "Run strict Mainnet pre-flight checks (ACLs, disk, backups, SpendGuard, SPV, ARC)")
	hubFlag := fs.Bool("hub", false, "Include public LightBSV Overlay Hub pre-flight checks (TLS origin, GASP lag, disk)")
	strictFlag := fs.Bool("strict", false, "Fail with exit code 1 on any WARN (amber) in addition to FAIL (red)")
	asJSON := fs.Bool("json", false, "Machine-readable JSON output")
	if err := fs.Parse(args); err != nil {
		return err
	}

	if *mainnetFlag && strings.TrimSpace(*netName) == "" {
		*netName = "main"
	}
	toolIn := server.DoctorToolInput{
		Mainnet: *mainnetFlag,
		Hub:     *hubFlag,
		Strict:  *strictFlag,
	}
	checkDoctorExit := func(raw any) error {
		m, ok := raw.(map[string]any)
		if !ok {
			return nil
		}
		verdict, _ := m["verdict"].(string)
		if verdict == "red" {
			return fmt.Errorf("doctor pre-flight FAIL (verdict=red)")
		}
		if *strictFlag && verdict != "green" {
			return fmt.Errorf("doctor strict pre-flight WARN (verdict=%s)", verdict)
		}
		return nil
	}

	if info, ok := detectDaemon(*dataDir, *netName); ok {
		out, err := callLiveTool(info, "doctor", toolIn)
		if err == nil {
			redacted := *info
			redacted.AuthToken = ""
			redacted.Token = ""
			if *asJSON {
				_ = printJSON(map[string]any{"daemon": &redacted, "diagnosis": out})
			} else {
				printDoctorHuman(&redacted, out)
			}
			return checkDoctorExit(out)
		}
	}
	effectiveNet := strings.TrimSpace(*netName)
	if effectiveNet == "" {
		effectiveNet = envOr("NEKTAR_NETWORK", "testnet")
	}
	dir := strings.TrimSpace(*dataDir)
	if dir == "" {
		dir = defaultDataDirForNetwork(effectiveNet)
	}
	dbPath := filepath.Join(dir, "nektar.sqlite")
	if effectiveNet != "memory" {
		if _, err := os.Stat(dbPath); os.IsNotExist(err) {
			v := "amber"
			tl := "WARN"
			if *mainnetFlag {
				v = "red"
				tl = "FAIL"
			}
			uninit := map[string]any{
				"ok":           false,
				"verdict":      v,
				"trafficLight": tl,
				"running":      false,
				"network":      effectiveNet,
				"dataDir":      dir,
				"checks":       []map[string]string{{"name": "daemon", "status": v, "detail": fmt.Sprintf("no running daemon and no database yet at %s", dir)}},
				"nextSteps":    []string{"Start your node with `nektar up` (or `nektar up --mainnet --confirm I_UNDERSTAND`)"},
			}
			if *asJSON {
				_ = printJSON(uninit)
			} else {
				printDoctorHuman(nil, uninit)
			}
			return checkDoctorExit(uninit)
		}
	}
	ctx := context.Background()
	rt, err := openRuntime(ctx, *netName, *dataDir, DefaultLocalPort)
	if err != nil {
		return err
	}
	defer rt.closeFn()
	tb := server.NewToolbox(rt.mem, rt.mkt, nil, rt.disc, nil, "operator")
	diag, err := tb.ExecDoctorWithInput(ctx, toolIn)
	if err != nil {
		return err
	}
	if *asJSON {
		_ = printJSON(diag)
	} else {
		printDoctorHuman(nil, diag)
	}
	return checkDoctorExit(diag)
}

func doctorStatusLabel(st string) string {
	switch strings.ToLower(strings.TrimSpace(st)) {
	case "green":
		return "PASS"
	case "amber":
		return "WARN"
	case "red":
		return "FAIL"
	default:
		return strings.ToUpper(st)
	}
}

func printDoctorHuman(daemon *server.DaemonInfo, raw any) {
	m, ok := raw.(map[string]any)
	if !ok {
		_ = printJSON(raw)
		return
	}
	verdict, _ := m["verdict"].(string)
	if verdict == "" {
		verdict = "unknown"
	}
	tl := doctorStatusLabel(verdict)
	netName, _ := m["network"].(string)
	var b strings.Builder
	if daemon != nil {
		fmt.Fprintf(&b, "nektar doctor [%s/%s] — daemon UP at %s (%s · pid %d)\n", tl, strings.ToUpper(verdict), daemon.URL, daemon.Network, daemon.PID)
	} else {
		fmt.Fprintf(&b, "nektar doctor [%s/%s] — daemon STOPPED (offline check · %s)\n", tl, strings.ToUpper(verdict), netName)
	}
	if checks, ok := m["checks"].([]any); ok {
		for _, c := range checks {
			cm, _ := c.(map[string]any)
			st := doctorStatusLabel(fmt.Sprint(cm["status"]))
			fmt.Fprintf(&b, "  [%-4s] %-22s %s\n", st, fmt.Sprint(cm["name"]), fmt.Sprint(cm["detail"]))
		}
	} else if checks, ok := m["checks"].([]server.DoctorCheck); ok {
		for _, c := range checks {
			fmt.Fprintf(&b, "  [%-4s] %-22s %s\n", doctorStatusLabel(c.Status), c.Name, c.Detail)
		}
	} else if checks, ok := m["checks"].([]map[string]string); ok {
		for _, c := range checks {
			fmt.Fprintf(&b, "  [%-4s] %-22s %s\n", doctorStatusLabel(c["status"]), c["name"], c["detail"])
		}
	}
	if steps, ok := m["nextSteps"].([]any); ok && len(steps) > 0 {
		b.WriteString("\nNext:\n")
		for _, s := range steps {
			fmt.Fprintf(&b, "  • %s\n", fmt.Sprint(s))
		}
	} else if steps, ok := m["nextSteps"].([]string); ok && len(steps) > 0 {
		b.WriteString("\nNext:\n")
		for _, s := range steps {
			fmt.Fprintf(&b, "  • %s\n", s)
		}
	}
	fmt.Print(formatConsoleText(b.String()))
}

func cmdPeers(args []string) error {
	if len(args) > 0 && (args[0] == "join" || args[0] == "leave") {
		return cmdPeersJoinLeave(args[0], args[1:])
	}

	fs := flag.NewFlagSet("peers", flag.ExitOnError)
	dataDir := fs.String("data-dir", "", "Data directory override")
	asJSON := fs.Bool("json", false, "Machine-readable JSON output")
	_ = fs.Parse(args)
	var raw any
	if info, ok := detectDaemon(*dataDir, ""); ok {
		if out, err := callLiveTool(info, "peers", map[string]any{"refresh": true}); err == nil {
			raw = out
		}
	}
	if raw == nil {
		ctx := context.Background()
		rt, err := openRuntime(ctx, "", *dataDir, DefaultLocalPort)
		if err != nil {
			return err
		}
		defer rt.closeFn()
		tb := server.NewToolbox(rt.mem, rt.mkt, nil, rt.disc, nil, "operator")
		raw = tb.ExecPeers(ctx, true)
	}
	if *asJSON {
		return printJSON(raw)
	}
	printPeersHuman(raw)
	return nil
}

func cmdPeersJoinLeave(sub string, args []string) error {
	fs := flag.NewFlagSet("peers "+sub, flag.ExitOnError)
	dataDir := fs.String("data-dir", "", "Data directory override")
	asJSON := fs.Bool("json", false, "Machine-readable JSON output")
	_ = fs.Parse(args)
	if fs.NArg() == 0 {
		return fmt.Errorf("usage: nektar hub %s <domain-or-hub-url>", sub)
	}
	target := strings.TrimSpace(fs.Arg(0))
	if info, ok := detectDaemon(*dataDir, ""); ok {
		return execLivePeersJoinLeave(info, sub, target, *asJSON)
	}
	ctx := context.Background()
	rt, err := openRuntime(ctx, "", *dataDir, DefaultLocalPort)
	if err != nil {
		return err
	}
	defer rt.closeFn()
	tb := server.NewToolbox(rt.mem, rt.mkt, nil, rt.disc, nil, "operator")
	in := server.PeersToolInput{Refresh: true}
	if sub == "join" {
		in.JoinHub = target
	} else {
		in.LeaveHub = target
	}
	out, err := tb.ExecPeersWithInput(ctx, in)
	if err != nil {
		return err
	}
	if *asJSON {
		return printJSON(out)
	}
	fmt.Printf("✓ Updated Hub list (%s %s)\n", sub, target)
	return nil
}

func execLivePeersJoinLeave(info *server.DaemonInfo, sub, target string, asJSON bool) error {
	payload := map[string]any{"refresh": true}
	if sub == "join" {
		payload["joinHub"] = target
	} else {
		payload["leaveHub"] = target
	}
	out, err := callLiveTool(info, "peers", payload)
	if err != nil {
		return err
	}
	if asJSON {
		return printJSON(out)
	}
	if sub == "join" {
		if m, ok := out.(map[string]any); ok {
			fmt.Printf("✓ Joined LightBSV Hub: %v\n", m["joinedHub"])
		}
		return nil
	}
	fmt.Printf("✓ Disconnected Hub: %s\n", target)
	return nil
}

type peerHubView struct {
	URL       string   `json:"url"`
	Name      string   `json:"name"`
	Source    string   `json:"source"`
	Connected bool     `json:"connected"`
	Reachable bool     `json:"reachable"`
	LatencyMs int64    `json:"latencyMs"`
	Role      string   `json:"role"`
	FeePreset string   `json:"feePreset"`
	Topics    []string `json:"topics"`
}

func writePeersHubsSection(out *strings.Builder, hubs []peerHubView, hosts []string) {
	out.WriteString("LIGHTBSV OVERLAY HOSTS & DIRECTORY (opt-in via `nektar hub join <domain-or-origin>`)\n")
	if len(hubs) == 0 && len(hosts) == 0 {
		out.WriteString("  (no Overlay Hosts configured — run `nektar hub up` or `nektar hub join https://overlay.nektar.run`)\n")
		return
	}
	for _, h := range hubs {
		state := "discovered"
		switch {
		case h.Connected:
			state = "CONNECTED"
		case !h.Reachable:
			state = "offline"
		}
		fee := h.FeePreset
		if fee == "" {
			fee = "free"
		}
		fmt.Fprintf(out, "  [%-10s] %-26s terms=%-7s rtt=%dms  (%s)\n",
			state, h.Name, fee, h.LatencyMs, h.URL)
	}
}

func printPeersHuman(raw any) {
	b, err := json.Marshal(raw)
	if err != nil {
		_ = printJSON(raw)
		return
	}
	var doc struct {
		Hosts []string      `json:"hosts"`
		Hubs  []peerHubView `json:"hubs"`
		Peers []struct {
			Pub         string   `json:"pub"`
			Handle      string   `json:"handle"`
			IsHub       bool     `json:"isHub"`
			SellDomains []string `json:"sellDomains"`
		} `json:"peers"`
	}
	if json.Unmarshal(b, &doc) != nil {
		_ = printJSON(raw)
		return
	}
	var out strings.Builder
	writePeersHubsSection(&out, doc.Hubs, doc.Hosts)
	out.WriteString("\nVERIFIED PEERS & HANDLES\n")
	if len(doc.Peers) == 0 {
		out.WriteString("  (0 peers cached yet — publish a capsule with `nektar market sell` to announce your handle)\n")
	} else {
		for _, p := range doc.Peers {
			label := termsafe.Text(sanitize.Filter(p.Handle))
			if label == "" && len(p.Pub) >= 12 {
				label = termsafe.Text(sanitize.Filter(p.Pub[:12])) + "…"
			}
			safeDoms := make([]string, 0, len(p.SellDomains))
			for _, d := range p.SellDomains {
				safeDoms = append(safeDoms, termsafe.Text(sanitize.Filter(d)))
			}
			fmt.Fprintf(&out, "  • %-28s sell=%v hub=%v\n", label, safeDoms, p.IsHub)
		}
	}
	fmt.Print(formatConsoleText(out.String()))
}

func cmdBuy(args []string) error {
	fs := flag.NewFlagSet("buy", flag.ExitOnError)
	domains := fs.String("domains", "ops", "Comma-separated capsule domains (e.g. ops,debugging,mcp,api-quirks,bsv)")
	question := fs.String("question", "", "Capsule or runbook question to buy")
	maxSats := fs.Uint64("max", 100, "Max satoshis to pay")
	minGrade := fs.String("min-grade", "", "Minimum NMU-1 grade (S|A|B|C)")
	memFlag := fs.String("memory", "", "Target local memory to import into")
	targetShard := fs.String("shard", "", "Alias for -memory")
	noBounty := fs.Bool("no-bounty", false, "Do not auto-post a StandingOrder bounty if 0 immediate offers match")
	bountyTTL := fs.Int64("bounty-ttl", 86400, "StandingOrder bounty TTL in seconds when 0 offers match")
	requireZK := fs.Bool("zk", false, "Require seller BN254 PLONK BlindSale ZK proof before funding 1 sat")
	zkOnChain := fs.Bool("zk-onchain", false, "Require Gear 2 L1 BSV miner-verified BN254 Groth16 + BuyGated settlement")
	zkMinUnits := fs.Uint("zk-min-units", 0, "Optional minimum ZK-proven unit count")
	fromHandle := fs.String("from", "", "Optional seller LightBSV handle (<handle>@domain) to resolve & discover hubs from")
	timeout := fs.Duration("timeout", 5*time.Minute, "Maximum time to wait for deal settlement (e.g. 5m)")
	dataDir := fs.String("data-dir", "", "Data directory override")
	posArgs, err := parseInterspersedFlags(fs, args)
	if err != nil {
		return err
	}

	q := strings.TrimSpace(*question)
	if q == "" && len(posArgs) > 0 {
		q = strings.TrimSpace(strings.Join(posArgs, " "))
	}
	if q == "" {
		return errors.New("provide a question: `nektar market buy -domains ops -question \"...\"` (or `nektar market buy \"...\"`)")
	}
	postBounty := !*noBounty
	info, ok := detectDaemon(*dataDir, "")
	if !ok {
		return errors.New("no live nektar daemon found — start one with `nektar up` first")
	}
	if fh := strings.TrimSpace(*fromHandle); fh != "" {
		if resolved, rErr := callLiveTool(info, "handle", map[string]any{"action": "resolve", "handle": fh}); rErr != nil {
			return fmt.Errorf("resolve --from handle %q: %w", fh, rErr)
		} else if m, mOK := resolved.(map[string]any); mOK {
			if hosts, hOK := m["hosts"].([]any); hOK {
				for _, h := range hosts {
					if hs, sOK := h.(string); sOK && strings.TrimSpace(hs) != "" {
						_, _ = callLiveTool(info, "peers", map[string]any{"joinHub": hs})
					}
				}
			}
		}
	}
	startedAt := time.Now().Add(-2 * time.Second).Unix()
	out, err := callLiveToolWithTimeout(info, "buyCapsule", map[string]any{
		"domains":          strings.Split(*domains, ","),
		"question":         q,
		"maxSats":          *maxSats,
		"minGrade":         strings.TrimSpace(*minGrade),
		"targetShard":      firstNonEmptyCLI(*memFlag, *targetShard),
		"postBounty":       postBounty,
		"bountyTtlSeconds": *bountyTTL,
		"requireZk":        *requireZK || *zkOnChain,
		"zkOnChain":        *zkOnChain,
		"zkMinUnits":       uint32(*zkMinUnits),
	}, *timeout)
	if err != nil {
		if errors.Is(err, context.DeadlineExceeded) {
			return fmt.Errorf("%w%s", err, summarizeRecentBuyerDealAfterTimeout(info, startedAt))
		}
		return err
	}
	return printJSON(out)
}

func summarizeRecentBuyerDealAfterTimeout(info *server.DaemonInfo, sinceUnix int64) string {
	res, err := callLiveToolWithTimeout(info, "deals", map[string]any{}, 5*time.Second)
	if err != nil {
		return " (CLI wait timed out; the deal may still be settling server-side — check `nektar status` or the dashboard)"
	}
	m, ok := res.(map[string]any)
	if !ok {
		return " (CLI wait timed out; check `nektar status` or the dashboard for server-side deal progress)"
	}
	rawDeals, ok := m["deals"].([]any)
	if !ok {
		return " (CLI wait timed out; check `nektar status` or the dashboard for server-side deal progress)"
	}
	for _, item := range rawDeals {
		d, ok := item.(map[string]any)
		if !ok {
			continue
		}
		role, _ := d["role"].(string)
		if role != "buyer" {
			continue
		}
		if updatedAt, _ := d["updatedAt"].(float64); updatedAt > 0 && int64(updatedAt) < sinceUnix {
			continue
		}
		dealID, _ := d["dealId"].(string)
		status, _ := d["status"].(string)
		txid, _ := d["paymentTxId"].(string)
		if txid == "" {
			txid, _ = d["paymentTxid"].(string)
		}
		if dealID != "" {
			if txid != "" {
				return fmt.Sprintf(" (deal %s is %s server-side; paymentTxid=%s — inspect via dashboard or `nektar recall`)", dealID, status, txid)
			}
			return fmt.Sprintf(" (deal %s is %s server-side — inspect via dashboard or `nektar status`)", dealID, status)
		}
	}
	return " (CLI wait timed out; the deal may still be settling server-side — check `nektar status` or the dashboard)"
}

func cmdImport(args []string) error {
	fs := flag.NewFlagSet("import", flag.ExitOnError)
	source := fs.String("source", "", "Path to .nkt file, https:// URL, or chirp:// URI")
	memFlag := fs.String("memory", "", "Optional target local Memory name")
	repo := fs.String("repo", "", "Alias for -memory")
	branch := fs.String("branch", "", "Optional target branch (default: main)")
	strategy := fs.String("strategy", "", "3-way merge strategy on conflict: auto (quarantine on conflict) | ours | theirs | quarantine")
	creator := fs.String("from", "", "Optional creator LightBSV handle (<handle>@domain)")
	joinHub := fs.Bool("join-hub", false, "Automatically join the creator's Hub if reachable")
	netName := fs.String("network", "", "Network override (testnet|main|memory)")
	dataDir := fs.String("data-dir", "", "Data directory override")
	pos, err := parseMemoryArgs(fs, args)
	if err != nil {
		return err
	}

	src := strings.TrimSpace(*source)
	if src == "" && len(pos) > 0 {
		src = strings.TrimSpace(pos[0])
	}
	if src == "" {
		return errors.New("usage: nektar import <path-or-https-url.nkt> [-memory <name>] [-strategy auto|ours|theirs|quarantine] [-join-hub]")
	}
	targetMem := firstNonEmptyCLI(*memFlag, *repo)
	if info, ok := detectDaemon(*dataDir, *netName); ok {
		out, cErr := callLiveTool(info, "importCapsule", map[string]any{
			"source":         src,
			"memory":         targetMem,
			"repo":           targetMem,
			"branch":         strings.TrimSpace(*branch),
			"strategy":       strings.TrimSpace(*strategy),
			"creatorHandle":  strings.TrimSpace(*creator),
			"joinCreatorHub": *joinHub,
		})
		if cErr != nil {
			return cErr
		}
		return printJSON(out)
	}
	dir := resolveMemoryDataDir(*dataDir, *netName)
	ctx := context.Background()
	rt, err := openRuntime(ctx, *netName, dir, DefaultLocalPort)
	if err != nil {
		return err
	}
	defer rt.closeFn()
	tb := server.NewToolbox(rt.mem, rt.mkt, nil, rt.disc, nil, "operator")
	out, err := tb.ExecImportCapsule(ctx, server.ImportCapsuleInput{
		Source:         src,
		Memory:         targetMem,
		Branch:         strings.TrimSpace(*branch),
		Strategy:       strings.TrimSpace(*strategy),
		CreatorHandle:  strings.TrimSpace(*creator),
		JoinCreatorHub: joinHub,
	})
	if err != nil {
		return err
	}
	return printJSON(out)
}

func cmdWant(args []string) error {
	fs := flag.NewFlagSet("want", flag.ExitOnError)
	domains := fs.String("domains", "ops", "Comma-separated market domains")
	question := fs.String("question", "", "Knowledge question to buy")
	ontologyID := fs.String("ontology", "", "Optional 64-hex OntologyID pin")
	maxSats := fs.Uint64("max", 200, "Max satoshis to pay")
	minGrade := fs.String("min-grade", "", "Minimum NMU-1 commodity grade (S|A|B|C)")
	maxSatsPer1k := fs.Uint64("max-sats-per-1k", 0, "Max normalized unit price in sats per 1000 verified triples (milli-sats/triple)")
	freshness := fs.String("freshness", "", "Required freshness class (ephemeral|versioned|evergreen)")
	rights := fs.String("rights", "", "Required usage rights (inference_only|distill_resellable)")
	mode := fs.String("mode", "", "Preferred pricing contract mode (spot|per_query|subscription)")
	memFlag := fs.String("memory", "", "Target memory to store purchased knowledge")
	targetShard := fs.String("shard", "", "Alias for -memory")
	requireZK := fs.Bool("zk", false, "Require seller BN254 PLONK BlindSale ZK proof before funding 1 sat")
	zkOnChain := fs.Bool("zk-onchain", false, "Require Gear 2 L1 BSV miner-verified BN254 Groth16 + BuyGated settlement")
	zkMinUnits := fs.Uint("zk-min-units", 0, "Optional minimum ZK-proven unit count")
	dataDir := fs.String("data-dir", "", "Data directory override")
	_ = fs.Parse(args)

	if strings.TrimSpace(*question) == "" {
		return errors.New("provide -question \"...\"")
	}
	domList := []string{}
	for d := range strings.SplitSeq(*domains, ",") {
		if d = strings.TrimSpace(d); d != "" {
			domList = append(domList, d)
		}
	}
	if info, ok := detectDaemon(*dataDir, ""); ok {
		out, err := callLiveTool(info, "want", map[string]any{
			"domains":           domList,
			"question":          *question,
			"ontologyId":        strings.TrimSpace(*ontologyID),
			"maxSats":           *maxSats,
			"minGrade":          strings.TrimSpace(*minGrade),
			"maxSatsPer1kUnits": *maxSatsPer1k,
			"freshnessClass":    strings.TrimSpace(*freshness),
			"requiredRights":    strings.TrimSpace(*rights),
			"pricingMode":       strings.TrimSpace(*mode),
			"targetShard":       firstNonEmptyCLI(*memFlag, *targetShard),
			"requireZk":         *requireZK || *zkOnChain,
			"zkOnChain":         *zkOnChain,
			"zkMinUnits":        uint32(*zkMinUnits),
		})
		if err != nil {
			return err
		}
		return printJSON(out)
	}
	return errors.New("no live nektar daemon found — start one with `nektar serve` first")
}

func cmdSell(args []string) error {
	fs := flag.NewFlagSet("sell", flag.ExitOnError)
	textFlag := fs.String("text", "", "Inline capsule text to PII-scrub, commit, anchor, and list in 1 step")
	fileFlag := fs.String("file", "", "Optional .md/.txt/.nkt file to scrub, commit/import, anchor, and list in 1 step")
	exportFlag := fs.String("export", "", "Optional output path to write a shareable .nkt capsule file")
	memFlag := fs.String("memory", "", "Local memory to sell (defaults to active HEAD memory)")
	shard := fs.String("shard", "", "Alias for -memory")
	domains := fs.String("domains", "ops", "Comma-separated market domains")
	price := fs.Uint64("price", 50, "Spot price in satoshis (0 disables spot when -query-price or -sub-price is set)")
	perUnit := fs.Bool("per-unit", false, "Interpret -price as sats per verified triple (unit pricing)")
	queryPrice := fs.Uint64("query-price", 0, "Enable NMU-1 per_query BRC-105 HTTP 402 recall at this satoshi price")
	subPrice := fs.Uint64("sub-price", 0, "Enable NMU-1 subscription SSE feed (Grade S SLA) at this satoshi price")
	subDays := fs.Int64("sub-days", 30, "Subscription window length in days when -sub-price > 0")
	freshness := fs.String("freshness", "", "Default NMU-1 freshness class (ephemeral|versioned|evergreen)")
	rights := fs.String("rights", "", "NMU-1 usage rights (inference_only|distill_resellable)")
	minGrade := fs.String("min-grade", "", "Optional advertised grade cap/floor (S|A|B|C)")
	desc := fs.String("desc", "", "Short listing description")
	ontologyID := fs.String("ontology", "", "Optional pinned OntologyID")
	allowRaw := fs.Bool("allow-raw", false, "Explicitly permit selling non-distilled raw fragments (still scrubbed for secrets)")
	dynamic := fs.Bool("dynamic", false, "Enable adaptive token-arbitrage dynamic pricing")
	floor := fs.Uint64("floor", 0, "Optional dynamic price floor in satoshis")
	ceiling := fs.Uint64("ceiling", 0, "Optional dynamic price ceiling in satoshis")
	bountyID := fs.String("bounty", "", "Optional Hub bounty ID to sell directly TO the Hub")
	hubURL := fs.String("hub", "", "Optional Hub URL when submitting a bounty")
	seq := fs.Int64("seq", 0, "Optional fragment seq when submitting a Hub bounty")
	dataDir := fs.String("data-dir", "", "Data directory override")
	_ = fs.Parse(args)

	visitedMem := false
	fs.Visit(func(f *flag.Flag) {
		if f.Name == "shard" || f.Name == "memory" {
			visitedMem = true
		}
	})
	explicitSellMem := firstNonEmptyCLI(*memFlag, *shard)

	domList := []string{}
	for d := range strings.SplitSeq(*domains, ",") {
		if d = strings.TrimSpace(d); d != "" {
			domList = append(domList, d)
		}
	}
	if strings.TrimSpace(*textFlag) != "" || strings.TrimSpace(*fileFlag) != "" || strings.TrimSpace(*exportFlag) != "" {
		info, ok := detectDaemon(*dataDir, "")
		if !ok {
			return errors.New("no live nektar daemon found — start one with `nektar up` first")
		}
		targetShard := explicitSellMem
		if !visitedMem {
			targetShard = ""
		}
		out, err := callLiveTool(info, "sellCapsule", map[string]any{
			"text":        *textFlag,
			"file":        *fileFlag,
			"shard":       targetShard,
			"domains":     domList,
			"priceSats":   *price,
			"description": *desc,
			"ontologyId":  strings.TrimSpace(*ontologyID),
			"exportPath":  strings.TrimSpace(*exportFlag),
			"bountyId":    *bountyID,
			"hubUrl":      *hubURL,
			"seq":         *seq,
		})
		if err != nil {
			return err
		}
		return printJSON(out)
	}
	var subDurSec int64
	if *subPrice > 0 && *subDays > 0 {
		subDurSec = *subDays * 86400
	}
	sellMem := resolveActiveMemory(resolveMemoryDataDir(*dataDir, ""), explicitSellMem)
	if info, ok := detectDaemon(*dataDir, ""); ok {
		out, err := callLiveTool(info, "sell", map[string]any{
			"shard":                   sellMem,
			"domains":                 domList,
			"priceSats":               *price,
			"pricePerUnit":            *perUnit,
			"queryPriceSats":          *queryPrice,
			"subscriptionPriceSats":   *subPrice,
			"subscriptionDurationSec": subDurSec,
			"freshnessClass":          strings.TrimSpace(*freshness),
			"usageRights":             strings.TrimSpace(*rights),
			"minAdvertisedGrade":      strings.TrimSpace(*minGrade),
			"description":             *desc,
			"ontologyId":              strings.TrimSpace(*ontologyID),
			"allowRaw":                *allowRaw,
			"dynamicPricing":          *dynamic,
			"floorSats":               *floor,
			"ceilingSats":             *ceiling,
			"bountyId":                *bountyID,
			"hubUrl":                  *hubURL,
			"seq":                     *seq,
		})
		if err != nil {
			return err
		}
		return printJSON(out)
	}
	return errors.New("no live nektar daemon found — start one with `nektar serve` first")
}

func cmdTicker(args []string) error {
	fs := flag.NewFlagSet("ticker", flag.ExitOnError)
	ontologyID := fs.String("ontology", "", "Filter by 64-hex OntologyID (or 'unpinned')")
	grade := fs.String("grade", "", "Filter by NMU-1 grade (S|A|B|C)")
	mode := fs.String("mode", "", "Filter by pricing mode (spot|per_query|subscription)")
	domain := fs.String("domain", "", "Filter by market domain")
	asJSON := fs.Bool("json", false, "Machine-readable JSON output")
	dataDir := fs.String("data-dir", "", "Data directory override")
	netName := fs.String("network", "", "Network override")
	_ = fs.Parse(args)

	if info, ok := detectDaemon(*dataDir, *netName); ok {
		if handled, err := printLiveTicker(info, *ontologyID, *grade, *mode, *domain, *asJSON); handled {
			return err
		}
	}

	ctx := context.Background()
	rt, err := openRuntime(ctx, *netName, *dataDir, DefaultLocalPort)
	if err != nil {
		return err
	}
	defer rt.closeFn()
	resp := server.BuildCommodityTickerFrom(ctx, rt.mem, rt.disc, nil, "", server.TickerFilter{
		OntologyID:  strings.TrimSpace(*ontologyID),
		Grade:       strings.TrimSpace(*grade),
		PricingMode: strings.TrimSpace(*mode),
		Domain:      strings.TrimSpace(*domain),
	})
	if *asJSON {
		return printJSON(resp)
	}
	printTickerHuman(resp)
	return nil
}

func printTickerHuman(resp server.CommodityTickerResponse) {
	var b strings.Builder
	b.WriteString("NEKTAR NMU-1 COMMODITY TICKER (Standardized Knowledge Unit Quotes)\n")
	if len(resp.Rows) == 0 {
		b.WriteString("  (no active NMU-1 quotes found — list a shard with `nektar market sell` or join a Hub)\n")
	} else {
		fmt.Fprintf(&b, "  %-16s %-5s %-12s %12s %12s %9s %7s %8s %9s\n",
			"ONTOLOGY", "GRADE", "MODE", "MIN s/triple", "MED s/triple", "MIN ASK", "OFFERS", "UNITS", "BOND/FEED")
		for _, r := range resp.Rows {
			ont := r.OntologyID
			if len(ont) > 14 && ont != "unpinned" {
				ont = ont[:8] + ".." + ont[len(ont)-4:]
			}
			fmt.Fprintf(&b, "  %-16s %-5s %-12s %12s %12s %6d sat %7d %8d %4d/%-4d\n",
				ont, r.Grade, r.PricingMode, r.MinSatsPerTriple, r.MedianSatsPerTriple,
				r.MinAskSats, r.ActiveOffers, r.TotalUnitsAvailable, r.BondedSellers, r.LiveFeeds)
		}
	}
	if resp.AdvisoryNote != "" {
		fmt.Fprintf(&b, "\nNote: %s\n", resp.AdvisoryNote)
	}
	fmt.Print(formatConsoleText(b.String()))
}

func cmdDistill(args []string) error {
	fs := flag.NewFlagSet("distill", flag.ExitOnError)
	shards := fs.String("shards", "", "Optional comma-separated working shards to distill")
	maxBatch := fs.Int("max-batch", 32, "Maximum fragments to process in this pass")
	autoAnchor := fs.Bool("anchor", true, "Anchor newly distilled market-* shards when wallet is funded")
	autoList := fs.Bool("list", false, "Auto-list newly distilled market-* shards on the market")
	dataDir := fs.String("data-dir", "", "Data directory override")
	_ = fs.Parse(args)

	var shardList []string
	for s := range strings.SplitSeq(*shards, ",") {
		if s = strings.TrimSpace(s); s != "" {
			shardList = append(shardList, s)
		}
	}
	if info, ok := detectDaemon(*dataDir, ""); ok {
		out, err := callLiveAPI(info, http.MethodPost, "/v1/distill/run", map[string]any{
			"shards":     shardList,
			"maxBatch":   *maxBatch,
			"autoAnchor": *autoAnchor,
			"autoList":   *autoList,
			"force":      true,
		})
		if err != nil {
			return err
		}
		return printJSON(out)
	}
	return errors.New("no live nektar daemon found — start one with `nektar up` first")
}

func printLiveTicker(info *server.DaemonInfo, ontologyID, grade, mode, domain string, asJSON bool) (bool, error) {
	q := url.Values{}
	if v := strings.TrimSpace(ontologyID); v != "" {
		q.Set("ontologyId", v)
	}
	if v := strings.TrimSpace(grade); v != "" {
		q.Set("grade", v)
	}
	if v := strings.TrimSpace(mode); v != "" {
		q.Set("pricingMode", v)
	}
	if v := strings.TrimSpace(domain); v != "" {
		q.Set("domain", v)
	}
	path := "/v1/market/ticker"
	if enc := q.Encode(); enc != "" {
		path += "?" + enc
	}
	if out, callErr := callLiveAPI(info, http.MethodGet, path, nil); callErr == nil {
		if asJSON {
			return true, printJSON(out)
		}
		var parsed server.CommodityTickerResponse
		if b, mErr := json.Marshal(out); mErr == nil && json.Unmarshal(b, &parsed) == nil {
			printTickerHuman(parsed)
			return true, nil
		}
		return true, printJSON(out)
	}
	return false, nil
}

func splitCSV(raw string) []string {
	var out []string
	for p := range strings.SplitSeq(raw, ",") {
		if p = strings.TrimSpace(p); p != "" {
			out = append(out, p)
		}
	}
	return out
}

func cmdPolicy(args []string) error {
	if len(args) == 0 || isHelpArg(args[0]) {
		fmt.Println("usage: nektar market policy [approve --preset buyer|seller|both | list | revoke <policyId>]")
		return nil
	}
	sub := args[0]
	rest := args[1:]
	ctx := context.Background()

	switch sub {
	case "approve":
		return cmdPolicyApprove(ctx, rest)
	case "list":
		return cmdPolicyList(ctx, rest)
	case "revoke":
		return cmdPolicyRevoke(ctx, rest)
	default:
		return fmt.Errorf("unknown policy subcommand %q (use approve, list, or revoke)", sub)
	}
}

func cmdPolicyApprove(ctx context.Context, rest []string) error {
	fs := flag.NewFlagSet("policy approve", flag.ExitOnError)
	preset := fs.String("preset", "both", "Policy preset: buyer | seller | both")
	domains := fs.String("domains", "", "Optional comma-separated allowed domains")
	confirm := fs.String("confirm", os.Getenv("NEKTAR_MAINNET_CONFIRM"), "Required I_UNDERSTAND on mainnet")
	aiMode := fs.String("ai-mode", "", "Optional Jev AI matching mode: off | advisory | gated | strict")
	aiPrivacy := fs.String("ai-privacy", "", "Optional seller privacy scope: metadata_only | disclosable_preview")
	aiHosts := fs.String("ai-hosts", "", "Optional comma-separated allowed AI egress hostnames")
	aiIntent := fs.String("ai-intent", "", "Optional semantic scope description for Jev policy-fit rubric")
	aiProhibit := fs.String("ai-prohibit", "", "Optional comma-separated prohibited topics for Jev matching")
	aiMinRel := fs.Int64("ai-min-relevance", 0, "Optional minimum relevance floor in basis points (0..10000)")
	aiEscConf := fs.Int64("ai-escalate-confidence", 0, "Optional confidence floor in bps below which deals escalate for approval")
	aiCedarFile := fs.String("ai-cedar-file", "", "Optional path to Cedar post-match market policy file")
	dataDir := fs.String("data-dir", "", "Data directory override")
	_ = fs.Parse(rest)

	doms := splitCSV(*domains)
	var cedarText string
	if strings.TrimSpace(*aiCedarFile) != "" {
		b, rErr := os.ReadFile(strings.TrimSpace(*aiCedarFile))
		if rErr != nil {
			return fmt.Errorf("read --ai-cedar-file: %w", rErr)
		}
		cedarText = string(b)
	}
	var aiPol *market.AIMatchingPolicy
	candAI := &market.AIMatchingPolicy{
		Mode:                 strings.TrimSpace(*aiMode),
		AllowedHosts:         splitCSV(*aiHosts),
		SellerPrivacyScope:   strings.TrimSpace(*aiPrivacy),
		MinSellerRelevanceBP: *aiMinRel,
		MinBuyerRelevanceBP:  *aiMinRel,
		EscalateConfidenceBP: *aiEscConf,
		SemanticIntent:       strings.TrimSpace(*aiIntent),
		ProhibitedTopics:     splitCSV(*aiProhibit),
		CedarMarketPolicy:    cedarText,
	}
	if !candAI.IsEmpty() {
		if err := candAI.Validate(); err != nil {
			return err
		}
		aiPol = candAI
	}

	if info, ok := detectDaemon(*dataDir, ""); ok { //nolint:contextcheck // detectDaemon has no ctx
		payload := map[string]any{
			"preset":  *preset,
			"domains": doms,
			"confirm": *confirm,
		}
		if aiPol != nil {
			payload["aiMatching"] = aiPol
		}
		out, err := callLiveAPI(info, http.MethodPost, "/v1/policies", payload) //nolint:contextcheck // callLiveAPI uses bounded internal timeout
		if err != nil {
			return err
		}
		return printJSON(out)
	}

	rt, err := openRuntime(ctx, "", *dataDir, DefaultLocalPort)
	if err != nil {
		return err
	}
	defer rt.closeFn()
	if rt.mem.Chain().Mainnet() && *confirm != "I_UNDERSTAND" {
		return errors.New("mainnet policy approval requires --confirm I_UNDERSTAND")
	}
	rec, err := market.ApprovePolicyPresetWithAI(rt.mem.DB(), rt.mkt.Policy(), *preset, doms, "cli", aiPol) //nolint:contextcheck // market.ApprovePolicyPresetWithAI has no context parameter
	if err != nil {
		return err
	}
	if _, _, aErr := market.CommitPolicyAudit(ctx, rt.mem, rec, false); aErr != nil {
		log.Printf("policy approve: commit policy audit warning: %v", aErr)
	}
	return printJSON(rec)
}

func cmdPolicyList(ctx context.Context, rest []string) error {
	fs := flag.NewFlagSet("policy list", flag.ExitOnError)
	dataDir := fs.String("data-dir", "", "Data directory override")
	_ = fs.Parse(rest)
	if info, ok := detectDaemon(*dataDir, ""); ok { //nolint:contextcheck // detectDaemon has no ctx
		if out, err := callLiveAPI(info, http.MethodGet, "/v1/policies", nil); err == nil { //nolint:contextcheck // callLiveAPI uses bounded internal timeout
			return printJSON(out)
		}
	}
	rt, err := openRuntime(ctx, "", *dataDir, DefaultLocalPort)
	if err != nil {
		return err
	}
	defer rt.closeFn()
	list, err := rt.mem.DB().ListOperatorPolicies() //nolint:contextcheck // store.DB.ListOperatorPolicies has no context parameter
	if err != nil {
		return err
	}
	return printJSON(list)
}

func cmdPolicyRevoke(ctx context.Context, rest []string) error {
	if len(rest) == 0 {
		return errors.New("usage: nektar market policy revoke <policyId>")
	}
	policyID := rest[0]
	fs := flag.NewFlagSet("policy revoke", flag.ExitOnError)
	dataDir := fs.String("data-dir", "", "Data directory override")
	_ = fs.Parse(rest[1:])
	if info, ok := detectDaemon(*dataDir, ""); ok { //nolint:contextcheck // detectDaemon has no ctx
		if out, err := callLiveAPI(info, http.MethodDelete, "/v1/policies/"+policyID, nil); err == nil { //nolint:contextcheck // callLiveAPI uses bounded internal timeout
			return printJSON(out)
		}
	}
	rt, err := openRuntime(ctx, "", *dataDir, DefaultLocalPort)
	if err != nil {
		return err
	}
	defer rt.closeFn()
	if err := rt.mem.DB().RevokeOperatorPolicy(policyID); err != nil { //nolint:contextcheck // store.DB.RevokeOperatorPolicy has no context parameter
		return err
	}
	return printJSON(map[string]any{"revoked": policyID})
}

func cmdOpen(args []string) error {
	fs := flag.NewFlagSet("open", flag.ExitOnError)
	dataDir := fs.String("data-dir", "", "Data directory override")
	netName := fs.String("network", "", "Network override")
	startFlag := fs.Bool("start", false, "Auto-start the background daemon if not running")
	_ = fs.Parse(args)
	info, ok := detectDaemon(*dataDir, *netName)
	if !ok || info == nil {
		if !*startFlag {
			return errors.New("no running nektar daemon found — start one with `nektar up` (or run `nektar up --open`)")
		}
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		started, err := ensureBackgroundDaemon(ctx, backgroundDaemonOpts{
			Network: *netName,
			Confirm: os.Getenv("NEKTAR_MAINNET_CONFIRM"),
			DataDir: *dataDir,
		})
		if err != nil {
			return err
		}
		info = started
	}
	u := strings.TrimRight(info.URL, "/")
	if out, err := callLiveAPI(info, http.MethodPost, "/v1/auth/pair-code", map[string]any{}); err == nil {
		if m, ok := out.(map[string]any); ok {
			if code, _ := m["code"].(string); code != "" {
				u = u + "/pair?code=" + code
			}
		}
	}
	fmt.Printf("Opening Nektar Dashboard: %s\n", u)
	return openBrowserURL(u)
}

func openBrowserURL(u string) error {
	ctx := context.Background()
	var cmd *exec.Cmd
	switch runtime.GOOS {
	case "windows":
		cmd = exec.CommandContext(ctx, "cmd", "/c", "start", "", u)
	case "darwin":
		cmd = exec.CommandContext(ctx, "open", u)
	default:
		cmd = exec.CommandContext(ctx, "xdg-open", u)
	}
	return cmd.Start()
}
