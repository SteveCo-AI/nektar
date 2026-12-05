package vector

import (
	"container/heap"
	"fmt"
	"math"
	"math/rand/v2"
	"sort"
	"sync"
)

const (
	defaultHNSWM              = 16
	defaultHNSWMmax0          = 32
	defaultHNSWEfConstruction = 100
	defaultHNSWEfSearch       = 64
	exactScanThreshold        = 128
)

// Hit is one ranked vector similarity match returned by HNSW.Search.
type Hit struct {
	Key   string
	Score float32 // cosine similarity in [-1, 1]
}

type hnswNode struct {
	key     string
	blob    []byte
	level   int
	deleted bool
	friends [][]int // friends[layer] = slice of neighbor node indices
}

// HNSW is a pure-Go, zero-CGO Hierarchical Navigable Small World index storing
// int8-quantized unit vectors (~4x less RAM than float32) with safe concurrency.
type HNSW struct {
	mu             sync.RWMutex
	dims           int
	m              int
	mMax0          int
	efConstruction int
	efSearch       int
	mL             float64

	rng        *rand.Rand
	nodes      []hnswNode
	keyToID    map[string]int
	entryPoint int
	maxLevel   int
	active     int
	deleted    int
}

// NewHNSW constructs an empty pure-Go HNSW index with tuned default parameters.
func NewHNSW() *HNSW {
	return &HNSW{
		m:              defaultHNSWM,
		mMax0:          defaultHNSWMmax0,
		efConstruction: defaultHNSWEfConstruction,
		efSearch:       defaultHNSWEfSearch,
		mL:             1.0 / math.Log(float64(defaultHNSWM)),
		rng:            rand.New(rand.NewPCG(0x4e454b54, 0x484e5357)),
		keyToID:        make(map[string]int),
		entryPoint:     -1,
		maxLevel:       -1,
	}
}

// Len returns the number of active (non-deleted) vectors in the index.
func (h *HNSW) Len() int {
	h.mu.RLock()
	defer h.mu.RUnlock()
	return h.active
}

// Dims returns the index's locked vector dimensionality (0 if empty).
func (h *HNSW) Dims() int {
	h.mu.RLock()
	defer h.mu.RUnlock()
	return h.dims
}

// Upsert quantizes vec into an int8 blob and inserts or replaces key in the index.
func (h *HNSW) Upsert(key string, vec []float32) error {
	blob, err := QuantizeInt8(vec)
	if err != nil {
		return err
	}
	return h.UpsertBlob(key, blob)
}

// UpsertBlob inserts or replaces key using a pre-quantized int8 blob (e.g. hydrated from SQLite).
func (h *HNSW) UpsertBlob(key string, blob []byte) error {
	dims, err := BlobDims(blob)
	if err != nil {
		return err
	}
	blobCopy := append([]byte(nil), blob...)

	h.mu.Lock()
	defer h.mu.Unlock()

	if h.dims == 0 {
		h.dims = dims
	} else if h.dims != dims {
		return fmt.Errorf("vector: dimension mismatch (index=%d, got=%d)", h.dims, dims)
	}
	if oldID, exists := h.keyToID[key]; exists {
		h.nodes[oldID].deleted = true
		h.active--
		h.deleted++
	}
	h.insertLocked(key, blobCopy)
	if h.deleted > 256 && h.deleted*4 > len(h.nodes) {
		h.compactLocked()
	}
	return nil
}

// Delete marks key as removed and triggers lazy compaction when tombstones accumulate.
func (h *HNSW) Delete(key string) {
	h.mu.Lock()
	defer h.mu.Unlock()
	id, ok := h.keyToID[key]
	if !ok {
		return
	}
	delete(h.keyToID, key)
	if !h.nodes[id].deleted {
		h.nodes[id].deleted = true
		h.active--
		h.deleted++
	}
	if h.entryPoint == id {
		h.pickNewEntryPointLocked()
	}
	if h.deleted > 256 && h.deleted*4 > len(h.nodes) {
		h.compactLocked()
	}
}

func (h *HNSW) randomLevelLocked() int {
	u := h.rng.Float64()
	if u < 1e-12 {
		u = 1e-12
	}
	return int(math.Floor(-math.Log(u) * h.mL))
}

