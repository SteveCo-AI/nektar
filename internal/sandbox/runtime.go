package sandbox

import (
	"bytes"
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	lru "github.com/hashicorp/golang-lru/v2"
	"github.com/tetratelabs/wazero"
	"github.com/tetratelabs/wazero/api"
	"github.com/tetratelabs/wazero/imports/wasi_snapshot_preview1"
	"golang.org/x/sync/singleflight"

	"github.com/kryptokrates/nektar/internal/core"
	"github.com/kryptokrates/nektar/internal/policy"
)

// HostBridge provides optional Tier-1 runtime operations guarded live by Cedar policies.
type HostBridge interface {
	RecallJSON(ctx context.Context, principal policy.Principal, shard, query string, limit int) ([]byte, error)
	RememberText(ctx context.Context, principal policy.Principal, shard, text string) ([]byte, error)
	RepoRootForRead() string
}

// ExecuteRequest configures one Cedar-gated WASM skill invocation inside wazero.
type ExecuteRequest struct {
	CapsuleHash  string
	CommitHash   string
	Manifest     SkillManifest
	WasmBytes    []byte
	Input        []byte
	Principal    policy.Principal
	PolicyText   string
	PolicyCommit *policy.PolicyCommitment
	Host              HostBridge
	Network           string
	BuyerPubHex       string
	ExecutorPub       string
	SellerPubHex      string
	PaymentTxID       string
	PaymentVout       uint32
	PaymentBEEFHex    string
	PaidSats          uint64
	PaymentMined      bool
	TEEScheme         string
	TEEMeasurementHex string
	TEEReportB64      string
	InputPrevalidated bool
	SignDigest        func(digest []byte) ([]byte, error)
}

// ExecuteResult holds the skill output, Cedar audit trail, and optional signed nektarx1.* receipt.
type ExecuteResult struct {
	Output           []byte                   `json:"output"`
	DecisionReceipts []policy.DecisionReceipt `json:"decisionReceipts,omitempty"`
	Receipt          *ExecutionReceipt        `json:"receipt,omitempty"`
	ReceiptToken     string                   `json:"receiptToken,omitempty"`
	ElapsedMs        int64                    `json:"elapsedMs"`
}

type deterministicZeroReader struct{}

func (deterministicZeroReader) Read(p []byte) (int, error) {
	for i := range p {
		p[i] = 0
	}
	return len(p), nil
}

type tier0PoolKey struct {
	wasmSHA        [32]byte
	maxMemoryPages uint32
}

type tier0RuntimeEntry struct {
	rt       wazero.Runtime
	compiled wazero.CompiledModule
	refs     atomic.Int32
	evicted  atomic.Bool
	closeOne sync.Once
}

func (e *tier0RuntimeEntry) acquire() bool {
	for {
		cur := e.refs.Load()
		if cur < 0 || e.evicted.Load() {
			return false
		}
		if e.refs.CompareAndSwap(cur, cur+1) {
			if e.evicted.Load() {
				e.release()
				return false
			}
			return true
		}
	}
}

func (e *tier0RuntimeEntry) release() {
	if e.refs.Add(-1) == 0 && e.evicted.Load() {
		e.closeNow()
	}
}

func (e *tier0RuntimeEntry) markEvicted() {
	e.evicted.Store(true)
	if e.refs.Load() == 0 {
		e.closeNow()
	}
}

func (e *tier0RuntimeEntry) closeNow() {
	e.closeOne.Do(func() {
		if e.rt != nil {
			_ = e.rt.Close(context.Background())
		}
	})
}

const maxTier0PooledRuntimes = 32

// Engine executes verified Active .nkt WASM skills inside pure-Go wazero sandboxes with
// hard memory/timeout caps, bounded concurrency, RE2 I/O gates, and live Cedar authorization.
type Engine struct {
	httpCli           *http.Client
	compCache         wazero.CompilationCache
	compileSem        chan struct{}
	execSem           chan struct{}
	compiledKeys      *lru.Cache[[32]byte, struct{}]
	verifiedManifests *lru.Cache[string, struct{}]
	tier0Mu           sync.Mutex
	tier0Pool         *lru.Cache[tier0PoolKey, *tier0RuntimeEntry]
	tier0Flight       singleflight.Group
	compileFlight     singleflight.Group
}

// NewEngine constructs a pure-Go wazero sandbox engine with a persistent CompilationCache.
func NewEngine() *Engine {
	return NewEngineWithCacheDir("")
}

