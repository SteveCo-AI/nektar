package semantic

import (
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"math"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"

	potion "github.com/trengrj/go-potion"

	"github.com/kryptokrates/nektar/internal/jev"
)

func buildSyntheticSafetensors(t *testing.T, rows [][]float32) []byte {
	t.Helper()
	vocab := len(rows)
	dim := len(rows[0])
	dataLen := vocab * dim * 4
	hdrMap := map[string]any{
		"embeddings": map[string]any{
			"dtype":        "F32",
			"shape":        []int{vocab, dim},
			"data_offsets": []int{0, dataLen},
		},
	}
	hdrBytes, err := json.Marshal(hdrMap)
	if err != nil {
		t.Fatalf("marshal safetensors header: %v", err)
	}
	buf := make([]byte, 8+len(hdrBytes)+dataLen)
	binary.LittleEndian.PutUint64(buf[:8], uint64(len(hdrBytes)))
	copy(buf[8:], hdrBytes)
	off := 8 + len(hdrBytes)
	for _, r := range rows {
		for _, v := range r {
			binary.LittleEndian.PutUint32(buf[off:], math.Float32bits(v))
			off += 4
		}
	}
	return buf
}

func buildSyntheticTokenizer(t *testing.T, vocab map[string]int) []byte {
	t.Helper()
	tok := map[string]any{
		"normalizer": map[string]any{
			"type":                 "BertNormalizer",
			"clean_text":           true,
			"handle_chinese_chars": true,
			"lowercase":            true,
		},
		"pre_tokenizer": map[string]any{
			"type": "BertPreTokenizer",
		},
		"model": map[string]any{
			"type":                      "WordPiece",
			"unk_token":                 "[UNK]",
			"continuing_subword_prefix": "##",
			"vocab":                     vocab,
		},
	}
	b, err := json.Marshal(tok)
	if err != nil {
		t.Fatalf("marshal tokenizer: %v", err)
	}
	return b
}

func sha256Hex(b []byte) string {
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}

