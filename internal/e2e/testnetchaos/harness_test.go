//go:build testnet_chaos

// Package testnetchaos_test runs 10 holistic, chaotic end-to-end integration suites
// against live BSV Testnet3, live https://testnet.nektar.run, and co-spawned local
// Testnet3 replica Hubs fronted by a programmable chaos reverse proxy.
package testnetchaos_test

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	ec "github.com/bsv-blockchain/go-sdk/primitives/ec"
	"github.com/bsv-blockchain/go-sdk/script"
	"github.com/bsv-blockchain/go-sdk/transaction"
	"github.com/bsv-blockchain/go-sdk/transaction/template/p2pkh"

	"github.com/kryptokrates/nektar/internal/bstack"
	"github.com/kryptokrates/nektar/internal/chain"
	"github.com/kryptokrates/nektar/internal/core"
	"github.com/kryptokrates/nektar/internal/discovery"
	"github.com/kryptokrates/nektar/internal/eventbus"
	"github.com/kryptokrates/nektar/internal/hub"
	"github.com/kryptokrates/nektar/internal/market"
	"github.com/kryptokrates/nektar/internal/memory"
	"github.com/kryptokrates/nektar/internal/policy"
	"github.com/kryptokrates/nektar/internal/server"
	"github.com/kryptokrates/nektar/internal/store"
	"github.com/kryptokrates/nektar/internal/vector"
	nwallet "github.com/kryptokrates/nektar/internal/wallet"
)

const (
	defaultLiveTestnetHub = "https://testnet.nektar.run"
	minTreasurySats       = 15_000
	defaultMineWait       = 20 * time.Minute
)

// MinedWatchItem tracks an early-broadcast real Testnet3 transaction that Suite 10
// verifies once a real BSV Testnet3 block mines.
type MinedWatchItem struct {
	Label   string
	Kind    string // anchor | covenant | handle | payment
	TxID    string
	Shard   string
	Seq     int64
	NodeDir string
	SentAt  time.Time
}

// TestnetHarness coordinates the shared Testnet3 treasury, compiled nektar binary,
// early mined-block watchlist, and satoshi conservation accounting across all 10 suites.
type TestnetHarness struct {
	mu               sync.Mutex
	treasuryMu       sync.Mutex
	treasuryDir      string
	treasuryPort     *chain.Port
	treasuryAddr     string
	liveHubURL       string
	binaryPath       string
	binaryTempDir    string
	initialTreasury  uint64
	totalFundedSats  atomic.Uint64
	totalSweptBack   atomic.Uint64
	totalTxsTracked  atomic.Uint64
	watchlist        []MinedWatchItem
	suitePassMap     map[string]string
	startedAt        time.Time
}

var (
	globalHarnessOnce sync.Once
	globalHarness     *TestnetHarness
	globalHarnessErr  error
)

func TestMain(m *testing.M) {
	code := m.Run()
	if globalHarness != nil {
		globalHarness.Close()
	}
	os.Exit(code)
}

func requireHarness(t *testing.T) *TestnetHarness {
	t.Helper()
	globalHarnessOnce.Do(func() {
		globalHarness, globalHarnessErr = initTestnetHarness()
	})
	if globalHarnessErr != nil {
		t.Fatalf("Testnet3 chaos harness unavailable: %v", globalHarnessErr)
	}
	return globalHarness
}

