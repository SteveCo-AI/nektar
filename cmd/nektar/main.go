package main

import (
	"context"
	"encoding/json"
	"fmt"
	"log"
	"net"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/lightwebinc/overlay-bridge/pkg/secpverify"

	"github.com/kryptokrates/nektar/internal/bstack"
	"github.com/kryptokrates/nektar/internal/chain"
	"github.com/kryptokrates/nektar/internal/core"
	"github.com/kryptokrates/nektar/internal/discovery"
	"github.com/kryptokrates/nektar/internal/jev"
	"github.com/kryptokrates/nektar/internal/market"
	"github.com/kryptokrates/nektar/internal/memory"
	"github.com/kryptokrates/nektar/internal/reasoning"
	"github.com/kryptokrates/nektar/internal/server"
	"github.com/kryptokrates/nektar/internal/store"
)

const (
	Version          = "0.1.0"
	DefaultLocalPort = "18420"
)

var cliCommands = map[string]func([]string) error{
	"up":            cmdUp,
	"start":         cmdUp,
	"stop":          cmdStop,
	"serve":         cmdServe,
	"mcp":           cmdMCP,
	"hub":             cmdHub,
	"bstore-provider": cmdBstoreProvider,
	"payee":           cmdPayee,
	"memories":      cmdMemories,
	"ls":            cmdMemories,
	"switch":        cmdSwitch,
	"commit":        cmdCommit,
	"remember":      cmdRemember,
	"log":           cmdLog,
	"show":          cmdShow,
	"diff":          cmdDiff,
	"blame":         cmdBlame,
	"tree":          cmdTree,
	"rm":            cmdRm,
	"forget":        cmdForget,
	"branch":        cmdBranch,
	"merge":         cmdMerge,
	"tag":           cmdTag,
	"revert":        cmdRevert,
	"cherry-pick":   cmdCherryPick,
	"bisect":        cmdBisect,
	"checkout":      cmdCheckout,
	"export":        cmdExport,
	"publish":       cmdPublish,
	"bweb":          cmdBweb,
	"ingest":        cmdIngest,
	"watch":         cmdWatch,
	"unwatch":       cmdUnwatch,
	"box":           cmdSkill,
	"skill":         cmdSkill, // legacy alias for box
	"ontology":      cmdOntology,
	"recall":        cmdRecall,
	"anchor":        cmdAnchor,
	"verify":        cmdVerify,
	"status":        cmdStatus,
	"doctor":        cmdDoctor,
	"peers":         cmdPeers,
	"domain-docs":   cmdDomainDocs,
	"buy":           cmdBuy,
	"import":        cmdImport,
	"want":          cmdWant,
	"sell":          cmdSell,
	"ticker":        cmdTicker,
	"distill":       cmdDistill,
	"policy":        cmdPolicy,
	"wallet":        cmdWallet,
	"vault":         cmdVault,
	"bond":          cmdBond,
	"dock":          cmdDock,
	"hook":          cmdHook,
	"open":          cmdOpen,
	"backup":        cmdBackup,
	"service":       cmdService,
	"zk":            cmdZK,
	"check-mainnet": cmdCheckMainnet,
}

func main() {
	secpverify.Install()
	if len(os.Args) < 2 {
		printUsage()
		os.Exit(0)
	}
	cmd := os.Args[1]
	args := os.Args[2:]
	if cmd == "version" || cmd == "-v" || cmd == "--version" {
		fmt.Printf("nektar v%s (pure-Go single binary — LightBSV + Rúnar + Cedar + Mangle + go-workflows + MCP)\n", Version)
		return
	}
	fn, ok := cliCommands[cmd]
	if !ok {
		printUsage()
		os.Exit(2)
	}
	if err := fn(args); err != nil {
		fmt.Fprintf(os.Stderr, "nektar %s: %v\n", cmd, err)
		os.Exit(1)
	}
}

