package semantic

import (
	"math"
	"math/rand/v2"
	"sort"
)

const (
	hnswM              = 16
	hnswMMax0          = 32
	hnswEfConstruction = 64
	hnswEfSearch       = 64
	hnswMaxLayerCap    = 16
)

var hnswLevelMult = 1.0 / math.Log(float64(hnswM))

type hnswNode struct {
	seq     int64
	vec     []float32
	level   int
	friends [][]int32
	deleted bool
}

type hnswCand struct {
	id   int32
	dist float32
}

type hnswResult struct {
	seq   int64
	score float32
}

// hnswGraph is a pure-Go, zero-dependency Hierarchical Navigable Small World (Malkov & Yashunin, 2018)
// cosine-similarity graph for L2-normalized vectors. Callers synchronize concurrent access externally.
type hnswGraph struct {
	nodes    []hnswNode
	bySeq    map[int64]int32
	freeList []int32
	entry    int32
	maxLayer int
	live     int
	rng      *rand.Rand
}

func newHNSWGraph(seed uint64) *hnswGraph {
	return &hnswGraph{
		bySeq: make(map[int64]int32),
		entry: -1,
		rng:   rand.New(rand.NewPCG(seed^0x9e3779b97f4a7c15, seed+1)),
	}
}

func (g *hnswGraph) len() int {
	return g.live
}

func (g *hnswGraph) lookup(seq int64) ([]float32, bool) {
	id, ok := g.bySeq[seq]
	if !ok {
		return nil, false
	}
	return g.nodes[id].vec, true
}

func (g *hnswGraph) randomLevel() int {
	u := g.rng.Float64()
	if u < 1e-12 {
		u = 1e-12
	}
	lvl := int(math.Floor(-math.Log(u) * hnswLevelMult))
	if lvl > hnswMaxLayerCap {
		lvl = hnswMaxLayerCap
	}
	return lvl
}

func (g *hnswGraph) allocSlot(node hnswNode) int32 {
	if n := len(g.freeList); n > 0 {
		id := g.freeList[n-1]
		g.freeList = g.freeList[:n-1]
		g.nodes[id] = node
		return id
	}
	id := int32(len(g.nodes))
	g.nodes = append(g.nodes, node)
	return id
}

func (g *hnswGraph) insert(seq int64, vec []float32) {
	lvl := g.randomLevel()
	node := hnswNode{
		seq:     seq,
		vec:     vec,
		level:   lvl,
		friends: make([][]int32, lvl+1),
	}
	id := g.allocSlot(node)
	g.bySeq[seq] = id
	g.live++

	if g.entry < 0 {
		g.entry = id
		g.maxLayer = lvl
		return
	}

	ep := g.entry
	if g.maxLayer > lvl {
		ep = g.greedyDescent(vec, ep, g.maxLayer, lvl+1)
	}

	top := min(lvl, g.maxLayer)
	for layer := top; layer >= 0; layer-- {
		cands := g.searchLayer(vec, ep, hnswEfConstruction, layer)
		if len(cands) > 0 {
			ep = cands[0].id
		}
		maxDeg := hnswLayerMaxDegree(layer)
		nbs := selectNeighborIDs(cands, maxDeg)
		g.nodes[id].friends[layer] = nbs
		for _, nb := range nbs {
			g.linkNeighbor(nb, id, layer, maxDeg)
		}
	}

	if lvl > g.maxLayer {
		g.entry = id
		g.maxLayer = lvl
	}
}

func (g *hnswGraph) linkNeighbor(nb, target int32, layer, maxDeg int) {
	friends := g.nodes[nb].friends[layer]
	for _, existing := range friends {
		if existing == target {
			return
		}
	}
	friends = append(friends, target)
	if len(friends) <= maxDeg {
		g.nodes[nb].friends[layer] = friends
		return
	}
	nbVec := g.nodes[nb].vec
	scored := make([]hnswCand, len(friends))
	for i, fid := range friends {
		scored[i] = hnswCand{id: fid, dist: unitCosineDist(nbVec, g.nodes[fid].vec)}
	}
	sort.Slice(scored, func(i, j int) bool {
		if scored[i].dist != scored[j].dist {
			return scored[i].dist < scored[j].dist
		}
		return scored[i].id < scored[j].id
	})
	pruned := make([]int32, maxDeg)
	for i := range maxDeg {
		pruned[i] = scored[i].id
	}
	g.nodes[nb].friends[layer] = pruned
	// Maintain bidirectional edge symmetry so Delete leaves zero dangling slot references.
	for i := maxDeg; i < len(scored); i++ {
		dropped := scored[i].id
		if !g.nodes[dropped].deleted && layer < len(g.nodes[dropped].friends) {
			removeNeighbor(&g.nodes[dropped].friends[layer], nb)
		}
	}
}

