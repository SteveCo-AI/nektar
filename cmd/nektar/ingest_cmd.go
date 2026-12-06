package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"os"
	"strings"

	"github.com/kryptokrates/nektar/internal/ingest"
	"github.com/kryptokrates/nektar/internal/server"
)

var ingestValueFlags = map[string]bool{
	"source": true, "memory": true, "repo": true, "shard": true, "branch": true, "class": true,
	"level": true, "domains": true, "price": true, "desc": true, "export": true,
	"ontology": true, "group": true, "max-files": true, "max-mb": true, "data-dir": true,
}

func cmdIngest(args []string) error {
	flagArgs, posArgs := splitFlagsAndPositional(args, ingestValueFlags)
	fs := flag.NewFlagSet("ingest", flag.ContinueOnError)
	srcFlag := fs.String("source", "", "File path, folder path, or https:// URL to ingest")
	memFlag := fs.String("memory", "", "Target Memory name (auto-derived from source if omitted)")
	repoFlag := fs.String("repo", "", "Alias for -memory")
	shardFlag := fs.String("shard", "", "Alias for -memory")
	branch := fs.String("branch", "main", "Target Memory branch")
	class := fs.String("class", "", "Optional fragment classification tag")
	level := fs.Int("level", 0, "CLKA clearance level (default 0)")
	publicFlag := fs.Bool("public", false, "Opt out of private-by-default CLKA encryption")
	scrubFlag := fs.Bool("scrub", false, "Run fail-closed PII/secret scrubber even on private repos")
	sellFlag := fs.Bool("sell", false, "Publish scrubbed source directly to the capsule market in 1 command")
	domainsFlag := fs.String("domains", "ops", "Comma-separated market domains when -sell is set")
	priceFlag := fs.Uint64("price", 50, "Ask price in satoshis when -sell is set")
	descFlag := fs.String("desc", "", "Optional market listing description when -sell is set")
	exportFlag := fs.String("export", "", "Optional .nkt capsule export path")
	includeRaw := fs.Bool("include-raw", false, "Include raw binary bytes in public/-sell capsules (default false)")
	dryRun := fs.Bool("dry-run", false, "Preview scanned files, chunk counts, and pending rich files without writing")
	anchorFlag := fs.Bool("anchor", false, "Batch-anchor committed fragments onto BSV immediately")
	ontology := fs.String("ontology", "", "Optional domain ontology repo (ont-<domain>) or 64-hex OntologyID")
	group := fs.String("group", "", "Optional Borg group ID for BRC-369 encryption")
	maxFiles := fs.Int("max-files", ingest.DefaultMaxFiles, "Safety guard: maximum files per ingest run")
	maxMB := fs.Int64("max-mb", ingest.DefaultMaxTotalBytes>>20, "Safety guard: maximum total MiB per ingest run")
	asJSON := fs.Bool("json", false, "Output raw JSON")
	dataDir := fs.String("data-dir", "", "Data directory override")
	if err := fs.Parse(flagArgs); err != nil {
		return err
	}

	source := strings.TrimSpace(*srcFlag)
	if source == "" && len(posArgs) > 0 {
		source = strings.TrimSpace(posArgs[0])
	}
	if source == "" {
		return errors.New("usage: nektar mem ingest <file|folder|https://url> [--dry-run] [-memory <name>] [--sell -domains ops -price 50 -export ./out.nkt]")
	}
	repo := firstNonEmptyCLI(*memFlag, *repoFlag, *shardFlag)
	domList := parseCSVList(*domainsFlag)
	maxBytes := *maxMB << 20

	if info, ok := detectDaemon(*dataDir, ""); ok {
		return runLiveDaemonIngest(info, liveIngestSpec{
			source: source, repo: repo, branch: *branch, class: *class, level: *level,
			public: *publicFlag, scrub: *scrubFlag, sell: *sellFlag, domains: domList,
			price: *priceFlag, desc: *descFlag, exportPath: *exportFlag, includeRaw: *includeRaw,
			dryRun: *dryRun, anchor: *anchorFlag, ontology: *ontology, group: *group,
			maxFiles: *maxFiles, maxBytes: maxBytes, asJSON: *asJSON,
		})
	}
	if *sellFlag {
		return errors.New("`-sell` requires a live nektar daemon — start one with `nektar up` first")
	}

	ctx := context.Background()
	rt, err := openRuntime(ctx, "", *dataDir, DefaultLocalPort)
	if err != nil {
		return err
	}
	defer rt.closeFn()

	svc := ingest.NewService(rt.mem)
	res, err := svc.Run(ctx, ingest.Request{
		Source:        source,
		Repo:          repo,
		Branch:        *branch,
		Class:         *class,
		Level:         *level,
		Public:        *publicFlag,
		IncludeRaw:    *includeRaw,
		ScrubPrivate:  *scrubFlag,
		DryRun:        *dryRun,
		AutoAnchor:    *anchorFlag,
		Ontology:      strings.TrimSpace(*ontology),
		BorgGroup:     strings.TrimSpace(*group),
		MaxFiles:      *maxFiles,
		MaxTotalBytes: maxBytes,
	})
	if err != nil {
		return err
	}
	extra, err := maybeExportOfflineIngestCapsule(ctx, rt, res, *exportFlag, *dryRun)
	if err != nil {
		return err
	}
	return emitIngestOutput(res, extra, *asJSON)
}

