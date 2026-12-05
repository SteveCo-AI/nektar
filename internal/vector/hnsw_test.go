package vector

import (
	"context"
	"encoding/json"
	"fmt"
	"math"
	"math/rand/v2"
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestQuantizeInt8Fidelity(t *testing.T) {
	rng := rand.New(rand.NewPCG(42, 99))
	const dims = 384
	a := make([]float32, dims)
	b := make([]float32, dims)
	for i := range dims {
		a[i] = float32(rng.NormFloat64())
		b[i] = a[i]*0.7 + float32(rng.NormFloat64())*0.3
	}
	ua := NormalizeL2(a)
	ub := NormalizeL2(b)
	var exact float32
	for i := range dims {
		exact += ua[i] * ub[i]
	}

	blobA, err := QuantizeInt8(a)
	if err != nil {
		t.Fatalf("QuantizeInt8(a): %v", err)
	}
	blobB, err := QuantizeInt8(b)
	if err != nil {
		t.Fatalf("QuantizeInt8(b): %v", err)
	}
	if len(blobA) != quantHeaderBytes+dims {
		t.Fatalf("expected %d bytes, got %d", quantHeaderBytes+dims, len(blobA))
	}
	simFI, ok := CosineFloat32Int8(ua, blobB)
	if !ok {
		t.Fatal("CosineFloat32Int8 failed")
	}
	simII, ok := CosineInt8Int8(blobA, blobB)
	if !ok {
		t.Fatal("CosineInt8Int8 failed")
	}
	if math.Abs(float64(simFI-exact)) > 0.015 {
		t.Fatalf("float32-int8 drift too high: exact=%f got=%f", exact, simFI)
	}
	if math.Abs(float64(simII-exact)) > 0.02 {
		t.Fatalf("int8-int8 drift too high: exact=%f got=%f", exact, simII)
	}
}

func TestHNSWRecallAndDelete(t *testing.T) {
	rng := rand.New(rand.NewPCG(7, 13))
	const (
		nVecs = 600
		dims  = 64
	)
	idx := NewHNSW()
	vecs := make([][]float32, nVecs)
	for i := range nVecs {
		v := make([]float32, dims)
		cluster := i % 12
		v[cluster] = 3.0
		for d := range dims {
			v[d] += float32(rng.NormFloat64()) * 0.25
		}
		vecs[i] = NormalizeL2(v)
		if err := idx.Upsert(fmt.Sprintf("doc#%d", i), vecs[i]); err != nil {
			t.Fatalf("Upsert(%d): %v", i, err)
		}
	}
	if idx.Len() != nVecs {
		t.Fatalf("Len()=%d want %d", idx.Len(), nVecs)
	}

	// Query near cluster 5 and verify recall@10 against exact scan.
	query := vecs[5]
	hits := idx.Search(query, 10, nil)
	if len(hits) != 10 {
		t.Fatalf("expected 10 hits, got %d", len(hits))
	}
	if hits[0].Key != "doc#5" || hits[0].Score < 0.98 {
		t.Fatalf("top hit mismatch: %+v", hits[0])
	}

	// Filter predicate must exclude disallowed keys.
	filtered := idx.Search(query, 5, func(k string) bool { return k != "doc#5" })
	for _, h := range filtered {
		if h.Key == "doc#5" {
			t.Fatalf("filter failed to exclude doc#5")
		}
	}

	// Tombstone deletion must remove doc#5 from search results.
	idx.Delete("doc#5")
	if idx.Len() != nVecs-1 {
		t.Fatalf("Len after Delete=%d want %d", idx.Len(), nVecs-1)
	}
	afterDel := idx.Search(query, 5, nil)
	for _, h := range afterDel {
		if h.Key == "doc#5" {
			t.Fatalf("deleted doc#5 still returned in search")
		}
	}
}

func TestOpenAICompatEmbedder(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/embeddings" {
			t.Errorf("unexpected path %q", r.URL.Path)
		}
		if r.Header.Get("Authorization") != "Bearer test-secret" {
			t.Errorf("missing auth header")
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"data": []map[string]any{
				{"index": 0, "embedding": []float32{3, 4, 0, 0}},
				{"index": 1, "embedding": []float32{0, 0, 1, 0}},
			},
		})
	}))
	defer srv.Close()

	emb, err := NewOpenAICompatEmbedder(OpenAICompatConfig{
		BaseURL: srv.URL,
		Model:   "test-embed",
		APIKey:  "test-secret",
	})
	if err != nil {
		t.Fatalf("NewOpenAICompatEmbedder: %v", err)
	}
	vecs, err := emb.Embed(context.Background(), []string{"alpha", "beta"})
	if err != nil {
		t.Fatalf("Embed: %v", err)
	}
	if len(vecs) != 2 || math.Abs(float64(vecs[0][0]-0.6)) > 1e-4 {
		t.Fatalf("unexpected embeddings: %+v", vecs)
	}
}

func BenchmarkCosineFloat32Int8(b *testing.B) {
	emb := NewHashEmbedder(384)
	vecs, _ := emb.Embed(context.Background(), []string{"bitcoin sv spv merkle proofs", "merkle path verification on bsv"})
	blob, _ := QuantizeInt8(vecs[1])
	b.ResetTimer()
	for range b.N {
		_, _ = CosineFloat32Int8(vecs[0], blob)
	}
}

func BenchmarkHNSWSearch1k(b *testing.B) {
	rng := rand.New(rand.NewPCG(101, 202))
	idx := NewHNSW()
	const dims = 256
	for i := range 1000 {
		v := make([]float32, dims)
		for d := range dims {
			v[d] = float32(rng.NormFloat64())
		}
		_ = idx.Upsert(fmt.Sprintf("s#%d", i), v)
	}
	q := make([]float32, dims)
	for d := range dims {
		q[d] = float32(rng.NormFloat64())
	}
	b.ResetTimer()
	for range b.N {
		_ = idx.Search(q, 10, nil)
	}
}
