package memory

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"strings"

	"github.com/bsv-blockchain/go-sdk/transaction/chaintracker"
	"github.com/lightwebinc/bcommon/guard"

	"github.com/kryptokrates/nektar/internal/contracts"
	"github.com/kryptokrates/nektar/internal/core"
	"github.com/kryptokrates/nektar/internal/policy"
	"github.com/kryptokrates/nektar/internal/reasoning"
	"github.com/kryptokrates/nektar/internal/store"
)

// AuditFragmentEvidence packages one anchored fragment's payload, provenance, leaf preimage metadata,
// SPV ProofBundle, and extracted on-chain authorship for standalone offline verification (§16).
type AuditFragmentEvidence struct {
	Shard          string                 `json:"shard"`
	Seq            int64                  `json:"seq"`
	Level          int                    `json:"level,omitempty"`
	Class          string                 `json:"class,omitempty"`
	Distilled      bool                   `json:"distilled,omitempty"`
	HDP            string                 `json:"hdp"`
	Leaf           string                 `json:"leaf"`
	MPERoot        string                 `json:"mpeRoot"`
	ContentSHA256    string                      `json:"contentSha256,omitempty"`
	CiphertextSHA256 string                      `json:"ciphertextSha256,omitempty"`
	CommitHash       string                      `json:"commitHash,omitempty"`
	TransitionHash string                 `json:"transitionHash,omitempty"`
	Data            []byte                      `json:"data,omitempty"`
	Provenance      []byte                      `json:"provenance,omitempty"`
	AcceptedAtoms     []string                       `json:"acceptedAtoms,omitempty"`
	UnanchoredDraft   bool                           `json:"unanchoredDraft,omitempty"`
	RedactedPlaintext bool                           `json:"redactedPlaintext,omitempty"`
	ClaimProof        *core.SelectiveDisclosureProof `json:"claimProof,omitempty"`
	DisclosedOpenings []DisclosedClaimOpening        `json:"disclosedOpenings,omitempty"`
	Proof             *contracts.ProofBundle         `json:"proof,omitempty"`
	Authorship        *contracts.AnchorAuthorship    `json:"authorship,omitempty"`
}

// AuditRevocationProof binds a 256-bit Sparse Merkle non-inclusion proof to an anchored batch's
// BatchAnchorZKMeta (which commits RevocationSMTRoot inside NektarAnchor.StateHash, §19).
type AuditRevocationProof struct {
	KeyID           string                   `json:"keyId"`
	SMTRootHex      string                   `json:"smtRootHex"`
	SMTProof        *core.SMTProof           `json:"smtProof"`
	AnchorBatchR    string                   `json:"anchorBatchR,omitempty"`
	AnchorStateQ    string                   `json:"anchorStateQ,omitempty"`
	AnchorBatchMeta *store.BatchAnchorZKMeta `json:"anchorBatchMeta,omitempty"`
	AnchorBEEF      []byte                   `json:"anchorBeef,omitempty"`
}

// AuditBundle is a self-contained, SQLite-free verification artifact (§16) bundling a signed
// nektarr1.* Receipt, SPV ProofBundles for every citation/rule/policy, Merkle-committed PolicyDAGProofs,
// optional §19 RotationCert chains, and 256-bit Sparse Merkle non-revocation proofs.
type AuditBundle struct {
	Version          int                              `json:"v"`
	Network          string                           `json:"network,omitempty"`
	BundleHash       string                           `json:"bundleHash"`
	ReceiptToken     string                           `json:"receiptToken"`
	Receipt          reasoning.Receipt                `json:"receipt"`
	ReceiptProof     *contracts.ProofBundle           `json:"receiptProof,omitempty"`
	Citations        map[string]AuditFragmentEvidence `json:"citations,omitempty"`
	PremiseAncestors map[string]AuditFragmentEvidence `json:"premiseAncestors,omitempty"`
	Rules            map[string]AuditFragmentEvidence `json:"rules,omitempty"`
	PolicyFragment   *AuditFragmentEvidence           `json:"policyFragment,omitempty"`
	PolicyDAGRoot    string                           `json:"policyDagRoot,omitempty"`
	PolicyPrincipal  policy.Principal                 `json:"policyPrincipal,omitempty"`
	PolicyDAGProofs  map[string]*policy.PolicyDAGProof `json:"policyDagProofs,omitempty"`
	GenesisIssuerPub string                           `json:"genesisIssuerPub,omitempty"`
	RotationChain    []contracts.RotationCert           `json:"rotationChain,omitempty"`
	RotationProofs   []*contracts.ProofBundle           `json:"rotationProofs,omitempty"`
	RevocationProofs  []AuditRevocationProof             `json:"revocationProofs,omitempty"`
	ShardTransitions  map[string][]core.TransitionRecord `json:"shardTransitions,omitempty"`
	NegationSnapshots map[string][]AuditNegationBatch    `json:"negationSnapshots,omitempty"`
	TruthNote         string                             `json:"truthNote"`
}

// AuditVerifyOptions configures standalone offline VerifyAuditBundle (§16).
type AuditVerifyOptions struct {
	Tracker              chaintracker.ChainTracker
	MinDepth             int
	OfflineStructural    bool
	AllowUnanchored      bool   // opt-in acceptance of signed unanchored draft citations (Verdict="amber")
	RequireMined         bool   // reject 0-conf broadcast citations even when SPV input ancestry verifies
	ExpectedNetwork      string // optional active BSV network ("main" | "testnet") enforced fail-closed
	TrustedPolicyDAGRoot string // optional pinned PolicyDAG root required by the external verifier
	ExpectedGenesisPub   string // optional pinned genesis issuer pubkey hex (verified via RotationChain -> Receipt.IssuerPub)
}

// ExportAuditOptions configures ExportAuditBundleWithOpts.
type ExportAuditOptions struct {
	GenesisIssuerPub string
	AutoAnchorLaw    bool
	AllowUnanchored  bool
}

// AuditBundleVerification summarizes the standalone offline verification verdict for an AuditBundle.
type AuditBundleVerification struct {
	OK                  bool   `json:"ok"`
	Verdict             string `json:"verdict"` // green | amber | red
	Network             string `json:"network,omitempty"`
	Reason              string `json:"reason"`
	BundleHash          string `json:"bundleHash"`
	ReceiptHash         string `json:"receiptHash"`
	CitationsVerified   int    `json:"citationsVerified"`
	CitationsMined      int    `json:"citationsMined,omitempty"`
	CitationsBroadcast  int    `json:"citationsBroadcast,omitempty"`
	CitationsDraft      int    `json:"citationsDraft,omitempty"`
	RulesVerified       int    `json:"rulesVerified"`
	DerivationsVerified int    `json:"derivationsVerified"`
	PolicyDAGVerified        int    `json:"policyDagVerified"`
	RevocationsVerified      int    `json:"revocationsVerified"`
	PremiseAncestorsVerified int    `json:"premiseAncestorsVerified,omitempty"`
	ClaimProofsVerified      int    `json:"claimProofsVerified,omitempty"`
	TransitionsVerified      int    `json:"transitionsVerified,omitempty"`
	RotationVerified         bool   `json:"rotationVerified,omitempty"`
	TruthNote           string `json:"truthNote"`
}

func computeAuditBundleHash(b AuditBundle) (string, error) {
	b.BundleHash = ""
	raw, err := core.CanonicalJSON(b)
	if err != nil {
		return "", err
	}
	return core.ToHex(core.DSHA256(core.Concat(core.TagAuditBundleV1, raw))), nil
}

func refKeyStr(ref reasoning.FragmentRef) string {
	return fmt.Sprintf("%s#%d", ref.Shard, ref.Seq)
}

// ExtractBlockHeightFromBEEF returns the mined block height embedded in an AtomicBEEF's BUMP, or 0 if unmined.
func ExtractBlockHeightFromBEEF(beef []byte) int64 {
	return extractBlockHeightFromBEEF(beef)
}

func extractBlockHeightFromBEEF(beef []byte) int64 {
	if len(beef) == 0 {
		return 0
	}
	_, tx, _, err := guard.ParseBEEF(beef, guard.DefaultBound)
	if err != nil || tx == nil || tx.MerklePath == nil {
		return 0
	}
	return int64(tx.MerklePath.BlockHeight)
}

