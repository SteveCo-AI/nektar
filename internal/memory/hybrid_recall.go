package memory

import (
	"context"
	"encoding/binary"
	"fmt"
	"math"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/kryptokrates/nektar/internal/store"
	"github.com/kryptokrates/nektar/internal/vector"
)

const (
	rrfConstantK            = 60.0
	rrfWeightLexical        = 1.0
	rrfWeightSemantic       = 1.25
	rrfWeightGraph          = 0.75
	rrfSubstringBonus       = 0.004
	minSemanticCosine       = 0.08
	minNeuralCosine         = 0.33
	embedWriteTimeout       = 15 * time.Second
	embedQueryTimeout       = 12 * time.Second
	privateVecRetryInterval = 5 * time.Second
)

// sealedVecMagic prefixes AES-256-GCM encrypted int8 vectors stored in fragment_embeddings
// for private/CLKA/Borg fragments (decrypted solely into RAM HNSW via chain.Port.DecryptAtRest).
var (
	sealedVecMagic   = [4]byte{'V', 'E', 1, 0}
	sealedVecMagicV2 = [4]byte{'V', 'E', 2, 0}
)

func isSealedVecBlob(b []byte) bool {
	if len(b) <= 4 {
		return false
	}
	return (b[0] == sealedVecMagic[0] && b[1] == sealedVecMagic[1] && b[2] == sealedVecMagic[2] && b[3] == sealedVecMagic[3]) ||
		(b[0] == sealedVecMagicV2[0] && b[1] == sealedVecMagicV2[1] && b[2] == sealedVecMagicV2[2] && b[3] == sealedVecMagicV2[3])
}

func isNeuralModelID(modelID string) bool {
	return modelID != "" && !strings.HasPrefix(modelID, "nektar-hash-")
}

func normVecDomain(class string) string {
	c := strings.ToLower(strings.TrimSpace(class))
	if c == "" {
		return "general"
	}
	return c
}

func (s *Service) sealVectorBlobForStorage(ctx context.Context, rec store.FragmentRecord, isPrivate bool, plainQuant []byte) ([]byte, error) {
	if !isPrivate {
		return plainQuant, nil
	}
	if s == nil || s.Chain() == nil {
		return nil, context.Canceled
	}
	dom := normVecDomain(rec.Class)
	if len(dom) > 255 {
		dom = dom[:255]
	}
	ep := rec.LatticeEpoch
	if rec.BorgGroup != "" && rec.BorgEpoch > 0 {
		ep = uint64(rec.BorgEpoch)
	}
	scope := fmt.Sprintf("nektar-vec-v2:%s:lvl=%d:dom=%s:ep=%d", rec.Shard, rec.Level, dom, ep)
	ct, err := s.Chain().EncryptAtRest(ctx, scope, plainQuant)
	if err != nil {
		return nil, err
	}
	hdrLen := 4 + 2 + 8 + 2 + len(dom)
	out := make([]byte, hdrLen+len(ct))
	copy(out[:4], sealedVecMagicV2[:])
	binary.BigEndian.PutUint16(out[4:6], uint16(max(rec.Level, 0)))
	binary.LittleEndian.PutUint64(out[6:14], ep)
	binary.BigEndian.PutUint16(out[14:16], uint16(len(dom)))
	copy(out[16:16+len(dom)], dom)
	copy(out[hdrLen:], ct)
	return out, nil
}

func (s *Service) openStoredVectorBlob(ctx context.Context, shard string, stored []byte) (plainQuant []byte, isPrivate bool, level int, ok bool) {
	if !isSealedVecBlob(stored) {
		return stored, false, 0, len(stored) > 0
	}
	if s == nil || s.Chain() == nil {
		return nil, true, 0, false
	}
	if stored[2] == sealedVecMagicV2[2] {
		if len(stored) < 16 {
			return nil, true, 0, false
		}
		lvl := int(binary.BigEndian.Uint16(stored[4:6]))
		ep := binary.LittleEndian.Uint64(stored[6:14])
		domLen := int(binary.BigEndian.Uint16(stored[14:16]))
		if len(stored) <= 16+domLen {
			return nil, true, lvl, false
		}
		dom := string(stored[16 : 16+domLen])
		scope := fmt.Sprintf("nektar-vec-v2:%s:lvl=%d:dom=%s:ep=%d", shard, lvl, dom, ep)
		pt, err := s.Chain().DecryptAtRest(ctx, scope, stored[16+domLen:])
		if err != nil || len(pt) == 0 {
			return nil, true, lvl, false
		}
		return pt, true, lvl, true
	}
	pt, err := s.Chain().DecryptAtRest(ctx, "nektar-vec-v1:"+shard, stored[4:])
	if err != nil || len(pt) == 0 {
		return nil, true, 0, false
	}
	return pt, true, 0, true
}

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
	s.hybridEmbedder = emb
	s.vecIndex = nil
	s.vecPrivate = nil
	s.vecLevels = nil
	s.vecLoaded = false
	s.vecModelID = ""
	s.vecHasSkippedPrivate = false
	s.vecLastPrivateRetry = time.Time{}
	s.vecMu.Unlock()
	s.wakeEmbeddingBackfill()
}