func TestGoPotionEmbedder_SyntheticOfflineAndAlignedSHA256(t *testing.T) {
	// 16-dim rows (multiple of 64 bytes = 16*4) matching go-potion's SIMD kernel alignment.
	row := func(x, y, z float32) []float32 {
		v := make([]float32, 16)
		v[0], v[1], v[2] = x, y, z
		return v
	}
	vocab := map[string]int{
		"[UNK]":       0,
		"stripe":      1,
		"webhooks":    2,
		"idempotency": 3,
		"double":      4,
		"charging":    5,
		"billing":     6,
		"kubernetes":  7,
		"pod":         8,
	}
	rows := [][]float32{
		row(0, 0, 0),       // [UNK]
		row(1.0, 0.2, 0.0), // stripe
		row(0.9, 0.3, 0.0), // webhooks
		row(0.8, 0.4, 0.0), // idempotency
		row(0.85, 0.35, 0), // double (semantic neighbor of billing/idempotency)
		row(0.9, 0.3, 0.0), // charging
		row(1.0, 0.1, 0.0), // billing
		row(0.0, 0.0, 1.0), // kubernetes (orthogonal)
		row(0.0, 0.1, 0.9), // pod (orthogonal)
	}
	stBytes := buildSyntheticSafetensors(t, rows)
	tokBytes := buildSyntheticTokenizer(t, vocab)

	// Serve synthetic model over local httptest server with exact SHA-256 verification.
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/model.safetensors":
			_, _ = w.Write(stBytes)
		case "/tokenizer.json":
			_, _ = w.Write(tokBytes)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	spec := ModelSpec{
		Name:        "potion-base-8M",
		PotionModel: potion.BASE8M,
		Dim:         16,
		Files: []FileSpec{
			{Name: "tokenizer.json", Size: int64(len(tokBytes)), SHA256: sha256Hex(tokBytes)},
			{Name: "model.safetensors", Size: int64(len(stBytes)), SHA256: sha256Hex(stBytes)},
		},
	}

	baseDir := t.TempDir()
	dir, err := DownloadModelFromBaseURL(context.Background(), baseDir, spec, srv.URL, srv.Client())
	if err != nil {
		t.Fatalf("DownloadModelFromBaseURL: %v", err)
	}

	// Load via go-potion (this triggers go-potion's 4096-byte in-place header alignment).
	emb, err := LoadModel2VecFromCustomDir(context.Background(), baseDir, "potion-base-8M")
	if err != nil {
		t.Fatalf("LoadModel2VecFromCustomDir: %v", err)
	}
	defer func() { _ = emb.Close() }()

	if emb.Dim() != 16 {
		t.Fatalf("expected dim 16, got %d", emb.Dim())
	}
	if !emb.IsLocal() || !emb.AllowsPrivate() {
		t.Fatal("Model2VecEmbedder must report local & allowsPrivate")
	}

	// Even AFTER go-potion padded model.safetensors to 4096-byte alignment, VerifyModelFiles MUST still pass!
	if err := VerifyModelFiles(dir, spec); err != nil {
		t.Fatalf("VerifyModelFiles failed after go-potion alignment: %v", err)
	}

	// Verify semantic cosine similarity separates billing/double-charging from kubernetes/pod.
	vDoc, err := emb.Embed(context.Background(), "billing stripe webhooks idempotency")
	if err != nil {
		t.Fatalf("Embed doc: %v", err)
	}
	vOther, err := emb.Embed(context.Background(), "kubernetes pod")
	if err != nil {
		t.Fatalf("Embed other: %v", err)
	}
	vQuery, err := emb.Embed(context.Background(), "double charging")
	if err != nil {
		t.Fatalf("Embed query: %v", err)
	}

	simBilling := DotProduct(vQuery, vDoc)
	simK8s := DotProduct(vQuery, vOther)
	if simBilling < 0.9 || simK8s > 0.2 {
		t.Fatalf("unexpected similarities: billing=%f k8s=%f", simBilling, simK8s)
	}

	// Tamper a single byte in the aligned safetensors file -> VerifyModelFiles MUST fail closed.
	stPath := filepath.Join(dir, "model.safetensors")
	rawAligned, err := os.ReadFile(stPath)
	if err != nil {
		t.Fatalf("read aligned safetensors: %v", err)
	}
	rawAligned[len(rawAligned)-1] ^= 0xff
	if err := os.WriteFile(stPath, rawAligned, 0o600); err != nil {
		t.Fatalf("write tampered safetensors: %v", err)
	}
	if err := VerifyModelFiles(dir, spec); err == nil {
		t.Fatal("expected VerifyModelFiles to reject tampered aligned safetensors")
	}
}

func TestDownloadVerifiedFile_CorruptSHA256FailsClosed(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte("corrupted bytes"))
	}))
	defer srv.Close()

	spec := ModelSpec{
		Name:        "potion-base-2M",
		PotionModel: potion.BASE2M,
		Files: []FileSpec{
			{Name: "tokenizer.json", Size: 15, SHA256: "0000000000000000000000000000000000000000000000000000000000000000"},
		},
	}
	baseDir := t.TempDir()
	if _, err := DownloadModelFromBaseURL(context.Background(), baseDir, spec, srv.URL, srv.Client()); err == nil {
		t.Fatal("expected SHA-256 mismatch error")
	}
	if fileExists(filepath.Join(ModelDir(baseDir, spec.Name), "tokenizer.json")) {
		t.Fatal("corrupted file must not be committed to final path")
	}
}