func (s *Service) collectAcceptedFragmentAtoms(shard string, seq int64, plain []byte) []string {
	edges, err := s.db.ListKnowledgeEdges(store.KnowledgeEdgeFilter{Shard: shard, Seq: seq, Status: "accepted"})
	if err != nil {
		return nil
	}
	var atoms []string
	text := string(plain)
	for _, ed := range edges {
		if ed.EvidenceQuote == "" || strings.Contains(text, ed.EvidenceQuote) {
			atoms = append(atoms, knowledgeEdgeToMangleAtoms(ed)...)
		}
	}
	return atoms
}

func extractProofTailAuthorship(pb *contracts.ProofBundle) *contracts.AnchorAuthorship {
	if pb == nil || len(pb.ChainTail) < 2 {
		return nil
	}
	prev := pb.ChainTail[len(pb.ChainTail)-2]
	cur := pb.ChainTail[len(pb.ChainTail)-1]
	_, prevTx, _, err1 := guard.ParseBEEF(prev.AnchorBEEF, guard.DefaultBound)
	_, curTx, _, err2 := guard.ParseBEEF(cur.AnchorBEEF, guard.DefaultBound)
	if err1 != nil || err2 != nil || prevTx == nil || curTx == nil || len(prevTx.Outputs) == 0 {
		return nil
	}
	auth, err := contracts.ExtractAnchorAuthorship(curTx, 0, prevTx.Outputs[0])
	if err != nil {
		return nil
	}
	return auth
}

func (s *Service) resolveFragmentAuthorship(shard string, batchN int64, pb *contracts.ProofBundle) *contracts.AnchorAuthorship {
	if auth := extractProofTailAuthorship(pb); auth != nil {
		return auth
	}
	if pb == nil || batchN < 0 || s == nil || s.db == nil {
		return nil
	}
	anchors, err := s.db.ListAnchors(shard)
	if err != nil {
		return nil
	}
	for _, a := range anchors {
		if a.N != batchN || len(a.BatchMetaJSON) == 0 {
			continue
		}
		var meta store.BatchAnchorZKMeta
		if json.Unmarshal(a.BatchMetaJSON, &meta) != nil || meta.AuthorPubHex == "" || meta.AuthorSigHex == "" {
			continue
		}
		method := "batch"
		if batchN == 0 {
			method = "genesis"
		}
		cand := contracts.AnchorAuthorship{
			SpendTxID:     pb.Anchor.TxID,
			Method:        method,
			Shard:         pb.Shard,
			N:             uint64(batchN),
			TimestampUnix: meta.AuthorTimeUnix,
			OwnerPubHex:   meta.AuthorPubHex,
			SigDERHex:     meta.AuthorSigHex,
			RHex:          pb.Anchor.R,
			RpHex:         pb.Anchor.Rp,
			StateHashHex:  a.StateHash,
		}
		if contracts.VerifyAnchorAuthorship(cand) == nil {
			return &cand
		}
	}
	return nil
}

func (s *Service) proveFragmentForAuditBundle(ctx context.Context, ref reasoning.FragmentRef, principal policy.Principal, unanchored, allowUnanchored bool) (*contracts.ProofBundle, error) {
	if unanchored {
		if !allowUnanchored {
			return nil, fmt.Errorf("memory: AuditBundle requires anchored fragment (%s#%d is unanchored)", ref.Shard, ref.Seq)
		}
		return nil, nil
	}
	pb, vr, _, err := s.proveWithMemo(ctx, ref.Shard, ref.Seq, principal, nil)
	if err != nil || pb == nil || vr == nil {
		return nil, fmt.Errorf("memory: SPV proof failed for %s#%d", ref.Shard, ref.Seq)
	}
	validBroadcast := vr.Reason == "Unsettled" && contracts.VerifyFragmentStructural(*pb).OK
	if !vr.OK && !validBroadcast {
		return nil, fmt.Errorf("memory: SPV proof failed for %s#%d (%s)", ref.Shard, ref.Seq, vr.Reason)
	}
	return pb, nil
}

func (s *Service) buildAuditFragmentEvidence(ctx context.Context, ref reasoning.FragmentRef, principal policy.Principal, allowUnanchored bool) (AuditFragmentEvidence, error) {
	f, err := s.db.GetFragment(ref.Shard, ref.Seq)
	if err != nil || f.Forgotten {
		return AuditFragmentEvidence{}, fmt.Errorf("memory: fragment %s#%d missing or forgotten", ref.Shard, ref.Seq)
	}
	unanchored := f.BatchN < 0
	pb, err := s.proveFragmentForAuditBundle(ctx, ref, principal, unanchored, allowUnanchored)
	if err != nil {
		return AuditFragmentEvidence{}, err
	}
	plain := f.Data
	if len(plain) == 0 && (f.LatticeEpoch > 0 || f.BorgGroup != "") {
		opened, ok := s.openFragmentPlaintext(ctx, f, openPlaintextOpts{
			principal: principal,
			callerPub: s.port.IdentityPubHex(),
		})
		if !ok {
			return AuditFragmentEvidence{}, fmt.Errorf("memory: failed to open %s#%d for AuditBundle", ref.Shard, ref.Seq)
		}
		plain = opened
	}
	var ctHashHex string
	if len(f.Ciphertext) > 0 {
		ctHashHex = core.ToHex(core.ComputeEH(f.Ciphertext))
	}
	return AuditFragmentEvidence{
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
		Data:             plain,
		Provenance:       f.Provenance,
		AcceptedAtoms:    s.collectAcceptedFragmentAtoms(ref.Shard, ref.Seq, plain),
		UnanchoredDraft:  unanchored,
		Proof:            pb,
		Authorship:       s.resolveFragmentAuthorship(f.Shard, f.BatchN, pb),
	}, nil
}

// ExportAuditBundle constructs a self-contained §16 AuditBundle for receipt tokenOrHash (optionally
// anchoring __receipts__, __policies__, and __ontology__ first when autoAnchorLaw is true).
func (s *Service) ExportAuditBundle(ctx context.Context, tokenOrHash string, genesisIssuerPub string, autoAnchorLaw bool) (*AuditBundle, error) {
	return s.ExportAuditBundleWithOpts(ctx, tokenOrHash, ExportAuditOptions{
		GenesisIssuerPub: genesisIssuerPub,
		AutoAnchorLaw:    autoAnchorLaw,
	})
}

func (s *Service) attachAuditLawAndReceiptProofs(ctx context.Context, bundle *AuditBundle, recShardSeq int64, rcp *reasoning.Receipt, principal policy.Principal) {
	if dag := s.PolicyDAG(); dag != nil {
		bundle.PolicyDAGRoot = dag.RootHex()
	}
	if recShardSeq > 0 {
		if f, err := s.db.GetFragment(ReceiptsShard, recShardSeq); err == nil && f.BatchN >= 0 {
			if pb, vr, _, pErr := s.proveWithMemo(ctx, ReceiptsShard, recShardSeq, principal, nil); pErr == nil && vr != nil && (vr.OK || vr.Reason == "Unsettled") {
				bundle.ReceiptProof = pb
			}
		}
	}
	if rcp.PolicyRef == nil || rcp.PolicyRef.Shard == "" || rcp.PolicyRef.Seq <= 0 {
		return
	}
	if pf, fErr := s.db.GetFragment(rcp.PolicyRef.Shard, rcp.PolicyRef.Seq); fErr == nil && pf.BatchN >= 0 {
		if ev, eErr := s.buildAuditFragmentEvidence(ctx, *rcp.PolicyRef, principal, false); eErr == nil {
			bundle.PolicyFragment = &ev
		}
	}
}

func (s *Service) populateAuditRuleEvidence(ctx context.Context, bundle *AuditBundle, rcp *reasoning.Receipt, principal policy.Principal, allowUnanchored bool) error {
	seenRules := make(map[reasoning.FragmentRef]bool)
	var allRuleRefs []reasoning.FragmentRef
	for _, rr := range rcp.RuleRefs {
		if !seenRules[rr] {
			seenRules[rr] = true
			allRuleRefs = append(allRuleRefs, rr)
		}
	}
	for i := range rcp.Derivations {
		collectDerivationRuleRefs(&rcp.Derivations[i], seenRules, &allRuleRefs)
	}
	for _, rr := range allRuleRefs {
		ev, err := s.buildAuditFragmentEvidence(ctx, rr, principal, allowUnanchored)
		if err != nil {
			return err
		}
		bundle.Rules[refKeyStr(rr)] = ev
	}
	return nil
}

