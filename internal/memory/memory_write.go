package memory

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/kryptokrates/nektar/internal/bstack"
	"github.com/kryptokrates/nektar/internal/core"
	"github.com/kryptokrates/nektar/internal/jevgraph"
	"github.com/kryptokrates/nektar/internal/lattice"
	"github.com/kryptokrates/nektar/internal/memrepo"
	"github.com/kryptokrates/nektar/internal/nmu"
	"github.com/kryptokrates/nektar/internal/policy"
	"github.com/kryptokrates/nektar/internal/reasoning"
	"github.com/kryptokrates/nektar/internal/store"
)

// RememberInput describes a fragment (text fact, semantic triples, or volumetric file/blob) to commit into a Memory Repo.
// Private-by-default: every non-system fragment is CLKA-encrypted at rest unless Public: true is explicitly set
// (or BorgGroup is set for multi-party group epoch encryption).
type RememberInput struct {
	Shard         string                `json:"shard"`
	Branch        string                `json:"branch,omitempty"`
	Path          string                `json:"path,omitempty"`
	MediaType     string                `json:"mediaType,omitempty"`
	Text          string                `json:"text"`
	Blob          []byte                `json:"blob,omitempty"`
	ChirpURL      string                `json:"chirpUrl,omitempty"`
	CommitMessage string                `json:"commitMessage,omitempty"`
	ExtraParents  []memrepo.ParentRef   `json:"extraParents,omitempty"`
	Source        string                `json:"source,omitempty"`
	Level         int                   `json:"level,omitempty"`
	Class         string                `json:"class,omitempty"`
	Public        bool                  `json:"public,omitempty"`    // explicit opt-out of CLKA encryption-at-rest
	BorgGroup     string                `json:"borgGroup,omitempty"` // if set, seals via BRC-369 keyed under group epoch
	Modality      *core.Modality          `json:"modality,omitempty"`
	Refines       []core.RefinementEdge   `json:"refines,omitempty"`
	Claims        []ClaimSpec             `json:"claims,omitempty"`      // optional explicit atomic claims (default: SegmentAtomicClaims)
	FromReceipt   string                  `json:"fromReceipt,omitempty"` // optional nektarr1.* receipt token creating a 'derived' AORG vertex
	TargetClaim   *int                    `json:"targetClaim,omitempty"` // optional 0-based claim index when Supersedes > 0 targets a single sub-claim
	PremiseRefs   []reasoning.FragmentRef `json:"premiseRefs,omitempty"` // explicit premises elevating output classification floor (App E)
	CodePins      []core.CodePinRef       `json:"codePins,omitempty"`
	Triples       []reasoning.Triple    `json:"triples,omitempty"`
	CallerPub     string                `json:"callerPub,omitempty"`
	Principal     *policy.Principal     `json:"principal,omitempty"`
	Supersedes        int64                    `json:"supersedes,omitempty"`
	Tainted           bool                     `json:"tainted,omitempty"`
	Distilled         bool                     `json:"distilled,omitempty"` // true iff passed fail-closed PII/secret distillation gate
	AutoAnchor        bool                     `json:"autoAnchor,omitempty"`
	Extra             map[string]string        `json:"extra,omitempty"`
	Ontology          string                   `json:"ontology,omitempty"`       // domain ontology repo name (ont-<domain>) or 64-hex OntologyID
	OntologyStrict    bool                     `json:"ontologyStrict,omitempty"` // fail closed if Jev evaluator is offline
	EntityHints       []jevgraph.EntityEntry   `json:"entityHints,omitempty"`
	PreExtractedEdges []jevgraph.ExtractedEdge `json:"preExtractedEdges,omitempty"`
	DistilledEdges    []jevgraph.ExtractedEdge `json:"distilledEdges,omitempty"` // verbatim-span edges produced by SleepCycle distillation
	NMU               *nmu.Spec                `json:"nmu,omitempty"`            // optional NMU-1 commodity metadata
	FreshnessClass    string                   `json:"freshnessClass,omitempty"`
	ValidUntilUnix    int64                    `json:"validUntilUnix,omitempty"`
	SubjectVersion    string                   `json:"subjectVersion,omitempty"`
	UsageRights       string                   `json:"usageRights,omitempty"`
	GradeMismatch     bool                     `json:"gradeMismatch,omitempty"`     // true when buyer post-reveal verification flagged downgrade
	QuarantineEdges   bool                     `json:"quarantineEdges,omitempty"`   // when true, skip indexing untrusted edges into knowledge_edges
	PreserveTree      bool                     `json:"preserveTree,omitempty"`      // when true, append searchable fragment/commit without altering Git TreeObject
	TreeFileBytes     []byte                   `json:"-"`                           // optional full-file bytes for 1:1 Git TreeObject on multi-chunk files
	TreeFileMediaType string                   `json:"-"`                           // optional mediaType override for TreeFileBytes
	ModelIDOverride   string                   `json:"modelIdOverride,omitempty"`   // optional declared extractor modelId (Honesty Rule)
}

// RememberResult summarizes a persisted, Git-committed, automaton-transitioned fragment.
type RememberResult struct {
	Shard            string                     `json:"shard"`
	Branch           string                     `json:"branch,omitempty"`
	Path             string                     `json:"path,omitempty"`
	Seq              int64                      `json:"seq"`
	AORGKind         core.AORGKind              `json:"aorgKind"`
	Claims           []core.AtomicClaim         `json:"claims,omitempty"`
	HDP              string                     `json:"hdp"`
	Leaf             string                     `json:"leaf"`
	MPERoot          string                     `json:"mpeRoot,omitempty"`
	CommitHash       string                     `json:"commitHash,omitempty"`
	TreeHash         string                     `json:"treeHash,omitempty"`
	TransitionHash   string                     `json:"transitionHash,omitempty"`
	DeltaPatchHash   string                     `json:"deltaPatchHash,omitempty"`
	StateQ           string                     `json:"stateQ,omitempty"`
	ChirpURL         string                     `json:"chirpUrl,omitempty"`
	Encrypted        bool                       `json:"encrypted"`
	Public           bool                       `json:"public,omitempty"`
	Distilled        bool                       `json:"distilled,omitempty"`
	LatticeEpoch     uint64                     `json:"latticeEpoch,omitempty"`
	BorgGroup        string                     `json:"borgGroup,omitempty"`
	BorgEpoch        int64                      `json:"borgEpoch,omitempty"`
	Refines          []core.RefinementEdge      `json:"refines,omitempty"`
	Dedup            bool                       `json:"dedup"`
	AnchorTxID       string                     `json:"anchorTxid,omitempty"`
	ImpactedReceipts []string                   `json:"impactedReceipts,omitempty"`
	OntologyID       string                     `json:"ontologyId,omitempty"`
	EdgesRoot        string                     `json:"edgesRoot,omitempty"`
	Extraction       *jevgraph.ExtractionResult `json:"extraction,omitempty"`
	NMU              *nmu.Spec                  `json:"nmu,omitempty"`
}

func appendRememberTriples(in *RememberInput) error {
	if len(in.Triples) == 0 {
		return nil
	}
	var atomLines []string
	for i, tr := range in.Triples {
		fin, tErr := reasoning.FinalizeTriple(tr)
		if tErr != nil {
			return fmt.Errorf("memory: triple %d invalid: %w", i, tErr)
		}
		atoms, aErr := fin.ToMangleAtoms()
		if aErr != nil {
			return fmt.Errorf("memory: triple %d mangle encoding: %w", i, aErr)
		}
		atomLines = append(atomLines, atoms...)
		if fin.Level > in.Level {
			in.Level = fin.Level
		}
		if in.Modality == nil && fin.Modality != nil {
			cp := *fin.Modality
			in.Modality = &cp
		}
	}
	joined := strings.Join(atomLines, "\n")
	if strings.TrimSpace(in.Text) == "" {
		in.Text = joined
	} else {
		in.Text = strings.TrimRight(in.Text, "\n") + "\n" + joined
	}
	return nil
}

func buildClaimSpecsFromGroundedClaims(claims []reasoning.Claim, reasonTag string) []ClaimSpec {
	specs := make([]ClaimSpec, 0, len(claims))
	for _, gc := range claims {
		var prems []core.RefinementEdge
		for _, cite := range gc.Cites {
			if IsSystemShard(cite.Shard) {
				continue
			}
			prems = append(prems, core.RefinementEdge{
				TargetShard:     cite.Shard,
				TargetSeq:       cite.Seq,
				TargetClaim:     cite.Claim.IntPtr(),
				TargetClaimHash: cite.ClaimHash,
				Kind:            core.RefinementDerivedFrom,
				Reason:          reasonTag,
			})
		}
		specs = append(specs, ClaimSpec{
			Text:     gc.Text,
			Literal:  gc.Literal,
			Premises: prems,
		})
	}
	return specs
}

