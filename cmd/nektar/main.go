package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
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

// defaultCLICommands defines the 10 core Provable Agent Memory commands shown in `nektar --help`.
var defaultCLICommands = []string{
	"serve", "up", "down", "dock",
	"remember", "recall", "prove", "verify",
	"status", "wallet",
}

// canonicalCLICommands registers all user-callable top-level CLI commands (core + extended).
var canonicalCLICommands = map[string]func([]string) error{
	"serve":    cmdServe,
	"up":       cmdUp,
	"down":     cmdStop,
	"dock":     cmdDock,
	"remember": cmdRemember,
	"recall":   cmdRecall,
	"ask":      cmdAsk,
	"prove":    cmdProve,
	"verify":   cmdVerify,
	"status":   cmdStatus,
	"wallet":   cmdWallet,
	"mem":      cmdMem,
	"doctor":   cmdDoctor,
	"market":   cmdMarket,
	"box":      cmdSkill,
	"hub":      cmdHub,
	"handle":   cmdHandle,
	"ops":      cmdOps,
}

// runtimeEntrypoints preserves machine-invoked protocol/infra entrypoints
// (IDE stdio `nektar mcp`, IDE `nektar hook`, systemd/Docker `nektar service`, CI `nektar version`).
var runtimeEntrypoints = map[string]func([]string) error{
	"mcp":     cmdMCP,
	"hook":    cmdHook,
	"service": cmdService,
	"version": cmdVersion,
}

func resolveCLICommand(name string) (func([]string) error, bool) {
	if fn, ok := canonicalCLICommands[name]; ok {
		return fn, true
	}
	if fn, ok := runtimeEntrypoints[name]; ok {
		return fn, true
	}
	return nil, false
}

func runHelpCommand(cmd string, args []string) int {
	if cmd == "--help-all" {
		printUsageAll()
		return 0
	}
	if len(args) > 0 && (args[0] == "-a" || args[0] == "--all" || args[0] == "all") {
		printUsageAll()
		return 0
	}
	if len(args) > 0 {
		if subFn, subOK := resolveCLICommand(args[0]); subOK {
			helpArgs := append([]string(nil), args[1:]...)
			helpArgs = append(helpArgs, "--help")
			if err := subFn(helpArgs); err != nil && !errors.Is(err, flag.ErrHelp) {
				fmt.Fprintf(os.Stderr, "nektar %s: %v\n", args[0], err)
				return 1
			}
			return 0
		}
	}
	if envMarketEnabled() {
		printUsageAll()
	} else {
		printUsage()
	}
	return 0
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
	if cmd == "-h" || cmd == "--help" || cmd == "--help-all" || cmd == "help" {
		os.Exit(runHelpCommand(cmd, args))
	}
	if cmd == "-v" || cmd == "--version" {
		if err := cmdVersion(args); err != nil {
			fmt.Fprintf(os.Stderr, "error: %v\n", err)
			os.Exit(1)
		}
		return
	}
	fn, ok := resolveCLICommand(cmd)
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
	fmt.Println(`nektar v0.1 — Provable memory & offline-verifiable receipts for AI agents

Usage: nektar <command> [flags]

Server & AI Integration:
  serve       Run Nektar MCP & HTTP server in foreground (127.0.0.1:18420 mainnet | :18430 testnet)
  up          Start background Nektar daemon & auto-dock AI apps (follows BSV Wallet or Mainnet; --testnet | --offline)
  down        Stop running background Nektar daemon (--uninstall-service)
  dock        Connect AI apps & MCP clients (Claude, Cursor, Codex, VS Code, OpenAI…)

Provable Memory Loop (remember -> anchor -> prove -> verify):
  remember    Store a signed memory fact or file (auto-batched to BSV)
  recall      Search memories with hybrid BM25 + semantic + time-travel recall
  prove       Generate a standalone third-party receipt file (.receipt.json) for a query or token
  verify      Verify a .receipt.json file, nektarr1.* token, or .nkt capsule offline

Node & Funding:
  status      Show live node identity, network, wallet balance & anchored Memories
  wallet      BRC-100 wallet & network profile: status | address | fund | sync | sweep | network

Run 'nektar <command> --help' for options, or 'nektar help --all' for Git VCS (mem), market, box & hub commands.`)
}

func printUsageAll() {
	printUsage()
	fmt.Println(`
Market, Boxes, Hubs, Git VCS & Diagnostics:
  ask         Ask a question grounded in your Memories with underlined clickable terminal links (` + "`nektar ask --help`" + `)
  mem         Git-style Memory VCS, branches, merge, diff, ingest, watch & embeddings (` + "`nektar mem --help`" + `)
  doctor      Run health & pre-flight checks (--mainnet | --hub | --strict)
  market      Capsule market: search | buy | sell | standing | ticker | policy (` + "`nektar market --help`" + `)
  box         Pay-per-call WASM Boxes: list | publish | call | run | pack | pipeline (` + "`nektar box --help`" + `)
  hub         Discovery Hubs & overlay infra: list | join | leave | up | down | status
  handle      Human identity (<name>@nektar.run): claim | show | resolve | rotate
  ops         Maintenance: backup | service | zk | seed | version | upgrade`)
}

