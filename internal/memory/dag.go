package memory

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/kryptokrates/nektar/internal/core"
	"github.com/kryptokrates/nektar/internal/policy"
	"github.com/kryptokrates/nektar/internal/store"
)

// LineageNode describes one fragment node in a cryptographic Knowledge DAG.
type LineageNode struct {
	Shard          string                `json:"shard"`
	Seq            int64                 `json:"seq"`
	HDP            string                `json:"hdp"`
	Leaf           string                `json:"leaf"`
	CommitHash     string                `json:"commitHash,omitempty"`
	TransitionHash string                `json:"transitionHash,omitempty"`
	Path           string                `json:"path,omitempty"`
	Snippet        string                `json:"snippet,omitempty"`
	AnchorTxID     string                `json:"anchorTxid,omitempty"`
	Settled        bool                  `json:"settled,omitempty"`
	Class          string                `json:"class"`
	Level          int                   `json:"level"`
	Modality       *core.Modality        `json:"modality,omitempty"`
	CreatedAt      int64                 `json:"createdAt"`
	Forgotten      bool                  `json:"forgotten,omitempty"`
	SupersededBy   int64                 `json:"supersededBy,omitempty"`
	Refines        []core.RefinementEdge `json:"refines,omitempty"`
}

// LineageGraphEdge is one verified directed refinement edge in a LineageReport.
type LineageGraphEdge struct {
	FromShard  string              `json:"fromShard"`
	FromSeq    int64               `json:"fromSeq"`
	ToShard    string              `json:"toShard"`
	ToSeq      int64               `json:"toSeq"`
	Kind       core.RefinementKind `json:"kind"`
	Reason     string              `json:"reason,omitempty"`
	TargetHDP  string              `json:"targetHdp"`
	TargetLeaf string              `json:"targetLeaf,omitempty"`
	Verified   bool                `json:"verified"`
}

// LineageReport returns the verified ancestor & descendant refinement DAG for a fragment.
type LineageReport struct {
	Root        LineageNode        `json:"root"`
	Ancestors   []LineageNode      `json:"ancestors,omitempty"`
	Descendants []LineageNode      `json:"descendants,omitempty"`
	Edges       []LineageGraphEdge `json:"edges,omitempty"`
}

// ResolveAndValidateRefinements normalizes caller-supplied RefinementEdges against persisted fragments,
// fills canonical TargetShard/TargetSeq/TargetHDP/TargetLeaf, rejects missing/forgotten/mismatched targets,
// and verifies the referenced ancestor subgraph is acyclic.
func (s *Service) ResolveAndValidateRefinements(defaultShard string, edges []core.RefinementEdge) ([]core.RefinementEdge, error) {
	if len(edges) == 0 {
		return nil, nil
	}
	if len(edges) > 32 {
		return nil, errors.New("memory: refinement edge count exceeds maximum of 32")
	}
	resolved := make([]core.RefinementEdge, 0, len(edges))
	seen := make(map[string]bool, len(edges))
	for i, e := range edges {
		if strings.TrimSpace(e.TargetShard) == "" {
			e.TargetShard = defaultShard
		}
		if err := ValidateShardName(e.TargetShard, true); err != nil {
			return nil, fmt.Errorf("memory: refinement edge %d invalid targetShard: %w", i, err)
		}
		if e.Kind == "" {
			e.Kind = core.RefinementRefines
		}
		var target store.FragmentRecord
		var err error
		switch {
		case e.TargetSeq > 0:
			target, err = s.db.GetFragment(e.TargetShard, e.TargetSeq)
		case strings.TrimSpace(e.TargetHDP) != "":
			target, err = s.db.GetFragmentByHDP(e.TargetShard, strings.ToLower(strings.TrimSpace(e.TargetHDP)))
		case strings.TrimSpace(e.TargetLeaf) != "":
			target, err = s.db.GetFragmentByLeaf(e.TargetShard, strings.ToLower(strings.TrimSpace(e.TargetLeaf)))
		default:
			return nil, fmt.Errorf("memory: refinement edge %d requires targetSeq, targetHdp, or targetLeaf", i)
		}
		if err != nil {
			return nil, fmt.Errorf("memory: refinement edge %d target not found (%s#%d): %w", i, e.TargetShard, e.TargetSeq, err)
		}
		if target.Forgotten {
			return nil, fmt.Errorf("memory: refinement edge %d cannot reference forgotten fragment %s#%d", i, target.Shard, target.Seq)
		}
		if strings.TrimSpace(e.TargetHDP) != "" && !strings.EqualFold(strings.TrimSpace(e.TargetHDP), target.HDP) {
			return nil, fmt.Errorf("memory: refinement edge %d targetHdp mismatch for %s#%d", i, target.Shard, target.Seq)
		}
		if strings.TrimSpace(e.TargetLeaf) != "" && !strings.EqualFold(strings.TrimSpace(e.TargetLeaf), target.Leaf) {
			return nil, fmt.Errorf("memory: refinement edge %d targetLeaf mismatch for %s#%d", i, target.Shard, target.Seq)
		}
		e.TargetShard = target.Shard
		e.TargetSeq = target.Seq
		e.TargetHDP = target.HDP
		e.TargetLeaf = target.Leaf
		if err := e.Validate(); err != nil {
			return nil, fmt.Errorf("memory: refinement edge %d invalid: %w", i, err)
		}
		dedupKey := fmt.Sprintf("%s#%d|%s", e.TargetShard, e.TargetSeq, e.Kind)
		if seen[dedupKey] {
			continue
		}
		seen[dedupKey] = true

		// Verify existing ancestor graph from target has zero cycles.
		if err := s.checkAncestorAcyclic(target.Shard, target.Seq); err != nil {
			return nil, err
		}
		resolved = append(resolved, e)
	}
	return resolved, nil
}