func appendDerivedEdgesFromFragmentRefs(dst []core.RefinementEdge, refs []reasoning.FragmentRef, reasonTag string) []core.RefinementEdge {
	for _, ref := range refs {
		if IsSystemShard(ref.Shard) {
			continue
		}
		dst = append(dst, core.RefinementEdge{
			TargetShard:     ref.Shard,
			TargetSeq:       ref.Seq,
			TargetClaim:     ref.Claim.IntPtr(),
			TargetClaimHash: ref.ClaimHash,
			Kind:            core.RefinementDerivedFrom,
			Reason:          reasonTag,
		})
	}
	return dst
}

func (s *Service) expandRememberFromReceipt(ctx context.Context, tok string, in *RememberInput) error {
	vr, err := s.VerifyReceipt(ctx, tok)
	if err != nil {
		return fmt.Errorf("memory: verify fromReceipt: %w", err)
	}
	if vr == nil || !vr.OK || vr.Receipt == nil {
		reason := "unknown or invalidated receipt"
		if vr != nil && vr.Reason != "" {
			reason = vr.Reason
		}
		return fmt.Errorf("memory: fromReceipt rejected (%s)", reason)
	}
	rcpHash, pErr := reasoning.ParseReceiptToken(tok)
	if pErr != nil {
		rcpHash = vr.ReceiptHash
	}
	shortHash := rcpHash
	if len(shortHash) > 12 {
		shortHash = shortHash[:12]
	}
	reasonTag := "derived_from_receipt:" + shortHash
	in.PremiseRefs = append(in.PremiseRefs, vr.Receipt.RuleRefs...)

	if len(in.Claims) == 0 && strings.TrimSpace(in.Text) == "" && len(vr.Receipt.GroundedClaims) > 0 {
		in.Claims = buildClaimSpecsFromGroundedClaims(vr.Receipt.GroundedClaims, reasonTag)
		in.Text = vr.Receipt.Answer
	} else {
		if strings.TrimSpace(in.Text) == "" {
			in.Text = vr.Receipt.Answer
		}
		in.Refines = appendDerivedEdgesFromFragmentRefs(in.Refines, vr.Receipt.FragmentRefs, reasonTag)
	}
	if strings.TrimSpace(in.Source) == "" {
		srcHash := rcpHash
		if len(srcHash) > 16 {
			srcHash = srcHash[:16]
		}
		in.Source = "receipt:" + srcHash
	}
	return nil
}

func expandRememberClaimSpecs(in *RememberInput) {
	if len(in.Claims) == 0 {
		return
	}
	var claimTexts []string
	for idx, cs := range in.Claims {
		if t := strings.TrimSpace(cs.Text); t != "" {
			claimTexts = append(claimTexts, t)
		}
		for _, prem := range cs.Premises {
			if prem.Kind == "" {
				prem.Kind = core.RefinementDerivedFrom
			}
			if prem.SourceClaim == nil {
				prem.SourceClaim = core.IntPtr(idx)
			}
			if len(in.Refines) < 32 {
				in.Refines = append(in.Refines, prem)
			}
		}
	}
	if strings.TrimSpace(in.Text) == "" && len(claimTexts) > 0 {
		in.Text = strings.Join(claimTexts, "\n")
	}
}

func (s *Service) expandRememberAORGInputs(ctx context.Context, in *RememberInput) error {
	if strings.TrimSpace(in.Shard) == "" {
		in.Shard = "default"
	}
	if tok := strings.TrimSpace(in.FromReceipt); tok != "" {
		if err := s.expandRememberFromReceipt(ctx, tok, in); err != nil {
			return err
		}
	}
	expandRememberClaimSpecs(in)

	// When Supersedes targets a single sub-claim (TargetClaim != nil), emit a claim-scoped RefinementSupersedes
	// edge and clear legacy whole-fragment Supersedes so sibling claims remain active in CurrentView.
	if in.Supersedes > 0 && in.TargetClaim != nil {
		supEdge, sErr := s.ResolveSupersedesEdge(in.Shard, in.Supersedes)
		if sErr != nil {
			return sErr
		}
		if supEdge != nil {
			supEdge.TargetClaim = core.IntPtr(*in.TargetClaim)
			in.Refines = append(in.Refines, *supEdge)
		}
		in.Supersedes = 0
	}
	return nil
}

func (s *Service) resolveRememberRefinements(in RememberInput) ([]core.RefinementEdge, error) {
	rawRefines := append([]core.RefinementEdge(nil), in.Refines...)
	if in.Supersedes > 0 && !hasSupersedesEdge(rawRefines, in.Shard, in.Supersedes) {
		supEdge, sErr := s.ResolveSupersedesEdge(in.Shard, in.Supersedes)
		if sErr != nil {
			return nil, sErr
		}
		if supEdge != nil {
			rawRefines = append(rawRefines, *supEdge)
		}
	}
	return s.ResolveAndValidateRefinements(in.Shard, rawRefines)
}

func hasSupersedesEdge(edges []core.RefinementEdge, shard string, seq int64) bool {
	for _, e := range edges {
		if e.Kind == core.RefinementSupersedes && e.TargetSeq == seq && (e.TargetShard == "" || e.TargetShard == shard) {
			return true
		}
	}
	return false
}

func (s *Service) prepareRememberPayload(in RememberInput, normPath string, isEncrypted bool) ([]byte, []byte, string, error) {
	payloadBytes := []byte(in.Text)
	var contentSHA []byte
	chirpURL := strings.TrimSpace(in.ChirpURL)

	switch {
	case len(in.Blob) > 0:
		sum := sha256.Sum256(in.Blob)
		contentSHA = sum[:]
		if !isEncrypted && chirpURL == "" && s.objects != nil {
			u, _, _, cErr := bstack.StoreChirpWithHashes(s.objects, in.Blob)
			if cErr != nil {
				if len(in.Blob) > memrepo.InlineBlobMaxBytes {
					return nil, nil, "", fmt.Errorf("memory: store volumetric chirp blob: %w", cErr)
				}
			} else {
				chirpURL = u
			}
		} else if !isEncrypted && chirpURL == "" && s.objects == nil && len(in.Blob) > memrepo.InlineBlobMaxBytes {
			return nil, nil, "", errors.New("memory: volumetric blob (>64 KiB) requires configured CHIRP object store")
		}
		if isEncrypted {
			// For encrypted binary blobs (Borg or CLKA), HDP MUST commit to the exact plaintext bytes
			// sealed inside the envelope so Recall's VerifyHDP(opened, ...) succeeds cleanly.
			payloadBytes = in.Blob
		} else if len(payloadBytes) == 0 {
			label := normPath
			if label == "" {
				label = "attachment.bin"
			}
			// Commit the full 256-bit SHA-256 digest of in.Blob into HDP (preserving [file:...] UI descriptor prefix).
			payloadBytes = []byte(fmt.Sprintf("[file:%s sha256:%s bytes:%d]", label, hex.EncodeToString(contentSHA), len(in.Blob)))
		}
	case chirpURL != "":
		if resolved, rErr := bstack.ResolveChirp(s.objects, chirpURL); rErr == nil {
			sum := sha256.Sum256(resolved)
			contentSHA = sum[:]
		}
		if len(payloadBytes) == 0 {
			payloadBytes = []byte(fmt.Sprintf("[chirp:%s]", chirpURL))
		}
	}
	return payloadBytes, contentSHA, chirpURL, nil
}

func (s *Service) sealBorgFragment(in RememberInput, contentID [32]byte, sealTarget []byte, rec *store.FragmentRecord) error {
	caller := in.CallerPub
	if caller == "" {
		caller = s.port.IdentityPubHex()
	}
	grp, ok := s.groups.GetGroup(in.BorgGroup)
	if !ok {
		var err error
		grp, err = s.groups.CreateGroup(in.BorgGroup, in.BorgGroup, caller)
		if err != nil {
			return err
		}
	}
	epoch := grp.CurrentEpoch
	epochSym, _, err := s.groups.AuthorizeEpochKey(context.Background(), in.BorgGroup, caller, "write", epoch)
	if err != nil {
		return fmt.Errorf("memory: borg encrypt access: %w", err)
	}
	defer core.Zero32Array(&epochSym)
	env, contentKey, err := bstack.SealForEpoch(in.BorgGroup, epoch, epochSym, contentID, sealTarget)
	core.Zero32Array(&contentKey)
	if err != nil {
		return err
	}
	metaBytes, err := json.Marshal(env)
	if err != nil {
		return err
	}
	rec.Data = nil // never store plaintext alongside BRC-369 ciphertext
	rec.Ciphertext, err = hex.DecodeString(env.Ciphertext)
	if err != nil {
		return fmt.Errorf("memory: decode sealed ciphertext: %w", err)
	}
	rec.KeyedMeta = metaBytes
	rec.BorgGroup = in.BorgGroup
	rec.BorgEpoch = epoch
	return nil
}

