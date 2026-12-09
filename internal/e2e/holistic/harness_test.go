package holistic_test

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/kryptokrates/nektar/internal/autonomy"
	"github.com/kryptokrates/nektar/internal/backup"
	"github.com/kryptokrates/nektar/internal/bstack"
	"github.com/kryptokrates/nektar/internal/chain"
	"github.com/kryptokrates/nektar/internal/core"
	"github.com/kryptokrates/nektar/internal/discovery"
	"github.com/kryptokrates/nektar/internal/market"
	"github.com/kryptokrates/nektar/internal/memory"
	"github.com/kryptokrates/nektar/internal/server"
	"github.com/kryptokrates/nektar/internal/store"
)

type callMetric struct {
	Method string
	Path   string
	Status int
	Dur    time.Duration
}

type frictionTelemetry struct {
	mu       sync.Mutex
	calls    []callMetric
	findings []string
}

func newFrictionTelemetry() *frictionTelemetry {
	return &frictionTelemetry{}
}

func (ft *frictionTelemetry) recordCall(method, path string, status int, dur time.Duration) {
	ft.mu.Lock()
	ft.calls = append(ft.calls, callMetric{Method: method, Path: path, Status: status, Dur: dur})
	ft.mu.Unlock()
}

func (ft *frictionTelemetry) note(format string, args ...any) {
	ft.mu.Lock()
	ft.findings = append(ft.findings, fmt.Sprintf(format, args...))
	ft.mu.Unlock()
}

func (ft *frictionTelemetry) logSummary(t *testing.T, label string) {
	t.Helper()
	ft.mu.Lock()
	calls := append([]callMetric(nil), ft.calls...)
	findings := append([]string(nil), ft.findings...)
	ft.mu.Unlock()

	if len(calls) == 0 && len(findings) == 0 {
		return
	}
	slices.SortFunc(calls, func(a, b callMetric) int {
		if a.Dur > b.Dur {
			return -1
		}
		if a.Dur < b.Dur {
			return 1
		}
		return 0
	})
	var stateDurs []time.Duration
	for _, c := range calls {
		if c.Path == "/state" {
			stateDurs = append(stateDurs, c.Dur)
		}
	}
	var sb strings.Builder
	fmt.Fprintf(&sb, "HOLISTIC_TELEMETRY [%s]: total_http_calls=%d", label, len(calls))
	if len(stateDurs) > 0 {
		fmt.Fprintf(&sb, " | /state_calls=%d (max=%v, min=%v)", len(stateDurs), stateDurs[0].Round(time.Microsecond), stateDurs[len(stateDurs)-1].Round(time.Microsecond))
	}
	topN := min(5, len(calls))
	if topN > 0 {
		sb.WriteString(" | slowest=")
		for i := range topN {
			if i > 0 {
				sb.WriteString(", ")
			}
			fmt.Fprintf(&sb, "%s %s[%d]=%v", calls[i].Method, calls[i].Path, calls[i].Status, calls[i].Dur.Round(time.Microsecond))
		}
	}
	t.Log(sb.String())
	for _, f := range findings {
		t.Logf("HOLISTIC_FRICTION [%s]: %s", label, f)
	}
}

type nodeOpts struct {
	name               string
	sharedChain        *chain.SharedMemoryChain
	hubURLs            []string
	bboxOffice         string
	apiToken           string
	operatorToken      string
	toolProfile        string
	toolPrices         map[string]uint64
	openAIUpstream     string
	anthropicUpstream  string
	exposeWalletWire   bool
	loopbackBRC100Auth bool
	marketDisabled     bool
	enableZK           bool
	withBackup         bool
	withWatchdog       bool
	withWorkflows      bool
	warmFuelCount      int
	warmFuelSats       uint64
	spendGuardMaxDay   uint64
	spendGuardMaxFee   uint64
	publicURL          string
	seedWelcome        bool
}

type holisticNode struct {
	name          string
	dataDir       string
	backupDir     string
	db            *store.DB
	port          *chain.Port
	mem           *memory.Service
	mkt           *market.Engine
	disc          *discovery.Service
	broker        *market.Broker
	watchdog      *autonomy.Watchdog
	backupMgr     *backup.Manager
	wfClient      *market.WorkflowClient
	app           *server.App
	ts            *httptest.Server
	client        *http.Client
	noRedirClient *http.Client
	apiToken      string
	opToken       string
	tel           *frictionTelemetry
}