// ExportAuditBundleWithOpts constructs a self-contained §16 AuditBundle with configurable unanchored-draft handling.
func (s *Service) ExportAuditBundleWithOpts(ctx context.Context, tokenOrHash string, opts ExportAuditOptions) (*AuditBundle, error) {
	if opts.AutoAnchorLaw {
		for _, lawShard := range []string{IdentityShard, RevocationsShard, PoliciesShard, OntologyShard, ReceiptsShard} {
			if _, aErr := s.AnchorShard(ctx, lawShard); aErr != nil {
				log.Printf("memory: auto-anchor %s for AuditBundle: %v", lawShard, aErr)
			}
		}
	}
	rec, rcp, prelim := s.loadAndCheckReceiptEnvelope(tokenOrHash)
	if rec == nil || rcp == nil {
		return nil, fmt.Errorf("memory: invalid receipt for AuditBundle: %s", prelim.Reason)
	}
	principal := ownerPrincipal()
	bundleNet := strings.TrimSpace(rcp.Network)
	if bundleNet == "" && s.port != nil {
		bundleNet = s.port.Network()
	}
	bundle := AuditBundle{
		Version:         1,
		Network:         bundleNet,
		ReceiptToken:    prelim.ReceiptToken,
		Receipt:         *rcp,
		Citations:       make(map[string]AuditFragmentEvidence),
		Rules:           make(map[string]AuditFragmentEvidence),
		PolicyPrincipal: principal,
		PolicyDAGProofs: make(map[string]*policy.PolicyDAGProof),
		TruthNote:       reasoning.TruthNote,
	}
	s.attachAuditLawAndReceiptProofs(ctx, &bundle, rec.ShardSeq, rcp, principal)
	claimIdxByKey := collectCitedClaimIndices(rcp)
	for _, ref := range rcp.FragmentRefs {
		key := refKeyStr(ref)
		if _, exists := bundle.Citations[key]; exists {
			continue
		}
		ev, err := s.buildAuditFragmentEvidence(ctx, ref.BaseRef(), principal, opts.AllowUnanchored)
		if err != nil {
			return nil, err
		}
		if idxs := claimIdxByKey[key]; len(idxs) > 0 && !ev.UnanchoredDraft {
			if fp, fpErr := s.ProveFragmentClaimsAuthorized(ctx, ref.Shard, ref.Seq, idxs, principal); fpErr == nil && fp != nil && fp.Proof != nil {
				ev.ClaimProof = fp.Proof
				ev.DisclosedOpenings = fp.DisclosedClaims
			}
		}
		bundle.Citations[key] = ev
		if dagProof, pErr := s.ProvePolicyAuthorization(principal, "read", policy.Resource{
			Type:      "Fragment",
			ID:        key,
			Level:     int64(ev.Level),
			Shard:     ev.Shard,
			Class:     ev.Class,
			Distilled: ev.Distilled,
		}); pErr == nil && dagProof != nil {
			bundle.PolicyDAGProofs[key] = dagProof
		}
	}
	if err := s.populateAuditPremiseAncestors(ctx, &bundle, principal, opts.AllowUnanchored); err != nil {
		return nil, err
	}
	if err := s.populateAuditRuleEvidence(ctx, &bundle, rcp, principal, opts.AllowUnanchored); err != nil {
		return nil, err
	}
	if strings.TrimSpace(opts.GenesisIssuerPub) != "" {
		bundle.GenesisIssuerPub = strings.ToLower(strings.TrimSpace(opts.GenesisIssuerPub))
		if chain, seqs, cErr := s.RotationCertChainWithSeqs(bundle.GenesisIssuerPub); cErr == nil && len(chain) > 0 {
			bundle.RotationChain = chain
			for _, idSeq := range seqs {
				if idFrag, fErr := s.db.GetFragment(IdentityShard, idSeq); fErr == nil && idFrag.BatchN >= 0 {
					if pb, vr, _, pErr := s.proveWithMemo(ctx, IdentityShard, idSeq, principal, nil); pErr == nil && pb != nil && vr != nil && (vr.OK || vr.Reason == "Unsettled") {
						bundle.RotationProofs = append(bundle.RotationProofs, pb)
					}
				}
			}
		}
	}
	revProof := s.buildAuditNonRevocationProof(rcp.IssuerPub)
	if !opts.AllowUnanchored && len(revProof.AnchorBEEF) == 0 {
		// Ensure the current RevocationSMTRoot is committed on-chain in an SPV-verifiable anchor before exporting.
		if _, aErr := s.AnchorShard(ctx, ReceiptsShard); aErr == nil {
			revProof = s.buildAuditNonRevocationProof(rcp.IssuerPub)
		}
		if len(revProof.AnchorBEEF) == 0 {
			if _, aErr := s.AnchorShard(ctx, RevocationsShard); aErr == nil {
				revProof = s.buildAuditNonRevocationProof(rcp.IssuerPub)
			}
		}
	}
	bundle.RevocationProofs = append(bundle.RevocationProofs, revProof)
	s.populateAuditShardTransitions(&bundle)
	if err := s.populateAuditNegationSnapshots(ctx, &bundle, principal, opts); err != nil {
		return nil, err
	}
	bh, err := computeAuditBundleHash(bundle)
	if err != nil {
		return nil, err
	}
	bundle.BundleHash = bh
	return &bundle, nil
}

func (s *Service) populateAuditShardTransitions(bundle *AuditBundle) {
	if s == nil || s.db == nil || bundle == nil {
		return
	}
	seen := make(map[string]bool)
	for _, ev := range bundle.Citations {
		if ev.Shard == "" || IsSystemShard(ev.Shard) || seen[ev.Shard] {
			continue
		}
		seen[ev.Shard] = true
		rows, err := s.db.ListAllTransitions(ev.Shard)
		if err != nil || len(rows) == 0 {
			continue
		}
		recs := make([]core.TransitionRecord, 0, len(rows))
		for _, r := range rows {
			dec, dErr := core.DecodeTransitionCBOR(r.BodyCBOR)
			if dErr != nil {
				return
			}
			recs = append(recs, dec)
		}
		if bundle.ShardTransitions == nil {
			bundle.ShardTransitions = make(map[string][]core.TransitionRecord)
		}
		bundle.ShardTransitions[ev.Shard] = recs
	}
}

func verifyAuditShardTransitionsOffline(bundle *AuditBundle, out *AuditBundleVerification) error {
	if bundle == nil || len(bundle.ShardTransitions) == 0 {
		return nil
	}
	hashSets := make(map[string]map[string]bool, len(bundle.ShardTransitions))
	for shard, trs := range bundle.ShardTransitions {
		if _, err := core.VerifyTransitionChain(core.Zero32Bytes(), trs); err != nil {
			return fmt.Errorf("shard %q automaton transition chain invalid: %w", shard, err)
		}
		hset := make(map[string]bool, len(trs))
		for _, tr := range trs {
			hset[strings.ToLower(core.ToHex(tr.Hash))] = true
		}
		hashSets[shard] = hset
		out.TransitionsVerified += len(trs)
	}
	for _, ev := range bundle.Citations {
		if ev.TransitionHash == "" {
			continue
		}
		if hset, ok := hashSets[ev.Shard]; ok && !hset[strings.ToLower(strings.TrimSpace(ev.TransitionHash))] {
			return fmt.Errorf("citation %s#%d transitionHash %s missing from verified shard transition chain", ev.Shard, ev.Seq, ev.TransitionHash)
		}
	}
	return nil
}

func (s *Service) buildAuditNonRevocationProof(keyID string) AuditRevocationProof {
	smtProof, smtRoot := s.ProveKeyRevocation(keyID)
	out := AuditRevocationProof{
		KeyID:      strings.ToLower(strings.TrimSpace(keyID)),
		SMTRootHex: smtRoot,
		SMTProof:   smtProof,
	}
	// Attach the latest anchored batch's BatchAnchorZKMeta if it commits this exact SMTRootHex!
	if shList, err := s.db.ListShards(); err == nil {
		for _, sh := range shList {
			anchors, aErr := s.db.ListAnchors(sh)
			if aErr != nil || len(anchors) == 0 {
				continue
			}
			last := anchors[len(anchors)-1]
			var meta store.BatchAnchorZKMeta
			if json.Unmarshal(last.BatchMetaJSON, &meta) == nil && strings.EqualFold(meta.RevocationSMTRoot, smtRoot) && len(last.Beef) > 0 {
				out.AnchorBatchR = last.RootHex
				out.AnchorStateQ = last.StateHash
				out.AnchorBatchMeta = &meta
				out.AnchorBEEF = append([]byte(nil), last.Beef...)
				break
			}
		}
	}
	return out
}