func maybeExportOfflineIngestCapsule(ctx context.Context, rt *runtimeBundle, res *ingest.Result, exportFlag string, dryRun bool) (map[string]any, error) {
	expPath := strings.TrimSpace(exportFlag)
	if expPath == "" || dryRun {
		return nil, nil
	}
	_, _, nktBytes, err := rt.mem.ExportCapsule(ctx, res.Repo, res.Branch, "")
	if err != nil {
		return nil, fmt.Errorf("ingest succeeded (repo=%s) but -export failed: %w", res.Repo, err)
	}
	if err := os.WriteFile(expPath, nktBytes, 0o600); err != nil {
		return nil, fmt.Errorf("ingest: write capsule %s: %w", expPath, err)
	}
	return map[string]any{
		"exportedFile":  expPath,
		"exportedBytes": len(nktBytes),
	}, nil
}

func emitIngestOutput(res *ingest.Result, extra map[string]any, asJSON bool) error {
	if asJSON {
		if extra != nil {
			extra["ingest"] = res
			return printJSON(extra)
		}
		return printJSON(res)
	}
	printHumanIngestSummary(res, extra)
	return nil
}

type liveIngestSpec struct {
	source     string
	repo       string
	branch     string
	class      string
	level      int
	public     bool
	scrub      bool
	sell       bool
	domains    []string
	price      uint64
	desc       string
	exportPath string
	includeRaw bool
	dryRun     bool
	anchor     bool
	ontology   string
	group      string
	maxFiles   int
	maxBytes   int64
	asJSON     bool
}

func runLiveDaemonIngest(info *server.DaemonInfo, s liveIngestSpec) error {
	payload := map[string]any{
		"source":        s.source,
		"repo":          s.repo,
		"branch":        s.branch,
		"class":         s.class,
		"level":         s.level,
		"public":        s.public,
		"scrubPrivate":  s.scrub,
		"sell":          s.sell,
		"domains":       s.domains,
		"priceSats":     s.price,
		"description":   s.desc,
		"exportPath":    s.exportPath,
		"includeRaw":    s.includeRaw,
		"dryRun":        s.dryRun,
		"ontology":      s.ontology,
		"borgGroup":     s.group,
		"maxFiles":      s.maxFiles,
		"maxTotalBytes": s.maxBytes,
	}
	if s.anchor {
		payload["autoAnchor"] = true
	}
	out, err := callLiveTool(info, "ingest", payload)
	if err != nil {
		return err
	}
	if s.asJSON {
		return printJSON(out)
	}
	raw, _ := json.Marshal(out)
	var parsed ingest.Result
	var extra map[string]any
	_ = json.Unmarshal(raw, &parsed)
	_ = json.Unmarshal(raw, &extra)
	printHumanIngestSummary(&parsed, extra)
	return nil
}