func isolateHomeEnv(t *testing.T) string {
	t.Helper()
	fakeHome := t.TempDir()
	nektarDir := filepath.Join(fakeHome, ".nektar")
	if err := os.MkdirAll(nektarDir, 0o700); err != nil {
		t.Fatalf("mkdir fake home: %v", err)
	}
	t.Setenv("HOME", fakeHome)
	t.Setenv("USERPROFILE", fakeHome)
	t.Setenv("APPDATA", filepath.Join(fakeHome, "AppData", "Roaming"))
	t.Setenv("LOCALAPPDATA", filepath.Join(fakeHome, "AppData", "Local"))
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(fakeHome, ".config"))
	t.Setenv("NEKTAR_DATA_DIR", nektarDir)
	t.Setenv("NEKTAR_ISOLATED_DAEMON", "1")
	t.Setenv("NEKTAR_NO_AUTO_WATCH", "1")
	return fakeHome
}

func spawnHolisticNode(t *testing.T, ctx context.Context, opts nodeOpts) *holisticNode {
	t.Helper()
	if opts.name == "" {
		opts.name = "node"
	}
	dir := t.TempDir()
	db, err := store.Open(filepath.Join(dir, "nektar.sqlite"))
	if err != nil {
		t.Fatalf("%s store.Open: %v", opts.name, err)
	}

	sg := core.SpendGuardOpts{
		MaxFeeSatsPerTx: 50_000,
		MaxSpendSatsDay: 5_000_000,
	}
	if opts.spendGuardMaxDay > 0 {
		sg.MaxSpendSatsDay = opts.spendGuardMaxDay
	}
	if opts.spendGuardMaxFee > 0 {
		sg.MaxFeeSatsPerTx = opts.spendGuardMaxFee
	}
	port, err := chain.Open(ctx, chain.Config{
		Network:           "memory",
		DataDir:           dir,
		SpendGuard:        sg,
		SharedMemoryChain: opts.sharedChain,
	})
	if err != nil {
		_ = db.Close()
		t.Fatalf("%s chain.Open: %v", opts.name, err)
	}
	fuelCnt := opts.warmFuelCount
	if fuelCnt <= 0 {
		fuelCnt = 12
	}
	fuelSats := opts.warmFuelSats
	if fuelSats == 0 {
		fuelSats = 5_000
	}
	if port.Engine() != nil {
		_, _ = port.Engine().FuelKeeper().WarmFuel(ctx, fuelCnt, fuelSats)
	}

	objStore, err := bstack.NewFileObjectStore(dir)
	if err != nil {
		_ = db.Close()
		t.Fatalf("%s bstack.NewFileObjectStore: %v", opts.name, err)
	}
	mem, err := memory.New(db, port, bstack.NewGroupRegistry(), objStore, memory.Config{
		DatalogRules: []string{
			`trusted_host(X) :- owns(X, Y), verified(Y).`,
		},
	})
	if err != nil {
		_ = db.Close()
		t.Fatalf("%s memory.New: %v", opts.name, err)
	}
	if opts.seedWelcome {
		_, _ = mem.EnsureWelcome(ctx)
	}

	mkt := market.NewEngine(mem, market.DefaultPolicy())
	disc := discovery.New(mem, opts.hubURLs, nil)
	office := opts.bboxOffice
	if office == "" {
		office = bstack.NewBboxOffice("nektar")
	}
	broker := market.NewBroker(mem, mkt, disc, market.BrokerConfig{
		Handle:         opts.name + "@nektar.test",
		BboxOffice:     office,
		CollectTimeout: 3500 * time.Millisecond,
	})

	var wfClient *market.WorkflowClient
	var detachWF func()
	if opts.withWorkflows {
		wc, wErr := mkt.StartWorkflows(ctx, dir)
		if wErr != nil {
			_ = db.Close()
			t.Fatalf("%s StartWorkflows: %v", opts.name, wErr)
		}
		wfClient = wc
		broker.SetWorkflowClient(wc)
	} else {
		detachWF = market.AttachTestWorkflows(broker)
	}

	var wd *autonomy.Watchdog
	if opts.withWatchdog {
		wd = autonomy.NewWatchdog(autonomy.Config{})
		broker.SetWatchdog(wd)
	}

	var bakMgr *backup.Manager
	var backupDir string
	if opts.withBackup {
		backupDir = t.TempDir()
		sink, sErr := backup.NewLocalDirSink(backupDir)
		if sErr != nil {
			_ = db.Close()
			t.Fatalf("%s backup.NewLocalDirSink: %v", opts.name, sErr)
		}
		bakMgr = backup.NewManager(backup.Config{
			DB:      db,
			Port:    port,
			DataDir: dir,
			Sink:    sink,
			Keep:    3,
		})
	}

	profile := opts.toolProfile
	if profile == "" {
		if opts.marketDisabled {
			profile = "memory"
		} else {
			profile = "agent"
		}
	}

	app, err := server.NewApp(mem, mkt, server.Config{
		ListenAddr:         "127.0.0.1:0",
		PublicURL:          opts.publicURL,
		DataDir:            dir,
		APIToken:           opts.apiToken,
		OperatorToken:      opts.operatorToken,
		ToolProfile:        profile,
		ToolPrices:         opts.toolPrices,
		OpenAIUpstream:     opts.openAIUpstream,
		AnthropicUpstream:  opts.anthropicUpstream,
		Discovery:          disc,
		Broker:             broker,
		Watchdog:           wd,
		Backup:             bakMgr,
		WorkflowClient:     wfClient,
		ExposeWalletWire:   opts.exposeWalletWire,
		LoopbackBRC100Auth: opts.loopbackBRC100Auth,
		MarketDisabled:     opts.marketDisabled,
		EnableZK:           opts.enableZK,
	})
	if err != nil {
		_ = db.Close()
		t.Fatalf("%s server.NewApp: %v", opts.name, err)
	}
	ts := httptest.NewServer(app.Handler())
	broker.SetPublicURL(ts.URL)

	tel := newFrictionTelemetry()
	node := &holisticNode{
		name:      opts.name,
		dataDir:   dir,
		backupDir: backupDir,
		db:        db,
		port:      port,
		mem:       mem,
		mkt:       mkt,
		disc:      disc,
		broker:    broker,
		watchdog:  wd,
		backupMgr: bakMgr,
		wfClient:  wfClient,
		app:       app,
		ts:        ts,
		client:    &http.Client{Timeout: 15 * time.Second},
		noRedirClient: &http.Client{
			Timeout: 15 * time.Second,
			CheckRedirect: func(*http.Request, []*http.Request) error {
				return http.ErrUseLastResponse
			},
		},
		apiToken: opts.apiToken,
		opToken:  opts.operatorToken,
		tel:      tel,
	}

	t.Cleanup(func() {
		tel.logSummary(t, opts.name)
		ts.CloseClientConnections()
		ts.Close()
		app.Close()
		broker.Stop()
		drainCtx, drainCancel := context.WithTimeout(context.Background(), 2*time.Second)
		disc.Close(drainCtx)
		drainCancel()
		if detachWF != nil {
			detachWF()
		}
		_ = mem.Close()
		_ = port.Close()
		_ = db.Close()
	})
	return node
}

