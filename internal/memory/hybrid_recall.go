package memory

import (
	"context"
	"math"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/kryptokrates/nektar/internal/store"
	"github.com/kryptokrates/nektar/internal/vector"
)

const (
	rrfConstantK        = 60.0
	rrfWeightLexical    = 1.0
	rrfWeightSemantic   = 1.0
	rrfWeightGraph      = 0.75
	rrfSubstringBonus   = 0.004
	minSemanticCosine   = 0.08
	embedWriteTimeout   = 5 * time.Second
	embedQueryTimeout   = 3 * time.Second
)

func fragVectorKey(shard string, seq int64) string {
	return shard + "\x00" + strconv.FormatInt(seq, 10)
}

func parseFragVectorKey(key string) (store.FragmentCoord, bool) {
	idx := strings.LastIndexByte(key, 0)
	if idx <= 0 || idx+1 >= len(key) {
		return store.FragmentCoord{}, false
	}
	seq, err := strconv.ParseInt(key[idx+1:], 10, 64)
	if err != nil || seq <= 0 {
		return store.FragmentCoord{}, false
	}
	return store.FragmentCoord{Shard: key[:idx], Seq: seq}, true
}

func composeEmbeddingText(path, class, text string) string {
	var b strings.Builder
	if p := strings.TrimSpace(path); p != "" {
		b.WriteString(p)
		b.WriteByte('\n')
	}
	if c := strings.TrimSpace(class); c != "" && !strings.EqualFold(c, "general") {
		b.WriteString(c)
		b.WriteByte('\n')
	}
	b.WriteString(text)
	return b.String()
}

// SetHybridEmbedder attaches or replaces the pluggable semantic embedding provider (nil disables vector search).
func (s *Service) SetHybridEmbedder(emb vector.Embedder) {
	s.vecMu.Lock()
	defer s.vecMu.Unlock()
	s.hybridEmbedder = emb
	s.vecIndex = nil
	s.vecLoaded = false
	s.vecModelID = ""
}

// HybridEmbedder returns the currently configured semantic embedder (nil when offline/unconfigured).
func (s *Service) HybridEmbedder() vector.Embedder {
	s.vecMu.RLock()
	defer s.vecMu.RUnlock()
	return s.hybridEmbedder
}

func (s *Service) ensureVectorIndex() (*vector.HNSW, vector.Embedder) {
	s.vecMu.RLock()
	emb := s.hybridEmbedder
	if emb == nil {
		s.vecMu.RUnlock()
		return nil, nil
	}
	if s.vecLoaded && s.vecIndex != nil && s.vecModelID == emb.ModelID() {
		idx := s.vecIndex
		s.vecMu.RUnlock()
		return idx, emb
	}
	s.vecMu.RUnlock()

	s.vecMu.Lock()
	defer s.vecMu.Unlock()
	emb = s.hybridEmbedder
	if emb == nil {
		return nil, nil
	}
	modelID := emb.ModelID()
	if s.vecLoaded && s.vecIndex != nil && s.vecModelID == modelID {
		return s.vecIndex, emb
	}
	idx := vector.NewHNSW()
	if s.db != nil {
		if rows, err := s.db.ListFragmentEmbeddings(modelID, ""); err == nil {
			for _, row := range rows {
				_ = idx.UpsertBlob(fragVectorKey(row.Shard, row.Seq), row.VecBlob)
			}
		}
	}
	s.vecIndex = idx
	s.vecModelID = modelID
	s.vecLoaded = true
	return idx, emb
}

