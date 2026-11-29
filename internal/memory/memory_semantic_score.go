package memory

import (
	"context"
	"math"
	"sort"
	"strings"

	"github.com/kryptokrates/nektar/internal/semantic"
)

func (s *Service) activeEmbedder() semantic.Embedder {
	if s == nil {
		return nil
	}
	s.semMu.RLock()
	sr := s.sem
	s.semMu.RUnlock()
	if sr == nil {
		return nil
	}
	sr.mu.RLock()
	emb := sr.embedder
	sr.mu.RUnlock()
	return emb
}

// CosineSimilarities embeds query and all non-empty candidates in a single batched call using
// the already-loaded local embedder (zero extra RAM, zero SQLite/HNSW writes) and returns
// per-candidate cosine similarities in [-1, 1]. Returns (nil, false) when no embedder is ready.
func (s *Service) CosineSimilarities(ctx context.Context, query string, candidates []string) ([]float32, bool) {
	q := strings.TrimSpace(query)
	if q == "" || len(candidates) == 0 {
		return nil, false
	}
	emb := s.activeEmbedder()
	if emb == nil {
		return nil, false
	}

	batch := make([]string, 1, len(candidates)+1)
	batch[0] = q
	indices := make([]int, 0, len(candidates))
	for i, c := range candidates {
		if trimmed := strings.TrimSpace(c); trimmed != "" {
			batch = append(batch, trimmed)
			indices = append(indices, i)
		}
	}
	if len(indices) == 0 {
		return make([]float32, len(candidates)), true
	}

	vecs, err := emb.EmbedBatch(ctx, batch)
	if err != nil || len(vecs) != len(batch) || len(vecs[0]) == 0 {
		return nil, false
	}
	qVec := vecs[0]
	sims := make([]float32, len(candidates))
	for pos, origIdx := range indices {
		sim := semantic.DotProduct(qVec, vecs[pos+1])
		if math.IsNaN(float64(sim)) || math.IsInf(float64(sim), 0) {
			sim = 0
		}
		if sim > 1 {
			sim = 1
		} else if sim < -1 {
			sim = -1
		}
		sims[origIdx] = sim
	}
	return sims, true
}

// ScoreTextsAgainstQueryBP scores candidate text snippets against query into [0..10000] integer
// basis points by fusing local Model2Vec cosine similarity (floored at MinSemanticScore=0.25)
// with pure-Go Okapi BM25 via Reciprocal Rank Fusion. Reuses the already-loaded embedder with
// zero extra RAM and gracefully falls back to BM25-only scoring if no embedder is ready.
func (s *Service) ScoreTextsAgainstQueryBP(ctx context.Context, query string, docs []string) ([]int64, bool) {
	q := strings.TrimSpace(query)
	if q == "" || len(docs) == 0 {
		return nil, false
	}

	sims, usedVec := s.CosineSimilarities(ctx, q, docs)
	var vecRanks map[semantic.VectorKey]int
	var vecStrengthBP []int64
	if usedVec {
		vecRanks, vecStrengthBP = rankAndCalibrateCosineBP(sims)
	}

	textDocs := make([]semantic.TextDoc, 0, len(docs))
	for i, d := range docs {
		if trimmed := strings.TrimSpace(d); trimmed != "" {
			textDocs = append(textDocs, semantic.TextDoc{
				Key:  semantic.VectorKey{Shard: "doc", Seq: int64(i + 1)},
				Text: trimmed,
			})
		}
	}
	kwRanks := semantic.ScoreInMemoryBM25(q, textDocs)
	fused := semantic.FuseRRF(kwRanks, vecRanks, semantic.DefaultRRFK)
	if len(fused) == 0 {
		return make([]int64, len(docs)), usedVec
	}

	scores := make([]int64, len(docs))
	maxHybridRRF := 2.0 / (semantic.DefaultRRFK + 1.0)
	maxSingleRRF := 1.0 / (semantic.DefaultRRFK + 1.0)
	for _, entry := range fused {
		idx := int(entry.Key.Seq - 1)
		if idx < 0 || idx >= len(scores) {
			continue
		}
		scores[idx] = computeFusedTextBP(entry, vecStrengthBP, idx, usedVec, maxHybridRRF, maxSingleRRF)
	}
	return scores, usedVec
}

func rankAndCalibrateCosineBP(sims []float32) (map[semantic.VectorKey]int, []int64) {
	type vecCand struct {
		idx int
		sim float32
	}
	strengthBP := make([]int64, len(sims))
	var qualifying []vecCand
	const denom = float64(1.0 - MinSemanticScore)
	for i, sim := range sims {
		if sim < MinSemanticScore {
			continue
		}
		qualifying = append(qualifying, vecCand{idx: i, sim: sim})
		norm := (float64(sim) - float64(MinSemanticScore)) / denom
		strengthBP[i] = clampBP(int64(math.Round(norm * 10000.0)))
	}
	if len(qualifying) == 0 {
		return nil, strengthBP
	}
	sort.Slice(qualifying, func(i, j int) bool {
		if qualifying[i].sim != qualifying[j].sim {
			return qualifying[i].sim > qualifying[j].sim
		}
		return qualifying[i].idx < qualifying[j].idx
	})
	ranks := make(map[semantic.VectorKey]int, len(qualifying))
	for rank, c := range qualifying {
		ranks[semantic.VectorKey{Shard: "doc", Seq: int64(c.idx + 1)}] = rank
	}
	return ranks, strengthBP
}

func computeFusedTextBP(entry semantic.ScoredKey, vecStrengthBP []int64, idx int, usedVec bool, maxHybridRRF, maxSingleRRF float64) int64 {
	if usedVec {
		rrfBP := clampBP(int64(math.Round((entry.Score / maxHybridRRF) * 10000.0)))
		if entry.HasVector {
			return clampBP((vecStrengthBP[idx]*70 + rrfBP*30) / 100)
		}
		// Exact keyword-only hit whose vector stayed below MinSemanticScore: modest capped rescue.
		return min(clampBP((rrfBP*50)/100), 3500)
	}
	bm25BP := clampBP(int64(math.Round((entry.Score / maxSingleRRF) * 10000.0)))
	return clampBP((bm25BP * 75) / 100)
}

func clampBP(v int64) int64 {
	if v < 0 {
		return 0
	}
	if v > 10000 {
		return 10000
	}
	return v
}