func initTestnetHarness() (*TestnetHarness, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()

	liveHub := strings.TrimRight(strings.TrimSpace(os.Getenv("NEKTAR_TESTNET_HUB_URL")), "/")
	if liveHub == "" {
		liveHub = defaultLiveTestnetHub
	}
	// Permit loopback co-spawned Testnet3 replica Hubs & ChaosProxy while keeping live Testnet3 chain & SSRF unit checks strict.
	_ = os.Setenv("NEKTAR_ALLOW_LOCAL_PEERS", "1")

	binDir, err := os.MkdirTemp("", "nektar-testnet-chaos-bin-*")
	if err != nil {
		return nil, fmt.Errorf("mkdir temp bin dir: %w", err)
	}
	binName := "nektar-chaos"
	if runtime.GOOS == "windows" {
		binName += ".exe"
	}
	binPath := filepath.Join(binDir, binName)
	repoRoot, err := findRepoRoot()
	if err != nil {
		_ = os.RemoveAll(binDir)
		return nil, err
	}
	buildCmd := exec.CommandContext(ctx, "go", "build", "-o", binPath, "./cmd/nektar")
	buildCmd.Dir = repoRoot
	if out, bErr := buildCmd.CombinedOutput(); bErr != nil {
		_ = os.RemoveAll(binDir)
		return nil, fmt.Errorf("build nektar binary failed: %w\n%s", bErr, string(out))
	}

	treasuryDir, cleanupTreasuryDir, err := resolveTreasuryDir()
	if err != nil {
		_ = os.RemoveAll(binDir)
		return nil, err
	}
	port, err := chain.Open(ctx, chain.Config{
		Network: "testnet",
		DataDir: treasuryDir,
		SpendGuard: core.SpendGuardOpts{
			MaxFeeSatsPerTx: 50_000,
			MaxSpendSatsDay: 10_000_000,
		},
	})
	if err != nil {
		cleanupTreasuryDir()
		_ = os.RemoveAll(binDir)
		return nil, fmt.Errorf("open testnet treasury (%s): %w", treasuryDir, err)
	}
	_, _ = port.SyncFull(ctx)
	addr, err := port.FundAddress()
	if err != nil {
		_ = port.Close()
		cleanupTreasuryDir()
		_ = os.RemoveAll(binDir)
		return nil, fmt.Errorf("treasury FundAddress: %w", err)
	}

	// If NEKTAR_TESTNET_TREASURY_WIF was passed as a raw external P2PKH key, sweep its Testnet3 UTXOs into our embedded treasury.
	if rawWIF := strings.TrimSpace(os.Getenv("NEKTAR_TESTNET_TREASURY_WIF")); rawWIF != "" && port.BalanceSats() < minTreasurySats {
		if _, sErr := sweepRawTestnetWIFInto(ctx, rawWIF, addr, port); sErr != nil {
			fmt.Fprintf(os.Stderr, "[testnetchaos] note: raw WIF sweep check: %v\n", sErr)
		}
		_, _ = port.SyncFull(ctx)
	}

	bal := port.BalanceSats()
	if bal < minTreasurySats {
		_ = port.Close()
		cleanupTreasuryDir()
		_ = os.RemoveAll(binDir)
		return nil, fmt.Errorf(
			"insufficient BSV Testnet3 treasury balance: have %d sats, need >= %d sats.\n"+
				"  Fund Testnet3 address: %s\n"+
				"  (or set NEKTAR_TESTNET_TREASURY_DIR / NEKTAR_TESTNET_TREASURY_WIF)",
			bal, minTreasurySats, addr,
		)
	}
	prefanoutTreasury(ctx, port, addr)

	return &TestnetHarness{
		treasuryDir:     treasuryDir,
		treasuryPort:    port,
		treasuryAddr:    addr,
		liveHubURL:      liveHub,
		binaryPath:      binPath,
		binaryTempDir:   binDir,
		initialTreasury: bal,
		suitePassMap:    make(map[string]string),
		startedAt:       time.Now(),
	}, nil
}

func (h *TestnetHarness) Close() {
	if h == nil {
		return
	}
	if h.treasuryPort != nil {
		_ = h.treasuryPort.Close()
	}
	if h.binaryTempDir != "" {
		_ = os.RemoveAll(h.binaryTempDir)
	}
}

// prefanoutTreasury splits confirmed treasury funds into 30 shallow 5,000-sat UTXOs in one tx
// when few shallow UTXOs remain, keeping sequential FundPort calls at depth 1-2 across all 10 suites.
func prefanoutTreasury(ctx context.Context, port *chain.Port, addr string) {
	if port == nil {
		return
	}
	bal, err := port.Balance(ctx)
	if err != nil || bal.ConfirmedSats < 200_000 {
		return
	}
	// Fan out 30 independent depth-1 6,500-sat UTXOs from confirmed funds when available so
	// all 10 sequential suites stay at shallow depth 1-2 instead of chaining a single change UTXO.
	if bal.ConfirmedSats < 250_000 {
		return
	}
	dst, err := script.NewAddressFromString(addr)
	if err != nil {
		return
	}
	lock, err := p2pkh.Lock(dst)
	if err != nil {
		return
	}
	outs := make([]*transaction.TransactionOutput, 30)
	for i := range outs {
		outs[i] = &transaction.TransactionOutput{Satoshis: 6_500, LockingScript: lock}
	}
	tx, fee, spend, err := port.BuildFundedTx(ctx, outs)
	if err != nil {
		fmt.Fprintf(os.Stderr, "[testnetchaos] treasury prefanout build skipped: %v\n", err)
		return
	}
	txid, err := port.Broadcast(ctx, tx, fee, spend)
	if err != nil {
		fmt.Fprintf(os.Stderr, "[testnetchaos] treasury prefanout broadcast skipped: %v\n", err)
		return
	}
	_, _ = port.AdoptReceived(ctx, tx)
	fmt.Fprintf(os.Stderr, "[testnetchaos] Pre-fanned treasury into 30x5,000 sat shallow UTXOs (tx=%s, utxos=%d)\n", txid, port.UTXOCount())
}

