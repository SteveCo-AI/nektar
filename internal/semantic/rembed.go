package semantic

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/rostamlabs/rembed"

	"github.com/kryptokrates/nektar/internal/core"
)

const (
	// DefaultRerankModelName is the default zero-CGO BERT encoder used for ColBERT-style MaxSim reranking.
	DefaultRerankModelName = "all-MiniLM-L6-v2"
	defaultRembedCacheCap  = 1024
)

// TokenEmbedEngine abstracts rembed.Embedder so Stage-2 MaxSim reranking is unit-testable offline.
type TokenEmbedEngine interface {
	EmbedTokens(ctx context.Context, texts []string) ([]rembed.TokenEmbeddings, error)
	Model() string
	Dim() int
	Close() error
}

// RerankModelSpec pins a HuggingFace BERT-family encoder release for pure-Go rembed inference.
type RerankModelSpec struct {
	Name     string
	Repo     string
	Revision string
	Dim      int
	Files    []FileSpec
}

// URLFor returns the commit-pinned HuggingFace resolve URL for filename.
func (m RerankModelSpec) URLFor(filename string) string {
	return fmt.Sprintf("https://huggingface.co/%s/resolve/%s/%s", m.Repo, m.Revision, filename)
}

var knownRerankModels = []RerankModelSpec{
	{
		Name:     "all-MiniLM-L6-v2",
		Repo:     "sentence-transformers/all-MiniLM-L6-v2",
		Revision: "c9745ed1d9f207416be6d2e6f8de32d1f16199bf",
		Dim:      384,
		Files: []FileSpec{
			{Name: "config.json", Size: 612, SHA256: "953f9c0d463486b10a6871cc2fd59f223b2c70184f49815e7efbcab5d8908b41"},
			{Name: "tokenizer.json", Size: 466247, SHA256: "be50c3628f2bf5bb5e3a7f17b1f74611b2561a3a27eeab05e5aa30f411572037"},
			{Name: "vocab.txt", Size: 231508, SHA256: "07eced375cec144d27c900241f3e339478dec958f92fddbc551f295c992038a3"},
			{Name: "tokenizer_config.json", Size: 350, SHA256: "acb92710be75be2f51290988be24856e9bd6282a9121e9b9371451092a6a6627"},
			{Name: "model.safetensors", Size: 90868376, SHA256: "53aa51172d142c89d9012cce15ae4d6cc0ca6895895114379cacb4fab128d9db"},
		},
	},
}

// LookupRerankModelSpec resolves a supported commit-pinned pure-Go rembed reranker model.
func LookupRerankModelSpec(name string) (RerankModelSpec, bool) {
	q := strings.TrimSpace(name)
	if q == "" {
		q = DefaultRerankModelName
	}
	q = strings.TrimPrefix(strings.ToLower(q), "sentence-transformers/")
	for _, m := range knownRerankModels {
		if strings.ToLower(m.Name) == q {
			cp := m
			cp.Files = append([]FileSpec(nil), m.Files...)
			return cp, true
		}
	}
	return RerankModelSpec{}, false
}

// RerankModelDir returns the local cache directory for modelName under modelsDir.
func RerankModelDir(modelsDir, modelName string) string {
	spec, ok := LookupRerankModelSpec(modelName)
	name := strings.TrimSpace(modelName)
	if ok {
		name = spec.Name
	}
	if name == "" {
		name = DefaultRerankModelName
	}
	return filepath.Join(modelsDir, "rembed", name)
}

// VerifyRerankModelFiles verifies that every file in spec exists in dir and matches its pinned SHA-256.
func VerifyRerankModelFiles(dir string, spec RerankModelSpec) error {
	for _, f := range spec.Files {
		p := filepath.Join(dir, f.Name)
		got, err := fileSHA256Hex(p)
		if err != nil {
			return fmt.Errorf("semantic: missing or unreadable rerank file %s: %w", f.Name, err)
		}
		if f.SHA256 != "" && !strings.EqualFold(got, f.SHA256) {
			return fmt.Errorf("semantic: rerank sha256 mismatch for %s: got %s want %s", f.Name, got, f.SHA256)
		}
	}
	return nil
}

// IsRerankModelCached reports whether the commit-pinned rembed model is present and SHA-256 verified on disk.
func IsRerankModelCached(modelsDir, modelName string) (string, bool) {
	spec, ok := LookupRerankModelSpec(modelName)
	if !ok {
		return "", false
	}
	dir := RerankModelDir(modelsDir, spec.Name)
	if err := VerifyRerankModelFiles(dir, spec); err != nil {
		return dir, false
	}
	return dir, true
}

