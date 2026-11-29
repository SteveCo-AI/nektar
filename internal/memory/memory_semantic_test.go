package memory

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/kryptokrates/nektar/internal/bstack"
	"github.com/kryptokrates/nektar/internal/chain"
	"github.com/kryptokrates/nektar/internal/jev"
	"github.com/kryptokrates/nektar/internal/lattice"
	"github.com/kryptokrates/nektar/internal/policy"
	"github.com/kryptokrates/nektar/internal/semantic"
	"github.com/kryptokrates/nektar/internal/store"
)

// topicStubEmbedder maps semantic concepts onto orthogonal 8-dim unit axes so tests verify
// zero-keyword-overlap retrieval, CLKA vector encryption, level isolation, and cross-shard RRF deterministically.
type topicStubEmbedder struct {
	modelID string
}

func (e *topicStubEmbedder) ModelID() string   { return e.modelID }
func (e *topicStubEmbedder) Dim() int          { return 8 }
func (e *topicStubEmbedder) IsLocal() bool     { return true }
func (e *topicStubEmbedder) AllowsPrivate() bool { return true }

func (e *topicStubEmbedder) Embed(_ context.Context, text string) ([]float32, error) {
	lower := strings.ToLower(text)
	vec := make([]float32, 8)
	// Billing / double-charging cluster (axis 0 + 1) — zero lexical overlap between query & memory!
	if strings.Contains(lower, "stripe") || strings.Contains(lower, "idempotency") || strings.Contains(lower, "webhooks") {
		vec[0] += 0.95
		vec[1] += 0.30
	}
	if strings.Contains(lower, "double-charging") || strings.Contains(lower, "prevent") || strings.Contains(lower, "customers") {
		vec[0] += 0.92
		vec[1] += 0.35
	}
	// TLS / certs cluster (axis 2 + 3)
	if strings.Contains(lower, "tls") || strings.Contains(lower, "cert") || strings.Contains(lower, "ssl") || strings.Contains(lower, "https") {
		vec[2] += 0.98
		vec[3] += 0.15
	}
	// Kubernetes / infra cluster (axis 4 + 5)
	if strings.Contains(lower, "kubernetes") || strings.Contains(lower, "pod") || strings.Contains(lower, "cluster") {
		vec[4] += 0.96
		vec[5] += 0.25
	}
	// Weak partial billing mention (axis 0 + 6 -> lower cosine ~0.40)
	if strings.Contains(lower, "invoice") {
		vec[0] += 0.45
		vec[6] += 0.89
	}
	return semantic.NormalizeL2(vec), nil
}

func (e *topicStubEmbedder) EmbedBatch(ctx context.Context, texts []string) ([][]float32, error) {
	out := make([][]float32, len(texts))
	for i, t := range texts {
		v, err := e.Embed(ctx, t)
		if err != nil {
			return nil, err
		}
		out[i] = v
	}
	return out, nil
}

type mockKevRerankerEval struct {
	delay  time.Duration
	scores map[string]float64
	calls  int
}