// ResolveSupersedesEdge turns a legacy Supersedes seq pointer into a cryptographically signed RefinementEdge.
func (s *Service) ResolveSupersedesEdge(shard string, supersedesSeq int64) (*core.RefinementEdge, error) {
	if supersedesSeq <= 0 {
		return nil, nil
	}
	target, err := s.db.GetFragment(shard, supersedesSeq)
	if err != nil {
		return nil, fmt.Errorf("memory: supersedes target %s#%d not found: %w", shard, supersedesSeq, err)
	}
	return &core.RefinementEdge{
		TargetShard: target.Shard,
		TargetSeq:   target.Seq,
		TargetHDP:   target.HDP,
		TargetLeaf:  target.Leaf,
		Kind:        core.RefinementSupersedes,
	}, nil
}

func (s *Service) checkAncestorAcyclic(startShard string, startSeq int64) error {
	const (
		unvisited = 0
		visiting  = 1
		visited   = 2
	)
	color := make(map[string]int)
	var dfs func(sh string, sq int64) error
	dfs = func(sh string, sq int64) error {
		key := fmt.Sprintf("%s#%d", sh, sq)
		if color[key] == visiting {
			return fmt.Errorf("memory: refinement DAG cycle detected at %s", key)
		}
		if color[key] == visited {
			return nil
		}
		color[key] = visiting
		if err := s.visitRefinementParents(sh, sq, dfs); err != nil {
			return err
		}
		color[key] = visited
		return nil
	}
	return dfs(startShard, startSeq)
}

func (s *Service) loadFragmentRefines(sh string, sq int64) []core.RefinementEdge {
	rec, err := s.db.GetFragment(sh, sq)
	if err != nil || len(rec.Provenance) == 0 {
		return nil
	}
	prov, pErr := core.ParseProvenance(rec.Provenance)
	if pErr != nil {
		return nil
	}
	return prov.Refines
}

func (s *Service) visitRefinementParents(sh string, sq int64, dfs func(string, int64) error) error {
	for _, e := range s.loadFragmentRefines(sh, sq) {
		if e.TargetSeq <= 0 {
			continue
		}
		tShard := e.TargetShard
		if tShard == "" {
			tShard = sh
		}
		if err := dfs(tShard, e.TargetSeq); err != nil {
			return err
		}
	}
	return nil
}