// indexFragmentEmbeddingBestEffort computes, int8-quantizes, persists, and indexes an embedding
// strictly for non-encrypted, non-system fragments. Never fails Remember when the embedder is offline.
func (s *Service) indexFragmentEmbeddingBestEffort(ctx context.Context, rec store.FragmentRecord, plainText string) {
	if s == nil || s.db == nil || rec.Forgotten || rec.BorgGroup != "" || rec.LatticeEpoch > 0 || IsSystemShard(rec.Shard) {
		return
	}
	if strings.TrimSpace(plainText) == "" {
		return
	}
	idx, emb := s.ensureVectorIndex()
	if emb == nil || idx == nil {
		return
	}
	eCtx, cancel := context.WithTimeout(ctx, embedWriteTimeout)
	defer cancel()
	vecs, err := emb.Embed(eCtx, []string{composeEmbeddingText(rec.Path, rec.Class, plainText)})
	if err != nil || len(vecs) == 0 || len(vecs[0]) == 0 {
		return
	}
	blob, err := vector.QuantizeInt8(vecs[0])
	if err != nil {
		return
	}
	if err := s.db.SaveFragmentEmbedding(store.FragmentEmbeddingRow{
		Shard:     rec.Shard,
		Seq:       rec.Seq,
		ModelID:   emb.ModelID(),
		Dims:      len(vecs[0]),
		VecBlob:   blob,
		UpdatedAt: time.Now().Unix(),
	}); err != nil {
		return
	}
	_ = idx.UpsertBlob(fragVectorKey(rec.Shard, rec.Seq), blob)
}

func (s *Service) evictFragmentVector(shard string, seq int64) {
	s.vecMu.RLock()
	idx := s.vecIndex
	s.vecMu.RUnlock()
	if idx != nil {
		idx.Delete(fragVectorKey(shard, seq))
	}
}

func (s *Service) searchVectorCandidates(
	ctx context.Context,
	shard string,
	allowedShards map[string]bool,
	query string,
	limit int,
) (map[store.FragmentCoord]int, map[store.FragmentCoord]float64) {
	idx, emb := s.ensureVectorIndex()
	if emb == nil || idx == nil || idx.Len() == 0 || strings.TrimSpace(query) == "" {
		return nil, nil
	}
	eCtx, cancel := context.WithTimeout(ctx, embedQueryTimeout)
	defer cancel()
	vecs, err := emb.Embed(eCtx, []string{query})
	if err != nil || len(vecs) == 0 || len(vecs[0]) == 0 {
		return nil, nil
	}
	var allowFn func(string) bool
	if shard != "" {
		prefix := shard + "\x00"
		allowFn = func(k string) bool { return strings.HasPrefix(k, prefix) }
	} else if len(allowedShards) > 0 {
		allowFn = func(k string) bool {
			c, ok := parseFragVectorKey(k)
			return ok && allowedShards[c.Shard]
		}
	}
	hits := idx.Search(vecs[0], limit, allowFn)
	if len(hits) == 0 {
		return nil, nil
	}
	ranks := make(map[store.FragmentCoord]int, len(hits))
	sims := make(map[store.FragmentCoord]float64, len(hits))
	rank := 0
	for _, h := range hits {
		if h.Score < minSemanticCosine {
			continue
		}
		coord, ok := parseFragVectorKey(h.Key)
		if !ok {
			continue
		}
		ranks[coord] = rank
		sims[coord] = float64(h.Score)
		rank++
	}
	return ranks, sims
}

func (s *Service) searchGraphCandidates(
	shard string,
	allowedShards map[string]bool,
	query string,
	seedCoords []store.FragmentCoord,
	limit int,
) map[store.FragmentCoord]int {
	if s == nil || s.db == nil {
		return nil
	}
	seeds := ExtractQueryEntities(query)
	if len(seedCoords) > 0 {
		if extra, err := s.db.EntitiesForFragments(seedCoords, 16); err == nil && len(extra) > 0 {
			seeds = append(seeds, extra...)
		}
	}
	if len(seeds) == 0 {
		return nil
	}
	ghits, err := s.db.TraverseMemoryEdges(shard, seeds, 2, limit)
	if err != nil || len(ghits) == 0 {
		return nil
	}
	ranks := make(map[store.FragmentCoord]int, len(ghits))
	rank := 0
	for _, gh := range ghits {
		if shard == "" && len(allowedShards) > 0 && !allowedShards[gh.Shard] {
			continue
		}
		ranks[store.FragmentCoord{Shard: gh.Shard, Seq: gh.Seq}] = rank
		rank++
	}
	return ranks
}

