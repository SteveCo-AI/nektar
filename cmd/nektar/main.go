package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"log"
	"net"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/lightwebinc/overlay-bridge/pkg/secpverify"

	"github.com/kryptokrates/nektar/internal/bstack"
	"github.com/kryptokrates/nektar/internal/buildinfo"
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

const DefaultLocalPort = "18420"

// Version mirrors buildinfo.Version (and remains a `var` so legacy `-ldflags "-X main.Version=..."` also works).
var Version = "0.1.0"

func syncBuildVersion() {
	if Version != "" && Version != "0.1.0" && buildinfo.Version == "0.1.0" {
		buildinfo.Version = Version
	}
	Version = buildinfo.CleanVersion()
}

var cliCommands = map[string]func([]string) error{
	"init":             cmdInit,
	"up":               cmdUp,
	"start":            cmdUp,
	"stop":             cmdStop,
	"switch-network":   cmdSwitchNetwork,
	"serve":            cmdServe,
	"mcp":              cmdMCP,
	"hub":              cmdHub,
	"bstore-provider":  cmdBstoreProvider,
	"payee":            cmdPayee,
	"moderate":         cmdModerate,
	"memories":         cmdMemories,
	"ls":               cmdMemories,
	"switch":           cmdSwitch,
	"commit":           cmdCommit,
	"remember":         cmdRemember,
	"log":              cmdLog,
	"show":             cmdShow,
	"diff":             cmdDiff,
	"blame":            cmdBlame,
	"tree":             cmdTree,
	"rm":               cmdRm,
	"forget":           cmdForget,
	"branch":           cmdBranch,
	"merge":            cmdMerge,
	"tag":              cmdTag,
	"revert":           cmdRevert,
	"cherry-pick":      cmdCherryPick,
	"bisect":           cmdBisect,
	"checkout":         cmdCheckout,
	"export":           cmdExport,
	"publish":          cmdPublish,
	"bweb":             cmdBweb,
	"ingest":           cmdIngest,
	"watch":            cmdWatch,
	"unwatch":          cmdUnwatch,
	"box":              cmdSkill,
	"skill":            cmdSkill, // legacy alias for box
	"ontology":         cmdOntology,
	"recall":           cmdRecall,
	"anchor":           cmdAnchor,
	"verify":           cmdVerify,
	"status":           cmdStatus,
	"doctor":           cmdDoctor,
	"peers":            cmdPeers,
	"handle":           cmdHandle,
	"domain-docs":      cmdDomainDocs,
	"buy":              cmdBuy,
	"import":           cmdImport,
	"want":             cmdWant,
	"sell":             cmdSell,
	"ticker":           cmdTicker,
	"distill":          cmdDistill,
	"policy":           cmdPolicy,
	"wallet":           cmdWallet,
	"vault":            cmdVault,
	"bond":             cmdBond,
	"dock":             cmdDock,
	"hook":             cmdHook,
	"open":             cmdOpen,
	"backup":           cmdBackup,
	"service":          cmdService,
	"zk":               cmdZK,
	"check-mainnet":    cmdCheckMainnet,
	"canary":           cmdCanary,
	"seed":             cmdSeed,
	"version":          cmdVersion,
	"upgrade":          cmdUpgrade,
}

func main() {
	syncBuildVersion()
	secpverify.Install()
	if len(os.Args) < 2 {
		printUsage()
		os.Exit(0)
	}
	cmd := os.Args[1]
	args := os.Args[2:]
	if cmd == "-h" || cmd == "--help" || cmd == "help" {
		if len(args) > 0 {
			if subFn, subOK := cliCommands[args[0]]; subOK {
				_ = subFn([]string{"--help"})
				os.Exit(0)
			}
		}
		printUsage()
		os.Exit(0)
	}
	if cmd == "version" || cmd == "-v" || cmd == "--version" {
		if err := cmdVersion(args); err != nil {
			fmt.Fprintf(os.Stderr, "error: %v\n", err)
			os.Exit(1)
		}
		return
	}
	fn, ok := cliCommands[cmd]
	if !ok {
		printUsage()
		os.Exit(2)
	}
	if err := fn(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			os.Exit(0)
		}
		fmt.Fprintf(os.Stderr, "nektar %s: %v\n", cmd, err)
		os.Exit(1)
	}
}