func verifyAuditSPVBundle(ctx context.Context, pb *contracts.ProofBundle, opts AuditVerifyOptions) (string, error) {
	if pb == nil {
		return "", errors.New("missing SPV ProofBundle")
	}
	minDepth := opts.MinDepth
	if minDepth <= 0 {
		minDepth = 1
	}
	if opts.OfflineStructural {
		vr := contracts.VerifyFragmentStructural(*pb)
		if !vr.OK {
			return "", fmt.Errorf("structural SPV verification failed: %s", vr.Reason)
		}
		return "mined", nil
	}
	vr, _ := contracts.VerifyFragmentWithMemo(ctx, *pb, opts.Tracker, minDepth, nil)
	if vr.OK {
		return "mined", nil
	}
	if !opts.RequireMined && vr.Reason == "Unsettled" && vr.AncestryVerified && contracts.VerifyFragmentStructural(*pb).OK {
		return "broadcast", nil
	}
	return "", fmt.Errorf("SPV verification failed: %s", vr.Reason)
}

func pad32Zero(b []byte) []byte {
	if len(b) == 32 {
		return b
	}
	return make([]byte, 32)
}

const maxAuditPremiseAncestors = 64

func collectCitedClaimIndices(rcp *reasoning.Receipt) map[string][]int {
	if rcp == nil {
		return nil
	}
	byKey := make(map[string]map[int]bool)
	add := func(shard string, seq int64, sel reasoning.ClaimSelector) {
		if !sel.HasIndex() || shard == "" || seq <= 0 {
			return
		}
		k := fmt.Sprintf("%s#%d", shard, seq)
		if byKey[k] == nil {
			byKey[k] = make(map[int]bool)
		}
		byKey[k][sel.Index()] = true
	}
	for _, ref := range rcp.FragmentRefs {
		add(ref.Shard, ref.Seq, ref.Claim)
	}
	for _, gc := range rcp.GroundedClaims {
		for _, ref := range gc.Cites {
			add(ref.Shard, ref.Seq, ref.Claim)
		}
		for _, q := range gc.Quotes {
			add(q.Shard, q.Seq, q.Claim)
		}
	}
	if len(byKey) == 0 {
		return nil
	}
	out := make(map[string][]int, len(byKey))
	for k, set := range byKey {
		idxs := make([]int, 0, len(set))
		for idx := range set {
			idxs = append(idxs, idx)
		}
		out[k] = idxs
	}
	return out
}

func (s *Service) buildAuditAncestorEvidence(ctx context.Context, shard string, seq int64, principal policy.Principal, allowUnanchored bool) (AuditFragmentEvidence, error) {
	f, err := s.db.GetFragment(shard, seq)
	if err != nil || f.Forgotten {
		return AuditFragmentEvidence{}, fmt.Errorf("memory: premise ancestor %s#%d missing or forgotten", shard, seq)
	}
	unanchored := f.BatchN < 0
	pb, err := s.proveFragmentForAuditBundle(ctx, reasoning.FragmentRef{Shard: shard, Seq: seq}, principal, unanchored, allowUnanchored)
	if err != nil {
		return AuditFragmentEvidence{}, err
	}
	var ctHashHex string
	if len(f.Ciphertext) > 0 {
		ctHashHex = core.ToHex(core.ComputeEH(f.Ciphertext))
	}
	isPrivate := f.LatticeEpoch > 0 || f.BorgGroup != ""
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
		UnanchoredDraft:  unanchored,
		Proof:            pb,
		Authorship:       s.resolveFragmentAuthorship(f.Shard, f.BatchN, pb),
	}
	if isPrivate {
		// Preserve zero-plaintext confidentiality on private CLKA/Borg upstream premises while committing
		// CiphertextSHA256 + HDP + MPERoot + SPV ProofBundle for full offline leaf & DAG verification.
		ev.RedactedPlaintext = true
	} else {
		ev.Data = f.Data
		ev.AcceptedAtoms = s.collectAcceptedFragmentAtoms(shard, seq, f.Data)
	}
	return ev, nil
}

type auditBFSNode struct {
	shard string
	seq   int64
	prov  []byte
}

func (s *Service) enqueueAuditPremiseTargets(
	ctx context.Context,
	cur auditBFSNode,
	principal policy.Principal,
	allowUnanchored bool,
	visited map[string]bool,
	ancestors map[string]AuditFragmentEvidence,
) ([]auditBFSNode, error) {
	var edges []core.RefinementEdge
	if prov, pErr := core.ParseProvenance(cur.prov); pErr == nil {
		edges = prov.Refines
	}
	var next []auditBFSNode
	for _, e := range edges {
		if e.Kind == core.RefinementSupersedes || e.Kind == core.RefinementContradicts || e.TargetSeq <= 0 {
			continue
		}
		tShard := strings.TrimSpace(e.TargetShard)
		if tShard == "" {
			tShard = cur.shard
		}
		if IsSystemShard(tShard) {
			continue
		}
		tKey := fmt.Sprintf("%s#%d", tShard, e.TargetSeq)
		if visited[tKey] {
			continue
		}
		visited[tKey] = true
		if len(ancestors) >= maxAuditPremiseAncestors {
			break
		}
		ancEv, aErr := s.buildAuditAncestorEvidence(ctx, tShard, e.TargetSeq, principal, allowUnanchored)
		if aErr != nil {
			return nil, aErr
		}
		ancestors[tKey] = ancEv
		if len(ancEv.Provenance) > 0 {
			next = append(next, auditBFSNode{shard: ancEv.Shard, seq: ancEv.Seq, prov: ancEv.Provenance})
		}
	}
	return next, nil
}

func (s *Service) populateAuditPremiseAncestors(ctx context.Context, bundle *AuditBundle, principal policy.Principal, allowUnanchored bool) error {
	if bundle == nil || len(bundle.Citations) == 0 {
		return nil
	}
	visited := make(map[string]bool, len(bundle.Citations))
	var queue []auditBFSNode
	for k, ev := range bundle.Citations {
		visited[k] = true
		if len(ev.Provenance) > 0 {
			queue = append(queue, auditBFSNode{shard: ev.Shard, seq: ev.Seq, prov: ev.Provenance})
		}
	}
	ancestors := make(map[string]AuditFragmentEvidence)
	for len(queue) > 0 && len(ancestors) < maxAuditPremiseAncestors {
		cur := queue[0]
		queue = queue[1:]
		next, err := s.enqueueAuditPremiseTargets(ctx, cur, principal, allowUnanchored, visited, ancestors)
		if err != nil {
			return err
		}
		queue = append(queue, next...)
	}
	if len(ancestors) > 0 {
		bundle.PremiseAncestors = ancestors
	}
	return nil
}