func (h *HNSW) insertLocked(key string, blob []byte) {
	lvl := h.randomLevelLocked()
	id := len(h.nodes)
	node := hnswNode{
		key:     key,
		blob:    blob,
		level:   lvl,
		friends: make([][]int, lvl+1),
	}
	h.nodes = append(h.nodes, node)
	h.keyToID[key] = id
	h.active++

	if h.entryPoint < 0 {
		h.entryPoint = id
		h.maxLevel = lvl
		return
	}

	ep := h.entryPoint
	epDist := h.distBlobLocked(blob, ep)
	for lc := h.maxLevel; lc > lvl; lc-- {
		ep, epDist = h.greedyDescentLocked(blob, ep, epDist, lc)
	}

	topLayer := min(lvl, h.maxLevel)
	for lc := topLayer; lc >= 0; lc-- {
		cands := h.searchLayerBlobLocked(blob, ep, h.efConstruction, lc)
		maxConn := h.m
		if lc == 0 {
			maxConn = h.mMax0
		}
		neighbors := selectClosest(cands, maxConn, id)
		h.nodes[id].friends[lc] = neighbors
		for _, nb := range neighbors {
			h.connectNeighborLocked(nb, id, lc, maxConn)
		}
		if len(cands) > 0 {
			ep = cands[0].id
		}
	}

	if lvl > h.maxLevel {
		h.entryPoint = id
		h.maxLevel = lvl
	}
}

func (h *HNSW) connectNeighborLocked(from, to, layer, maxConn int) {
	if layer >= len(h.nodes[from].friends) {
		return
	}
	list := h.nodes[from].friends[layer]
	for _, existing := range list {
		if existing == to {
			return
		}
	}
	list = append(list, to)
	if len(list) <= maxConn {
		h.nodes[from].friends[layer] = list
		return
	}
	fromBlob := h.nodes[from].blob
	scored := make([]distItem, len(list))
	for i, nb := range list {
		scored[i] = distItem{id: nb, dist: h.distBlobLocked(fromBlob, nb)}
	}
	sort.Slice(scored, func(i, j int) bool { return scored[i].dist < scored[j].dist })
	pruned := make([]int, maxConn)
	for i := range maxConn {
		pruned[i] = scored[i].id
	}
	h.nodes[from].friends[layer] = pruned
}

func (h *HNSW) pickNewEntryPointLocked() {
	h.entryPoint = -1
	h.maxLevel = -1
	for i := range h.nodes {
		if h.nodes[i].deleted {
			continue
		}
		if h.nodes[i].level > h.maxLevel {
			h.entryPoint = i
			h.maxLevel = h.nodes[i].level
		}
	}
}

func (h *HNSW) compactLocked() {
	live := make([]struct {
		key  string
		blob []byte
	}, 0, h.active)
	for i := range h.nodes {
		if !h.nodes[i].deleted {
			live = append(live, struct {
				key  string
				blob []byte
			}{key: h.nodes[i].key, blob: h.nodes[i].blob})
		}
	}
	h.nodes = nil
	h.keyToID = make(map[string]int, len(live))
	h.entryPoint = -1
	h.maxLevel = -1
	h.active = 0
	h.deleted = 0
	for _, item := range live {
		h.insertLocked(item.key, item.blob)
	}
}

// Search returns up to k nearest neighbors ordered by descending cosine similarity.
// If allow != nil, keys failing allow(key) are excluded from the returned set.
func (h *HNSW) Search(query []float32, k int, allow func(key string) bool) []Hit {
	if k <= 0 {
		return nil
	}
	qUnit := NormalizeL2(query)
	if len(qUnit) == 0 {
		return nil
	}

	h.mu.RLock()
	defer h.mu.RUnlock()

	if h.active == 0 || h.entryPoint < 0 || len(qUnit) != h.dims {
		return nil
	}
	if h.active <= exactScanThreshold {
		return h.exactSearchLocked(qUnit, k, allow)
	}

	ep := h.entryPoint
	epDist := h.distQueryLocked(qUnit, ep)
	for lc := h.maxLevel; lc > 0; lc-- {
		ep, epDist = h.greedyDescentQueryLocked(qUnit, ep, epDist, lc)
	}

	ef := max(h.efSearch, k*2)
	if allow != nil {
		ef = max(ef, k*4)
	}
	cands := h.searchLayerQueryLocked(qUnit, ep, ef, 0)
	hits := make([]Hit, 0, min(k, len(cands)))
	for _, c := range cands {
		nd := &h.nodes[c.id]
		if nd.deleted {
			continue
		}
		if allow != nil && !allow(nd.key) {
			continue
		}
		hits = append(hits, Hit{Key: nd.key, Score: 1.0 - c.dist})
		if len(hits) >= k {
			break
		}
	}
	return hits
}

func (h *HNSW) exactSearchLocked(qUnit []float32, k int, allow func(key string) bool) []Hit {
	hits := make([]Hit, 0, h.active)
	for i := range h.nodes {
		nd := &h.nodes[i]
		if nd.deleted {
			continue
		}
		if allow != nil && !allow(nd.key) {
			continue
		}
		if sim, ok := CosineFloat32Int8(qUnit, nd.blob); ok {
			hits = append(hits, Hit{Key: nd.key, Score: sim})
		}
	}
	sort.Slice(hits, func(i, j int) bool {
		if hits[i].Score != hits[j].Score {
			return hits[i].Score > hits[j].Score
		}
		return hits[i].Key < hits[j].Key
	})
	if len(hits) > k {
		hits = hits[:k]
	}
	return hits
}