// NewEngineWithCacheDir constructs a pure-Go wazero sandbox engine using cacheDir on disk when non-empty.
func NewEngineWithCacheDir(cacheDir string) *Engine {
	maxConc := max(16, runtime.GOMAXPROCS(0)*8)
	var cc wazero.CompilationCache
	if strings.TrimSpace(cacheDir) != "" {
		if err := os.MkdirAll(cacheDir, 0o700); err == nil {
			cc, _ = wazero.NewCompilationCacheWithDir(cacheDir)
		}
	}
	if cc == nil {
		cc = wazero.NewCompilationCache()
	}
	ck, _ := lru.New[[32]byte, struct{}](512)
	vm, _ := lru.New[string, struct{}](512)
	t0, _ := lru.NewWithEvict[tier0PoolKey, *tier0RuntimeEntry](maxTier0PooledRuntimes, func(_ tier0PoolKey, val *tier0RuntimeEntry) {
		if val != nil {
			val.markEvicted()
		}
	})
	return &Engine{
		httpCli: core.SafeHTTPClient(core.SafeHTTPOpts{
			Timeout:      5 * time.Second,
			RequireHTTPS: true,
		}),
		compCache:         cc,
		compileSem:        make(chan struct{}, 2),
		execSem:           make(chan struct{}, maxConc),
		compiledKeys:      ck,
		verifiedManifests: vm,
		tier0Pool:         t0,
	}
}

// Close releases pooled Tier-0 wazero runtimes and the underlying wazero CompilationCache.
func (e *Engine) Close() error {
	if e == nil {
		return nil
	}
	e.tier0Mu.Lock()
	if e.tier0Pool != nil {
		e.tier0Pool.Purge()
	}
	e.tier0Mu.Unlock()
	if e.compCache == nil {
		return nil
	}
	return e.compCache.Close(context.Background())
}

// compileModuleCached compiles wasmBytes with singleflight cold-compile deduplication and
// cache-hit bypass of compileSem so cold WASM compiles can never starve already-cached Boxes.
func (e *Engine) compileModuleCached(ctx context.Context, rt wazero.Runtime, wasmBytes []byte) (wazero.CompiledModule, error) {
	if e.compCache == nil {
		return e.compileWithSem(ctx, rt, wasmBytes)
	}
	var key [32]byte
	copy(key[:], core.SHA256(wasmBytes))
	if e.compiledKeys != nil && e.compiledKeys.Contains(key) {
		return compileModuleDirect(ctx, rt, wasmBytes)
	}
	keyHex := hex.EncodeToString(key[:])
	ch := e.compileFlight.DoChan(keyHex, func() (any, error) {
		compiled, err := e.compileWithSem(ctx, rt, wasmBytes)
		if err != nil {
			return nil, err
		}
		if e.compiledKeys != nil {
			e.compiledKeys.Add(key, struct{}{})
		}
		return compiled, nil
	})
	select {
	case res := <-ch:
		if res.Err != nil {
			return nil, res.Err
		}
		if res.Shared {
			// Waiters share the warmed CompilationCache; compile into their own wazero.Runtime.
			return compileModuleDirect(ctx, rt, wasmBytes)
		}
		return res.Val.(wazero.CompiledModule), nil
	case <-ctx.Done():
		return nil, fmt.Errorf("sandbox: compile queue timeout: %w", ctx.Err())
	}
}

func compileModuleDirect(ctx context.Context, rt wazero.Runtime, wasmBytes []byte) (wazero.CompiledModule, error) {
	compiled, err := rt.CompileModule(ctx, wasmBytes)
	if err != nil {
		return nil, fmt.Errorf("sandbox: compile wasm: %w", err)
	}
	return compiled, nil
}

func (e *Engine) compileWithSem(ctx context.Context, rt wazero.Runtime, wasmBytes []byte) (wazero.CompiledModule, error) {
	if e.compileSem != nil {
		select {
		case e.compileSem <- struct{}{}:
			defer func() { <-e.compileSem }()
		case <-ctx.Done():
			return nil, fmt.Errorf("sandbox: compile queue timeout: %w", ctx.Err())
		}
	}
	compiled, err := rt.CompileModule(ctx, wasmBytes)
	if err != nil {
		return nil, fmt.Errorf("sandbox: compile wasm: %w", err)
	}
	return compiled, nil
}