func recomputeAuditEvidenceLeafWithPolicy(ev AuditFragmentEvidence, allowRedactedPlaintext bool) (string, error) {
	if ev.RedactedPlaintext {
		if !allowRedactedPlaintext {
			return "", fmt.Errorf("fragment %s#%d redactedPlaintext is forbidden on direct citations/rules", ev.Shard, ev.Seq)
		}
		if strings.TrimSpace(ev.CiphertextSHA256) == "" || len(ev.Data) > 0 {
			return "", fmt.Errorf("fragment %s#%d invalid redactedPlaintext ancestor envelope", ev.Shard, ev.Seq)
		}
	}
	hdpBytes, err := hex.DecodeString(strings.TrimSpace(ev.HDP))
	if err != nil || len(hdpBytes) != 32 {
		return "", fmt.Errorf("fragment %s#%d invalid 32-byte HDP", ev.Shard, ev.Seq)
	}
	if ev.UnanchoredDraft && len(ev.Provenance) == 0 {
		return "", fmt.Errorf("fragment %s#%d unanchored draft missing signed provenance", ev.Shard, ev.Seq)
	}
	if !ev.RedactedPlaintext && (len(ev.Provenance) == 0 || !core.VerifyHDP(ev.Data, ev.Provenance, hdpBytes)) {
		return "", fmt.Errorf("fragment %s#%d plaintext/provenance HDP verification failed", ev.Shard, ev.Seq)
	}
	mpeBytes, err := hex.DecodeString(strings.TrimSpace(ev.MPERoot))
	if err != nil || len(mpeBytes) != 32 {
		return "", fmt.Errorf("fragment %s#%d invalid 32-byte MPERoot", ev.Shard, ev.Seq)
	}
	contentB, _ := hex.DecodeString(ev.ContentSHA256)
	commitB, _ := hex.DecodeString(ev.CommitHash)
	transB, _ := hex.DecodeString(ev.TransitionHash)
	if !ev.RedactedPlaintext && len(contentB) == 32 && !core.EqualBytes(core.SHA256(ev.Data), contentB) {
		return "", fmt.Errorf("fragment %s#%d decrypted data SHA-256 mismatches ContentSHA256", ev.Shard, ev.Seq)
	}
	ehBytes := core.ComputeEH(nil)
	if ctHex := strings.TrimSpace(ev.CiphertextSHA256); ctHex != "" {
		decodedEH, ehErr := hex.DecodeString(ctHex)
		if ehErr != nil || len(decodedEH) != 32 {
			return "", fmt.Errorf("fragment %s#%d invalid 32-byte CiphertextSHA256", ev.Shard, ev.Seq)
		}
		if !ev.RedactedPlaintext && len(ev.Provenance) == 0 && len(contentB) != 32 {
			return "", fmt.Errorf("fragment %s#%d encrypted citation missing signed provenance/contentSha256", ev.Shard, ev.Seq)
		}
		ehBytes = decodedEH
	}
	return core.ToHex(core.SHA256(core.Concat(
		core.TagLeaf,
		pad32Zero(hdpBytes),
		ehBytes,
		pad32Zero(mpeBytes),
		pad32Zero(contentB),
		pad32Zero(commitB),
		pad32Zero(transB),
	))), nil
}

func verifyAuditFragmentEvidenceWithPolicy(ctx context.Context, ev AuditFragmentEvidence, opts AuditVerifyOptions, allowRedactedPlaintext bool) (string, string, error) {
	if !ev.UnanchoredDraft {
		if ev.Proof == nil || !strings.EqualFold(ev.Leaf, ev.Proof.Leaf) {
			return "", "", fmt.Errorf("fragment %s#%d leaf does not match SPV ProofBundle leaf", ev.Shard, ev.Seq)
		}
	} else if !opts.AllowUnanchored {
		return "", "", fmt.Errorf("fragment %s#%d is unanchored (pass --offline-structural to accept signed draft)", ev.Shard, ev.Seq)
	}
	gotLeaf, err := recomputeAuditEvidenceLeafWithPolicy(ev, allowRedactedPlaintext)
	if err != nil {
		return "", "", err
	}
	if !strings.EqualFold(gotLeaf, ev.Leaf) {
		return "", "", fmt.Errorf("fragment %s#%d recomputed Leaf mismatch", ev.Shard, ev.Seq)
	}
	if ev.ClaimProof != nil {
		if err := verifyAuditEvidenceClaimProofs(ev); err != nil {
			return "", "", fmt.Errorf("fragment %s#%d %w", ev.Shard, ev.Seq, err)
		}
	}
	anchorState := "draft"
	if !ev.UnanchoredDraft {
		var spvErr error
		anchorState, spvErr = verifyAuditSPVBundle(ctx, ev.Proof, opts)
		if spvErr != nil {
			return "", "", fmt.Errorf("fragment %s#%d %w", ev.Shard, ev.Seq, spvErr)
		}
		if err := verifyAuditEvidenceAuthorship(ev); err != nil {
			return "", "", fmt.Errorf("fragment %s#%d %w", ev.Shard, ev.Seq, err)
		}
	}
	txt := string(ev.Data)
	if len(ev.AcceptedAtoms) > 0 {
		txt = strings.TrimRight(txt, "\n") + "\n" + strings.Join(ev.AcceptedAtoms, "\n")
	}
	if ev.Proof != nil {
		if bh, hdrUnix := extractConsensusTimeFromProof(ev.Proof); bh > 0 {
			ref := reasoning.FragmentRef{Shard: ev.Shard, Seq: ev.Seq}
			txt = reasoning.AppendConsensusTimeAtoms(ref, bh, reasoning.ConsensusTimeForAnchor(bh, hdrUnix), txt)
		}
	}
	return txt, anchorState, nil
}

func extractConsensusTimeFromProof(pb *contracts.ProofBundle) (blockHeight, headerUnix int64) {
	if pb == nil {
		return 0, 0
	}
	bh := extractBlockHeightFromBEEF(pb.AnchorBEEF)
	if strings.TrimSpace(pb.Anchor.BlockHeaderHex) == "" {
		return bh, pb.Anchor.HeaderTimeUnix
	}
	_, tx, _, err := guard.ParseBEEF(pb.AnchorBEEF, guard.DefaultBound)
	if err != nil || tx == nil || tx.MerklePath == nil {
		return bh, pb.Anchor.HeaderTimeUnix
	}
	bumpRoot, rErr := tx.MerklePath.ComputeRoot(tx.TxID())
	if rErr != nil {
		return bh, pb.Anchor.HeaderTimeUnix
	}
	if ts, hErr := contracts.VerifyBlockHeaderForMerkleRoot(pb.Anchor.BlockHeaderHex, bumpRoot); hErr == nil {
		return bh, ts
	}
	return bh, pb.Anchor.HeaderTimeUnix
}

func verifyAuditEvidenceAuthorship(ev AuditFragmentEvidence) error {
	if ev.Authorship == nil {
		return errors.New("missing batch/spend anchor authorship signature (§4)")
	}
	if err := contracts.VerifyAnchorAuthorship(*ev.Authorship); err != nil {
		return fmt.Errorf("anchor authorship verification failed: %w", err)
	}
	if ev.Proof == nil {
		return nil
	}
	if !strings.EqualFold(ev.Authorship.Shard, ev.Proof.Shard) {
		return errors.New("anchor authorship shard mismatches SPV ProofBundle shard")
	}
	if ev.Authorship.Method == "genesis" || ev.Authorship.Method == "batch" {
		if ev.Authorship.N != ev.Proof.N || !strings.EqualFold(ev.Authorship.RHex, ev.Proof.Anchor.R) {
			return errors.New("batch authorship (N, R) mismatches SPV ProofBundle anchor")
		}
		return nil
	}
	if len(ev.Proof.ChainTail) > 0 {
		tail := ev.Proof.ChainTail[len(ev.Proof.ChainTail)-1]
		if ev.Authorship.N != tail.N || !strings.EqualFold(ev.Authorship.RHex, tail.R) {
			return errors.New("spend authorship (N, R) mismatches SPV ProofBundle tail")
		}
	}
	return nil
}

func verifyAuditFragmentEvidence(ctx context.Context, ev AuditFragmentEvidence, opts AuditVerifyOptions) (string, string, error) {
	return verifyAuditFragmentEvidenceWithPolicy(ctx, ev, opts, false)
}

func verifyAuditEvidenceClaimProofs(ev AuditFragmentEvidence) error {
	if ev.ClaimProof == nil {
		return nil
	}
	if err := core.VerifySelectiveDisclosure(ev.MPERoot, ev.ClaimProof); err != nil {
		return fmt.Errorf("selective MPE claim proof failed: %w", err)
	}
	fieldByKey := make(map[string]core.DisclosedField, len(ev.ClaimProof.Fields))
	for _, f := range ev.ClaimProof.Fields {
		fieldByKey[f.Key] = f
	}
	for _, op := range ev.DisclosedOpenings {
		key := core.MPEClaimKey(op.Claim.Index)
		df, ok := fieldByKey[key]
		if !ok {
			return fmt.Errorf("missing MPE disclosed field %s for opening", key)
		}
		if err := core.VerifyDisclosedClaimField(df, op.Claim, op.BlindingTokenHex); err != nil {
			return err
		}
		if !ev.RedactedPlaintext && len(ev.Data) > 0 && op.Claim.EndOffset > op.Claim.StartOffset {
			if op.Claim.StartOffset < 0 || op.Claim.EndOffset > len(ev.Data) ||
				string(ev.Data[op.Claim.StartOffset:op.Claim.EndOffset]) != op.Claim.Text {
				return fmt.Errorf("disclosed claim %d span mismatches fragment plaintext", op.Claim.Index)
			}
		}
	}
	return nil
}

