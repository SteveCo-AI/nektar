package memory

import (
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/kryptokrates/nektar/internal/contracts"
	"github.com/kryptokrates/nektar/internal/core"
	"github.com/kryptokrates/nektar/internal/policy"
	"github.com/kryptokrates/nektar/internal/reasoning"
	"github.com/kryptokrates/nektar/internal/store"
)

var tagInstanceDAGSigV1 = []byte("nektar:instancedag-sig:v1")

// InstanceDAGOptions configures predicate, class, and context projection for G(I, Psi) (§17).
type InstanceDAGOptions struct {
	Predicates  []string
	ClassFilter string
	ContextTag  string
}

// InstanceDAGVertex is one predicate-selected vertex in an anchored InstanceDAG (§17)
// together with its Merkle batch inclusion proof and MMR batch-accumulator inclusion proof.
type InstanceDAGVertex struct {
	Shard          string                  `json:"shard"`
	Seq            int64                   `json:"seq"`
	AORGKind       core.AORGKind           `json:"aorgKind,omitempty"`
	HDP            string                  `json:"hdp"`
	Leaf           string                  `json:"leaf"`
	BatchN         int64                   `json:"batchN"`
	BatchSize      int                     `json:"batchSize"`
	BatchRoot      string                  `json:"batchRoot"`
	AnchorTxID     string                  `json:"anchorTxid"`
	MatchedAtoms   []string                `json:"matchedAtoms,omitempty"`
	Refines        []core.RefinementEdge   `json:"refines,omitempty"`
	BatchProof     *core.MerkleProof       `json:"batchProof"`
	BatchMMRProof  *core.MMRInclusionProof `json:"batchMmrProof,omitempty"`
}

// InstanceDAGBundle is a self-contained, predicate-filtered, cryptographically signed AORG subgraph G(I, Psi) (§17)
// verifiable offline against HeadMMRRoot and IssuerPub without access to unselected private fragments.
type InstanceDAGBundle struct {
	Shard        string              `json:"shard"`
	Predicates   []string            `json:"predicates,omitempty"`
	ClassFilter  string              `json:"classFilter,omitempty"`
	ContextTag   string              `json:"contextTag,omitempty"`
	ScopedRules  []string            `json:"scopedRules,omitempty"`
	HeadMMRRoot  string              `json:"headMmrRoot"`
	BatchCount   int                 `json:"batchCount"`
	Timestamp    int64               `json:"timestamp,omitempty"`
	BundleDigest string              `json:"bundleDigest,omitempty"`
	IssuerPub    string              `json:"issuerPub,omitempty"`
	IssuerSig    string              `json:"issuerSig,omitempty"`
	Vertices     []InstanceDAGVertex `json:"vertices"`
	Edges        []LineageGraphEdge  `json:"edges,omitempty"`
}

// ComputeInstanceDAGDigest computes H(G'_{A'} || Psi || tau) over the canonical unsigned InstanceDAGBundle (§17).
func ComputeInstanceDAGDigest(b InstanceDAGBundle) ([]byte, error) {
	b.BundleDigest = ""
	b.IssuerPub = ""
	b.IssuerSig = ""
	raw, err := core.CanonicalJSON(b)
	if err != nil {
		return nil, err
	}
	return core.DSHA256(core.Concat(tagInstanceDAGSigV1, raw)), nil
}

// InstanceDAG extracts the anchored, Cedar-authorized, predicate-filtered AORG subgraph G(I, Psi) (§17)
// with Merkle batch inclusion and MMR accumulator proofs for every selected vertex.
func (s *Service) InstanceDAG(ctx context.Context, shard string, predicates []string) (*InstanceDAGBundle, error) {
	return s.InstanceDAGAuthorized(ctx, shard, predicates, ownerPrincipal())
}

