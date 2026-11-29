package semantic

import (
	"hash/fnv"
	"sort"
	"sync"
)

// VectorKey uniquely identifies an indexed memory fragment.
type VectorKey struct {
	Shard string
	Seq   int64
}

// VectorHit is one cosine-similarity candidate returned by a VectorIndex search.
type VectorHit struct {
	Shard string
	Seq   int64
	Level int
	Score float32
}

// VectorIndex is a pluggable thread-safe similarity search index partitioned by (shard, level).
type VectorIndex interface {
	Upsert(shard string, seq int64, level int, vec []float32)
	Delete(shard string, seq int64)
	DeleteShard(shard string)
	Search(shard string, maxLevel int, query []float32, topK int) []VectorHit
	SearchAll(shards []string, maxLevel int, query []float32, topK int) []VectorHit
	Len() int
	Clear()
}

type bucketKey struct {
	shard string
	level int
}

// HNSWIndex is a thread-safe, zero-CGO pure-Go HNSW approximate nearest-neighbor index
// partitioned by (shard, level). Partitioning structurally guarantees queries at maxLevel
// never traverse or inspect higher-clearance vectors.
type HNSWIndex struct {
	mu      sync.RWMutex
	dim     int
	buckets map[bucketKey]*hnswGraph
	byShard map[string]map[int]struct{}
	loc     map[VectorKey]bucketKey
}

// NewHNSWIndex constructs an empty HNSWIndex.
func NewHNSWIndex() *HNSWIndex {
	return &HNSWIndex{
		buckets: make(map[bucketKey]*hnswGraph),
		byShard: make(map[string]map[int]struct{}),
		loc:     make(map[VectorKey]bucketKey),
	}
}

// Clear resets the entire in-memory index (e.g. on model switch) and zeroes stored vectors in RAM.
func (h *HNSWIndex) Clear() {
	h.mu.Lock()
	h.clearLocked()
	h.mu.Unlock()
}

func (h *HNSWIndex) clearLocked() {
	for _, g := range h.buckets {
		g.shredAll()
	}
	h.dim = 0
	h.buckets = make(map[bucketKey]*hnswGraph)
	h.byShard = make(map[string]map[int]struct{})
	h.loc = make(map[VectorKey]bucketKey)
}

// Len returns the total number of indexed vectors across all shards and levels.
func (h *HNSWIndex) Len() int {
	h.mu.RLock()
	n := len(h.loc)
	h.mu.RUnlock()
	return n
}

// Upsert inserts or updates the L2-normalized vector for (shard, seq) at clearance level.
func (h *HNSWIndex) Upsert(shard string, seq int64, level int, vec []float32) {
	if shard == "" || seq <= 0 || len(vec) == 0 || isZeroVec(vec) {
		return
	}
	owned := make([]float32, len(vec))
	copy(owned, vec)
	NormalizeL2(owned)

	h.mu.Lock()
	defer h.mu.Unlock()

	if h.dim == 0 {
		h.dim = len(owned)
	} else if h.dim != len(owned) {
		// Dimension mismatch indicates a model switch; reset cleanly so incompatible spaces never mix.
		h.clearLocked()
		h.dim = len(owned)
	}

	vk := VectorKey{Shard: shard, Seq: seq}
	if _, exists := h.loc[vk]; exists {
		h.deleteLocked(vk)
	}

	bk := bucketKey{shard: shard, level: level}
	g := h.buckets[bk]
	if g == nil {
		g = newHNSWGraph(bucketSeed(bk))
		h.buckets[bk] = g
		lvls := h.byShard[shard]
		if lvls == nil {
			lvls = make(map[int]struct{})
			h.byShard[shard] = lvls
		}
		lvls[level] = struct{}{}
	}
	g.insert(seq, owned)
	h.loc[vk] = bk
}

// Delete removes (shard, seq) from its HNSW bucket and zeroes its vector in RAM.
func (h *HNSWIndex) Delete(shard string, seq int64) {
	h.mu.Lock()
	h.deleteLocked(VectorKey{Shard: shard, Seq: seq})
	h.mu.Unlock()
}