func (n *holisticNode) opHeaders() http.Header {
	h := make(http.Header)
	if n.opToken != "" {
		h.Set("Authorization", "Bearer "+n.opToken)
	}
	h.Set("Content-Type", "application/json")
	return h
}

func (n *holisticNode) apiHeaders() http.Header {
	h := make(http.Header)
	if n.apiToken != "" {
		h.Set("Authorization", "Bearer "+n.apiToken)
	}
	h.Set("Content-Type", "application/json")
	return h
}

func (n *holisticNode) browserHeaders() http.Header {
	h := make(http.Header)
	h.Set("Origin", n.ts.URL)
	h.Set("X-Nektar-CSRF", "1")
	h.Set("Content-Type", "application/json")
	return h
}

func (n *holisticNode) doRaw(t *testing.T, ctx context.Context, method, path string, body []byte, hdrs http.Header, cookies ...*http.Cookie) (int, http.Header, []byte) {
	t.Helper()
	return n.doRawWithClient(t, ctx, n.client, method, path, body, hdrs, cookies...)
}

func (n *holisticNode) doRawWithClient(t *testing.T, ctx context.Context, hc *http.Client, method, path string, body []byte, hdrs http.Header, cookies ...*http.Cookie) (int, http.Header, []byte) {
	t.Helper()
	var rdr io.Reader
	if body != nil {
		rdr = bytes.NewReader(body)
	}
	req, err := http.NewRequestWithContext(ctx, method, n.ts.URL+path, rdr)
	if err != nil {
		t.Fatalf("%s %s new request: %v", method, path, err)
	}
	for k, vals := range hdrs {
		for _, v := range vals {
			req.Header.Add(k, v)
		}
	}
	for _, c := range cookies {
		req.AddCookie(c)
	}
	start := time.Now()
	resp, err := hc.Do(req)
	dur := time.Since(start)
	if err != nil {
		t.Fatalf("%s %s do: %v", method, path, err)
	}
	defer func() { _ = resp.Body.Close() }()
	raw, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("%s %s read body: %v", method, path, err)
	}
	cleanPath := path
	if idx := strings.IndexByte(cleanPath, '?'); idx >= 0 {
		cleanPath = cleanPath[:idx]
	}
	n.tel.recordCall(method, cleanPath, resp.StatusCode, dur)
	return resp.StatusCode, resp.Header.Clone(), raw
}