// EnsureRerankModelDownloaded downloads and SHA-256 verifies a pure-Go rembed model into modelsDir.
func EnsureRerankModelDownloaded(ctx context.Context, modelsDir, modelName string, client *http.Client) (string, error) {
	spec, ok := LookupRerankModelSpec(modelName)
	if !ok {
		return "", fmt.Errorf("semantic: unknown rembed rerank model %q", modelName)
	}
	dir := RerankModelDir(modelsDir, spec.Name)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return "", fmt.Errorf("semantic: mkdir %s: %w", dir, err)
	}
	if err := VerifyRerankModelFiles(dir, spec); err == nil {
		return dir, nil
	}
	if client == nil {
		client = core.SafeHTTPClient(core.SafeHTTPOpts{
			Timeout:      5 * time.Minute,
			RequireHTTPS: true,
		})
	}
	for _, f := range spec.Files {
		dst := filepath.Join(dir, f.Name)
		if got, err := fileSHA256Hex(dst); err == nil && (f.SHA256 == "" || strings.EqualFold(got, f.SHA256)) {
			continue
		}
		if err := downloadVerifiedFile(ctx, client, spec.URLFor(f.Name), dst, f); err != nil {
			return "", err
		}
	}
	if err := VerifyRerankModelFiles(dir, spec); err != nil {
		return "", err
	}
	return dir, nil
}

// LoadRembedReranker opens a local rembed model directory with int8 weight quantization for compact RAM
// and wraps it in a Stage-2 MaxSim late-interaction RembedReranker.
func LoadRembedReranker(modelDir string) (*RembedReranker, error) {
	if strings.TrimSpace(modelDir) == "" {
		return nil, errors.New("semantic: empty rembed model directory")
	}
	workers := min(4, max(1, runtime.NumCPU()))
	emb, err := rembed.Load(modelDir, rembed.WithInt8(), rembed.WithWorkers(workers))
	if err != nil {
		return nil, fmt.Errorf("semantic: load rembed %s: %w", modelDir, err)
	}
	return NewRembedReranker(emb), nil
}

type tokenCacheEntry struct {
	textHash [32]byte
	vectors  [][]float32 // L2-normalized non-special token vectors
	touched  int64
}

// RembedReranker performs pure-Go, zero-CGO Stage-2 ColBERT-style MaxSim late-interaction reranking
// over authorized Stage-1 candidates with a bounded in-RAM token cache and strict Forget eviction.
type RembedReranker struct {
	engine        TokenEmbedEngine
	maxCandidates int
	cacheCap      int

	mu      sync.Mutex
	cache   map[VectorKey]*tokenCacheEntry
	clock   int64
	closed  bool
}

// NewRembedReranker constructs a RembedReranker backed by engine.
func NewRembedReranker(engine TokenEmbedEngine) *RembedReranker {
	if engine == nil {
		return nil
	}
	return &RembedReranker{
		engine:        engine,
		maxCandidates: defaultMaxRerankCandidates,
		cacheCap:      defaultRembedCacheCap,
		cache:         make(map[VectorKey]*tokenCacheEntry, 128),
	}
}

// Name returns "rembed".
func (r *RembedReranker) Name() string { return "rembed" }

// IsHealthy reports whether the underlying pure-Go rembed engine is loaded and open.
func (r *RembedReranker) IsHealthy(_ context.Context) bool {
	if r == nil || r.engine == nil {
		return false
	}
	r.mu.Lock()
	closed := r.closed
	r.mu.Unlock()
	return !closed
}

// Evict immediately removes any cached RAM token vectors for (shard, seq) (called on Forget).
func (r *RembedReranker) Evict(shard string, seq int64) {
	if r == nil {
		return
	}
	r.mu.Lock()
	delete(r.cache, VectorKey{Shard: shard, Seq: seq})
	r.mu.Unlock()
}

// Close releases the underlying rembed engine and zeroes the in-RAM token cache.
func (r *RembedReranker) Close() error {
	if r == nil {
		return nil
	}
	r.mu.Lock()
	if r.closed {
		r.mu.Unlock()
		return nil
	}
	r.closed = true
	clear(r.cache)
	eng := r.engine
	r.mu.Unlock()
	if eng != nil {
		return eng.Close()
	}
	return nil
}