func (m *mockKevRerankerEval) Evaluate(ctx context.Context, req jev.Request) (*jev.Response, error) {
	m.calls++
	if m.delay > 0 {
		select {
		case <-time.After(m.delay):
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	ans := make(map[string]jev.Answer, len(req.Questions))
	for k := range req.Questions {
		sc := 1.0
		if v, ok := m.scores[k]; ok {
			sc = v
		}
		val := sc
		ans[k] = jev.Answer{Type: jev.TypeScore, Score: &val}
	}
	return &jev.Response{Model: "kev-0.8b", Answers: ans}, nil
}

func newTestSemanticService(t *testing.T, dbPath string, eval jev.Evaluator) (*Service, *store.DB, *chain.Port) {
	t.Helper()
	ctx := context.Background()
	db, err := store.Open(dbPath)
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	port, err := chain.Open(ctx, chain.Config{Network: "memory", DataDir: filepath.Dir(dbPath)})
	if err != nil {
		_ = db.Close()
		t.Fatalf("chain.Open: %v", err)
	}
	svc, err := New(db, port, bstack.NewGroupRegistry(), bstack.NewMemoryObjectStore(), Config{
		JevEvaluator: eval,
	})
	if err != nil {
		_ = port.Close()
		_ = db.Close()
		t.Fatalf("memory.New: %v", err)
	}
	if err := svc.ConfigureSemantic(ctx, SemanticConfig{
		Provider:   semantic.ProviderModel2Vec,
		Embedder:   &topicStubEmbedder{modelID: "model2vec:test-stub"},
		RerankMode: "auto",
	}); err != nil {
		_ = svc.Close()
		_ = port.Close()
		_ = db.Close()
		t.Fatalf("ConfigureSemantic: %v", err)
	}
	return svc, db, port
}

func TestHybridSemanticRecall_CLKAEncryptedVectors_ZeroOverlap_LevelIsolation_AndForget(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	dbPath := filepath.Join(dir, "nektar.sqlite")
	svc, db, port := newTestSemanticService(t, dbPath, nil)
	defer func() {
		_ = svc.Close()
		_ = port.Close()
		_ = db.Close()
	}()

	// 1. Store default PRIVATE CLKA fragments (zero plaintext in SQLite/FTS5).
	_, err := svc.Remember(ctx, RememberInput{
		Shard: "notes",
		Text:  "kubernetes pod scheduling uses cluster autoscaler",
	})
	if err != nil {
		t.Fatalf("Remember 1: %v", err)
	}
	rBilling, err := svc.Remember(ctx, RememberInput{
		Shard: "notes",
		Text:  "switched billing to Stripe webhooks with idempotency keys",
	})
	if err != nil {
		t.Fatalf("Remember 2: %v", err)
	}
	// Level-50 secret fragment matching the exact same semantic query!
	rSecret, err := svc.Remember(ctx, RememberInput{
		Shard: "notes",
		Text:  "secret Stripe idempotency master webhook signing key procedure",
		Level: 50,
	})
	if err != nil {
		t.Fatalf("Remember 3 (level 50): %v", err)
	}

	// Wait deterministically for background EventBus indexer to finish.
	waitCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	if err := svc.WaitSemanticIdle(waitCtx); err != nil {
		t.Fatalf("WaitSemanticIdle: %v", err)
	}

	// 2. Verify CLKA vector is ENCRYPTED at rest in SQLite (lattice.SealedEnvelope, NOT raw floats).
	vRow, err := db.GetFragmentVector("notes", rBilling.Seq)
	if err != nil {
		t.Fatalf("GetFragmentVector: %v", err)
	}
	if !vRow.Encrypted || vRow.LatticeEpoch == 0 {
		t.Fatalf("expected CLKA encrypted vector row, got encrypted=%v epoch=%d", vRow.Encrypted, vRow.LatticeEpoch)
	}
	var env lattice.SealedEnvelope
	if err := json.Unmarshal(vRow.VecBlob, &env); err != nil || env.Scheme != "clka-brc369-v1" {
		t.Fatalf("expected valid clka-brc369-v1 SealedEnvelope in vec_blob, err=%v scheme=%q", err, env.Scheme)
	}

	// 3. Zero-keyword-overlap semantic recall on PRIVATE CLKA shard!
	hits, err := svc.Recall(ctx, RecallInput{
		Shard:     "notes",
		Query:     "how do we prevent double-charging customers?",
		Principal: policy.Principal{Type: "Agent", ID: "low-agent", Level: 0},
		Limit:     5,
	})
	if err != nil {
		t.Fatalf("Recall level 0: %v", err)
	}
	if len(hits) != 1 || hits[0].Seq != rBilling.Seq {
		t.Fatalf("expected ONLY level-0 billing hit seq=%d (zero level-50 leak!), got %+v", rBilling.Seq, hits)
	}
	if hits[0].MatchMode != "semantic" {
		t.Fatalf("expected matchMode=semantic, got %q", hits[0].MatchMode)
	}

	// 4. Verify Level-50 principal DOES see both level-0 and level-50 hits, and unrelated gibberish returns 0 hits.
	hits50, err := svc.Recall(ctx, RecallInput{
		Shard:     "notes",
		Query:     "how do we prevent double-charging customers?",
		Principal: policy.Principal{Type: "Agent", ID: "owner", Level: 50},
		Limit:     5,
	})
	if err != nil || len(hits50) != 2 {
		t.Fatalf("expected 2 hits for level-50 principal, got %d err=%v", len(hits50), err)
	}
	_ = rSecret

	miss, err := svc.Recall(ctx, RecallInput{
		Shard: "notes",
		Query: "nonexistent_gibberish_xyz_999",
		Limit: 5,
	})
	if err != nil || len(miss) != 0 {
		t.Fatalf("expected 0 hits for unrelated gibberish query, got %+v err=%v", miss, err)
	}

	// 5. Forget shreds vector in SQLite AND evicts immediately from RAM index.
	if err := svc.Forget(ctx, "notes", rBilling.Seq); err != nil {
		t.Fatalf("Forget: %v", err)
	}
	if _, err := db.GetFragmentVector("notes", rBilling.Seq); !errors.Is(err, sql.ErrNoRows) {
		t.Fatalf("expected vector deleted from SQLite on Forget, got %v", err)
	}
	afterForget, err := svc.Recall(ctx, RecallInput{
		Shard:     "notes",
		Query:     "how do we prevent double-charging customers?",
		Principal: policy.Principal{Type: "Agent", ID: "low-agent", Level: 0},
		Limit:     5,
	})
	if err != nil || len(afterForget) != 0 {
		t.Fatalf("expected 0 hits after Forget, got %+v err=%v", afterForget, err)
	}
}

func TestHybridRecall_CrossShardGlobalRanking_AndKevRerankWithTimeoutFallback(t *testing.T) {
	ctx := context.Background()
	dbPath := filepath.Join(t.TempDir(), "nektar.sqlite")
	mockEval := &mockKevRerankerEval{
		scores: map[string]float64{
			"r0": 1.0,
			"r1": 4.0, // promote second candidate to #1
		},
	}
	svc, db, port := newTestSemanticService(t, dbPath, mockEval)
	defer func() {
		_ = svc.Close()
		_ = port.Close()
		_ = db.Close()
	}()

	// Shard "a" has a WEAK billing match; shard "b" has a STRONG billing match.
	_, err := svc.Remember(ctx, RememberInput{
		Shard:  "a_invoices",
		Text:   "monthly invoice archival notice",
		Public: true,
	})
	if err != nil {
		t.Fatalf("Remember a: %v", err)
	}
	rStrong, err := svc.Remember(ctx, RememberInput{
		Shard:  "z_billing",
		Text:   "switched billing to Stripe webhooks with idempotency keys",
		Public: true,
	})
	if err != nil {
		t.Fatalf("Remember z: %v", err)
	}

	waitCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	if err := svc.WaitSemanticIdle(waitCtx); err != nil {
		t.Fatalf("WaitSemanticIdle: %v", err)
	}

	// Stage-1 only (Rerank=false): z_billing MUST outrank a_invoices globally across shards!
	noRerank := false
	shards, items, err := svc.RecallAllShards(ctx, RecallInput{
		Query:  "how do we prevent double-charging customers?",
		Limit:  5,
		Rerank: &noRerank,
	})
	if err != nil || len(items) != 2 {
		t.Fatalf("RecallAllShards stage-1: len=%d err=%v", len(items), err)
	}
	if items[0].Shard != "z_billing" || items[0].Seq != rStrong.Seq {
		t.Fatalf("expected z_billing top hit in global cross-shard RRF, got %+v (shards=%v)", items, shards)
	}

	// Stage-2 enabled (default auto): mock kev-0.8b promotes candidate 1 (a_invoices) to top!
	_, reranked, err := svc.RecallAllShards(ctx, RecallInput{
		Query: "how do we prevent double-charging customers?",
		Limit: 5,
	})
	if err != nil || len(reranked) != 2 {
		t.Fatalf("RecallAllShards stage-2: len=%d err=%v", len(reranked), err)
	}
	if reranked[0].Shard != "a_invoices" || !strings.HasSuffix(reranked[0].MatchMode, "+kev") {
		t.Fatalf("expected kev-0.8b to promote a_invoices with +kev mode, got %+v", reranked[0])
	}

	// L0 Proxy 250ms timeout cap: slow kev-0.8b falls back cleanly to Stage-1 order!
	mockEval.delay = 350 * time.Millisecond
	t0 := time.Now()
	_, fallback, err := svc.RecallAllShards(ctx, RecallInput{
		Query:         "how do we prevent double-charging customers?",
		Limit:         5,
		RerankTimeout: 60 * time.Millisecond,
	})
	if err != nil || len(fallback) != 2 {
		t.Fatalf("RecallAllShards timeout fallback: len=%d err=%v", len(fallback), err)
	}
	if fallback[0].Shard != "z_billing" || time.Since(t0) > 250*time.Millisecond {
		t.Fatalf("expected fast Stage-1 fallback to z_billing, got top=%s elapsed=%v", fallback[0].Shard, time.Since(t0))
	}
}

func TestHybridSemanticRecall_RestartHydratesEncryptedCLKAVectorsFromDisk(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	dbPath := filepath.Join(dir, "nektar.sqlite")

	// 1. Boot node 1, store private CLKA fragment, wait for encrypted vector persistence, then shut down.
	svc1, db1, port1 := newTestSemanticService(t, dbPath, nil)
	r1, err := svc1.Remember(ctx, RememberInput{
		Shard: "private_notes",
		Text:  "switched billing to Stripe webhooks with idempotency keys",
	})
	if err != nil {
		t.Fatalf("Remember: %v", err)
	}
	wCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	if err := svc1.WaitSemanticIdle(wCtx); err != nil {
		t.Fatalf("WaitSemanticIdle: %v", err)
	}
	_ = svc1.Close()
	_ = port1.Close()
	_ = db1.Close()

	// 2. Reopen same DB & wallet on disk -> encrypted CLKA vector must hydrate directly into RAM!
	svc2, db2, port2 := newTestSemanticService(t, dbPath, nil)
	defer func() {
		_ = svc2.Close()
		_ = port2.Close()
		_ = db2.Close()
	}()
	st := svc2.SemanticStatus(ctx)
	if !st.Ready || st.InMemoryVectors < 1 || st.IndexedVectors < 1 {
		t.Fatalf("expected hydrated vectors after restart, got %+v", st)
	}
	hits, err := svc2.Recall(ctx, RecallInput{
		Shard: "private_notes",
		Query: "how do we prevent double-charging customers?",
		Limit: 3,
	})
	if err != nil || len(hits) != 1 || hits[0].Seq != r1.Seq {
		t.Fatalf("expected hydrated semantic recall after restart, got %+v err=%v", hits, err)
	}
}

func TestScoreTextsAgainstQueryBP_HybridVectorAndBM25Fallback(t *testing.T) {
	ctx := context.Background()
	dbPath := filepath.Join(t.TempDir(), "nektar.sqlite")
	svc, db, port := newTestSemanticService(t, dbPath, nil)
	defer func() {
		_ = svc.Close()
		_ = port.Close()
		_ = db.Close()
	}()

	docs := []string{
		"edge TLS certificates rotate every 60 days",
		"Stripe webhooks with idempotency keys for billing",
		"",
	}
	scores, usedVec := svc.ScoreTextsAgainstQueryBP(ctx, "prevent double-charging customers", docs)
	if !usedVec {
		t.Fatal("expected usedVec=true when local embedder is configured")
	}
	if len(scores) != 3 {
		t.Fatalf("expected 3 scores, got %d", len(scores))
	}
	if scores[0] != 0 || scores[2] != 0 {
		t.Fatalf("expected off-topic and empty docs to score 0, got %+v", scores)
	}
	if scores[1] < 5000 {
		t.Fatalf("expected high semantic score for billing match, got %d (all=%+v)", scores[1], scores)
	}

	// CosineSimilarities directly returns [-1, 1] per candidate.
	sims, ok := svc.CosineSimilarities(ctx, "prevent double-charging customers", docs)
	if !ok || len(sims) != 3 || sims[1] < 0.8 || sims[0] > 0.25 {
		t.Fatalf("unexpected CosineSimilarities: ok=%v sims=%v", ok, sims)
	}

	// Graceful BM25-only fallback when embedder is turned off.
	if err := svc.ConfigureSemantic(ctx, SemanticConfig{Provider: semantic.ProviderOff}); err != nil {
		t.Fatalf("ConfigureSemantic off: %v", err)
	}
	bmScores, usedVecOff := svc.ScoreTextsAgainstQueryBP(ctx, "stripe idempotency webhooks", docs)
	if usedVecOff {
		t.Fatal("expected usedVec=false when provider=off")
	}
	if len(bmScores) != 3 || bmScores[1] <= 0 || bmScores[0] != 0 {
		t.Fatalf("expected BM25 fallback to score exact keyword match only, got %+v", bmScores)
	}
}