func collectProvenanceKind(shard string, kind core.RefinementKind, r store.FragmentRecord, hdpToSeq map[string]int64, out map[int64]int64) {
	if len(r.Provenance) == 0 {
		return
	}
	prov, pErr := core.ParseProvenance(r.Provenance)
	if pErr != nil {
		return
	}
	for _, e := range prov.Refines {
		if e.Kind != kind {
			continue
		}
		tShard := e.TargetShard
		if tShard == "" {
			tShard = r.Shard
		}
		if tShard != shard {
			continue
		}
		tSeq := e.TargetSeq
		if tSeq <= 0 && e.TargetHDP != "" {
			tSeq = hdpToSeq[strings.ToLower(e.TargetHDP)]
		}
		if tSeq > 0 && r.Seq > out[tSeq] {
			out[tSeq] = r.Seq
		}
	}
}

func (s *Service) anchorHeightMap(shard string) map[int64]int64 {
	m := make(map[int64]int64)
	if anchors, err := s.db.ListAnchors(shard); err == nil {
		for _, a := range anchors {
			if a.BlockHeight > 0 {
				m[a.N] = a.BlockHeight
			}
		}
	}
	return m
}

func visibleAtBlockHeight(r store.FragmentRecord, heights map[int64]int64, maxBlockHeight int64) bool {
	if maxBlockHeight <= 0 {
		return true
	}
	if r.BatchN < 0 {
		return false
	}
	h := heights[r.BatchN]
	return h > 0 && h <= maxBlockHeight
}

// CollectSupersededSeqs returns a map targetSeq -> newest superseding seq across both legacy
// Supersedes columns, cryptographically signed Provenance.Refines edges of kind "supersedes",
// and cross-shard __revocations__ retraction vertices.
func (s *Service) CollectSupersededSeqs(shard string) map[int64]int64 {
	return s.CollectSupersededSeqsAtHeight(shard, 0)
}

// CollectSupersededSeqsAtHeight returns targetSeq -> superseding seq restricted to revisions
// anchored at block height <= maxBlockHeight (or all active revisions when maxBlockHeight <= 0).
func (s *Service) CollectSupersededSeqsAtHeight(shard string, maxBlockHeight int64) map[int64]int64 {
	out := make(map[int64]int64)
	records, err := s.db.ListFragments(shard)
	if err != nil {
		return out
	}
	heights := s.anchorHeightMap(shard)
	hdpToSeq := make(map[string]int64, len(records))
	for _, r := range records {
		hdpToSeq[strings.ToLower(r.HDP)] = r.Seq
	}
	for _, r := range records {
		if !visibleAtBlockHeight(r, heights, maxBlockHeight) {
			continue
		}
		if maxBlockHeight <= 0 && r.Forgotten {
			continue
		}
		if r.Supersedes > 0 && r.Seq > out[r.Supersedes] {
			out[r.Supersedes] = r.Seq
		}
		collectProvenanceKind(shard, core.RefinementSupersedes, r, hdpToSeq, out)
	}
	if shard != RevocationsShard {
		s.collectCrossShardRetractions(shard, hdpToSeq, maxBlockHeight, out)
	}
	return out
}

func (s *Service) collectCrossShardRetractions(shard string, hdpToSeq map[string]int64, maxBlockHeight int64, out map[int64]int64) {
	revs, err := s.db.ListFragments(RevocationsShard)
	if err != nil || len(revs) == 0 {
		return
	}
	revHeights := s.anchorHeightMap(RevocationsShard)
	for _, rv := range revs {
		if rv.Forgotten || !visibleAtBlockHeight(rv, revHeights, maxBlockHeight) {
			continue
		}
		collectProvenanceKind(shard, core.RefinementSupersedes, rv, hdpToSeq, out)
	}
}

// CollectContradictedSeqsAtHeight returns targetSeq -> newest active non-superseded contradicting seq
// restricted to fragments anchored at <= maxBlockHeight (or all active fragments when maxBlockHeight <= 0).
func (s *Service) CollectContradictedSeqsAtHeight(shard string, maxBlockHeight int64) map[int64]int64 {
	out := make(map[int64]int64)
	records, err := s.db.ListFragments(shard)
	if err != nil {
		return out
	}
	sup := s.CollectSupersededSeqsAtHeight(shard, maxBlockHeight)
	heights := s.anchorHeightMap(shard)
	hdpToSeq := make(map[string]int64, len(records))
	for _, r := range records {
		hdpToSeq[strings.ToLower(r.HDP)] = r.Seq
	}
	for _, r := range records {
		if r.Forgotten || sup[r.Seq] > 0 || !visibleAtBlockHeight(r, heights, maxBlockHeight) {
			continue
		}
		collectProvenanceKind(shard, core.RefinementContradicts, r, hdpToSeq, out)
	}
	return out
}

