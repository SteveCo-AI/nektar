package memory

import (
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"strings"

	"github.com/kryptokrates/nektar/internal/contracts"
	"github.com/kryptokrates/nektar/internal/core"
	"github.com/kryptokrates/nektar/internal/policy"
	"github.com/kryptokrates/nektar/internal/reasoning"
)

// AuditNegationBatch captures one complete anchored batch (n, R_n, Rp_n, AnchorBEEF, ordered leaves 0..k-1)
// so offline VerifyAuditBundle can cryptographically rule out omitted counter-facts for stratified negation (!atom).
type AuditNegationBatch struct {
	N          int64                   `json:"n"`
	RootHex    string                  `json:"rootHex"`
	ChainedHex string                  `json:"chainedHex"`
	AnchorBEEF []byte                  `json:"anchorBeef,omitempty"`
	Fragments  []AuditFragmentEvidence `json:"fragments"`
}

func stepHasNegatedPremise(step *reasoning.DerivationStep) bool {
	if step == nil {
		return false
	}
	for i := range step.Premises {
		if step.Premises[i].Negated || stepHasNegatedPremise(step.Premises[i].Step) {
			return true
		}
	}
	return false
}

func receiptUsesNegation(rcp *reasoning.Receipt) bool {
	if rcp == nil {
		return false
	}
	for i := range rcp.Derivations {
		if stepHasNegatedPremise(&rcp.Derivations[i]) {
			return true
		}
	}
	return false
}

func citedUserShardsForReceipt(rcp *reasoning.Receipt) []string {
	if rcp == nil {
		return nil
	}
	seen := make(map[string]bool)
	var out []string
	for _, ref := range rcp.FragmentRefs {
		if ref.Shard == "" || IsSystemShard(ref.Shard) || seen[ref.Shard] {
			continue
		}
		seen[ref.Shard] = true
		out = append(out, ref.Shard)
	}
	return out
}

func (s *Service) buildSnapshotFragmentEvidence(ctx context.Context, shard string, batchN int64, principal policy.Principal) ([]AuditFragmentEvidence, error) {
	frags, err := s.db.ListBatchFragments(shard, batchN)
	if err != nil {
		return nil, err
	}
	if len(frags) == 0 {
		return nil, fmt.Errorf("memory: batch %s#%d has zero fragments for negation snapshot", shard, batchN)
	}
	callerPub := ""
	if s.port != nil {
		callerPub = s.port.IdentityPubHex()
	}
	out := make([]AuditFragmentEvidence, 0, len(frags))
	for _, f := range frags {
		var ctHashHex string
		if len(f.Ciphertext) > 0 {
			ctHashHex = core.ToHex(core.ComputeEH(f.Ciphertext))
		}
		ev := AuditFragmentEvidence{
			Shard:            f.Shard,
			Seq:              f.Seq,
			Level:            f.Level,
			Class:            f.Class,
			Distilled:        f.Distilled,
			HDP:              f.HDP,
			Leaf:             f.Leaf,
			MPERoot:          f.MPERoot,
			ContentSHA256:    f.ContentSHA256,
			CiphertextSHA256: ctHashHex,
			CommitHash:       f.CommitHash,
			TransitionHash:   f.TransitionHash,
			Provenance:       f.Provenance,
		}
		if f.Forgotten {
			return nil, fmt.Errorf("memory: cannot export SPV-complete negation snapshot with shredded fragment %s#%d", f.Shard, f.Seq)
		}
		plain := f.Data
		if len(plain) == 0 && (f.LatticeEpoch > 0 || f.BorgGroup != "") {
			opened, ok := s.openFragmentPlaintext(ctx, f, openPlaintextOpts{principal: principal, callerPub: callerPub})
			if !ok {
				ev.RedactedPlaintext = true
			} else {
				plain = opened
			}
		}
		if !ev.RedactedPlaintext {
			ev.Data = plain
			ev.AcceptedAtoms = s.collectAcceptedFragmentAtoms(f.Shard, f.Seq, plain)
		}
		out = append(out, ev)
	}
	return out, nil
}