func verifySingleNodePremiseEdge(nodeKey string, ev AuditFragmentEvidence, e core.RefinementEdge, allNodes map[string]AuditFragmentEvidence, requireAncestors bool) error {
	if e.Kind == core.RefinementSupersedes || e.Kind == core.RefinementContradicts || e.TargetSeq <= 0 {
		return nil
	}
	tShard := strings.TrimSpace(e.TargetShard)
	if tShard == "" {
		tShard = ev.Shard
	}
	if IsSystemShard(tShard) {
		return nil
	}
	tKey := fmt.Sprintf("%s#%d", tShard, e.TargetSeq)
	tgt, present := allNodes[tKey]
	if !present {
		if requireAncestors || e.Kind == core.RefinementDerivedFrom {
			return fmt.Errorf("node %s missing committed AORG premise ancestor %s in AuditBundle", nodeKey, tKey)
		}
		return nil
	}
	if e.TargetHDP != "" && !strings.EqualFold(e.TargetHDP, tgt.HDP) {
		return fmt.Errorf("node %s edge to %s TargetHDP mismatch", nodeKey, tKey)
	}
	if e.TargetLeaf != "" && !strings.EqualFold(e.TargetLeaf, tgt.Leaf) {
		return fmt.Errorf("node %s edge to %s TargetLeaf mismatch", nodeKey, tKey)
	}
	if e.TargetClaim != nil && e.TargetClaimHash != "" && !tgt.RedactedPlaintext && len(tgt.Data) > 0 {
		tgtClaims := core.SegmentAtomicClaims(string(tgt.Data))
		cIdx := *e.TargetClaim
		if cIdx < 0 || cIdx >= len(tgtClaims) || !strings.EqualFold(tgtClaims[cIdx].ClaimHash, e.TargetClaimHash) {
			return fmt.Errorf("node %s edge to %s#%d TargetClaimHash mismatch", nodeKey, tKey, cIdx)
		}
	}
	if ev.Proof != nil && tgt.Proof != nil {
		conclH, conclT := extractConsensusTimeFromProof(ev.Proof)
		premH, premT := extractConsensusTimeFromProof(tgt.Proof)
		if err := reasoning.ValidateCausalTimeOrder(premH, premT, conclH, conclT); err != nil {
			return fmt.Errorf("node %s -> %s: %w", nodeKey, tKey, err)
		}
	}
	return nil
}

func resolveOfflineCitedFactInfo(ev AuditFragmentEvidence, ref reasoning.FragmentRef, baseInfo verifiedFactInfo) (verifiedFactInfo, bool) {
	if !ref.Claim.HasIndex() {
		return baseInfo, true
	}
	claimTxt, okC := extractOfflineAuditClaimText(ev, ref)
	if !okC {
		return verifiedFactInfo{}, false
	}
	if ev.Proof != nil {
		if bh, hdrUnix := extractConsensusTimeFromProof(ev.Proof); bh > 0 {
			claimTxt = reasoning.AppendConsensusTimeAtoms(ref, bh, reasoning.ConsensusTimeForAnchor(bh, hdrUnix), claimTxt)
		}
	}
	return verifiedFactInfo{text: claimTxt, hdp: ev.HDP}, true
}

func verifyAuditPremiseAncestryOffline(ctx context.Context, bundle *AuditBundle, opts AuditVerifyOptions, out *AuditBundleVerification) error {
	allNodes := make(map[string]AuditFragmentEvidence, len(bundle.Citations)+len(bundle.PremiseAncestors))
	for k, ev := range bundle.Citations {
		allNodes[k] = ev
	}
	for k, ancEv := range bundle.PremiseAncestors {
		if _, _, err := verifyAuditFragmentEvidenceWithPolicy(ctx, ancEv, opts, true); err != nil {
			return fmt.Errorf("premise ancestor %s: %w", k, err)
		}
		allNodes[k] = ancEv
		out.PremiseAncestorsVerified++
	}
	requireAncestors := len(bundle.PremiseAncestors) > 0
	for k, ev := range allNodes {
		if len(ev.Provenance) == 0 {
			continue
		}
		prov, err := core.ParseProvenance(ev.Provenance)
		if err != nil {
			return fmt.Errorf("node %s invalid provenance: %w", k, err)
		}
		for _, e := range prov.Refines {
			if err := verifySingleNodePremiseEdge(k, ev, e, allNodes, requireAncestors); err != nil {
				return err
			}
		}
	}
	return nil
}

// VerifyAuditBundle verifies an §16 AuditBundle completely offline without any SQLite store:
// checks canonical BundleHash, receipt signature + delegations, TruthNote, optional RotationCertChain,
// 256-bit SMT non-revocation proofs, SPV ProofBundles for every citation/rule/policy, Merkle-committed
// PolicyDAGProofs against TrustedPolicyDAGRoot, and full Mangle + quote claim re-grounding.
func VerifyAuditBundle(ctx context.Context, bundle *AuditBundle, opts AuditVerifyOptions) (*AuditBundleVerification, error) {
	out := &AuditBundleVerification{Verdict: "red", TruthNote: reasoning.TruthNote}
	if bundle == nil {
		out.Reason = "nil AuditBundle"
		return out, nil
	}
	fail := func(reason string) (*AuditBundleVerification, error) {
		out.OK = false
		out.Verdict = "red"
		out.Reason = reason
		return out, nil
	}
	wantBH, err := computeAuditBundleHash(*bundle)
	if err != nil || !strings.EqualFold(wantBH, bundle.BundleHash) {
		return fail("AuditBundle hash mismatch (tampered)")
	}
	out.BundleHash = wantBH
	if bundle.TruthNote != reasoning.TruthNote || bundle.Receipt.TruthNote != reasoning.TruthNote {
		return fail("Honesty Rule violated: missing or altered TruthNote")
	}
	rcpHash, err := reasoning.ReceiptHash(bundle.Receipt)
	if err != nil {
		return fail("invalid receipt hash computation")
	}
	out.ReceiptHash = rcpHash
	if bundle.ReceiptToken != "" {
		parsedHash, pErr := reasoning.ParseReceiptToken(bundle.ReceiptToken)
		if pErr != nil || parsedHash != rcpHash {
			return fail("receiptToken mismatches ReceiptHash")
		}
	}
	if err := reasoning.VerifyDelegations(bundle.Receipt); err != nil {
		return fail(err.Error())
	}
	if err := reasoning.VerifyReceiptSignature(bundle.Receipt); err != nil {
		return fail(err.Error())
	}
	bundleNet := strings.TrimSpace(bundle.Receipt.Network)
	if bundleNet == "" {
		bundleNet = strings.TrimSpace(bundle.Network)
	}
	out.Network = bundleNet
	if opts.ExpectedNetwork != "" && bundleNet != "" {
		wantNet := core.NormalizeNetwork(opts.ExpectedNetwork)
		gotNet := core.NormalizeNetwork(bundleNet)
		if wantNet != "" && gotNet != "" && wantNet != gotNet {
			return fail(fmt.Sprintf("%s: receipt network %q does not match verifier network %q", core.ErrCrossNetworkArtifact.Error(), gotNet, wantNet))
		}
	}
	if okRot, reason := verifyAuditRotationAndRevocation(ctx, bundle, opts, out); !okRot {
		return fail(reason)
	}
	if bundle.ReceiptProof != nil {
		if _, err := verifyAuditSPVBundle(ctx, bundle.ReceiptProof, opts); err != nil {
			return fail("receipt anchor " + err.Error())
		}
	}
	if okPol, reason := verifyAuditPolicyProofs(ctx, bundle, opts, out); !okPol {
		return fail(reason)
	}
	return verifyAuditCitationsRulesAndClaims(ctx, bundle, opts, out)
}

func bundleHasAnchoredEvidence(bundle *AuditBundle) bool {
	if bundle == nil {
		return false
	}
	if bundle.ReceiptProof != nil || len(bundle.RotationProofs) > 0 {
		return true
	}
	if bundle.PolicyFragment != nil && !bundle.PolicyFragment.UnanchoredDraft {
		return true
	}
	for _, ev := range bundle.Citations {
		if !ev.UnanchoredDraft {
			return true
		}
	}
	for _, ev := range bundle.PremiseAncestors {
		if !ev.UnanchoredDraft {
			return true
		}
	}
	for _, ev := range bundle.Rules {
		if !ev.UnanchoredDraft {
			return true
		}
	}
	return false
}