func (s *Service) combinedPolicyCommitmentHash() string {
	cedarHash := ""
	if pc := s.PolicyCommit(); pc != nil && pc.Hash != "" {
		cedarHash = pc.Hash
	} else if defPC, pErr := policy.Canonicalize("default", policy.DefaultPolicySet); pErr == nil && defPC != nil {
		cedarHash = defPC.Hash
	}
	if dag := s.PolicyDAG(); dag != nil && dag.RootHex() != "" && cedarHash != "" {
		return core.ToHex(core.DSHA256(core.Concat(
			[]byte("nektar:policy-joint:v1"),
			decodeHex32(cedarHash),
			decodeHex32(dag.RootHex()),
		)))
	}
	return cedarHash
}

func (s *Service) latestShardAnchorRootHex(shard string) string {
	if s != nil && s.db != nil {
		if anchors, err := s.db.ListAnchorSummaries(shard); err == nil && len(anchors) > 0 {
			if rh := strings.ToLower(strings.TrimSpace(anchors[len(anchors)-1].RootHex)); len(rh) == 64 {
				return rh
			}
		}
	}
	return strings.Repeat("0", 64)
}

func (s *Service) buildLatticeSealContext(shard, contextTag string, nowUnix int64) lattice.SealContext {
	if nowUnix <= 0 {
		nowUnix = time.Now().Unix()
	}
	return lattice.SealContext{
		PolicyHash: s.combinedPolicyCommitmentHash(),
		Timestamp:  nowUnix,
		ContextTag: contextTag,
		RefRoot:    s.latestShardAnchorRootHex(shard),
	}
}

func (s *Service) computePrivateContentDigest(ctx context.Context, shard string, epoch uint64, level int, plaintext []byte) string {
	if s != nil && s.lattice != nil {
		if macHex, err := s.lattice.ComputeTierContentHMAC(ctx, shard, epoch, level, plaintext); err == nil && len(macHex) == 64 {
			return macHex
		}
	}
	sum := sha256.Sum256(plaintext)
	return hex.EncodeToString(sum[:])
}

func (s *Service) sealRememberFragment(ctx context.Context, in RememberInput, hdp, data []byte, useCLKA bool, rec *store.FragmentRecord) error {
	sealTarget := data
	if len(in.Blob) > 0 {
		sealTarget = in.Blob
	}
	var contentID [32]byte
	copy(contentID[:], hdp)

	if in.BorgGroup != "" {
		return s.sealBorgFragment(in, contentID, sealTarget, rec)
	}
	if !useCLKA {
		return nil
	}
	// Private-by-default Cryptographic Lattice Key Assignment (CLKA v3): Two-Party BRC-42 ECDH root K_{U,A}
	// + full Paper §6 Eq. (316) context (t_i, psi_i, rho_i, pi_i, l) + provenance HDP bound into HKDF fragment keys.
	sctx := s.buildLatticeSealContext(in.Shard, "fragment:"+rec.Class, rec.CreatedAt)
	env, contentKey, err := s.lattice.SealFragmentWithContext(ctx, in.Shard, in.Level, rec.Class, sctx, contentID, sealTarget)
	core.Zero32Array(&contentKey)
	if err != nil {
		return fmt.Errorf("memory: lattice seal fragment: %w", err)
	}
	metaBytes, err := json.Marshal(env)
	if err != nil {
		return err
	}
	rec.Data = nil // zero plaintext at rest
	rec.Ciphertext, err = hex.DecodeString(env.Ciphertext)
	if err != nil {
		return fmt.Errorf("memory: decode lattice ciphertext: %w", err)
	}
	if len(in.Blob) > 0 && rec.ChirpURL == "" {
		if s.objects != nil {
			// Store ONLY encrypted ciphertext bytes in CHIRP for volumetric blobs (never plaintext).
			u, _, _, cErr := bstack.StoreChirpWithHashes(s.objects, rec.Ciphertext)
			if cErr != nil {
				if len(in.Blob) > memrepo.InlineBlobMaxBytes {
					return fmt.Errorf("memory: store encrypted volumetric chirp blob: %w", cErr)
				}
			} else {
				rec.ChirpURL = u
			}
		} else if len(in.Blob) > memrepo.InlineBlobMaxBytes {
			return errors.New("memory: encrypted volumetric blob (>64 KiB) requires configured CHIRP object store")
		}
	}
	rec.KeyedMeta = metaBytes
	rec.LatticeEpoch = env.Epoch
	return nil
}

type rememberGraphResult struct {
	ontologyID        string
	edgesRoot         string
	extractionRes     *jevgraph.ExtractionResult
	allowedPredicates map[string]struct{}
}

func validatePreExtractedRememberEdges(
	compiledOnt *jevgraph.CompiledOntology,
	text string,
	existingTriples []reasoning.Triple,
	preEdges []jevgraph.ExtractedEdge,
) (*jevgraph.ExtractionResult, error) {
	res := &jevgraph.ExtractionResult{
		OntologyID:      compiledOnt.ID,
		OntologyName:    compiledOnt.Ontology.Name,
		ExtractorStatus: "pre_extracted",
		AdvisoryNote:    jevgraph.AdvisoryExtractionNote,
	}
	running := append([]reasoning.Triple(nil), existingTriples...)
	var accepted []jevgraph.ExtractedEdge
	for _, pe := range preEdges {
		pe.OntologyID = compiledOnt.ID
		valEdge, vErr := jevgraph.ValidateEdgeAgainstOntology(compiledOnt, text, pe, running, nil)
		if vErr != nil {
			pe.Status = jevgraph.EdgeRejected
			pe.Reason = vErr.Error()
			res.Edges = append(res.Edges, pe)
			res.RejectedCount++
			continue
		}
		valEdge.Status = jevgraph.EdgeAccepted
		valEdge.Reason = "accepted"
		res.Edges = append(res.Edges, valEdge)
		accepted = append(accepted, valEdge)
		res.AcceptedCount++
		running = append(running, valEdge.Triple)
	}
	er, rErr := jevgraph.ComputeEdgesRoot(accepted)
	if rErr != nil {
		return nil, fmt.Errorf("memory: compute edges root: %w", rErr)
	}
	res.EdgesRoot = er
	return res, nil
}

func extractDistilledRememberGraph(in RememberInput) (rememberGraphResult, error) {
	var out rememberGraphResult
	if in.Extra != nil && strings.TrimSpace(in.Extra["ontologyId"]) != "" {
		out.ontologyID = strings.ToLower(strings.TrimSpace(in.Extra["ontologyId"]))
	}
	var accepted []jevgraph.ExtractedEdge
	for _, de := range in.DistilledEdges {
		if out.ontologyID == "" && de.OntologyID != "" {
			out.ontologyID = strings.ToLower(strings.TrimSpace(de.OntologyID))
		}
		fin, tErr := reasoning.FinalizeTriple(de.Triple)
		if tErr != nil {
			continue
		}
		de.Triple = fin
		if de.OntologyID == "" {
			de.OntologyID = out.ontologyID
		}
		if de.Status == "" {
			de.Status = jevgraph.EdgeAccepted
		}
		if de.Status == jevgraph.EdgeAccepted {
			accepted = append(accepted, de)
		}
	}
	if len(accepted) == 0 {
		return out, nil
	}
	er, rErr := jevgraph.ComputeEdgesRoot(accepted)
	if rErr != nil {
		return rememberGraphResult{}, fmt.Errorf("memory: compute distilled edges root: %w", rErr)
	}
	out.edgesRoot = er
	out.extractionRes = &jevgraph.ExtractionResult{
		OntologyID:      out.ontologyID,
		ExtractorStatus: "distilled",
		Edges:           accepted,
		AcceptedCount:   len(accepted),
		EdgesRoot:       er,
		AdvisoryNote:    jevgraph.AdvisoryExtractionNote,
	}
	return out, nil
}

func (s *Service) extractRememberGraph(ctx context.Context, in RememberInput, class string, isEncrypted bool) (rememberGraphResult, error) {
	if strings.TrimSpace(in.Ontology) == "" {
		if len(in.DistilledEdges) > 0 {
			return extractDistilledRememberGraph(in)
		}
		return rememberGraphResult{}, nil
	}
	compiledOnt, _, oErr := s.LoadDomainOntology(ctx, in.Ontology)
	if oErr != nil {
		return rememberGraphResult{}, fmt.Errorf("memory: load domain ontology %q: %w", in.Ontology, oErr)
	}
	out := rememberGraphResult{
		ontologyID:        compiledOnt.ID,
		allowedPredicates: compiledOnt.PredicateSet(),
	}
	existingTriples := s.activeShardTriples(in.Shard, compiledOnt.ID)
	if len(in.PreExtractedEdges) > 0 {
		res, err := validatePreExtractedRememberEdges(compiledOnt, in.Text, existingTriples, in.PreExtractedEdges)
		if err != nil {
			return rememberGraphResult{}, err
		}
		out.extractionRes = res
		out.edgesRoot = res.EdgesRoot
		return out, nil
	}
	if strings.TrimSpace(in.Text) == "" {
		return out, nil
	}
	eval := s.JevEvaluator()
	if s.detExtractorOnly.Load() {
		eval = nil
	}
	if eval != nil && isEncrypted {
		// Encrypted fragments (CLKA or Borg) never leave the node to an external matcher unless explicitly permitted by Cedar.
		if dec, aErr := s.AuthorizeAction(policy.JevMatcherPrincipal, "disclose", policy.Resource{
			Type:  "Fragment",
			ID:    in.Shard + "#extract",
			Level: int64(in.Level),
			Shard: in.Shard,
			Class: class,
		}); aErr != nil || !dec.Allow {
			eval = nil
		}
	}
	res, eErr := jevgraph.Extract(ctx, eval, compiledOnt, in.Text, existingTriples, jevgraph.ExtractOptions{
		Strict:      in.OntologyStrict,
		EntityHints: in.EntityHints,
	})
	if eErr != nil {
		return rememberGraphResult{}, fmt.Errorf("memory: ontology extraction: %w", eErr)
	}
	out.extractionRes = res
	out.edgesRoot = res.EdgesRoot
	return out, nil
}