// ResetVectorIndexCache forces the RAM HNSW index to reload from SQLite on the next query/write
// (e.g. after AdaptiveEmbedder hot-swaps models or after wallet unlock).
func (s *Service) ResetVectorIndexCache() {
	s.vecMu.Lock()
	s.vecIndex = nil
	s.vecPrivate = nil
	s.vecLevels = nil
	s.vecLoaded = false
	s.vecModelID = ""
	s.vecHasSkippedPrivate = false
	s.vecLastPrivateRetry = time.Time{}
	s.vecMu.Unlock()
}

// HybridEmbedder returns the currently configured semantic embedder (nil when offline/unconfigured).
func (s *Service) HybridEmbedder() vector.Embedder {
	s.vecMu.RLock()
	defer s.vecMu.RUnlock()
	return s.hybridEmbedder
}

// PinEmbedderModel pins the required embedder model ID (§2 deterministic retrieval boundary);
// pass "" to clear the pin. Unpinned models are refused fail-closed during indexing and vector recall.
func (s *Service) PinEmbedderModel(modelID string) {
	s.vecMu.Lock()
	s.pinnedEmbedModel = strings.TrimSpace(modelID)
	s.vecMu.Unlock()
}

// PinnedEmbedderModel returns the pinned embedder model ID, or "" if unpinned.
func (s *Service) PinnedEmbedderModel() string {
	s.vecMu.RLock()
	defer s.vecMu.RUnlock()
	return s.pinnedEmbedModel
}

// SetDeterministicExtractorOnly toggles §2 deterministic pure-Go jevgraph write extraction (disabling external HTTP LLM calls on Remember).
func (s *Service) SetDeterministicExtractorOnly(enabled bool) {
	if s != nil {
		s.detExtractorOnly.Store(enabled)
	}
}

// DeterministicExtractorOnly reports whether external HTTP LLM extraction is disabled during Remember.
func (s *Service) DeterministicExtractorOnly() bool {
	return s != nil && s.detExtractorOnly.Load()
}

func (s *Service) ensureVectorIndex() (*vector.HNSW, map[string]bool, vector.Embedder) {
	s.vecMu.RLock()
	emb := s.hybridEmbedder
	if emb == nil {
		s.vecMu.RUnlock()
		return nil, nil, nil
	}
	modelID := emb.ModelID()
	if modelID == "" || (s.pinnedEmbedModel != "" && modelID != s.pinnedEmbedModel) {
		s.vecMu.RUnlock()
		return nil, nil, nil
	}
	if s.vecLoaded && s.vecIndex != nil && s.vecModelID == modelID &&
		(!s.vecHasSkippedPrivate || time.Since(s.vecLastPrivateRetry) < privateVecRetryInterval) {
		idx := s.vecIndex
		priv := s.vecPrivate
		s.vecMu.RUnlock()
		return idx, priv, emb
	}
	s.vecMu.RUnlock()

	s.vecMu.Lock()
	defer s.vecMu.Unlock()
	emb = s.hybridEmbedder
	if emb == nil {
		return nil, nil, nil
	}
	modelID = emb.ModelID()
	if modelID == "" || (s.pinnedEmbedModel != "" && modelID != s.pinnedEmbedModel) {
		return nil, nil, nil
	}
	retryPrivateOnly := s.vecLoaded && s.vecIndex != nil && s.vecModelID == modelID
	if retryPrivateOnly && (!s.vecHasSkippedPrivate || time.Since(s.vecLastPrivateRetry) < privateVecRetryInterval) {
		return s.vecIndex, s.vecPrivate, emb
	}
	idx := s.vecIndex
	privMap := s.vecPrivate
	lvlMap := s.vecLevels
	if !retryPrivateOnly || idx == nil {
		idx = vector.NewHNSW()
		privMap = make(map[string]bool)
		lvlMap = make(map[string]int)
	}
	skippedPrivate := 0
	if s.db != nil {
		bgCtx := context.Background()
		if rows, err := s.db.ListFragmentEmbeddings(modelID, ""); err == nil {
			for _, row := range rows {
				k := fragVectorKey(row.Shard, row.Seq)
				if retryPrivateOnly {
					if !isSealedVecBlob(row.VecBlob) || privMap[k] {
						continue
					}
				}
				plainBlob, isPriv, lvl, ok := s.openStoredVectorBlob(bgCtx, row.Shard, row.VecBlob)
				if !ok {
					if isPriv {
						skippedPrivate++
					}
					continue
				}
				if lvl == 0 {
					if f, fErr := s.db.GetFragment(row.Shard, row.Seq); fErr == nil && f.Level > 0 {
						lvl = f.Level
					}
				}
				if err := idx.UpsertBlob(k, plainBlob); err == nil {
					if isPriv {
						privMap[k] = true
					}
					if lvl > 0 {
						lvlMap[k] = lvl
					}
				}
			}
		}
	}
	s.vecIndex = idx
	s.vecPrivate = privMap
	s.vecLevels = lvlMap
	s.vecModelID = modelID
	s.vecLoaded = true
	s.vecHasSkippedPrivate = skippedPrivate > 0
	if skippedPrivate > 0 {
		s.vecLastPrivateRetry = time.Now()
	} else {
		s.vecLastPrivateRetry = time.Time{}
	}
	return idx, privMap, emb
}