func resolveTreasuryDir() (string, func(), error) {
	if custom := strings.TrimSpace(os.Getenv("NEKTAR_TESTNET_TREASURY_DIR")); custom != "" {
		return custom, func() {}, nil
	}
	if rawWIF := strings.TrimSpace(os.Getenv("NEKTAR_TESTNET_TREASURY_WIF")); rawWIF != "" {
		dir, err := os.MkdirTemp("", "nektar-testnet-treasury-*")
		if err != nil {
			return "", func() {}, err
		}
		if err := os.MkdirAll(filepath.Join(dir, "wallet"), 0o700); err != nil {
			_ = os.RemoveAll(dir)
			return "", func() {}, err
		}
		idBytes, _ := json.Marshal(map[string]string{"wif": rawWIF})
		if err := os.WriteFile(filepath.Join(dir, "wallet", "identity.json"), idBytes, 0o600); err != nil {
			_ = os.RemoveAll(dir)
			return "", func() {}, err
		}
		return dir, func() { _ = os.RemoveAll(dir) }, nil
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return "", func() {}, err
	}
	return filepath.Join(home, ".nektar", "testnet"), func() {}, nil
}

func findRepoRoot() (string, error) {
	dir, err := os.Getwd()
	if err != nil {
		return "", err
	}
	for {
		if _, statErr := os.Stat(filepath.Join(dir, "go.mod")); statErr == nil {
			return dir, nil
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			return "", errors.New("could not locate go.mod repo root")
		}
		dir = parent
	}
}

// sweepRawTestnetWIFInto sweeps any confirmed/unconfirmed P2PKH UTXOs belonging to rawWIF on BSV Testnet3
// into targetAddr and imports the broadcast AtomicBEEF directly into dstPort.
func sweepRawTestnetWIFInto(ctx context.Context, rawWIF, targetAddr string, dstPort *chain.Port) (string, error) {
	priv, err := ec.PrivateKeyFromWif(rawWIF)
	if err != nil {
		return "", fmt.Errorf("parse WIF: %w", err)
	}
	srcAddr, err := script.NewAddressFromPublicKey(priv.PubKey(), false)
	if err != nil {
		return "", err
	}
	if srcAddr.AddressString == targetAddr {
		return "", nil
	}
	utxos, err := fetchWoCTestnetUTXOs(ctx, srcAddr.AddressString)
	if err != nil {
		return "", fmt.Errorf("fetch Testnet3 UTXOs on raw WIF address %s: %w", srcAddr.AddressString, err)
	}
	if len(utxos) == 0 {
		return "", fmt.Errorf("no Testnet3 UTXOs on raw WIF address %s", srcAddr.AddressString)
	}
	srcLock, err := p2pkh.Lock(srcAddr)
	if err != nil {
		return "", err
	}
	dst, err := script.NewAddressFromString(targetAddr)
	if err != nil {
		return "", err
	}
	dstLock, err := p2pkh.Lock(dst)
	if err != nil {
		return "", err
	}
	unlocker, err := p2pkh.Unlock(priv, nil)
	if err != nil {
		return "", err
	}
	tx := transaction.NewTransaction()
	var total uint64
	for _, u := range utxos {
		if u.Value == 0 {
			continue
		}
		rawHex, fErr := fetchWoCTestnetTxHex(ctx, u.TxHash)
		if fErr != nil {
			return "", fErr
		}
		srcTx, pErr := transaction.NewTransactionFromHex(rawHex)
		if pErr != nil {
			return "", pErr
		}
		tx.AddInput(&transaction.TransactionInput{
			SourceTXID:              srcTx.TxID(),
			SourceTxOutIndex:        u.TxPos,
			SourceTransaction:       srcTx,
			UnlockingScriptTemplate: unlocker,
		})
		total += u.Value
		_ = srcLock
	}
	fee := uint64(len(tx.Inputs)*180 + 80)
	if total <= fee+546 {
		return "", fmt.Errorf("raw WIF balance %d sats too small to sweep", total)
	}
	tx.AddOutput(&transaction.TransactionOutput{
		Satoshis:      total - fee,
		LockingScript: dstLock,
	})
	if err := tx.Sign(); err != nil {
		return "", err
	}
	txid, err := broadcastTestnetRawTx(ctx, tx.Hex())
	if err != nil {
		return "", err
	}
	if ab, aErr := nwallet.SafeAtomicBEEF(tx); aErr == nil && len(ab) > 0 {
		_, _ = dstPort.ImportBEEF(ctx, ab)
	}
	return txid, nil
}