// InstanceDAGAuthorized enforces Cedar + PolicyDAG read authorization and strict upward premise closure when projecting G(I, Psi) (§17).
func (s *Service) InstanceDAGAuthorized(
	ctx context.Context,
	shard string,
	predicates []string,
	principal policy.Principal,
) (*InstanceDAGBundle, error) {
	return s.InstanceDAGWithOptions(ctx, shard, InstanceDAGOptions{Predicates: predicates}, principal)
}

// InstanceDAGWithOptions projects G(I, Psi) with optional class/context scoping, strict upward premise closure,
// and agent signature sigma_{A'} = Sign_{sk_{A'}}(H(G'_{A'} || Psi || tau)) (§17).
func (s *Service) InstanceDAGWithOptions(
	ctx context.Context,
	shard string,
	opts InstanceDAGOptions,
	principal policy.Principal,
) (*InstanceDAGBundle, error) {
	if err := ValidateShardName(shard, false); err != nil {
		return nil, err
	}
	if principal.ID == "" {
		principal = ownerPrincipal()
	}
	predFilter := make(map[string]bool, len(opts.Predicates))
	var normPreds []string
	for _, p := range opts.Predicates {
		clean := strings.TrimSpace(p)
		if clean != "" && !predFilter[clean] {
			predFilter[clean] = true
			normPreds = append(normPreds, clean)
		}
	}

	anchors, err := s.db.ListAnchors(shard)
	if err != nil {
		return nil, err
	}
	if len(anchors) == 0 {
		out := &InstanceDAGBundle{
			Shard:       shard,
			Predicates:  normPreds,
			ClassFilter: strings.TrimSpace(opts.ClassFilter),
			ContextTag:  strings.TrimSpace(opts.ContextTag),
			Timestamp:   time.Now().Unix(),
		}
		_ = s.signInstanceDAGBundle(ctx, out)
		return out, nil
	}
	anchorByN := make(map[int64]store.BatchAnchor, len(anchors))
	batchRoots := make([][]byte, 0, len(anchors))
	for _, a := range anchors {
		anchorByN[a.N] = a
		rb, dErr := hex.DecodeString(a.RootHex)
		if dErr != nil || len(rb) != 32 {
			return nil, fmt.Errorf("memory: invalid batch root hex at %s#%d", shard, a.N)
		}
		batchRoots = append(batchRoots, rb)
	}
	mmr, err := core.NewMMR(batchRoots)
	if err != nil {
		return nil, err
	}
	headMMRHex := core.ToHex(mmr.Root())

	records, err := s.db.ListFragments(shard)
	if err != nil {
		return nil, err
	}
	sup := s.CollectSupersededSeqs(shard)
	recBySeq := make(map[int64]store.FragmentRecord, len(records))
	for _, r := range records {
		recBySeq[r.Seq] = r
	}

	selected, atomsBySeq := s.selectInstanceDAGSeqs(ctx, shard, records, sup, predFilter, opts, principal)
	s.expandInstanceDAGAncestors(shard, recBySeq, sup, principal, selected)
	s.pruneUnauthorizedDerivedVertices(shard, principal, selected)

	batchLeavesCache := make(map[int64][][]byte)
	var vertices []InstanceDAGVertex
	var edges []LineageGraphEdge
	for _, r := range records {
		if !selected[r.Seq] || r.BatchN < 0 {
			continue
		}
		v, vEdges, bErr := s.buildInstanceDAGVertex(shard, r, anchorByN, mmr, batchLeavesCache, atomsBySeq[r.Seq], selected)
		if bErr != nil {
			return nil, bErr
		}
		vertices = append(vertices, v)
		edges = append(edges, vEdges...)
	}
	out := &InstanceDAGBundle{
		Shard:       shard,
		Predicates:  normPreds,
		ClassFilter: strings.TrimSpace(opts.ClassFilter),
		ContextTag:  strings.TrimSpace(opts.ContextTag),
		ScopedRules: s.collectScopedInstanceRules(predFilter),
		HeadMMRRoot: headMMRHex,
		BatchCount:  len(anchors),
		Timestamp:   time.Now().Unix(),
		Vertices:    vertices,
		Edges:       edges,
	}
	if err := s.signInstanceDAGBundle(ctx, out); err != nil {
		return nil, err
	}
	return out, nil
}