func resolveSkillPolicyAndPrincipal(req ExecuteRequest) (string, *policy.PolicyCommitment, policy.Principal, error) {
	polText := req.PolicyText
	if strings.TrimSpace(polText) == "" {
		polText = policy.DefaultPolicySet
	}
	pc := req.PolicyCommit
	if pc == nil {
		var cErr error
		pc, cErr = policy.Canonicalize("runtime", polText)
		if cErr != nil {
			return "", nil, policy.Principal{}, cErr
		}
	}
	principal := req.Principal
	if principal.ID == "" {
		// Least-privilege default: untrusted skills default to Level 0, never owner Level 100.
		principal = policy.Principal{Type: "Agent", ID: "skill:" + req.Manifest.Name, Level: 0}
	}
	return polText, pc, principal, nil
}

func (e *Engine) verifyManifestCached(man SkillManifest, wasmBytes []byte) ([32]byte, error) {
	var wasmKey [32]byte
	copy(wasmKey[:], core.SHA256(wasmBytes))
	wasmHex := hex.EncodeToString(wasmKey[:])
	if !strings.EqualFold(wasmHex, man.WasmSHA256) {
		return wasmKey, fmt.Errorf("sandbox: wasm sha256 mismatch: got %s want %s", wasmHex, man.WasmSHA256)
	}
	manHash, mErr := man.ManifestSHA256Hex()
	cacheKey := manHash + ":" + strings.ToLower(man.SignatureDERHex) + ":" + wasmHex
	if mErr == nil && man.SignatureDERHex != "" && e != nil && e.verifiedManifests != nil {
		if e.verifiedManifests.Contains(cacheKey) {
			return wasmKey, nil
		}
	}
	if err := VerifyManifest(man, wasmBytes); err != nil {
		return wasmKey, err
	}
	if mErr == nil && man.SignatureDERHex != "" && e != nil && e.verifiedManifests != nil {
		e.verifiedManifests.Add(cacheKey, struct{}{})
	}
	return wasmKey, nil
}

func (e *Engine) acquireTier0Runtime(compileCtx context.Context, wasmKey [32]byte, maxPages uint32, wasmBytes []byte) (*tier0RuntimeEntry, error) {
	pKey := tier0PoolKey{wasmSHA: wasmKey, maxMemoryPages: maxPages}
	e.tier0Mu.Lock()
	if e.tier0Pool != nil {
		if existing, ok := e.tier0Pool.Get(pKey); ok && existing != nil && existing.acquire() {
			e.tier0Mu.Unlock()
			return existing, nil
		}
	}
	e.tier0Mu.Unlock()

	flightKey := fmt.Sprintf("%x:%d", wasmKey, maxPages)
	ch := e.tier0Flight.DoChan(flightKey, func() (any, error) {
		e.tier0Mu.Lock()
		if e.tier0Pool != nil {
			if existing, ok := e.tier0Pool.Get(pKey); ok && existing != nil {
				e.tier0Mu.Unlock()
				return existing, nil
			}
		}
		e.tier0Mu.Unlock()

		rtCfg := wazero.NewRuntimeConfig().
			WithMemoryLimitPages(maxPages).
			WithCloseOnContextDone(true)
		if e.compCache != nil {
			rtCfg = rtCfg.WithCompilationCache(e.compCache)
		}
		rt := wazero.NewRuntimeWithConfig(context.Background(), rtCfg)
		if _, err := wasi_snapshot_preview1.Instantiate(compileCtx, rt); err != nil {
			_ = rt.Close(context.Background())
			return nil, fmt.Errorf("sandbox: instantiate wasi: %w", err)
		}
		compiled, err := e.compileWithSem(compileCtx, rt, wasmBytes)
		if err != nil {
			_ = rt.Close(context.Background())
			return nil, err
		}
		if e.compiledKeys != nil {
			e.compiledKeys.Add(wasmKey, struct{}{})
		}
		entry := &tier0RuntimeEntry{rt: rt, compiled: compiled}
		e.tier0Mu.Lock()
		if e.tier0Pool != nil {
			e.tier0Pool.Add(pKey, entry)
		}
		e.tier0Mu.Unlock()
		return entry, nil
	})

	select {
	case res := <-ch:
		if res.Err != nil {
			return nil, res.Err
		}
		entry := res.Val.(*tier0RuntimeEntry)
		if entry.acquire() {
			return entry, nil
		}
		// Entry was concurrently evicted; build a one-shot non-pooled entry cleanly.
		rtCfg := wazero.NewRuntimeConfig().WithMemoryLimitPages(maxPages).WithCloseOnContextDone(true)
		if e.compCache != nil {
			rtCfg = rtCfg.WithCompilationCache(e.compCache)
		}
		rt := wazero.NewRuntimeWithConfig(context.Background(), rtCfg)
		if _, err := wasi_snapshot_preview1.Instantiate(compileCtx, rt); err != nil {
			_ = rt.Close(context.Background())
			return nil, fmt.Errorf("sandbox: instantiate wasi: %w", err)
		}
		compiled, err := compileModuleDirect(compileCtx, rt, wasmBytes)
		if err != nil {
			_ = rt.Close(context.Background())
			return nil, err
		}
		fallback := &tier0RuntimeEntry{rt: rt, compiled: compiled}
		fallback.evicted.Store(true)
		fallback.refs.Store(1)
		return fallback, nil
	case <-compileCtx.Done():
		return nil, fmt.Errorf("sandbox: compile queue timeout: %w", compileCtx.Err())
	}
}

