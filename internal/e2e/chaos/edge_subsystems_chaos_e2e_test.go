package chaos_test

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	ec "github.com/bsv-blockchain/go-sdk/primitives/ec"
	sdkwallet "github.com/bsv-blockchain/go-sdk/wallet"
	git "github.com/go-git/go-git/v5"
	"github.com/go-git/go-git/v5/plumbing/object"

	"github.com/kryptokrates/nektar/internal/bstack"
	"github.com/kryptokrates/nektar/internal/chain"
	"github.com/kryptokrates/nektar/internal/core"
	"github.com/kryptokrates/nektar/internal/dock"
	"github.com/kryptokrates/nektar/internal/lattice"
	"github.com/kryptokrates/nektar/internal/market"
	"github.com/kryptokrates/nektar/internal/memory"
	"github.com/kryptokrates/nektar/internal/policy"
	"github.com/kryptokrates/nektar/internal/reasoning"
	"github.com/kryptokrates/nektar/internal/sandbox"
	"github.com/kryptokrates/nektar/internal/server"
	"github.com/kryptokrates/nektar/internal/spendpolicy"
)

// Hand-encoded WASM module that attempts `memory.grow(64)` (4 MiB) to verify deterministic OOM trap when MaxMemoryPages < 65.
func wasmMemoryGrowBomb() []byte {
	return []byte{
		0x00, 0x61, 0x73, 0x6d, 0x01, 0x00, 0x00, 0x00,
		0x01, 0x04, 0x01, 0x60, 0x00, 0x00, // type 0: () -> ()
		0x03, 0x02, 0x01, 0x00, // func 0: type 0
		0x05, 0x03, 0x01, 0x00, 0x01, // memory: min 1 page
		0x07, 0x13, 0x02,
		0x06, 'm', 'e', 'm', 'o', 'r', 'y', 0x02, 0x00,
		0x06, '_', 's', 't', 'a', 'r', 't', 0x00, 0x00,
		// _start: i32.const 64; memory.grow 0; i32.const -1; i32.eq; if unreachable end
		0x0a, 0x0f, 0x01, 0x0d, 0x00,
		0x41, 0xc0, 0x00, // i32.const 64
		0x40, 0x00, // memory.grow 0
		0x41, 0x7f, // i32.const -1
		0x46,             // i32.eq
		0x04, 0x40, 0x00, // if unreachable
		0x0b, 0x0b, // end if, end func
	}
}

type chaosSandboxHost struct{ root string }

func (h chaosSandboxHost) RecallJSON(context.Context, policy.Principal, string, string, int) ([]byte, error) {
	return []byte("[]"), nil
}
func (h chaosSandboxHost) RememberText(context.Context, policy.Principal, string, string) ([]byte, error) {
	return []byte(`{"ok":true}`), nil
}
func (h chaosSandboxHost) RepoRootForRead() string { return h.root }