type rrfFusionInput struct {
	coords                []store.FragmentCoord
	lexRanks              map[store.FragmentCoord]int
	vecRanks              map[store.FragmentCoord]int
	graphRanks            map[store.FragmentCoord]int
	subHits               map[store.FragmentCoord]bool
	external              map[store.FragmentCoord]bool
	applyExternalDiscount bool
}

type rrfFusedScore struct {
	Coord     store.FragmentCoord
	Score     float64
	MatchMode string
}

// fuseHybridRRF combines Lexical (BM25/FTS5), Semantic (HNSW cosine), and Graph (1/2-hop proximity)
// rankings via Reciprocal Rank Fusion (k=60), applying an optional -15% external OriginTier discount.
func fuseHybridRRF(in rrfFusionInput) []rrfFusedScore {
	out := make([]rrfFusedScore, 0, len(in.coords))
	seen := make(map[store.FragmentCoord]struct{}, len(in.coords))
	for _, c := range in.coords {
		if _, dup := seen[c]; dup {
			continue
		}
		seen[c] = struct{}{}

		var score float64
		var signals int
		lexRank, hasLex := in.lexRanks[c]
		vecRank, hasVec := in.vecRanks[c]
		graphRank, hasGraph := in.graphRanks[c]

		if hasLex {
			score += rrfWeightLexical / (rrfConstantK + float64(lexRank+1))
			signals++
		}
		if hasVec {
			score += rrfWeightSemantic / (rrfConstantK + float64(vecRank+1))
			signals++
		}
		if hasGraph {
			score += rrfWeightGraph / (rrfConstantK + float64(graphRank+1))
			signals++
		}
		if in.subHits[c] {
			score += rrfSubstringBonus
			if !hasLex {
				hasLex = true
				signals++
			}
		}
		if score <= 0 {
			continue
		}
		if in.applyExternalDiscount && in.external[c] {
			score *= 0.85
		}
		mode := "keyword"
		switch {
		case signals >= 2:
			mode = "hybrid"
		case hasVec && !hasLex && !hasGraph:
			mode = "semantic"
		case hasGraph && !hasLex && !hasVec:
			mode = "graph"
		}
		out = append(out, rrfFusedScore{
			Coord:     c,
			Score:     score,
			MatchMode: mode,
		})
	}
	sort.SliceStable(out, func(i, j int) bool {
		if math.Abs(out[i].Score-out[j].Score) > 1e-12 {
			return out[i].Score > out[j].Score
		}
		if out[i].Coord.Shard != out[j].Coord.Shard {
			return out[i].Coord.Shard < out[j].Coord.Shard
		}
		return out[i].Coord.Seq > out[j].Coord.Seq
	})
	return out
}

func buildLexicalRankMap(
	coords []store.FragmentCoord,
	bm25Scores []float64,
	ftsRank map[store.FragmentCoord]int,
) map[store.FragmentCoord]int {
	type lexItem struct {
		coord store.FragmentCoord
		score float64
	}
	var items []lexItem
	for i, c := range coords {
		sc := bm25Scores[i]
		if r, ok := ftsRank[c]; ok {
			sc += 1.0 / (rrfConstantK + float64(r+1))
		}
		if sc > 0 {
			items = append(items, lexItem{coord: c, score: sc})
		}
	}
	sort.SliceStable(items, func(i, j int) bool {
		if math.Abs(items[i].score-items[j].score) > 1e-12 {
			return items[i].score > items[j].score
		}
		if items[i].coord.Shard != items[j].coord.Shard {
			return items[i].coord.Shard < items[j].coord.Shard
		}
		return items[i].coord.Seq > items[j].coord.Seq
	})
	ranks := make(map[store.FragmentCoord]int, len(items))
	for idx, it := range items {
		ranks[it.coord] = idx
	}
	return ranks
}