func verifyAuditRevocationAnchorBinding(ctx context.Context, rp AuditRevocationProof, opts AuditVerifyOptions) (bool, string) {
	if rp.AnchorBatchMeta == nil || rp.AnchorBatchR == "" || rp.AnchorStateQ == "" || len(rp.AnchorBEEF) == 0 {
		return false, "missing SPV-anchored BatchAnchorZKMeta / AnchorBEEF for RevocationSMTRoot (§19)"
	}
	if !strings.EqualFold(rp.AnchorBatchMeta.RevocationSMTRoot, rp.SMTRootHex) {
		return false, "SMT root mismatches anchored BatchAnchorZKMeta.RevocationSMTRoot"
	}
	gotMeta, okM := store.RecomputeBatchMetaHashMust(rp.AnchorBatchMeta)
	prevQ, _ := hex.DecodeString(rp.AnchorBatchMeta.PrevStateQ)
	rootR, _ := hex.DecodeString(rp.AnchorBatchR)
	mmrR, _ := hex.DecodeString(rp.AnchorBatchMeta.MmrRoot)
	wantQ, _ := hex.DecodeString(rp.AnchorStateQ)
	if !okM || len(rootR) != 32 || len(wantQ) != 32 || !core.EqualBytes(core.ChainStateQ(prevQ, rootR, gotMeta, mmrR), wantQ) {
		return false, "anchored RevocationSMTRoot failed NektarAnchor.StateHash binding check"
	}
	minDepth := opts.MinDepth
	if minDepth <= 0 {
		minDepth = 1
	}
	st, vr := contracts.VerifyAnchorTxBEEF(ctx, rp.AnchorBEEF, opts.Tracker, !opts.OfflineStructural, minDepth)
	validBroadcast := !opts.RequireMined && vr.Reason == "Unsettled" && vr.AncestryVerified
	if st == nil || (!vr.OK && !validBroadcast) {
		return false, fmt.Sprintf("revocation anchor SPV verification failed: %s", vr.Reason)
	}
	if !strings.EqualFold(core.ToHex(st.R), rp.AnchorBatchR) || !strings.EqualFold(core.ToHex(st.StateHash), rp.AnchorStateQ) {
		return false, "revocation proof (AnchorBatchR, AnchorStateQ) mismatches on-chain NektarAnchor state"
	}
	return true, ""
}

func verifyAuditRotationChain(ctx context.Context, bundle *AuditBundle, opts AuditVerifyOptions, out *AuditBundleVerification) (bool, string) {
	genPub := strings.TrimSpace(opts.ExpectedGenesisPub)
	if genPub == "" {
		genPub = strings.TrimSpace(bundle.GenesisIssuerPub)
	}
	if genPub == "" {
		return true, ""
	}
	if len(bundle.RotationChain) == 0 {
		if !strings.EqualFold(genPub, bundle.Receipt.IssuerPub) {
			return false, "receipt issuerPub mismatches expected genesis pubkey (missing RotationChain)"
		}
		return true, ""
	}
	tipPub, rErr := contracts.VerifyRotationCertChainAt(genPub, bundle.RotationChain, bundle.Receipt.Timestamp)
	if rErr != nil {
		return false, fmt.Sprintf("rotation certificate chain invalid: %v", rErr)
	}
	if !strings.EqualFold(tipPub, bundle.Receipt.IssuerPub) {
		return false, "rotation certificate chain tip mismatches receipt issuerPub"
	}
	for i, rpb := range bundle.RotationProofs {
		if _, err := verifyAuditSPVBundle(ctx, rpb, opts); err != nil {
			return false, fmt.Sprintf("rotation proof %d %v", i, err)
		}
	}
	out.RotationVerified = true
	return true, ""
}

func verifyAuditRotationAndRevocation(ctx context.Context, bundle *AuditBundle, opts AuditVerifyOptions, out *AuditBundleVerification) (bool, string) {
	if okChain, reason := verifyAuditRotationChain(ctx, bundle, opts, out); !okChain {
		return false, reason
	}
	if len(bundle.RevocationProofs) == 0 {
		return false, "missing §19 Sparse Merkle non-revocation proof for receipt issuer"
	}
	requireAnchoredSMT := !opts.AllowUnanchored || bundleHasAnchoredEvidence(bundle)
	issuerCovered := false
	for _, rp := range bundle.RevocationProofs {
		if strings.EqualFold(rp.KeyID, bundle.Receipt.IssuerPub) {
			issuerCovered = true
		}
		if rp.SMTProof == nil || rp.SMTProof.Included {
			return false, fmt.Sprintf("key %s is revoked or missing SMT non-inclusion proof", rp.KeyID)
		}
		wantKey := RevocationKeyDigest(rp.KeyID)
		if !strings.EqualFold(rp.SMTProof.KeyHex, hex.EncodeToString(wantKey[:])) {
			return false, fmt.Sprintf("SMT proof keyHex mismatch for %s", rp.KeyID)
		}
		if err := core.VerifySMTProof(rp.SMTProof, rp.SMTRootHex); err != nil {
			return false, fmt.Sprintf("SMT non-inclusion proof failed for %s: %v", rp.KeyID, err)
		}
		if requireAnchoredSMT || rp.AnchorBatchMeta != nil || len(rp.AnchorBEEF) > 0 {
			if okB, reasonB := verifyAuditRevocationAnchorBinding(ctx, rp, opts); !okB {
				return false, reasonB
			}
		}
		out.RevocationsVerified++
	}
	if !issuerCovered {
		return false, "receipt issuerPub missing from RevocationProofs"
	}
	return true, ""
}

func verifyAuditPolicyProofs(ctx context.Context, bundle *AuditBundle, opts AuditVerifyOptions, out *AuditBundleVerification) (bool, string) {
	if bundle.PolicyFragment != nil {
		if _, _, err := verifyAuditFragmentEvidence(ctx, *bundle.PolicyFragment, opts); err != nil {
			return false, "policy fragment: " + err.Error()
		}
		if bundle.Receipt.PolicyCommitHash != "" {
			var pObj struct {
				Hash string `json:"hash"`
			}
			if json.Unmarshal(bundle.PolicyFragment.Data, &pObj) != nil {
				return false, "policy fragment: invalid JSON payload"
			}
			joint := ComputeJointPolicyHash(pObj.Hash, bundle.PolicyDAGRoot)
			if !strings.EqualFold(pObj.Hash, bundle.Receipt.PolicyCommitHash) && !strings.EqualFold(joint, bundle.Receipt.PolicyCommitHash) {
				return false, "policy fragment hash mismatches receipt policyCommitHash"
			}
		}
	}
	wantDAGRoot := strings.TrimSpace(opts.TrustedPolicyDAGRoot)
	if wantDAGRoot != "" && !strings.EqualFold(wantDAGRoot, bundle.PolicyDAGRoot) {
		return false, fmt.Sprintf("AuditBundle policyDagRoot %s != verifier trusted root %s", bundle.PolicyDAGRoot, wantDAGRoot)
	}
	if wantDAGRoot == "" {
		wantDAGRoot = bundle.PolicyDAGRoot
	}
	if wantDAGRoot == "" {
		return true, ""
	}
	for _, ref := range bundle.Receipt.FragmentRefs {
		key := refKeyStr(ref)
		ev, okE := bundle.Citations[key]
		if !okE {
			return false, fmt.Sprintf("missing citation evidence for %s", key)
		}
		dp, okP := bundle.PolicyDAGProofs[key]
		if !okP || dp == nil {
			return false, fmt.Sprintf("missing PolicyDAGProof for citation %s", key)
		}
		res := policy.Resource{
			Type:      "Fragment",
			ID:        key,
			Level:     int64(ev.Level),
			Shard:     ev.Shard,
			Class:     ev.Class,
			Distilled: ev.Distilled,
		}
		if err := policy.VerifyPolicyDAGProof(dp, wantDAGRoot, bundle.PolicyPrincipal, "read", res); err != nil {
			return false, fmt.Sprintf("PolicyDAGProof failed for %s: %v", key, err)
		}
		out.PolicyDAGVerified++
	}
	return true, ""
}