type wocUTXO struct {
	TxHash string `json:"tx_hash"`
	TxPos  uint32 `json:"tx_pos"`
	Value  uint64 `json:"value"`
}

func fetchWoCTestnetUTXOs(ctx context.Context, addr string) ([]wocUTXO, error) {
	req, _ := http.NewRequestWithContext(ctx, http.MethodGet, "https://api.whatsonchain.com/v1/bsv/test/address/"+addr+"/unspent", nil)
	resp, err := (&http.Client{Timeout: 12 * time.Second}).Do(req)
	if err != nil {
		return nil, err
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("woc unspent HTTP %d", resp.StatusCode)
	}
	var out []wocUTXO
	return out, json.NewDecoder(resp.Body).Decode(&out)
}

func fetchWoCTestnetTxHex(ctx context.Context, txid string) (string, error) {
	req, _ := http.NewRequestWithContext(ctx, http.MethodGet, "https://api.whatsonchain.com/v1/bsv/test/tx/"+txid+"/hex", nil)
	resp, err := (&http.Client{Timeout: 12 * time.Second}).Do(req)
	if err != nil {
		return "", err
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("woc tx hex HTTP %d", resp.StatusCode)
	}
	b, err := io.ReadAll(resp.Body)
	return strings.TrimSpace(string(b)), err
}