func printUsage() {
	fmt.Println(`nektar v0.1 — Verifiable, Git-native AI agent memory & autonomous capsule market on BSV

Get Started (25 seconds, zero Docker):
  nektar up             Start background daemon + auto-dock Claude/Codex/Hermes/OpenClaw/Cursor + live receipt check
                        Mainnet 1-liner:     nektar up --network main --confirm I_UNDERSTAND
                        BSV Desktop custody: nektar up --wallet client  (zero spending keys in Nektar)
  nektar stop           Gracefully stop the background Nektar daemon
  nektar serve          Run foreground daemon + Dashboard + MCP + L0 Proxy + Market (default testnet :18420)
  nektar open           Open the Nektar Dashboard in your browser
  nektar dock           Auto-detect & wire AI apps (Claude, Cursor, Codex, VS Code, Hermes, OpenClaw…)
  nektar wallet         Manage BRC-100 wallet (status | address [--qr] | sync | fund | send | sweep | fuel)

Git-Style Memory Lifecycle (operates on Memories; defaults to active HEAD memory):
  nektar memories       List all Memories with branches, commit counts, and BSV anchor/<N> UTXOs (alias: ls)
  nektar switch         Switch active HEAD memory/branch (` + "`nektar switch ops [working/s1] [-c]`" + `)
  nektar commit         Commit a text fact or file to a Memory (-m, -text, -file, -path, -branch, -anchor)
  nektar log            Show signed commit DAG & BSV NektarAnchor UTXOs ([memory] [-branch B] [-n 25])
  nektar show           Show commit metadata, BSV anchor note, and Myers unified diff ([memory] [ref])
  nektar diff           Show Myers unified diff between refs/anchors (` + "`nektar diff anchor/0..HEAD`" + `)
  nektar blame          Line-by-line blame with AuthorPub, ModelID, and BSV anchor/<N> ([memory] <path>)
  nektar tree           List encrypted/public entries and CHIRP refs in Memory tree ([memory] [-at ref])
  nektar branch         List or create Memory branches ([memory] [new-branch] [-from ref])
  nektar merge          LCA 3-way merge preserving encrypted blobs & parent UTXOs ([memory] <src-branch>)
  nektar tag            List or create signed immutable checkpoint tags ([memory] [tag] [-at ref])
  nektar revert         Append a non-destructive inverse commit ([memory] <ref>)
  nektar cherry-pick    Apply a commit across Memory branches via 3-way merge ([memory] <ref>)
  nektar bisect         O(log N) epistemic bisect to pinpoint when a claim entered history (-query "...")
  nektar rm             Non-destructively remove a path from HEAD tree ([memory] <path>)
  nektar forget         Crypto-shred a fragment's historical keys + write tombstone ([memory] <seq>)
  nektar checkout       Materialize a Memory as a standard .git workspace on disk ([memory] [-dir ./out])
  nektar anchor         Anchor unanchored commits onto BSV via NektarAnchor (auto-tags anchor/<N>)
  nektar export         Export a self-verifying .nkt Memory Capsule ([memory] [-since anchor/0] [-out f.nkt])
  nektar import         SPV-verify and 3-way merge a .nkt Capsule (<path-or-url.nkt> [-memory name])
  nektar verify         Verify a nektarr1.* receipt token, .nkt Capsule file, or local Memory chain

Recall, Ingestion & Capsule Market:
  nektar recall         Recall Cedar-authorized, decrypted fragments (-memory, -at anchor/0, -query, -spv)
  nektar ingest         Ingest a folder, vault, file, or https:// URL (--dry-run, -memory, --sell, -export)
  nektar watch          Index & watch a local codebase into a private code-* Memory for AST drift
  nektar ontology       Manage domain TBox ontologies, Bridge Shards & JevGraph extraction
  nektar buy            Buy a verified .nkt Capsule from active Hubs (auto-posts bounty on 0 immediate hits)
  nektar sell           Publish & sell a scrubbed Capsule (-memory, -text, -file, -price, -export)
  nektar want           Low-level market buy query (-domains, -question, -max, -zk, -zk-onchain)
  nektar ticker         Show standardized NMU-1 Commodity Ticker (sats/triple by ontology and grade)
  nektar payee          Manage LightBSV termsroute payee keys & batch-settle payments.jsonl
  nektar box            Publish, inspect & call pay-per-call WebAssembly blackboxes (publish | call | pack | list | run)
  nektar zk             Pure-Go gnark BN254 ZK tools (status | init | prove | verify | export-vk | ceremony)

Hub & Node Operations:
  nektar hub            Deploy/manage a LightBSV Overlay Host (up [--domain|--auto-ip|--tunnel|--native] | status | logs | down | run)
  nektar publish        Publish a Memory tree or directory onto real mined bstore + bweb token chains
  nektar bweb           Manage LightBSV bweb hosting races & checker (terms | advertise | race | check | advertised)
  nektar peers          Discover verified peers, bfinger handles, and LightBSV Overlay Hosts
  nektar domain-docs    Print LightBSV custom-domain bdns TXT + BRC-169 handle resolver setup instructions
  nektar policy         Manage operator trading policies (approve --preset buyer|seller|both | list | revoke)
  nektar mcp            Stdio MCP bridge (auto-connects & auto-starts shared daemon; zero lock contention)
  nektar hook           Native zero-Node Claude Code / Codex hooks (session-start | prefetch | verify-receipt)
  nektar doctor         Run full node health diagnosis (wallet, durable workflows, peers, cohort density & next steps)
  nektar check-mainnet  Verify Mainnet confirmation, dual-witness PoW headers, broadcaster & SpendGuard
  nektar status         Print node identity, wallet balance, memories, policy hash & SpendGuard state
  nektar vault / bond   Manage on-chain NektarAgentVault & NektarCheckpointBond covenants
  nektar backup         BRC-42 encrypted WAL-safe SQLite backups (now | verify | restore | status)
  nektar service        Cross-platform OS daemon supervision (install | start | stop | restart | status | uninstall)
  nektar version        Print build version`)
}

