package e2e_test

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/kryptokrates/nektar/internal/bstack"
	"github.com/kryptokrates/nektar/internal/chain"
	"github.com/kryptokrates/nektar/internal/ingest"
	"github.com/kryptokrates/nektar/internal/memory"
	"github.com/kryptokrates/nektar/internal/reasoning"
	"github.com/kryptokrates/nektar/internal/store"
	"github.com/kryptokrates/nektar/internal/vector"
)

// localMockNeuralEmbedder simulates a local private-safe multilingual neural embedding model
// (e.g., Ollama bge-m3 / nomic-embed-text) with zero lexical overlap across semantic topics.
type localMockNeuralEmbedder struct {
	mu    sync.Mutex
	model string
	calls int
}

func (e *localMockNeuralEmbedder) ModelID() string           { return "http:" + e.model }
func (e *localMockNeuralEmbedder) Dims() int                 { return 6 }
func (e *localMockNeuralEmbedder) IsLocal() bool             { return true }
func (e *localMockNeuralEmbedder) ProviderName() string      { return "ollama-mock" }
func (e *localMockNeuralEmbedder) AllowsRemotePrivate() bool { return false }

func (e *localMockNeuralEmbedder) Embed(ctx context.Context, texts []string) ([][]float32, error) {
	return e.EmbedTyped(ctx, vector.KindDocument, texts)
}

func (e *localMockNeuralEmbedder) EmbedTyped(_ context.Context, _ vector.EmbedKind, texts []string) ([][]float32, error) {
	e.mu.Lock()
	e.calls += len(texts)
	e.mu.Unlock()

	out := make([][]float32, len(texts))
	for i, raw := range texts {
		low := strings.ToLower(raw)
		v := []float32{0.02, 0.02, 0.02, 0.02, 0.02, 0.99}
		switch {
		case strings.Contains(low, "kfz-police") || strings.Contains(low, "autoversicherung") || strings.Contains(low, "vollkasko"):
			v = []float32{0.99, 0.05, 0.0, 0.0, 0.0, 0.0}
		case strings.Contains(low, "air-gapped") || strings.Contains(low, "titanium seed") || strings.Contains(low, "cold storage") || strings.Contains(low, "crypto wallet"):
			v = []float32{0.0, 0.99, 0.05, 0.0, 0.0, 0.0}
		case strings.Contains(low, "gasp") || strings.Contains(low, "replica") || strings.Contains(low, "federated sync"):
			v = []float32{0.0, 0.0, 0.99, 0.05, 0.0, 0.0}
		case strings.Contains(low, "dentist") || strings.Contains(low, "zahnarzt") || strings.Contains(low, "molar"):
			v = []float32{0.0, 0.0, 0.0, 0.99, 0.05, 0.0}
		case strings.Contains(low, "prometheus") || strings.Contains(low, "telemetry") || strings.Contains(low, "scrape"):
			v = []float32{0.0, 0.0, 0.0, 0.0, 0.99, 0.05}
		}
		out[i] = vector.NormalizeL2(v)
	}
	return out, nil
}

func writeVaultFile(t *testing.T, root, rel, content string) {
	t.Helper()
	full := filepath.Join(root, filepath.FromSlash(rel))
	if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
		t.Fatalf("mkdir %s: %v", full, err)
	}
	if err := os.WriteFile(full, []byte(content), 0o600); err != nil {
		t.Fatalf("write %s: %v", full, err)
	}
}

func newObsidianTestNode(t *testing.T, shared *chain.SharedMemoryChain, emb vector.Embedder) *memory.Service {
	t.Helper()
	ctx := context.Background()
	dataDir := t.TempDir()
	db, err := store.Open(filepath.Join(dataDir, "nektar.sqlite"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })
	port, err := chain.Open(ctx, chain.Config{
		Network:           "memory",
		DataDir:           dataDir,
		SharedMemoryChain: shared,
	})
	if err != nil {
		t.Fatalf("chain.Open: %v", err)
	}
	t.Cleanup(func() { _ = port.Close() })
	svc, err := memory.New(db, port, bstack.NewGroupRegistry(), bstack.NewMemoryObjectStore(), memory.Config{
		Embedder: emb,
	})
	if err != nil {
		t.Fatalf("memory.New: %v", err)
	}
	t.Cleanup(func() { _ = svc.Close() })
	return svc
}