func broadcastTestnetRawTx(ctx context.Context, rawHex string) (string, error) {
	body, _ := json.Marshal(map[string]string{"txhex": rawHex})
	req, _ := http.NewRequestWithContext(ctx, http.MethodPost, "https://api.whatsonchain.com/v1/bsv/test/tx/raw", bytes.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	resp, err := (&http.Client{Timeout: 15 * time.Second}).Do(req)
	if err != nil {
		return "", err
	}
	defer func() { _ = resp.Body.Close() }()
	raw, _ := io.ReadAll(resp.Body)
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return "", fmt.Errorf("woc broadcast HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(raw)))
	}
	return strings.Trim(strings.TrimSpace(string(raw)), `"`), nil
}

// FundPort sends real Testnet3 sats from the shared treasury to dstPort, immediately imports
// the broadcast AtomicBEEF into dstPort, and registers an automatic t.Cleanup sweep-back.
func (h *TestnetHarness) FundPort(t *testing.T, ctx context.Context, dstPort *chain.Port, sats uint64) string {
	t.Helper()
	dstAddr, err := dstPort.FundAddress()
	if err != nil {
		t.Fatalf("dstPort.FundAddress: %v", err)
	}
	tx, txid := h.FundAddress(t, ctx, dstAddr, sats)
	if ab, aErr := nwallet.SafeAtomicBEEF(tx); aErr == nil && len(ab) > 0 {
		if _, iErr := dstPort.ImportBEEF(ctx, ab); iErr != nil {
			// Fallback to AdoptReceived if source tx is already tracked.
			if _, adErr := dstPort.AdoptReceived(ctx, tx); adErr != nil {
				t.Fatalf("ImportBEEF + AdoptReceived failed for %s: import=%v adopt=%v", txid, iErr, adErr)
			}
		}
	} else if _, adErr := dstPort.AdoptReceived(ctx, tx); adErr != nil {
		t.Fatalf("AdoptReceived failed for %s: %v", txid, adErr)
	}
	h.RegisterSweepBack(t, dstPort)
	return txid
}

// FundAddress sends real Testnet3 sats from the shared treasury (serialized by treasuryMu).
// When sats >= 1500, splits into 2 parallel outputs to dstAddr in ONE single tx so the funded
// ephemeral node can run AnchorShard and nk\x02 CarrierPostage concurrently without chaining depth.
func (h *TestnetHarness) FundAddress(t *testing.T, ctx context.Context, dstAddr string, sats uint64) (*transaction.Transaction, string) {
	t.Helper()
	h.treasuryMu.Lock()
	defer h.treasuryMu.Unlock()

	if sats >= 1_500 {
		dst, err := script.NewAddressFromString(dstAddr)
		if err == nil {
			if lock, lErr := p2pkh.Lock(dst); lErr == nil {
				half := sats / 2
				outs := []*transaction.TransactionOutput{
					{Satoshis: half, LockingScript: lock},
					{Satoshis: sats - half, LockingScript: lock},
				}
				if tx, fee, spend, bErr := h.treasuryPort.BuildFundedTx(ctx, outs); bErr == nil {
					if txid, brErr := h.treasuryPort.Broadcast(ctx, tx, fee, spend); brErr == nil {
						h.totalFundedSats.Add(sats)
						h.totalTxsTracked.Add(1)
						return tx, txid
					}
				}
			}
		}
	}

	tx, txid, err := h.treasuryPort.SendToAddress(ctx, dstAddr, sats)
	if err != nil {
		t.Fatalf("treasury SendToAddress(%s, %d sats) failed (bal=%d): %v", dstAddr, sats, h.treasuryPort.BalanceSats(), err)
	}
	h.totalFundedSats.Add(sats)
	h.totalTxsTracked.Add(1)
	return tx, txid
}

// RegisterSweepBack sweeps any remaining Testnet3 sats from port back to the treasury on t.Cleanup.
func (h *TestnetHarness) RegisterSweepBack(t *testing.T, port *chain.Port) {
	t.Helper()
	t.Cleanup(func() {
		if port == nil {
			return
		}
		bal := port.BalanceSats()
		if bal <= 600 {
			return
		}
		sCtx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
		defer cancel()
		res, err := port.Sweep(sCtx, nwallet.SweepArgs{
			ToAddress:     h.treasuryAddr,
			OverrideGuard: true,
		})
		if err != nil || res == nil {
			return
		}
		h.totalSweptBack.Add(res.SweptSats)
		h.totalTxsTracked.Add(uint64(max(1, len(res.TxIDs))))
		if len(res.TxIDs) > 0 {
			h.treasuryMu.Lock()
			for _, stx := range res.TxIDs {
				_, _ = h.treasuryPort.ImportTxID(sCtx, stx)
			}
			h.treasuryMu.Unlock()
		}
	})
}

func (h *TestnetHarness) TrackMinedWatch(item MinedWatchItem) {
	if strings.TrimSpace(item.TxID) == "" {
		return
	}
	if item.SentAt.IsZero() {
		item.SentAt = time.Now()
	}
	h.mu.Lock()
	h.watchlist = append(h.watchlist, item)
	h.mu.Unlock()
	h.totalTxsTracked.Add(1)
}

func (h *TestnetHarness) WatchlistSnapshot() []MinedWatchItem {
	h.mu.Lock()
	defer h.mu.Unlock()
	return append([]MinedWatchItem(nil), h.watchlist...)
}

func (h *TestnetHarness) RecordSuiteResult(suite, detail string) {
	h.mu.Lock()
	h.suitePassMap[suite] = detail
	h.mu.Unlock()
}

// TestnetNode bundles a full real Testnet3 Nektar node (SQLite WAL, embedded wallet,
// Memory, Market Engine, Discovery, Broker, and optional HTTP App / Hub).
type TestnetNode struct {
	Name    string
	DataDir string
	DB      *store.DB
	Port    *chain.Port
	Mem     *memory.Service
	Eng     *market.Engine
	Disc    *discovery.Service
	Broker  *market.Broker
	App     *server.App
	TS      *httptest.Server
	Bus     *eventbus.Bus
}

type TestnetNodeOpts struct {
	Name          string
	DataDir       string
	FundSats      uint64
	HubURLs       []string
	BboxOffice    string
	WithHTTP      bool
	WithBroker    bool
	APIToken      string
	OperatorToken string
	OpenAIUp      string
	AnthropicUp   string
	SpendGuard    core.SpendGuardOpts
	Embedder      vector.Embedder
	HubNode         *hub.Node
	OverlayOrigin   string
	ZeroConfMax     uint64
	DisableZeroConf bool
}

func (h *TestnetHarness) OpenTestnetNode(t *testing.T, ctx context.Context, opts TestnetNodeOpts) *TestnetNode {
	t.Helper()
	dir := opts.DataDir
	if dir == "" {
		dir = t.TempDir()
	}
	db, err := store.Open(filepath.Join(dir, "nektar.sqlite"))
	if err != nil {
		t.Fatalf("store.Open(%s): %v", opts.Name, err)
	}
	t.Cleanup(func() { _ = db.Close() })

	sg := opts.SpendGuard
	if sg.MaxFeeSatsPerTx == 0 && sg.MaxSpendSatsDay == 0 {
		sg = core.SpendGuardOpts{MaxFeeSatsPerTx: 25_000, MaxSpendSatsDay: 1_000_000}
	}
	zcMax := opts.ZeroConfMax
	if !opts.DisableZeroConf && zcMax == 0 {
		zcMax = 2_000
	}
	port, err := chain.Open(ctx, chain.Config{
		Network:         "testnet",
		DataDir:         dir,
		SpendGuard:      sg,
		ZeroConfMaxSats: zcMax,
	})
	if err != nil {
		t.Fatalf("chain.Open(testnet, %s): %v", opts.Name, err)
	}
	t.Cleanup(func() { _ = port.Close() })

	if opts.FundSats > 0 {
		h.FundPort(t, ctx, port, opts.FundSats)
	}

	objs, err := bstack.OpenNativeBackendStore(filepath.Join(dir, "chirp"), "")
	if err != nil {
		t.Fatalf("OpenNativeBackendStore(%s): %v", opts.Name, err)
	}
	bus := eventbus.New()
	mem, err := memory.New(db, port, bstack.NewGroupRegistry(), objs, memory.Config{
		Embedder: opts.Embedder,
	})
	if err != nil {
		t.Fatalf("memory.New(%s): %v", opts.Name, err)
	}
	mem.SetEventBus(bus)
	t.Cleanup(func() { _ = mem.Close() })

	eng := market.NewEngine(mem, market.DefaultPolicy())
	t.Cleanup(func() { _ = eng.CloseWorkflows() })

	var disc *discovery.Service
	if len(opts.HubURLs) > 0 {
		disc = discovery.New(mem, opts.HubURLs, nil)
	}

	node := &TestnetNode{
		Name:    opts.Name,
		DataDir: dir,
		DB:      db,
		Port:    port,
		Mem:     mem,
		Eng:     eng,
		Disc:    disc,
		Bus:     bus,
	}

	if opts.WithBroker {
		office := opts.BboxOffice
		if office == "" {
			office = bstack.NewBboxOffice("nektar")
		}
		br := market.NewBroker(mem, eng, disc, market.BrokerConfig{
			Handle:         opts.Name,
			BboxOffice:     office,
			CollectTimeout: 4 * time.Second,
			GraceTimeout:   150 * time.Millisecond,
		})
		eng.SetBroker(br)
		t.Cleanup(market.AttachTestWorkflows(br))
		t.Cleanup(br.Stop)
		node.Broker = br
	}

	if opts.WithHTTP {
		app, aErr := server.NewApp(mem, eng, server.Config{
			DataDir:           dir,
			APIToken:          opts.APIToken,
			OperatorToken:     opts.OperatorToken,
			OpenAIUpstream:    opts.OpenAIUp,
			AnthropicUpstream: opts.AnthropicUp,
			OverlayOrigin:     opts.OverlayOrigin,
			Hub:               opts.HubNode,
			Discovery:         disc,
			Broker:            node.Broker,
		})
		if aErr != nil {
			t.Fatalf("server.NewApp(%s): %v", opts.Name, aErr)
		}
		t.Cleanup(app.Close)
		ts := httptest.NewServer(app.Handler())
		t.Cleanup(func() {
			ts.CloseClientConnections()
			ts.Close()
		})
		node.App = app
		node.TS = ts
	}

	return node
}

// LocalTestnetHub wraps a co-spawned Testnet3 overlay-engine Hub replica behind a ChaosProxy.
type LocalTestnetHub struct {
	Node  *hub.Node
	RawTS *httptest.Server
	Proxy *ChaosProxy
	URL   string
}

func (h *TestnetHarness) SpawnLocalTestnetHub(t *testing.T, gaspPeers []string, denyList *policy.DenyList) *LocalTestnetHub {
	t.Helper()
	dir := t.TempDir()
	node, err := hub.NewNode(hub.Config{
		Network:       "testnet",
		DataDir:       filepath.Join(dir, "hub_host"),
		EnableFinger:  true,
		EnableBbox:    true,
		EnableBlogs:   true,
		EnableBorg:    true,
		EnableBsecret: true,
		EnableBstore:  true,
		EnableBdns:    true,
		EnableBweb:    true,
		GASPPeers:     gaspPeers,
		GASPInterval:  2 * time.Second,
		DenyList:      denyList,
		ChainTracker:  h.treasuryPort.Tracker(),
		Getenv: func(k string) string {
			if k == "BBOX_OFFICES" {
				return "nektar_vbssaqkmyh"
			}
			return os.Getenv(k)
		},
	})
	if err != nil {
		t.Fatalf("hub.NewNode(testnet): %v", err)
	}
	rawTS := httptest.NewServer(node.Handler())
	proxy := NewChaosProxy(t, rawTS.URL)
	t.Cleanup(func() {
		proxy.Close()
		rawTS.CloseClientConnections()
		rawTS.Close()
		_ = node.Close()
	})
	return &LocalTestnetHub{
		Node:  node,
		RawTS: rawTS,
		Proxy: proxy,
		URL:   proxy.URL(),
	}
}

// ChaosProxy is a programmable reverse proxy that injects real HTTP 502s, 429s,
// latency jitter, total blackouts, and abrupt TCP connection resets mid-flight.
type ChaosProxy struct {
	ts            *httptest.Server
	blackout      atomic.Bool
	dropEveryN    atomic.Int64
	status502Mod  atomic.Int64
	status429Mod  atomic.Int64
	latencyMs     atomic.Int64
	requests      atomic.Int64
	faults        atomic.Int64
	mu            sync.RWMutex
	pathBlockSub  string
}

func NewChaosProxy(t *testing.T, targetURL string) *ChaosProxy {
	t.Helper()
	target, err := url.Parse(targetURL)
	if err != nil {
		t.Fatalf("ChaosProxy parse target %q: %v", targetURL, err)
	}
	rp := httputil.NewSingleHostReverseProxy(target)
	cp := &ChaosProxy{}
	cp.ts = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := cp.requests.Add(1)
		if lat := cp.latencyMs.Load(); lat > 0 {
			time.Sleep(time.Duration(lat) * time.Millisecond)
		}
		if cp.blackout.Load() {
			cp.faults.Add(1)
			http.Error(w, "chaos-proxy: simulated hub blackout", http.StatusBadGateway)
			return
		}
		cp.mu.RLock()
		blockSub := cp.pathBlockSub
		cp.mu.RUnlock()
		if blockSub != "" && strings.Contains(r.URL.Path, blockSub) {
			cp.faults.Add(1)
			http.Error(w, "chaos-proxy: simulated post-payment drop", http.StatusBadGateway)
			return
		}
		if d := cp.dropEveryN.Load(); d > 0 && n%d == 0 {
			cp.faults.Add(1)
			if hj, ok := w.(http.Hijacker); ok {
				if conn, _, hErr := hj.Hijack(); hErr == nil {
					_ = conn.Close()
					return
				}
			}
		}
		if m := cp.status429Mod.Load(); m > 0 && n%m == 0 {
			cp.faults.Add(1)
			w.Header().Set("Retry-After", "1")
			http.Error(w, "chaos-proxy: rate limited", http.StatusTooManyRequests)
			return
		}
		if m := cp.status502Mod.Load(); m > 0 && n%m == 0 {
			cp.faults.Add(1)
			http.Error(w, "chaos-proxy: injected 502", http.StatusBadGateway)
			return
		}
		r.Host = target.Host
		rp.ServeHTTP(w, r)
	}))
	t.Cleanup(cp.Close)
	return cp
}

