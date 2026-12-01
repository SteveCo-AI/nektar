package ingest

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/kryptokrates/nektar/internal/bstack"
	"github.com/kryptokrates/nektar/internal/chain"
	"github.com/kryptokrates/nektar/internal/core"
	"github.com/kryptokrates/nektar/internal/eventbus"
	"github.com/kryptokrates/nektar/internal/memory"
	"github.com/kryptokrates/nektar/internal/memrepo"
	"github.com/kryptokrates/nektar/internal/policy"
	"github.com/kryptokrates/nektar/internal/reasoning"
	"github.com/kryptokrates/nektar/internal/store"
)

func newTestIngestMemory(t *testing.T) (*memory.Service, func()) {
	t.Helper()
	ctx := context.Background()
	dir := t.TempDir()
	db, err := store.Open(filepath.Join(dir, "nektar.sqlite"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	port, err := chain.Open(ctx, chain.Config{
		Network: "memory",
		DataDir: dir,
	})
	if err != nil {
		_ = db.Close()
		t.Fatalf("chain.Open: %v", err)
	}
	bus := eventbus.New()
	mem, err := memory.New(db, port, bstack.NewGroupRegistry(), bstack.NewMemoryObjectStore(), memory.Config{
		ModelID:  reasoning.ModelIdentity{Provider: "nektar", Release: "test"},
		EventBus: bus,
	})
	if err != nil {
		t.Fatalf("memory.New: %v", err)
	}
	cleanup := func() {
		_ = mem.Close()
		_ = port.Close()
		_ = db.Close()
	}
	return mem, cleanup
}

func readTreeBlobBytes(t *testing.T, ctx context.Context, mem *memory.Service, repo, targetPath string) []byte {
	t.Helper()
	op := policy.Principal{Type: "Agent", ID: "owner", Level: 100}
	_, tr, blobs, err := mem.RepoTreeAuthorized(ctx, repo, "main", "", op, false)
	if err != nil {
		t.Fatalf("RepoTreeAuthorized(%s): %v", repo, err)
	}
	for _, e := range tr.Entries {
		if e.Path != targetPath {
			continue
		}
		b, ok := blobs[e.BlobHash]
		if !ok {
			t.Fatalf("missing blob %s for %s", e.BlobHash, targetPath)
		}
		if !b.Encrypted {
			return memrepo.ResolveBlobBytes(b, mem.Objects())
		}
		pt, ok := mem.OpenBlobAuthorized(ctx, b, op, false)
		if !ok {
			t.Fatalf("OpenBlobAuthorized failed for %s", targetPath)
		}
		return pt
	}
	t.Fatalf("path %s not found in tree", targetPath)
	return nil
}

func buildLongMarkdownDoc(versionTag string) string {
	var b strings.Builder
	b.WriteString("---\ntitle: Auth Architecture\ntags: [security, tokens]\n---\n\n")
	b.WriteString("# Overview\n\n")
	b.WriteString("We route session validation through [[TokenStore|Token Store]] version " + versionTag + ". ")
	for i := range 90 {
		fmt.Fprintf(&b, "Overview sentence %d explains deterministic session verification and replay protection. ", i)
	}
	b.WriteString("\n\n## Token Rotation\n\n")
	for i := range 90 {
		fmt.Fprintf(&b, "Rotation rule %d enforces short-lived BRC-42 epoch keys with zero downtime handoff. ", i)
	}
	return b.String()
}

func TestIngest_MixedVault_1To1GitTree_SectionChunks_DockedAIPass2_AndIncrementalSupersedes(t *testing.T) {
	ctx := context.Background()
	mem, cleanup := newTestIngestMemory(t)
	defer cleanup()

	vault := t.TempDir()
	mustWrite := func(rel string, data []byte) {
		full := filepath.Join(vault, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(full), 0o750); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(full, data, 0o600); err != nil {
			t.Fatal(err)
		}
	}

	fullAuthMD := buildLongMarkdownDoc("v1")
	rawPDF := append([]byte("%PDF-1.7\n"), bytes.Repeat([]byte{0x00, 0x42, 0x99, 0xff}, 128)...)
	pdfSum := sha256.Sum256(rawPDF)
	pdfSHA := hex.EncodeToString(pdfSum[:])

	mustWrite(".nektarignore", []byte("drafts/\n"))
	mustWrite("drafts/secret_draft.md", []byte("should be ignored by .nektarignore"))
	mustWrite("node_modules/pkg/index.js", []byte("console.log('ignored')"))
	mustWrite("guides/auth.md", []byte(fullAuthMD))
	mustWrite("src/handler.go", []byte("package auth\n\n// VerifyToken checks BRC-42 session signatures.\nfunc VerifyToken(sig []byte) bool { return len(sig) > 0 }\n"))
	mustWrite("papers/whitepaper.pdf", rawPDF)

	svc := NewService(mem)

	// Pass 1: Ingest mixed folder (UTF-8 + code + PDF binary) with 1-batch AutoAnchor.
	res1, err := svc.Run(ctx, Request{
		Source:      vault,
		Repo:        "research-vault",
		TargetWords: 180,
		AutoAnchor:  true,
	})
	if err != nil {
		t.Fatalf("Pass 1 Run: %v", err)
	}
	if res1.CommittedFiles != 3 || res1.CreatedFragments < 4 {
		t.Fatalf("expected 3 committed files and >=4 fragments (multi-section auth.md), got files=%d frags=%d",
			res1.CommittedFiles, res1.CreatedFragments)
	}
	if res1.AnchorTxID == "" {
		t.Fatal("expected single batched NektarAnchor txid")
	}
	anchors, _ := mem.DB().ListAnchors("research-vault")
	if len(anchors) != 1 {
		t.Fatalf("expected exactly 1 batch NektarAnchor tx for whole vault, got %d", len(anchors))
	}
	if len(res1.PendingRichFiles) != 1 || res1.PendingRichFiles[0].Path != "papers/whitepaper.pdf" || res1.PendingRichFiles[0].SourceSHA256 != pdfSHA || !res1.PendingRichFiles[0].TreeCommitted {
		t.Fatalf("unexpected PendingRichFiles: %+v", res1.PendingRichFiles)
	}

	// Verify Git TreeObject has ONLY the 3 clean 1:1 file paths (zero facts/000X.md clutter!) and RepoRead returns full auth.md!
	_, treeObj, _, err := mem.RepoTreeAuthorized(ctx, "research-vault", "main", "", policy.Principal{Type: "Agent", ID: "owner", Level: 100}, false)
	if err != nil {
		t.Fatalf("RepoTreeAuthorized: %v", err)
	}
	if len(treeObj.Entries) != 3 {
		t.Fatalf("expected 3 clean 1:1 Git TreeEntries, got %d: %+v", len(treeObj.Entries), treeObj.Entries)
	}
	readBytes := readTreeBlobBytes(t, ctx, mem, "research-vault", "guides/auth.md")
	if string(readBytes) != fullAuthMD {
		t.Fatalf("expected tree read(guides/auth.md) to return full 1:1 file (%dB), got %dB", len(fullAuthMD), len(readBytes))
	}

	// Pass 2: Docked AI submits extracted Markdown for papers/whitepaper.pdf.
	res2, err := svc.Run(ctx, Request{
		Repo: "research-vault",
		ExtractedDocs: []ExtractedDoc{
			{
				Path:             "papers/whitepaper.pdf",
				SourceSHA256:     pdfSHA,
				ExtractorModelID: "claude-opus-4-6",
				Title:            "Merkle Automaton Whitepaper",
				Markdown:         "## Theorem 4\n\nEvery state transition is bound into an append-only Merkle Automaton transition chain.",
			},
		},
	})
	if err != nil {
		t.Fatalf("Pass 2 ExtractedDocs Run: %v", err)
	}
	if res2.CommittedFiles != 1 || len(res2.PendingRichFiles) != 0 {
		t.Fatalf("expected 1 extracted doc committed and 0 pending, got %+v", res2)
	}
	// Verbatim raw PDF bytes MUST still be preserved at papers/whitepaper.pdf in the private Git TreeObject!
	rawPDFRead := readTreeBlobBytes(t, ctx, mem, "research-vault", "papers/whitepaper.pdf")
	if !bytes.Equal(rawPDFRead, rawPDF) {
		t.Fatalf("expected verbatim encrypted PDF preserved in Git tree (%dB), got %dB", len(rawPDF), len(rawPDFRead))
	}
	// Searchable AI-extracted Markdown MUST be recallable and declare claude-opus-4-6 provenance!
	if _, err := mem.AnchorShard(ctx, "research-vault"); err != nil {
		t.Fatalf("AnchorShard(research-vault): %v", err)
	}
	recalled, err := mem.Recall(ctx, memory.RecallInput{
		Shard: "research-vault",
		Query: "Theorem 4 Merkle Automaton",
		Limit: 5,
	})
	if err != nil || len(recalled) == 0 {
		t.Fatalf("expected recall hit for AI-extracted whitepaper, got %+v err=%v", recalled, err)
	}
	fragRow, err := mem.DB().GetFragment("research-vault", recalled[0].Seq)
	if err != nil {
		t.Fatalf("GetFragment: %v", err)
	}
	prov, err := core.ParseProvenance(fragRow.Provenance)
	if err != nil || prov.ModelID != "claude-opus-4-6" {
		t.Fatalf("expected declared provenance ModelID=claude-opus-4-6, got %q err=%v", prov.ModelID, err)
	}

	// Pass 3: Unchanged re-ingest skips all 3 files in O(1)!
	res3, err := svc.Run(ctx, Request{Source: vault, Repo: "research-vault", TargetWords: 180})
	if err != nil {
		t.Fatalf("Pass 3 unchanged Run: %v", err)
	}
	if res3.SkippedUnchanged != 3 || res3.CommittedFiles != 0 || res3.CreatedFragments != 0 {
		t.Fatalf("expected all 3 unchanged files skipped in O(1), got %+v", res3)
	}

	// Pass 4: Edit guides/auth.md -> appends Supersedes links for ALL prior chunks of guides/auth.md without overwriting history!
	mustWrite("guides/auth.md", []byte(buildLongMarkdownDoc("v2-eddsa")))
	res4, err := svc.Run(ctx, Request{Source: vault, Repo: "research-vault", TargetWords: 180})
	if err != nil {
		t.Fatalf("Pass 4 revised Run: %v", err)
	}
	if res4.CommittedFiles != 1 || res4.SkippedUnchanged != 2 || res4.SupersededFragments < 2 {
		t.Fatalf("expected 1 revised file, 2 skipped, >=2 superseded chunks, got %+v", res4)
	}
	if _, err := mem.AnchorShard(ctx, "research-vault"); err != nil {
		t.Fatalf("AnchorShard(research-vault) Pass 4: %v", err)
	}
	revHits, err := mem.Recall(ctx, memory.RecallInput{Shard: "research-vault", Query: "v2-eddsa", Limit: 5})
	if err != nil || len(revHits) == 0 {
		t.Fatalf("expected revised v2-eddsa chunk active in Recall, got %+v err=%v", revHits, err)
	}
}

func TestIngest_DryRunAndBlastLimitGuard(t *testing.T) {
	ctx := context.Background()
	mem, cleanup := newTestIngestMemory(t)
	defer cleanup()

	dir := t.TempDir()
	for i := range 4 {
		p := filepath.Join(dir, fmt.Sprintf("doc_%d.md", i))
		if err := os.WriteFile(p, []byte(fmt.Sprintf("# Note %d\n\nClean operational runbook content for service %d.", i, i)), 0o600); err != nil {
			t.Fatal(err)
		}
	}

	svc := NewService(mem)
	// 1. Exceeding MaxFiles=2 without DryRun MUST fail closed before writing anything.
	_, err := svc.Run(ctx, Request{Source: dir, Repo: "blast-check", MaxFiles: 2})
	if !errors.Is(err, ErrBlastLimitExceeded) {
		t.Fatalf("expected ErrBlastLimitExceeded, got %v", err)
	}
	if cnt, _ := mem.DB().CountShardFragments("blast-check"); cnt != 0 {
		t.Fatalf("expected 0 fragments written when blast guard trips, got %d", cnt)
	}

	// 2. DryRun=true previews all files + sets WouldExceedLimits=true without failing or mutating DB.
	dryRes, err := svc.Run(ctx, Request{Source: dir, Repo: "blast-check", MaxFiles: 2, DryRun: true})
	if err != nil {
		t.Fatalf("DryRun failed: %v", err)
	}
	if !dryRes.DryRun || !dryRes.WouldExceedLimits || len(dryRes.Previews) != 4 {
		t.Fatalf("unexpected DryRun result: %+v", dryRes)
	}
	if cnt, _ := mem.DB().CountShardFragments("blast-check"); cnt != 0 {
		t.Fatalf("DryRun must write 0 fragments, got %d", cnt)
	}
}

func TestIngest_MarketSellScrubGateAndOfflineVerifiableCapsule(t *testing.T) {
	ctx := context.Background()
	mem, cleanup := newTestIngestMemory(t)
	defer cleanup()
	svc := NewService(mem)

	// 1. Secret API key MUST fail closed atomically without echoing secret plaintext or writing partial commits.
	leakyDir := t.TempDir()
	secretKey := "sk-proj-ABCDEFGHIJKLMNOPQRSTUVWXYZ123456"
	_ = os.WriteFile(filepath.Join(leakyDir, "a_clean.md"), []byte("# Clean Guide\n\nSafe Kubernetes horizontal pod autoscaler configuration guide."), 0o600)
	_ = os.WriteFile(filepath.Join(leakyDir, "b_leaky.md"), []byte("# Leaky\n\nOPENAI_API_KEY="+secretKey), 0o600)

	blkRes, err := svc.Run(ctx, Request{Source: leakyDir, Repo: "blocked-market", Sell: true})
	if err == nil {
		t.Fatal("expected fail-closed error on secret in Sell mode")
	}
	if strings.Contains(err.Error(), secretKey) || (blkRes != nil && len(blkRes.BlockedFiles) > 0 && strings.Contains(blkRes.BlockedFiles[0].Reason, secretKey)) {
		t.Fatal("secret plaintext leaked into error/reason")
	}
	if cnt, _ := mem.DB().CountShardFragments("blocked-market"); cnt != 0 {
		t.Fatalf("expected atomic 0 fragments committed when any file fails scrub, got %d", cnt)
	}

	// 2. Clean folder with PII + PDF in Sell mode (IncludeRaw=false): redacts PII, omits raw PDF from capsule, exports valid .nkt!
	pubDir := t.TempDir()
	_ = os.WriteFile(filepath.Join(pubDir, "runbook.md"), []byte("# Postgres Failover\n\nContact ops lead alice@example.com after promoting standby replica with pg_ctl promote."), 0o600)
	_ = os.WriteFile(filepath.Join(pubDir, "diagram.pdf"), []byte("%PDF-1.7\x00\x01\x02binary"), 0o600)

	sellRes, err := svc.Run(ctx, Request{Source: pubDir, Repo: "pg-capsule", Sell: true, AutoAnchor: true})
	if err != nil {
		t.Fatalf("Sell ingest failed: %v", err)
	}
	if sellRes.RedactedPII == 0 {
		t.Fatal("expected email PII redacted in Sell mode")
	}
	if len(sellRes.PendingRichFiles) != 1 || sellRes.PendingRichFiles[0].TreeCommitted {
		t.Fatalf("expected raw PDF omitted from public/sell Git tree unless IncludeRaw=true, got %+v", sellRes.PendingRichFiles)
	}

	var capBuf bytes.Buffer
	if _, err := mem.ExportCapsuleStream(ctx, &capBuf, "pg-capsule", "main", "", nil); err != nil {
		t.Fatalf("ExportCapsuleStream: %v", err)
	}
	_, rep, err := memrepo.VerifyCapsuleStream(ctx, bytes.NewReader(capBuf.Bytes()), memrepo.CapsuleVerifyOpts{
		Objects:    mem.Objects(),
		MemoryMode: true,
	})
	if err != nil || rep == nil || !rep.OK {
		t.Fatalf("exported .nkt capsule failed offline verification: err=%v rep=%+v", err, rep)
	}
}

func TestIngest_URLStaticHTMLAndJSShellDetection(t *testing.T) {
	ctx := context.Background()
	mem, cleanup := newTestIngestMemory(t)
	defer cleanup()

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		if r.URL.Path == "/spa" {
			_, _ = w.Write([]byte(`<html><head><title>App</title><script src="/bundle.js"></script></head><body><div id="root">Loading...</div></body></html>`))
			return
		}
		_, _ = w.Write([]byte(`<html><head><title>SQLite WAL Guide</title><script>window.analytics=1;</script></head><body><nav>Home</nav><article><h1>SQLite WAL Tuning</h1><p>Enable PRAGMA synchronous = NORMAL and busy_timeout = 5000 for high-concurrency pure-Go readers and single-writer durability across restarts.</p></article><footer>Copyright</footer></body></html>`))
	}))
	defer srv.Close()

	svc := NewService(mem)
	resStatic, err := svc.Run(ctx, Request{
		Source:     srv.URL + "/wal",
		Repo:       "web-docs",
		HTTPClient: srv.Client(),
	})
	if err != nil {
		t.Fatalf("static URL ingest: %v", err)
	}
	if resStatic.CommittedFiles != 1 || len(resStatic.PendingRichFiles) != 0 {
		t.Fatalf("expected static HTML committed cleanly, got %+v", resStatic)
	}
	if _, err := mem.AnchorShard(ctx, "web-docs"); err != nil {
		t.Fatalf("AnchorShard(web-docs): %v", err)
	}
	hits, err := mem.Recall(ctx, memory.RecallInput{Shard: "web-docs", Query: "busy_timeout 5000", Limit: 3})
	if err != nil || len(hits) == 0 || strings.Contains(hits[0].Text, "window.analytics") {
		t.Fatalf("expected clean HTML recall without <script> noise, got %+v err=%v", hits, err)
	}

	resSPA, err := svc.Run(ctx, Request{
		Source:     srv.URL + "/spa",
		Repo:       "web-docs",
		HTTPClient: srv.Client(),
	})
	if err != nil {
		t.Fatalf("SPA URL ingest: %v", err)
	}
	if len(resSPA.PendingRichFiles) != 1 || resSPA.PendingRichFiles[0].Reason != "js_rendered_shell" {
		t.Fatalf("expected empty JS shell routed to PendingRichFiles(js_rendered_shell), got %+v", resSPA.PendingRichFiles)
	}
}
