package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"sort"
	"strings"

	"github.com/kryptokrates/nektar/internal/memory"
	"github.com/kryptokrates/nektar/internal/server"
)

const (
	osc8StartPrefix = "\x1b]8;;"
	osc8ST          = "\x1b\\"
	ansiVerifyOn    = "\x1b[4;33m" // underline + amber
	ansiReset       = "\x1b[0m"
)

// ShouldUseTerminalLinks reports whether w is an interactive terminal suitable for
// ANSI underline + OSC 8 clickable hyperlinks (honoring NO_COLOR, TERM=dumb, and NEKTAR_CLI_LINKS).
func ShouldUseTerminalLinks(w io.Writer) bool {
	if v := strings.TrimSpace(os.Getenv("NEKTAR_CLI_LINKS")); v != "" {
		switch strings.ToLower(v) {
		case "0", "false", "off", "no":
			return false
		case "1", "true", "on", "yes":
			return true
		}
	}
	if strings.TrimSpace(os.Getenv("NO_COLOR")) != "" {
		return false
	}
	if strings.EqualFold(strings.TrimSpace(os.Getenv("TERM")), "dumb") {
		return false
	}
	f, ok := w.(*os.File)
	if !ok || f == nil {
		return false
	}
	fi, err := f.Stat()
	if err != nil {
		return false
	}
	return (fi.Mode() & os.ModeCharDevice) != 0
}

// sanitizeOSC8URL strips C0/DEL control bytes so an untrusted URL can never inject terminal escapes.
func sanitizeOSC8URL(raw string) string {
	var sb strings.Builder
	sb.Grow(len(raw))
	for i := range len(raw) {
		b := raw[i]
		if b < 0x20 || b == 0x7f {
			continue
		}
		sb.WriteByte(b)
	}
	return sb.String()
}

// RenderTerminalHyperlink formats label as an OSC 8 clickable terminal link when styled is true.
func RenderTerminalHyperlink(label, targetURL string, styled bool) string {
	if !styled || strings.TrimSpace(targetURL) == "" {
		return label
	}
	cleanURL := sanitizeOSC8URL(strings.TrimSpace(targetURL))
	if cleanURL == "" {
		return label
	}
	return osc8StartPrefix + cleanURL + osc8ST + "\x1b[4m" + label + ansiReset + osc8StartPrefix + osc8ST
}

// RenderTerminalGroundedAnswer renders answer for terminal output. When styled is true and
// verifyURL is non-empty, ONLY deterministically verified spans are wrapped in amber ANSI
// underline + OSC 8 clickable hyperlinks pointing to FormatCiteURL(verifyURL, sourceIndex).
// Unverified phrasing stays completely unstyled. When styled is false, returns plain answer.
func RenderTerminalGroundedAnswer(answer string, spans []memory.VerifiedSpan, verifyURL string, styled bool) string {
	return RenderTerminalGroundedAnswerWithSources(answer, spans, nil, verifyURL, styled)
}

// RenderTerminalGroundedAnswerWithSources renders answer with OSC 8 hyperlinks that jump
// directly to local Memory Hyperlinks (cs.MemoryURL) when available, falling back cleanly
// to FormatCiteURL(verifyURL, sourceIndex) for remote/public verifier URLs.
func RenderTerminalGroundedAnswerWithSources(
	answer string,
	spans []memory.VerifiedSpan,
	sources []memory.CitedSource,
	verifyURL string,
	styled bool,
) string {
	if !styled || strings.TrimSpace(verifyURL) == "" || len(spans) == 0 || answer == "" {
		return answer
	}
	srcByIdx := make(map[int]memory.CitedSource, len(sources))
	for _, s := range sources {
		srcByIdx[s.Index] = s
	}
	ordered := make([]memory.VerifiedSpan, len(spans))
	copy(ordered, spans)
	sort.Slice(ordered, func(i, j int) bool {
		if ordered[i].Start != ordered[j].Start {
			return ordered[i].Start < ordered[j].Start
		}
		return ordered[i].End > ordered[j].End
	})
	var sb strings.Builder
	sb.Grow(len(answer) + len(ordered)*(len(verifyURL)+32))
	pos := 0
	for _, sp := range ordered {
		if sp.Start < pos || sp.Start < 0 || sp.End <= sp.Start || sp.End > len(answer) {
			continue
		}
		sb.WriteString(answer[pos:sp.Start])
		targetURL := memory.ResolveSpanLinkURL(verifyURL, sp.SourceIndex, srcByIdx)
		citeURL := sanitizeOSC8URL(targetURL)
		phrase := answer[sp.Start:sp.End]
		if citeURL != "" {
			sb.WriteString(osc8StartPrefix)
			sb.WriteString(citeURL)
			sb.WriteString(osc8ST)
			sb.WriteString(ansiVerifyOn)
			sb.WriteString(phrase)
			sb.WriteString(ansiReset)
			sb.WriteString(osc8StartPrefix)
			sb.WriteString(osc8ST)
		} else {
			sb.WriteString(phrase)
		}
		pos = sp.End
	}
	sb.WriteString(answer[pos:])
	return sb.String()
}

type cliAskPayload struct {
	Grounded        bool                   `json:"grounded"`
	Verdict         string                 `json:"verdict"`
	Answer          string                 `json:"answer"`
	LinkedAnswer    string                 `json:"linkedAnswer"`
	RefLinkedAnswer string                 `json:"refLinkedAnswer"`
	ReceiptToken    string                 `json:"receiptToken"`
	VerifyURL       string                 `json:"verifyUrl"`
	Footer          string                 `json:"footer"`
	TruthNote       string                 `json:"truthNote"`
	VerifiedSpans   []memory.VerifiedSpan  `json:"verifiedSpans"`
	Sources         []memory.CitedSource   `json:"sources"`
	DerivedVertex   *memory.RememberResult `json:"derivedVertex,omitempty"`
}