func (c *ChaosProxy) URL() string               { return c.ts.URL }
func (c *ChaosProxy) SetBlackout(on bool)       { c.blackout.Store(on) }
func (c *ChaosProxy) SetDropEveryN(n int64)     { c.dropEveryN.Store(n) }
func (c *ChaosProxy) Set502EveryN(n int64)      { c.status502Mod.Store(n) }
func (c *ChaosProxy) Set429EveryN(n int64)      { c.status429Mod.Store(n) }
func (c *ChaosProxy) SetLatencyMs(ms int64)     { c.latencyMs.Store(ms) }
func (c *ChaosProxy) Requests() int64           { return c.requests.Load() }
func (c *ChaosProxy) FaultsInjected() int64     { return c.faults.Load() }
func (c *ChaosProxy) SetBlockPathSub(sub string) {
	c.mu.Lock()
	c.pathBlockSub = sub
	c.mu.Unlock()
}
func (c *ChaosProxy) ResetFaults() {
	c.SetBlackout(false)
	c.SetDropEveryN(0)
	c.Set502EveryN(0)
	c.Set429EveryN(0)
	c.SetLatencyMs(0)
	c.SetBlockPathSub("")
}
func (c *ChaosProxy) Close() {
	if c != nil && c.ts != nil {
		c.ts.CloseClientConnections()
		c.ts.Close()
	}
}

