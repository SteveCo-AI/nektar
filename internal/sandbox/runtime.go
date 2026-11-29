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
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/tetratelabs/wazero"
	"github.com/tetratelabs/wazero/api"
	"github.com/tetratelabs/wazero/imports/wasi_snapshot_preview1"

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
	CapsuleHash string
	Manifest    SkillManifest
	WasmBytes   []byte
	Input       []byte
	Principal   policy.Principal
	PolicyText  string
	PolicyCommit *policy.PolicyCommitment
	Host        HostBridge
	ExecutorPub string
	SignDigest  func(digest []byte) ([]byte, error)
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

// Engine executes verified Active .nkt WASM skills inside pure-Go wazero sandboxes with
// hard memory/timeout caps and live Cedar capability enforcement.
type Engine struct {
	mu       sync.Mutex
	httpCli  *http.Client
	compCache map[string][]byte // reserved for future pre-validated hash cache
}

// NewEngine constructs a pure-Go wazero sandbox engine.
func NewEngine() *Engine {
	return &Engine{
		httpCli: core.SafeHTTPClient(core.SafeHTTPOpts{
			Timeout:      5 * time.Second,
			RequireHTTPS: true,
		}),
		compCache: make(map[string][]byte),
	}
}

// Execute verifies the skill manifest & WASM digest, evaluates Cedar execute_skill authorization,
// runs the module inside an isolated wazero Runtime (Tier 0 = zero-IO deterministic; Tier 1 = Cedar-gated
// nektar_v1 hostcalls), and emits a signed nektarx1.* ExecutionReceipt.
func (e *Engine) Execute(parentCtx context.Context, req ExecuteRequest) (*ExecuteResult, error) {
	start := time.Now()
	req.Manifest.Normalize()
	if err := VerifyManifest(req.Manifest, req.WasmBytes); err != nil {
		return nil, err
	}

	polText := req.PolicyText
	if strings.TrimSpace(polText) == "" {
		polText = policy.DefaultPolicySet
	}
	pc := req.PolicyCommit
	if pc == nil {
		var cErr error
		pc, cErr = policy.Canonicalize("runtime", polText)
		if cErr != nil {
			return nil, cErr
		}
	}
	principal := req.Principal
	if principal.ID == "" {
		principal = policy.Principal{Type: "Agent", ID: "owner", Level: 100}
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

	timeout := time.Duration(req.Manifest.MaxTimeoutMs) * time.Millisecond
	ctx, cancel := context.WithTimeout(parentCtx, timeout)
	defer cancel()

	rtCfg := wazero.NewRuntimeConfig().
		WithMemoryLimitPages(req.Manifest.MaxMemoryPages).
		WithCloseOnContextDone(true)
	rt := wazero.NewRuntimeWithConfig(ctx, rtCfg)
	defer func() { _ = rt.Close(context.Background()) }()

	if _, err := wasi_snapshot_preview1.Instantiate(ctx, rt); err != nil {
		return nil, fmt.Errorf("sandbox: instantiate wasi: %w", err)
	}

	// Tier 1 only: instantiate Cedar-gated nektar_v1 hostcall module.
	// Tier 0 modules NEVER see nektar_v1 or any external I/O.
	if req.Manifest.Tier == 1 {
		if err := e.instantiateHostModule(ctx, rt, hostCallState{
			polText:        polText,
			principal:      principal,
			skillRes:       skillRes,
			baseCtx:        baseSkillCtx,
			manifest:       req.Manifest,
			host:           req.Host,
			recordDecision: recordDecision,
		}); err != nil {
			return nil, fmt.Errorf("sandbox: instantiate nektar_v1 host module: %w", err)
		}
	}

	var stdoutBuf limitedBuffer
	stdoutBuf.limit = MaxSkillOutputBytes
	var stderrBuf limitedBuffer
	stderrBuf.limit = 16 << 10

	modCfg := wazero.NewModuleConfig().
		WithName(req.Manifest.Name).
		WithStdin(bytes.NewReader(req.Input)).
		WithStdout(&stdoutBuf).
		WithStderr(&stderrBuf)

	if req.Manifest.Tier == 0 {
		// Strictly deterministic frozen walltime & PRNG for Tier-0 Active .nkt capsules.
		modCfg = modCfg.
			WithWalltime(func() (int64, int32) { return 0, 0 }, 1).
			WithNanotime(func() int64 { return 0 }, 1).
			WithRandSource(deterministicZeroReader{})
	} else {
		modCfg = modCfg.WithSysWalltime().WithSysNanotime()
	}

	compiled, err := rt.CompileModule(ctx, req.WasmBytes)
	if err != nil {
		return nil, fmt.Errorf("sandbox: compile wasm: %w", err)
	}

	// If Entrypoint is "_start" (standard WASI), InstantiateModule invokes it automatically.
	// For custom exported entrypoints, suppress auto-start and call the exported function directly.
	if req.Manifest.Entrypoint != "_start" {
		modCfg = modCfg.WithStartFunctions()
	}
	mod, err := rt.InstantiateModule(ctx, compiled, modCfg)
	if err != nil {
		if errors.Is(ctx.Err(), context.DeadlineExceeded) {
			return nil, fmt.Errorf("sandbox: skill %q exceeded timeout (%dms)", req.Manifest.Name, req.Manifest.MaxTimeoutMs)
		}
		return nil, fmt.Errorf("sandbox: run wasm: %w (stderr=%s)", err, strings.TrimSpace(stderrBuf.buf.String()))
	}
	if req.Manifest.Entrypoint != "_start" {
		fn := mod.ExportedFunction(req.Manifest.Entrypoint)
		if fn == nil {
			return nil, fmt.Errorf("sandbox: exported entrypoint %q not found", req.Manifest.Entrypoint)
		}
		if _, err := fn.Call(ctx); err != nil {
			if errors.Is(ctx.Err(), context.DeadlineExceeded) {
				return nil, fmt.Errorf("sandbox: skill %q exceeded timeout (%dms)", req.Manifest.Name, req.Manifest.MaxTimeoutMs)
			}
			return nil, fmt.Errorf("sandbox: call %s: %w", req.Manifest.Entrypoint, err)
		}
	}

	outBytes := append([]byte(nil), stdoutBuf.buf.Bytes()...)
	elapsed := time.Since(start).Milliseconds()

	res := &ExecuteResult{
		Output:           outBytes,
		DecisionReceipts: decisions,
		ElapsedMs:        elapsed,
	}

	if req.ExecutorPub != "" && req.SignDigest != nil {
		manHash, _ := req.Manifest.ManifestSHA256Hex()
		decHashes := make([]string, 0, len(decisions))
		for _, dr := range decisions {
			decHashes = append(decHashes, hex.EncodeToString(policy.DecisionReceiptDigest(dr)))
		}
		rec := ExecutionReceipt{
			Version:             1,
			CapsuleHash:         req.CapsuleHash,
			SkillName:           req.Manifest.Name,
			WasmSHA256:          req.Manifest.WasmSHA256,
			ManifestSHA256:      manHash,
			InputSHA256:         sha256Hex(req.Input),
			OutputSHA256:        sha256Hex(outBytes),
			Tier:                req.Manifest.Tier,
			CedarDecisionHashes: decHashes,
			ElapsedMs:           elapsed,
			Timestamp:           time.Now().Unix(),
			ExecutorPubHex:      strings.ToLower(strings.TrimSpace(req.ExecutorPub)),
		}
		if digest, dErr := rec.SignableDigest(); dErr == nil {
			if sig, sErr := req.SignDigest(digest); sErr == nil {
				rec.SignatureDERHex = hex.EncodeToString(sig)
				res.Receipt = &rec
				if tok, tErr := rec.EncodeToken(); tErr == nil {
					res.ReceiptToken = tok
				}
			}
		}
	}
	return res, nil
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

func (e *Engine) instantiateHostModule(ctx context.Context, rt wazero.Runtime, st hostCallState) error {
	// Each hostcall uses a uniform pointer/length ABI:
	//   (reqPtr, reqLen, respPtr, respCap uint32) -> int32 (>=0 bytes written, <0 error code: -1 denied, -2 invalid, -3 bridge error)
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
	sctx := st.baseCtx
	sctx.TargetShard = req.Shard
	dec, err := policy.AuthorizeSkill(st.polText, st.principal, "cap_recall", st.skillRes, sctx)
	st.recordDecision("cap_recall", st.skillRes, err == nil && dec.Allow)
	if err != nil || !dec.Allow || st.host == nil {
		return -1
	}
	out, err := st.host.RecallJSON(ctx, st.principal, req.Shard, req.Query, req.Limit)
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
	sctx := st.baseCtx
	sctx.TargetShard = req.Shard
	dec, err := policy.AuthorizeSkill(st.polText, st.principal, "cap_remember", st.skillRes, sctx)
	st.recordDecision("cap_remember", st.skillRes, err == nil && dec.Allow)
	if err != nil || !dec.Allow || st.host == nil {
		return -1
	}
	// Fail-closed secret scrub before a WASM skill may commit to memory.
	if scrub := policy.Scrub(req.Text); scrub.Verdict == policy.ScrubBlocked {
		return -1
	}
	out, err := st.host.RememberText(ctx, st.principal, req.Shard, req.Text)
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
	relPath := filepath.ToSlash(strings.TrimSpace(string(raw)))
	if relPath == "" || strings.HasPrefix(relPath, "/") || strings.Contains(relPath, "..") || filepath.IsAbs(relPath) {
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
	buf   bytes.Buffer
	limit int
}

func (l *limitedBuffer) Write(p []byte) (int, error) {
	if l.buf.Len()+len(p) > l.limit {
		return 0, errors.New("sandbox: output exceeded maximum byte cap")
	}
	return l.buf.Write(p)
}