func (n *holisticNode) doJSON(t *testing.T, ctx context.Context, method, path string, in any, out any, hdrs http.Header, cookies ...*http.Cookie) (int, []byte) {
	t.Helper()
	var body []byte
	if in != nil {
		b, err := json.Marshal(in)
		if err != nil {
			t.Fatalf("%s %s marshal: %v", method, path, err)
		}
		body = b
	}
	h := make(http.Header)
	for k, vals := range hdrs {
		h[k] = append([]string(nil), vals...)
	}
	if in != nil && h.Get("Content-Type") == "" {
		h.Set("Content-Type", "application/json")
	}
	status, _, raw := n.doRaw(t, ctx, method, path, body, h, cookies...)
	if out != nil && len(raw) > 0 {
		_ = json.Unmarshal(raw, out)
	}
	return status, raw
}

func (n *holisticNode) mcpCall(t *testing.T, ctx context.Context, hdrs http.Header, id int, method string, params any) (int, map[string]any, []byte) {
	t.Helper()
	payload := map[string]any{
		"jsonrpc": "2.0",
		"id":      id,
		"method":  method,
	}
	if params != nil {
		payload["params"] = params
	}
	body, err := json.Marshal(payload)
	if err != nil {
		t.Fatalf("mcp marshal: %v", err)
	}
	h := make(http.Header)
	for k, vals := range hdrs {
		h[k] = append([]string(nil), vals...)
	}
	h.Set("Content-Type", "application/json")
	h.Set("Accept", "application/json, text/event-stream")
	status, respHdrs, raw := n.doRaw(t, ctx, http.MethodPost, "/mcp", body, h)
	ct := strings.ToLower(respHdrs.Get("Content-Type"))
	var parsed map[string]any
	if strings.Contains(ct, "text/event-stream") {
		for _, line := range strings.Split(string(raw), "\n") {
			line = strings.TrimSpace(line)
			if data, ok := strings.CutPrefix(line, "data:"); ok {
				data = strings.TrimSpace(data)
				if data == "" {
					continue
				}
				var candidate map[string]any
				if json.Unmarshal([]byte(data), &candidate) == nil && candidate["jsonrpc"] != nil {
					parsed = candidate
				}
			}
		}
	} else if len(raw) > 0 {
		_ = json.Unmarshal(raw, &parsed)
	}
	return status, parsed, raw
}

func repoRootDir(t *testing.T) string {
	t.Helper()
	_, thisFile, _, ok := runtime.Caller(0)
	if !ok {
		t.Fatal("runtime.Caller failed")
	}
	return filepath.Clean(filepath.Join(filepath.Dir(thisFile), "..", "..", ".."))
}

var (
	compiledBinOnce sync.Once
	compiledBinPath string
	compiledBinErr  error
)

func ensureNektarBinary(t *testing.T) string {
	t.Helper()
	compiledBinOnce.Do(func() {
		root := repoRootDir(t)
		tmpDir, err := os.MkdirTemp("", "nektar-holistic-bin-*")
		if err != nil {
			compiledBinErr = err
			return
		}
		name := "nektar"
		if runtime.GOOS == "windows" {
			name = "nektar.exe"
		}
		outPath := filepath.Join(tmpDir, name)
		buildCtx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
		defer cancel()
		cmd := exec.CommandContext(buildCtx, "go", "build", "-o", outPath, "./cmd/nektar")
		cmd.Dir = root
		out, err := cmd.CombinedOutput()
		if err != nil {
			compiledBinErr = fmt.Errorf("go build ./cmd/nektar failed: %w\n%s", err, string(out))
			return
		}
		compiledBinPath = outPath
	})
	if compiledBinErr != nil {
		t.Fatalf("compile nektar binary: %v", compiledBinErr)
	}
	return compiledBinPath
}