type askQueryOpts struct {
	question       string
	memName        string
	scope          string
	persistDerived bool
	derivedMemory  string
	dataDir        string
	netName        string
}

func runAskQuery(opts askQueryOpts) (any, error) {
	if info, ok := detectDaemon(opts.dataDir, opts.netName); ok {
		payload := map[string]any{
			"question": opts.question,
			"scope":    opts.scope,
		}
		if opts.memName != "" {
			payload["memory"] = opts.memName
		}
		if opts.persistDerived {
			payload["persistDerived"] = true
		}
		if opts.derivedMemory != "" {
			payload["derivedMemory"] = opts.derivedMemory
		}
		return callLiveTool(info, "groundedAnswer", payload)
	}
	dir := resolveMemoryDataDir(opts.dataDir, opts.netName)
	ctx := context.Background()
	rt, err := openRuntime(ctx, opts.netName, dir, DefaultLocalPort)
	if err != nil {
		return nil, err
	}
	defer rt.closeFn()
	attachOfflineCLIEmbedder(rt)
	tb := server.NewToolbox(rt.mem, rt.mkt, nil, rt.disc, nil, "memory")
	return tb.ExecGroundedAnswerMECE(ctx, server.MCPGroundedAnswerInput{
		Question:       opts.question,
		Scope:          opts.scope,
		Memory:         opts.memName,
		PersistDerived: opts.persistDerived,
		DerivedMemory:  opts.derivedMemory,
	})
}

func printAskMarkdown(parsed cliAskPayload) {
	body := firstNonEmptyCLI(parsed.RefLinkedAnswer, parsed.LinkedAnswer, parsed.Answer)
	fmt.Println(body)
	if parsed.ReceiptToken == "" {
		return
	}
	fmt.Printf("\nreceipt: %s\n", parsed.ReceiptToken)
	if parsed.VerifyURL != "" {
		fmt.Printf("verify: %s\n", parsed.VerifyURL)
	}
	if parsed.DerivedVertex != nil {
		fmt.Printf("derived: %s#%d (%d claim(s))\n", parsed.DerivedVertex.Shard, parsed.DerivedVertex.Seq, len(parsed.DerivedVertex.Claims))
	}
}

func printAskTerminal(parsed cliAskPayload) {
	styled := ShouldUseTerminalLinks(os.Stdout)
	fmt.Println(RenderTerminalGroundedAnswerWithSources(parsed.Answer, parsed.VerifiedSpans, parsed.Sources, parsed.VerifyURL, styled))
	if parsed.ReceiptToken == "" {
		fmt.Println("\n(ungrounded — no receipt token emitted)")
		return
	}
	fmt.Printf("\nreceipt: %s\n", parsed.ReceiptToken)
	if parsed.VerifyURL != "" {
		fmt.Printf("verify: %s\n", RenderTerminalHyperlink(parsed.VerifyURL, parsed.VerifyURL, styled))
	}
	if parsed.DerivedVertex != nil {
		fmt.Printf("derived: %s#%d (%d claim(s))\n", parsed.DerivedVertex.Shard, parsed.DerivedVertex.Seq, len(parsed.DerivedVertex.Claims))
	}
}

func cmdAsk(args []string) error {
	fs := flag.NewFlagSet("ask", flag.ContinueOnError)
	fs.Usage = func() {
		fmt.Fprintf(fs.Output(), "Usage: nektar ask <question> [-memory <name>] [-scope all|mine|bought] [-persist] [-derived-memory <name>] [-markdown] [-json]\n\nFlags:\n")
		fs.PrintDefaults()
	}
	memFlag := fs.String("memory", "", "Restrict recall to a specific Memory")
	scopeFlag := fs.String("scope", "all", "Recall scope: all | mine | bought")
	persistFlag := fs.Bool("persist", false, "Commit verified answer as a derived AORG vertex")
	derivedMemFlag := fs.String("derived-memory", "", "Target Memory name for derived AORG vertex (implies -persist)")
	asMarkdown := fs.Bool("markdown", false, "Output reference-style Markdown links (refLinkedAnswer) + receipt footer")
	asJSON := fs.Bool("json", false, "Emit full machine-readable JSON output")
	dataDir := fs.String("data-dir", "", "Data directory override")
	netName := fs.String("network", "", "Network override (testnet|main|memory)")
	pos, err := parseMemoryArgs(fs, args)
	if err != nil {
		return err
	}
	q := strings.TrimSpace(strings.Join(pos, " "))
	if q == "" {
		return errors.New("usage: nektar ask \"<question>\" [-memory <name>] [-scope all|mine|bought] [-persist] [-derived-memory <name>] [-markdown] [-json]")
	}

	rawOut, err := runAskQuery(askQueryOpts{
		question:       q,
		memName:        strings.TrimSpace(*memFlag),
		scope:          strings.TrimSpace(*scopeFlag),
		persistDerived: *persistFlag,
		derivedMemory:  strings.TrimSpace(*derivedMemFlag),
		dataDir:        *dataDir,
		netName:        *netName,
	})
	if err != nil {
		return err
	}
	if *asJSON {
		return printJSON(rawOut)
	}
	b, _ := json.Marshal(rawOut)
	var parsed cliAskPayload
	_ = json.Unmarshal(b, &parsed)
	if *asMarkdown {
		printAskMarkdown(parsed)
		return nil
	}
	printAskTerminal(parsed)
	return nil
}