func envOr(key, fallback string) string {
	if v := strings.TrimSpace(os.Getenv(key)); v != "" {
		return v
	}
	return fallback
}

func envUint64(key string, fallback uint64) uint64 {
	if v := strings.TrimSpace(os.Getenv(key)); v != "" {
		if n, err := strconv.ParseUint(v, 10, 64); err == nil {
			return n
		}
	}
	return fallback
}

func parseCSVEnv(key string) []string {
	raw := strings.TrimSpace(os.Getenv(key))
	if raw == "" {
		return nil
	}
	var out []string
	for p := range strings.SplitSeq(raw, ",") {
		if p = strings.TrimSpace(p); p != "" {
			out = append(out, p)
		}
	}
	return out
}

func buildJevClientFromEnv(network string) (*jev.Client, string, string) {
	mode := strings.ToLower(strings.TrimSpace(envOr("NEKTAR_JEV_MODE", market.AIModeGated)))
	if mode == market.AIModeOff {
		return nil, mode, ""
	}
	timeoutMs := envUint64("NEKTAR_JEV_TIMEOUT_MS", 2500)
	cl, err := jev.NewClient(jev.Config{
		BaseURL:      os.Getenv("NEKTAR_JEV_BASE_URL"),
		Model:        os.Getenv("NEKTAR_JEV_MODEL"),
		Network:      network,
		AllowedHosts: parseCSVEnv("NEKTAR_JEV_ALLOWED_HOSTS"),
		Timeout:      time.Duration(timeoutMs) * time.Millisecond,
	})
	if err != nil {
		log.Printf("openweight jev client disabled: %v", err)
		return nil, mode, ""
	}
	privacy := envOr("NEKTAR_JEV_PRIVACY", market.PrivacyDisclosablePreview)
	return cl, mode, privacy
}

func buildJevMatcherFromEnv(network string) market.Matcher {
	cl, mode, privacy := buildJevClientFromEnv(network)
	if cl == nil {
		return nil
	}
	log.Printf("openweight matcher armed: endpoint=%s model=%s mode=%s privacy=%s (local keyless; falls back cleanly if offline)",
		cl.Health().Endpoint, cl.Model(), mode, privacy)
	return market.NewJevMatcher(cl, market.JevMatcherOptions{
		DefaultMode:        mode,
		DefaultPrivacyMode: privacy,
	})
}