func populateRememberTriplesJSON(in RememberInput, isEncrypted bool, extractionRes *jevgraph.ExtractionResult, rec *store.FragmentRecord) {
	// Never persist plaintext triples_json in SQLite for CLKA- or Borg-encrypted fragments!
	if isEncrypted {
		return
	}
	if len(in.Triples) > 0 {
		if rawTriples, tErr := json.Marshal(in.Triples); tErr == nil {
			rec.TriplesJSON = rawTriples
		}
		return
	}
	if extractionRes == nil || len(extractionRes.Edges) == 0 || in.QuarantineEdges {
		return
	}
	var acceptedTriples []reasoning.Triple
	for _, e := range extractionRes.Edges {
		if e.Status == jevgraph.EdgeAccepted {
			acceptedTriples = append(acceptedTriples, e.Triple)
		}
	}
	if len(acceptedTriples) > 0 {
		if rawTriples, tErr := json.Marshal(acceptedTriples); tErr == nil {
			rec.TriplesJSON = rawTriples
		}
	}
}

func parseAndValidateRememberNMU(in RememberInput) (*nmu.Spec, error) {
	nmuInput := in.NMU
	if nmuInput == nil && (strings.TrimSpace(in.FreshnessClass) != "" || in.ValidUntilUnix > 0 || strings.TrimSpace(in.SubjectVersion) != "" || strings.TrimSpace(in.UsageRights) != "" || in.GradeMismatch) {
		nmuInput = &nmu.Spec{
			Version:        nmu.SpecVersion,
			FreshnessClass: nmu.NormalizeFreshness(in.FreshnessClass),
			ValidUntilUnix: in.ValidUntilUnix,
			SubjectVersion: strings.TrimSpace(in.SubjectVersion),
			UsageRights:    nmu.NormalizeRights(in.UsageRights),
		}
	}
	if nmuInput == nil {
		return nil, nil
	}
	specCopy := *nmuInput
	if specCopy.FreshnessClass == "" && strings.TrimSpace(in.FreshnessClass) != "" {
		specCopy.FreshnessClass = nmu.NormalizeFreshness(in.FreshnessClass)
	}
	if specCopy.ValidUntilUnix == 0 && in.ValidUntilUnix > 0 {
		specCopy.ValidUntilUnix = in.ValidUntilUnix
	}
	if specCopy.SubjectVersion == "" && strings.TrimSpace(in.SubjectVersion) != "" {
		specCopy.SubjectVersion = strings.TrimSpace(in.SubjectVersion)
	}
	if specCopy.UsageRights == "" && strings.TrimSpace(in.UsageRights) != "" {
		specCopy.UsageRights = nmu.NormalizeRights(in.UsageRights)
	}
	if specCopy.FreshnessClass != "" && !nmu.ValidFreshness(nmu.NormalizeFreshness(string(specCopy.FreshnessClass))) {
		return nil, fmt.Errorf("memory: invalid nmu freshnessClass %q", specCopy.FreshnessClass)
	}
	if specCopy.UsageRights != "" && !nmu.ValidRights(nmu.NormalizeRights(string(specCopy.UsageRights))) {
		return nil, fmt.Errorf("memory: invalid nmu usageRights %q", specCopy.UsageRights)
	}
	if len(specCopy.SubjectVersion) > nmu.MaxSubjectVersionLen {
		return nil, fmt.Errorf("memory: nmu subjectVersion exceeds %d bytes", nmu.MaxSubjectVersionLen)
	}
	specCopy.Version = nmu.SpecVersion
	specCopy.UsageRights = nmu.EffectiveRights(specCopy.UsageRights)
	specCopy.AdvisoryNote = nmu.AdvisoryNMUNote
	return &specCopy, nil
}

func (s *Service) resolveRememberNMU(
	ctx context.Context,
	in RememberInput,
	rec store.FragmentRecord,
	data []byte,
	graph rememberGraphResult,
) (*nmu.Spec, error) {
	computedNMU, err := parseAndValidateRememberNMU(in)
	if err != nil {
		return nil, err
	}
	if IsSystemShard(in.Shard) || (computedNMU == nil && !in.Distilled && graph.extractionRes == nil && len(in.Triples) == 0) {
		return computedNMU, nil
	}
	if computedNMU == nil {
		computedNMU = &nmu.Spec{
			Version:      nmu.SpecVersion,
			UsageRights:  nmu.RightsInferenceOnly,
			AdvisoryNote: nmu.AdvisoryNMUNote,
		}
	}
	if computedNMU.Grade != "" && computedNMU.UnitCount != 0 {
		return computedNMU, nil
	}
	var allTriples []reasoning.Triple
	allTriples = append(allTriples, in.Triples...)
	if graph.extractionRes != nil {
		for _, e := range graph.extractionRes.Edges {
			if e.Status == jevgraph.EdgeAccepted {
				allTriples = append(allTriples, e.Triple)
			}
		}
	}
	allowedPreds := graph.allowedPredicates
	if allowedPreds == nil && rec.OntologyID != "" {
		allowedPreds = s.ResolveOntologyPredicateSet(ctx, rec.OntologyID)
	}
	cls := nmu.ClassifyFragmentGrade(nmu.FragmentGradeInput{
		HasCleanText:           strings.TrimSpace(in.Text) != "" || len(data) > 0,
		Distilled:              in.Distilled || graph.extractionRes != nil,
		OntologyID:             rec.OntologyID,
		Triples:                allTriples,
		AllowedPredicates:      allowedPreds,
		MangleConsistent:       !in.GradeMismatch,
		EdgesRoot:              graph.edgesRoot,
		MPEHasOntologyAndEdges: rec.OntologyID != "" && graph.edgesRoot != "",
	})
	if computedNMU.Grade == "" {
		computedNMU.Grade = cls.Grade
	}
	if computedNMU.UnitCount == 0 {
		computedNMU.UnitCount = cls.UnitCount
	}
	return computedNMU, nil
}

func (s *Service) prepareRememberRepoMeta(
	ctx context.Context,
	in RememberInput,
	normPath string,
	data []byte,
	rec store.FragmentRecord,
) (genPub, genID string, preBuiltBlob *memrepo.BlobObject, err error) {
	if IsSystemShard(in.Shard) {
		return "", "", nil, nil
	}
	if br, bErr := s.db.GetMemBranch(in.Shard, "main"); bErr == nil && br.GenesisPub != "" && br.GenesisShardID != "" {
		genPub, genID = br.GenesisPub, br.GenesisShardID
	} else {
		anchors, _ := s.db.ListAnchors(in.Shard)
		if gp, gid, gErr := s.resolveRepoGenesis(ctx, in.Shard, anchors); gErr == nil {
			genPub, genID = gp, gid
		}
	}
	if normPath == "" || in.PreserveTree {
		return genPub, genID, nil, nil
	}
	if len(in.TreeFileBytes) > 0 {
		b, tbErr := s.buildFullFileTreeBlob(ctx, in, normPath, rec)
		if tbErr != nil {
			return "", "", nil, tbErr
		}
		return genPub, genID, b, nil
	}
	b, bErr := s.buildFragmentBlob(fragmentBlobSpec{
		shard:         in.Shard,
		relPath:       normPath,
		mediaType:     rec.MediaType,
		data:          data,
		rawBlob:       in.Blob,
		chirpURL:      rec.ChirpURL,
		contentSHAHex: rec.ContentSHA256,
		borgGroup:     rec.BorgGroup,
		borgEpoch:     rec.BorgEpoch,
		latticeEpoch:  rec.LatticeEpoch,
		keyedMeta:     rec.KeyedMeta,
		level:         in.Level,
		class:         rec.Class,
	})
	if bErr != nil {
		return "", "", nil, fmt.Errorf("memory: build repo blob: %w", bErr)
	}
	return genPub, genID, b, nil
}