func (s *Service) signInstanceDAGBundle(ctx context.Context, out *InstanceDAGBundle) error {
	if out == nil || s == nil || s.port == nil {
		return nil
	}
	pub, _ := s.port.SigningPubKey(ctx)
	if pub == nil {
		return nil
	}
	dig, err := ComputeInstanceDAGDigest(*out)
	if err != nil {
		return err
	}
	sig, err := s.port.SignDigest(ctx, dig)
	if err != nil {
		return err
	}
	out.BundleDigest = core.ToHex(dig)
	out.IssuerPub = hex.EncodeToString(pub.Compressed())
	out.IssuerSig = hex.EncodeToString(sig)
	return nil
}

func (s *Service) collectScopedInstanceRules(predFilter map[string]bool) []string {
	rules := s.CommittedRules()
	if len(rules) == 0 {
		return nil
	}
	var out []string
	for _, cr := range rules {
		rt := strings.TrimSpace(cr.RuleText)
		if rt == "" {
			continue
		}
		if len(predFilter) == 0 {
			out = append(out, rt)
			continue
		}
		for p := range predFilter {
			if strings.Contains(rt, p+"(") {
				out = append(out, rt)
				break
			}
		}
	}
	return out
}

func matchesInstanceContextTag(r store.FragmentRecord, pt string, ctxTag string) bool {
	tag := strings.ToLower(strings.TrimSpace(ctxTag))
	if tag == "" {
		return true
	}
	if strings.Contains(strings.ToLower(r.Path), tag) || strings.EqualFold(r.Class, tag) {
		return true
	}
	if len(r.Provenance) > 0 {
		if prov, err := core.ParseProvenance(r.Provenance); err == nil && prov.Modality != nil {
			if strings.Contains(strings.ToLower(prov.Modality.Kind), tag) || strings.Contains(strings.ToLower(prov.Modality.Qualifier), tag) {
				return true
			}
		}
	}
	return strings.Contains(strings.ToLower(pt), tag)
}

func (s *Service) selectInstanceDAGSeqs(
	ctx context.Context,
	shard string,
	records []store.FragmentRecord,
	sup map[int64]int64,
	predFilter map[string]bool,
	opts InstanceDAGOptions,
	principal policy.Principal,
) (map[int64]bool, map[int64][]string) {
	classFilter := strings.TrimSpace(opts.ClassFilter)
	ctxTag := strings.TrimSpace(opts.ContextTag)
	selected := make(map[int64]bool)
	atomsBySeq := make(map[int64][]string)
	openOpts := openPlaintextOpts{principal: principal, callerPub: s.port.IdentityPubHex()}
	spvState := &recallBuildState{
		verifySPV: true,
		spvMemos:  make(map[recallBatchKey]*contracts.AnchorBatchMemo),
	}
	for _, r := range records {
		if r.Forgotten || r.BatchN < 0 || sup[r.Seq] > 0 {
			continue
		}
		if classFilter != "" && !strings.EqualFold(r.Class, classFilter) {
			continue
		}
		if contra, _ := s.HasUnresolvedContradiction(shard, r.Seq); contra {
			continue
		}
		if !s.authorizeRecallRecord("", principal, "read", r) {
			s.logAccessEvent(ctx, "read", shard, r.Seq, principal, false)
			continue
		}
		if !verifyStoredFragmentLeaf(r) {
			continue
		}
		// Paper §6 & §13 Verify-Before-Decrypt: anchored InstanceDAG vertices MUST pass SPV before opening plaintext.
		if _, okSPV := s.verifyRecallRecordSPV(ctx, r, spvState); !okSPV {
			continue
		}
		pt, ok := s.openFragmentPlaintext(ctx, r, openOpts)
		if !ok {
			continue
		}
		if !matchesInstanceContextTag(r, string(pt), ctxTag) {
			continue
		}
		s.logAccessEvent(ctx, "read", shard, r.Seq, principal, true)
		matched := extractMatchingInstanceAtoms(s.appendAcceptedEdgeAtoms(shard, r.Seq, string(pt)), predFilter)
		if len(predFilter) > 0 && len(matched) == 0 {
			continue
		}
		selected[r.Seq] = true
		atomsBySeq[r.Seq] = matched
	}
	return selected, atomsBySeq
}