func (s *Service) populateAuditNegationSnapshots(
	ctx context.Context,
	bundle *AuditBundle,
	principal policy.Principal,
	opts ExportAuditOptions,
) error {
	if bundle == nil || !receiptUsesNegation(&bundle.Receipt) {
		return nil
	}
	shards := citedUserShardsForReceipt(&bundle.Receipt)
	if len(shards) == 0 {
		return nil
	}
	snapshots := make(map[string][]AuditNegationBatch, len(shards))
	for _, sh := range shards {
		if opts.AutoAnchorLaw {
			_, _ = s.AnchorShard(ctx, sh)
		}
		unanc, uErr := s.db.ListUnanchored(sh)
		if uErr != nil {
			return uErr
		}
		if len(unanc) > 0 && !opts.AllowUnanchored {
			return fmt.Errorf("memory: closed-world negation AuditBundle requires shard %q to have zero unanchored fragments", sh)
		}
		anchors, aErr := s.db.ListAnchors(sh)
		if aErr != nil {
			return aErr
		}
		if len(anchors) == 0 && !opts.AllowUnanchored {
			return fmt.Errorf("memory: closed-world negation AuditBundle requires anchored shard %q", sh)
		}
		batches := make([]AuditNegationBatch, 0, len(anchors))
		for _, anc := range anchors {
			evs, eErr := s.buildSnapshotFragmentEvidence(ctx, sh, anc.N, principal)
			if eErr != nil {
				return eErr
			}
			batches = append(batches, AuditNegationBatch{
				N:          anc.N,
				RootHex:    anc.RootHex,
				ChainedHex: anc.ChainedHex,
				AnchorBEEF: append([]byte(nil), anc.Beef...),
				Fragments:  evs,
			})
		}
		if len(batches) > 0 {
			snapshots[sh] = batches
		}
	}
	if len(snapshots) > 0 {
		bundle.NegationSnapshots = snapshots
	}
	return nil
}

func verifySingleNegationBatch(
	ctx context.Context,
	shard string,
	expectedN int64,
	prevRp []byte,
	b AuditNegationBatch,
	opts AuditVerifyOptions,
) ([]byte, error) {
	if b.N < 0 || b.N != expectedN {
		return nil, fmt.Errorf("shard %q negation snapshot missing batch %d (got %d)", shard, expectedN, b.N)
	}
	if len(b.Fragments) == 0 || len(b.AnchorBEEF) == 0 {
		return nil, fmt.Errorf("shard %q negation batch %d missing fragments or AnchorBEEF", shard, b.N)
	}
	leaves := make([][]byte, len(b.Fragments))
	for i, ev := range b.Fragments {
		if !strings.EqualFold(ev.Shard, shard) {
			return nil, fmt.Errorf("negation batch %s#%d contains cross-shard fragment %s#%d", shard, b.N, ev.Shard, ev.Seq)
		}
		gotLeaf, lErr := recomputeAuditEvidenceLeafWithPolicy(ev, true)
		if lErr != nil || !strings.EqualFold(gotLeaf, ev.Leaf) {
			return nil, fmt.Errorf("negation batch %s#%d fragment #%d leaf mismatch", shard, b.N, ev.Seq)
		}
		lb, dErr := hex.DecodeString(ev.Leaf)
		if dErr != nil || len(lb) != 32 {
			return nil, fmt.Errorf("negation batch %s#%d fragment #%d invalid leaf hex", shard, b.N, ev.Seq)
		}
		leaves[i] = lb
	}
	root, rErr := core.MerkleRoot(leaves)
	if rErr != nil {
		return nil, rErr
	}
	if !strings.EqualFold(core.ToHex(root), b.RootHex) {
		return nil, fmt.Errorf("negation batch %s#%d Merkle root mismatch (omitted or altered fragment)", shard, b.N)
	}
	wantRp := core.ChainRp(prevRp, root, uint64(len(leaves)))
	if !strings.EqualFold(core.ToHex(wantRp), b.ChainedHex) {
		return nil, fmt.Errorf("negation batch %s#%d ChainedRp continuity mismatch", shard, b.N)
	}
	minDepth := max(opts.MinDepth, 1)
	st, vr := contracts.VerifyAnchorTxBEEF(ctx, b.AnchorBEEF, opts.Tracker, !opts.OfflineStructural, minDepth)
	validBroadcast := !opts.RequireMined && vr.Reason == "Unsettled" && vr.AncestryVerified
	if st == nil || (!vr.OK && !validBroadcast) {
		return nil, fmt.Errorf("negation batch %s#%d SPV failed: %s", shard, b.N, vr.Reason)
	}
	if st.N != uint64(b.N) || st.Size != uint64(len(leaves)) || !core.EqualBytes(st.R, root) || !core.EqualBytes(st.Rp, wantRp) { //nolint:gosec // b.N >= 0 checked above
		return nil, fmt.Errorf("negation batch %s#%d mismatches on-chain NektarAnchor state", shard, b.N)
	}
	return wantRp, nil
}