func verifyAuditCitationsRulesAndClaims(
	ctx context.Context,
	bundle *AuditBundle,
	opts AuditVerifyOptions,
	out *AuditBundleVerification,
) (*AuditBundleVerification, error) {
	fail := func(reason string) (*AuditBundleVerification, error) {
		out.OK = false
		out.Verdict = "red"
		out.Reason = reason
		return out, nil
	}
	factsByRef := make(map[reasoning.FragmentRef]verifiedFactInfo, len(bundle.Citations))
	verifiedEvByKey := make(map[string]verifiedFactInfo, len(bundle.Citations))
	for _, ref := range bundle.Receipt.FragmentRefs {
		key := refKeyStr(ref)
		ev, ok := bundle.Citations[key]
		if !ok {
			return fail(fmt.Sprintf("missing citation %s#%d in AuditBundle", ref.Shard, ref.Seq))
		}
		baseInfo, already := verifiedEvByKey[key]
		if !already {
			txt, anchorState, err := verifyAuditFragmentEvidence(ctx, ev, opts)
			if err != nil {
				return fail(err.Error())
			}
			switch anchorState {
			case "mined":
				out.CitationsMined++
			case "broadcast":
				out.CitationsBroadcast++
			case "draft":
				out.CitationsDraft++
			}
			if ev.ClaimProof != nil {
				out.ClaimProofsVerified += len(ev.DisclosedOpenings)
			}
			baseInfo = verifiedFactInfo{text: txt, hdp: ev.HDP}
			verifiedEvByKey[key] = baseInfo
			factsByRef[ref.BaseRef()] = baseInfo
			out.CitationsVerified++
		}
		resolvedInfo, okInfo := resolveOfflineCitedFactInfo(ev, ref, baseInfo)
		if !okInfo {
			return fail(fmt.Sprintf("citation %s claim index out of bounds or hash mismatch", ref.String()))
		}
		factsByRef[ref] = resolvedInfo
	}
	if err := verifyAuditPremiseAncestryOffline(ctx, bundle, opts, out); err != nil {
		return fail(err.Error())
	}
	if err := verifyAuditShardTransitionsOffline(bundle, out); err != nil {
		return fail(err.Error())
	}

	ruleHashesByRef := make(map[reasoning.FragmentRef]map[string]bool, len(bundle.Rules))
	var committedRules []reasoning.CommittedRule
	for _, ev := range bundle.Rules {
		if _, _, err := verifyAuditFragmentEvidence(ctx, ev, opts); err != nil {
			return fail(err.Error())
		}
		rr := reasoning.FragmentRef{Shard: ev.Shard, Seq: ev.Seq}
		hset, reason := extractRuleHashesFromFragment(rr, store.FragmentRecord{Class: ev.Class, Data: ev.Data})
		if reason != "" {
			return fail(reason)
		}
		ruleHashesByRef[rr] = hset
		for _, rt := range extractStoredAxiomRules(ev.Data) {
			rc := rr
			committedRules = append(committedRules, reasoning.CommittedRule{
				RuleText: rt,
				Ref:      &rc,
				RuleHash: reasoning.ComputeRuleHash(rt),
			})
		}
		out.RulesVerified++
	}

	negSnapshotFacts, err := verifyAuditNegationSnapshotsOffline(ctx, bundle, opts)
	if err != nil {
		return fail(err.Error())
	}
	if err := verifyAuditDerivationsOffline(&bundle.Receipt, factsByRef, ruleHashesByRef, committedRules, negSnapshotFacts, out); err != nil {
		return fail(err.Error())
	}
	if len(bundle.Receipt.GroundedClaims) > 0 {
		rep, err := reasoning.GroundWithProofs(bundle.Receipt.GroundedClaims, func(ref reasoning.FragmentRef) (bool, string, string) {
			info, ok := factsByRef[ref]
			return ok, info.text, info.hdp
		}, "remove", committedRules)
		if err != nil || len(rep.Kept) != len(bundle.Receipt.GroundedClaims) {
			return fail("AuditBundle claims failed offline re-grounding against SPV-verified citations")
		}
	}
	out.OK = true
	switch {
	case out.CitationsDraft > 0:
		out.Verdict = "amber"
		out.Reason = "signed unanchored draft AuditBundle verified offline (--allow-unanchored)"
	case out.CitationsBroadcast > 0:
		out.Verdict = "amber"
		out.Reason = "AuditBundle SPV-verified offline (anchor broadcast on-chain with mined input ancestry; awaiting block confirmation)"
	case bundle.Receipt.GroundingTier == "quote-synthesis":
		out.Verdict = "amber"
		out.Reason = "AuditBundle verified offline (lexical quote synthesis without formal derivation or full verbatim span, §18)"
	default:
		out.Verdict = "green"
		out.Reason = "self-contained AuditBundle SPV, PolicyDAG, non-revocation, and grounding proofs verified offline"
	}
	return out, nil
}

func verifyAuditDerivationsOffline(
	rcp *reasoning.Receipt,
	factsByRef map[reasoning.FragmentRef]verifiedFactInfo,
	ruleHashesByRef map[reasoning.FragmentRef]map[string]bool,
	committedRules []reasoning.CommittedRule,
	extraNegFacts []string,
	out *AuditBundleVerification,
) error {
	factVer := func(ref reasoning.FragmentRef, expectedHDP string, atom string) error {
		info, ok := factsByRef[ref]
		if !ok {
			return fmt.Errorf("cited fact %s#%d missing", ref.Shard, ref.Seq)
		}
		if expectedHDP != "" && !strings.EqualFold(info.hdp, expectedHDP) {
			return fmt.Errorf("cited fact %s#%d HDP mismatch", ref.Shard, ref.Seq)
		}
		wantAtom, okA := reasoning.ParseGroundFact(atom)
		if !okA {
			return fmt.Errorf("invalid ground atom %q", atom)
		}
		for line := range strings.SplitSeq(info.text, "\n") {
			if parsed, okL := reasoning.ParseGroundFact(line); okL && parsed.String() == wantAtom.String() {
				return nil
			}
		}
		return fmt.Errorf("atom %s not found in %s#%d", wantAtom.String(), ref.Shard, ref.Seq)
	}
	ruleVer := func(ref *reasoning.FragmentRef, ruleHash string, _ string) error {
		if ref == nil {
			return errors.New("uncommitted rule (missing ruleRef)")
		}
		if hset, ok := ruleHashesByRef[*ref]; !ok || !hset[ruleHash] {
			return fmt.Errorf("rule %s not verified at %s#%d", ruleHash, ref.Shard, ref.Seq)
		}
		return nil
	}
	var allFacts, allRules []string
	for _, info := range factsByRef {
		for line := range strings.SplitSeq(info.text, "\n") {
			if a, okA := reasoning.ParseGroundFact(line); okA {
				allFacts = append(allFacts, a.String())
			} else if tr, okT := reasoning.ParseNTripleLine(line); okT {
				if atoms, aErr := tr.ToMangleAtoms(); aErr == nil {
					allFacts = append(allFacts, atoms...)
				}
			}
		}
	}
	allFacts = append(allFacts, extraNegFacts...)
	for _, cr := range committedRules {
		allRules = append(allRules, cr.RuleText)
	}
	negVer := func(posAtom string) error {
		return reasoning.CheckNotEntailed(allFacts, allRules, posAtom)
	}
	for i := range rcp.Derivations {
		if err := reasoning.VerifyDerivationProofWithNegation(&rcp.Derivations[i], factVer, ruleVer, negVer); err != nil {
			return fmt.Errorf("derivation %d invalid: %w", i, err)
		}
		out.DerivationsVerified++
	}
	return nil
}

func extractOfflineAuditClaimText(ev AuditFragmentEvidence, ref reasoning.FragmentRef) (string, bool) {
	if !ref.Claim.HasIndex() {
		return string(ev.Data), true
	}
	idx := ref.Claim.Index()
	for _, op := range ev.DisclosedOpenings {
		if op.Claim.Index == idx {
			if ref.ClaimHash != "" && !strings.EqualFold(ref.ClaimHash, op.Claim.ClaimHash) {
				return "", false
			}
			txt := op.Claim.Text
			if op.Claim.Literal != "" && !strings.Contains(txt, op.Claim.Literal) {
				txt = strings.TrimRight(txt, "\n") + "\n" + op.Claim.Literal
			}
			return txt, true
		}
	}
	claims := core.SegmentAtomicClaims(string(ev.Data))
	if idx < 0 || idx >= len(claims) {
		return "", false
	}
	c := claims[idx]
	if ref.ClaimHash != "" && !strings.EqualFold(ref.ClaimHash, c.ClaimHash) {
		return "", false
	}
	return c.Text, true
}