func (h *HNSW) distBlobLocked(a []byte, nodeID int) float32 {
	sim, ok := CosineInt8Int8(a, h.nodes[nodeID].blob)
	if !ok {
		return 2.0
	}
	return 1.0 - sim
}

func (h *HNSW) distQueryLocked(qUnit []float32, nodeID int) float32 {
	sim, ok := CosineFloat32Int8(qUnit, h.nodes[nodeID].blob)
	if !ok {
		return 2.0
	}
	return 1.0 - sim
}

func (h *HNSW) greedyDescentLocked(blob []byte, ep int, epDist float32, layer int) (int, float32) {
	changed := true
	for changed {
		changed = false
		if layer >= len(h.nodes[ep].friends) {
			break
		}
		for _, nb := range h.nodes[ep].friends[layer] {
			d := h.distBlobLocked(blob, nb)
			if d < epDist {
				ep, epDist, changed = nb, d, true
			}
		}
	}
	return ep, epDist
}

func (h *HNSW) greedyDescentQueryLocked(qUnit []float32, ep int, epDist float32, layer int) (int, float32) {
	changed := true
	for changed {
		changed = false
		if layer >= len(h.nodes[ep].friends) {
			break
		}
		for _, nb := range h.nodes[ep].friends[layer] {
			d := h.distQueryLocked(qUnit, nb)
			if d < epDist {
				ep, epDist, changed = nb, d, true
			}
		}
	}
	return ep, epDist
}

func (h *HNSW) searchLayerBlobLocked(blob []byte, ep, ef, layer int) []distItem {
	return h.searchLayerLocked(ep, ef, layer, func(id int) float32 {
		return h.distBlobLocked(blob, id)
	})
}

func (h *HNSW) searchLayerQueryLocked(qUnit []float32, ep, ef, layer int) []distItem {
	return h.searchLayerLocked(ep, ef, layer, func(id int) float32 {
		return h.distQueryLocked(qUnit, id)
	})
}

func (h *HNSW) searchLayerLocked(ep, ef, layer int, distFn func(int) float32) []distItem {
	visited := make([]bool, len(h.nodes))
	visited[ep] = true

	epDist := distFn(ep)
	cands := &minDistHeap{{id: ep, dist: epDist}}
	best := &maxDistHeap{{id: ep, dist: epDist}}
	heap.Init(cands)
	heap.Init(best)

	for cands.Len() > 0 {
		cur := heap.Pop(cands).(distItem)
		if best.Len() >= ef && cur.dist > (*best)[0].dist {
			break
		}
		if layer >= len(h.nodes[cur.id].friends) {
			continue
		}
		for _, nb := range h.nodes[cur.id].friends[layer] {
			if visited[nb] {
				continue
			}
			visited[nb] = true
			d := distFn(nb)
			if best.Len() < ef || d < (*best)[0].dist {
				heap.Push(cands, distItem{id: nb, dist: d})
				heap.Push(best, distItem{id: nb, dist: d})
				if best.Len() > ef {
					heap.Pop(best)
				}
			}
		}
	}

	out := make([]distItem, best.Len())
	for i := len(out) - 1; i >= 0; i-- {
		out[i] = heap.Pop(best).(distItem)
	}
	return out
}

func selectClosest(cands []distItem, maxConn, excludeID int) []int {
	out := make([]int, 0, min(len(cands), maxConn))
	for _, c := range cands {
		if c.id == excludeID {
			continue
		}
		out = append(out, c.id)
		if len(out) >= maxConn {
			break
		}
	}
	return out
}

type distItem struct {
	id   int
	dist float32
}

type minDistHeap []distItem

func (h minDistHeap) Len() int           { return len(h) }
func (h minDistHeap) Less(i, j int) bool { return h[i].dist < h[j].dist }
func (h minDistHeap) Swap(i, j int)      { h[i], h[j] = h[j], h[i] }
func (h *minDistHeap) Push(x any)        { *h = append(*h, x.(distItem)) }
func (h *minDistHeap) Pop() any {
	old := *h
	n := len(old)
	item := old[n-1]
	*h = old[:n-1]
	return item
}

type maxDistHeap []distItem

func (h maxDistHeap) Len() int           { return len(h) }
func (h maxDistHeap) Less(i, j int) bool { return h[i].dist > h[j].dist }
func (h maxDistHeap) Swap(i, j int)      { h[i], h[j] = h[j], h[i] }
func (h *maxDistHeap) Push(x any)        { *h = append(*h, x.(distItem)) }
func (h *maxDistHeap) Pop() any {
	old := *h
	n := len(old)
	item := old[n-1]
	*h = old[:n-1]
	return item
}