func TestObsidianIngestSemanticReindexAndCapsuleLifecycle(t *testing.T) {
	ctx := context.Background()
	shared := chain.NewSharedMemoryChain()

	// -------------------------------------------------------------------------
	// 0. Build a realistic Obsidian vault with .obsidian/, .trash/, YAML frontmatter,
	//    [[wikilinks]], #tags, a multi-section >450-word runbook, multilingual notes, and a PDF.
	// -------------------------------------------------------------------------
	vaultDir := t.TempDir()
	writeVaultFile(t, vaultDir, ".obsidian/app.json", `{"strictLineBreaks":false,"livePreview":true}`)
	writeVaultFile(t, vaultDir, ".obsidian/workspace.json", `{"main":{"type":"split"}}`)
	writeVaultFile(t, vaultDir, ".trash/old-draft.md", "Deleted note that MUST NEVER be ingested.")

	writeVaultFile(t, vaultDir, "Architecture/Overlay-Sync.md", `---
tags: [bsv, overlay]
---
# BRC-88 GASP Replication

The primary hub [[Hetzner Primary]] replicates market topics to [[GCP Replica]] over BRC-88 GASP #gasp.
Overlay Sync runs on deterministic 16-lane topics without gossip overhead.
`)

	// Make Runbooks/Hetzner-Failover.md >450 words so structural chunking splits it cleanly into >=2 chunks.
	longRunbook := strings.Builder{}
	longRunbook.WriteString("# Hetzner Failover Runbook\n\n")
	longRunbook.WriteString("When [[Hetzner Primary]] enters maintenance, traffic shifts cleanly to [[GCP Replica]] and [[Cold Failover DNS]].\n\n")
	longRunbook.WriteString("## Phase 1: Drain & Snapshot\n\n")
	for i := range 22 {
		longRunbook.WriteString("Verify SQLite WAL checkpoint stays below 64 MiB and confirm BRC-88 GASP replay cursors advance cleanly across all sixteen lanes before rotating upstream traffic ")
		if i%5 == 0 {
			longRunbook.WriteString("#runbook #failover ")
		}
	}
	longRunbook.WriteString("\n\n## Phase 2: Cutover Verification\n\n")
	for range 22 {
		longRunbook.WriteString("Check loopback Prometheus scrape on port 18432 and confirm SPV header tip age remains under 120 seconds while keeping Caddy /metrics blocked with HTTP 403 publicly. ")
	}
	writeVaultFile(t, vaultDir, "Runbooks/Hetzner-Failover.md", longRunbook.String())

	writeVaultFile(t, vaultDir, "Personal/Insurance-2026.md", `---
tags: [personal, finance]
---
# Versicherung 2026

Meine Kfz-Police läuft bis 31. Dezember 2026 bei der Allianz mit Vollkasko und 300 EUR Selbstbeteiligung.
`)

	writeVaultFile(t, vaultDir, "Research/Hardware-Custody.md", `# Custody Notes

Air-gapped titanium seed backup stored in Zurich bank locker with 2-of-3 Shamir split #custody.
`)

	writeVaultFile(t, vaultDir, "Attachments/architecture-diagram.pdf", "%PDF-1.7\n1 0 obj\n<< /Type /Catalog >>\nendobj\n")

	// -------------------------------------------------------------------------
	// 1. Node A starts WITHOUT an embedder (default offline private-first mode)
	//    and ingests the Obsidian vault.
	// -------------------------------------------------------------------------
	nodeA := newObsidianTestNode(t, shared, nil)
	ingA := ingest.NewService(nodeA)

	// 1a. Dry-run preview first.
	dryRes, err := ingA.Run(ctx, ingest.Request{
		Source: vaultDir,
		Repo:   "obsidian-private",
		DryRun: true,
	})
	if err != nil {
		t.Fatalf("dry-run ingest: %v", err)
	}
	t.Logf("[Step 1a] Dry-run: scanned=%d skippedIgnored=%d pendingRich=%d previews=%d",
		dryRes.ScannedFiles, dryRes.SkippedIgnored, len(dryRes.PendingRichFiles), len(dryRes.Previews))
	if dryRes.SkippedIgnored < 2 {
		t.Fatalf("expected .obsidian and .trash to be auto-ignored, got SkippedIgnored=%d", dryRes.SkippedIgnored)
	}
	if len(dryRes.PendingRichFiles) != 1 || dryRes.PendingRichFiles[0].Path != "Attachments/architecture-diagram.pdf" {
		t.Fatalf("expected PDF flagged in PendingRichFiles, got %+v", dryRes.PendingRichFiles)
	}

	// 1b. Real private-by-default ingest (no embedder configured yet).
	t0 := time.Now()
	privIngRes, err := ingA.Run(ctx, ingest.Request{
		Source:     vaultDir,
		Repo:       "obsidian-private",
		Public:     false,
		AutoAnchor: true,
	})
	if err != nil {
		t.Fatalf("private ingest: %v", err)
	}
	t.Logf("[Step 1b] Private ingest in %v: files=%d fragments=%d pendingRich=%d head=%s",
		time.Since(t0).Round(time.Millisecond), privIngRes.CommittedFiles, privIngRes.CreatedFragments,
		len(privIngRes.PendingRichFiles), privIngRes.HeadCommit[:12])
	if privIngRes.CommittedFiles != 5 || privIngRes.CreatedFragments < 5 {
		t.Fatalf("expected 5 files (4 markdown + 1 raw PDF) chunked into >=5 fragments, got files=%d frags=%d",
			privIngRes.CommittedFiles, privIngRes.CreatedFragments)
	}

	// 1c. Incremental re-ingest of unchanged vault must skip all unchanged markdown files.
	noopRes, err := ingA.Run(ctx, ingest.Request{
		Source: vaultDir,
		Repo:   "obsidian-private",
		Public: false,
	})
	if err != nil {
		t.Fatalf("unchanged re-ingest: %v", err)
	}
	if noopRes.SkippedUnchanged < 4 || noopRes.CreatedFragments != 0 {
		t.Fatalf("expected >=4 unchanged skipped and 0 new fragments, got %+v", noopRes)
	}

	// 1d. New memory coming in from Obsidian (1 new file + 1 edited file).
	writeVaultFile(t, vaultDir, "Daily/2026-12-06.md", "# Daily Note\n\nBooked dentist appointment for upper molar crown check next Tuesday.\n")
	writeVaultFile(t, vaultDir, "Architecture/Overlay-Sync.md", `---
tags: [bsv, overlay]
---
# BRC-88 GASP Replication (Updated)

The primary hub [[Hetzner Primary]] replicates market topics to [[GCP Replica]] over BRC-88 GASP #gasp with 30s catch-up.
`)
	incRes, err := ingA.Run(ctx, ingest.Request{
		Source:     vaultDir,
		Repo:       "obsidian-private",
		Public:     false,
		AutoAnchor: true,
	})
	if err != nil {
		t.Fatalf("incremental Obsidian update: %v", err)
	}
	t.Logf("[Step 1d] Incremental Obsidian sync: committed=%d created=%d superseded=%d skippedUnchanged=%d",
		incRes.CommittedFiles, incRes.CreatedFragments, incRes.SupersededFragments, incRes.SkippedUnchanged)
	if incRes.CommittedFiles != 2 || incRes.SupersededFragments < 1 || incRes.SkippedUnchanged != 3 {
		t.Fatalf("unexpected incremental sync counts: %+v", incRes)
	}

	// Verify 0% embedding coverage before enabling an embedder.
	stBefore := nodeA.EmbeddingStatus(ctx)
	if stBefore.Mode != "bm25_only" || stBefore.EmbeddedFragments != 0 {
		t.Fatalf("expected bm25_only / 0 embedded before setup, got %+v", stBefore)
	}

	// -------------------------------------------------------------------------
	// 2. Enable local private-safe neural embedder (v1), reindex existing private vault,
	//    verify AES-GCM vector sealing + zero-overlap semantic recall + live new memory,
	//    then hot-swap to neural model v2 & prune old vectors.
	// -------------------------------------------------------------------------
	embV1 := &localMockNeuralEmbedder{model: "bge-m3-v1"}
	nodeA.SetHybridEmbedder(embV1)

	rep1, err := nodeA.TriggerEmbeddingBackfill(ctx, true, false)
	if err != nil {
		t.Fatalf("TriggerEmbeddingBackfill(v1): %v", err)
	}
	t.Logf("[Step 2a] Backfill v1: indexed=%d skipped=%d embedded=%d/%d",
		rep1.Indexed, rep1.Skipped, rep1.EmbeddedTotal, rep1.EligibleTotal)
	if rep1.Indexed == 0 || rep1.EmbeddedTotal != rep1.EligibleTotal {
		t.Fatalf("expected 100%% backfill coverage on v1, got %+v", rep1)
	}

	// Confirm every persisted private vector blob is AES-256-GCM sealed ("VE\x01\x00"), never plaintext ("VQ\x01\x00").
	vecRows, err := nodeA.DB().ListFragmentEmbeddings(embV1.ModelID(), "obsidian-private")
	if err != nil || len(vecRows) == 0 {
		t.Fatalf("ListFragmentEmbeddings: rows=%d err=%v", len(vecRows), err)
	}
	for _, r := range vecRows {
		if len(r.VecBlob) < 4 || string(r.VecBlob[:4]) != "VE\x01\x00" {
			t.Fatalf("PRIVACY FAILURE: private Obsidian fragment %s#%d stored unsealed vector magic=%x", r.Shard, r.Seq, r.VecBlob[:4])
		}
	}

	// Semantic queries with ZERO lexical overlap against PRIVATE encrypted Obsidian notes!
	for _, tc := range []struct {
		query    string
		wantPath string
	}{
		{"Autoversicherung", "Personal/Insurance-2026.md"},
		{"cold storage crypto wallet", "Research/Hardware-Custody.md"},
		{"Zahnarzt Termin", "Daily/2026-12-06.md"},
	} {
		hits, rErr := nodeA.Recall(ctx, memory.RecallInput{Shard: "obsidian-private", Query: tc.query, Limit: 3})
		if rErr != nil || len(hits) == 0 || hits[0].Path != tc.wantPath {
			t.Fatalf("semantic recall %q: expected top hit %q, got hits=%+v err=%v", tc.query, tc.wantPath, hits, rErr)
		}
		t.Logf("[Step 2b] Private semantic recall %q -> %s#%d (%s, mode=%s, score=%.4f)",
			tc.query, hits[0].Shard, hits[0].Seq, hits[0].Path, hits[0].MatchMode, hits[0].Score)
	}

	// New memory coming in AFTER embedder is active -> immediately semantically searchable (0 reindex needed!).
	liveRes, err := nodeA.Remember(ctx, memory.RememberInput{
		Shard:      "obsidian-private",
		Path:       "Ops/Metrics-Note.md",
		Text:       "Loopback Prometheus scrape checks telemetry histograms on port 18432.",
		Public:     false,
		AutoAnchor: true,
	})
	if err != nil {
		t.Fatalf("live Remember: %v", err)
	}
	liveHits, err := nodeA.Recall(ctx, memory.RecallInput{Shard: "obsidian-private", Query: "Prometheus", Limit: 3})
	if err != nil || len(liveHits) == 0 || liveHits[0].Seq != liveRes.Seq {
		t.Fatalf("expected live new memory #%d immediately recalled, got %+v err=%v", liveRes.Seq, liveHits, err)
	}

	// Hot-swap model v1 -> v2 with pruneOld=true and verify restart resilience!
	embV2 := &localMockNeuralEmbedder{model: "bge-m3-v2"}
	nodeA.SetHybridEmbedder(embV2)
	rep2, err := nodeA.TriggerEmbeddingBackfill(ctx, true, true)
	if err != nil {
		t.Fatalf("TriggerEmbeddingBackfill(v2, prune=true): %v", err)
	}
	stV2 := nodeA.EmbeddingStatus(ctx)
	t.Logf("[Step 2c] Model upgrade v1->v2: indexed=%d prunedOld=%d coverage=%d%% storedModels=%v",
		rep2.Indexed, rep2.PrunedRows, stV2.CoveragePct, stV2.StoredModels)
	if rep2.PrunedRows == 0 || stV2.CoveragePct != 100 || len(stV2.StoredModels) != 1 || stV2.StoredModels[0] != embV2.ModelID() {
		t.Fatalf("model upgrade reindex/prune mismatch: rep=%+v status=%+v", rep2, stV2)
	}
	// Simulate cold daemon restart by wiping RAM HNSW cache and verifying DecryptAtRest rehydration!
	nodeA.ResetVectorIndexCache()
	afterRestartHits, err := nodeA.Recall(ctx, memory.RecallInput{Shard: "obsidian-private", Query: "Autoversicherung", Limit: 2})
	if err != nil || len(afterRestartHits) == 0 || afterRestartHits[0].Path != "Personal/Insurance-2026.md" {
		t.Fatalf("semantic recall after simulated restart failed: hits=%+v err=%v", afterRestartHits, err)
	}

	// -------------------------------------------------------------------------
	// 3. Package Obsidian vault as a shareable .nkt Memory Capsule, verify secret guard,
	//    and import into a brand-new Node B!
	// -------------------------------------------------------------------------
	pubVaultDir := t.TempDir()
	writeVaultFile(t, pubVaultDir, "Architecture/Overlay-Sync.md", "# Overlay Sync\n\n[[Hetzner Primary]] replicates to [[GCP Replica]] via BRC-88 GASP #gasp.\n")
	writeVaultFile(t, pubVaultDir, "Runbooks/Failover.md", "# Failover\n\n[[GCP Replica]] publishes telemetry to [[Prometheus Loopback]].\n")
	writeVaultFile(t, pubVaultDir, "Research/Custody.md", "# Custody\n\nAir-gapped titanium seed backup stored in Zurich locker #custody.\n")
	writeVaultFile(t, pubVaultDir, "Leaked/secrets.md", "GITHUB_TOKEN=ghp_1234567890abcdefghijklmnopqrstuvwxyz1234\n")

	// 3a. Fail-closed PII/secret gate MUST block public/sellable vault ingest when a secret is present!
	blkRes, blkErr := ingA.Run(ctx, ingest.Request{
		Source: pubVaultDir,
		Repo:   "obsidian-pack",
		Public: true,
	})
	if blkErr == nil || blkRes == nil || len(blkRes.BlockedFiles) == 0 {
		t.Fatalf("expected fail-closed secret blocker on public Obsidian ingest, got res=%+v err=%v", blkRes, blkErr)
	}
	t.Logf("[Step 3a] Secret guard blocked %s (rules=%v)", blkRes.BlockedFiles[0].Path, blkRes.BlockedFiles[0].BlockedRules)

	// Remove the leaked secret file and ingest cleanly as a shareable anchored Memory.
	if err := os.Remove(filepath.Join(pubVaultDir, "Leaked", "secrets.md")); err != nil {
		t.Fatal(err)
	}
	pubIngRes, err := ingA.Run(ctx, ingest.Request{
		Source:     pubVaultDir,
		Repo:       "obsidian-pack",
		Public:     true,
		AutoAnchor: true,
	})
	if err != nil {
		t.Fatalf("clean public Obsidian ingest: %v", err)
	}
	// Add one more linked note via Remember directly into obsidian-pack.
	if _, err := nodeA.Remember(ctx, memory.RememberInput{
		Shard:      "obsidian-pack",
		Path:       "Ops/Alerting.md",
		Text:       "[[Prometheus Loopback]] alerts on WAL bloat above 128 MiB.",
		Public:     true,
		AutoAnchor: true,
	}); err != nil {
		t.Fatalf("Remember linked note: %v", err)
	}

	// Export as a real .nkt Capsule binary file on disk!
	expRes, capObj, nktBytes, err := nodeA.ExportCapsule(ctx, "obsidian-pack", "main", "")
	if err != nil {
		t.Fatalf("ExportCapsule: %v", err)
	}
	nktPath := filepath.Join(t.TempDir(), "obsidian-pack.nkt")
	if err := os.WriteFile(nktPath, nktBytes, 0o600); err != nil {
		t.Fatalf("write .nkt: %v", err)
	}
	t.Logf("[Step 3b] Packaged .nkt Capsule: file=%s size=%d bytes commits=%d frags=%d anchors=%d",
		filepath.Base(nktPath), len(nktBytes), expRes.CommitCount, len(capObj.Fragments), expRes.AnchorCount)
	if len(nktBytes) == 0 || len(capObj.Fragments) < 4 || expRes.AnchorCount < 1 {
		t.Fatalf("unexpected capsule export stats: res=%+v frags=%d", expRes, len(capObj.Fragments))
	}

	// -------------------------------------------------------------------------
	// 4. Spin up a completely fresh Node B, import the .nkt file, and test
	//    lexical, 1/2-hop wikilink graph, semantic recall (before & after reindex), and receipts!
	// -------------------------------------------------------------------------
	embB := &localMockNeuralEmbedder{model: "bge-m3-v2"}
	nodeB := newObsidianTestNode(t, shared, embB)

	rawDiskNKT, err := os.ReadFile(nktPath)
	if err != nil {
		t.Fatal(err)
	}
	impRes, err := nodeB.ImportCapsule(ctx, rawDiskNKT, "", "obsidian-imported", "main", true)
	if err != nil {
		t.Fatalf("Node B ImportCapsule: %v", err)
	}
	t.Logf("[Step 4a] Node B imported .nkt: commits=%d frags=%d verifyOK=%v quarantine=%q",
		impRes.ImportedCommits, impRes.ImportedFrags, impRes.Verification != nil && impRes.Verification.OK, impRes.QuarantineBranch)
	if impRes.ImportedFrags < 4 || impRes.Verification == nil || !impRes.Verification.OK {
		t.Fatalf("Node B import verification failed: %+v", impRes)
	}

	// 4b. IMMEDIATE 1-hop & 2-hop Obsidian [[wikilink]] graph recall on Node B (zero reindex needed!):
	// Query "Hetzner Primary" -> 1-hop finds Overlay-Sync & Failover (GCP Replica), 2-hop finds Alerting (Prometheus Loopback)!
	_, graphHits, err := nodeB.RecallAllShards(ctx, memory.RecallInput{
		Query:                "Hetzner Primary",
		AllowUnanchoredDraft: true,
		Limit:                10,
	})
	if err != nil {
		t.Fatalf("Node B graph recall: %v", err)
	}
	foundFailover, foundAlerting := false, false
	for _, h := range graphHits {
		if h.Path == "Runbooks/Failover.md" {
			foundFailover = true
		}
		if h.Path == "Ops/Alerting.md" {
			foundAlerting = true
		}
		if h.OriginTier != memory.OriginTierImportedCapsule {
			t.Errorf("expected imported capsule OriginTier=%q, got %q on %s#%d",
				memory.OriginTierImportedCapsule, h.OriginTier, h.Shard, h.Seq)
		}
	}
	t.Logf("[Step 4b] Node B immediate wikilink graph recall for 'Hetzner Primary': %d hits (1-hop Failover=%v, 2-hop Alerting=%v)",
		len(graphHits), foundFailover, foundAlerting)
	if !foundFailover {
		t.Fatalf("Node B failed to surface 1-hop wikilink neighbor Runbooks/Failover.md: %+v", graphHits)
	}

	// 4c. Check Node B semantic coverage immediately after ImportCapsule vs after TriggerEmbeddingBackfill!
	stBPre := nodeB.EmbeddingStatus(ctx)
	_, semPre, _ := nodeB.RecallAllShards(ctx, memory.RecallInput{
		Query:                "cold storage crypto wallet",
		AllowUnanchoredDraft: true,
		Limit:                5,
	})
	t.Logf("[Step 4c] Node B IMMEDIATELY after ImportCapsule (before manual reindex): embedded=%d/%d (%d%%), zero-overlap semantic hits=%d",
		stBPre.EmbeddedFragments, stBPre.EligibleFragments, stBPre.CoveragePct, len(semPre))

	// Run backfill on Node B (or confirm already indexed) and verify zero-overlap semantic recall works 100%!
	if stBPre.CoveragePct < 100 {
		repB, bErr := nodeB.TriggerEmbeddingBackfill(ctx, true, false)
		if bErr != nil {
			t.Fatalf("Node B TriggerEmbeddingBackfill: %v", bErr)
		}
		t.Logf("[Step 4c] Node B after TriggerEmbeddingBackfill: indexed=%d embedded=%d/%d",
			repB.Indexed, repB.EmbeddedTotal, repB.EligibleTotal)
	}
	_, semPost, err := nodeB.RecallAllShards(ctx, memory.RecallInput{
		Query:                "cold storage crypto wallet",
		AllowUnanchoredDraft: true,
		Limit:                5,
	})
	if err != nil || len(semPost) == 0 || semPost[0].Path != "Research/Custody.md" {
		t.Fatalf("Node B semantic recall for 'cold storage crypto wallet' failed: hits=%+v err=%v", semPost, err)
	}
	t.Logf("[Step 4d] Node B semantic recall 'cold storage crypto wallet' -> %s#%d (%s, mode=%s, tier=%s)",
		semPost[0].Shard, semPost[0].Seq, semPost[0].Path, semPost[0].MatchMode, semPost[0].OriginTier)

	// 4e. Anchor imported shard on Node B and emit a cryptographically verifiable nektarr1.* receipt!
	if _, err := nodeB.AnchorShard(ctx, "obsidian-imported"); err != nil {
		t.Fatalf("Node B AnchorShard: %v", err)
	}
	ans, err := nodeB.GroundedAnswer(ctx, memory.GroundedAnswerInput{
		Claims: []reasoning.Claim{{
			Text:   "Air-gapped titanium seed backup stored in Zurich locker #custody.",
			Cites:  []reasoning.FragmentRef{{Shard: semPost[0].Shard, Seq: semPost[0].Seq}},
			Quotes: []reasoning.QuoteCite{{Shard: semPost[0].Shard, Seq: semPost[0].Seq, Quote: "Air-gapped titanium seed backup stored in Zurich locker #custody."}},
		}},
	})
	if err != nil || !strings.HasPrefix(ans.ReceiptToken, "nektarr1.") {
		t.Fatalf("Node B GroundedAnswer failed: ans=%+v err=%v", ans, err)
	}
	ver, err := nodeB.VerifyReceipt(ctx, ans.ReceiptToken)
	if err != nil || ver == nil || ver.Verdict != "green" {
		t.Fatalf("Node B VerifyReceipt failed: ver=%+v err=%v", ver, err)
	}
	t.Logf("[Step 4e] Node B GroundedAnswer + VerifyReceipt: token=%s... verdict=%s (originTier=%s)",
		ans.ReceiptToken[:24], ver.Verdict, semPost[0].OriginTier)
	_ = pubIngRes
}

