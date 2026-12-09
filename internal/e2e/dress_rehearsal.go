package e2e

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	base58 "github.com/bsv-blockchain/go-sdk/compat/base58"
	"github.com/kryptokrates/nektar/internal/backup"
	"github.com/kryptokrates/nektar/internal/bstack"
	"github.com/kryptokrates/nektar/internal/chain"
	"github.com/kryptokrates/nektar/internal/core"
	"github.com/kryptokrates/nektar/internal/discovery"
	"github.com/kryptokrates/nektar/internal/market"
	"github.com/kryptokrates/nektar/internal/memory"
	"github.com/kryptokrates/nektar/internal/reasoning"
	"github.com/kryptokrates/nektar/internal/sandbox"
	"github.com/kryptokrates/nektar/internal/server"
	"github.com/kryptokrates/nektar/internal/store"
	nwallet "github.com/kryptokrates/nektar/internal/wallet"
)

// LatencyHistogram summarizes observed operation latencies in milliseconds.
type LatencyHistogram struct {
	Count int     `json:"count"`
	MinMs float64 `json:"minMs"`
	P50Ms float64 `json:"p50Ms"`
	P95Ms float64 `json:"p95Ms"`
	P99Ms float64 `json:"p99Ms"`
	MaxMs float64 `json:"maxMs"`
}

type latencyRecorder struct {
	mu      sync.Mutex
	samples []float64
}

func (r *latencyRecorder) Record(d time.Duration) {
	r.mu.Lock()
	r.samples = append(r.samples, float64(d.Microseconds())/1000.0)
	r.mu.Unlock()
}

func (r *latencyRecorder) Snapshot() LatencyHistogram {
	r.mu.Lock()
	cp := append([]float64(nil), r.samples...)
	r.mu.Unlock()
	if len(cp) == 0 {
		return LatencyHistogram{}
	}
	slices.Sort(cp)
	pct := func(q float64) float64 {
		idx := min(int(float64(len(cp)-1)*q), len(cp)-1)
		return cp[max(idx, 0)]
	}
	return LatencyHistogram{
		Count: len(cp),
		MinMs: cp[0],
		P50Ms: pct(0.50),
		P95Ms: pct(0.95),
		P99Ms: pct(0.99),
		MaxMs: cp[len(cp)-1],
	}
}

// SatoshiConservation proves exact satoshi accounting across wallets (`Start + FaucetIn - End == MinerFees`).
type SatoshiConservation struct {
	StartSats       uint64 `json:"startSats"`
	FaucetInSats    uint64 `json:"faucetInSats"`
	EndSats         uint64 `json:"endSats"`
	MinerFeeSats    uint64 `json:"minerFeeSats"`
	DiscrepancySats int64  `json:"discrepancySats"`
	ExactMatch      bool   `json:"exactMatch"`
}

// ScenarioResult captures the pass/fail verdict, duration, metrics, and checks of one Dress Rehearsal scenario.
type ScenarioResult struct {
	ID          string           `json:"id"`
	Title       string           `json:"title"`
	Passed      bool             `json:"passed"`
	DurationMs  int64            `json:"durationMs"`
	Checks      int              `json:"checks"`
	Latency     LatencyHistogram `json:"latency"`
	Summary     string           `json:"summary"`
	ErrorDetail string           `json:"errorDetail,omitempty"`
}

// DressRehearsalConfig configures Operation Mainnet Dress Rehearsal.
type DressRehearsalConfig struct {
	WorkDir     string
	SwarmWidth  int // default 50 concurrent operations in S4
	CrashHelper string
}

// DressRehearsalReport aggregates all 6 scenarios, latency histograms, and exact satoshi conservation.
type DressRehearsalReport struct {
	StartedAt    string              `json:"startedAt"`
	CompletedAt  string              `json:"completedAt"`
	TotalMs      int64               `json:"totalMs"`
	AllPassed    bool                `json:"allPassed"`
	Scenarios    []ScenarioResult    `json:"scenarios"`
	Conservation SatoshiConservation `json:"conservation"`
}