// Execute verifies the skill manifest & WASM digest, enforces declarative RE2 input limits,
// evaluates Cedar execute_skill authorization, runs the module inside an isolated wazero Runtime,
// validates output + PII scrub, and emits a signed nektarx1.* ExecutionReceipt.
func (e *Engine) Execute(parentCtx context.Context, req ExecuteRequest) (*ExecuteResult, error) {
	start := time.Now()
	req.Manifest.Normalize()
	wasmKey, err := e.verifyManifestCached(req.Manifest, req.WasmBytes)
	if err != nil {
		return nil, err
	}
	if !req.InputPrevalidated {
		if err := ValidateSkillInput(req.Manifest, req.Input); err != nil {
			return nil, err
		}
	}
	polText, pc, principal, err := resolveSkillPolicyAndPrincipal(req)
	if err != nil {
		return nil, err
	}

	maxMemBytes := int64(req.Manifest.MaxMemoryPages) * 65536
	skillRes := policy.Resource{
		Type:  "Skill",
		ID:    req.Manifest.Name,
		Level: 0,
		Shard: req.CapsuleHash,
		Class: fmt.Sprintf("tier-%d", req.Manifest.Tier),
	}
	baseSkillCtx := policy.SkillContext{
		Tier:           int64(req.Manifest.Tier),
		CapsuleHash:    req.CapsuleHash,
		WasmSHA256:     req.Manifest.WasmSHA256,
		AuthorPub:      req.Manifest.AuthorPubHex,
		MaxMemoryBytes: maxMemBytes,
		MaxTimeoutMs:   req.Manifest.MaxTimeoutMs,
	}

	var decisions []policy.DecisionReceipt
	var decMu sync.Mutex
	recordDecision := func(action string, res policy.Resource, allow bool) {
		dr := policy.MakeReceipt(principal, action, res, pc, allow)
		decMu.Lock()
		decisions = append(decisions, dr)
		decMu.Unlock()
	}

	dec, err := policy.AuthorizeSkill(polText, principal, "execute_skill", skillRes, baseSkillCtx)
	recordDecision("execute_skill", skillRes, err == nil && dec.Allow)
	if err != nil {
		return nil, fmt.Errorf("sandbox: cedar execute_skill error: %w", err)
	}
	if !dec.Allow {
		return nil, fmt.Errorf("sandbox: cedar denied execute_skill for %q (tier=%d)", req.Manifest.Name, req.Manifest.Tier)
	}

	outBytes, err := e.runWasmModule(parentCtx, req, wasmKey, hostCallState{
		polText:        polText,
		principal:      principal,
		skillRes:       skillRes,
		baseCtx:        baseSkillCtx,
		manifest:       req.Manifest,
		host:           req.Host,
		recordDecision: recordDecision,
	})
	if err != nil {
		return nil, err
	}
	if err := ValidateSkillOutput(req.Manifest, outBytes); err != nil {
		return nil, err
	}

	elapsed := time.Since(start).Milliseconds()
	res := &ExecuteResult{
		Output:           outBytes,
		DecisionReceipts: decisions,
		ElapsedMs:        elapsed,
	}
	attachExecutionReceipt(res, req, decisions, outBytes, elapsed)
	return res, nil
}

