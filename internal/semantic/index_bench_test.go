package semantic

import (
	"fmt"
	"math/rand/v2"
	"testing"
)

func BenchmarkHNSWIndex_QueryLatency(b *testing.B) {
	const dim = 256 // matches potion-base-8M default embedding dimension
	sizes := []int{10_000, 50_000, 100_000}

	for _, n := range sizes {
		b.Run(fmt.Sprintf("vectors=%d/dim=%d", n, dim), func(b *testing.B) {
			rng := rand.New(rand.NewPCG(42, uint64(n)))
			idx := NewHNSWIndex()
			vec := make([]float32, dim)
			for i := 1; i <= n; i++ {
				for d := range dim {
					vec[d] = rng.Float32()*2 - 1
				}
				NormalizeL2(vec)
				idx.Upsert("bench", int64(i), 0, vec)
			}
			query := make([]float32, dim)
			for d := range dim {
				query[d] = rng.Float32()*2 - 1
			}
			NormalizeL2(query)

			b.ResetTimer()
			for b.Loop() {
				hits := idx.Search("bench", 0, query, 20)
				if len(hits) == 0 {
					b.Fatal("expected hits")
				}
			}
		})
	}
}