// FormatMarkdown renders a crisp human/CI Markdown Pass/Fail Matrix & Satoshi Conservation report.
func (r *DressRehearsalReport) FormatMarkdown() string {
	var b strings.Builder
	verdict := "PASS (100% MAINNET READY)"
	if !r.AllPassed || !r.Conservation.ExactMatch {
		verdict = "FAIL"
	}
	fmt.Fprintf(&b, "# Operation Mainnet Dress Rehearsal — %s\n\n", verdict)
	fmt.Fprintf(&b, "- **Total Duration:** `%d ms`\n", r.TotalMs)
	fmt.Fprintf(&b, "- **Satoshi Conservation:** start=`%d` + faucet=`%d` - end=`%d` == fees=`%d` (discrepancy=`%d sats`, exact=`%v`)\n\n",
		r.Conservation.StartSats, r.Conservation.FaucetInSats, r.Conservation.EndSats,
		r.Conservation.MinerFeeSats, r.Conservation.DiscrepancySats, r.Conservation.ExactMatch)
	b.WriteString("| ID | Scenario | Status | Checks | Duration | p50 / p95 / p99 (ms) | Summary |\n")
	b.WriteString("| :--- | :--- | :---: | :---: | :---: | :---: | :--- |\n")
	for _, s := range r.Scenarios {
		st := "PASS"
		if !s.Passed {
			st = "FAIL"
		}
		detail := s.Summary
		if s.ErrorDetail != "" {
			detail = s.ErrorDetail
		}
		fmt.Fprintf(&b, "| `%s` | %s | **%s** | %d | `%d ms` | `%.1f / %.1f / %.1f` | %s |\n",
			s.ID, s.Title, st, s.Checks, s.DurationMs, s.Latency.P50Ms, s.Latency.P95Ms, s.Latency.P99Ms, detail)
	}
	return b.String()
}

// RunDressRehearsal executes all 6 chaos/isolation/concurrency/UX scenarios and verifies 0-satoshi discrepancy.
func RunDressRehearsal(ctx context.Context, cfg DressRehearsalConfig) (*DressRehearsalReport, error) {
	started := time.Now()
	baseDir := strings.TrimSpace(cfg.WorkDir)
	ownsDir := false
	if baseDir == "" {
		td, err := os.MkdirTemp("", "nektar-dress-rehearsal-*")
		if err != nil {
			return nil, err
		}
		baseDir = td
		ownsDir = true
	}
	if ownsDir {
		defer os.RemoveAll(baseDir)
	}
	if cfg.SwarmWidth <= 0 {
		cfg.SwarmWidth = 50
	}

	rep := &DressRehearsalReport{
		StartedAt: started.UTC().Format(time.RFC3339),
		AllPassed: true,
	}
	var cons SatoshiConservation
	steps := []struct {
		id    string
		title string
		fn    func(context.Context, string, *latencyRecorder, *SatoshiConservation) (int, string, error)
	}{
		{"S1", "1-Toggle Hermetic Mainnet <-> Testnet Isolation Torture", runScenarioS1Isolation},
		{"S2", "Zero-Sat Cold-Start NAT Seller, Handle & Buyer Co-Anchor", runScenarioS2ColdStartNAT},
		{"S3", ">384 KiB Volumetric Capsule v1->v2->v3 & bstore Delta-Dedup", runScenarioS3VolumetricDedup},
		{"S4", fmt.Sprintf("%dx Parallel Swarm Micropayments & Atomic Multi-Payee Splits", cfg.SwarmWidth), func(c context.Context, d string, lr *latencyRecorder, sc *SatoshiConservation) (int, string, error) {
			return runScenarioS4SwarmAndSplits(c, d, cfg.SwarmWidth, lr, sc)
		}},
		{"S5", "True SSE L0-Proxy, XSS Hardening & 3 SEP-1865 ui:// MCP Apps", runScenarioS5ProxyAndMCPApps},
		{"S6", "Multi-Hub <200ms Failover, GASP, SIGKILL Outbox & Bare-Metal Restore", runScenarioS6ChaosAndRecovery},
		{"S7", "10x Autonomous Economy: Hybrid Recall, DLEQ Fault, 1-Click Approval & Pipeline", runScenarioS7Autonomous10x},
	}

	for _, st := range steps {
		sDir := filepath.Join(baseDir, st.id)
		_ = os.MkdirAll(sDir, 0o700)
		lr := &latencyRecorder{}
		t0 := time.Now()
		checks, summary, err := st.fn(ctx, sDir, lr, &cons)
		sr := ScenarioResult{
			ID:         st.id,
			Title:      st.title,
			Passed:     err == nil,
			DurationMs: time.Since(t0).Milliseconds(),
			Checks:     checks,
			Latency:    lr.Snapshot(),
			Summary:    summary,
		}
		if err != nil {
			sr.ErrorDetail = err.Error()
			rep.AllPassed = false
		}
		rep.Scenarios = append(rep.Scenarios, sr)
	}

	rep.Conservation = cons
	if !cons.ExactMatch {
		rep.AllPassed = false
	}
	rep.CompletedAt = time.Now().UTC().Format(time.RFC3339)
	rep.TotalMs = time.Since(started).Milliseconds()
	if !rep.AllPassed {
		return rep, errors.New("dress rehearsal failed one or more scenarios")
	}
	return rep, nil
}