func (e *Engine) runWasmModule(parentCtx context.Context, req ExecuteRequest, wasmKey [32]byte, st hostCallState) ([]byte, error) {
	timeout := time.Duration(req.Manifest.MaxTimeoutMs) * time.Millisecond
	compileTimeout := max(30*time.Second, timeout)
	compileCtx, compileCancel := context.WithTimeout(parentCtx, compileTimeout)
	defer compileCancel()

	var (
		rt       wazero.Runtime
		compiled wazero.CompiledModule
	)
	if req.Manifest.Tier == 0 && e.tier0Pool != nil {
		entry, err := e.acquireTier0Runtime(compileCtx, wasmKey, req.Manifest.MaxMemoryPages, req.WasmBytes)
		if err != nil {
			return nil, err
		}
		defer entry.release()
		rt = entry.rt
		compiled = entry.compiled
	} else {
		rtCfg := wazero.NewRuntimeConfig().
			WithMemoryLimitPages(req.Manifest.MaxMemoryPages).
			WithCloseOnContextDone(true)
		if e.compCache != nil {
			rtCfg = rtCfg.WithCompilationCache(e.compCache)
		}
		rt = wazero.NewRuntimeWithConfig(parentCtx, rtCfg)
		defer func() { _ = rt.Close(context.Background()) }()

		if _, err := wasi_snapshot_preview1.Instantiate(compileCtx, rt); err != nil {
			return nil, fmt.Errorf("sandbox: instantiate wasi: %w", err)
		}
		if req.Manifest.Tier == 1 {
			if err := e.instantiateHostModule(compileCtx, rt, st); err != nil {
				return nil, fmt.Errorf("sandbox: instantiate nektar_v1 host module: %w", err)
			}
		}
		var err error
		compiled, err = e.compileModuleCached(compileCtx, rt, req.WasmBytes)
		if err != nil {
			return nil, err
		}
	}

	if e.execSem != nil {
		select {
		case e.execSem <- struct{}{}:
			defer func() { <-e.execSem }()
		case <-parentCtx.Done():
			return nil, parentCtx.Err()
		}
	}

	var stdoutBuf, stderrBuf limitedBuffer
	stdoutBuf.limit = int(req.Manifest.EffectiveMaxOutputBytes())
	stdoutBuf.overflowErr = ErrOutputTooLarge
	stderrBuf.limit = 16 << 10

	// Use anonymous module name ("") on pooled Tier-0 runtimes so concurrent invocations of the
	// same Box never collide on wazero's per-runtime module namespace.
	instName := req.Manifest.Name
	if req.Manifest.Tier == 0 {
		instName = ""
	}
	modCfg := wazero.NewModuleConfig().
		WithName(instName).
		WithStdin(bytes.NewReader(req.Input)).
		WithStdout(&stdoutBuf).
		WithStderr(&stderrBuf)
	if req.Manifest.Tier == 0 {
		// Deterministic monotonic clock starting at 1ms (non-zero so Go wasip1
		// runtime.main's `nanotime() == 0` check succeeds without leaking host time).
		var monoNs int64 = 1_000_000
		modCfg = modCfg.
			WithWalltime(func() (int64, int32) { return 0, 0 }, 1).
			WithNanotime(func() int64 { return atomic.AddInt64(&monoNs, 1) }, 1).
			WithRandSource(deterministicZeroReader{})
	} else {
		modCfg = modCfg.WithSysWalltime().WithSysNanotime()
	}
	if req.Manifest.Entrypoint != "_start" {
		modCfg = modCfg.WithStartFunctions()
	}

	// Start the strict guest-execution timeout only after host compilation finishes
	// so MaxTimeoutMs meters guest CPU time rather than cold WASM compilation under load.
	execCtx, execCancel := context.WithTimeout(parentCtx, timeout)
	defer execCancel()

	mod, err := rt.InstantiateModule(execCtx, compiled, modCfg)
	if mod != nil {
		defer func() { _ = mod.Close(context.Background()) }()
	}
	if err != nil {
		if errors.Is(execCtx.Err(), context.DeadlineExceeded) {
			return nil, fmt.Errorf("sandbox: skill %q exceeded timeout (%dms)", req.Manifest.Name, req.Manifest.MaxTimeoutMs)
		}
		errTxt := strings.TrimSpace(stderrBuf.buf.String())
		if len(errTxt) > 512 {
			errTxt = errTxt[:512] + "..."
		}
		return nil, fmt.Errorf("sandbox: run wasm: %w (stderr=%s)", err, errTxt)
	}
	if req.Manifest.Entrypoint != "_start" {
		fn := mod.ExportedFunction(req.Manifest.Entrypoint)
		if fn == nil {
			return nil, fmt.Errorf("sandbox: exported entrypoint %q not found", req.Manifest.Entrypoint)
		}
		if _, err := fn.Call(execCtx); err != nil {
			if errors.Is(execCtx.Err(), context.DeadlineExceeded) {
				return nil, fmt.Errorf("sandbox: skill %q exceeded timeout (%dms)", req.Manifest.Name, req.Manifest.MaxTimeoutMs)
			}
			return nil, fmt.Errorf("sandbox: call %s: %w", req.Manifest.Entrypoint, err)
		}
	}
	if stdoutBuf.overflowed {
		if stdoutBuf.overflowErr != nil {
			return nil, stdoutBuf.overflowErr
		}
		return nil, ErrOutputTooLarge
	}
	return append([]byte(nil), stdoutBuf.buf.Bytes()...), nil
}