func printHumanIngestSummary(res *ingest.Result, extra map[string]any) {
	if res == nil {
		return
	}
	if res.DryRun {
		fmt.Printf("[dry-run] repo=%s branch=%s scanned=%d files (%s) unchanged=%d\n",
			res.Repo, res.Branch, res.ScannedFiles, formatIngestBytes(res.TotalBytes), res.SkippedUnchanged)
		if res.WouldExceedLimits && res.LimitWarning != "" {
			fmt.Fprintf(os.Stderr, "WARNING: %s\n", res.LimitWarning)
		}
		for _, p := range res.Previews {
			state := ""
			if p.Unchanged {
				state = " (unchanged)"
			}
			fmt.Printf("  - %-44s [%s, %s, ~%d chunk(s)]%s\n",
				p.Path, p.Kind, formatIngestBytes(p.Size), p.EstimatedSegs, state)
		}
		printPendingRichGuidance(res)
		return
	}

	fmt.Printf("Ingested into repo %q (branch %s): files=%d sections=%d skipped_unchanged=%d superseded=%d redacted_pii=%d\n",
		res.Repo, res.Branch, res.CommittedFiles, res.CreatedFragments,
		res.SkippedUnchanged, res.SupersededFragments, res.RedactedPII)
	if res.HeadCommit != "" {
		fmt.Printf("  headCommit: %s\n", res.HeadCommit)
	}
	if res.AnchorTxID != "" {
		fmt.Printf("  anchorTxid: %s\n", res.AnchorTxID)
	}
	if extra != nil {
		if qr, ok := extra["quotingReady"].(bool); ok {
			fmt.Printf("  marketListing: quotingReady=%v priceSats=%v\n", qr, extra["priceSats"])
		}
		if exp, _ := extra["exportedFile"].(string); exp != "" {
			fmt.Printf("  exportedCapsule: %s\n", exp)
		}
	}
	printPendingRichGuidance(res)
}

func printPendingRichGuidance(res *ingest.Result) {
	if len(res.PendingRichFiles) == 0 {
		return
	}
	fmt.Printf("\nRich/binary files queued for Docked-AI multimodal extraction (%d file(s)):\n", len(res.PendingRichFiles))
	for _, rf := range res.PendingRichFiles {
		sha12 := rf.SourceSHA256
		if len(sha12) > 12 {
			sha12 = sha12[:12]
		}
		fmt.Printf("  - %s (%s, %s, sha256:%s)\n", rf.Path, rf.MediaType, formatIngestBytes(rf.Size), sha12)
	}
	fmt.Printf("Tip: Open Claude Code, Antigravity, or Cursor (docked via `nektar up`) and ask:\n")
	fmt.Printf("  \"Extract and ingest the pending rich files for Nektar repo %s from %s\"\n", res.Repo, res.Source)
}

func formatIngestBytes(b int64) string {
	if b >= 1024*1024 {
		return fmt.Sprintf("%.1f MiB", float64(b)/(1024.0*1024.0))
	}
	if b >= 1024 {
		return fmt.Sprintf("%.1f KiB", float64(b)/1024.0)
	}
	return fmt.Sprintf("%d B", b)
}

func parseCSVList(s string) []string {
	var out []string
	for item := range strings.SplitSeq(s, ",") {
		if trimmed := strings.TrimSpace(item); trimmed != "" {
			out = append(out, trimmed)
		}
	}
	return out
}

func splitFlagsAndPositional(args []string, valueFlags map[string]bool) (flags, positional []string) {
	for i := 0; i < len(args); i++ {
		a := args[i]
		if a == "--" {
			positional = append(positional, args[i+1:]...)
			break
		}
		if !strings.HasPrefix(a, "-") || a == "-" {
			positional = append(positional, a)
			continue
		}
		flags = append(flags, a)
		name := strings.TrimLeft(a, "-")
		if strings.Contains(name, "=") {
			continue
		}
		if valueFlags[name] && i+1 < len(args) {
			i++
			flags = append(flags, args[i])
		}
	}
	return flags, positional
}