func extractMatchingInstanceAtoms(text string, predFilter map[string]bool) []string {
	var out []string
	seen := make(map[string]bool)
	checkAtomStr := func(str string) {
		open := strings.IndexByte(str, '(')
		if open <= 0 {
			return
		}
		pred := strings.TrimSpace(str[:open])
		if len(predFilter) > 0 && !predFilter[pred] {
			return
		}
		if !seen[str] {
			seen[str] = true
			out = append(out, str)
		}
	}
	for line := range strings.SplitSeq(text, "\n") {
		if atom, okA := reasoning.ParseGroundFact(line); okA {
			checkAtomStr(atom.String())
		} else if tr, okT := reasoning.ParseNTripleLine(line); okT {
			if atoms, aErr := tr.ToMangleAtoms(); aErr == nil {
				for _, as := range atoms {
					if parsed, okP := reasoning.ParseGroundFact(as); okP {
						checkAtomStr(parsed.String())
					}
				}
			}
		}
	}
	return out
}

func (s *Service) expandInstanceDAGAncestors(
	shard string,
	recBySeq map[int64]store.FragmentRecord,
	sup map[int64]int64,
	principal policy.Principal,
	selected map[int64]bool,
) {
	var queue []int64
	for sq := range selected {
		queue = append(queue, sq)
	}
	for len(queue) > 0 {
		cur := queue[0]
		queue = queue[1:]
		for _, e := range s.loadFragmentRefines(shard, cur) {
			if (e.TargetShard != "" && e.TargetShard != shard) || e.TargetSeq <= 0 || selected[e.TargetSeq] {
				continue
			}
			anc, ok := recBySeq[e.TargetSeq]
			if !ok || anc.Forgotten || anc.BatchN < 0 || sup[anc.Seq] > 0 {
				continue
			}
			if !s.authorizeRecallRecord("", principal, "read", anc) {
				continue
			}
			selected[anc.Seq] = true
			queue = append(queue, anc.Seq)
		}
	}
}

// pruneUnauthorizedDerivedVertices enforces §17 upward premise closure: if a selected vertex v_j derives
// from or refines any premise v_i (same-shard or cross-shard) for which principal lacks read clearance,
// v_j (and any vertex transitively derived from v_j) is evicted from selected!
func (s *Service) pruneUnauthorizedDerivedVertices(
	shard string,
	principal policy.Principal,
	selected map[int64]bool,
) {
	if isOperatorPrincipal(principal) || len(selected) == 0 {
		return
	}
	for changed := true; changed; {
		changed = false
		for seq := range selected {
			if s.hasUnauthorizedPremise(shard, seq, principal, selected) {
				delete(selected, seq)
				changed = true
			}
		}
	}
}

func (s *Service) hasUnauthorizedPremise(shard string, seq int64, principal policy.Principal, selected map[int64]bool) bool {
	for _, e := range s.loadFragmentRefines(shard, seq) {
		if e.Kind == core.RefinementSupersedes || e.Kind == core.RefinementContradicts || e.TargetSeq <= 0 {
			continue
		}
		tShard := strings.TrimSpace(e.TargetShard)
		if tShard == "" {
			tShard = shard
		}
		if IsSystemShard(tShard) {
			continue
		}
		if tShard == shard && !selected[e.TargetSeq] {
			return true
		}
		tgt, err := s.db.GetFragment(tShard, e.TargetSeq)
		if err != nil || tgt.Forgotten || !s.authorizeRecallRecord("", principal, "read", tgt) {
			return true
		}
	}
	return false
}

