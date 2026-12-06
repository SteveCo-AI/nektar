package main

import (
	"errors"
	"flag"
	"fmt"
	"strings"
)

func isHelpArg(s string) bool {
	switch strings.ToLower(strings.TrimSpace(s)) {
	case "-h", "--help", "help":
		return true
	default:
		return false
	}
}

// cmdMem consolidates all Git-versioned Memory, Capsule, Ingest, Code-Index, Distill, Embed & Ontology commands.
func cmdMem(args []string) error {
	if len(args) == 0 || isHelpArg(args[0]) {
		printMemUsage()
		return nil
	}
	sub := strings.ToLower(strings.TrimSpace(args[0]))
	rest := args[1:]
	switch sub {
	case "list", "ls":
		return cmdMemories(rest)
	case "switch":
		return cmdSwitch(rest)
	case "commit", "save":
		return cmdCommit(rest)
	case "remember":
		return cmdRemember(rest)
	case "recall":
		return cmdRecall(rest)
	case "forget":
		return cmdForget(rest)
	case "rm":
		return cmdRm(rest)
	case "log":
		return cmdLog(rest)
	case "show":
		return cmdShow(rest)
	case "diff":
		return cmdDiff(rest)
	case "blame":
		return cmdBlame(rest)
	case "tree":
		return cmdTree(rest)
	case "branch":
		return cmdBranch(rest)
	case "merge":
		return cmdMerge(rest)
	case "tag":
		return cmdTag(rest)
	case "revert":
		return cmdRevert(rest)
	case "cherry-pick":
		return cmdCherryPick(rest)
	case "bisect":
		return cmdBisect(rest)
	case "checkout":
		return cmdCheckout(rest)
	case "anchor":
		return cmdAnchor(rest)
	case "export":
		return cmdExport(rest)
	case "import":
		return cmdImport(rest)
	case "ingest":
		return cmdIngest(rest)
	case "watch":
		return cmdWatch(rest)
	case "unwatch":
		return cmdUnwatch(rest)
	case "distill":
		return cmdDistill(rest)
	case "embed":
		return cmdEmbed(rest)
	case "ontology":
		return cmdOntology(rest)
	default:
		printMemUsage()
		return fmt.Errorf("unknown mem subcommand %q (run `nektar mem --help`)", sub)
	}
}

func printMemUsage() {
	fmt.Println(`nektar mem — Git-versioned Memories, Capsules, Recall, Ingest & Semantic Embeddings

Core Memory & Recall:
  nektar mem list | ls            List all Memories, branches, commits, and BSV anchor/<N> tags
  nektar mem switch <name> [br]   Switch active HEAD Memory or branch (-c to create)
  nektar mem commit|remember      Save a text fact or file (-m, -text, -file, -path, -anchor)
  nektar mem recall               Recall authorized, decrypted facts (-memory, -at, -query, -spv)
  nektar mem anchor               Anchor unanchored commits onto BSV (auto-tags anchor/<N>)
  nektar mem forget <seq>         Crypto-shred a fragment's historical keys + write tombstone
  nektar mem rm <path>            Non-destructively remove a path from HEAD tree

Version Control (Git-style):
  nektar mem log|show|diff|blame  Inspect signed history, diffs, and line-by-line ModelID blame
  nektar mem tree|checkout        Browse encrypted/public files or materialize a .git workspace
  nektar mem branch|merge|tag     Create branches, 3-way merge, or signed immutable tags
  nektar mem revert|cherry-pick   Non-destructive inverse commit or cross-branch cherry-pick
  nektar mem bisect               O(log N) bisect to pinpoint when a claim entered history

Capsules, Ingest & Intelligence:
  nektar mem export|import        Export or SPV-verify + 3-way merge a .nkt Capsule
  nektar mem ingest               Ingest folder, vault, file, or https:// URL (--dry-run)
  nektar mem watch|unwatch        Index & watch a local Git repo into a private code-* Memory
  nektar mem distill              Distill & PII-scrub memories for market readiness
  nektar mem embed                Configure local neural semantic embeddings (status|setup|set|reindex|test)
  nektar mem ontology             Manage domain ontologies & knowledge-graph extraction`)
}