func printUsage() {
	fmt.Println(`nektar v0.1 — Versioned Memories, tradable Capsules, pay-per-call WASM Boxes & verifiable Receipts

Get Started (< 3 seconds, zero Docker, Dual-Port Mainnet :18420 / Testnet :18430):
  nektar init           Instant offline workspace + wallet + policy + AI dock + local nektarr1.* receipt check
  nektar up             Start background daemon + auto-dock Claude/Codex/Hermes/OpenClaw/Cursor + live receipt check
                        Mainnet 1-liner:     nektar up --mainnet --confirm I_UNDERSTAND  (isolated ~/.nektar/main :18420)
                        BSV Desktop custody: nektar up --wallet client  (zero spending keys in Nektar)
  nektar switch-network Toggle active BSV network profile (main :18420 <-> test :18430) across CLI, MCP & reboots
  nektar stop           Gracefully stop the background Nektar daemon
  nektar serve          Run foreground daemon + Dashboard + MCP + L0 Proxy + Market (main :18420 | testnet :18430)
  nektar open           Open the Nektar Dashboard in your browser
  nektar dock           Auto-detect & dock AI apps (Claude, Cursor, Codex, VS Code, Hermes, OpenClaw…)
  nektar wallet         Manage wallet (status | address [--qr] | sync | fund | send | sweep | fuel)

Memories & Capsules (Git-style versioned knowledge; defaults to active HEAD Memory):
  nektar memories       List all Memories with branches, commit counts, and BSV anchor/<N> tags (alias: ls)
  nektar switch         Switch active HEAD Memory/branch (` + "`nektar switch ops [working/s1] [-c]`" + `)
  nektar commit         Commit a text fact or file to a Memory (-m, -text, -file, -path, -branch, -anchor)
  nektar log            Show signed commit history & BSV anchors ([memory] [-branch B] [-n 25])
  nektar show           Show commit metadata, BSV anchor note, and unified diff ([memory] [ref])
  nektar diff           Show unified diff between refs/anchors (` + "`nektar diff anchor/0..HEAD`" + `)
  nektar blame          Line-by-line blame with AuthorPub, ModelID, and BSV anchor/<N> ([memory] <path>)
  nektar tree           List encrypted/public entries in a Memory tree ([memory] [-at ref])
  nektar branch         List or create Memory branches ([memory] [new-branch] [-from ref])
  nektar merge          3-way merge preserving encrypted blobs & lineage ([memory] <src-branch>)
  nektar tag            List or create signed immutable checkpoint tags ([memory] [tag] [-at ref])
  nektar revert         Append a non-destructive inverse commit ([memory] <ref>)
  nektar cherry-pick    Apply a commit across Memory branches via 3-way merge ([memory] <ref>)
  nektar bisect         O(log N) bisect to pinpoint when a claim entered history (-query "...")
  nektar rm             Non-destructively remove a path from HEAD tree ([memory] <path>)
  nektar forget         Crypto-shred a fragment's historical keys + write tombstone ([memory] <seq>)
  nektar checkout       Materialize a Memory as a standard .git workspace on disk ([memory] [-dir ./out])
  nektar anchor         Anchor unanchored commits onto BSV (auto-tags anchor/<N>)
  nektar export         Export a self-verifying .nkt Capsule ([memory] [-since anchor/0] [-out f.nkt])
  nektar import         Verify and 3-way merge a .nkt Capsule (<path-or-url.nkt> [-memory name])
  nektar verify         Verify a Memory Receipt (nektarr1.*), Box Receipt (nektarx1.*), .nkt Capsule, or Memory chain

Recall, Capsules & Pay-Per-Call WASM Boxes:
  nektar recall         Recall authorized, decrypted facts (-memory, -at anchor/0, -query, -spv)
  nektar ingest         Ingest a folder, vault, file, or https:// URL (--dry-run, -memory, --sell, -export)
  nektar watch          Index & watch a local codebase into a private code-* Memory for AST drift
  nektar ontology       Manage domain ontologies & knowledge-graph extraction
  nektar buy            Buy a verified .nkt Capsule from active Hubs (auto-posts bounty if none exists)
  nektar sell           Publish & sell a scrubbed .nkt Capsule (-memory, -text, -file, -price, -export)
  nektar want           Low-level market buy query (-domains, -question, -max, -zk, -zk-onchain)
  nektar box            Publish, inspect & call pay-per-call WebAssembly Boxes (publish | call | pack | list | run)
  nektar ticker         Show standardized NMU-1 price ticker (sats/triple by ontology and grade)
  nektar payee          Manage paywall payee keys & batch-settle payments.jsonl
  nektar zk             Pure-Go gnark BN254 ZK tools (status | init | prove | verify | export-vk | ceremony)

Hubs & Node Operations:
  nektar hub            Connect to or deploy a Nektar Hub (list | join | leave | up | status | logs | down | template | run)
  nektar peers          Alias for discovering peers, handles, and Hubs (` + "`nektar hub list`" + `)
  nektar publish        Publish a Memory tree or directory onto a verifiable bweb site
  nektar bweb           Manage bweb site hosting races & verification (terms | advertise | race | check | advertised)
  nektar domain-docs    Print custom-domain DNS + handle resolver setup instructions
  nektar policy         Manage operator spending policies (approve --preset buyer|seller|both | list | revoke)
  nektar mcp            Stdio MCP bridge (auto-connects & auto-starts shared daemon for active network)
  nektar hook           Native Claude Code / Codex hooks (session-start | prefetch | verify-receipt)
  nektar doctor         Run full node health diagnosis (wallet, workflows, Hubs, peers & next steps)
  nektar check-mainnet  Verify Mainnet confirmation, dual-witness PoW headers, broadcaster & SpendGuard
  nektar status         Print node identity, wallet balance, Memories, policy hash & SpendGuard state
  nektar vault / bond   Manage on-chain agent vault & checkpoint bond covenants
  nektar backup         Encrypted WAL-safe backups (create | now | verify | restore | status)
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

const (
	maxCapsuleFileBytes = 128 << 20 // 128 MiB pre-stat bound on .nkt capsules & AuditBundles
	maxWasmFileBytes    = 32 << 20  // 32 MiB pre-stat bound on .wasm Box binaries
)

// registerNetworkFlags attaches consistent --network and --mainnet flags to fs.
func registerNetworkFlags(fs *flag.FlagSet, defaultNet string) func() string {
	netFlag := fs.String("network", defaultNet, "Network override (testnet|main|regtest|memory)")
	mainnetFlag := fs.Bool("mainnet", false, "Shorthand for --network main")
	return func() string {
		if *mainnetFlag {
			visitedNet := false
			fs.Visit(func(f *flag.Flag) {
				if f.Name == "network" {
					visitedNet = true
				}
			})
			if !visitedNet || strings.TrimSpace(*netFlag) == "" {
				return "main"
			}
		}
		return strings.TrimSpace(*netFlag)
	}
}

func readBoundedFile(path string, maxBytes int64, kind string) ([]byte, error) {
	st, err := os.Stat(path)
	if err != nil {
		return nil, err
	}
	if st.IsDir() {
		return nil, fmt.Errorf("%s %q is a directory", kind, path)
	}
	if st.Size() > maxBytes {
		return nil, fmt.Errorf("%s %q size %d bytes exceeds maximum %d bytes (%d MiB)", kind, path, st.Size(), maxBytes, maxBytes>>20)
	}
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	raw, err := io.ReadAll(io.LimitReader(f, maxBytes+1))
	if err != nil {
		return nil, err
	}
	if int64(len(raw)) > maxBytes {
		return nil, fmt.Errorf("%s %q exceeds maximum %d bytes (%d MiB)", kind, path, maxBytes, maxBytes>>20)
	}
	return raw, nil
}

func checkCapsulePathBounded(src string) error {
	s := strings.TrimSpace(src)
	if s == "" || strings.HasPrefix(s, "https://") || strings.HasPrefix(s, "http://") || strings.HasPrefix(s, "chirp://") {
		return nil
	}
	st, err := os.Stat(s)
	if err != nil || st.IsDir() {
		return nil
	}
	if st.Size() > maxCapsuleFileBytes {
		return fmt.Errorf(".nkt capsule %q size %d bytes exceeds maximum %d bytes (%d MiB)", s, st.Size(), maxCapsuleFileBytes, maxCapsuleFileBytes>>20)
	}
	return nil
}

func defaultDataDir() string {
	return defaultDataDirForNetwork("")
}

// defaultDataDirForNetwork isolates every BSV network into its own subdirectory under ~/.nektar/
// (~/.nektar/main, ~/.nektar/test, ~/.nektar/regtest) with automatic legacy root Testnet migration.
func defaultDataDirForNetwork(network string) string {
	if v := strings.TrimSpace(os.Getenv("NEKTAR_DATA_DIR")); v != "" {
		return v
	}
	effectiveNet := core.ResolveEffectiveNetwork(network, "")
	if effectiveNet == "testnet" {
		_, _ = core.MigrateLegacyRootTestnetDir("")
	}
	return core.ProfileDataDir("", effectiveNet)
}

func shouldPersistActiveProfile(dataDirFlag, effectiveNet string) bool {
	if core.NormalizeNetwork(effectiveNet) == "memory" || os.Getenv("NEKTAR_EPHEMERAL") == "1" {
		return false
	}
	if strings.TrimSpace(os.Getenv("NEKTAR_HOME")) != "" {
		return true
	}
	return strings.TrimSpace(dataDirFlag) == "" && strings.TrimSpace(os.Getenv("NEKTAR_DATA_DIR")) == ""
}

func persistActiveNetworkProfile(effectiveNet, confirm string) error {
	norm := core.NormalizeNetworkDefault(effectiveNet)
	prev, _ := core.ReadActiveProfile("")
	confirmedMain := prev.MainnetConfirm || (norm == "main" && strings.TrimSpace(confirm) == "I_UNDERSTAND")
	return core.WriteActiveProfile("", core.ActiveProfile{
		Network:        norm,
		MainnetConfirm: confirmedMain,
	})
}

// detectDaemon resolves a live Nektar daemon honoring explicit flags/env first, then the persisted
// ~/.nektar/active-profile.json selector so Mainnet (:18420) and Testnet (:18430) never cross-route.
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
	if prof, ok := core.ReadActiveProfile(""); ok && prof.Network != "" {
		return server.DetectLiveDaemon(defaultDataDirForNetwork(prof.Network))
	}
	if info, ok := server.DetectLiveDaemon(defaultDataDirForNetwork("testnet")); ok {
		return info, true
	}
	if info, ok := server.DetectLiveDaemon(defaultDataDirForNetwork("main")); ok {
		return info, true
	}
	return server.DetectAnyLiveDaemon(defaultDataDirForNetwork("testnet"))
}

type runtimeBundle struct {
	mem     *memory.Service
	mkt     *market.Engine
	disc    *discovery.Service
	dataDir string
	closeFn func()
}

func buildChainConfigForRuntime(net, dir string) chain.Config {
	spec := core.SpecForNetwork(net)
	maxFee := envUint64("NEKTAR_MAX_FEE_PER_TX", 0)
	if maxFee == 0 {
		maxFee = envUint64("NEKTAR_MAX_FEE_SATS_PER_TX", spec.MaxFeePerTx)
	}
	maxDay := envUint64("NEKTAR_MAX_SPEND_PER_DAY", 0)
	if maxDay == 0 {
		maxDay = envUint64("NEKTAR_MAX_SPEND_SATS_DAY", 0)
	}
	if maxDay == 0 {
		maxDay = envUint64("NEKTAR_MAX_SPEND_SATS_PER_DAY", spec.MaxSpendDay)
	}
	minIntervalMs := envUint64("NEKTAR_MIN_BROADCAST_INTERVAL_MS", 0)
	mainnetConfirm := strings.TrimSpace(os.Getenv("NEKTAR_MAINNET_CONFIRM"))
	if mainnetConfirm == "" && net == "main" {
		if prof, ok := core.ReadActiveProfile(""); ok && prof.Network == "main" && prof.MainnetConfirm {
			mainnetConfirm = "I_UNDERSTAND"
		}
	}
	return chain.Config{
		Network:                  net,
		DataDir:                  dir,
		WalletMode:               envOr("NEKTAR_WALLET", "embedded"),
		WalletWireURL:            envOr("NEKTAR_WALLET_WIRE_URL", "http://127.0.0.1:3321"),
		WalletProfile:            envOr("NEKTAR_WALLET_PROFILE", "standard"),
		FeeRateSatPerKB:          envUint64("NEKTAR_FEE_RATE_SAT_KB", 0),
		HeaderSource:             strings.TrimSpace(os.Getenv("NEKTAR_HEADERS_SOURCE")),
		ChainSpec:                os.Getenv("NEKTAR_CHAIN_SPEC"),
		SettleSpec:               os.Getenv("NEKTAR_SETTLE_SPEC"),
		SettleDepth:              int(envInt64("NEKTAR_SETTLE_DEPTH", 0)),
		ZeroConfMaxSats:          envUint64("NEKTAR_ZERO_CONF_MAX_SATS", 0),
		ZeroConfMaxAggregateSats: envUint64("NEKTAR_ZERO_CONF_AGG_SATS", 0),
		ArcadeKey:                os.Getenv("NEKTAR_ARCADE_KEY"),
		RPCUser:         os.Getenv("NEKTAR_RPC_USER"),
		RPCPass:         os.Getenv("NEKTAR_RPC_PASS"),
		WoCKey:          os.Getenv("NEKTAR_WOC_KEY"),
		MainnetConfirm:  mainnetConfirm,
		SpendGuard: core.SpendGuardOpts{
			MaxFeeSatsPerTx: maxFee,
			MaxSpendSatsDay: maxDay,
			MinInterval:     time.Duration(minIntervalMs) * time.Millisecond,
			Burst:           spec.BroadcastBurst,
		},
	}
}

func resolveVerifyBaseURL(net, listenPort, rawPublicURL string) string {
	if rawVerifyBase := strings.TrimSpace(os.Getenv("NEKTAR_VERIFY_BASE")); rawVerifyBase != "" {
		return rawVerifyBase
	}
	if rawPublicURL != "" && !strings.Contains(rawPublicURL, "127.0.0.1") && !strings.Contains(rawPublicURL, "localhost") {
		cleanPub := strings.TrimSuffix(rawPublicURL, "/v1/verify")
		return cleanPub + "/verify#"
	}
	if relay := strings.TrimSpace(os.Getenv("NEKTAR_PUBLIC_VERIFY_RELAY")); relay != "" && strings.ToLower(relay) != "off" {
		return relay
	}
	defPort := strings.TrimSpace(listenPort)
	if defPort == "" || defPort == "0" {
		defPort = core.DefaultPortForNetwork(net)
	}
	localListen := strings.TrimSpace(envOr("NEKTAR_HTTP_LISTEN", "127.0.0.1:"+defPort))
	if strings.HasPrefix(localListen, ":") {
		localListen = "127.0.0.1" + localListen
	}
	return "http://" + localListen + "/v1/verify"
}

func openRuntime(ctx context.Context, networkOverride, dataDirOverride string, listenPort string) (*runtimeBundle, error) {
	net := core.ResolveEffectiveNetwork(networkOverride, "")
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
		if sErr := core.VerifyOrInitDataDirSentinel(dir, net); sErr != nil {
			releaseLock()
			return nil, sErr
		}
	}
	db, err := store.Open(dbPath) //nolint:contextcheck // store.Open has no context parameter
	if err != nil {
		releaseLock()
		return nil, err
	}
	port, err := chain.Open(ctx, buildChainConfigForRuntime(net, dir))
	if err != nil {
		_ = db.Close() //nolint:contextcheck // store.DB.Close has no context parameter
		releaseLock()
		return nil, err
	}
	rawPublicURL := strings.TrimRight(strings.TrimSpace(os.Getenv("NEKTAR_PUBLIC_URL")), "/")
	objStore, err := bstack.OpenNativeBackendStore(filepath.Join(dir, "chirp"), rawPublicURL)
	if err != nil {
		_ = port.Close() //nolint:contextcheck // chain.Port.Close has no context parameter
		_ = db.Close()   //nolint:contextcheck // store.DB.Close has no context parameter
		releaseLock()
		return nil, err
	}
	verifyBase := resolveVerifyBaseURL(net, listenPort, rawPublicURL)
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
		// Global emergency stop: if running isolated profile under ~/.nektar/<main|test|regtest>, also honor parent ~/.nektar/KILL.
		clean := filepath.Clean(dataDir)
		parent := filepath.Dir(clean)
		sub := strings.ToLower(filepath.Base(clean))
		if (sub == "main" || sub == "test" || sub == "regtest") &&
			(strings.EqualFold(filepath.Base(parent), ".nektar") || strings.EqualFold(parent, filepath.Clean(core.NektarBaseDir()))) {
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