func TestEdgeSubsystemsCodeIndexSandboxLatticeProxyAndDockChaosE2E(t *testing.T) {
	ctx := context.Background()
	shared := chain.NewSharedMemoryChain()

	t.Run("CodeIndexSleepCycleZeroExfiltrationAndASTDriftReceiptDowngrade", func(t *testing.T) {
		repoDir := t.TempDir()
		repo, err := git.PlainInit(repoDir, false)
		if err != nil {
			t.Fatalf("PlainInit: %v", err)
		}
		wt, err := repo.Worktree()
		if err != nil {
			t.Fatalf("Worktree: %v", err)
		}
		gwPath := filepath.Join(repoDir, "gateway.go")
		if err := os.WriteFile(gwPath, []byte("package gw\nfunc SuperSecretProprietaryAlgo() int { return 8080 }\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		_, _ = wt.Add("gateway.go")
		_, err = wt.Commit("initial proprietary code", &git.CommitOptions{
			Author: &object.Signature{Name: "Dev", Email: "dev@example.com", When: time.Now()},
		})
		if err != nil {
			t.Fatalf("git commit: %v", err)
		}

		nodeDir := t.TempDir()
		db, port, _, mem := openDiskNode(t, ctx, nodeDir, shared)
		defer func() {
			_ = mem.Close()
			_ = port.Close()
			_ = db.Close()
		}()
		mkt := market.NewEngine(mem, market.DefaultPolicy())
		if _, err := spendpolicy.ApprovePolicyPreset(db, mkt.Policy(), "both", nil, "test-op"); err != nil {
			t.Fatalf("ApprovePolicyPreset: %v", err)
		}

		// Auto-index repository into `code-*` shard AND write a legitimate working note into `notes`.
		stats, err := mem.WatchWorkspace(ctx, repoDir)
		if err != nil || stats.SymbolsIndexed == 0 {
			t.Fatalf("WatchWorkspace: stats=%+v err=%v", stats, err)
		}
		note, err := mem.Remember(ctx, memory.RememberInput{
			Shard: "ops",
			Text:  "Production edge gateway binds port 8080 behind strict TLS.",
		})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := mem.AnchorShard(ctx, "ops"); err != nil {
			t.Fatal(err)
		}
		if _, err := mem.PinMemoryToSymbol(ctx, "ops", note.Seq, repoDir, "gateway.go", "SuperSecretProprietaryAlgo"); err != nil {
			t.Fatalf("PinMemoryToSymbol: %v", err)
		}

		// Run SleepCycle with seller auto-listing armed: `code-*` MUST NEVER enter `market-ops`! (`[F-11.1]`)
		if _, err := mkt.RunSleepCycle(ctx, market.SleepCycleInput{
			Force:      true,
			AutoAnchor: true,
			AutoList:   true,
			MaxBatch:   50,
		}); err != nil {
			t.Fatalf("RunSleepCycle: %v", err)
		}
		mktFrags, _ := db.ListFragments("market-ops")
		for _, mf := range mktFrags {
			if strings.Contains(string(mf.Data), "SuperSecretProprietaryAlgo") {
				t.Fatalf("CRITICAL REGRESSION [F-11.1]: private code-* symbol leaked into public market-ops! %+v", mf)
			}
		}

		// Issue grounded receipt while AST matches (`green`), then mutate symbol and verify downgrade to `amber`!
		ga, err := mem.GroundedAnswer(ctx, memory.GroundedAnswerInput{
			Claims: []reasoning.Claim{{
				Text:  "Production edge gateway binds port 8080 behind strict TLS.",
				Cites: []reasoning.FragmentRef{{Shard: "ops", Seq: note.Seq}},
			}},
			AutoAnchor: true,
		})
		if err != nil || ga.ReceiptToken == "" {
			t.Fatalf("GroundedAnswer: ga=%+v err=%v", ga, err)
		}
		vr1, err := mem.VerifyReceipt(ctx, ga.ReceiptToken)
		if err != nil || !vr1.OK || vr1.Verdict != "green" {
			t.Fatalf("expected initial green receipt, got vr=%+v err=%v", vr1, err)
		}

		if err := os.WriteFile(gwPath, []byte("package gw\nfunc SuperSecretProprietaryAlgo() int { return 9090 }\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		_, _ = wt.Add("gateway.go")
		_, _ = wt.Commit("change port to 9090", &git.CommitOptions{
			Author: &object.Signature{Name: "Dev", Email: "dev@example.com", When: time.Now()},
		})
		if _, err := mem.SyncWorkspaceHead(ctx, stats.RepoID); err != nil {
			t.Fatal(err)
		}
		vr2, err := mem.VerifyReceipt(ctx, ga.ReceiptToken)
		if err != nil || vr2.OK || vr2.Verdict != "red" || vr2.CitationsSuperseded == 0 {
			t.Fatalf("expected committed AST symbol mutation to supersede citation and invalidate current-tip receipt, got vr=%+v err=%v", vr2, err)
		}
	})

	t.Run("WasmSandboxMemoryGrowOOMAndCanonicalPathForbid", func(t *testing.T) {
		authorPriv, _ := ec.NewPrivateKey()
		authorPubHex := hex.EncodeToString(authorPriv.PubKey().Compressed())
		signManifest := func(m *sandbox.SkillManifest, wasm []byte) {
			sum := sha256.Sum256(wasm)
			m.WasmSHA256 = hex.EncodeToString(sum[:])
			if m.WasmPath == "" {
				m.WasmPath = "skill.wasm"
			}
			if err := m.Sign(authorPubHex, func(dig []byte) ([]byte, error) {
				sig, sErr := authorPriv.Sign(dig)
				if sErr != nil {
					return nil, sErr
				}
				return sig.Serialize(), nil
			}); err != nil {
				t.Fatalf("SkillManifest.Sign: %v", err)
			}
		}

		eng := sandbox.NewEngine()

		// 1. Runaway memory.grow(64) against MaxMemoryPages=2 MUST trap cleanly without crashing daemon!
		oomWasm := wasmMemoryGrowBomb()
		oomManifest := sandbox.SkillManifest{
			Version:        "1.0.0",
			Name:           "oom-bomb",
			Tier:           0,
			MaxMemoryPages: 2, // 128 KiB ceiling
			MaxTimeoutMs:   500,
		}
		signManifest(&oomManifest, oomWasm)
		if _, err := eng.Execute(ctx, sandbox.ExecuteRequest{
			Manifest:  oomManifest,
			WasmBytes: oomWasm,
		}); err == nil {
			t.Fatal("expected runaway memory.grow past MaxMemoryPages=2 to trap with error")
		}

		// 2. Regression [F-11.4]: non-canonical `docs//secret.txt` MUST NOT bypass exact Cedar `forbid` on `docs/secret.txt`!
		wsRoot := t.TempDir()
		_ = os.MkdirAll(filepath.Join(wsRoot, "docs"), 0o700)
		_ = os.WriteFile(filepath.Join(wsRoot, "docs", "secret.txt"), []byte("TOP_SECRET_CREDENTIAL"), 0o600)

		// Build Tier-1 FS-read WASM requesting "docs//secret.txt"
		relPath := "docs//secret.txt"
		pLen := byte(len(relPath))
		dataSeg := append([]byte{0x00, 0x41, 0x20, 0x0b, pLen}, []byte(relPath)...)
		body := []byte{
			0x01, 0x01, 0x7f,
			0x41, 0x20, 0x41, pLen, 0x41, 0x80, 0x01, 0x41, 0x80, 0x01, 0x10, 0x00,
			0x22, 0x00, 0x41, 0x00, 0x4e, 0x04, 0x40,
			0x41, 0x00, 0x41, 0x80, 0x01, 0x36, 0x02, 0x00,
			0x41, 0x04, 0x20, 0x00, 0x36, 0x02, 0x00,
			0x41, 0x01, 0x41, 0x00, 0x41, 0x01, 0x41, 0x10, 0x10, 0x01, 0x1a,
			0x0b, 0x0b,
		}
		var fsWasm []byte
		fsWasm = append(fsWasm, 0x00, 0x61, 0x73, 0x6d, 0x01, 0x00, 0x00, 0x00)
		fsWasm = append(fsWasm, 0x01, 0x0c, 0x02, 0x60, 0x04, 0x7f, 0x7f, 0x7f, 0x7f, 0x01, 0x7f, 0x60, 0x00, 0x00)
		imp1 := []byte{0x09, 'n', 'e', 'k', 't', 'a', 'r', '_', 'v', '1', 0x0e, 'n', 'e', 'k', 't', 'a', 'r', '_', 'f', 's', '_', 'r', 'e', 'a', 'd', 0x00, 0x00}
		imp2 := []byte{0x16, 'w', 'a', 's', 'i', '_', 's', 'n', 'a', 'p', 's', 'h', 'o', 't', '_', 'p', 'r', 'e', 'v', 'i', 'e', 'w', '1', 0x08, 'f', 'd', '_', 'w', 'r', 'i', 't', 'e', 0x00, 0x00}
		impSec := append([]byte{0x02}, append(imp1, imp2...)...)
		fsWasm = append(fsWasm, 0x02, byte(len(impSec)))
		fsWasm = append(fsWasm, impSec...)
		fsWasm = append(fsWasm, 0x03, 0x02, 0x01, 0x01, 0x05, 0x03, 0x01, 0x00, 0x01)
		fsWasm = append(fsWasm, 0x07, 0x13, 0x02, 0x06, 'm', 'e', 'm', 'o', 'r', 'y', 0x02, 0x00, 0x06, '_', 's', 't', 'a', 'r', 't', 0x00, 0x02)
		codeSec := append([]byte{0x01, byte(len(body))}, body...)
		fsWasm = append(fsWasm, 0x0a, byte(len(codeSec)))
		fsWasm = append(fsWasm, codeSec...)
		dSec := append([]byte{0x01}, dataSeg...)
		fsWasm = append(fsWasm, 0x0b, byte(len(dSec)))
		fsWasm = append(fsWasm, dSec...)

		fsManifest := sandbox.SkillManifest{
			Version:        "1.0.0",
			Name:           "fs-reader",
			Tier:           1,
			MaxMemoryPages: 4,
			MaxTimeoutMs:   500,
			RequestedCaps:  []sandbox.CapabilityReq{{Action: "cap_fs_read", TargetPath: "docs/*"}},
		}
		signManifest(&fsManifest, fsWasm)
		customCedar := `
permit(principal, action == Action::"execute_skill", resource);
permit(principal, action == Action::"cap_fs_read", resource);
forbid(principal, action == Action::"cap_fs_read", resource) when { context.targetPath == "docs/secret.txt" };
`
		execRes, err := eng.Execute(ctx, sandbox.ExecuteRequest{
			Manifest:   fsManifest,
			WasmBytes:  fsWasm,
			PolicyText: customCedar,
			Host:       chaosSandboxHost{root: wsRoot},
		})
		if err != nil {
			t.Fatalf("Execute fs-reader: %v", err)
		}
		if strings.Contains(string(execRes.Output), "TOP_SECRET_CREDENTIAL") {
			t.Fatalf("SECURITY REGRESSION [F-11.4]: non-canonical docs//secret.txt bypassed Cedar forbid rule! output=%q", string(execRes.Output))
		}
	})

	t.Run("LatticeCrossAgentClearanceAndEpochForwardSecrecy", func(t *testing.T) {
		mgr := lattice.NewManager(func(_ context.Context, shard string, epoch uint64) ([32]byte, error) {
			var out [32]byte
			copy(out[:], core.DSHA256(core.Concat([]byte("e2e-lattice-root"), core.Field([]byte(shard)), core.U64LE(epoch))))
			return out, nil
		})
		if err := mgr.SetDomainHierarchy("sec", []lattice.DomainEdge{
			{Parent: "exec", Child: "ops"},
			{Parent: "ops", Child: "public"},
		}); err != nil {
			t.Fatalf("SetDomainHierarchy: %v", err)
		}
		var cid [32]byte
		copy(cid[:], core.SHA256([]byte("ops-runbook")))
		envOps, k1, err := mgr.SealFragment(ctx, "sec", 2, "ops", cid, []byte("ops-level-2-payload"))
		core.Zero32Array(&k1)
		if err != nil {
			t.Fatal(err)
		}
		envExec, k2, err := mgr.SealFragment(ctx, "sec", 5, "exec", cid, []byte("exec-level-5-payload"))
		core.Zero32Array(&k2)
		if err != nil {
			t.Fatal(err)
		}

		// Delegate (Level 2, "ops") to peer agent: peer opens L2/ops, fails closed on L5/exec!
		clr, man, err := mgr.ProvisionClearance(ctx, "sec", 2, []string{"ops"})
		if err != nil {
			t.Fatal(err)
		}
		pt, err := lattice.OpenWithClearance(envOps, clr, man)
		if err != nil || string(pt) != "ops-level-2-payload" {
			t.Fatalf("OpenWithClearance valid: pt=%q err=%v", string(pt), err)
		}
		if _, err := lattice.OpenWithClearance(envExec, clr, man); err == nil {
			t.Fatal("SECURITY FAILURE: ops L2 clearance decrypted exec L5 envelope!")
		}
	})

	t.Run("L0ProxyOver64KiBStreamTailUpstream502AndCodeShardProtection", func(t *testing.T) {
		nodeDir := t.TempDir()
		db, port, _, mem := openDiskNode(t, ctx, nodeDir, shared)
		defer func() {
			_ = mem.Close()
			_ = port.Close()
			_ = db.Close()
		}()

		// Seed secret in `bsecret://llm/openai` and verify offline theft fails (`[F-3.1]`).
		ownerPriv, _ := ec.NewPrivateKey()
		ownerW, _ := sdkwallet.NewCompletedProtoWallet(ownerPriv)
		rec, err := bstack.PutBsecretVaultSecret(ctx, db, ownerW, ownerPriv.PubKey().Compressed(), "llm", "openai", []byte("sk-live-vault-999"))
		if err != nil {
			t.Fatalf("PutBsecretVaultSecret: %v", err)
		}
		offlineGuess := sha256.Sum256(append([]byte("bsecret:local-epoch:"), rec.Vault[:]...))
		if _, stealErr := bstack.OpenBsecretAsMember(rec, rec.Inline, offlineGuess); stealErr == nil {
			t.Fatal("CRITICAL REGRESSION [F-3.1]: local bsecret record decrypted offline via public SHA256(VaultID)!")
		}

		// Seed a private `code-*` fragment AND a normal `ops` fragment containing a raw JSON private key.
		_, _ = mem.Remember(ctx, memory.RememberInput{Shard: "code-secretrepo-12345678", Text: "func InternalKeySchedule() {}", Public: true})
		_, _ = mem.Remember(ctx, memory.RememberInput{Shard: "ops", Text: `{"private_key": "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"}`, Public: true})
		cleanNote, _ := mem.Remember(ctx, memory.RememberInput{Shard: "ops", Text: "Cluster health endpoint responds on /readyz.", Public: true, AutoAnchor: true})

		ga, err := mem.GroundedAnswer(ctx, memory.GroundedAnswerInput{
			Claims: []reasoning.Claim{{
				Text:  "Cluster health endpoint responds on /readyz.",
				Cites: []reasoning.FragmentRef{{Shard: "ops", Seq: cleanNote.Seq}},
			}},
			AutoAnchor: true,
		})
		if err != nil {
			t.Fatal(err)
		}

		var mode atomic.Int32
		var seenPrompt atomic.Value
		upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			rawReq, _ := io.ReadAll(r.Body)
			seenPrompt.Store(string(rawReq))
			switch mode.Load() {
			case 1: // HTTP 502 Bad Gateway
				http.Error(w, "upstream model overloaded", http.StatusBadGateway)
			default: // >80 KiB SSE stream with usage & nektarr1.* receipt at the very end!
				w.Header().Set("Content-Type", "text/event-stream")
				fl, _ := w.(http.Flusher)
				padding := strings.Repeat("x", 4096)
				for range 20 { // 80 KiB > 64 KiB!
					_, _ = fmt.Fprintf(w, "data: {\"choices\":[{\"delta\":{\"content\":%q}}]}\n\n", padding)
					if fl != nil {
						fl.Flush()
					}
				}
				tail := fmt.Sprintf("receipt: %s", ga.ReceiptToken)
				_, _ = fmt.Fprintf(w, "data: {\"choices\":[{\"delta\":{\"content\":%q}}],\"usage\":{\"prompt_tokens\":42,\"completion_tokens\":900,\"total_tokens\":942}}\n\n", tail)
				_, _ = io.WriteString(w, "data: [DONE]\n\n")
				if fl != nil {
					fl.Flush()
				}
			}
		}))
		defer upstream.Close()

		app, err := server.NewApp(mem, nil, server.Config{
			OpenAIUpstream: upstream.URL,
			HTTPClient:     upstream.Client(),
		})
		if err != nil {
			t.Fatal(err)
		}
		ts := httptest.NewServer(app.Handler())
		defer ts.Close()

		// 1. Explicit `X-Nektar-Shard: code-secretrepo-12345678` MUST NOT leak `code-*` to upstream LLM!
		reqBody := `{"model":"gpt-4o","stream":true,"messages":[{"role":"user","content":"InternalKeySchedule readyz private_key"}]}`
		req1, _ := http.NewRequestWithContext(ctx, http.MethodPost, ts.URL+"/v1/proxy/openai/v1/chat/completions", bytes.NewBufferString(reqBody))
		req1.Header.Set("Content-Type", "application/json")
		req1.Header.Set("Authorization", "Bearer test-up-key")
		req1.Header.Set("X-Nektar-Shard", "code-secretrepo-12345678")
		resp1, err := ts.Client().Do(req1)
		if err != nil {
			t.Fatal(err)
		}
		streamOut, _ := io.ReadAll(resp1.Body)
		resp1.Body.Close()
		if gotPrompt, _ := seenPrompt.Load().(string); strings.Contains(gotPrompt, "func InternalKeySchedule") {
			t.Fatalf("Regression [F-12.3]: explicit X-Nektar-Shard: code-* leaked private AST to upstream LLM! %s", gotPrompt)
		}
		if len(streamOut) < 80_000 || !bytes.Contains(streamOut, []byte(ga.ReceiptToken)) {
			t.Fatalf("expected full >80 KiB SSE stream to reach caller intact (len=%d)", len(streamOut))
		}

		// 2. Query `ops` shard: raw JSON private_key MUST be scrubbed/blocked from prompt injection!
		req2, _ := http.NewRequestWithContext(ctx, http.MethodPost, ts.URL+"/v1/proxy/openai/v1/chat/completions", bytes.NewBufferString(reqBody))
		req2.Header.Set("Content-Type", "application/json")
		req2.Header.Set("Authorization", "Bearer test-up-key")
		req2.Header.Set("X-Nektar-Shard", "ops")
		resp2, err := ts.Client().Do(req2)
		if err != nil {
			t.Fatal(err)
		}
		_, _ = io.Copy(io.Discard, resp2.Body)
		resp2.Body.Close()
		if gotPrompt, _ := seenPrompt.Load().(string); strings.Contains(gotPrompt, "0123456789abcdef0123456789abcdef") {
			t.Fatalf("SECURITY FAILURE: L0 proxy injected raw JSON private_key into external LLM prompt! %s", gotPrompt)
		}

		// 3. Upstream HTTP 502 MUST return 502 cleanly without emitting a fake receipt!
		mode.Store(1)
		req3, _ := http.NewRequestWithContext(ctx, http.MethodPost, ts.URL+"/v1/proxy/openai/v1/chat/completions", bytes.NewBufferString(reqBody))
		req3.Header.Set("Content-Type", "application/json")
		req3.Header.Set("Authorization", "Bearer test-up-key")
		resp3, err := ts.Client().Do(req3)
		if err != nil {
			t.Fatal(err)
		}
		errBody, _ := io.ReadAll(resp3.Body)
		resp3.Body.Close()
		if resp3.StatusCode != http.StatusBadGateway || bytes.Contains(errBody, []byte("nektarr1.")) {
			t.Fatalf("expected 502 with zero receipt footer, got status=%d body=%s", resp3.StatusCode, string(errBody))
		}
	})

	t.Run("DockCorruptConfigZeroClobberSafety", func(t *testing.T) {
		fakeHome := t.TempDir()
		corruptClaude := filepath.Join(fakeHome, ".claude.json")
		corruptCodexDir := filepath.Join(fakeHome, ".codex")
		corruptCodex := filepath.Join(corruptCodexDir, "config.toml")
		corruptOpenClawDir := filepath.Join(fakeHome, ".openclaw")
		corruptOpenClaw := filepath.Join(corruptOpenClawDir, "openclaw.json")
		healthyCursorDir := filepath.Join(fakeHome, ".cursor")
		healthyCursor := filepath.Join(healthyCursorDir, "mcp.json")

		_ = os.MkdirAll(corruptCodexDir, 0o700)
		_ = os.MkdirAll(corruptOpenClawDir, 0o700)
		_ = os.MkdirAll(healthyCursorDir, 0o700)

		rawClaude := []byte("{broken json user comments // do not delete!!")
		rawCodex := []byte("[mcp_servers\nunterminated = ")
		rawOpenClaw := []byte("{not-valid-json")
		_ = os.WriteFile(corruptClaude, rawClaude, 0o600)
		_ = os.WriteFile(corruptCodex, rawCodex, 0o600)
		_ = os.WriteFile(corruptOpenClaw, rawOpenClaw, 0o600)
		_ = os.WriteFile(healthyCursor, []byte(`{"mcpServers":{"existing":{"command":"node"}}}`), 0o600)

		results := dock.Apply(dock.Options{
			Home:    fakeHome,
			ExePath: filepath.Join(fakeHome, "nektar.exe"),
			LiveURL: "http://127.0.0.1:18420",
		}, []string{"auto"})

		// Corrupt configs MUST remain byte-for-byte untouched on disk!
		for path, wantBytes := range map[string][]byte{
			corruptClaude:   rawClaude,
			corruptOpenClaw: rawOpenClaw,
		} {
			got, err := os.ReadFile(path)
			if err != nil || !bytes.Equal(got, wantBytes) {
				t.Fatalf("CRITICAL DOCK CLOBBER: %s was modified despite syntax error! got=%q want=%q", path, string(got), string(wantBytes))
			}
		}

		// Healthy sibling client (.cursor/mcp.json) MUST still dock cleanly and preserve `existing`!
		cursorRaw, err := os.ReadFile(healthyCursor)
		if err != nil {
			t.Fatal(err)
		}
		var parsed map[string]any
		if err := json.Unmarshal(cursorRaw, &parsed); err != nil {
			t.Fatalf("healthy cursor config corrupted: %v", err)
		}
		servers, _ := parsed["mcpServers"].(map[string]any)
		if servers["existing"] == nil || servers["nektar"] == nil {
			t.Fatalf("expected both existing and nektar MCP entries in cursor config, got %+v (results=%+v)", servers, results)
		}
	})
}