func (s *Service) buildFullFileTreeBlob(ctx context.Context, in RememberInput, normPath string, rec store.FragmentRecord) (*memrepo.BlobObject, error) {
	mt := strings.TrimSpace(in.TreeFileMediaType)
	if mt == "" {
		mt = rec.MediaType
	}
	fileSum := sha256.Sum256(in.TreeFileBytes)
	fileSHAHex := hex.EncodeToString(fileSum[:])

	if rec.BorgGroup != "" {
		var tmpRec store.FragmentRecord
		if err := s.sealBorgFragment(in, fileSum, in.TreeFileBytes, &tmpRec); err != nil {
			return nil, fmt.Errorf("memory: borg seal tree file %s: %w", normPath, err)
		}
		var chirpURL string
		if len(in.TreeFileBytes) > memrepo.InlineBlobMaxBytes && s.objects != nil {
			if u, _, _, cErr := bstack.StoreChirpWithHashes(s.objects, tmpRec.Ciphertext); cErr == nil {
				chirpURL = u
			}
		}
		return memrepo.BuildEncryptedBlobWithMeta(
			normPath, mt, int64(len(in.TreeFileBytes)), fileSHAHex,
			chirpURL, tmpRec.BorgGroup, tmpRec.BorgEpoch, 0, tmpRec.KeyedMeta, in.Level, rec.Class,
		)
	}
	if rec.LatticeEpoch > 0 {
		sctx := s.buildLatticeSealContext(in.Shard, "gitblob:"+normPath, rec.CreatedAt)
		env, ck, err := s.lattice.SealFragmentWithContext(ctx, in.Shard, in.Level, rec.Class, sctx, fileSum, in.TreeFileBytes)
		core.Zero32Array(&ck)
		if err != nil {
			return nil, fmt.Errorf("memory: lattice seal tree file %s: %w", normPath, err)
		}
		metaBytes, err := json.Marshal(env)
		if err != nil {
			return nil, err
		}
		var chirpURL string
		if len(in.TreeFileBytes) > memrepo.InlineBlobMaxBytes && s.objects != nil {
			if ct, dErr := hex.DecodeString(env.Ciphertext); dErr == nil {
				if u, _, _, cErr := bstack.StoreChirpWithHashes(s.objects, ct); cErr == nil {
					chirpURL = u
				}
			}
		}
		privDigest := s.computePrivateContentDigest(ctx, in.Shard, env.Epoch, in.Level, in.TreeFileBytes)
		return memrepo.BuildEncryptedBlobWithMeta(
			normPath, mt, int64(len(in.TreeFileBytes)), privDigest,
			chirpURL, "", 0, env.Epoch, metaBytes, in.Level, rec.Class,
		)
	}
	b, _, err := memrepo.BuildBlobWithMeta(
		s.objects, normPath, mt, in.TreeFileBytes,
		len(in.TreeFileBytes) > memrepo.InlineBlobMaxBytes, in.Level, rec.Class,
	)
	if err != nil {
		return nil, fmt.Errorf("memory: build public tree file %s: %w", normPath, err)
	}
	return b, nil
}

type rememberTxParams struct {
	in              RememberInput
	branch          string
	normPath        string
	mediaType       string
	commitMsg       string
	isEncrypted     bool
	now             int64
	data            []byte
	contentSHA      []byte
	prov            core.Provenance
	hdp             []byte
	hdpHex          string
	mpeRootBytes    []byte
	rec             store.FragmentRecord
	graph           rememberGraphResult
	computedNMU     *nmu.Spec
	preBuiltBlob    *memrepo.BlobObject
	genPub          string
	genID           string
	authorPubHex    string
	policyHashHex   string
	ontologyHashHex string
	claims          []core.AtomicClaim
}

type rememberTxOutcome struct {
	stored         store.FragmentRecord
	dedup          bool
	commitHash     string
	treeHash       string
	transitionHash string
	stateQHex      string
	finalPath      string
}

func (s *Service) buildRememberCommitBlobs(relPath string, p rememberTxParams) (*memrepo.BlobObject, []*memrepo.BlobObject, string, error) {
	rec := p.rec
	msg := p.commitMsg
	if msg == "" {
		switch {
		case rec.BorgGroup != "":
			msg = fmt.Sprintf("borg: encrypted commit (%s)", relPath)
		case rec.LatticeEpoch > 0:
			msg = fmt.Sprintf("lattice: encrypted commit (%s)", relPath)
		default:
			msg = summarizeCommitText(p.in.Text, relPath)
		}
	}
	if p.in.PreserveTree {
		return nil, nil, msg, nil
	}
	blobObj := p.preBuiltBlob
	if blobObj == nil {
		var bErr error
		blobObj, bErr = s.buildFragmentBlob(fragmentBlobSpec{
			shard:         rec.Shard,
			relPath:       relPath,
			mediaType:     p.mediaType,
			data:          p.data,
			rawBlob:       p.in.Blob,
			chirpURL:      rec.ChirpURL,
			contentSHAHex: rec.ContentSHA256,
			borgGroup:     rec.BorgGroup,
			borgEpoch:     rec.BorgEpoch,
			latticeEpoch:  rec.LatticeEpoch,
			keyedMeta:     rec.KeyedMeta,
			level:         rec.Level,
			class:         rec.Class,
		})
		if bErr != nil {
			return nil, nil, "", fmt.Errorf("memory: build repo blob: %w", bErr)
		}
	}
	var extraBlobs []*memrepo.BlobObject
	if p.graph.extractionRes != nil && !p.isEncrypted {
		sidecar := jevgraph.BuildSidecar(relPath, p.data, p.graph.extractionRes)
		sidecarBytes, scErr := core.CanonicalJSON(sidecar)
		if scErr != nil {
			return nil, nil, "", fmt.Errorf("memory: marshal graph sidecar: %w", scErr)
		}
		sb, _, sbErr := memrepo.BuildBlobWithMeta(s.objects, "graph/"+relPath+".edges.json", "application/json", sidecarBytes, false, rec.Level, rec.Class)
		if sbErr != nil {
			return nil, nil, "", fmt.Errorf("memory: build graph sidecar blob: %w", sbErr)
		}
		extraBlobs = append(extraBlobs, sb)
	}
	return blobObj, extraBlobs, msg, nil
}

func persistRememberSystemShardTx(rtx *store.RepoTx, p rememberTxParams) (rememberTxOutcome, error) {
	rec := p.rec
	leaf := core.ComputeLeaf(core.Fragment{
		Data:          p.data,
		Provenance:    p.prov,
		HDP:           p.hdp,
		Ciphertext:    rec.Ciphertext,
		Path:          p.normPath,
		MediaType:     p.mediaType,
		ChirpURL:      rec.ChirpURL,
		ContentSHA256: p.contentSHA,
		MPERoot:       p.mpeRootBytes,
	})
	rec.Leaf = core.ToHex(leaf)
	stored, dedup, aErr := rtx.AppendFragment(rec)
	return rememberTxOutcome{stored: stored, dedup: dedup, finalPath: stored.Path}, aErr
}