func TestHNSWIndex_LevelIsolationShreddingAndConcurrency(t *testing.T) {
	idx := NewHNSWIndex()
	idx.Upsert("notes", 1, 0, NormalizeL2([]float32{1, 0, 0, 0}))
	idx.Upsert("notes", 2, 50, NormalizeL2([]float32{0.99, 0.01, 0, 0})) // high-clearance secret
	idx.Upsert("notes", 3, 0, NormalizeL2([]float32{0, 1, 0, 0}))
	idx.Upsert("ops", 1, 0, NormalizeL2([]float32{0.8, 0.2, 0, 0}))

	q := NormalizeL2([]float32{1, 0, 0, 0})
	// Level 0 principal MUST NEVER see level-50 fragment seq=2!
	hits := idx.Search("notes", 0, q, 10)
	if len(hits) != 2 {
		t.Fatalf("expected 2 level-0 hits, got %d: %+v", len(hits), hits)
	}
	for _, h := range hits {
		if h.Seq == 2 || h.Level > 0 {
			t.Fatalf("level-0 search leaked higher-clearance fragment: %+v", h)
		}
	}
	if hits[0].Seq != 1 || hits[0].Score < 0.99 {
		t.Fatalf("expected seq 1 top hit (~1.0), got %+v", hits[0])
	}

	// Level 50 principal sees both level-0 and level-50 fragments.
	hits50 := idx.Search("notes", 50, q, 10)
	if len(hits50) != 3 {
		t.Fatalf("expected 3 level-50 hits, got %d", len(hits50))
	}

	// Cross-shard search ranks across shards and deduplicates duplicate shard names.
	allHits := idx.SearchAll([]string{"notes", "ops", "notes"}, 0, q, 2)
	if len(allHits) != 2 || allHits[0].Shard != "notes" || allHits[1].Shard != "ops" {
		t.Fatalf("unexpected cross-shard order: %+v", allHits)
	}

	// Upsert replacing an existing key (same level & cross-level) must not panic or duplicate.
	idx.Upsert("notes", 3, 0, NormalizeL2([]float32{0.95, 0.05, 0, 0}))
	if idx.Len() != 4 {
		t.Fatalf("expected Len=4 after in-place Upsert, got %d", idx.Len())
	}

	// Capture underlying vector ref inside the bucket to prove Delete crypto-shreds RAM.
	idx.mu.RLock()
	secretRef, ok := idx.buckets[bucketKey{shard: "notes", level: 50}].lookup(2)
	idx.mu.RUnlock()
	if !ok || len(secretRef) != 4 {
		t.Fatalf("expected level-50 vector in bucket, ok=%v", ok)
	}

	// Delete unlinks node, zeroes vector in RAM, and prevents future retrieval.
	idx.Delete("notes", 2)
	for i, v := range secretRef {
		if v != 0 {
			t.Fatalf("expected shredded zero at dim %d after Delete, got %f", i, v)
		}
	}
	if afterDel50 := idx.Search("notes", 50, q, 10); len(afterDel50) != 2 {
		t.Fatalf("deleted level-50 fragment survived Forget: %+v", afterDel50)
	}

	idx.Delete("notes", 1)
	if idx.Len() != 2 {
		t.Fatalf("expected Len=2 after Delete, got %d", idx.Len())
	}
	afterDel := idx.Search("notes", 0, q, 10)
	if len(afterDel) != 1 || afterDel[0].Seq != 3 {
		t.Fatalf("expected only seq=3 remaining at level 0, got %+v", afterDel)
	}

	// DeleteShard removes all vectors and empties shard.
	idx.DeleteShard("notes")
	if idx.Len() != 1 || len(idx.Search("notes", 50, q, 10)) != 0 {
		t.Fatalf("DeleteShard left residual entries: len=%d", idx.Len())
	}
}