type dressNode struct {
	dir    string
	db     *store.DB
	port   *chain.Port
	mem    *memory.Service
	eng    *market.Engine
	disc   *discovery.Service
	broker *market.Broker
	app    *server.App
	ts     *httptest.Server
}

func (n *dressNode) Close() {
	if n == nil {
		return
	}
	if n.ts != nil {
		n.ts.CloseClientConnections()
		n.ts.Close()
	}
	if n.app != nil {
		n.app.Close()
	}
	if n.broker != nil {
		n.broker.Stop()
	}
	if n.eng != nil {
		_ = n.eng.CloseWorkflows()
	}
	if n.mem != nil {
		_ = n.mem.Close()
	}
	if n.port != nil {
		_ = n.port.Close()
	}
	if n.db != nil {
		_ = n.db.Close()
	}
}

func openDressNode(
	ctx context.Context,
	dir, netName string,
	shared *chain.SharedMemoryChain,
	hubURLs []string,
	handle, office string,
	objs bstack.ObjectStore,
	withHTTP bool,
	zeroInitialBalance bool,
) (*dressNode, error) {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, err
	}
	db, err := store.Open(filepath.Join(dir, "nektar.sqlite"))
	if err != nil {
		return nil, err
	}
	cCfg := chain.Config{
		Network:           netName,
		DataDir:           dir,
		SharedMemoryChain: shared,
	}
	if netName == "main" || netName == "testnet" {
		cCfg.TestTracker = shared
	}
	port, err := chain.Open(ctx, cCfg)
	if err != nil {
		_ = db.Close()
		return nil, err
	}
	if zeroInitialBalance && netName == "memory" && port.BalanceSats() > 0 {
		raw21 := make([]byte, 21)
		raw21[0] = 0x6f
		burnAddr := base58.Encode(append(raw21, core.DSHA256(raw21)[:4]...))
		if _, sErr := port.Sweep(ctx, nwallet.SweepArgs{ToAddress: burnAddr, OverrideGuard: true}); sErr != nil {
			_ = port.Close()
			_ = db.Close()
			return nil, fmt.Errorf("drain initial balance for cold-start test node: %w", sErr)
		}
	}
	if objs == nil {
		objs = bstack.NewMemoryObjectStore()
	}
	mem, err := memory.New(db, port, bstack.NewGroupRegistry(), objs, memory.Config{})
	if err != nil {
		_ = port.Close()
		_ = db.Close()
		return nil, err
	}
	eng := market.NewEngine(mem, market.DefaultPolicy())
	disc := discovery.New(mem, hubURLs, nil)
	br := market.NewBroker(mem, eng, disc, market.BrokerConfig{
		Handle:         handle,
		BboxOffice:     office,
		CollectTimeout: 1500 * time.Millisecond,
		GraceTimeout:   50 * time.Millisecond,
	})
	dn := &dressNode{dir: dir, db: db, port: port, mem: mem, eng: eng, disc: disc, broker: br}
	if withHTTP {
		app, aErr := server.NewApp(mem, eng, server.Config{
			DataDir:       dir,
			Broker:        br,
			Discovery:     disc,
			OperatorToken: "op-dress-tok",
			APIToken:      "ag-dress-tok",
		})
		if aErr != nil {
			dn.Close()
			return nil, aErr
		}
		ts := httptest.NewServer(app.Handler())
		br.SetPublicURL(ts.URL)
		dn.app = app
		dn.ts = ts
	}
	if len(hubURLs) > 0 {
		br.Start(ctx)
	}
	return dn, nil
}