func (s *Service) persistRememberTx(ctx context.Context, rtx *store.RepoTx, p rememberTxParams) (rememberTxOutcome, error) {
	if existing, gErr := rtx.GetFragmentByHDP(p.in.Shard, p.hdpHex); gErr == nil {
		return rememberTxOutcome{
			stored:         existing,
			dedup:          true,
			commitHash:     existing.CommitHash,
			transitionHash: existing.TransitionHash,
			finalPath:      existing.Path,
		}, nil
	} else if !errors.Is(gErr, sql.ErrNoRows) {
		return rememberTxOutcome{}, gErr
	}
	if IsSystemShard(p.in.Shard) {
		return persistRememberSystemShardTx(rtx, p)
	}

	nextSeq, sErr := rtx.NextFragmentSeq(p.in.Shard)
	if sErr != nil {
		return rememberTxOutcome{}, sErr
	}
	prevQHex, prevTrBody, qErr := rtx.LatestTransitionState(p.in.Shard)
	if qErr != nil {
		return rememberTxOutcome{}, qErr
	}
	prevQBytes := core.Zero32Bytes()
	if qb := decodeHex32(prevQHex); qb != nil {
		prevQBytes = qb
	}
	remSym := core.AutomatonSymRemember
	if p.in.Supersedes > 0 || len(p.in.Refines) > 0 {
		for _, re := range p.in.Refines {
			if re.Kind == core.RefinementSupersedes || re.Kind == core.RefinementContradicts {
				remSym = core.AutomatonSymRevise
				break
			}
		}
		if p.in.Supersedes > 0 {
			remSym = core.AutomatonSymRevise
		}
	}

	relPath := p.normPath
	if relPath == "" {
		relPath = fmt.Sprintf("facts/%04d.md", nextSeq)
	}
	blobObj, extraBlobs, msg, bErr := s.buildRememberCommitBlobs(relPath, p)
	if bErr != nil {
		return rememberTxOutcome{}, bErr
	}

	rec := p.rec
	if blobObj != nil {
		rec.BlobHash = blobObj.BlobHash
	}
	cObj, expectedHead, cErr := s.prepareFragmentCommitWithExtrasTx(ctx, rtx, fragmentCommitReq{
		shard:          p.in.Shard,
		seq:            nextSeq,
		now:            p.now,
		blob:           blobObj,
		extraBlobs:     extraBlobs,
		branch:         p.branch,
		message:        msg,
		extraParents:   p.in.ExtraParents,
		authorPubHex:   p.authorPubHex,
		policyCommit:   p.policyHashHex,
		ontologyCommit: p.ontologyHashHex,
	})
	if cErr != nil {
		return rememberTxOutcome{}, cErr
	}

	nextTrSeq, trSeqErr := rtx.NextTransitionSeq(p.in.Shard)
	if trSeqErr != nil {
		return rememberTxOutcome{}, trSeqErr
	}
	trRow, trHashBytes, trErr := buildStepTransition(stepTransitionSpec{
		shard:        p.in.Shard,
		nextTrSeq:    nextTrSeq,
		prevQBytes:   prevQBytes,
		fromPhase:    resolvePrevAutomatonPhase(prevTrBody),
		symbol:       remSym,
		inputDigest:  p.hdp,
		commitHash:   cObj.CommitHash,
		treeHash:     cObj.TreeHash,
		policyHash:   p.policyHashHex,
		ontologyHash: p.ontologyHashHex,
		now:          p.now,
	})
	if trErr != nil {
		return rememberTxOutcome{}, trErr
	}
	commitHashBytes, _ := hex.DecodeString(cObj.CommitHash)
	rec.Leaf = core.ToHex(core.ComputeLeaf(core.Fragment{
		Data:           p.data,
		Provenance:     p.prov,
		HDP:            p.hdp,
		Ciphertext:     rec.Ciphertext,
		Path:           p.normPath,
		MediaType:      p.mediaType,
		ChirpURL:       rec.ChirpURL,
		ContentSHA256:  p.contentSHA,
		MPERoot:        p.mpeRootBytes,
		CommitHash:     commitHashBytes,
		TransitionHash: trHashBytes,
	}))
	rec.CommitHash = cObj.CommitHash
	rec.TransitionHash = trRow.Hash
	cObj.FragmentLeaf = rec.Leaf

	if err := rtx.SaveMemCommit(rowFromCommit(cObj)); err != nil {
		return rememberTxOutcome{}, err
	}
	if err := rtx.CompareAndSwapMemBranch(store.MemBranchRow{
		Repo: cObj.Repo, Branch: cObj.Branch, HeadCommit: cObj.CommitHash,
		GenesisPub: p.genPub, GenesisShardID: p.genID, UpdatedAt: cObj.Timestamp,
	}, expectedHead); err != nil {
		return rememberTxOutcome{}, err
	}
	if err := rtx.SaveTransition(trRow); err != nil {
		return rememberTxOutcome{}, err
	}
	stored, dedup, aErr := rtx.AppendFragment(rec)
	if aErr != nil {
		return rememberTxOutcome{}, aErr
	}
	if !dedup {
		if len(p.claims) > 0 {
			if cErr := rtx.SaveFragmentClaims(stored.Shard, stored.Seq, p.claims, p.isEncrypted, p.now); cErr != nil {
				return rememberTxOutcome{}, cErr
			}
		}
		if err := persistRememberGraphAndNMUTx(rtx, stored, p); err != nil {
			return rememberTxOutcome{}, err
		}
	}
	return rememberTxOutcome{
		stored: stored, dedup: dedup, commitHash: cObj.CommitHash,
		treeHash: cObj.TreeHash, transitionHash: trRow.Hash, stateQHex: trRow.NextQ, finalPath: relPath,
	}, nil
}

func persistRememberGraphAndNMUTx(rtx *store.RepoTx, stored store.FragmentRecord, p rememberTxParams) error {
	var savedJevRows []store.KnowledgeEdgeRow
	if p.graph.ontologyID != "" {
		if mErr := rtx.SaveFragmentGraphMeta(stored.Shard, stored.Seq, p.graph.ontologyID, p.graph.edgesRoot); mErr != nil {
			return mErr
		}
		// Never persist plaintext extracted triples into SQLite for CLKA/Borg-encrypted secrets OR quarantined mismatched purchases!
		if p.graph.extractionRes != nil && !p.isEncrypted && !p.in.QuarantineEdges && len(p.graph.extractionRes.Edges) > 0 {
			rows := make([]store.KnowledgeEdgeRow, 0, len(p.graph.extractionRes.Edges))
			for _, e := range p.graph.extractionRes.Edges {
				rows = append(rows, edgeToStoreRow(stored.Shard, stored.Seq, p.now, e))
			}
			if kErr := rtx.SaveKnowledgeEdges(rows); kErr != nil {
				return kErr
			}
			savedJevRows = rows
		}
	}
	// Persist lightweight local recall graph edges strictly for non-encrypted, non-quarantined fragments.
	if !p.isEncrypted && !p.in.QuarantineEdges && !IsSystemShard(stored.Shard) && len(p.data) > 0 {
		localEdges := ExtractLocalMemoryEdges(stored.Shard, stored.Seq, stored.Path, stored.Class, string(p.data), p.prov.Refines, savedJevRows, p.now)
		if len(localEdges) > 0 {
			if meErr := rtx.SaveMemoryEdges(localEdges); meErr != nil {
				return meErr
			}
		}
	}
	if p.computedNMU != nil {
		if nErr := rtx.SaveFragmentNMUMeta(store.FragmentNMUMeta{
			Shard:          stored.Shard,
			Seq:            stored.Seq,
			Grade:          string(p.computedNMU.Grade),
			UnitCount:      p.computedNMU.UnitCount,
			FreshnessClass: string(p.computedNMU.FreshnessClass),
			ValidUntilUnix: p.computedNMU.ValidUntilUnix,
			SubjectVersion: p.computedNMU.SubjectVersion,
			UsageRights:    string(nmu.EffectiveRights(p.computedNMU.UsageRights)),
			GradeMismatch:  p.in.GradeMismatch,
			UpdatedAt:      p.now,
		}); nErr != nil {
			return nErr
		}
	}
	return nil
}

func (s *Service) notifyRememberCommitAndSupersessions(
	ctx context.Context,
	in RememberInput,
	stored store.FragmentRecord,
	resolvedRefines []core.RefinementEdge,
	edgesRoot string,
	now int64,
) []string {
	s.mu.RLock()
	supHook := s.onSupersede
	bus := s.bus
	s.mu.RUnlock()

	if bus != nil && !IsSystemShard(in.Shard) {
		bus.Publish("shard:"+in.Shard, "fragment_committed", map[string]any{
			"shard":     stored.Shard,
			"seq":       stored.Seq,
			"leaf":      stored.Leaf,
			"hdp":       stored.HDP,
			"distilled": stored.Distilled,
		})
	}
	fireSup := func(targetShard string, targetSeq int64, reason string) {
		if IsSystemShard(targetShard) || (supHook == nil && bus == nil) {
			return
		}
		ev := SupersessionEvent{
			Shard:         targetShard,
			NewSeq:        stored.Seq,
			NewLeaf:       stored.Leaf,
			NewHDP:        stored.HDP,
			SupersededSeq: targetSeq,
			OntologyID:    stored.OntologyID,
			EdgesRoot:     edgesRoot,
			Reason:        reason,
			Timestamp:     now,
		}
		if bus != nil {
			bus.Publish("shard:"+targetShard, "fragment_superseded", ev)
		}
		if supHook != nil {
			s.hookWG.Add(1)
			go func(e SupersessionEvent) {
				defer s.hookWG.Done()
				supHook(e)
			}(ev)
		}
	}
	var impacted []string
	seenSup := make(map[string]bool)
	if in.Supersedes > 0 {
		seenSup[fmt.Sprintf("%s#%d", in.Shard, in.Supersedes)] = true
		if imp, err := s.OnRevision(ctx, in.Shard, in.Supersedes); err == nil {
			impacted = append(impacted, imp...)
		}
		fireSup(in.Shard, in.Supersedes, "superseded")
	}
	for _, e := range resolvedRefines {
		if (e.Kind != core.RefinementSupersedes && e.Kind != core.RefinementContradicts) || e.TargetSeq <= 0 {
			continue
		}
		k := fmt.Sprintf("%s#%d", e.TargetShard, e.TargetSeq)
		if seenSup[k] {
			continue
		}
		seenSup[k] = true
		if imp, err := s.OnRevision(ctx, e.TargetShard, e.TargetSeq); err == nil {
			impacted = append(impacted, imp...)
		}
		if e.Kind == core.RefinementSupersedes {
			fireSup(e.TargetShard, e.TargetSeq, e.Reason)
		}
	}
	return impacted
}