func (g *hnswGraph) delete(seq int64) bool {
	id, ok := g.bySeq[seq]
	if !ok {
		return false
	}
	delete(g.bySeq, seq)
	n := &g.nodes[id]
	for layer := 0; layer <= n.level; layer++ {
		friends := n.friends[layer]
		for _, nb := range friends {
			if g.nodes[nb].deleted || layer >= len(g.nodes[nb].friends) {
				continue
			}
			removeNeighbor(&g.nodes[nb].friends[layer], id)
		}
		if layer == 0 && len(friends) > 1 {
			g.repairOrphans(friends)
		}
	}
	clear(n.vec)
	n.vec = nil
	n.friends = nil
	n.seq = 0
	n.deleted = true
	g.freeList = append(g.freeList, id)
	g.live--

	if g.live == 0 {
		g.entry = -1
		g.maxLayer = 0
		return true
	}
	if id == g.entry {
		g.pickNewEntry()
	}
	return true
}

func (g *hnswGraph) repairOrphans(formerFriends []int32) {
	for i, nb := range formerFriends {
		if g.nodes[nb].deleted || len(g.nodes[nb].friends[0]) > 0 {
			continue
		}
		for j, peer := range formerFriends {
			if i == j || g.nodes[peer].deleted {
				continue
			}
			g.linkNeighbor(nb, peer, 0, hnswMMax0)
			g.linkNeighbor(peer, nb, 0, hnswMMax0)
			break
		}
	}
}

func (g *hnswGraph) pickNewEntry() {
	bestID := int32(-1)
	bestLvl := -1
	for _, id := range g.bySeq {
		if g.nodes[id].level > bestLvl {
			bestLvl = g.nodes[id].level
			bestID = id
		}
	}
	g.entry = bestID
	if bestLvl < 0 {
		bestLvl = 0
	}
	g.maxLayer = bestLvl
}

func (g *hnswGraph) shredAll() {
	for i := range g.nodes {
		if len(g.nodes[i].vec) > 0 {
			clear(g.nodes[i].vec)
			g.nodes[i].vec = nil
		}
		g.nodes[i].friends = nil
		g.nodes[i].deleted = true
	}
	g.bySeq = nil
	g.freeList = nil
	g.entry = -1
	g.maxLayer = 0
	g.live = 0
}

func (g *hnswGraph) search(query []float32, k int) []hnswResult {
	if g.live == 0 || g.entry < 0 || k <= 0 {
		return nil
	}
	ep := g.entry
	if g.maxLayer > 0 {
		ep = g.greedyDescent(query, ep, g.maxLayer, 1)
	}
	ef := max(hnswEfSearch, k)
	cands := g.searchLayer(query, ep, ef, 0)
	if len(cands) > k {
		cands = cands[:k]
	}
	out := make([]hnswResult, len(cands))
	for i, c := range cands {
		out[i] = hnswResult{
			seq:   g.nodes[c.id].seq,
			score: clampCosine(1 - c.dist),
		}
	}
	return out
}

func (g *hnswGraph) greedyDescent(query []float32, ep int32, topLayer, stopLayer int) int32 {
	epDist := unitCosineDist(query, g.nodes[ep].vec)
	for layer := topLayer; layer >= stopLayer; layer-- {
		for {
			improved := false
			for _, nb := range g.nodes[ep].friends[layer] {
				if g.nodes[nb].deleted {
					continue
				}
				d := unitCosineDist(query, g.nodes[nb].vec)
				if d < epDist {
					ep = nb
					epDist = d
					improved = true
				}
			}
			if !improved {
				break
			}
		}
	}
	return ep
}