func defaultDataDir() string {
	return defaultDataDirForNetwork(os.Getenv("NEKTAR_NETWORK"))
}

// defaultDataDirForNetwork isolates BSV Mainnet into ~/.nektar/main when no explicit
// NEKTAR_DATA_DIR is configured so testnet and mainnet wallets/SQLite databases never collide.
func defaultDataDirForNetwork(network string) string {
	if v := strings.TrimSpace(os.Getenv("NEKTAR_DATA_DIR")); v != "" {
		return v
	}
	home, _ := os.UserHomeDir()
	base := filepath.Join(home, ".nektar")
	if strings.EqualFold(strings.TrimSpace(network), "main") || strings.EqualFold(strings.TrimSpace(network), "mainnet") {
		return filepath.Join(base, "main")
	}
	return base
}

// detectDaemon resolves a live Nektar daemon across explicit overrides or any active network
// (~/.nektar/active-daemon.json, ~/.nektar/main, ~/.nektar) so Mainnet daemons are always found
// by zero-flag CLI commands, MCP stdio bridges, and hooks.
func detectDaemon(dataDirFlag, networkFlag string) (*server.DaemonInfo, bool) {
	if d := strings.TrimSpace(dataDirFlag); d != "" {
		return server.DetectLiveDaemon(d)
	}
	if n := strings.TrimSpace(networkFlag); n != "" {
		return server.DetectLiveDaemon(defaultDataDirForNetwork(n))
	}
	if d := strings.TrimSpace(os.Getenv("NEKTAR_DATA_DIR")); d != "" {
		return server.DetectLiveDaemon(d)
	}
	if n := strings.TrimSpace(os.Getenv("NEKTAR_NETWORK")); n != "" {
		return server.DetectLiveDaemon(defaultDataDirForNetwork(n))
	}
	return server.DetectAnyLiveDaemon("")
}

type runtimeBundle struct {
	mem     *memory.Service
	mkt     *market.Engine
	disc    *discovery.Service
	dataDir string
	closeFn func()
}