// ChildDaemon represents a real OS child `nektar serve` process running on Testnet3.
type ChildDaemon struct {
	Cmd       *exec.Cmd
	BaseURL   string
	DataDir   string
	APIToken  string
	OpToken   string
	LogBuf    *syncBuffer
	killed    atomic.Bool
}

type syncBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *syncBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *syncBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

func pickFreePort(t *testing.T) int {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("pickFreePort: %v", err)
	}
	port := ln.Addr().(*net.TCPAddr).Port
	_ = ln.Close()
	return port
}

func (h *TestnetHarness) SpawnChildDaemon(t *testing.T, ctx context.Context, dataDir string, extraEnv map[string]string) *ChildDaemon {
	t.Helper()
	port := pickFreePort(t)
	apiTok := "chaos-api-" + randomHex(6)
	opTok := "chaos-op-" + randomHex(6)
	listenAddr := fmt.Sprintf("127.0.0.1:%d", port)
	baseURL := "http://" + listenAddr

	cmd := exec.Command(h.binaryPath, "serve",
		"-network", "testnet",
		"-data-dir", dataDir,
		"-listen", listenAddr,
	)
	env := append([]string(nil), os.Environ()...)
	env = append(env,
		"NEKTAR_NETWORK=testnet",
		"NEKTAR_DATA_DIR="+dataDir,
		"NEKTAR_API_TOKEN="+apiTok,
		"NEKTAR_OPERATOR_TOKEN="+opTok,
		"NEKTAR_NO_OPEN=1",
	)
	for k, v := range extraEnv {
		env = append(env, k+"="+v)
	}
	cmd.Env = env
	logBuf := &syncBuffer{}
	cmd.Stdout = logBuf
	cmd.Stderr = logBuf

	if err := cmd.Start(); err != nil {
		t.Fatalf("start child nektar serve: %v", err)
	}
	cd := &ChildDaemon{
		Cmd:      cmd,
		BaseURL:  baseURL,
		DataDir:  dataDir,
		APIToken: apiTok,
		OpToken:  opTok,
		LogBuf:   logBuf,
	}
	t.Cleanup(func() {
		cd.HardKill()
	})

	deadline := time.Now().Add(25 * time.Second)
	hc := &http.Client{Timeout: 2 * time.Second}
	for time.Now().Before(deadline) {
		if ctx.Err() != nil {
			break
		}
		resp, err := hc.Get(baseURL + "/readyz")
		if err == nil {
			_ = resp.Body.Close()
			if resp.StatusCode == http.StatusOK {
				return cd
			}
		}
		time.Sleep(150 * time.Millisecond)
	}
	cd.HardKill()
	t.Fatalf("child daemon %s failed to become ready on /readyz.\nLogs:\n%s", baseURL, logBuf.String())
	return nil
}