func envMarketEnabled() bool {
	v := strings.ToLower(strings.TrimSpace(os.Getenv("NEKTAR_ENABLE_MARKET")))
	if v == "0" || v == "false" || v == "no" || v == "off" {
		return false
	}
	return true
}

func envZKEnabled() bool {
	v := strings.ToLower(strings.TrimSpace(os.Getenv("NEKTAR_ENABLE_ZK")))
	return v == "1" || v == "true" || v == "yes"
}

func resolveDefaultToolProfile(enableMarket bool) string {
	if p := strings.TrimSpace(os.Getenv("NEKTAR_TOOL_PROFILE")); p != "" {
		return p
	}
	if enableMarket {
		return "agent"
	}
	return "memory"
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

// registerNetworkFlags attaches consistent --network and --mainnet flags to fs.
func registerNetworkFlags(fs *flag.FlagSet, defaultNet string) func() string {
	netFlag := fs.String("network", defaultNet, "Network override (main|testnet|regtest|memory; default follows BSV Wallet or main)")
	mainnetFlag := fs.Bool("mainnet", false, "Shorthand for --network main")
	testnetFlag := fs.Bool("testnet", false, "Shorthand for --network testnet")
	return func() string {
		visitedNet := false
		fs.Visit(func(f *flag.Flag) {
			if f.Name == "network" {
				visitedNet = true
			}
		})
		if *testnetFlag && (!visitedNet || strings.TrimSpace(*netFlag) == "") {
			return "testnet"
		}
		if *mainnetFlag && (!visitedNet || strings.TrimSpace(*netFlag) == "") {
			return "main"
		}
		return strings.TrimSpace(*netFlag)
	}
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

func persistActiveNetworkProfile(effectiveNet, _ string) error {
	norm := core.NormalizeNetworkDefault(effectiveNet)
	return core.WriteActiveProfile("", core.ActiveProfile{
		Network:        norm,
		MainnetConfirm: norm == "main",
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
	if info, ok := server.DetectLiveDaemon(defaultDataDirForNetwork("main")); ok {
		return info, true
	}
	if info, ok := server.DetectLiveDaemon(defaultDataDirForNetwork("testnet")); ok {
		return info, true
	}
	return server.DetectAnyLiveDaemon(defaultDataDirForNetwork("main"))
}

// detectAllLiveDaemons enumerates all currently reachable local profile daemons (main, testnet, regtest)
// deduplicated by URL so CLI commands like `verify` can auto-fallback and warn on multi-daemon hosts.
func detectAllLiveDaemons() []*server.DaemonInfo {
	seen := make(map[string]bool, 3)
	var out []*server.DaemonInfo
	for _, netName := range []string{"main", "testnet", "regtest"} {
		if info, ok := server.DetectLiveDaemon(defaultDataDirForNetwork(netName)); ok && info != nil {
			key := strings.TrimRight(info.URL, "/")
			if key == "" || seen[key] {
				continue
			}
			seen[key] = true
			out = append(out, info)
		}
	}
	return out
}

type runtimeBundle struct {
	mem     *memory.Service
	mkt     *market.Engine
	disc    *discovery.Service
	dataDir string
	closeFn func()
}

// resolveEffectiveNetworkForDir resolves the target network without leaking the user's global
// ~/.nektar/active-profile.json into an explicitly isolated data directory (NEKTAR_DATA_DIR or -data-dir).
func resolveEffectiveNetworkForDir(flagNet, dataDirOverride string) string {
	if n := core.NormalizeNetwork(flagNet); n != "" {
		return n
	}
	if n := core.NormalizeNetwork(os.Getenv("NEKTAR_NETWORK")); n != "" {
		return n
	}
	explicitDir := strings.TrimSpace(dataDirOverride)
	if explicitDir == "" {
		explicitDir = strings.TrimSpace(os.Getenv("NEKTAR_DATA_DIR"))
	}
	if explicitDir != "" {
		if sentNet, ok, err := core.ReadDataDirSentinel(explicitDir); err == nil && ok && sentNet != "" {
			return sentNet
		}
		return "main"
	}
	return core.ResolveEffectiveNetwork("", "")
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
	return chain.Config{
		Network:                  net,
		DataDir:                  dir,
		WalletMode:               strings.TrimSpace(os.Getenv("NEKTAR_WALLET")),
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
		RPCUser:                  os.Getenv("NEKTAR_RPC_USER"),
		RPCPass:                  os.Getenv("NEKTAR_RPC_PASS"),
		WoCKey:                   os.Getenv("NEKTAR_WOC_KEY"),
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
	net := resolveEffectiveNetworkForDir(networkOverride, dataDirOverride)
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
	if !zkEng.Enabled() && db != nil {
		var saved struct {
			ExperimentalZKEnabled bool `json:"experimentalZkEnabled"`
		}
		if ok, _ := db.GetJSON("zk_policy_v1", &saved); ok && saved.ExperimentalZKEnabled {
			zkEng.SetEnabled(true)
		}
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