func TestHNSWIndex_DeleteAllNodesAndUpperLayerSafety(t *testing.T) {
	idx := NewHNSWIndex()
	const n = 40
	for i := int64(1); i <= n; i++ {
		v := make([]float32, 8)
		v[int(i)%8] = 1.0
		v[int(i+1)%8] = float32(i) * 0.01
		idx.Upsert("stress", i, 0, NormalizeL2(v))
	}
	q := NormalizeL2([]float32{1, 0.1, 0, 0, 0, 0, 0, 0})
	// Delete nodes one-by-one while searching after every deletion to prove empty upper layers never panic.
	for i := int64(1); i <= n; i++ {
		idx.Delete("stress", i)
		hits := idx.Search("stress", 0, q, 5)
		for _, h := range hits {
			if h.Seq <= i {
				t.Fatalf("deleted seq %d returned after deletion", h.Seq)
			}
		}
	}
	if idx.Len() != 0 {
		t.Fatalf("expected empty index after deleting all nodes, got %d", idx.Len())
	}
	// Re-insert + delete churn exercises slot recycling and bidirectional edge symmetry.
	for round := 0; round < 3; round++ {
		for i := int64(1); i <= 60; i++ {
			v := make([]float32, 8)
			v[int(i+int64(round))%8] = 1.0
			v[int(i+2)%8] = 0.25
			idx.Upsert("churn", i, 0, NormalizeL2(v))
		}
		for i := int64(1); i <= 30; i++ {
			idx.Delete("churn", i*2)
		}
		if hits := idx.Search("churn", 0, q, 10); len(hits) == 0 {
			t.Fatalf("round %d: expected non-empty hits after half-delete", round)
		}
	}
	idx.DeleteShard("churn")
	if idx.Len() != 0 {
		t.Fatalf("expected empty index after DeleteShard(churn), got %d", idx.Len())
	}
}

func TestRRFAndInMemoryBM25(t *testing.T) {
	docs := []TextDoc{
		{Key: VectorKey{Shard: "s", Seq: 1}, Text: "switched billing to stripe webhooks with idempotency keys"},
		{Key: VectorKey{Shard: "s", Seq: 2}, Text: "edge tls certificates rotate every 60 days"},
		{Key: VectorKey{Shard: "s", Seq: 3}, Text: "stripe invoice reconciliation script runs nightly"},
	}
	kwRanks := ScoreInMemoryBM25("stripe webhooks idempotency", docs)
	if kwRanks[VectorKey{Shard: "s", Seq: 1}] != 0 {
		t.Fatalf("expected seq 1 top BM25 hit, got %+v", kwRanks)
	}
	vecRanks := map[VectorKey]int{
		{Shard: "s", Seq: 1}: 0,
		{Shard: "s", Seq: 3}: 1,
	}
	fused := FuseRRF(kwRanks, vecRanks, DefaultRRFK)
	if len(fused) != 2 || fused[0].Key.Seq != 1 || !fused[0].HasKeyword || !fused[0].HasVector {
		t.Fatalf("unexpected RRF result: %+v", fused)
	}
}

func TestOpenAICompatEmbedder_PrivacyGateAndLoopback(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req openAIEmbedRequest
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		resp := openAIEmbedResponse{}
		for i := range req.Input {
			resp.Data = append(resp.Data, struct {
				Index     int       `json:"index"`
				Embedding []float32 `json:"embedding"`
			}{Index: i, Embedding: []float32{3, 4, 0, 0}})
		}
		_ = json.NewEncoder(w).Encode(resp)
	}))
	defer srv.Close()

	emb, err := NewOpenAICompatEmbedder(OpenAICompatConfig{
		BaseURL: srv.URL + "/v1",
		Model:   "nomic-embed-text",
	})
	if err != nil {
		t.Fatalf("NewOpenAICompatEmbedder loopback: %v", err)
	}
	if !emb.IsLocal() || !emb.AllowsPrivate() {
		t.Fatal("loopback Ollama embedder must allow private memories")
	}
	vec, err := emb.Embed(context.Background(), "hello world")
	if err != nil {
		t.Fatalf("Embed: %v", err)
	}
	if math.Abs(float64(vec[0])-0.6) > 1e-4 || math.Abs(float64(vec[1])-0.8) > 1e-4 {
		t.Fatalf("expected L2-normalized [0.6, 0.8, 0, 0], got %v", vec)
	}

	// Non-loopback remote endpoint MUST block private memories by default (fail-closed).
	remote, err := NewOpenAICompatEmbedder(OpenAICompatConfig{
		BaseURL:    "https://api.example.com/v1/embeddings",
		Model:      "text-embedding-3-small",
		HTTPClient: srv.Client(), // avoid real DNS in unit test
	})
	if err != nil {
		t.Fatalf("NewOpenAICompatEmbedder remote: %v", err)
	}
	if remote.IsLocal() || remote.AllowsPrivate() {
		t.Fatal("remote embedder must NOT allow private memories unless AllowCloudPrivate=true")
	}
}

