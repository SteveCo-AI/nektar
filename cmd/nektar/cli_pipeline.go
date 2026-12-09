package main

import (
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"os"
	"strings"

	"github.com/kryptokrates/nektar/internal/memory"
)

// cmdPipeline runs composable Memory -> WASM Box -> Grounded Receipt pipelines via the running daemon.
func cmdPipeline(args []string) error {
	if len(args) == 0 || args[0] == "-h" || args[0] == "--help" || args[0] == "help" {
		printPipelineUsage()
		return nil
	}
	sub := strings.ToLower(strings.TrimSpace(args[0]))
	if sub != "run" {
		return fmt.Errorf("unknown pipeline subcommand %q (use `nektar box pipeline run`)", sub)
	}
	return cmdPipelineRun(args[1:])
}

func printPipelineUsage() {
	fmt.Println(`nektar box pipeline — Composable Memory -> WASM Box -> Composite Receipt pipelines

Usage:
  nektar box pipeline run -query "..." -box <name> [options]

Options:
  -query <text>         Hybrid recall query feeding the WASM Box
  -box <name>           Local or Hub-discovered pay-per-call WASM Box name
  -memory <name>        Optional Memory shard (omit to search all readable memories)
  -seller <handle|url>  Optional remote Box seller handle (<handle>@domain) or URL
  -max-sats <N>         Maximum satoshis to pay for remote Box execution (default 100)
  -limit <N>            Maximum recalled fragments passed into the Box (default 6)
  -extra <json>         Optional JSON object merged into Box input payload
  -draft                Allow unanchored local fragments during pipeline grounding
  -auto-anchor          Anchor newly remembered fragments before grounding
  -json                 Machine-readable JSON output`)
}

func cmdPipelineRun(args []string) error {
	fs := flag.NewFlagSet("pipeline run", flag.ExitOnError)
	query := fs.String("query", "", "Hybrid recall query")
	boxName := fs.String("box", "", "WASM Box name")
	memoryName := fs.String("memory", "", "Optional Memory shard name")
	seller := fs.String("seller", "", "Optional remote Box seller handle or URL")
	maxSats := fs.Uint64("max-sats", 100, "Maximum satoshis to pay for remote Box call")
	limit := fs.Int("limit", 6, "Maximum recalled fragments")
	extraJSON := fs.String("extra", "", "Optional extra JSON object merged into Box input")
	draft := fs.Bool("draft", false, "Allow unanchored draft fragments")
	autoAnchor := fs.Bool("auto-anchor", false, "Anchor before grounding")
	dataDir := fs.String("data-dir", "", "Data directory override")
	netName := fs.String("network", "", "Network override")
	asJSON := fs.Bool("json", false, "Machine-readable JSON output")
	pos, err := parseInterspersedFlags(fs, args)
	if err != nil {
		return err
	}
	q := strings.TrimSpace(*query)
	if q == "" && len(pos) > 0 {
		q = strings.TrimSpace(strings.Join(pos, " "))
	}
	if q == "" {
		return errors.New("pipeline run requires -query")
	}
	if strings.TrimSpace(*boxName) == "" {
		return errors.New("pipeline run requires -box <name>")
	}
	var extraMap map[string]any
	if s := strings.TrimSpace(*extraJSON); s != "" {
		if err := json.Unmarshal([]byte(s), &extraMap); err != nil {
			return fmt.Errorf("invalid -extra JSON object: %w", err)
		}
	}
	info, ok := detectDaemon(*dataDir, *netName)
	if !ok || info == nil {
		return errors.New("no running Nektar daemon found (start with `nektar up`)")
	}
	payload := map[string]any{
		"query":                q,
		"memory":               strings.TrimSpace(*memoryName),
		"recallLimit":          *limit,
		"box":                  strings.TrimSpace(*boxName),
		"seller":               strings.TrimSpace(*seller),
		"maxSats":              *maxSats,
		"allowUnanchoredDraft": *draft,
		"autoAnchor":           *autoAnchor,
	}
	if extraMap != nil {
		payload["boxInputExtra"] = extraMap
	}
	out, err := callLiveTool(info, "runPipeline", payload)
	if err != nil {
		return err
	}
	if *asJSON {
		return printJSON(out)
	}
	b, _ := json.Marshal(out)
	var parsed struct {
		InputMemoryRoot string `json:"inputMemoryRoot"`
		BoxOutput       string `json:"boxOutput"`
		BoxReceiptToken string `json:"boxReceiptToken"`
		Grounded        struct {
			Answer        string                `json:"answer"`
			ReceiptToken  string                `json:"receiptToken"`
			VerifyURL     string                `json:"verifyUrl"`
			TruthNote     string                `json:"truthNote"`
			VerifiedSpans []memory.VerifiedSpan `json:"verifiedSpans"`
		} `json:"grounded"`
	}
	_ = json.Unmarshal(b, &parsed)
	styled := ShouldUseTerminalLinks(os.Stdout)
	if parsed.Grounded.Answer != "" {
		fmt.Println(RenderTerminalGroundedAnswer(parsed.Grounded.Answer, parsed.Grounded.VerifiedSpans, parsed.Grounded.VerifyURL, styled))
	} else if parsed.BoxOutput != "" {
		fmt.Println(parsed.BoxOutput)
	}
	if parsed.BoxReceiptToken != "" {
		fmt.Printf("\nbox-receipt: %s\n", parsed.BoxReceiptToken)
	}
	if parsed.InputMemoryRoot != "" {
		fmt.Printf("input-root : %s\n", parsed.InputMemoryRoot)
	}
	if parsed.Grounded.ReceiptToken != "" {
		fmt.Printf("\nreceipt: %s\n", parsed.Grounded.ReceiptToken)
		if parsed.Grounded.VerifyURL != "" {
			fmt.Printf("verify: %s\n", RenderTerminalHyperlink(parsed.Grounded.VerifyURL, parsed.Grounded.VerifyURL, styled))
		}
	} else {
		fmt.Println("\n(ungrounded — no receipt token emitted)")
	}
	return nil
}