// HasUnresolvedContradiction walks (shard, seq) and its transitive ancestor Refines lineage (§15)
// reporting whether (shard, seq) or an inherited premise has an active unresolved RefinementContradicts edge.
func (s *Service) HasUnresolvedContradiction(shard string, seq int64) (bool, string) {
	return s.HasUnresolvedContradictionAtHeight(shard, seq, 0)
}

// HasUnresolvedContradictionAtHeight evaluates §15 ancestor consistency at consensus height maxBlockHeight (0 = tip).
func (s *Service) HasUnresolvedContradictionAtHeight(shard string, seq int64, maxBlockHeight int64) (bool, string) {
	visited := make(map[string]bool)
	contraCache := make(map[string]map[int64]int64)
	getContra := func(sh string) map[int64]int64 {
		m, ok := contraCache[sh]
		if !ok {
			m = s.CollectContradictedSeqsAtHeight(sh, maxBlockHeight)
			contraCache[sh] = m
		}
		return m
	}
	type node struct {
		sh string
		sq int64
	}
	queue := []node{{sh: shard, sq: seq}}
	visited[fmt.Sprintf("%s#%d", shard, seq)] = true
	for len(queue) > 0 {
		cur := queue[0]
		queue = queue[1:]
		if bySeq := getContra(cur.sh)[cur.sq]; bySeq > 0 {
			return true, fmt.Sprintf("%s#%d contradicted by %s#%d", cur.sh, cur.sq, cur.sh, bySeq)
		}
		for _, e := range s.loadFragmentRefines(cur.sh, cur.sq) {
			if e.Kind == core.RefinementSupersedes || e.Kind == core.RefinementContradicts || e.TargetSeq <= 0 {
				continue
			}
			tShard := e.TargetShard
			if tShard == "" {
				tShard = cur.sh
			}
			key := fmt.Sprintf("%s#%d", tShard, e.TargetSeq)
			if !visited[key] {
				visited[key] = true
				queue = append(queue, node{sh: tShard, sq: e.TargetSeq})
			}
		}
	}
	return false, ""
}

// IsSupersededCryptographically reports whether (shard, seq) has been superseded via either
// a signed Provenance.Refines supersedes edge or the legacy Supersedes column.
func (s *Service) IsSupersededCryptographically(shard string, seq int64) (int64, bool) {
	sup := s.CollectSupersededSeqs(shard)
	if newer, ok := sup[seq]; ok && newer > 0 {
		return newer, true
	}
	return 0, false
}

// Lineage returns the verified ancestor & descendant refinement DAG for (shard, seq).
func (s *Service) Lineage(ctx context.Context, shard string, seq int64) (*LineageReport, error) {
	return s.LineageAuthorized(ctx, shard, seq, ownerPrincipal())
}

type lineageWalker struct {
	svc        *Service
	principal  policy.Principal
	isOp       bool
	supByShard map[string]map[int64]int64
	visitedAnc map[string]bool
	rep        *LineageReport
}

func (w *lineageWalker) getSup(sh string, sq int64) int64 {
	m, ok := w.supByShard[sh]
	if !ok {
		m = w.svc.CollectSupersededSeqs(sh)
		w.supByShard[sh] = m
	}
	return m[sq]
}

func (w *lineageWalker) canRead(r store.FragmentRecord) bool {
	if w.isOp {
		return true
	}
	dec, aErr := w.svc.AuthorizeAction(w.principal, "read", policy.Resource{
		Type:  "Fragment",
		ID:    fmt.Sprintf("%s#%d", r.Shard, r.Seq),
		Level: int64(r.Level),
		Shard: r.Shard,
		Class: r.Class,
	})
	return aErr == nil && dec.Allow
}