func (s *Service) validateAndAuthorizeRemember(in *RememberInput) (branch, normPath string, err error) {
	if strings.TrimSpace(in.Shard) == "" {
		in.Shard = "default"
	}
	if err := ValidateShardName(in.Shard, false); err != nil {
		return "", "", err
	}
	branch, err = memrepo.NormalizeBranch(in.Branch)
	if err != nil {
		return "", "", err
	}
	if err := appendRememberTriples(in); err != nil {
		return "", "", err
	}
	if in.Text == "" && len(in.Blob) == 0 && strings.TrimSpace(in.ChirpURL) == "" {
		return "", "", errors.New("memory: text, triples, blob, or chirpUrl is required")
	}
	if strings.TrimSpace(in.Path) != "" {
		normPath, err = memrepo.NormalizePath(in.Path)
		if err != nil {
			return "", "", err
		}
	}
	writePrincipal := ownerPrincipal()
	if in.Principal != nil && in.Principal.ID != "" {
		writePrincipal = *in.Principal
	}
	if dec, aErr := s.AuthorizeAction(writePrincipal, "write", policy.Resource{
		Type:  "Fragment",
		ID:    in.Shard + "#new",
		Level: int64(in.Level),
		Shard: in.Shard,
		Class: in.Class,
	}); aErr != nil || !dec.Allow {
		if aErr != nil {
			return "", "", fmt.Errorf("memory: cedar write policy error: %w", aErr)
		}
		return "", "", fmt.Errorf("memory: cedar policy denied write to shard %q (level %d > principal level %d)", in.Shard, in.Level, writePrincipal.Level)
	}
	return branch, normPath, nil
}

func appendEncryptedGraphAtoms(in *RememberInput, isEncrypted bool, graph rememberGraphResult) {
	if !isEncrypted || in.QuarantineEdges || graph.extractionRes == nil || len(in.Blob) > 0 {
		return
	}
	var extra []string
	for _, e := range graph.extractionRes.Edges {
		if e.Status != jevgraph.EdgeAccepted {
			continue
		}
		extra = append(extra, knowledgeEdgeToMangleAtoms(edgeToStoreRow(in.Shard, 0, 0, e))...)
	}
	if len(extra) == 0 {
		return
	}
	joined := strings.Join(extra, "\n")
	if strings.TrimSpace(in.Text) == "" {
		in.Text = joined
	} else {
		in.Text = strings.TrimRight(in.Text, "\n") + "\n" + joined
	}
}

func (s *Service) collectRefinementAncestorAtoms(ctx context.Context, refines []core.RefinementEdge) []string {
	if len(refines) == 0 {
		return nil
	}
	var out []string
	visited := make(map[string]bool)
	queue := append([]core.RefinementEdge(nil), refines...)
	openOpts := openPlaintextOpts{principal: ownerPrincipal(), callerPub: s.port.IdentityPubHex()}
	for steps := 0; len(queue) > 0 && steps < 32; steps++ {
		e := queue[0]
		queue = queue[1:]
		if (e.Kind != core.RefinementRefines && e.Kind != core.RefinementDerivedFrom) || e.TargetSeq <= 0 {
			continue
		}
		key := fmt.Sprintf("%s#%d", e.TargetShard, e.TargetSeq)
		if visited[key] {
			continue
		}
		visited[key] = true
		anc, err := s.db.GetFragment(e.TargetShard, e.TargetSeq)
		if err != nil || anc.Forgotten {
			continue
		}
		if pt, ok := s.openFragmentPlaintext(ctx, anc, openOpts); ok {
			for line := range strings.SplitSeq(string(pt), "\n") {
				if atom, okA := reasoning.ParseGroundFact(line); okA {
					out = append(out, atom.String())
				}
			}
		}
		queue = append(queue, s.loadFragmentRefines(e.TargetShard, e.TargetSeq)...)
	}
	return out
}

func (s *Service) collectRememberConsistencyFacts(
	ctx context.Context,
	in RememberInput,
	graph rememberGraphResult,
	resolvedRefines []core.RefinementEdge,
) []string {
	var factStrs []string
	for _, tr := range in.Triples {
		if fin, err := reasoning.FinalizeTriple(tr); err == nil {
			if atoms, aErr := fin.ToMangleAtoms(); aErr == nil {
				factStrs = append(factStrs, atoms...)
			}
		}
	}
	if graph.extractionRes != nil && !in.QuarantineEdges {
		for _, e := range graph.extractionRes.Edges {
			if e.Status == jevgraph.EdgeAccepted {
				if atoms, aErr := e.Triple.ToMangleAtoms(); aErr == nil {
					factStrs = append(factStrs, atoms...)
				}
			}
		}
	}
	if len(resolvedRefines) > 0 {
		for line := range strings.SplitSeq(in.Text, "\n") {
			if atom, okA := reasoning.ParseGroundFact(line); okA {
				factStrs = append(factStrs, atom.String())
			}
		}
		factStrs = append(factStrs, s.collectRefinementAncestorAtoms(ctx, resolvedRefines)...)
	}
	return factStrs
}

func (s *Service) checkRememberOntologyConsistency(
	ctx context.Context,
	in RememberInput,
	graph rememberGraphResult,
	resolvedRefines []core.RefinementEdge,
) error {
	hasDirectFacts := len(in.Triples) > 0 || (graph.extractionRes != nil && graph.extractionRes.AcceptedCount > 0) || len(resolvedRefines) > 0
	if !hasDirectFacts {
		return nil
	}
	s.mu.RLock()
	rules := make([]reasoning.CommittedRule, len(s.committedRules))
	copy(rules, s.committedRules)
	s.mu.RUnlock()
	if graph.ontologyID != "" {
		rules = append(rules, s.domainOntologyCommittedRules(ctx, map[string]bool{strings.ToLower(graph.ontologyID): true})...)
	}
	if len(rules) == 0 {
		return nil
	}
	var ruleStrs []string
	for _, r := range rules {
		if strings.TrimSpace(r.RuleText) != "" {
			ruleStrs = append(ruleStrs, r.RuleText)
		}
	}
	factStrs := s.collectRememberConsistencyFacts(ctx, in, graph, resolvedRefines)
	if len(factStrs) == 0 {
		return nil
	}
	rep, err := reasoning.CheckOntologyConsistency(factStrs, ruleStrs)
	if err != nil {
		return fmt.Errorf("memory: pre-commit ontology consistency check: %w", err)
	}
	if rep != nil && !rep.Consistent {
		return fmt.Errorf("memory: pre-commit ontology conflict rejected write: %s", strings.Join(rep.Conflicts, "; "))
	}
	return nil
}

func (s *Service) enforcePremiseLevelFloor(in *RememberInput, resolvedRefines []core.RefinementEdge) error {
	minFloor := in.Level
	if in.Supersedes > 0 {
		if tgt, err := s.db.GetFragment(in.Shard, in.Supersedes); err == nil {
			if tgt.Level > minFloor {
				minFloor = tgt.Level
			}
			if tgt.Tainted {
				in.Tainted = true
			}
		}
	}
	for _, e := range resolvedRefines {
		sh := e.TargetShard
		if sh == "" {
			sh = in.Shard
		}
		if e.TargetSeq > 0 {
			if tgt, err := s.db.GetFragment(sh, e.TargetSeq); err == nil {
				if tgt.Level > minFloor {
					minFloor = tgt.Level
				}
				if tgt.Tainted && e.Kind != core.RefinementContradicts {
					in.Tainted = true
				}
			}
		}
	}
	for _, pr := range in.PremiseRefs {
		sh := strings.TrimSpace(pr.Shard)
		if sh == "" {
			sh = in.Shard
		}
		if pr.Seq > 0 {
			if tgt, err := s.db.GetFragment(sh, pr.Seq); err == nil {
				if tgt.Level > minFloor {
					minFloor = tgt.Level
				}
				if tgt.Tainted {
					in.Tainted = true
				}
			}
		}
	}
	if minFloor <= in.Level {
		return nil
	}
	in.Level = minFloor
	writePrincipal := ownerPrincipal()
	if in.Principal != nil && in.Principal.ID != "" {
		writePrincipal = *in.Principal
	}
	if dec, aErr := s.AuthorizeAction(writePrincipal, "write", policy.Resource{
		Type:  "Fragment",
		ID:    in.Shard + "#new",
		Level: int64(in.Level),
		Shard: in.Shard,
		Class: in.Class,
	}); aErr != nil || !dec.Allow {
		if aErr != nil {
			return fmt.Errorf("memory: cedar write policy error at premise floor %d: %w", in.Level, aErr)
		}
		return fmt.Errorf("memory: premise level floor %d exceeds principal write clearance %d", in.Level, writePrincipal.Level)
	}
	return nil
}