// indexFragmentEmbeddingBestEffort computes, int8-quantizes, persists, and indexes an embedding.
// Public fragments store plain VQ blobs; private CLKA/Borg fragments are embedded ONLY when the
// active embedder permits private plaintext (local loopback by default) and are AES-256-GCM sealed
// at rest in SQLite via chain.Port.EncryptAtRest. Never fails Remember when the embedder is offline.
func (s *Service) indexFragmentEmbeddingBestEffort(ctx context.Context, rec store.FragmentRecord, plainText string) {
	if s == nil || s.db == nil || rec.Forgotten || IsSystemShard(rec.Shard) {
		return
	}
	if strings.TrimSpace(plainText) == "" {
		return
	}
	idx, _, emb := s.ensureVectorIndex()
	if emb == nil || idx == nil {
		return
	}
	isPrivate := rec.BorgGroup != "" || rec.LatticeEpoch > 0
	if isPrivate && !vector.EmbedderAllowsPrivate(emb) {
		return
	}
	eCtx, cancel := context.WithTimeout(ctx, embedWriteTimeout)
	defer cancel()
	vecs, err := vector.EmbedWithKind(eCtx, emb, vector.KindDocument, []string{composeEmbeddingText(rec.Path, rec.Class, plainText)})
	if err != nil || len(vecs) == 0 || len(vecs[0]) == 0 {
		return
	}
	plainBlob, err := vector.QuantizeInt8(vecs[0])
	if err != nil {
		return
	}
	storeBlob, err := s.sealVectorBlobForStorage(ctx, rec, isPrivate, plainBlob)
	if err != nil {
		return
	}
	if err := s.db.SaveFragmentEmbedding(store.FragmentEmbeddingRow{
		Shard:     rec.Shard,
		Seq:       rec.Seq,
		ModelID:   emb.ModelID(),
		Dims:      len(vecs[0]),
		VecBlob:   storeBlob,
		UpdatedAt: time.Now().Unix(),
	}); err != nil {
		return
	}
	k := fragVectorKey(rec.Shard, rec.Seq)
	if err := idx.UpsertBlob(k, plainBlob); err == nil && (isPrivate || rec.Level > 0) {
		s.vecMu.Lock()
		if isPrivate {
			if s.vecPrivate == nil {
				s.vecPrivate = make(map[string]bool)
			}
			s.vecPrivate[k] = true
		}
		if rec.Level > 0 {
			if s.vecLevels == nil {
				s.vecLevels = make(map[string]int)
			}
			s.vecLevels[k] = rec.Level
		}
		s.vecMu.Unlock()
	}
}

func (s *Service) evictFragmentVector(shard string, seq int64) {
	k := fragVectorKey(shard, seq)
	s.vecMu.Lock()
	idx := s.vecIndex
	if s.vecPrivate != nil {
		delete(s.vecPrivate, k)
	}
	if s.vecLevels != nil {
		delete(s.vecLevels, k)
	}
	s.vecMu.Unlock()
	if idx != nil {
		idx.Delete(k)
	}
}