func attachExecutionReceipt(res *ExecuteResult, req ExecuteRequest, decisions []policy.DecisionReceipt, outBytes []byte, elapsed int64) {
	if req.ExecutorPub == "" || req.SignDigest == nil {
		return
	}
	manHash, _ := req.Manifest.ManifestSHA256Hex()
	decHashes := make([]string, 0, len(decisions))
	for _, dr := range decisions {
		decHashes = append(decHashes, hex.EncodeToString(policy.DecisionReceiptDigest(dr)))
	}
	recVer := 1
	if req.Manifest.SchemaVersion == SkillSchemaVersionV2 || req.PaymentTxID != "" {
		recVer = 2
	}
	commitHash := strings.ToLower(strings.TrimSpace(req.CommitHash))
	if commitHash == "" {
		commitHash = req.Manifest.CommitHash
	}
	sellerPub := strings.ToLower(strings.TrimSpace(req.SellerPubHex))
	if sellerPub == "" && recVer >= 2 {
		sellerPub = req.Manifest.SellerPubHex
	}
	rec := ExecutionReceipt{
		Version:             recVer,
		Network:             strings.ToLower(strings.TrimSpace(req.Network)),
		CapsuleHash:         req.CapsuleHash,
		SkillName:           req.Manifest.Name,
		WasmSHA256:          req.Manifest.WasmSHA256,
		ManifestSHA256:      manHash,
		InputSHA256:         sha256Hex(req.Input),
		OutputSHA256:        sha256Hex(outBytes),
		Tier:                req.Manifest.Tier,
		CedarDecisionHashes: decHashes,
		PaymentTxID:         strings.ToLower(strings.TrimSpace(req.PaymentTxID)),
		PaymentVout:         req.PaymentVout,
		PaymentBEEFHex:      strings.ToLower(strings.TrimSpace(req.PaymentBEEFHex)),
		PaidSats:            req.PaidSats,
		PaymentMined:        req.PaymentMined,
		BuyerPubHex:         strings.ToLower(strings.TrimSpace(req.BuyerPubHex)),
		SellerPubHex:        sellerPub,
		ElapsedMs:           elapsed,
		Timestamp:           time.Now().Unix(),
		ExecutorPubHex:      strings.ToLower(strings.TrimSpace(req.ExecutorPub)),
	}
	if recVer >= 2 {
		rec.SkillVersion = req.Manifest.Version
		rec.CommitHash = commitHash
		rec.TEEScheme = strings.TrimSpace(req.TEEScheme)
		rec.TEEMeasurementHex = strings.ToLower(strings.TrimSpace(req.TEEMeasurementHex))
		rec.TEEReportB64 = strings.TrimSpace(req.TEEReportB64)
	}
	digest, dErr := rec.SignableDigest()
	if dErr != nil {
		return
	}
	sig, sErr := req.SignDigest(digest)
	if sErr != nil {
		return
	}
	rec.SignatureDERHex = hex.EncodeToString(sig)
	res.Receipt = &rec
	if tok, tErr := rec.EncodeToken(); tErr == nil {
		res.ReceiptToken = tok
	}
}

type hostCallState struct {
	polText        string
	principal      policy.Principal
	skillRes       policy.Resource
	baseCtx        policy.SkillContext
	manifest       SkillManifest
	host           HostBridge
	recordDecision func(action string, res policy.Resource, allow bool)
}

func manifestPermitsCap(m SkillManifest, action, target string) bool {
	for _, c := range m.RequestedCaps {
		if c.Action != action {
			continue
		}
		switch action {
		case "cap_recall", "cap_remember":
			ts := strings.TrimSpace(c.TargetShard)
			if ts == "" || ts == "*" || ts == target {
				return true
			}
		case "cap_fs_read":
			tp := filepath.ToSlash(strings.TrimSpace(c.TargetPath))
			if tp == "" || tp == "*" || tp == target {
				return true
			}
			if strings.HasSuffix(tp, "/*") && strings.HasPrefix(target, strings.TrimSuffix(tp, "*")) {
				return true
			}
		case "cap_http":
			th := strings.ToLower(strings.TrimSpace(c.TargetHost))
			if th == "" || th == "*" || th == strings.ToLower(target) {
				return true
			}
		}
	}
	return false
}