func collectOfflineSupersededSeqs(batches []AuditNegationBatch) map[int64]bool {
	sup := make(map[int64]bool)
	for _, b := range batches {
		for _, ev := range b.Fragments {
			if len(ev.Provenance) == 0 {
				continue
			}
			prov, err := core.ParseProvenance(ev.Provenance)
			if err != nil {
				continue
			}
			for _, e := range prov.Refines {
				if e.Kind == core.RefinementSupersedes && e.TargetSeq > 0 && (e.TargetShard == "" || strings.EqualFold(e.TargetShard, ev.Shard)) {
					sup[e.TargetSeq] = true
				}
			}
		}
	}
	return sup
}

func extractFactsFromSnapshotFragment(ev AuditFragmentEvidence) []string {
	if ev.RedactedPlaintext {
		return nil
	}
	txt := string(ev.Data)
	if len(ev.AcceptedAtoms) > 0 {
		txt = strings.TrimRight(txt, "\n") + "\n" + strings.Join(ev.AcceptedAtoms, "\n")
	}
	var out []string
	for line := range strings.SplitSeq(txt, "\n") {
		if a, okA := reasoning.ParseGroundFact(line); okA {
			out = append(out, a.String())
		} else if tr, okT := reasoning.ParseNTripleLine(line); okT {
			if atoms, aErr := tr.ToMangleAtoms(); aErr == nil {
				out = append(out, atoms...)
			}
		}
	}
	return out
}

func verifyAuditNegationSnapshotsOffline(
	ctx context.Context,
	bundle *AuditBundle,
	opts AuditVerifyOptions,
) ([]string, error) {
	if bundle == nil || !receiptUsesNegation(&bundle.Receipt) {
		return nil, nil
	}
	shards := citedUserShardsForReceipt(&bundle.Receipt)
	if len(shards) == 0 {
		return nil, nil
	}
	var allFacts []string
	for _, sh := range shards {
		batches, ok := bundle.NegationSnapshots[sh]
		if !ok || len(batches) == 0 {
			if opts.AllowUnanchored {
				continue
			}
			return nil, errors.New("stratified negation derivation requires SPV-complete NegationSnapshots for cited shard " + sh)
		}
		prevRp := core.Zero32Bytes()
		for idx, b := range batches {
			nextRp, err := verifySingleNegationBatch(ctx, sh, int64(idx), prevRp, b, opts)
			if err != nil {
				return nil, err
			}
			prevRp = nextRp
		}
		sup := collectOfflineSupersededSeqs(batches)
		for _, b := range batches {
			for _, ev := range b.Fragments {
				if !sup[ev.Seq] {
					allFacts = append(allFacts, extractFactsFromSnapshotFragment(ev)...)
				}
			}
		}
	}
	return allFacts, nil
}