func (w *lineageWalker) toNode(r store.FragmentRecord) LineageNode {
	node := LineageNode{
		Shard:          r.Shard,
		Seq:            r.Seq,
		HDP:            r.HDP,
		Leaf:           r.Leaf,
		CommitHash:     r.CommitHash,
		TransitionHash: r.TransitionHash,
		Path:           r.Path,
		AnchorTxID:     r.AnchorTxID,
		Class:          r.Class,
		Level:          r.Level,
		CreatedAt:      r.CreatedAt,
		Forgotten:      r.Forgotten,
		SupersededBy:   w.getSup(r.Shard, r.Seq),
	}
	if len(r.Provenance) > 0 {
		if prov, pErr := core.ParseProvenance(r.Provenance); pErr == nil {
			node.Modality = prov.Modality
			node.Refines = prov.Refines
		}
	}
	// Ensure legacy Supersedes seq links also appear as refinement edges if absent.
	if r.Supersedes > 0 {
		hasSup := false
		for _, e := range node.Refines {
			if e.TargetSeq == r.Supersedes && (e.TargetShard == "" || e.TargetShard == r.Shard) {
				hasSup = true
				break
			}
		}
		if !hasSup {
			node.Refines = append(node.Refines, core.RefinementEdge{
				TargetShard: r.Shard,
				TargetSeq:   r.Supersedes,
				Kind:        core.RefinementSupersedes,
			})
		}
	}
	return node
}

func (w *lineageWalker) walkAncestors(cur LineageNode) {
	for _, e := range cur.Refines {
		tShard := e.TargetShard
		if tShard == "" {
			tShard = cur.Shard
		}
		var target store.FragmentRecord
		var gErr error
		switch {
		case e.TargetSeq > 0:
			target, gErr = w.svc.db.GetFragment(tShard, e.TargetSeq)
		case e.TargetHDP != "":
			target, gErr = w.svc.db.GetFragmentByHDP(tShard, strings.ToLower(e.TargetHDP))
		default:
			continue
		}
		verified := gErr == nil &&
			(e.TargetHDP == "" || strings.EqualFold(e.TargetHDP, target.HDP)) &&
			(e.TargetLeaf == "" || strings.EqualFold(e.TargetLeaf, target.Leaf))
		w.rep.Edges = append(w.rep.Edges, LineageGraphEdge{
			FromShard:  cur.Shard,
			FromSeq:    cur.Seq,
			ToShard:    tShard,
			ToSeq:      target.Seq,
			Kind:       e.Kind,
			Reason:     e.Reason,
			TargetHDP:  e.TargetHDP,
			TargetLeaf: e.TargetLeaf,
			Verified:   verified,
		})
		if gErr != nil || !w.canRead(target) {
			continue
		}
		key := fmt.Sprintf("%s#%d", target.Shard, target.Seq)
		if w.visitedAnc[key] {
			continue
		}
		w.visitedAnc[key] = true
		tNode := w.toNode(target)
		w.rep.Ancestors = append(w.rep.Ancestors, tNode)
		w.walkAncestors(tNode)
	}
}

func (w *lineageWalker) collectDescendants(shard string, rootRec store.FragmentRecord) {
	allFrags, err := w.svc.db.ListFragments(shard)
	if err != nil {
		return
	}
	descSet := map[string]bool{fmt.Sprintf("%s#%d", rootRec.Shard, rootRec.Seq): true}
	changed := true
	for changed {
		changed = false
		for _, f := range allFrags {
			if w.tryMatchDescendant(f, rootRec.HDP, descSet) {
				changed = true
			}
		}
	}
}