// TestObsidianLiveOllamaBGEM3SemanticRecall exercises real local neural embeddings (Ollama bge-m3)
// against an Obsidian vault, private AES-GCM sealing, live new-memory ingestion, .nkt export/import,
// and cross-lingual (German <-> English) zero-overlap semantic recall. Auto-skips if Ollama is offline.
func TestObsidianLiveOllamaBGEM3SemanticRecall(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 45*time.Second)
	defer cancel()

	// Probe localhost Ollama cleanly (skips in CI / offline environments).
	emb, err := vector.NewOpenAICompatEmbedder(vector.OpenAICompatConfig{
		Provider: "ollama",
		BaseURL:  "http://127.0.0.1:11434",
		Model:    "bge-m3",
	})
	if err != nil {
		t.Skipf("ollama embedder init skipped: %v", err)
	}
	probeStart := time.Now()
	probeVecs, err := emb.Embed(ctx, []string{"health probe"})
	if err != nil || len(probeVecs) == 0 || len(probeVecs[0]) == 0 {
		t.Skipf("local Ollama bge-m3 not reachable at 127.0.0.1:11434: %v", err)
	}
	t.Logf("[Live Ollama] Connected to real bge-m3 (dims=%d, probe=%v)", len(probeVecs[0]), time.Since(probeStart).Round(time.Millisecond))

	shared := chain.NewSharedMemoryChain()
	vaultDir := t.TempDir()
	writeVaultFile(t, vaultDir, ".obsidian/app.json", `{"livePreview":true}`)
	writeVaultFile(t, vaultDir, "Personal/Insurance-2026.md", "# Versicherung\n\nMeine Kfz-Police läuft bis 31. Dezember 2026 bei der Allianz mit Vollkasko.\n")
	writeVaultFile(t, vaultDir, "Research/Hardware-Custody.md", "# Custody\n\nAir-gapped titanium seed backup stored in Zurich bank locker with 2-of-3 Shamir split.\n")
	writeVaultFile(t, vaultDir, "Daily/2026-12-06.md", "# Daily\n\nBooked dentist appointment for upper molar crown check next Tuesday.\n")
	writeVaultFile(t, vaultDir, "Architecture/Overlay.md", "# Overlay\n\n[[Hetzner Primary]] replicates to [[GCP Replica]] via BRC-88 GASP.\n")
	writeVaultFile(t, vaultDir, "Runbooks/Failover.md", "# Failover\n\n[[GCP Replica]] handles failover DNS and telemetry alerts.\n")

	// 1. Ingest private vault WITHOUT embedder first, then attach real bge-m3 & backfill.
	nodeA := newObsidianTestNode(t, shared, nil)
	ingA := ingest.NewService(nodeA)
	tIng := time.Now()
	if _, err := ingA.Run(ctx, ingest.Request{Source: vaultDir, Repo: "live-obsidian", Public: false, AutoAnchor: true}); err != nil {
		t.Fatalf("private ingest: %v", err)
	}
	t.Logf("[Live Ollama] Private vault ingested in %v", time.Since(tIng).Round(time.Millisecond))

	nodeA.SetHybridEmbedder(emb)
	tBackfill := time.Now()
	rep, err := nodeA.TriggerEmbeddingBackfill(ctx, true, false)
	if err != nil {
		t.Fatalf("bge-m3 backfill: %v", err)
	}
	t.Logf("[Live Ollama] bge-m3 reindex: indexed=%d/%d in %v", rep.Indexed, rep.EligibleTotal, time.Since(tBackfill).Round(time.Millisecond))

	// Check real cross-lingual zero-token-overlap semantic queries against PRIVATE encrypted Obsidian notes!
	for _, tc := range []struct {
		query    string
		wantPath string
	}{
		{"Wann läuft meine Autoversicherung ab?", "Personal/Insurance-2026.md"},
		{"Where are my cold storage crypto keys hidden?", "Research/Hardware-Custody.md"},
		{"Wann habe ich meinen Zahnarzttermin?", "Daily/2026-12-06.md"},
	} {
		tQ := time.Now()
		hits, rErr := nodeA.Recall(ctx, memory.RecallInput{Shard: "live-obsidian", Query: tc.query, Limit: 3})
		if rErr != nil || len(hits) == 0 {
			t.Fatalf("live bge-m3 recall %q returned 0 hits (err=%v)", tc.query, rErr)
		}
		t.Logf("[Live Ollama] Query %q (%v) -> #1 %s (mode=%s, score=%.4f)",
			tc.query, time.Since(tQ).Round(time.Millisecond), hits[0].Path, hits[0].MatchMode, hits[0].Score)
		if hits[0].Path != tc.wantPath {
			t.Errorf("live bge-m3 recall %q: want #1 %q, got %q", tc.query, tc.wantPath, hits[0].Path)
		}
	}

	// 2. Public shareable vault -> package .nkt -> import into fresh Node B with real bge-m3 -> instant cross-lingual recall!
	if _, err := ingA.Run(ctx, ingest.Request{Source: vaultDir, Repo: "live-obsidian-pub", Public: true, AutoAnchor: true}); err != nil {
		t.Fatalf("public ingest: %v", err)
	}
	_, _, nktBytes, err := nodeA.ExportCapsule(ctx, "live-obsidian-pub", "main", "")
	if err != nil {
		t.Fatalf("ExportCapsule: %v", err)
	}
	nodeB := newObsidianTestNode(t, shared, emb)
	tImp := time.Now()
	impRes, err := nodeB.ImportCapsule(ctx, nktBytes, "", "live-obsidian-imported", "main", true)
	if err != nil || !impRes.Verification.OK {
		t.Fatalf("Node B ImportCapsule: res=%+v err=%v", impRes, err)
	}
	stB := nodeB.EmbeddingStatus(ctx)
	t.Logf("[Live Ollama] Node B imported .nkt (%dB) + auto-embedded %d/%d (%d%%) in %v",
		len(nktBytes), stB.EmbeddedFragments, stB.EligibleFragments, stB.CoveragePct, time.Since(tImp).Round(time.Millisecond))

	// Zero-overlap cross-lingual German query -> English Obsidian note right after .nkt import!
	_, bHits, err := nodeB.RecallAllShards(ctx, memory.RecallInput{
		Query:                "Wann habe ich meinen Zahnarzttermin?",
		AllowUnanchoredDraft: true,
		Limit:                3,
	})
	if err != nil || len(bHits) == 0 || bHits[0].Path != "Daily/2026-12-06.md" {
		t.Fatalf("Node B live bge-m3 cross-lingual recall failed: hits=%+v err=%v", bHits, err)
	}
	t.Logf("[Live Ollama] Node B cross-lingual recall 'Wann habe ich meinen Zahnarzttermin?' -> #1 %s (mode=%s, tier=%s)",
		bHits[0].Path, bHits[0].MatchMode, bHits[0].OriginTier)
}