func (s *Service) buildInstanceDAGVertex(
	shard string,
	r store.FragmentRecord,
	anchorByN map[int64]store.BatchAnchor,
	mmr *core.MMR,
	batchLeavesCache map[int64][][]byte,
	matchedAtoms []string,
	selected map[int64]bool,
) (InstanceDAGVertex, []LineageGraphEdge, error) {
	anc, ok := anchorByN[r.BatchN]
	if !ok {
		return InstanceDAGVertex{}, nil, fmt.Errorf("memory: missing anchor %s#%d", shard, r.BatchN)
	}
	leaves, okL := batchLeavesCache[r.BatchN]
	if !okL {
		lh, lErr := s.db.ListBatchLeafHashes(shard, r.BatchN)
		if lErr != nil {
			return InstanceDAGVertex{}, nil, lErr
		}
		leaves = make([][]byte, len(lh))
		for i, hx := range lh {
			b, dErr := hex.DecodeString(hx)
			if dErr != nil {
				return InstanceDAGVertex{}, nil, dErr
			}
			leaves[i] = b
		}
		batchLeavesCache[r.BatchN] = leaves
	}
	mp, err := core.ComputeMerkleProof(leaves, r.LeafIndex)
	if err != nil {
		return InstanceDAGVertex{}, nil, err
	}
	mmrProof, err := mmr.ProveInclusion(uint64(r.BatchN))
	if err != nil {
		return InstanceDAGVertex{}, nil, err
	}
	refines := s.loadFragmentRefines(shard, r.Seq)
	var vEdges []LineageGraphEdge
	for _, e := range refines {
		tShard := e.TargetShard
		if tShard == "" {
			tShard = shard
		}
		if tShard == shard && selected[e.TargetSeq] {
			vEdges = append(vEdges, LineageGraphEdge{
				FromShard:       shard,
				FromSeq:         r.Seq,
				SourceClaim:     e.SourceClaim,
				ToShard:         tShard,
				ToSeq:           e.TargetSeq,
				TargetClaim:     e.TargetClaim,
				Kind:            e.Kind,
				Reason:          e.Reason,
				TargetHDP:       e.TargetHDP,
				TargetLeaf:      e.TargetLeaf,
				TargetClaimHash: e.TargetClaimHash,
				Verified:        true,
			})
		}
	}
	return InstanceDAGVertex{
		Shard:         shard,
		Seq:           r.Seq,
		AORGKind:      core.ClassifyAORGKind(refines),
		HDP:           r.HDP,
		Leaf:          r.Leaf,
		BatchN:        r.BatchN,
		BatchSize:     anc.Size,
		BatchRoot:     anc.RootHex,
		AnchorTxID:    anc.TxID,
		MatchedAtoms:  matchedAtoms,
		Refines:       refines,
		BatchProof:    mp,
		BatchMMRProof: mmrProof,
	}, vEdges, nil
}