func openRuntime(ctx context.Context, networkOverride, dataDirOverride string, listenPort string) (*runtimeBundle, error) {
	net := networkOverride
	if net == "" {
		net = envOr("NEKTAR_NETWORK", "testnet")
	}
	dir := dataDirOverride
	isEphemeral := os.Getenv("NEKTAR_EPHEMERAL") == "1"
	if dir == "" {
		if isEphemeral {
			tmpDir, tmpErr := os.MkdirTemp("", "nektar-ephemeral-*")
			if tmpErr != nil {
				return nil, tmpErr
			}
			dir = tmpDir
		} else {
			dir = defaultDataDirForNetwork(net)
		}
	}
	if err := os.MkdirAll(dir, 0o750); err != nil {
		return nil, err
	}
	dbPath := filepath.Join(dir, "nektar.sqlite")
	if isEphemeral || (net == "memory" && dataDirOverride == "" && os.Getenv("NEKTAR_DATA_DIR") == "") {
		dbPath = ":memory:"
	}
	releaseLock := func() {}
	if dbPath != ":memory:" {
		var lockErr error
		releaseLock, lockErr = acquireInstanceLockIfUnheld(dir, "cli-runtime")
		if lockErr != nil {
			return nil, lockErr
		}
	}
	db, err := store.Open(dbPath) //nolint:contextcheck // store.Open has no context parameter
	if err != nil {
		releaseLock()
		return nil, err
	}
	maxFee := envUint64("NEKTAR_MAX_FEE_PER_TX", 0)
	if maxFee == 0 {
		maxFee = envUint64("NEKTAR_MAX_FEE_SATS_PER_TX", core.DefaultMaxFeeSatsPerTx)
	}
	maxDay := envUint64("NEKTAR_MAX_SPEND_PER_DAY", 0)
	if maxDay == 0 {
		maxDay = envUint64("NEKTAR_MAX_SPEND_SATS_DAY", 0)
	}
	if maxDay == 0 {
		maxDay = envUint64("NEKTAR_MAX_SPEND_SATS_PER_DAY", core.DefaultMaxSpendSatsDay)
	}
	minIntervalMs := envUint64("NEKTAR_MIN_BROADCAST_INTERVAL_MS", 0)
	hdrSrc := strings.TrimSpace(os.Getenv("NEKTAR_HEADERS_SOURCE"))
	port, err := chain.Open(ctx, chain.Config{
		Network:         net,
		DataDir:         dir,
		WalletMode:      envOr("NEKTAR_WALLET", "auto"),
		WalletWireURL:   envOr("NEKTAR_WALLET_WIRE_URL", "http://127.0.0.1:3321"),
		WalletProfile:   envOr("NEKTAR_WALLET_PROFILE", "standard"),
		FeeRateSatPerKB: envUint64("NEKTAR_FEE_RATE_SAT_KB", 0),
		HeaderSource:    hdrSrc,
		ChainSpec:       os.Getenv("NEKTAR_CHAIN_SPEC"),
		SettleSpec:      os.Getenv("NEKTAR_SETTLE_SPEC"),
		SettleDepth:     int(envInt64("NEKTAR_SETTLE_DEPTH", 0)),
		ArcadeKey:       os.Getenv("NEKTAR_ARCADE_KEY"),
		RPCUser:         os.Getenv("NEKTAR_RPC_USER"),
		RPCPass:         os.Getenv("NEKTAR_RPC_PASS"),
		WoCKey:          os.Getenv("NEKTAR_WOC_KEY"),
		MainnetConfirm:  os.Getenv("NEKTAR_MAINNET_CONFIRM"),
		SpendGuard: core.SpendGuardOpts{
			MaxFeeSatsPerTx: maxFee,
			MaxSpendSatsDay: maxDay,
			MinInterval:     time.Duration(minIntervalMs) * time.Millisecond,
		},
	})
	if err != nil {
		_ = db.Close() //nolint:contextcheck // store.DB.Close has no context parameter
		releaseLock()
		return nil, err
	}
	objStore, err := bstack.NewFileObjectStore(dir)
	if err != nil {
		_ = port.Close() //nolint:contextcheck // chain.Port.Close has no context parameter
		_ = db.Close()   //nolint:contextcheck // store.DB.Close has no context parameter
		releaseLock()
		return nil, err
	}
	if listenPort == "" {
		listenPort = envOr("NEKTAR_HTTP_PORT", DefaultLocalPort)
	}
	rawPublicURL := strings.TrimRight(strings.TrimSpace(os.Getenv("NEKTAR_PUBLIC_URL")), "/")
	rawVerifyBase := strings.TrimSpace(os.Getenv("NEKTAR_VERIFY_BASE"))
	verifyBase := memory.DefaultUniversalVerifyBaseURL
	switch {
	case rawVerifyBase != "":
		verifyBase = rawVerifyBase
	case rawPublicURL != "" && !strings.Contains(rawPublicURL, "127.0.0.1") && !strings.Contains(rawPublicURL, "localhost"):
		cleanPub := strings.TrimSuffix(rawPublicURL, "/v1/verify")
		verifyBase = cleanPub + "/verify#"
	default:
		if relay := strings.TrimSpace(os.Getenv("NEKTAR_PUBLIC_VERIFY_RELAY")); relay != "" && strings.ToLower(relay) != "off" {
			verifyBase = relay
		}
	}
	modelRelease := envOr("NEKTAR_MODEL_RELEASE", envOr("NEKTAR_MODEL_ID", Version))
	jevClient, _, _ := buildJevClientFromEnv(net)
	mem, err := memory.New(db, port, bstack.NewGroupRegistry(), objStore, memory.Config{ //nolint:contextcheck // memory.New has no context parameter
		VerifyBaseURL: verifyBase,
		ModelID: reasoning.ModelIdentity{
			Kind:     "api",
			Provider: envOr("NEKTAR_MODEL_PROVIDER", "nektar"),
			Release:  modelRelease,
		},
		JevEvaluator: jevClient,
	})
	if err != nil {
		_ = port.Close() //nolint:contextcheck // chain.Port.Close has no context parameter
		_ = db.Close()   //nolint:contextcheck // store.DB.Close has no context parameter
		releaseLock()
		return nil, err
	}
	mkt := market.NewEngine(mem, market.DefaultPolicy())                   //nolint:contextcheck // market.NewEngine has no context parameter
	if err := wireRuntimeMarketAndZK(db, mem, mkt, dir, net); err != nil { //nolint:contextcheck // helper calls non-ctx store/market/zk init
		_ = mem.Close()  //nolint:contextcheck // memory.Service.Close has no context parameter
		_ = port.Close() //nolint:contextcheck // chain.Port.Close has no context parameter
		_ = db.Close()   //nolint:contextcheck // store.DB.Close has no context parameter
		releaseLock()
		return nil, err
	}
	disc := discovery.New(mem, parseCSVEnv("NEKTAR_MARKET_HOSTS"), nil) //nolint:contextcheck // discovery.New has no context parameter
	return &runtimeBundle{
		mem:     mem,
		mkt:     mkt,
		disc:    disc,
		dataDir: dir,
		closeFn: func() { //nolint:contextcheck // Close methods have no context parameter
			_ = mem.Close()
			_ = port.Close()
			_ = db.Close()
			releaseLock()
		},
	}, nil
}