// HardKill abruptly terminates the OS child process (SIGKILL / TerminateProcess) without graceful shutdown!
func (cd *ChildDaemon) HardKill() {
	if cd == nil || cd.Cmd == nil || cd.Cmd.Process == nil {
		return
	}
	if cd.killed.Swap(true) {
		return
	}
	_ = cd.Cmd.Process.Kill()
	_, _ = cd.Cmd.Process.Wait()
}

func (h *TestnetHarness) RunCLI(t *testing.T, ctx context.Context, envOverrides map[string]string, args ...string) (string, error) {
	t.Helper()
	cmd := exec.CommandContext(ctx, h.binaryPath, args...)
	env := append([]string(nil), os.Environ()...)
	for k, v := range envOverrides {
		env = append(env, k+"="+v)
	}
	cmd.Env = env
	out, err := cmd.CombinedOutput()
	return string(out), err
}

func randomHex(nBytes int) string {
	b := make([]byte, nBytes)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}

func getMineWaitBudget() time.Duration {
	if raw := strings.TrimSpace(os.Getenv("NEKTAR_TESTNET_MINE_WAIT")); raw != "" {
		if d, err := time.ParseDuration(raw); err == nil && d > 0 {
			return d
		}
		if secs, err := strconv.Atoi(raw); err == nil && secs > 0 {
			return time.Duration(secs) * time.Second
		}
	}
	return defaultMineWait
}

func probeLiveLocalOllamaBGEM3(ctx context.Context) vector.Embedder {
	emb, err := vector.NewOpenAICompatEmbedder(vector.OpenAICompatConfig{
		Provider: "ollama",
		BaseURL:  "http://127.0.0.1:11434",
		Model:    "bge-m3",
	})
	if err != nil {
		return nil
	}
	pCtx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	vecs, err := emb.Embed(pCtx, []string{"probe"})
	if err != nil || len(vecs) == 0 || len(vecs[0]) == 0 {
		return nil
	}
	return emb
}