func (e *Engine) instantiateHostModule(ctx context.Context, rt wazero.Runtime, st hostCallState) error {
	b := rt.NewHostModuleBuilder("nektar_v1")
	b.NewFunctionBuilder().WithFunc(func(callCtx context.Context, m api.Module, reqPtr, reqLen, respPtr, respCap uint32) int32 {
		return e.handleCapRecall(callCtx, m, st, reqPtr, reqLen, respPtr, respCap)
	}).Export("nektar_recall")

	b.NewFunctionBuilder().WithFunc(func(callCtx context.Context, m api.Module, reqPtr, reqLen, respPtr, respCap uint32) int32 {
		return e.handleCapRemember(callCtx, m, st, reqPtr, reqLen, respPtr, respCap)
	}).Export("nektar_remember")

	b.NewFunctionBuilder().WithFunc(func(callCtx context.Context, m api.Module, reqPtr, reqLen, respPtr, respCap uint32) int32 {
		return e.handleCapFSRead(callCtx, m, st, reqPtr, reqLen, respPtr, respCap)
	}).Export("nektar_fs_read")

	b.NewFunctionBuilder().WithFunc(func(callCtx context.Context, m api.Module, reqPtr, reqLen, respPtr, respCap uint32) int32 {
		return e.handleCapHTTPGet(callCtx, m, st, reqPtr, reqLen, respPtr, respCap)
	}).Export("nektar_http_get")

	_, err := b.Instantiate(ctx)
	return err
}

func (e *Engine) handleCapRecall(ctx context.Context, m api.Module, st hostCallState, reqPtr, reqLen, respPtr, respCap uint32) int32 {
	raw, ok := readGuestBytes(m, reqPtr, reqLen, 64<<10)
	if !ok {
		return -2
	}
	var req struct {
		Shard string `json:"shard"`
		Query string `json:"query"`
		Limit int    `json:"limit"`
	}
	if err := json.Unmarshal(raw, &req); err != nil {
		return -2
	}
	shard := strings.TrimSpace(req.Shard)
	if !manifestPermitsCap(st.manifest, "cap_recall", shard) {
		st.recordDecision("cap_recall", st.skillRes, false)
		return -1
	}
	sctx := st.baseCtx
	sctx.TargetShard = shard
	dec, err := policy.AuthorizeSkill(st.polText, st.principal, "cap_recall", st.skillRes, sctx)
	st.recordDecision("cap_recall", st.skillRes, err == nil && dec.Allow)
	if err != nil || !dec.Allow || st.host == nil {
		return -1
	}
	out, err := st.host.RecallJSON(ctx, st.principal, shard, req.Query, req.Limit)
	if err != nil {
		return -3
	}
	return writeGuestBytes(m, respPtr, respCap, out)
}

func (e *Engine) handleCapRemember(ctx context.Context, m api.Module, st hostCallState, reqPtr, reqLen, respPtr, respCap uint32) int32 {
	raw, ok := readGuestBytes(m, reqPtr, reqLen, 64<<10)
	if !ok {
		return -2
	}
	var req struct {
		Shard string `json:"shard"`
		Text  string `json:"text"`
	}
	if err := json.Unmarshal(raw, &req); err != nil {
		return -2
	}
	shard := strings.TrimSpace(req.Shard)
	if !manifestPermitsCap(st.manifest, "cap_remember", shard) {
		st.recordDecision("cap_remember", st.skillRes, false)
		return -1
	}
	sctx := st.baseCtx
	sctx.TargetShard = shard
	dec, err := policy.AuthorizeSkill(st.polText, st.principal, "cap_remember", st.skillRes, sctx)
	st.recordDecision("cap_remember", st.skillRes, err == nil && dec.Allow)
	if err != nil || !dec.Allow || st.host == nil {
		return -1
	}
	if scrub := policy.Scrub(req.Text); scrub.Verdict == policy.ScrubBlocked {
		return -1
	}
	out, err := st.host.RememberText(ctx, st.principal, shard, req.Text)
	if err != nil {
		return -3
	}
	return writeGuestBytes(m, respPtr, respCap, out)
}

