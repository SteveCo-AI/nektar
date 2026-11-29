package semantic

import (
	"context"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/rostamlabs/rembed"
	"github.com/stretchr/testify/require"
)

// fakeTokenEngine maps words to orthogonal unit basis vectors so MaxSim tests are deterministic & offline.
type fakeTokenEngine struct {
	calls atomic.Int64
	delay time.Duration
}

func (f *fakeTokenEngine) Model() string { return "fake-minilm" }
func (f *fakeTokenEngine) Dim() int      { return 6 }
func (f *fakeTokenEngine) Close() error  { return nil }

var wordBasis = map[string]int{
	"redis":    0,
	"stopped":  1,
	"removed":  1,
	"postgres": 2,
	"cache":    3,
	"auth":     4,
	"port":     5,
}

func (f *fakeTokenEngine) EmbedTokens(ctx context.Context, texts []string) ([]rembed.TokenEmbeddings, error) {
	f.calls.Add(1)
	if f.delay > 0 {
		select {
		case <-time.After(f.delay):
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	out := make([]rembed.TokenEmbeddings, len(texts))
	for i, txt := range texts {
		words := strings.Fields(strings.ToLower(txt))
		// Add synthetic [CLS] and [SEP] framing like BERT.
		vecs := make([][]float32, 0, len(words)+2)
		ids := make([]int64, 0, len(words)+2)
		vecs = append(vecs, make([]float32, 6))
		ids = append(ids, 101)
		for _, w := range words {
			w = strings.Trim(w, ".,?!:")
			v := make([]float32, 6)
			if idx, ok := wordBasis[w]; ok {
				v[idx] = 1.0
			} else {
				v[0] = 0.01
			}
			vecs = append(vecs, v)
			ids = append(ids, 1000)
		}
		vecs = append(vecs, make([]float32, 6))
		ids = append(ids, 102)
		out[i] = rembed.TokenEmbeddings{IDs: ids, Vectors: vecs}
	}
	return out, nil
}

func TestRembedMaxSimReranksAndCachesWithForgetEviction(t *testing.T) {
	eng := &fakeTokenEngine{}
	rr := NewRembedReranker(eng)
	require.True(t, rr.IsHealthy(context.Background()))

	cands := []RerankCandidate{
		{Key: VectorKey{Shard: "ops", Seq: 1}, Text: "Redis cache runs on port 6379", Stage1Score: 0.9},
		{Key: VectorKey{Shard: "ops", Seq: 2}, Text: "We stopped using Redis and migrated to Postgres", Stage1Score: 0.5},
	}

	out, ok := rr.Rerank(context.Background(), "why stopped redis postgres", cands, time.Second)
	require.True(t, ok)
	require.Equal(t, int64(2), out[0].Key.Seq, "MaxSim must promote exact multi-token match over higher Stage-1 score")
	require.Equal(t, "+rembed", out[0].RerankTag)
	require.Greater(t, out[0].RerankScore, out[1].RerankScore)

	// Second call should hit RAM token cache for both documents (only 1 EmbedTokens call for query!).
	before := eng.calls.Load()
	out2, ok := rr.Rerank(context.Background(), "why stopped redis postgres", cands, time.Second)
	require.True(t, ok)
	require.Equal(t, int64(2), out2[0].Key.Seq)
	require.Equal(t, before+1, eng.calls.Load(), "cached doc token vectors must avoid re-encoding")

	// Evict on Forget forces re-encode on next call.
	rr.Evict("ops", 2)
	beforeEvict := eng.calls.Load()
	_, ok = rr.Rerank(context.Background(), "why stopped redis postgres", cands, time.Second)
	require.True(t, ok)
	require.Equal(t, beforeEvict+2, eng.calls.Load(), "evicted doc must re-encode cleanly")
}

func TestRembedTimeoutFailsOpenAndChainedPrecedence(t *testing.T) {
	slow := NewRembedReranker(&fakeTokenEngine{delay: 200 * time.Millisecond})
	cands := []RerankCandidate{
		{Key: VectorKey{Shard: "ops", Seq: 1}, Text: "first candidate", Stage1Score: 0.9},
		{Key: VectorKey{Shard: "ops", Seq: 2}, Text: "second candidate", Stage1Score: 0.5},
	}
	out, ok := slow.Rerank(context.Background(), "second", cands, 20*time.Millisecond)
	require.False(t, ok, "timeout must fail open cleanly to Stage-1 RRF")
	require.Equal(t, int64(1), out[0].Key.Seq)

	// ChainedReranker skips slow/unhealthy primary and succeeds on healthy pure-Go rembed fallback.
	fast := NewRembedReranker(&fakeTokenEngine{})
	chain := NewChainedReranker(slow, fast)
	outChain, ok := chain.Rerank(context.Background(), "stopped redis postgres", []RerankCandidate{
		{Key: VectorKey{Shard: "ops", Seq: 1}, Text: "auth port", Stage1Score: 0.9},
		{Key: VectorKey{Shard: "ops", Seq: 2}, Text: "stopped redis postgres", Stage1Score: 0.4},
	}, 30*time.Millisecond)
	require.True(t, ok)
	require.Equal(t, int64(2), outChain[0].Key.Seq)
	require.Equal(t, "+rembed", outChain[0].RerankTag)
}