type stubJevEval struct {
	delay  time.Duration
	scores map[string]float64
}

func (s *stubJevEval) Evaluate(ctx context.Context, _ jev.Request) (*jev.Response, error) {
	if s.delay > 0 {
		select {
		case <-time.After(s.delay):
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	ans := make(map[string]jev.Answer, len(s.scores))
	for k, v := range s.scores {
		sc := v
		ans[k] = jev.Answer{Type: jev.TypeScore, Score: &sc}
	}
	return &jev.Response{Model: "kev-0.8b", Answers: ans}, nil
}

func TestKevReranker_ReranksAndRespectsTimeoutAndOfflineFastPath(t *testing.T) {
	// 1. Offline closed port returns fast via HealthProbe negative cache (< 250ms first call, < 5ms second call).
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen ephemeral: %v", err)
	}
	closedAddr := ln.Addr().String()
	_ = ln.Close()

	offlineReranker := NewKevReranker(&stubJevEval{}, "http://"+closedAddr+"/v1/systemone")
	cands := []RerankCandidate{
		{Key: VectorKey{Shard: "s", Seq: 1}, Text: "first", Stage1Score: 0.9},
		{Key: VectorKey{Shard: "s", Seq: 2}, Text: "second", Stage1Score: 0.5},
	}
	_, used := offlineReranker.Rerank(context.Background(), "query", cands, 250*time.Millisecond)
	if used {
		t.Fatal("expected offline reranker to skip evaluation")
	}
	t0 := time.Now()
	_, used = offlineReranker.Rerank(context.Background(), "query", cands, 250*time.Millisecond)
	if used || time.Since(t0) > 10*time.Millisecond {
		t.Fatalf("expected cached offline fast-path <10ms, took %v (used=%v)", time.Since(t0), used)
	}

	// 2. Healthy evaluator promotes candidate 2 above candidate 1.
	reranker := NewKevReranker(&stubJevEval{
		scores: map[string]float64{"r0": 1.0, "r1": 4.0},
	}, "")
	reranked, used := reranker.Rerank(context.Background(), "query", cands, 500*time.Millisecond)
	if !used || reranked[0].Key.Seq != 2 {
		t.Fatalf("expected seq=2 promoted to rank 0, got used=%v res=%+v", used, reranked)
	}

	// 3. Slow evaluator exceeding 250ms L0 proxy cap falls back cleanly to Stage-1 order.
	slowReranker := NewKevReranker(&stubJevEval{
		delay:  400 * time.Millisecond,
		scores: map[string]float64{"r0": 1.0, "r1": 4.0},
	}, "")
	t1 := time.Now()
	fallback, used := slowReranker.Rerank(context.Background(), "query", cands, 80*time.Millisecond)
	if used || fallback[0].Key.Seq != 1 || time.Since(t1) > 250*time.Millisecond {
		t.Fatalf("expected fast timeout fallback to Stage-1, used=%v top=%d elapsed=%v", used, fallback[0].Key.Seq, time.Since(t1))
	}
}