func (g *hnswGraph) searchLayer(query []float32, ep int32, ef, layer int) []hnswCand {
	visited := make(map[int32]struct{}, ef*4)
	visited[ep] = struct{}{}

	epDist := unitCosineDist(query, g.nodes[ep].vec)
	cands := minCandHeap{{id: ep, dist: epDist}}
	results := maxCandHeap{{id: ep, dist: epDist}}

	for len(cands) > 0 {
		curr := cands.popMin()
		if len(results) >= ef && curr.dist > results[0].dist {
			break
		}
		for _, nb := range g.nodes[curr.id].friends[layer] {
			if _, seen := visited[nb]; seen || g.nodes[nb].deleted {
				continue
			}
			visited[nb] = struct{}{}
			d := unitCosineDist(query, g.nodes[nb].vec)
			if len(results) < ef || d < results[0].dist {
				item := hnswCand{id: nb, dist: d}
				cands.pushMin(item)
				results.pushMax(item)
				if len(results) > ef {
					results.popMax()
				}
			}
		}
	}

	sort.Slice(results, func(i, j int) bool {
		if results[i].dist != results[j].dist {
			return results[i].dist < results[j].dist
		}
		return g.nodes[results[i].id].seq > g.nodes[results[j].id].seq
	})
	return results
}

func hnswLayerMaxDegree(layer int) int {
	if layer == 0 {
		return hnswMMax0
	}
	return hnswM
}

func selectNeighborIDs(cands []hnswCand, maxDeg int) []int32 {
	n := min(len(cands), maxDeg)
	out := make([]int32, n)
	for i := range n {
		out[i] = cands[i].id
	}
	return out
}

func removeNeighbor(friends *[]int32, target int32) {
	s := *friends
	for i, id := range s {
		if id == target {
			last := len(s) - 1
			s[i] = s[last]
			*friends = s[:last]
			return
		}
	}
}

func unitCosineDist(a, b []float32) float32 {
	return 1 - DotProduct(a, b)
}

func clampCosine(sim float32) float32 {
	if math.IsNaN(float64(sim)) || math.IsInf(float64(sim), 0) {
		return 0
	}
	if sim > 1 {
		return 1
	}
	if sim < -1 {
		return -1
	}
	return sim
}

// minCandHeap is a zero-boxing binary min-heap ordered by ascending distance.
type minCandHeap []hnswCand

func (h *minCandHeap) pushMin(c hnswCand) {
	*h = append(*h, c)
	i := len(*h) - 1
	for i > 0 {
		p := (i - 1) / 2
		if (*h)[p].dist <= (*h)[i].dist {
			break
		}
		(*h)[p], (*h)[i] = (*h)[i], (*h)[p]
		i = p
	}
}

func (h *minCandHeap) popMin() hnswCand {
	s := *h
	out := s[0]
	last := len(s) - 1
	s[0] = s[last]
	s = s[:last]
	*h = s
	i, n := 0, len(s)
	for {
		l, r, smallest := 2*i+1, 2*i+2, i
		if l < n && s[l].dist < s[smallest].dist {
			smallest = l
		}
		if r < n && s[r].dist < s[smallest].dist {
			smallest = r
		}
		if smallest == i {
			break
		}
		s[i], s[smallest] = s[smallest], s[i]
		i = smallest
	}
	return out
}

// maxCandHeap is a zero-boxing binary max-heap ordered by descending distance.
type maxCandHeap []hnswCand

func (h *maxCandHeap) pushMax(c hnswCand) {
	*h = append(*h, c)
	i := len(*h) - 1
	for i > 0 {
		p := (i - 1) / 2
		if (*h)[p].dist >= (*h)[i].dist {
			break
		}
		(*h)[p], (*h)[i] = (*h)[i], (*h)[p]
		i = p
	}
}

func (h *maxCandHeap) popMax() hnswCand {
	s := *h
	out := s[0]
	last := len(s) - 1
	s[0] = s[last]
	s = s[:last]
	*h = s
	i, n := 0, len(s)
	for {
		l, r, largest := 2*i+1, 2*i+2, i
		if l < n && s[l].dist > s[largest].dist {
			largest = l
		}
		if r < n && s[r].dist > s[largest].dist {
			largest = r
		}
		if largest == i {
			break
		}
		s[i], s[largest] = s[largest], s[i]
		i = largest
	}
	return out
}
