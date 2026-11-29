package semantic

import (
	"context"
	"errors"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"strings"
	"sync"

	potion "github.com/trengrj/go-potion"
)

// potionEnvMu serializes GO_POTION_HOME scoping around potion.New so concurrent loaders
// (and parallel tests) never race on process environment state.
var potionEnvMu sync.Mutex

// Model2VecEmbedder wraps pure-Go github.com/trengrj/go-potion (zero CGO, AVX2/NEON SIMD,
// Unix mmap, WordPiece + Unigram tokenizers) behind Nektar's verified Embedder interface.
type Model2VecEmbedder struct {
	mu      sync.RWMutex
	modelID string
	spec    ModelSpec
	dim     int
	p       *potion.Potion
	closed  bool
}

// LoadModel2Vec loads an already-cached, SHA-256-verified Model2Vec model from baseDir via go-potion.
// baseDir is the parent models directory (e.g. ~/.nektar/models) containing <PotionModel>/model.safetensors
// and <PotionModel>/tokenizer.json. Never performs unverified network downloads.
func LoadModel2Vec(ctx context.Context, baseDir, modelName string) (*Model2VecEmbedder, error) {
	return loadModel2VecInternal(ctx, baseDir, modelName, true)
}

// LoadModel2VecFromCustomDir loads a Model2Vec model from a user-supplied local directory
// (supporting either <customDir>/<PotionModel>/... or <customDir>/{model.safetensors,tokenizer.json}).
// Used for air-gapped NEKTAR_EMBED_MODEL_DIR overrides and synthetic offline tests.
func LoadModel2VecFromCustomDir(ctx context.Context, dir, modelName string) (*Model2VecEmbedder, error) {
	spec, ok := LookupModelSpec(modelName)
	if !ok {
		return nil, fmt.Errorf("semantic: unknown Model2Vec model %q", modelName)
	}
	// If dir itself holds model.safetensors + tokenizer.json, check whether its parent already
	// matches <PotionModel> or stage via a direct layout check.
	if fileExists(filepath.Join(dir, "model.safetensors")) && fileExists(filepath.Join(dir, "tokenizer.json")) {
		if filepath.Base(filepath.Clean(dir)) == string(spec.PotionModel) {
			return loadModel2VecInternal(ctx, filepath.Dir(filepath.Clean(dir)), spec.Name, false)
		}
		return nil, fmt.Errorf("semantic: custom model directory %q must be named %q (or contain a %q subdirectory)",
			dir, spec.PotionModel, spec.PotionModel)
	}
	return loadModel2VecInternal(ctx, dir, spec.Name, false)
}

func loadModel2VecInternal(ctx context.Context, baseDir, modelName string, verifyPinned bool) (*Model2VecEmbedder, error) {
	spec, ok := LookupModelSpec(modelName)
	if !ok {
		return nil, fmt.Errorf("semantic: unknown Model2Vec model %q", modelName)
	}
	dir := ModelDir(baseDir, spec.Name)
	if verifyPinned {
		if err := VerifyModelFiles(dir, spec); err != nil {
			return nil, err
		}
	} else {
		for _, f := range spec.Files {
			if !fileExists(filepath.Join(dir, f.Name)) {
				return nil, fmt.Errorf("semantic: missing %s in %s", f.Name, dir)
			}
		}
	}

	p, err := openPotionLocked(ctx, baseDir, spec.PotionModel)
	if err != nil {
		return nil, fmt.Errorf("semantic: load go-potion %s: %w", spec.Name, err)
	}
	return &Model2VecEmbedder{
		modelID: ProviderModel2Vec + ":" + spec.Name,
		spec:    spec,
		dim:     p.Dimensions(),
		p:       p,
	}, nil
}

func openPotionLocked(ctx context.Context, baseDir string, model potion.Model) (*potion.Potion, error) {
	potionEnvMu.Lock()
	defer potionEnvMu.Unlock()

	prev, hadPrev := os.LookupEnv("GO_POTION_HOME")
	_ = os.Setenv("GO_POTION_HOME", baseDir)
	defer func() {
		if hadPrev {
			_ = os.Setenv("GO_POTION_HOME", prev)
		} else {
			_ = os.Unsetenv("GO_POTION_HOME")
		}
	}()
	return potion.New(ctx, model)
}

func fileExists(path string) bool {
	st, err := os.Stat(path)
	return err == nil && !st.IsDir()
}

func (m *Model2VecEmbedder) ModelID() string     { return m.modelID }
func (m *Model2VecEmbedder) Dim() int            { return m.dim }
func (m *Model2VecEmbedder) IsLocal() bool       { return true }
func (m *Model2VecEmbedder) AllowsPrivate() bool { return true }

// Close releases any memory-mapped weight pages held by go-potion.
func (m *Model2VecEmbedder) Close() error {
	if m == nil {
		return nil
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.closed {
		return nil
	}
	m.closed = true
	if m.p != nil {
		return m.p.Close()
	}
	return nil
}

// Embed encodes text into a unit L2-normalized float32 vector via pure-Go go-potion SIMD inference.
func (m *Model2VecEmbedder) Embed(ctx context.Context, text string) ([]float32, error) {
	if ctx != nil && ctx.Err() != nil {
		return nil, ctx.Err()
	}
	m.mu.RLock()
	defer m.mu.RUnlock()
	if m.closed || m.p == nil {
		return nil, errors.New("semantic: model2vec embedder is closed")
	}
	if strings.TrimSpace(text) == "" {
		return make([]float32, m.dim), nil
	}
	vec, err := m.p.Encode(text)
	if err != nil {
		return nil, fmt.Errorf("semantic: encode: %w", err)
	}
	return sanitizeNormalizedVector(vec, m.dim), nil
}

// EmbedBatch encodes a slice of texts in parallel across GOMAXPROCS via go-potion's EncodeMany.
func (m *Model2VecEmbedder) EmbedBatch(ctx context.Context, texts []string) ([][]float32, error) {
	if ctx != nil && ctx.Err() != nil {
		return nil, ctx.Err()
	}
	if len(texts) == 0 {
		return nil, nil
	}
	m.mu.RLock()
	defer m.mu.RUnlock()
	if m.closed || m.p == nil {
		return nil, errors.New("semantic: model2vec embedder is closed")
	}
	vecs, err := m.p.EncodeMany(texts)
	if err != nil {
		return nil, fmt.Errorf("semantic: encode batch: %w", err)
	}
	out := make([][]float32, len(vecs))
	for i, v := range vecs {
		out[i] = sanitizeNormalizedVector(v, m.dim)
	}
	return out, nil
}

// sanitizeNormalizedVector guards against zero-norm NaN outputs (e.g. when a synthetic/all-zero token row is pooled).
func sanitizeNormalizedVector(vec []float32, dim int) []float32 {
	if len(vec) != dim {
		return make([]float32, dim)
	}
	for _, v := range vec {
		if math.IsNaN(float64(v)) || math.IsInf(float64(v), 0) {
			return make([]float32, dim)
		}
	}
	return vec
}