// Rerank scores up to top-12 candidates using ColBERT-style MaxSim late interaction over normalized
// token hidden states, honoring timeout cleanly and failing open to Stage-1 RRF on any error/timeout.
func (r *RembedReranker) Rerank(ctx context.Context, query string, cands []RerankCandidate, timeout time.Duration) ([]RerankCandidate, bool) {
	if !r.IsHealthy(ctx) || len(cands) < 2 || strings.TrimSpace(query) == "" {
		return cands, false
	}
	callCtx := ctx
	var cancel context.CancelFunc
	if timeout > 0 {
		callCtx, cancel = context.WithTimeout(ctx, timeout)
		defer cancel()
	}

	limit := min(len(cands), r.maxCandidates)
	head := make([]RerankCandidate, limit)
	copy(head, cands[:limit])

	qToks, err := r.engine.EmbedTokens(callCtx, []string{truncateRunes(query, maxRerankQueryRunes)})
	if err != nil || len(qToks) == 0 {
		return cands, false
	}
	qVecs := normalizeTokenVectors(qToks[0])
	if len(qVecs) == 0 {
		return cands, false
	}

	// Resolve cached candidate token vectors; batch-encode only cache misses in one forward pass.
	docVecs := make([][][]float32, limit)
	var missIdx []int
	var missTexts []string
	var missHashes [][32]byte
	for i := range head {
		preview := truncateRunes(head[i].Text, maxRerankPreviewRunes)
		th := sha256.Sum256([]byte(preview))
		if cached, ok := r.getCachedTokens(head[i].Key, th); ok {
			docVecs[i] = cached
			continue
		}
		missIdx = append(missIdx, i)
		missTexts = append(missTexts, preview)
		missHashes = append(missHashes, th)
	}
	if len(missTexts) > 0 {
		encoded, eErr := r.engine.EmbedTokens(callCtx, missTexts)
		if eErr != nil || len(encoded) != len(missTexts) {
			return cands, false
		}
		for m, idx := range missIdx {
			nv := normalizeTokenVectors(encoded[m])
			docVecs[idx] = nv
			r.putCachedTokens(head[idx].Key, missHashes[m], nv)
		}
	}

	for i := range head {
		ms := computeMaxSim(qVecs, docVecs[i])
		head[i].RerankScore = ms
		head[i].RerankTag = "+rembed"
	}
	sort.SliceStable(head, func(i, j int) bool {
		if head[i].RerankScore != head[j].RerankScore {
			return head[i].RerankScore > head[j].RerankScore
		}
		return head[i].Stage1Score > head[j].Stage1Score
	})

	out := make([]RerankCandidate, 0, len(cands))
	out = append(out, head...)
	out = append(out, cands[limit:]...)
	return out, true
}

func normalizeTokenVectors(te rembed.TokenEmbeddings) [][]float32 {
	if len(te.Vectors) == 0 {
		return nil
	}
	start, end := 0, len(te.Vectors)
	// Strip [CLS] and [SEP] framing tokens when present so MaxSim focuses on content tokens.
	if end >= 3 {
		start = 1
		end--
	}
	out := make([][]float32, 0, end-start)
	for i := start; i < end; i++ {
		if len(te.Vectors[i]) == 0 {
			continue
		}
		cp := make([]float32, len(te.Vectors[i]))
		copy(cp, te.Vectors[i])
		NormalizeL2(cp)
		out = append(out, cp)
	}
	return out
}

// computeMaxSim computes average maximum token-to-token cosine similarity across query tokens.
func computeMaxSim(qVecs, dVecs [][]float32) float64 {
	if len(qVecs) == 0 || len(dVecs) == 0 {
		return 0
	}
	var total float64
	for _, q := range qVecs {
		best := float32(-1.0)
		for _, d := range dVecs {
			sim := DotProduct(q, d)
			if sim > best {
				best = sim
			}
		}
		if best > 0 {
			total += float64(best)
		}
	}
	return total / float64(len(qVecs))
}

func (r *RembedReranker) getCachedTokens(key VectorKey, textHash [32]byte) ([][]float32, bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	ent, ok := r.cache[key]
	if !ok || ent.textHash != textHash {
		return nil, false
	}
	r.clock++
	ent.touched = r.clock
	return ent.vectors, true
}

func (r *RembedReranker) putCachedTokens(key VectorKey, textHash [32]byte, vecs [][]float32) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.closed {
		return
	}
	if len(r.cache) >= r.cacheCap {
		// Evict oldest entry.
		var oldestKey VectorKey
		oldestTick := int64(1<<62 - 1)
		for k, v := range r.cache {
			if v.touched < oldestTick {
				oldestTick = v.touched
				oldestKey = k
			}
		}
		delete(r.cache, oldestKey)
	}
	r.clock++
	r.cache[key] = &tokenCacheEntry{
		textHash: textHash,
		vectors:  vecs,
		touched:  r.clock,
	}
}