const (
	queryVecCacheMaxEntries = 128
	queryVecCacheTTL        = 10 * time.Minute
)

type cachedQueryVec struct {
	vec       []float32
	expiresAt time.Time
}

func (s *Service) embedQueryCached(ctx context.Context, emb vector.Embedder, query string) []float32 {
	q := strings.TrimSpace(query)
	if emb == nil || q == "" {
		return nil
	}
	key := emb.ModelID() + "\x00" + q
	now := time.Now()
	s.queryVecMu.Lock()
	if s.queryVecCache != nil {
		if ent, ok := s.queryVecCache[key]; ok && now.Before(ent.expiresAt) {
			s.queryVecMu.Unlock()
			return ent.vec
		}
	}
	s.queryVecMu.Unlock()

	eCtx, cancel := context.WithTimeout(ctx, embedQueryTimeout)
	defer cancel()
	vecs, err := vector.EmbedWithKind(eCtx, emb, vector.KindQuery, []string{q})
	if err != nil || len(vecs) == 0 || len(vecs[0]) == 0 {
		return nil
	}
	vec := vecs[0]

	s.queryVecMu.Lock()
	if s.queryVecCache == nil {
		s.queryVecCache = make(map[string]cachedQueryVec, 32)
	}
	if len(s.queryVecCache) >= queryVecCacheMaxEntries {
		for k, v := range s.queryVecCache {
			if now.After(v.expiresAt) {
				delete(s.queryVecCache, k)
			}
		}
		if len(s.queryVecCache) >= queryVecCacheMaxEntries {
			s.queryVecCache = make(map[string]cachedQueryVec, 32)
		}
	}
	s.queryVecCache[key] = cachedQueryVec{vec: vec, expiresAt: now.Add(queryVecCacheTTL)}
	s.queryVecMu.Unlock()
	return vec
}

type vecSearchOpts struct {
	shard         string
	allowedShards map[string]bool
	query         string
	limit         int
	allowPrivate  bool
	maxLevel      int
}

func (s *Service) searchVectorCandidates(ctx context.Context, opts vecSearchOpts) (map[store.FragmentCoord]int, map[store.FragmentCoord]float64) {
	idx, _, emb := s.ensureVectorIndex()
	if emb == nil || idx == nil || idx.Len() == 0 || strings.TrimSpace(opts.query) == "" {
		return nil, nil
	}
	queryVec := s.embedQueryCached(ctx, emb, opts.query)
	if len(queryVec) == 0 {
		return nil, nil
	}
	s.vecMu.RLock()
	var privSnapshot map[string]bool
	if !opts.allowPrivate && len(s.vecPrivate) > 0 {
		privSnapshot = make(map[string]bool, len(s.vecPrivate))
		for k, v := range s.vecPrivate {
			privSnapshot[k] = v
		}
	}
	var lvlSnapshot map[string]int
	if opts.maxLevel >= 0 && len(s.vecLevels) > 0 {
		lvlSnapshot = make(map[string]int, len(s.vecLevels))
		for k, v := range s.vecLevels {
			lvlSnapshot[k] = v
		}
	}
	s.vecMu.RUnlock()

	var allowFn func(string) bool
	if opts.shard != "" || len(opts.allowedShards) > 0 || len(privSnapshot) > 0 || len(lvlSnapshot) > 0 {
		prefix := ""
		if opts.shard != "" {
			prefix = opts.shard + "\x00"
		}
		allowFn = func(k string) bool {
			if len(privSnapshot) > 0 && privSnapshot[k] {
				return false
			}
			if len(lvlSnapshot) > 0 && lvlSnapshot[k] > opts.maxLevel {
				return false
			}
			if prefix != "" {
				return strings.HasPrefix(k, prefix)
			}
			if len(opts.allowedShards) > 0 {
				c, ok := parseFragVectorKey(k)
				return ok && opts.allowedShards[c.Shard]
			}
			return true
		}
	}
	hits := idx.Search(queryVec, opts.limit, allowFn)
	if len(hits) == 0 {
		return nil, nil
	}
	minCos := float32(minSemanticCosine)
	if isNeuralModelID(emb.ModelID()) {
		minCos = float32(minNeuralCosine)
	}
	ranks := make(map[store.FragmentCoord]int, len(hits))
	sims := make(map[store.FragmentCoord]float64, len(hits))
	rank := 0
	for _, h := range hits {
		if h.Score < minCos {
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
	maxLevel int,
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
	ghits, err := s.db.TraverseMemoryEdgesWithMaxLevel(shard, seeds, 2, limit, maxLevel)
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