func (e *Engine) handleCapFSRead(_ context.Context, m api.Module, st hostCallState, reqPtr, reqLen, respPtr, respCap uint32) int32 {
	raw, ok := readGuestBytes(m, reqPtr, reqLen, 4096)
	if !ok {
		return -2
	}
	rawPath := filepath.ToSlash(strings.TrimSpace(string(raw)))
	if rawPath == "" || strings.HasPrefix(rawPath, "/") || strings.Contains(rawPath, "..") || filepath.IsAbs(rawPath) {
		st.recordDecision("cap_fs_read", st.skillRes, false)
		return -1
	}
	relPath := path.Clean(rawPath)
	if relPath == "." || relPath == "" || strings.HasPrefix(relPath, "/") || strings.HasPrefix(relPath, "..") {
		st.recordDecision("cap_fs_read", st.skillRes, false)
		return -1
	}
	if !manifestPermitsCap(st.manifest, "cap_fs_read", relPath) {
		st.recordDecision("cap_fs_read", st.skillRes, false)
		return -1
	}
	sctx := st.baseCtx
	sctx.TargetPath = relPath
	dec, err := policy.AuthorizeSkill(st.polText, st.principal, "cap_fs_read", st.skillRes, sctx)
	st.recordDecision("cap_fs_read", st.skillRes, err == nil && dec.Allow)
	if err != nil || !dec.Allow || st.host == nil {
		return -1
	}
	rootDir := strings.TrimSpace(st.host.RepoRootForRead())
	if rootDir == "" {
		return -1
	}
	root, err := os.OpenRoot(rootDir)
	if err != nil {
		return -3
	}
	defer root.Close()
	f, err := root.Open(filepath.FromSlash(relPath))
	if err != nil {
		return -3
	}
	defer f.Close()
	data, err := io.ReadAll(io.LimitReader(f, int64(min(uint64(respCap), 256<<10))))
	if err != nil {
		return -3
	}
	return writeGuestBytes(m, respPtr, respCap, data)
}

func (e *Engine) handleCapHTTPGet(ctx context.Context, m api.Module, st hostCallState, reqPtr, reqLen, respPtr, respCap uint32) int32 {
	raw, ok := readGuestBytes(m, reqPtr, reqLen, 4096)
	if !ok {
		return -2
	}
	rawURL := strings.TrimSpace(string(raw))
	u, err := url.Parse(rawURL)
	if err != nil || u.Scheme != "https" || u.Hostname() == "" {
		st.recordDecision("cap_http", st.skillRes, false)
		return -1
	}
	if !manifestPermitsCap(st.manifest, "cap_http", u.Hostname()) {
		st.recordDecision("cap_http", st.skillRes, false)
		return -1
	}
	sctx := st.baseCtx
	sctx.TargetHost = strings.ToLower(u.Hostname())
	dec, err := policy.AuthorizeSkill(st.polText, st.principal, "cap_http", st.skillRes, sctx)
	st.recordDecision("cap_http", st.skillRes, err == nil && dec.Allow)
	if err != nil || !dec.Allow {
		return -1
	}
	httpReq, err := http.NewRequestWithContext(ctx, http.MethodGet, rawURL, nil)
	if err != nil {
		return -2
	}
	resp, err := e.httpCli.Do(httpReq)
	if err != nil {
		return -3
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(io.LimitReader(resp.Body, int64(min(uint64(respCap), 256<<10))))
	if err != nil {
		return -3
	}
	return writeGuestBytes(m, respPtr, respCap, data)
}

func readGuestBytes(m api.Module, ptr, size, maxCap uint32) ([]byte, bool) {
	if size > maxCap || m == nil || m.Memory() == nil {
		return nil, false
	}
	b, ok := m.Memory().Read(ptr, size)
	if !ok {
		return nil, false
	}
	cp := make([]byte, len(b))
	copy(cp, b)
	return cp, true
}

func writeGuestBytes(m api.Module, ptr, capacity uint32, data []byte) int32 {
	if m == nil || m.Memory() == nil || uint32(len(data)) > capacity {
		return -2
	}
	if !m.Memory().Write(ptr, data) {
		return -2
	}
	return int32(len(data))
}

type limitedBuffer struct {
	buf         bytes.Buffer
	limit       int
	overflowed  bool
	overflowErr error
}

func (l *limitedBuffer) Write(p []byte) (int, error) {
	if l.buf.Len()+len(p) > l.limit {
		l.overflowed = true
		if l.overflowErr != nil {
			return 0, l.overflowErr
		}
		return 0, errors.New("sandbox: output exceeded maximum byte cap")
	}
	return l.buf.Write(p)
}
