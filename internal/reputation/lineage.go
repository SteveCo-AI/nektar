package reputation

import (
	"sort"
	"strings"
)

// LineageLink represents one SPV-verified bfinger KindRotate or borg key rotation edge (ParentPub -> ChildPub).
type LineageLink struct {
	ChildPub  string
	ParentPub string
	RootPub   string
	Seq       uint64
}

// LineageGraph resolves rotated <handle>@domain identity keys to a single canonical lineage root
// while enforcing the Anti-Whitewashing invariant: EVERY historical penalty, contradiction, and
// pairwise wash-trading counter travels forward to rotated keys alongside positive history.
type LineageGraph struct {
	rootByPub    map[string]string
	membersByRt  map[string][]string
	activeTipMap map[string]string
}

// NewLineageGraph builds a deterministic cycle-free identity lineage resolver.
func NewLineageGraph(links []LineageLink) *LineageGraph {
	g := &LineageGraph{
		rootByPub:    make(map[string]string, len(links)*2),
		membersByRt:  make(map[string][]string, len(links)),
		activeTipMap: make(map[string]string, len(links)),
	}
	if len(links) == 0 {
		return g
	}
	sorted := append([]LineageLink(nil), links...)
	sort.Slice(sorted, func(i, j int) bool {
		if sorted[i].Seq != sorted[j].Seq {
			return sorted[i].Seq < sorted[j].Seq
		}
		if sorted[i].ParentPub != sorted[j].ParentPub {
			return sorted[i].ParentPub < sorted[j].ParentPub
		}
		return sorted[i].ChildPub < sorted[j].ChildPub
	})

	bestSeq := make(map[string]uint64, len(sorted))
	memberSet := make(map[string]map[string]bool, len(sorted))
	addMember := func(root, pub string) {
		s := memberSet[root]
		if s == nil {
			s = make(map[string]bool, 4)
			memberSet[root] = s
		}
		s[pub] = true
	}

	for _, l := range sorted {
		child := strings.ToLower(strings.TrimSpace(l.ChildPub))
		parent := strings.ToLower(strings.TrimSpace(l.ParentPub))
		if child == "" || parent == "" || child == parent {
			continue
		}
		root := strings.ToLower(strings.TrimSpace(l.RootPub))
		if pRoot, ok := g.rootByPub[parent]; ok && pRoot != "" {
			root = pRoot
		}
		if root == "" {
			root = parent
		}
		// Reject cycle attempts.
		if child == root {
			continue
		}
		// If child already headed a lineage, merge its members into root so rotating onto an
		// existing identity cannot partition or launder past slashes.
		if oldRoot, exists := g.rootByPub[child]; exists && oldRoot != root {
			for m := range memberSet[oldRoot] {
				g.rootByPub[m] = root
				addMember(root, m)
			}
			delete(memberSet, oldRoot)
		}
		g.rootByPub[parent] = root
		g.rootByPub[child] = root
		addMember(root, parent)
		addMember(root, child)
		if l.Seq >= bestSeq[root] {
			bestSeq[root] = l.Seq
			g.activeTipMap[root] = child
		}
	}

	for root, set := range memberSet {
		list := make([]string, 0, len(set))
		for m := range set {
			list = append(list, m)
		}
		sort.Strings(list)
		g.membersByRt[root] = list
	}
	return g
}

// RootOf returns the canonical lineage root pubkey for pub (or normalized pub if unrotated).
func (g *LineageGraph) RootOf(pub string) string {
	p := strings.ToLower(strings.TrimSpace(pub))
	if g == nil || p == "" {
		return p
	}
	if r, ok := g.rootByPub[p]; ok && r != "" {
		return r
	}
	return p
}

// MembersOf returns all known rotated + ancestor pubkeys belonging to pub's lineage (including pub).
func (g *LineageGraph) MembersOf(pub string) []string {
	p := strings.ToLower(strings.TrimSpace(pub))
	if p == "" {
		return nil
	}
	if g == nil {
		return []string{p}
	}
	root := g.RootOf(p)
	if list, ok := g.membersByRt[root]; ok && len(list) > 0 {
		return list
	}
	return []string{p}
}

// ExpandContradictions propagates any contradiction recorded against an old or rotated key across
// all keys in the same identity lineage so key rotation can never shed epistemic contradictions.
func (g *LineageGraph) ExpandContradictions(records []ContradictionRecord) []ContradictionRecord {
	if g == nil || len(g.rootByPub) == 0 || len(records) == 0 {
		return records
	}
	type key struct{ pub, ont string }
	seen := make(map[key]bool, len(records)*2)
	out := make([]ContradictionRecord, 0, len(records)*2)
	for _, c := range records {
		ont := NormalizeOntologyID(c.OntologyID)
		for _, m := range g.MembersOf(c.PeerPub) {
			k := key{pub: m, ont: ont}
			if !seen[k] {
				seen[k] = true
				out = append(out, ContradictionRecord{
					PeerPub:    m,
					OntologyID: ont,
					Seq:        c.Seq,
				})
			}
		}
	}
	return out
}