func wireRuntimeMarketAndZK(db *store.DB, mem *memory.Service, mkt *market.Engine, dir, net string) error {
	zkEng, zkErr := buildZKEngineFromEnv(dir, net)
	if zkErr != nil {
		return fmt.Errorf("init ZK engine: %w", zkErr)
	}
	mem.SetZKEngine(zkEng)
	mkt.SetZKEngine(zkEng)
	if pinnedOp := strings.TrimSpace(os.Getenv("NEKTAR_OPERATOR_PUBKEY")); pinnedOp != "" {
		mkt.Policy().SetPinnedOperatorPub(pinnedOp)
	}
	if err := market.SyncPolicyFromDB(db, mkt.Policy()); err != nil {
		return fmt.Errorf("sync operator policies from db: %w", err)
	}
	if killActive(dir) {
		if err := mkt.Policy().SetKillSwitchChecked(true); err != nil {
			return fmt.Errorf("persist active kill switch: %w", err)
		}
	}
	return nil
}

func killActive(dataDir string) bool {
	if v := strings.ToLower(strings.TrimSpace(os.Getenv("NEKTAR_KILL"))); v == "1" || v == "true" || v == "yes" {
		return true
	}
	if dataDir != "" {
		if _, err := os.Stat(filepath.Join(dataDir, "KILL")); err == nil {
			return true
		}
		// Global emergency stop: if running isolated Mainnet under ~/.nektar/main, also honor parent ~/.nektar/KILL.
		clean := filepath.Clean(dataDir)
		parent := filepath.Dir(clean)
		if strings.EqualFold(filepath.Base(clean), "main") && strings.EqualFold(filepath.Base(parent), ".nektar") {
			if _, err := os.Stat(filepath.Join(parent, "KILL")); err == nil {
				return true
			}
		}
	}
	return false
}

func parseToolPricesEnv(raw string) map[string]uint64 {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return nil
	}
	out := make(map[string]uint64)
	for part := range strings.SplitSeq(raw, ",") {
		k, v, ok := strings.Cut(strings.TrimSpace(part), "=")
		if !ok {
			continue
		}
		if sats, err := strconv.ParseUint(strings.TrimSpace(v), 10, 64); err == nil && sats > 0 {
			out[strings.TrimSpace(k)] = sats
		}
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

func extractPort(listenAddr string) (int, string) {
	_, portStr, err := net.SplitHostPort(listenAddr)
	if err != nil {
		portStr = strings.TrimPrefix(listenAddr, ":")
	}
	p, _ := strconv.Atoi(portStr)
	if p == 0 {
		p = 18420
		portStr = DefaultLocalPort
	}
	return p, portStr
}

func printJSON(v any) error {
	enc := json.NewEncoder(os.Stdout)
	enc.SetIndent("", "  ")
	return enc.Encode(v)
}