func (s *Service) buildRememberTxParams(ctx context.Context, in RememberInput, branch, normPath string, resolvedRefines []core.RefinementEdge) (rememberTxParams, error) {
	src := in.Source
	if src == "" {
		src = "agent"
	}
	class := in.Class
	if class == "" {
		class = "general"
	}
	useCLKA := !in.Public && in.BorgGroup == "" && !IsSystemShard(in.Shard)
	isEncrypted := in.BorgGroup != "" || useCLKA

	graph, err := s.extractRememberGraph(ctx, in, class, isEncrypted)
	if err != nil {
		return rememberTxParams{}, err
	}
	if err := s.checkRememberOntologyConsistency(ctx, in, graph, resolvedRefines); err != nil {
		return rememberTxParams{}, err
	}
	appendEncryptedGraphAtoms(&in, isEncrypted, graph)

	modelID := s.modelID.Provider + "/" + s.modelID.Release
	if override := strings.TrimSpace(in.ModelIDOverride); override != "" {
		if len(override) > 128 {
			override = override[:128]
		}
		modelID = override
	}
	signerPubHex, signerEpoch := s.activeSignerIdentity(ctx)
	if signerPubHex == "" {
		return rememberTxParams{}, errors.New("memory: signing public key unavailable for provenance")
	}
	now := time.Now().Unix()
	prov := core.Provenance{
		Source:      src,
		Time:        now,
		ModelID:     modelID,
		Modality:    in.Modality,
		Refines:     resolvedRefines,
		CodePins:    in.CodePins,
		SignerPub:   signerPubHex,
		SignerEpoch: signerEpoch,
	}

	mediaType := strings.TrimSpace(in.MediaType)
	data, contentSHA, chirpURL, err := s.prepareRememberPayload(in, normPath, isEncrypted)
	if err != nil {
		return rememberTxParams{}, err
	}

	sigBytes, err := s.port.SignDigest(ctx, core.ProvenanceDigest(data, prov))
	if err != nil {
		return rememberTxParams{}, fmt.Errorf("memory: sign provenance: %w", err)
	}
	prov.Signature = sigBytes
	hdp := core.ComputeHDPV2(data, prov)
	hdpHex := core.ToHex(hdp)

	rec := store.FragmentRecord{
		Shard:         in.Shard,
		HDP:           hdpHex,
		Data:          data,
		Provenance:    core.SerializeProvenance(prov),
		Level:         in.Level,
		Class:         class,
		Public:        !isEncrypted,
		Supersedes:    in.Supersedes,
		Tainted:       in.Tainted,
		CreatedAt:     now,
		Path:          normPath,
		MediaType:     mediaType,
		ChirpURL:      chirpURL,
		ContentSHA256: hex.EncodeToString(contentSHA),
	}
	if err := s.sealRememberFragment(ctx, in, hdp, data, useCLKA, &rec); err != nil {
		return rememberTxParams{}, err
	}
	dataHashHex := hex.EncodeToString(core.SHA256(data))
	if len(contentSHA) == 32 {
		dataHashHex = hex.EncodeToString(contentSHA)
	}
	var atomicClaims []core.AtomicClaim
	if !IsSystemShard(in.Shard) && len(in.Blob) == 0 && len(data) > 0 {
		if len(in.Claims) > 0 {
			explicit := make([]core.ExplicitClaimInput, len(in.Claims))
			for i, cs := range in.Claims {
				explicit[i] = core.ExplicitClaimInput{Text: cs.Text, Literal: cs.Literal}
			}
			atomicClaims = core.BuildExplicitAtomicClaims(string(data), explicit)
		} else {
			atomicClaims = core.SegmentAtomicClaims(string(data))
		}
	}

	mpe, mErr := buildCommittedFragmentMPE(fragmentMPESpec{
		shard:       in.Shard,
		hdpHex:      hdpHex,
		hdpBytes:    hdp,
		prov:        prov,
		level:       in.Level,
		class:       class,
		relPath:     normPath,
		mediaType:   mediaType,
		chirpURL:    rec.ChirpURL,
		dataHashHex: dataHashHex,
		ontologyID:  graph.ontologyID,
		edgesRoot:   graph.edgesRoot,
		claims:      atomicClaims,
		encrypted:   isEncrypted,
		data:        data,
	})
	if mErr != nil || mpe == nil {
		return rememberTxParams{}, fmt.Errorf("memory: build L1 MPE commitment: %w", mErr)
	}
	rec.MPERoot = mpe.RootHex
	rec.Distilled = in.Distilled
	if graph.ontologyID != "" {
		rec.OntologyID = graph.ontologyID
	} else if in.Extra != nil && strings.TrimSpace(in.Extra["ontologyId"]) != "" {
		rec.OntologyID = strings.ToLower(strings.TrimSpace(in.Extra["ontologyId"]))
	}
	populateRememberTriplesJSON(in, isEncrypted, graph.extractionRes, &rec)

	computedNMU, err := s.resolveRememberNMU(ctx, in, rec, data, graph)
	if err != nil {
		return rememberTxParams{}, err
	}
	genPub, genID, preBuiltBlob, err := s.prepareRememberRepoMeta(ctx, in, normPath, data, rec)
	if err != nil {
		return rememberTxParams{}, err
	}

	policyHashHex := ""
	if pc := s.PolicyCommit(); pc != nil {
		policyHashHex = pc.Hash
	}
	return rememberTxParams{
		in: in, branch: branch, normPath: normPath, mediaType: mediaType,
		commitMsg: strings.TrimSpace(in.CommitMessage), isEncrypted: isEncrypted, now: now,
		data: data, contentSHA: contentSHA, prov: prov, hdp: hdp, hdpHex: hdpHex,
		mpeRootBytes: mpe.Root, rec: rec, graph: graph, computedNMU: computedNMU,
		preBuiltBlob: preBuiltBlob, genPub: genPub, genID: genID,
		authorPubHex: s.commitAuthorPubHex(ctx), policyHashHex: policyHashHex, ontologyHashHex: s.OntologyHead(),
		claims: atomicClaims,
	}, nil
}

// Remember commits a provenance-signed fragment (text, semantic triples, or volumetric blob) into a
// Memory Repo with private-by-default CLKA encryption, cryptographic Knowledge DAG refinement edges,
// an atomic Git/Metanet CommitObject + Merkle Automaton TransitionRecord + unified core.ComputeLeaf,
// and optional immediate BSV NektarAnchor.Append().
func (s *Service) Remember(ctx context.Context, in RememberInput) (*RememberResult, error) {
	s.TouchActivity()
	if err := s.expandRememberAORGInputs(ctx, &in); err != nil {
		return nil, err
	}
	branch, normPath, err := s.validateAndAuthorizeRemember(&in)
	if err != nil {
		return nil, err
	}
	deltaHash := s.maybeAttachPathDelta(ctx, &in, normPath)
	resolvedRefines, err := s.resolveRememberRefinements(in)
	if err != nil {
		return nil, err
	}
	if err := s.enforcePremiseLevelFloor(&in, resolvedRefines); err != nil {
		return nil, err
	}
	txParams, err := s.buildRememberTxParams(ctx, in, branch, normPath, resolvedRefines)
	if err != nil {
		return nil, err
	}

	var out rememberTxOutcome
	unlockShard := s.lockShard(in.Shard)
	txErr := s.db.RunRepoTx(func(rtx *store.RepoTx) error {
		var pErr error
		out, pErr = s.persistRememberTx(ctx, rtx, txParams)
		return pErr
	})
	unlockShard()
	if txErr != nil {
		return nil, txErr
	}

	var impacted []string
	if !out.dedup {
		s.indexFragmentEmbeddingBestEffort(ctx, out.stored, string(txParams.data))
		impacted = s.notifyRememberCommitAndSupersessions(ctx, in, out.stored, resolvedRefines, txParams.graph.edgesRoot, txParams.now)
	}

	var anchorTxID string
	if in.AutoAnchor {
		a, aErr := s.AnchorShard(ctx, in.Shard)
		if aErr != nil {
			return nil, aErr
		}
		if a != nil {
			anchorTxID = a.TxID
		}
	} else if !out.dedup {
		s.notifyRemember(in.Shard)
	}

	return &RememberResult{
		Shard:            out.stored.Shard,
		Branch:           branch,
		Path:             out.finalPath,
		Seq:              out.stored.Seq,
		AORGKind:         core.ClassifyAORGKind(resolvedRefines),
		Claims:           txParams.claims,
		HDP:              out.stored.HDP,
		Leaf:             out.stored.Leaf,
		MPERoot:          out.stored.MPERoot,
		CommitHash:       out.commitHash,
		TreeHash:         out.treeHash,
		TransitionHash:   out.transitionHash,
		DeltaPatchHash:   deltaHash,
		StateQ:           out.stateQHex,
		ChirpURL:         out.stored.ChirpURL,
		Encrypted:        out.stored.BorgGroup != "" || out.stored.LatticeEpoch > 0,
		Public:           out.stored.Public,
		Distilled:        out.stored.Distilled,
		LatticeEpoch:     out.stored.LatticeEpoch,
		BorgGroup:        out.stored.BorgGroup,
		BorgEpoch:        out.stored.BorgEpoch,
		Refines:          resolvedRefines,
		Dedup:            out.dedup,
		AnchorTxID:       anchorTxID,
		ImpactedReceipts: impacted,
		OntologyID:       txParams.rec.OntologyID,
		EdgesRoot:        txParams.graph.edgesRoot,
		Extraction:       txParams.graph.extractionRes,
		NMU:              txParams.computedNMU,
	}, nil
}