func (h *HNSWIndex) deleteLocked(vk VectorKey) {
	bk, ok := h.loc[vk]
	if !ok {
		return
	}
	delete(h.loc, vk)
	g := h.buckets[bk]
	if g == nil {
		return
	}
	g.delete(vk.Seq)
	if g.len() == 0 {
		delete(h.buckets, bk)
		if lvls := h.byShard[bk.shard]; lvls != nil {
			delete(lvls, bk.level)
			if len(lvls) == 0 {
				delete(h.byShard, bk.shard)
			}
		}
	}
}

// DeleteShard removes every vector belonging to shard and zeroes all associated vector slices in RAM.
func (h *HNSWIndex) DeleteShard(shard string) {
	h.mu.Lock()
	defer h.mu.Unlock()
	lvls := h.byShard[shard]
	for lvl := range lvls {
		bk := bucketKey{shard: shard, level: lvl}
		if g := h.buckets[bk]; g != nil {
			for seq := range g.bySeq {
				delete(h.loc, VectorKey{Shard: shard, Seq: seq})
			}
			g.shredAll()
			delete(h.buckets, bk)
		}
	}
	delete(h.byShard, shard)
}

// Search returns the topK highest-cosine-similarity vectors in shard at clearance level <= maxLevel.
func (h *HNSWIndex) Search(shard string, maxLevel int, query []float32, topK int) []VectorHit {
	if shard == "" || len(query) == 0 || topK <= 0 {
		return nil
	}
	return h.SearchAll([]string{shard}, maxLevel, query, topK)
}

// SearchAll returns the topK highest-cosine-similarity vectors across shards at clearance level <= maxLevel.
func (h *HNSWIndex) SearchAll(shards []string, maxLevel int, query []float32, topK int) []VectorHit {
	if len(shards) == 0 || len(query) == 0 || topK <= 0 || isZeroVec(query) {
		return nil
	}
	qNorm := make([]float32, len(query))
	copy(qNorm, query)
	NormalizeL2(qNorm)

	h.mu.RLock()
	defer h.mu.RUnlock()

	if h.dim == 0 || len(qNorm) != h.dim {
		return nil
	}
	seenShards := make(map[string]struct{}, len(shards))
	var hits []VectorHit
	for _, shard := range shards {
		if _, dup := seenShards[shard]; dup {
			continue
		}
		seenShards[shard] = struct{}{}
		lvls := h.byShard[shard]
		for lvl := range lvls {
			if lvl > maxLevel {
				continue
			}
			g := h.buckets[bucketKey{shard: shard, level: lvl}]
			if g == nil || g.len() == 0 {
				continue
			}
			k := min(topK, g.len())
			for _, res := range g.search(qNorm, k) {
				hits = append(hits, VectorHit{
					Shard: shard,
					Seq:   res.seq,
					Level: lvl,
					Score: res.score,
				})
			}
		}
	}
	sort.Slice(hits, func(i, j int) bool {
		if hits[i].Score != hits[j].Score {
			return hits[i].Score > hits[j].Score
		}
		if hits[i].Shard != hits[j].Shard {
			return hits[i].Shard < hits[j].Shard
		}
		return hits[i].Seq > hits[j].Seq
	})
	if len(hits) > topK {
		hits = hits[:topK]
	}
	return hits
}

func bucketSeed(bk bucketKey) uint64 {
	h := fnv.New64a()
	_, _ = h.Write([]byte(bk.shard))
	var lvlBuf [8]byte
	u := uint64(bk.level)
	for i := range 8 {
		lvlBuf[i] = byte(u >> (i * 8))
	}
	_, _ = h.Write(lvlBuf[:])
	return h.Sum64()
}

func isZeroVec(v []float32) bool {
	for _, x := range v {
		if x != 0 {
			return false
		}
	}
	return true
}