// cmdMarket consolidates all Capsule trading, bounties, standing orders, tickers, and spending policies.
func cmdMarket(args []string) error {
	if len(args) == 0 || isHelpArg(args[0]) {
		printMarketUsage()
		return nil
	}
	sub := strings.ToLower(strings.TrimSpace(args[0]))
	rest := args[1:]
	switch sub {
	case "search":
		return cmdMarketSearch(rest)
	case "buy":
		return cmdBuy(rest)
	case "want":
		return cmdWant(rest)
	case "sell":
		return cmdSell(rest)
	case "standing":
		return cmdStanding(rest)
	case "ticker":
		return cmdTicker(rest)
	case "policy":
		return cmdPolicy(rest)
	default:
		printMarketUsage()
		return fmt.Errorf("unknown market subcommand %q (expected search|buy|sell|standing|ticker|policy)", sub)
	}
}

func printMarketUsage() {
	fmt.Println(`nektar market — Capsule Market, Standing Bounties, NMU Ticker & Spending Policies

Subcommands:
  nektar market search [query]    Preview ranked Hub offers & Boxes at 0 sats (-domains, -max, -limit)
  nektar market buy [question]    Buy a verified .nkt Capsule (auto-posts 0%-CPU bounty if 0 offers match)
  nektar market want              Low-level market buy query (-domains, -question, -max, -zk, -zk-onchain)
  nektar market sell              Scrub, anchor, and list a verified .nkt Capsule (-memory, -text, -file, -price)
  nektar market standing          Manage autonomous Standing Orders (create|list|steer|pause|resume|cancel)
  nektar market ticker            Show NMU-1 standardized price ticker (sats/triple by ontology & grade)
  nektar market policy            Manage operator spending policies (approve|list|revoke)`)
}

func cmdMarketSearch(args []string) error {
	fs := flag.NewFlagSet("market search", flag.ContinueOnError)
	domains := fs.String("domains", "", "Optional comma-separated market domains")
	query := fs.String("query", "", "Search query or topic")
	maxSats := fs.Uint64("max", 0, "Optional max satoshi price filter")
	limit := fs.Int("limit", 12, "Maximum ranked results")
	dataDir := fs.String("data-dir", "", "Data directory override")
	netName := fs.String("network", "", "Network override")
	pos, err := parseInterspersedFlags(fs, args)
	if err != nil {
		return err
	}
	q := strings.TrimSpace(*query)
	if q == "" && len(pos) > 0 {
		q = strings.TrimSpace(strings.Join(pos, " "))
	}
	info, ok := detectDaemon(*dataDir, *netName)
	if !ok {
		return errors.New("no live nektar daemon found — start one with `nektar up` first")
	}
	payload := map[string]any{"limit": *limit}
	if q != "" {
		payload["query"] = q
	}
	if strings.TrimSpace(*domains) != "" {
		payload["domains"] = splitCSVArg(*domains)
	}
	if *maxSats > 0 {
		payload["maxSats"] = *maxSats
	}
	out, err := callLiveTool(info, "searchMarket", payload)
	if err != nil {
		return err
	}
	return printJSON(out)
}

// cmdOps consolidates advanced infrastructure, hosting, backup, service, ZK, seed, version & upgrade tools.
func cmdOps(args []string) error {
	if len(args) == 0 || isHelpArg(args[0]) {
		printOpsUsage()
		return nil
	}
	sub := strings.ToLower(strings.TrimSpace(args[0]))
	rest := args[1:]
	switch sub {
	case "bweb":
		return cmdBweb(rest)
	case "backup":
		return cmdBackup(rest)
	case "service":
		return cmdService(rest)
	case "zk":
		return cmdZK(rest)
	case "seed":
		return cmdSeed(rest)
	case "version":
		return cmdVersion(rest)
	case "upgrade":
		return cmdUpgrade(rest)
	default:
		printOpsUsage()
		return fmt.Errorf("unknown ops subcommand %q (expected bweb|backup|service|zk|seed|version|upgrade)", sub)
	}
}

func printOpsUsage() {
	fmt.Println(`nektar ops — Hosting, Backups, OS Services, Zero-Knowledge & Node Maintenance

Subcommands:
  nektar ops bweb      Publish verifiable bweb sites & run hosting races (publish|terms|advertise|race|check|advertised)
  nektar ops backup    Encrypted WAL-safe backups (create|now|verify|restore|status)
  nektar ops service   Cross-platform OS daemon supervision (install|start|stop|restart|status|uninstall)
  nektar ops zk        Pure-Go gnark BN254 ZK tools (status|init|prove|verify|export-vk|ceremony)
  nektar ops seed      Seed demo or cold-start market fixtures
  nektar ops version   Print build version
  nektar ops upgrade   Check for and apply signed binary updates`)
}