func base58Encode25(raw21 []byte) string {
	return base58.Encode(append(raw21, core.DSHA256(raw21)[:4]...))
}

func sha256FileHex(p string) string {
	raw, err := os.ReadFile(p)
	if err != nil {
		return ""
	}
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:])
}

func runScenarioS1Isolation(ctx context.Context, dir string, lr *latencyRecorder, _ *SatoshiConservation) (int, string, error) {
	t0 := time.Now()
	sharedTest := chain.NewSharedMemoryChain()
	sharedMain := chain.NewSharedMemoryChain()
	testDir := filepath.Join(dir, "test")
	mainDir := filepath.Join(dir, "main")

	testNode, err := openDressNode(ctx, testDir, "testnet", sharedTest, nil, "", "", nil, true, true)
	if err != nil {
		return 0, "", fmt.Errorf("open testnet profile: %w", err)
	}
	defer testNode.Close()

	mainNode, err := openDressNode(ctx, mainDir, "main", sharedMain, nil, "", "", nil, true, true)
	if err != nil {
		return 0, "", fmt.Errorf("open mainnet profile: %w", err)
	}
	defer mainNode.Close()

	checks := 0
	// 1. Sentinel cross-check: opening testDir as "main" MUST fail closed with ErrCrossNetworkDataDir.
	if sErr := core.VerifyOrInitDataDirSentinel(testDir, "main"); !errors.Is(sErr, core.ErrCrossNetworkDataDir) {
		return checks, "", fmt.Errorf("expected ErrCrossNetworkDataDir on sentinel mismatch, got %w", sErr)
	}
	checks++

	// Mint Testnet artifacts: Memory Receipt (`nektarr1.*`), `.nkt` Capsule, Box Receipt (`nektarx1.*`), `.nktbak` Backup.
	rem, err := testNode.mem.Remember(ctx, memory.RememberInput{Shard: "iso", Path: "note.md", Text: "Testnet isolation probe fact 42.", Public: true})
	if err != nil {
		return checks, "", err
	}
	ga, err := testNode.mem.GroundedAnswer(ctx, memory.GroundedAnswerInput{
		AllowUnanchoredDraft: true,
		Claims: []reasoning.Claim{{
			Text:   "Testnet isolation probe fact 42.",
			Cites:  []reasoning.FragmentRef{{Shard: "iso", Seq: rem.Seq}},
			Quotes: []reasoning.QuoteCite{{Shard: "iso", Seq: rem.Seq, Quote: "Testnet isolation probe fact 42."}},
		}},
	})
	if err != nil || ga.ReceiptToken == "" {
		return checks, "", fmt.Errorf("mint testnet receipt: %w", err)
	}
	_, _, capBytes, err := testNode.mem.ExportCapsule(ctx, "iso", "main", "")
	if err != nil {
		return checks, "", fmt.Errorf("export testnet capsule: %w", err)
	}
	tbTest := testNode.app.Toolbox()
	signPub, err := testNode.port.SigningPubKey(ctx)
	if err != nil {
		return checks, "", err
	}
	boxRcp := sandbox.ExecutionReceipt{
		Version:        2,
		Network:        "testnet",
		SkillName:      "iso-box",
		SkillVersion:   "1.0.0",
		WasmSHA256:     strings.Repeat("a", 64),
		ManifestSHA256: strings.Repeat("b", 64),
		InputSHA256:    strings.Repeat("c", 64),
		OutputSHA256:   strings.Repeat("d", 64),
		ExecutorPubHex: hex.EncodeToString(signPub.Compressed()),
		Timestamp:      time.Now().Unix(),
	}
	rcpDig, err := boxRcp.SignableDigest()
	if err != nil {
		return checks, "", err
	}
	rcpSig, err := testNode.port.SignDigest(ctx, rcpDig)
	if err != nil {
		return checks, "", err
	}
	boxRcp.SignatureDERHex = hex.EncodeToString(rcpSig)
	boxToken, err := boxRcp.EncodeToken()
	if err != nil {
		return checks, "", err
	}
	if _, err = sandbox.VerifyExecutionReceiptForNetwork(boxToken, "testnet"); err != nil {
		return checks, "", fmt.Errorf("verify testnet box receipt on testnet: %w", err)
	}
	var boxOut struct {
		ReceiptToken string
	}
	boxOut.ReceiptToken = boxToken

	bakPath := filepath.Join(dir, "testnet.nktbak")
	if _, _, _, err = backup.CreateEncryptedArchiveToFileWithPassphrase(ctx, testNode.db, testNode.port, testDir, bakPath, "dress-pass-123"); err != nil {
		return checks, "", fmt.Errorf("create testnet backup: %w", err)
	}

	mainSQLiteBefore := sha256FileHex(filepath.Join(mainDir, "nektar.sqlite"))

	// Attack 2: Testnet nektarr1.* receipt -> Mainnet verifier (DB isolation + portable AuditBundle network guard)
	rvMain, err := mainNode.mem.VerifyReceipt(ctx, ga.ReceiptToken)
	if err != nil || rvMain == nil || rvMain.OK || rvMain.Verdict != "red" {
		return checks, "", fmt.Errorf("attack 2a (nektarr1 DB isolation) expected red/!OK on Mainnet, got %+v err=%w", rvMain, err)
	}
	ab := memory.AuditBundle{
		Version:      1,
		ReceiptToken: ga.ReceiptToken,
		Receipt:      *ga.Receipt,
		TruthNote:    reasoning.TruthNote,
	}
	abCanon, _ := core.CanonicalJSON(ab)
	ab.BundleHash = core.ToHex(core.DSHA256(core.Concat(core.TagAuditBundleV1, abCanon)))
	avMain, err := memory.VerifyAuditBundle(ctx, &ab, memory.AuditVerifyOptions{ExpectedNetwork: "main", OfflineStructural: true})
	if err != nil || avMain == nil || avMain.OK || !strings.Contains(avMain.Reason, core.ErrCrossNetworkArtifact.Error()) {
		return checks, "", fmt.Errorf("attack 2b (nektarr1 cross-net AuditBundle) expected ErrCrossNetworkArtifact, got %+v err=%w", avMain, err)
	}
	checks++

	// Attack 3: Testnet nektarx1.* box receipt -> Mainnet verifier
	if _, err = sandbox.VerifyExecutionReceiptForNetwork(boxOut.ReceiptToken, "main"); !errors.Is(err, core.ErrCrossNetworkArtifact) {
		return checks, "", fmt.Errorf("attack 3 (nektarx1 cross-net) expected ErrCrossNetworkArtifact, got %w", err)
	}
	checks++

	// Attack 4: Testnet WIF ('c...') -> Mainnet wallet parser
	testIDRaw, _ := os.ReadFile(filepath.Join(testDir, "wallet", "identity.json"))
	if _, err = nwallet.ValidateAndNormalizeIdentityJSON(testIDRaw, true, true); !errors.Is(err, core.ErrCrossNetworkWIF) {
		return checks, "", fmt.Errorf("attack 4 (testnet WIF -> main) expected ErrCrossNetworkWIF, got %w", err)
	}
	checks++

	// Attack 5: Testnet P2PKH address -> Mainnet address guard
	testAddr, _ := testNode.port.FundAddress()
	if err = core.ValidateAddressForNetwork(testAddr, true); !errors.Is(err, core.ErrCrossNetworkAddress) {
		return checks, "", fmt.Errorf("attack 5 (testnet addr %s -> main) expected ErrCrossNetworkAddress, got %w", testAddr, err)
	}
	checks++

	// Attack 6: Testnet .nkt Capsule -> Mainnet ImportCapsule
	if _, err = mainNode.mem.ImportCapsule(ctx, capBytes, "", "iso-imported", "main", true); !errors.Is(err, core.ErrCrossNetworkArtifact) {
		return checks, "", fmt.Errorf("attack 6 (testnet .nkt -> main) expected ErrCrossNetworkArtifact, got %w", err)
	}
	checks++

	// Attack 7: Testnet .nktbak -> Mainnet Restore
	if _, err = backup.RestoreArchiveFileWithPassphrase(ctx, bakPath, filepath.Join(dir, "main-restore"), "main", "dress-pass-123"); !errors.Is(err, core.ErrCrossNetworkBackup) {
		return checks, "", fmt.Errorf("attack 7 (testnet .nktbak -> main) expected ErrCrossNetworkBackup, got %w", err)
	}
	checks++

	// Attack 8: Mainnet JoinHost against Testnet Hub (/readyz + /listTopicManagers) + MCP Bridge reboot mismatch
	testHub := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/readyz":
			_ = json.NewEncoder(w).Encode(map[string]any{"ok": true})
		case "/listTopicManagers":
			_ = json.NewEncoder(w).Encode(map[string]any{"tm_nektar_test_a": map[string]any{"name": "Nektar Testnet"}})
		case "/manifest.json":
			_ = json.NewEncoder(w).Encode(map[string]any{"brc180": "1.0", "topics": []string{"tm_nektar_test_a"}})
		default:
			http.NotFound(w, r)
		}
	}))
	defer testHub.Close()
	mainLoopbackDisc := discovery.New(mainNode.mem, nil, testHub.Client())
	if _, _, err = mainLoopbackDisc.JoinHost(ctx, testHub.URL); !errors.Is(err, core.ErrCrossNetworkHub) {
		return checks, "", fmt.Errorf("attack 8a (testnet hub -> main JoinHost) expected ErrCrossNetworkHub, got %w", err)
	}
	var outBuf bytes.Buffer
	if err = server.RunStdioBridgeForNetwork(ctx, testNode.ts.URL, "ag-dress-tok", "main", strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"tools/list"}`+"\n"), &outBuf); !errors.Is(err, core.ErrCrossNetworkArtifact) {
		return checks, "", fmt.Errorf("attack 8b (mcp bridge cross-net) expected ErrCrossNetworkArtifact, got %w", err)
	}
	checks += 2

	// Attack 9: Switchboard requires operator/UI auth (unprivileged agent callers fail closed)
	agentCtx := server.WithCallerAuth(ctx, server.CallerAuth{Authenticated: true, IsOperator: false})
	if _, err = tbTest.ExecSwitchNetwork(agentCtx, server.SwitchNetworkInput{Network: "main"}); err == nil {
		return checks, "", errors.New("expected ExecSwitchNetwork(main) without operator auth to fail")
	}
	opCtx := server.WithCallerAuth(ctx, server.CallerAuth{Authenticated: true, IsOperator: true})
	if _, err = tbTest.ExecSwitchNetwork(opCtx, server.SwitchNetworkInput{Network: "main"}); err != nil {
		return checks, "", fmt.Errorf("ExecSwitchNetwork(main): %w", err)
	}
	checks += 2

	mainSpent, _, _, _ := mainNode.port.SpendGuard().Stats()
	mainSQLiteAfter := sha256FileHex(filepath.Join(mainDir, "nektar.sqlite"))
	if mainSpent != 0 || mainSQLiteBefore != mainSQLiteAfter {
		return checks, "", fmt.Errorf("cross-contamination detected: mainSpent=%d dbChanged=%v", mainSpent, mainSQLiteBefore != mainSQLiteAfter)
	}
	lr.Record(time.Since(t0))
	return checks, fmt.Sprintf("%d/%d cross-network guards blocked; 0 B Mainnet DB diff, 0 sats Mainnet spend", checks, checks), nil
}