// VerifyInstanceDAG cryptographically verifies offline that every vertex in bundle belongs to its
// anchored batch Merkle root (with CVE-2012-2459 height bound) and that every batch root belongs
// to bundle.HeadMMRRoot (§17).
func VerifyInstanceDAG(bundle *InstanceDAGBundle) error {
	if bundle == nil {
		return errors.New("memory: nil InstanceDAGBundle")
	}
	if len(bundle.Vertices) == 0 {
		return nil
	}
	headMMRBytes, err := hex.DecodeString(strings.TrimSpace(bundle.HeadMMRRoot))
	if err != nil || len(headMMRBytes) != 32 {
		return errors.New("memory: invalid 32-byte InstanceDAGBundle.HeadMMRRoot")
	}
	leafBySeq := make(map[int64]string, len(bundle.Vertices))
	for i, v := range bundle.Vertices {
		leafBytes, lErr := hex.DecodeString(strings.TrimSpace(v.Leaf))
		if lErr != nil || len(leafBytes) != 32 {
			return fmt.Errorf("memory: vertex %d invalid 32-byte leaf", i)
		}
		rootBytes, rErr := hex.DecodeString(strings.TrimSpace(v.BatchRoot))
		if rErr != nil || len(rootBytes) != 32 {
			return fmt.Errorf("memory: vertex %d invalid 32-byte batchRoot", i)
		}
		if v.BatchProof == nil || v.BatchSize <= 0 || v.BatchProof.Index < 0 || v.BatchProof.Index >= v.BatchSize {
			return fmt.Errorf("memory: vertex %d invalid batchProof/batchSize", i)
		}
		if len(v.BatchProof.Siblings) != core.HeightForLeafCount(v.BatchSize) {
			return fmt.Errorf("memory: vertex %d sibling depth %d != expected height %d", i, len(v.BatchProof.Siblings), core.HeightForLeafCount(v.BatchSize))
		}
		if !core.VerifyProof(leafBytes, v.BatchProof, rootBytes) {
			return fmt.Errorf("memory: vertex %d (%s#%d) Merkle inclusion proof failed", i, v.Shard, v.Seq)
		}
		if v.BatchMMRProof == nil {
			return fmt.Errorf("memory: vertex %d missing batchMmrProof", i)
		}
		if err := core.VerifyMMRInclusion(rootBytes, v.BatchMMRProof, headMMRBytes); err != nil {
			return fmt.Errorf("memory: vertex %d (%s#%d) MMR inclusion proof failed: %w", i, v.Shard, v.Seq, err)
		}
		leafBySeq[v.Seq] = strings.ToLower(v.Leaf)
	}
	for _, e := range bundle.Edges {
		if wantLeaf, ok := leafBySeq[e.ToSeq]; ok && e.TargetLeaf != "" && !strings.EqualFold(wantLeaf, e.TargetLeaf) {
			return fmt.Errorf("memory: edge %d->%d targetLeaf mismatch", e.FromSeq, e.ToSeq)
		}
	}
	if bundle.IssuerPub != "" || bundle.IssuerSig != "" {
		return VerifyInstanceDAGSignature(bundle)
	}
	return nil
}

// VerifyInstanceDAGSigned verifies both Merkle/MMR proofs and a required agent signature sigma_{A'} on bundle (§17).
func VerifyInstanceDAGSigned(bundle *InstanceDAGBundle) error {
	if bundle == nil {
		return errors.New("memory: nil InstanceDAGBundle")
	}
	if bundle.IssuerPub == "" || bundle.IssuerSig == "" {
		return errors.New("memory: InstanceDAGBundle missing required agent signature")
	}
	return VerifyInstanceDAG(bundle)
}

// VerifyInstanceDAGSignature verifies sigma_{A'} = Sign_{sk_{A'}}(H(G'_{A'} || Psi || tau)) on bundle (§17).
func VerifyInstanceDAGSignature(bundle *InstanceDAGBundle) error {
	if bundle == nil {
		return errors.New("memory: nil InstanceDAGBundle")
	}
	pub, _, err := core.ParseStrictCompressedPubKey(bundle.IssuerPub)
	if err != nil {
		return fmt.Errorf("memory: invalid InstanceDAG issuerPub: %w", err)
	}
	sig, err := core.ParseStrictLowSDER(bundle.IssuerSig)
	if err != nil {
		return fmt.Errorf("memory: invalid InstanceDAG issuerSig: %w", err)
	}
	dig, err := ComputeInstanceDAGDigest(*bundle)
	if err != nil {
		return err
	}
	if bundle.BundleDigest != "" && !strings.EqualFold(core.ToHex(dig), bundle.BundleDigest) {
		return errors.New("memory: InstanceDAG bundleDigest mismatch")
	}
	if !sig.Verify(dig, pub) {
		return errors.New("memory: InstanceDAG signature verification failed")
	}
	return nil
}