func (w *lineageWalker) tryMatchDescendant(f store.FragmentRecord, rootHDP string, descSet map[string]bool) bool {
	fkey := fmt.Sprintf("%s#%d", f.Shard, f.Seq)
	if descSet[fkey] || !w.canRead(f) {
		return false
	}
	node := w.toNode(f)
	matched := false
	for _, e := range node.Refines {
		tShard := e.TargetShard
		if tShard == "" {
			tShard = f.Shard
		}
		tKey := fmt.Sprintf("%s#%d", tShard, e.TargetSeq)
		if !descSet[tKey] && (!strings.EqualFold(e.TargetHDP, rootHDP) || e.TargetHDP == "") {
			continue
		}
		matched = true
		tRec, tErr := w.svc.db.GetFragment(tShard, e.TargetSeq)
		verified := tErr == nil &&
			(e.TargetHDP == "" || strings.EqualFold(e.TargetHDP, tRec.HDP)) &&
			(e.TargetLeaf == "" || strings.EqualFold(e.TargetLeaf, tRec.Leaf))
		w.rep.Edges = append(w.rep.Edges, LineageGraphEdge{
			FromShard:  f.Shard,
			FromSeq:    f.Seq,
			ToShard:    tShard,
			ToSeq:      e.TargetSeq,
			Kind:       e.Kind,
			Reason:     e.Reason,
			TargetHDP:  e.TargetHDP,
			TargetLeaf: e.TargetLeaf,
			Verified:   verified,
		})
	}
	if !matched {
		return false
	}
	descSet[fkey] = true
	w.rep.Descendants = append(w.rep.Descendants, node)
	return true
}

// LineageAuthorized enforces Cedar read authorization and returns the verified cryptographic
// Knowledge DAG rooted at (shard, seq).
func (s *Service) LineageAuthorized(_ context.Context, shard string, seq int64, principal policy.Principal) (*LineageReport, error) {
	isOp := isOperatorPrincipal(principal)
	if err := ValidateShardName(shard, isOp); err != nil {
		return nil, err
	}
	if principal.ID == "" {
		principal = ownerPrincipal()
	}
	rootRec, err := s.db.GetFragment(shard, seq)
	if err != nil {
		return nil, err
	}
	w := &lineageWalker{
		svc:        s,
		principal:  principal,
		isOp:       isOp,
		supByShard: map[string]map[int64]int64{shard: s.CollectSupersededSeqs(shard)},
		visitedAnc: map[string]bool{fmt.Sprintf("%s#%d", rootRec.Shard, rootRec.Seq): true},
		rep:        &LineageReport{},
	}
	if !w.canRead(rootRec) {
		return nil, fmt.Errorf("memory: cedar policy denied lineage read on %s#%d", rootRec.Shard, rootRec.Seq)
	}
	rootNode := w.toNode(rootRec)
	w.rep.Root = rootNode
	w.walkAncestors(rootNode)
	w.collectDescendants(shard, rootRec)
	return w.rep, nil
}

// LineageWithTextAuthorized returns LineageAuthorized enriched with decrypted plaintext snippets
// and BSV anchor settlement status for each readable node when includeText is true.
func (s *Service) LineageWithTextAuthorized(
	ctx context.Context,
	shard string,
	seq int64,
	principal policy.Principal,
	includeText bool,
) (*LineageReport, error) {
	rep, err := s.LineageAuthorized(ctx, shard, seq, principal)
	if err != nil || rep == nil {
		return rep, err
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if principal.ID == "" {
		principal = ownerPrincipal()
	}
	settledByBatch := make(map[string]map[int64]bool)
	openOpts := openPlaintextOpts{
		principal: principal,
		callerPub: s.port.IdentityPubHex(),
	}
	enrich := func(n *LineageNode) {
		if n == nil {
			return
		}
		f, fErr := s.db.GetFragment(n.Shard, n.Seq)
		if fErr != nil {
			return
		}
		if f.AnchorTxID != "" && n.AnchorTxID == "" {
			n.AnchorTxID = f.AnchorTxID
		}
		if f.BatchN >= 0 {
			bm, ok := settledByBatch[n.Shard]
			if !ok {
				bm = make(map[int64]bool)
				if anchors, aErr := s.db.ListAnchorSummaries(n.Shard); aErr == nil {
					for _, a := range anchors {
						bm[a.N] = a.Settled
					}
				}
				settledByBatch[n.Shard] = bm
			}
			n.Settled = bm[f.BatchN]
		}
		if includeText && !f.Forgotten {
			if pt, ok := s.openFragmentPlaintext(ctx, f, openOpts); ok {
				n.Snippet = strings.TrimSpace(string(pt))
			}
		}
	}
	enrich(&rep.Root)
	for i := range rep.Ancestors {
		enrich(&rep.Ancestors[i])
	}
	for i := range rep.Descendants {
		enrich(&rep.Descendants[i])
	}
	return rep, nil
}
