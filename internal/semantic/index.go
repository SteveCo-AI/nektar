package semantic

import (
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
// FlatIndex serves exact nearest-neighbor scans in <1–3 ms up to ~50k vectors, and an HNSW backend
// can be swapped behind this interface for larger corpora without changing callers.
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

type slabLoc struct {
	bucket bucketKey
	slot   int
}

type levelSlab struct {
	dim  int
	seqs []int64
	data []float32 // dense contiguous [len(seqs) * dim] L2-normalized vectors
}

// FlatIndex is a thread-safe, pure-Go exact cosine similarity index partitioned by (shard, level).
// Partitioning structurally guarantees queries at maxLevel never read higher-clearance vectors.
type FlatIndex struct {
	mu      sync.RWMutex
	dim     int
	buckets map[bucketKey]*levelSlab
	byShard map[string]map[int]struct{}
	loc     map[VectorKey]slabLoc
}

// NewFlatIndex constructs an empty FlatIndex.
func NewFlatIndex() *FlatIndex {
	return &FlatIndex{
		buckets: make(map[bucketKey]*levelSlab),
		byShard: make(map[string]map[int]struct{}),
		loc:     make(map[VectorKey]slabLoc),
	}
}

// Clear resets the entire in-memory index (e.g. on model switch).
func (f *FlatIndex) Clear() {
	f.mu.Lock()
	f.dim = 0
	f.buckets = make(map[bucketKey]*levelSlab)
	f.byShard = make(map[string]map[int]struct{})
	f.loc = make(map[VectorKey]slabLoc)
	f.mu.Unlock()
}

// Len returns the total number of indexed vectors across all shards and levels.
func (f *FlatIndex) Len() int {
	f.mu.RLock()
	n := len(f.loc)
	f.mu.RUnlock()
	return n
}

// Upsert inserts or updates the unit-normalized vector for (shard, seq) at clearance level.
func (f *FlatIndex) Upsert(shard string, seq int64, level int, vec []float32) {
	if shard == "" || seq <= 0 || len(vec) == 0 {
		return
	}
	f.mu.Lock()
	defer f.mu.Unlock()

	if f.dim == 0 {
		f.dim = len(vec)
	} else if f.dim != len(vec) {
		// Dimension mismatch indicates a model switch; reset cleanly so incompatible spaces never mix.
		f.dim = len(vec)
		f.buckets = make(map[bucketKey]*levelSlab)
		f.byShard = make(map[string]map[int]struct{})
		f.loc = make(map[VectorKey]slabLoc)
	}

	vk := VectorKey{Shard: shard, Seq: seq}
	bk := bucketKey{shard: shard, level: level}
	if existing, ok := f.loc[vk]; ok {
		if existing.bucket == bk {
			slab := f.buckets[bk]
			copy(slab.data[existing.slot*f.dim:(existing.slot+1)*f.dim], vec)
			return
		}
		f.deleteLocked(vk)
	}

	slab := f.buckets[bk]
	if slab == nil {
		slab = &levelSlab{dim: f.dim}
		f.buckets[bk] = slab
		lvls := f.byShard[shard]
		if lvls == nil {
			lvls = make(map[int]struct{})
			f.byShard[shard] = lvls
		}
		lvls[level] = struct{}{}
	}
	slot := len(slab.seqs)
	slab.seqs = append(slab.seqs, seq)
	slab.data = append(slab.data, vec...)
	f.loc[vk] = slabLoc{bucket: bk, slot: slot}
}

// Delete removes (shard, seq) in O(1) using swap-remove.
func (f *FlatIndex) Delete(shard string, seq int64) {
	f.mu.Lock()
	f.deleteLocked(VectorKey{Shard: shard, Seq: seq})
	f.mu.Unlock()
}

func (f *FlatIndex) deleteLocked(vk VectorKey) {
	loc, ok := f.loc[vk]
	if !ok {
		return
	}
	delete(f.loc, vk)
	slab := f.buckets[loc.bucket]
	if slab == nil {
		return
	}
	last := len(slab.seqs) - 1
	dim := slab.dim
	if loc.slot != last {
		movedSeq := slab.seqs[last]
		slab.seqs[loc.slot] = movedSeq
		copy(slab.data[loc.slot*dim:(loc.slot+1)*dim], slab.data[last*dim:(last+1)*dim])
		f.loc[VectorKey{Shard: loc.bucket.shard, Seq: movedSeq}] = slabLoc{
			bucket: loc.bucket,
			slot:   loc.slot,
		}
	}
	slab.seqs = slab.seqs[:last]
	slab.data = slab.data[:last*dim]
	if len(slab.seqs) == 0 {
		delete(f.buckets, loc.bucket)
		if lvls := f.byShard[loc.bucket.shard]; lvls != nil {
			delete(lvls, loc.bucket.level)
			if len(lvls) == 0 {
				delete(f.byShard, loc.bucket.shard)
			}
		}
	}
}

// DeleteShard removes every vector belonging to shard.
func (f *FlatIndex) DeleteShard(shard string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	lvls := f.byShard[shard]
	for lvl := range lvls {
		bk := bucketKey{shard: shard, level: lvl}
		if slab := f.buckets[bk]; slab != nil {
			for _, seq := range slab.seqs {
				delete(f.loc, VectorKey{Shard: shard, Seq: seq})
			}
			delete(f.buckets, bk)
		}
	}
	delete(f.byShard, shard)
}

// Search returns the topK highest-cosine-similarity vectors in shard at clearance level <= maxLevel.
func (f *FlatIndex) Search(shard string, maxLevel int, query []float32, topK int) []VectorHit {
	if shard == "" || len(query) == 0 || topK <= 0 {
		return nil
	}
	return f.SearchAll([]string{shard}, maxLevel, query, topK)
}

// SearchAll returns the topK highest-cosine-similarity vectors across shards at clearance level <= maxLevel.
func (f *FlatIndex) SearchAll(shards []string, maxLevel int, query []float32, topK int) []VectorHit {
	if len(shards) == 0 || len(query) == 0 || topK <= 0 {
		return nil
	}
	f.mu.RLock()
	defer f.mu.RUnlock()

	if f.dim == 0 || len(query) != f.dim {
		return nil
	}
	dim := f.dim
	var hits []VectorHit
	for _, shard := range shards {
		lvls := f.byShard[shard]
		for lvl := range lvls {
			if lvl > maxLevel {
				continue
			}
			slab := f.buckets[bucketKey{shard: shard, level: lvl}]
			if slab == nil {
				continue
			}
			for i, seq := range slab.seqs {
				vec := slab.data[i*dim : (i+1)*dim]
				score := DotProduct(query, vec)
				hits = append(hits, VectorHit{
					Shard: shard,
					Seq:   seq,
					Level: lvl,
					Score: score,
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
