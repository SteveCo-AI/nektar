package memory

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"strings"
	"time"

	"github.com/kryptokrates/nektar/internal/contracts"
	"github.com/kryptokrates/nektar/internal/core"
	"github.com/kryptokrates/nektar/internal/jevgraph"
	"github.com/kryptokrates/nektar/internal/lattice"
	"github.com/kryptokrates/nektar/internal/policy"
	"github.com/kryptokrates/nektar/internal/reasoning"
	"github.com/kryptokrates/nektar/internal/store"
)

// GroundedAnswerInput requests a grounded, receipt-backed answer from claims citing memory fragments.
type GroundedAnswerInput struct {
	Claims            []reasoning.Claim         `json:"claims"`
	Mode              string                    `json:"mode,omitempty"` // remove (default) | flag
	Principal         policy.Principal          `json:"principal,omitempty"`
	Clearance         *lattice.Clearance        `json:"clearance,omitempty"`
	CallerPub         string                    `json:"callerPub,omitempty"`
	DisallowBorg         bool                      `json:"-"`
	DisallowPrivate      bool                      `json:"-"`
	RequireSettledSPV     bool                      `json:"requireSettledSpv,omitempty"`
	AllowUnanchoredDraft  bool                      `json:"allowUnanchoredDraft,omitempty"` // explicit opt-in to cite BatchN<0 staging drafts
	StrictFormalGrounding bool                      `json:"strictFormalGrounding,omitempty"`
	QuorumSign            func(signDigest []byte) (*core.QuorumAttestation, error) `json:"-"`
	Delegations           []reasoning.Delegation    `json:"delegations,omitempty"`
	Payment           *reasoning.PaymentSummary          `json:"payment,omitempty"`
	BoxExecutions     []reasoning.BoxExecutionAttestation `json:"boxExecutions,omitempty"`
	AutoAnchor        bool                               `json:"autoAnchor,omitempty"`
	PrivateMode       bool                      `json:"privateMode,omitempty"` // redact cited fragments & attach BN254 PLONK ZKAttestation
	ZKClearance       *ZKClearanceInput         `json:"zkClearance,omitempty"`
	PersistDerived    bool                      `json:"persistDerived,omitempty"` // when true (or DerivedMemory != ""), commit verified answer as a 'derived' AORG vertex
	DerivedMemory     string                    `json:"derivedMemory,omitempty"`  // target Memory for derived AORG vertex (defaults to single cited Memory or "default")
	DerivedBranch     string                    `json:"derivedBranch,omitempty"`  // optional target branch (default "main")
	DerivedPath       string                    `json:"derivedPath,omitempty"`    // optional path (default "derived/<receiptHash12>.md")
	DerivedPublic     bool                      `json:"derivedPublic,omitempty"`  // default false (CLKA-encrypted at rest)
}

// GroundedAnswerResult carries the grounded answer text and auditable receipt footer.
type GroundedAnswerResult struct {
	Answer           string                     `json:"answer"`
	LinkedAnswer     string                     `json:"linkedAnswer,omitempty"`
	RefLinkedAnswer  string                     `json:"refLinkedAnswer,omitempty"`
	TraceText        string                     `json:"traceText,omitempty"`
	Sources          []CitedSource              `json:"sources,omitempty"`
	VerifiedSpans    []VerifiedSpan             `json:"verifiedSpans,omitempty"`
	Ungrounded       bool                       `json:"ungrounded"`
	ReceiptStatus    string                     `json:"receiptStatus,omitempty"`
	UngroundedReason string                     `json:"ungroundedReason,omitempty"`
	ReceiptHash      string                     `json:"receiptHash,omitempty"`
	ReceiptToken     string                     `json:"receiptToken,omitempty"`
	VerifyURL        string                     `json:"verifyUrl,omitempty"`
	Footer           string                     `json:"footer,omitempty"`
	Report           *reasoning.GroundingReport `json:"report"`
	Receipt          *reasoning.Receipt         `json:"receipt,omitempty"`
	AnchorTxID       string                     `json:"anchorTxid,omitempty"`
	TruthNote        string                     `json:"truthNote,omitempty"`
	DerivedVertex    *RememberResult            `json:"derivedVertex,omitempty"`
}

// verifyStoredFragmentLeaf checks that r's stored Leaf cryptographically matches unified core.ComputeLeaf.
func verifyStoredFragmentLeaf(r store.FragmentRecord) bool {
	hdpBytes, err := hex.DecodeString(strings.TrimSpace(r.HDP))
	if err != nil || len(hdpBytes) != 32 {
		return false
	}
	mpeBytes, err := hex.DecodeString(strings.TrimSpace(r.MPERoot))
	if err != nil || len(mpeBytes) != 32 {
		return false
	}
	var contentBytes, commitBytes, transBytes []byte
	if strings.TrimSpace(r.ContentSHA256) != "" {
		var cErr error
		contentBytes, cErr = hex.DecodeString(strings.TrimSpace(r.ContentSHA256))
		if cErr != nil || len(contentBytes) != 32 {
			return false
		}
	}
	if strings.TrimSpace(r.CommitHash) != "" {
		if cb, cErr := hex.DecodeString(strings.TrimSpace(r.CommitHash)); cErr == nil && len(cb) == 32 {
			commitBytes = cb
		}
	}
	if strings.TrimSpace(r.TransitionHash) != "" {
		if tb, tErr := hex.DecodeString(strings.TrimSpace(r.TransitionHash)); tErr == nil && len(tb) == 32 {
			transBytes = tb
		}
	}
	want := core.ToHex(core.ComputeLeaf(core.Fragment{
		HDP:            hdpBytes,
		Ciphertext:     r.Ciphertext,
		MPERoot:        mpeBytes,
		ContentSHA256:  contentBytes,
		CommitHash:     commitBytes,
		TransitionHash: transBytes,
	}))
	return strings.EqualFold(want, r.Leaf)
}

func collectDerivationRuleRefs(step *reasoning.DerivationStep, seen map[reasoning.FragmentRef]bool, out *[]reasoning.FragmentRef) {
	if step == nil {
		return
	}
	if step.RuleRef != nil && step.RuleRef.Shard != "" && step.RuleRef.Seq > 0 {
		if !seen[*step.RuleRef] {
			seen[*step.RuleRef] = true
			*out = append(*out, *step.RuleRef)
		}
	}
	for _, p := range step.Premises {
		if p.Step != nil {
			collectDerivationRuleRefs(p.Step, seen, out)
		}
	}
}

func (s *Service) mergeCitedDomainRules(ctx context.Context, claims []reasoning.Claim, committedRules []reasoning.CommittedRule) []reasoning.CommittedRule {
	citedOntIDs := make(map[string]bool)
	for _, c := range claims {
		for _, ref := range c.Cites {
			if oid, err := s.db.FragmentOntologyID(ref.Shard, ref.Seq); err == nil && oid != "" {
				citedOntIDs[strings.ToLower(oid)] = true
			}
		}
	}
	if len(citedOntIDs) == 0 {
		return committedRules
	}
	seenRH := make(map[string]bool, len(committedRules))
	for _, cr := range committedRules {
		seenRH[cr.RuleHash] = true
	}
	for _, dr := range s.domainOntologyCommittedRules(ctx, citedOntIDs) {
		if !seenRH[dr.RuleHash] {
			seenRH[dr.RuleHash] = true
			committedRules = append(committedRules, dr)
		}
	}
	return committedRules
}

func (s *Service) appendAcceptedEdgeAtoms(shard string, seq int64, textOut string) string {
	edges, eErr := s.db.ListKnowledgeEdges(store.KnowledgeEdgeFilter{
		Shard:  shard,
		Seq:    seq,
		Status: "accepted",
	})
	if eErr != nil || len(edges) == 0 {
		return textOut
	}
	var extraLines []string
	for _, edge := range edges {
		if edge.EvidenceQuote != "" && !strings.Contains(textOut, edge.EvidenceQuote) {
			continue
		}
		extraLines = append(extraLines, knowledgeEdgeToMangleAtoms(edge)...)
	}
	if len(extraLines) == 0 {
		return textOut
	}
	return strings.TrimRight(textOut, "\n") + "\n" + strings.Join(extraLines, "\n")
}

func collectGroundedClaimOutputs(report *reasoning.GroundingReport) ([]string, []reasoning.FragmentRef, []reasoning.FragmentRef) {
	type refCoord struct {
		shard string
		seq   int64
		claim reasoning.ClaimSelector
	}
	var parts []string
	seenCoords := make(map[refCoord]bool)
	var refs []reasoning.FragmentRef
	seenRuleRefs := make(map[reasoning.FragmentRef]bool)
	var ruleRefs []reasoning.FragmentRef
	for _, gc := range report.Claims {
		if !gc.Grounded {
			continue
		}
		parts = append(parts, gc.Text)
		for _, r := range gc.Cites {
			rc := refCoord{shard: r.Shard, seq: r.Seq, claim: r.Claim}
			if !seenCoords[rc] {
				seenCoords[rc] = true
				refs = append(refs, r)
			}
		}
		for _, q := range gc.Quotes {
			r := reasoning.FragmentRef{Shard: q.Shard, Seq: q.Seq, Claim: q.Claim}
			rc := refCoord{shard: r.Shard, seq: r.Seq, claim: r.Claim}
			if !seenCoords[rc] {
				seenCoords[rc] = true
				refs = append(refs, r)
			}
		}
		if gc.Derivation != nil {
			collectDerivationRuleRefs(gc.Derivation, seenRuleRefs, &ruleRefs)
		}
	}
	return parts, refs, ruleRefs
}

func (s *Service) signAndCommitReceipt(
	ctx context.Context,
	rcp *reasoning.Receipt,
	refs []reasoning.FragmentRef,
	autoAnchor bool,
	quorumSign func(signDigest []byte) (*core.QuorumAttestation, error),
) (rcpHash, tok, anchorTxID string, err error) {
	if err := reasoning.VerifyDelegations(*rcp); err != nil {
		return "", "", "", err
	}
	// F-32: strictly sign every receipt under core.TagReceiptSig using the node's BRC-43 signing key (fail closed).
	signPub, pErr := s.port.SigningPubKey(ctx)
	if pErr != nil || signPub == nil {
		if pErr == nil {
			pErr = errors.New("nil signing public key")
		}
		return "", "", "", fmt.Errorf("memory: load receipt signing key: %w", pErr)
	}
	if s.port != nil {
		if n := core.NormalizeNetwork(s.port.Network()); n == "main" || n == "testnet" {
			rcp.Network = n
		}
	}
	rcp.IssuerPub = hex.EncodeToString(signPub.Compressed())
	signDigest, dErr := reasoning.ReceiptSignDigest(*rcp)
	if dErr != nil {
		return "", "", "", fmt.Errorf("memory: compute receipt sign digest: %w", dErr)
	}
	issuerSig, sErr := s.port.SignDigest(ctx, signDigest)
	if sErr != nil || len(issuerSig) == 0 {
		if sErr == nil {
			sErr = errors.New("empty signature")
		}
		return "", "", "", fmt.Errorf("memory: sign receipt: %w", sErr)
	}
	rcp.IssuerSig = hex.EncodeToString(issuerSig)
	if quorumSign != nil {
		qa, qErr := quorumSign(signDigest)
		if qErr != nil {
			return "", "", "", fmt.Errorf("memory: sign receipt quorum: %w", qErr)
		}
		if qa != nil {
			if vErr := core.VerifyQuorumAttestation(*qa, signDigest); vErr != nil {
				return "", "", "", fmt.Errorf("memory: verify receipt quorum: %w", vErr)
			}
			rcp.Quorum = qa
		}
	}
	rcpHash, err = reasoning.ReceiptHash(*rcp)
	if err != nil {
		return "", "", "", err
	}
	tok, err = reasoning.ReceiptToken(rcpHash)
	if err != nil {
		return "", "", "", err
	}
	bodyJSON, err := core.CanonicalJSON(*rcp)
	if err != nil {
		return "", "", "", err
	}

	// Atomically commit receipt fragment (__receipts__), receipts index, and citation edges in ONE SQLite tx!
	now := rcp.Timestamp
	prov := core.Provenance{
		Source:      "receipt",
		Time:        now,
		ModelID:     s.modelID.Provider + "/" + s.modelID.Release,
		SignerPub:   rcp.IssuerPub,
		SignerEpoch: s.SignerEpochForPub(rcp.IssuerPub),
	}
	sigBytes, err := s.port.SignDigest(ctx, core.ProvenanceDigest(bodyJSON, prov))
	if err != nil {
		return "", "", "", fmt.Errorf("memory: sign receipt provenance: %w", err)
	}
	prov.Signature = sigBytes
	provBytes := core.SerializeProvenance(prov)
	hdp := core.ComputeHDPV2(bodyJSON, prov)
	hdpHex := core.ToHex(hdp)
	maxCitedLevel := 0
	hasPrivateCite := false
	for _, r := range refs {
		if cf, fErr := s.db.GetFragment(r.Shard, r.Seq); fErr == nil {
			if cf.Level > maxCitedLevel {
				maxCitedLevel = cf.Level
			}
			if !cf.Public || cf.Level > 0 || cf.LatticeEpoch > 0 || cf.BorgGroup != "" {
				hasPrivateCite = true
			}
		}
	}
	mpe, mErr := buildCommittedFragmentMPE(fragmentMPESpec{
		shard:       ReceiptsShard,
		hdpHex:      hdpHex,
		prov:        prov,
		level:       maxCitedLevel,
		class:       "receipt",
		dataHashHex: core.ToHex(core.SHA256(bodyJSON)),
		encrypted:   hasPrivateCite,
		data:        bodyJSON,
	})
	if mErr != nil || mpe == nil {
		return "", "", "", fmt.Errorf("memory: build receipt L1 MPE: %w", mErr)
	}
	storeData := bodyJSON
	storeReceiptBody := bodyJSON
	var storeCiphertext []byte
	isPublicReceipt := !hasPrivateCite
	if hasPrivateCite && s.port != nil {
		ct, eErr := s.port.EncryptAtRest(ctx, fmt.Sprintf("nektar-rcpt-v1:lvl=%d:%s", maxCitedLevel, rcpHash), bodyJSON)
		if eErr != nil {
			return "", "", "", fmt.Errorf("memory: seal private receipt body: %w", eErr)
		}
		storeData = nil
		storeCiphertext = ct
		storeReceiptBody = append([]byte("NKTRENC1"), ct...)
	}
	leaf := core.ComputeLeaf(core.Fragment{
		Data:       storeData,
		Ciphertext: storeCiphertext,
		Provenance: prov,
		HDP:        hdp,
		MPERoot:    mpe.Root,
	})
	fragRec := store.FragmentRecord{
		Shard:      ReceiptsShard,
		HDP:        hdpHex,
		Leaf:       core.ToHex(leaf),
		MPERoot:    mpe.RootHex,
		Data:       storeData,
		Ciphertext: storeCiphertext,
		Provenance: provBytes,
		Level:      maxCitedLevel,
		Class:      "receipt",
		Public:     isPublicReceipt,
		BatchN:     -1,
		LeafIndex:  -1,
		CreatedAt:  now,
	}
	cites := make([]store.CitationEdge, 0, len(refs))
	for _, r := range refs {
		cites = append(cites, store.CitationEdge{Shard: r.Shard, Seq: r.Seq, ReceiptHash: rcpHash})
	}
	if _, err := s.db.CommitReceiptAtomic(fragRec, store.ReceiptRecord{
		ReceiptHash: rcpHash,
		BodyJSON:    storeReceiptBody,
		CreatedAt:   now,
	}, cites); err != nil {
		return "", "", "", err
	}
	if autoAnchor {
		a, aErr := s.AnchorShard(ctx, ReceiptsShard)
		if aErr != nil {
			return "", "", "", aErr
		}
		if a != nil {
			anchorTxID = a.TxID
		}
	} else {
		s.notifyRemember(ReceiptsShard)
	}
	return rcpHash, tok, anchorTxID, nil
}

type groundingFetcher struct {
	svc                  *Service
	polText              string
	principal            policy.Principal
	openOpts             openPlaintextOpts
	requireSettledSPV    bool
	allowUnanchoredDraft bool
	spvMemos             map[recallBatchKey]*contracts.AnchorBatchMemo
	supCache             map[string]map[int64]int64
	fetchedTexts         map[reasoning.FragmentRef]string
	maxConsensusTime     int64
	hasPrivateCite       bool
	unanchoredRejected   int
	unsettledRejected    int
	spvFailedRejected    int
	authzRejected        int
}

func (s *Service) resolveFragmentConsensusTime(shard string, batchN int64) (blockHeight, consensusUnix int64) {
	if batchN < 0 {
		return 0, 0
	}
	anc, err := s.db.GetAnchor(shard, batchN)
	if err != nil || anc.BlockHeight <= 0 {
		return 0, 0
	}
	_, hdrUnix := extractAnchorHeaderFields(anc.BatchMetaJSON)
	return anc.BlockHeight, reasoning.ConsensusTimeForAnchor(anc.BlockHeight, hdrUnix)
}

func (gf *groundingFetcher) fetch(ctx context.Context, ref reasoning.FragmentRef) (bool, string, string) {
	r, err := gf.svc.db.GetFragment(ref.Shard, ref.Seq)
	if err != nil || r.Forgotten {
		return false, "", ""
	}
	val := gf.svc.EvaluateFragmentValidity(ref.Shard, ref.Seq)
	if ref.Claim.HasIndex() {
		if val.IsClaimInvalid(ref.Claim.Index()) {
			return false, "", ""
		}
	} else {
		m, cached := gf.supCache[ref.Shard]
		if !cached {
			m = gf.svc.CollectSupersededSeqs(ref.Shard)
			gf.supCache[ref.Shard] = m
		}
		if m[ref.Seq] > 0 || val.FragmentInvalid() {
			return false, "", ""
		}
	}
	dec, err := gf.svc.AuthorizeAction(gf.principal, "read", policy.Resource{
		Type:  "Fragment",
		ID:    fmt.Sprintf("%s#%d", r.Shard, r.Seq),
		Level: int64(r.Level),
		Shard: r.Shard,
		Class: r.Class,
	})
	if err != nil || !dec.Allow {
		gf.authzRejected++
		return false, "", ""
	}
	if !verifyStoredFragmentLeaf(r) {
		gf.spvFailedRejected++
		return false, "", ""
	}
	// Paper §6 & §13 Verify-before-decrypt: unanchored references are void ab initio unless
	// AllowUnanchoredDraft is explicitly set (and RequireSettledSPV is false); anchored fragments
	// ALWAYS verify SPV settlement BEFORE opening encrypted payloads.
	if r.BatchN < 0 {
		if gf.requireSettledSPV || !gf.allowUnanchoredDraft {
			gf.unanchoredRejected++
			return false, "", ""
		}
	} else if !gf.verifySettledSPV(ctx, r) {
		return false, "", ""
	}
	if !gf.verifyTransitiveAncestrySPV(ctx, r) {
		return false, "", ""
	}
	pt, ok := gf.svc.openFragmentPlaintext(ctx, r, gf.openOpts)
	if !ok {
		return false, "", ""
	}
	filteredPlain, okClaim := gf.svc.filterPlaintextForClaimRef(r, pt, ref, val)
	if !okClaim {
		return false, "", ""
	}
	if !r.Public || r.Level > 0 || r.BorgGroup != "" || r.LatticeEpoch > 0 {
		gf.hasPrivateCite = true
	}
	quarantineFacts := r.Tainted
	if !quarantineFacts && gf.svc.db != nil {
		if nmuMeta, mErr := gf.svc.db.GetFragmentNMUMeta(ref.Shard, ref.Seq); mErr == nil && nmuMeta != nil && nmuMeta.GradeMismatch {
			quarantineFacts = true
		}
	}
	sanitizedPT := reasoning.SanitizeFragmentTextForMangle(filteredPlain, quarantineFacts)
	fullText := sanitizedPT
	if !ref.Claim.HasIndex() {
		fullText = gf.svc.appendAcceptedEdgeAtoms(ref.Shard, ref.Seq, sanitizedPT)
	}
	if bh, tc := gf.svc.resolveFragmentConsensusTime(r.Shard, r.BatchN); bh > 0 {
		fullText = reasoning.AppendConsensusTimeAtoms(ref, bh, tc, fullText)
		if tc > gf.maxConsensusTime {
			gf.maxConsensusTime = tc
		}
	}
	if gf.fetchedTexts != nil {
		gf.fetchedTexts[ref] = fullText
	}
	gf.svc.logAccessEvent(ctx, "ground_read", ref.Shard, ref.Seq, gf.principal, true)
	return true, fullText, r.HDP
}

func (gf *groundingFetcher) verifyTransitiveAncestrySPV(ctx context.Context, root store.FragmentRecord) bool {
	visited := map[string]bool{fmt.Sprintf("%s#%d", root.Shard, root.Seq): true}
	queue := append([]core.RefinementEdge(nil), gf.svc.loadFragmentRefines(root.Shard, root.Seq)...)
	for steps := 0; len(queue) > 0 && steps < 64; steps++ {
		e := queue[0]
		queue = queue[1:]
		if (e.Kind != core.RefinementDerivedFrom && e.Kind != core.RefinementRefines) || e.TargetSeq <= 0 {
			continue
		}
		tShard := strings.TrimSpace(e.TargetShard)
		if tShard == "" {
			tShard = root.Shard
		}
		if IsSystemShard(tShard) {
			continue
		}
		key := fmt.Sprintf("%s#%d", tShard, e.TargetSeq)
		if visited[key] {
			continue
		}
		visited[key] = true
		anc, err := gf.svc.db.GetFragment(tShard, e.TargetSeq)
		if err != nil || anc.Forgotten || !verifyStoredFragmentLeaf(anc) {
			gf.spvFailedRejected++
			return false
		}
		if anc.BatchN < 0 {
			if gf.requireSettledSPV || !gf.allowUnanchoredDraft {
				gf.unanchoredRejected++
				return false
			}
		} else if !gf.verifySettledSPV(ctx, anc) {
			return false
		}
		for _, pe := range gf.svc.loadFragmentRefines(tShard, anc.Seq) {
			if pe.TargetShard == "" {
				pe.TargetShard = tShard
			}
			queue = append(queue, pe)
		}
	}
	return true
}

func (gf *groundingFetcher) verifySettledSPV(ctx context.Context, r store.FragmentRecord) bool {
	if r.BatchN < 0 {
		return false
	}
	spvCtx := ctx
	var cancel context.CancelFunc
	if !gf.requireSettledSPV {
		spvCtx, cancel = context.WithTimeout(ctx, 600*time.Millisecond)
		defer cancel()
	}
	bk := recallBatchKey{shard: r.Shard, n: r.BatchN}
	_, vr, nextMemo, pErr := gf.svc.proveWithMemo(spvCtx, r.Shard, r.Seq, ownerPrincipal(), gf.spvMemos[bk])
	if nextMemo != nil {
		gf.spvMemos[bk] = nextMemo
	}
	if pErr != nil || vr == nil {
		gf.spvFailedRejected++
		return false
	}
	if vr.OK {
		if gf.requireSettledSPV && !vr.Settled {
			gf.unsettledRejected++
			return false
		}
		return true
	}
	if vr.Reason == "Unsettled" || vr.Reason == "InsufficientDepth" || vr.Reason == "TrackerUnavailable" {
		// On live networks, a freshly broadcast 0-conf anchor or airplane-mode local anchor with
		// cryptographically verified SPV ancestry (Leaf -> R_n -> NektarAnchor -> funded BEEF)
		// is eligible for default grounding (VerifyReceipt reports amber until mined/online);
		// callers requiring mined finality set RequireSettledSPV: true.
		if !gf.requireSettledSPV && (vr.AncestryVerified || gf.allowUnanchoredDraft) {
			return true
		}
		gf.unsettledRejected++
		return false
	}
	gf.spvFailedRejected++
	return false
}

func (gf *groundingFetcher) diagnoseUngrounded() (status, reason string) {
	switch {
	case gf.unsettledRejected > 0:
		return "unsettled_anchor_pending_block", "cited anchor is broadcast (0-conf) and awaiting its first mined block for settled SPV"
	case gf.unanchoredRejected > 0:
		return "unanchored_draft", "cited fragment is not yet anchored on-chain"
	case gf.spvFailedRejected > 0:
		return "spv_verification_failed", "cited fragment failed SPV anchor verification"
	case gf.authzRejected > 0:
		return "unauthorized_citation", "caller is not authorized to read cited fragment"
	default:
		return "no_grounded_claims", "no claims could be grounded against verified memory fragments"
	}
}

func (s *Service) autoAnchorCitedShards(ctx context.Context, claims []reasoning.Claim) {
	if s.port == nil {
		return
	}
	seen := make(map[string]bool)
	for _, cl := range claims {
		for _, ref := range cl.Cites {
			sh := strings.TrimSpace(ref.Shard)
			if sh == "" || seen[sh] {
				continue
			}
			seen[sh] = true
			if unanc, err := s.db.ListUnanchored(sh); err == nil && len(unanc) > 0 {
				if _, aErr := s.AnchorShard(ctx, sh); aErr != nil {
					log.Printf("memory: auto-anchor cited shard %s: %v", sh, aErr)
				}
			}
		}
	}
}

func (s *Service) autoAnchorLawShards(ctx context.Context, ruleRefs []reasoning.FragmentRef) {
	if s.port == nil || s.db == nil {
		return
	}
	shards := []string{PoliciesShard}
	seen := map[string]bool{PoliciesShard: true}
	for _, rr := range ruleRefs {
		if rr.Shard != "" && !seen[rr.Shard] {
			seen[rr.Shard] = true
			shards = append(shards, rr.Shard)
		}
	}
	for _, sh := range shards {
		if unanc, err := s.db.ListUnanchored(sh); err == nil && len(unanc) > 0 {
			if _, aErr := s.AnchorShard(ctx, sh); aErr != nil {
				log.Printf("memory: auto-anchor law shard %s: %v", sh, aErr)
			}
		}
	}
}

func classifyReceiptGroundingTier(report *reasoning.GroundingReport) string {
	if report == nil {
		return "mangle+quote"
	}
	hasSynth := false
	hasQuote := false
	hasEntailed := len(report.Derivations) > 0
	for _, gc := range report.Claims {
		if !gc.Grounded {
			continue
		}
		switch gc.Reason {
		case "grounded:quote-backed":
			hasSynth = true
		case "grounded:quote":
			hasQuote = true
		case "grounded:entailed":
			hasEntailed = true
		}
	}
	switch {
	case hasSynth:
		return "quote-synthesis"
	case hasEntailed && hasQuote:
		return "mangle+proof+quote"
	case hasEntailed:
		return "formal+proof"
	default:
		return "exact+quote"
	}
}

// GroundedAnswer verifies claims against authorized, cryptographically verified fragments,
// evaluates committed __ontology__ Mangle rules with proof-carrying derivations, strips ungrounded claims,
// commits the receipt to __receipts__, and returns the nektarr1.* receipt footer.
func (s *Service) GroundedAnswer(ctx context.Context, in GroundedAnswerInput) (*GroundedAnswerResult, error) {
	principal := in.Principal
	if principal.ID == "" {
		principal = policy.Principal{Type: "Agent", ID: "owner", Level: 100}
	}
	callerPub := in.CallerPub
	if callerPub == "" && !in.DisallowBorg {
		callerPub = s.port.IdentityPubHex()
	}

	s.mu.RLock()
	polText := s.policyText
	cedarHash := ""
	if s.policyCommit != nil {
		cedarHash = s.policyCommit.Hash
	}
	dagRoot := ""
	if s.policyDAG != nil {
		dagRoot = s.policyDAG.RootHex()
	}
	polCommitHash := ComputeJointPolicyHash(cedarHash, dagRoot)
	var polRef *reasoning.FragmentRef
	if s.policyRef != nil {
		cp := *s.policyRef
		polRef = &cp
	}
	ontHead := s.ontologyHead
	committedRules := make([]reasoning.CommittedRule, len(s.committedRules))
	copy(committedRules, s.committedRules)
	s.mu.RUnlock()

	if in.AutoAnchor && !in.RequireSettledSPV {
		s.autoAnchorCitedShards(ctx, in.Claims)
	}
	committedRules = filterRulesForPrincipal(s.mergeCitedDomainRules(ctx, in.Claims, committedRules), principal)

	gf := &groundingFetcher{
		svc:       s,
		polText:   polText,
		principal: principal,
		openOpts: openPlaintextOpts{
			principal:       principal,
			callerPub:       callerPub,
			clearance:       in.Clearance,
			disallowBorg:    in.DisallowBorg,
			disallowPrivate: in.DisallowPrivate,
		},
		requireSettledSPV:    in.RequireSettledSPV,
		allowUnanchoredDraft: in.AllowUnanchoredDraft,
		spvMemos:             make(map[recallBatchKey]*contracts.AnchorBatchMemo),
		supCache:             make(map[string]map[int64]int64),
		fetchedTexts:         make(map[reasoning.FragmentRef]string),
	}
	detailedFetch := func(ref reasoning.FragmentRef) (bool, string, string) {
		return gf.fetch(ctx, ref)
	}

	mode := in.Mode
	if in.StrictFormalGrounding {
		mode = "strict"
	}
	report, err := reasoning.GroundWithProofs(in.Claims, detailedFetch, mode, committedRules)
	if err != nil {
		return nil, err
	}

	parts, refs, ruleRefs := collectGroundedClaimOutputs(report)
	if len(refs) > 1 {
		if cErr := s.checkJointCitationConsistency(refs, gf.fetchedTexts, committedRules); cErr != nil {
			return nil, cErr
		}
	}
	// Honesty rule: if nothing grounded, never emit a receipt footer!
	if len(parts) == 0 {
		status, reason := gf.diagnoseUngrounded()
		return &GroundedAnswerResult{
			Answer:           "",
			Ungrounded:       true,
			ReceiptStatus:    status,
			UngroundedReason: reason,
			Report:           report,
			TruthNote:        reasoning.TruthNote,
		}, nil
	}
	if in.AutoAnchor && s.port != nil {
		s.autoAnchorLawShards(ctx, ruleRefs)
	}

	tier := classifyReceiptGroundingTier(report)
	answer := strings.Join(parts, " ")
	rcp := reasoning.Receipt{
		Answer:              answer,
		FragmentRefs:        refs,
		CheckResult:         "verified",
		ModelID:             s.modelID,
		Timestamp:           time.Now().Unix(),
		ConsensusTime:       gf.maxConsensusTime,
		GroundingReportHash: report.ReportHash,
		GroundingTier:       tier,
		PolicyCommitHash:    polCommitHash,
		PolicyRef:           polRef,
		OntologyCommitHash:  ontHead,
		RuleRefs:            ruleRefs,
		Derivations:         report.Derivations,
		GroundedClaims:      report.Kept,
		PrivateCitations:    gf.hasPrivateCite,
		TruthNote:           reasoning.TruthNote,
		Delegations:         in.Delegations,
		Payment:             in.Payment,
		BoxExecutions:       in.BoxExecutions,
	}
	if in.PrivateMode {
		if err := s.attachPrivateZKAttestation(ctx, in, &rcp, refs); err != nil {
			return nil, err
		}
		refs = nil // do not emit public citation edges for redacted private citations
	}
	if decTuple := s.recordGroundedAnswerDecision(ctx, &rcp, refs, in.AutoAnchor); decTuple != nil {
		rcp.DecisionHash = decTuple.DecisionHash
	}
	rcpHash, tok, anchorTxID, err := s.signAndCommitReceipt(ctx, &rcp, refs, in.AutoAnchor, in.QuorumSign)
	if err != nil {
		return nil, err
	}

	verifyURL := formatVerifyURL(s.verifyBaseURL, tok)
	footer := fmt.Sprintf("receipt: %s\nverify: %s", tok, verifyURL)

	sources := s.buildCitedSources(ctx, rcp.FragmentRefs, gf.fetchedTexts, verifyURL, in.PrivateMode, gf.supCache, nil)
	spans := ComputeVerifiedSpans(answer, report.Kept, sources, in.PrivateMode)
	attachMatchedTextToSources(sources, spans)
	linkedAnswer := BuildLinkedAnswerWithSources(answer, spans, sources, verifyURL)
	refLinkedAnswer := BuildReferenceLinkedAnswer(answer, spans, sources, verifyURL)
	traceText := BuildReasoningTraceText(report, sources, verifyURL, in.PrivateMode)

	derivedVertex, dErr := s.maybePersistGroundedDerivedVertex(ctx, in, rcp.FragmentRefs, tok, callerPub, principal)
	if dErr != nil {
		return nil, dErr
	}

	return &GroundedAnswerResult{
		Answer:          answer,
		LinkedAnswer:    linkedAnswer,
		RefLinkedAnswer: refLinkedAnswer,
		TraceText:       traceText,
		Sources:         sources,
		VerifiedSpans:   spans,
		Ungrounded:      false,
		ReceiptStatus:   "ok",
		ReceiptHash:     rcpHash,
		ReceiptToken:    tok,
		VerifyURL:       verifyURL,
		Footer:          footer,
		Report:          report,
		Receipt:         &rcp,
		AnchorTxID:      anchorTxID,
		TruthNote:       reasoning.TruthNote,
		DerivedVertex:   derivedVertex,
	}, nil
}

func resolveDefaultDerivedMemory(explicit string, refs []reasoning.FragmentRef) string {
	if target := strings.TrimSpace(explicit); target != "" {
		return target
	}
	target := ""
	for _, ref := range refs {
		if IsSystemShard(ref.Shard) || IsPrivilegedSchemaShard(ref.Shard) {
			continue
		}
		if target == "" {
			target = ref.Shard
		} else if target != ref.Shard {
			return "default"
		}
	}
	if target == "" {
		return "default"
	}
	return target
}

func (s *Service) maybePersistGroundedDerivedVertex(
	ctx context.Context,
	in GroundedAnswerInput,
	refs []reasoning.FragmentRef,
	tok, callerPub string,
	principal policy.Principal,
) (*RememberResult, error) {
	if in.PrivateMode || (!in.PersistDerived && strings.TrimSpace(in.DerivedMemory) == "") {
		return nil, nil
	}
	targetMem := resolveDefaultDerivedMemory(in.DerivedMemory, refs)
	derivedPath := strings.TrimSpace(in.DerivedPath)
	if derivedPath == "" {
		shortH, _ := reasoning.ParseReceiptToken(tok)
		if len(shortH) > 12 {
			shortH = shortH[:12]
		}
		derivedPath = fmt.Sprintf("derived/%s.md", shortH)
	}
	remRes, remErr := s.Remember(ctx, RememberInput{
		Shard:       targetMem,
		Branch:      in.DerivedBranch,
		Path:        derivedPath,
		FromReceipt: tok,
		Public:      in.DerivedPublic,
		AutoAnchor:  in.AutoAnchor,
		CallerPub:   callerPub,
		Principal:   &principal,
	})
	if remErr != nil {
		return nil, fmt.Errorf("memory: persist derived AORG vertex: %w", remErr)
	}
	return remRes, nil
}

func formatVerifyURL(base, tok string) string {
	if strings.HasSuffix(base, "#") {
		return base + tok
	}
	return strings.TrimRight(base, "/") + "/" + tok
}

// ReceiptVerification is the traffic-light verdict returned by VerifyReceipt and GET /v1/verify/{token}.
type ReceiptVerification struct {
	OK                   bool               `json:"ok"`
	Verdict              string             `json:"verdict"` // green | amber | red
	Reason               string             `json:"reason"`
	ReceiptHash          string             `json:"receiptHash"`
	ReceiptToken         string             `json:"receiptToken"`
	Receipt              *reasoning.Receipt `json:"receipt,omitempty"`
	ReceiptAnchored      bool               `json:"receiptAnchored"`
	PolicyAnchored       bool               `json:"policyAnchored,omitempty"`
	OntologyAnchored     bool               `json:"ontologyAnchored,omitempty"`
	DerivationsVerified   int                `json:"derivationsVerified,omitempty"`
	BoxExecutionsVerified int                `json:"boxExecutionsVerified,omitempty"`
	TraceText             string             `json:"traceText,omitempty"`
	CitationsChecked      int                `json:"citationsChecked"`
	CitationsMined       int                `json:"citationsMined"`
	CitationsMissing     int                `json:"citationsMissing"`
	CitationsInvalid      int                `json:"citationsInvalid,omitempty"`
	CitationsUnavailable  int                `json:"citationsUnavailable,omitempty"`
	CitationsSuperseded   int                `json:"citationsSuperseded,omitempty"`
	SupersededRefs        []string           `json:"supersededRefs,omitempty"`
	CitationsContradicted int                `json:"citationsContradicted,omitempty"`
	ContradictedRefs      []string           `json:"contradictedRefs,omitempty"`
	HistoricalMaxHeight   int64              `json:"historicalMaxHeight,omitempty"`
	ZKVerified            bool               `json:"zkVerified,omitempty"`
	ZKCircuitID          string             `json:"zkCircuitId,omitempty"`
	ZKTier               string             `json:"zkTier,omitempty"`
	Sources              []CitedSource      `json:"sources,omitempty"`
	VerifiedSpans        []VerifiedSpan     `json:"verifiedSpans,omitempty"`
	TruthNote            string             `json:"truthNote"`
}

type verifiedFactInfo struct {
	text string
	hdp  string
}

func filterRulesForPrincipal(rules []reasoning.CommittedRule, principal policy.Principal) []reasoning.CommittedRule {
	if len(rules) == 0 || isOperatorPrincipal(principal) {
		return rules
	}
	filtered := make([]reasoning.CommittedRule, 0, len(rules))
	for _, cr := range rules {
		if int64(cr.Level) <= principal.Level {
			filtered = append(filtered, cr)
		}
	}
	return filtered
}

func verifierOpenOpts(s *Service, principal policy.Principal) openPlaintextOpts {
	if isOperatorPrincipal(principal) {
		callerPub := ""
		if s.port != nil {
			callerPub = s.port.IdentityPubHex()
		}
		return openPlaintextOpts{principal: principal, callerPub: callerPub}
	}
	return openPlaintextOpts{principal: principal, disallowBorg: true}
}

func (s *Service) loadAndCheckReceiptEnvelope(tokenOrHash string) (*store.ReceiptRecord, *reasoning.Receipt, *ReceiptVerification) {
	return s.loadAndCheckReceiptEnvelopeForPrincipal(context.Background(), tokenOrHash, ownerPrincipal())
}

func (s *Service) loadAndCheckReceiptEnvelopeForPrincipal(
	ctx context.Context,
	tokenOrHash string,
	principal policy.Principal,
) (*store.ReceiptRecord, *reasoning.Receipt, *ReceiptVerification) {
	h, err := reasoning.ParseReceiptToken(tokenOrHash)
	if err != nil {
		return nil, nil, &ReceiptVerification{Verdict: "red", Reason: err.Error(), TruthNote: reasoning.TruthNote}
	}
	tok, _ := reasoning.ReceiptToken(h)
	rec, err := s.db.GetReceipt(h)
	if err != nil {
		return nil, nil, &ReceiptVerification{
			Verdict:      "red",
			Reason:       "receipt not found",
			ReceiptHash:  h,
			ReceiptToken: tok,
			TruthNote:    reasoning.TruthNote,
		}
	}
	rcptLevel := 0
	if rec.ShardSeq > 0 {
		if rf, fErr := s.db.GetFragment(ReceiptsShard, rec.ShardSeq); fErr == nil {
			rcptLevel = rf.Level
		}
	}
	if !isOperatorPrincipal(principal) && int64(rcptLevel) > principal.Level {
		s.logAccessEvent(ctx, "verify", ReceiptsShard, rec.ShardSeq, principal, false)
		return nil, nil, &ReceiptVerification{
			OK:           false,
			Verdict:      "red",
			Reason:       "insufficient clearance to verify classified receipt",
			ReceiptHash:  h,
			ReceiptToken: tok,
			TruthNote:    reasoning.TruthNote,
		}
	}
	rawBody := rec.BodyJSON
	if len(rawBody) > 8 && string(rawBody[:8]) == "NKTRENC1" {
		if s.port == nil {
			return nil, nil, &ReceiptVerification{Verdict: "red", Reason: "encrypted receipt requires active wallet custody", ReceiptHash: h, ReceiptToken: tok, TruthNote: reasoning.TruthNote}
		}
		pt, dErr := s.port.DecryptAtRest(ctx, fmt.Sprintf("nektar-rcpt-v1:lvl=%d:%s", rcptLevel, h), rawBody[8:])
		if dErr != nil {
			return nil, nil, &ReceiptVerification{Verdict: "red", Reason: "failed to unseal private receipt body", ReceiptHash: h, ReceiptToken: tok, TruthNote: reasoning.TruthNote}
		}
		rawBody = pt
		rec.BodyJSON = pt
	}
	var rcp reasoning.Receipt
	if err := json.Unmarshal(rawBody, &rcp); err != nil {
		return nil, nil, &ReceiptVerification{Verdict: "red", Reason: "corrupt receipt JSON", ReceiptHash: h, ReceiptToken: tok, TruthNote: reasoning.TruthNote}
	}
	recomputed, err := reasoning.ReceiptHash(rcp)
	if err != nil || recomputed != h {
		return nil, nil, &ReceiptVerification{Verdict: "red", Reason: "receipt hash mismatch", ReceiptHash: h, ReceiptToken: tok, TruthNote: reasoning.TruthNote}
	}
	if err := reasoning.VerifyDelegations(rcp); err != nil {
		return nil, nil, &ReceiptVerification{Verdict: "red", Reason: err.Error(), ReceiptHash: h, ReceiptToken: tok, Receipt: &rcp, TruthNote: reasoning.TruthNote}
	}
	if err := reasoning.VerifyReceiptSignature(rcp); err != nil {
		return nil, nil, &ReceiptVerification{Verdict: "red", Reason: err.Error(), ReceiptHash: h, ReceiptToken: tok, Receipt: &rcp, TruthNote: reasoning.TruthNote}
	}
	if rcp.Network != "" && s.port != nil {
		activeNet := core.NormalizeNetwork(s.port.Network())
		rcpNet := core.NormalizeNetwork(rcp.Network)
		if activeNet != "" && activeNet != "memory" && rcpNet != "" && rcpNet != "memory" && activeNet != rcpNet {
			return nil, nil, &ReceiptVerification{
				Verdict:      "red",
				Reason:       fmt.Sprintf("%s: receipt network %q does not match verifier network %q", core.ErrCrossNetworkArtifact.Error(), rcpNet, activeNet),
				ReceiptHash:  h,
				ReceiptToken: tok,
				Receipt:      &rcp,
				TruthNote:    reasoning.TruthNote,
			}
		}
	}
	if rcp.IssuerPub != "" && !s.IsKeyValidAt(rcp.IssuerPub, rcp.Timestamp) {
		return nil, nil, &ReceiptVerification{
			Verdict:      "red",
			Reason:       "receipt issuer key is revoked or outside deprecation horizon (§19)",
			ReceiptHash:  h,
			ReceiptToken: tok,
			Receipt:      &rcp,
			TruthNote:    reasoning.TruthNote,
		}
	}
	return &rec, &rcp, &ReceiptVerification{
		ReceiptHash:  h,
		ReceiptToken: tok,
		Receipt:      &rcp,
		TruthNote:    reasoning.TruthNote,
	}
}

func (s *Service) verifyReceiptPolicyCommitment(ctx context.Context, rcp *reasoning.Receipt, out *ReceiptVerification) bool {
	if rcp.PolicyRef == nil || rcp.PolicyRef.Shard == "" || rcp.PolicyRef.Seq <= 0 {
		return true
	}
	pf, pErr := s.db.GetFragment(rcp.PolicyRef.Shard, rcp.PolicyRef.Seq)
	if pErr != nil || pf.Forgotten || !verifyStoredFragmentLeaf(pf) {
		out.Verdict = "red"
		out.OK = false
		out.Reason = fmt.Sprintf("committed policy fragment %s#%d missing or tampered", rcp.PolicyRef.Shard, rcp.PolicyRef.Seq)
		return false
	}
	if rcp.PolicyCommitHash != "" {
		var pObj struct {
			Hash string `json:"hash"`
		}
		if json.Unmarshal(pf.Data, &pObj) != nil || !s.matchesCommittedPolicyHash(pObj.Hash, rcp.PolicyCommitHash) {
			out.Verdict = "red"
			out.OK = false
			out.Reason = "receipt policyCommitHash mismatches committed __policies__ fragment"
			return false
		}
	}
	if pf.BatchN >= 0 {
		if _, pvr, _, err := s.proveWithMemo(ctx, pf.Shard, pf.Seq, ownerPrincipal(), nil); err == nil && pvr != nil && pvr.OK && pvr.Settled {
			out.PolicyAnchored = true
		}
	}
	return true
}

func extractRuleHashesFromFragment(rr reasoning.FragmentRef, rf store.FragmentRecord) (map[string]bool, string) {
	hset := make(map[string]bool)
	addAll := func(rules []string) {
		for _, rt := range rules {
			if strings.TrimSpace(rt) != "" {
				hset[reasoning.ComputeRuleHash(rt)] = true
			}
		}
	}
	switch rf.Class {
	case "ontology:tbox":
		ont, oErr := jevgraph.ParseOntologyAuto(rf.Data)
		if oErr != nil {
			return nil, fmt.Sprintf("corrupt domain ontology fragment %s#%d: %v", rr.Shard, rr.Seq, oErr)
		}
		comp, cErr := jevgraph.Compile(ont)
		if cErr != nil {
			return nil, fmt.Sprintf("invalid domain ontology fragment %s#%d: %v", rr.Shard, rr.Seq, cErr)
		}
		addAll(comp.MangleRules)
	case "ontology:bridge":
		var bm jevgraph.BridgeManifest
		if bErr := json.Unmarshal(rf.Data, &bm); bErr != nil {
			return nil, fmt.Sprintf("corrupt ontology bridge fragment %s#%d", rr.Shard, rr.Seq)
		}
		_, rules, cErr := jevgraph.CompileBridgeRules(&bm)
		if cErr != nil {
			return nil, fmt.Sprintf("invalid ontology bridge fragment %s#%d: %v", rr.Shard, rr.Seq, cErr)
		}
		addAll(rules)
	default:
		var ax struct {
			CompiledRule  string   `json:"compiledRule"`
			CompiledRules []string `json:"compiledRules"`
			RuleText      string   `json:"ruleText"`
		}
		if json.Unmarshal(rf.Data, &ax) != nil {
			return nil, fmt.Sprintf("corrupt ontology rule fragment %s#%d", rr.Shard, rr.Seq)
		}
		addAll(ax.CompiledRules)
		addAll([]string{ax.CompiledRule, ax.RuleText})
	}
	return hset, ""
}

func (s *Service) extractRuleHashesFromFragmentAuthorized(
	ctx context.Context,
	rr reasoning.FragmentRef,
	rf store.FragmentRecord,
	openOpts openPlaintextOpts,
) (map[string]bool, string) {
	if !isOperatorPrincipal(openOpts.principal) && int64(rf.Level) > openOpts.principal.Level {
		s.logAccessEvent(ctx, "verify_ontology", rr.Shard, rr.Seq, openOpts.principal, false)
		return nil, fmt.Sprintf("insufficient clearance for committed ontology rule %s#%d", rr.Shard, rr.Seq)
	}
	if len(rf.Data) == 0 && len(rf.Ciphertext) > 0 {
		pt, ok := s.openFragmentPlaintext(ctx, rf, openOpts)
		if !ok {
			return nil, fmt.Sprintf("cannot unseal ontology rule fragment %s#%d", rr.Shard, rr.Seq)
		}
		rf.Data = pt
	}
	return extractRuleHashesFromFragment(rr, rf)
}

func (s *Service) verifyReceiptOntologyRules(
	ctx context.Context,
	rcp *reasoning.Receipt,
	maxBlockHeight int64,
	principal policy.Principal,
	out *ReceiptVerification,
) (map[reasoning.FragmentRef]map[string]bool, bool) {
	ruleHashesByRef := make(map[reasoning.FragmentRef]map[string]bool)
	if len(rcp.RuleRefs) == 0 && len(rcp.Derivations) == 0 {
		return ruleHashesByRef, true
	}
	seenRR := make(map[reasoning.FragmentRef]bool)
	var allRuleRefs []reasoning.FragmentRef
	for _, rr := range rcp.RuleRefs {
		if !seenRR[rr] {
			seenRR[rr] = true
			allRuleRefs = append(allRuleRefs, rr)
		}
	}
	for i := range rcp.Derivations {
		collectDerivationRuleRefs(&rcp.Derivations[i], seenRR, &allRuleRefs)
	}
	openOpts := verifierOpenOpts(s, principal)
	heightCache := make(map[string]map[int64]int64)
	allRulesMined := len(allRuleRefs) > 0
	for _, rr := range allRuleRefs {
		rf, rErr := s.db.GetFragment(rr.Shard, rr.Seq)
		if rErr != nil || rf.Forgotten || !verifyStoredFragmentLeaf(rf) || !s.isVisibleAtRequestedHeight(rf, maxBlockHeight, heightCache) {
			out.Verdict = "red"
			out.OK = false
			out.Reason = fmt.Sprintf("committed ontology rule %s#%d missing or tampered", rr.Shard, rr.Seq)
			return nil, false
		}
		hset, failReason := s.extractRuleHashesFromFragmentAuthorized(ctx, rr, rf, openOpts)
		if failReason != "" {
			out.Verdict = "red"
			out.OK = false
			out.Reason = failReason
			return nil, false
		}
		ruleHashesByRef[rr] = hset
		if rf.BatchN < 0 {
			allRulesMined = false
		} else if _, rvr, _, err := s.proveWithMemo(ctx, rf.Shard, rf.Seq, ownerPrincipal(), nil); err != nil || rvr == nil || !rvr.OK || !rvr.Settled {
			allRulesMined = false
		}
	}
	out.OntologyAnchored = allRulesMined
	return ruleHashesByRef, true
}

func (s *Service) checkJointCitationConsistency(
	refs []reasoning.FragmentRef,
	fetchedTexts map[reasoning.FragmentRef]string,
	committedRules []reasoning.CommittedRule,
) error {
	refSet := make(map[reasoning.FragmentRef]bool, len(refs))
	for _, r := range refs {
		refSet[r] = true
	}
	for _, r := range refs {
		for _, e := range s.loadFragmentRefines(r.Shard, r.Seq) {
			if e.Kind != core.RefinementContradicts || e.TargetSeq <= 0 {
				continue
			}
			tShard := e.TargetShard
			if tShard == "" {
				tShard = r.Shard
			}
			if refSet[reasoning.FragmentRef{Shard: tShard, Seq: e.TargetSeq}] {
				return fmt.Errorf("memory: unresolved contradiction between cited premises %s#%d and %s#%d (§15)", r.Shard, r.Seq, tShard, e.TargetSeq)
			}
		}
	}
	var facts []string
	for _, r := range refs {
		txt := fetchedTexts[r]
		for line := range strings.SplitSeq(txt, "\n") {
			if atom, okA := reasoning.ParseGroundFact(line); okA {
				facts = append(facts, atom.String())
			} else if tr, okT := reasoning.ParseNTripleLine(line); okT {
				if atoms, aErr := tr.ToMangleAtoms(); aErr == nil {
					facts = append(facts, atoms...)
				}
			}
		}
	}
	if len(facts) == 0 {
		return nil
	}
	var rules []string
	for _, cr := range committedRules {
		if cr.RuleText != "" {
			rules = append(rules, cr.RuleText)
		}
	}
	rep, err := reasoning.CheckOntologyConsistency(facts, rules)
	if err == nil && rep != nil && !rep.Consistent {
		return fmt.Errorf("memory: ontology contradiction across cited premises (§15): %s", strings.Join(rep.Conflicts, "; "))
	}
	return nil
}

func (s *Service) recordCitationRefValidity(
	ref reasoning.FragmentRef,
	val FragmentValidity,
	maxBlockHeight int64,
	supCache map[string]map[int64]int64,
	out *ReceiptVerification,
) {
	if ref.Claim.HasIndex() {
		if supBy, okSup := val.IsClaimSuperseded(ref.Claim.Index()); okSup {
			out.CitationsSuperseded++
			out.SupersededRefs = append(out.SupersededRefs, fmt.Sprintf("%s->%s", ref.String(), supBy))
		}
		if contraBy, okCon := val.IsClaimContradicted(ref.Claim.Index()); okCon {
			out.CitationsContradicted++
			out.ContradictedRefs = append(out.ContradictedRefs, contraBy)
		}
		return
	}
	m, cached := supCache[ref.Shard]
	if !cached {
		m = s.CollectSupersededSeqsAtHeight(ref.Shard, maxBlockHeight)
		supCache[ref.Shard] = m
	}
	if newerSeq := m[ref.Seq]; newerSeq > 0 {
		out.CitationsSuperseded++
		out.SupersededRefs = append(out.SupersededRefs, fmt.Sprintf("%s#%d->#%d", ref.Shard, ref.Seq, newerSeq))
	} else if val.FragmentSupersededBy != "" {
		out.CitationsSuperseded++
		out.SupersededRefs = append(out.SupersededRefs, fmt.Sprintf("%s#%d->%s", ref.Shard, ref.Seq, val.FragmentSupersededBy))
	}
	if val.FragmentContradicted != "" {
		out.CitationsContradicted++
		out.ContradictedRefs = append(out.ContradictedRefs, val.FragmentContradicted)
	}
}

func (s *Service) isVisibleAtRequestedHeight(
	f store.FragmentRecord,
	maxBlockHeight int64,
	heightCache map[string]map[int64]int64,
) bool {
	if maxBlockHeight <= 0 {
		return true
	}
	hm, ok := heightCache[f.Shard]
	if !ok {
		hm = s.anchorHeightMap(f.Shard)
		heightCache[f.Shard] = hm
	}
	return visibleAtBlockHeight(f, hm, maxBlockHeight)
}

func tallyCitationSPVOutcome(
	ref reasoning.FragmentRef,
	vr *contracts.VerifyResult,
	pErr error,
	settledByRef map[reasoning.FragmentRef]bool,
	out *ReceiptVerification,
) {
	switch {
	case pErr != nil || vr == nil:
		out.CitationsInvalid++
	case vr.OK && vr.Settled:
		out.CitationsMined++
		settledByRef[ref] = true
	case !vr.OK:
		switch vr.Reason {
		case "Unsettled", "InsufficientDepth":
		case "TrackerUnavailable":
			out.CitationsUnavailable++
		default:
			out.CitationsInvalid++
		}
	}
}

func (s *Service) verifyReceiptCitationsAtHeight(
	ctx context.Context,
	rcp *reasoning.Receipt,
	maxBlockHeight int64,
	principal policy.Principal,
	out *ReceiptVerification,
) map[reasoning.FragmentRef]verifiedFactInfo {
	spvMemos := make(map[recallBatchKey]*contracts.AnchorBatchMemo)
	supCache := make(map[string]map[int64]int64)
	heightCache := make(map[string]map[int64]int64)
	factPlaintextByRef := make(map[reasoning.FragmentRef]verifiedFactInfo)
	settledByRef := make(map[reasoning.FragmentRef]bool)
	plaintexts := make(map[reasoning.FragmentRef]string)
	openOpts := verifierOpenOpts(s, principal)
	isOp := isOperatorPrincipal(principal)

	for _, ref := range rcp.FragmentRefs {
		out.CitationsChecked++
		f, fErr := s.db.GetFragment(ref.Shard, ref.Seq)
		if fErr != nil || f.Forgotten || !s.isVisibleAtRequestedHeight(f, maxBlockHeight, heightCache) {
			out.CitationsMissing++
			continue
		}
		if !verifyStoredFragmentLeaf(f) {
			out.CitationsInvalid++
			continue
		}
		if !isOp && !s.authorizeRecallRecord("", principal, "read", f) {
			s.logAccessEvent(ctx, "verify_citation", f.Shard, f.Seq, principal, false)
			out.CitationsInvalid++
			continue
		}
		val := s.EvaluateFragmentValidityAtHeight(ref.Shard, ref.Seq, maxBlockHeight)
		s.recordCitationRefValidity(ref, val, maxBlockHeight, supCache, out)
		if pt, ok := s.openFragmentPlaintext(ctx, f, openOpts); ok {
			if filteredTxt, okClaim := s.filterPlaintextForClaimRef(f, pt, ref, val); okClaim {
				plaintexts[ref] = filteredTxt
				txt := filteredTxt
				if bh, tc := s.resolveFragmentConsensusTime(ref.Shard, f.BatchN); bh > 0 {
					txt = reasoning.AppendConsensusTimeAtoms(ref, bh, tc, txt)
				}
				factPlaintextByRef[ref] = verifiedFactInfo{text: txt, hdp: f.HDP}
			}
		}
		if f.BatchN < 0 {
			continue
		}
		bk := recallBatchKey{shard: ref.Shard, n: f.BatchN}
		_, vr, nextMemo, pErr := s.proveWithMemo(ctx, ref.Shard, ref.Seq, ownerPrincipal(), spvMemos[bk])
		if nextMemo != nil {
			spvMemos[bk] = nextMemo
		}
		tallyCitationSPVOutcome(ref, vr, pErr, settledByRef, out)
	}
	verifyURL := formatVerifyURL(s.verifyBaseURL, out.ReceiptToken)
	sources := s.buildCitedSources(ctx, rcp.FragmentRefs, plaintexts, verifyURL, rcp.ZKAttestation != nil, supCache, settledByRef)
	spans := ComputeVerifiedSpans(rcp.Answer, rcp.GroundedClaims, sources, rcp.ZKAttestation != nil)
	attachMatchedTextToSources(sources, spans)
	out.Sources = sources
	out.VerifiedSpans = spans
	return factPlaintextByRef
}

func (s *Service) verifyDerivationFactAtom(
	factPlaintextByRef map[reasoning.FragmentRef]verifiedFactInfo,
	ref reasoning.FragmentRef,
	expectedHDP string,
	atom string,
) error {
	info, ok := factPlaintextByRef[ref]
	if !ok {
		return fmt.Errorf("cited fact %s#%d not verified", ref.Shard, ref.Seq)
	}
	if expectedHDP != "" && !strings.EqualFold(info.hdp, expectedHDP) {
		return fmt.Errorf("fact %s#%d HDP mismatch", ref.Shard, ref.Seq)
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
	// Also accept verified JevGraph edges anchored to this fragment whose evidence quote exists verbatim in info.text.
	edges, eErr := s.db.ListKnowledgeEdges(store.KnowledgeEdgeFilter{
		Shard:  ref.Shard,
		Seq:    ref.Seq,
		Status: "accepted",
	})
	if eErr == nil {
		for _, edge := range edges {
			if edge.EvidenceQuote != "" && !strings.Contains(info.text, edge.EvidenceQuote) {
				continue
			}
			for _, a := range knowledgeEdgeToMangleAtoms(edge) {
				if parsed, okE := reasoning.ParseGroundFact(a); okE && parsed.String() == wantAtom.String() {
					return nil
				}
			}
		}
	}
	return fmt.Errorf("atom %s not found in fragment %s#%d", wantAtom.String(), ref.Shard, ref.Seq)
}

func appendTextABoxAtoms(dst []string, txt string) []string {
	for line := range strings.SplitSeq(txt, "\n") {
		if atom, okA := reasoning.ParseGroundFact(line); okA {
			dst = append(dst, atom.String())
		} else if tr, okT := reasoning.ParseNTripleLine(line); okT {
			if atoms, aErr := tr.ToMangleAtoms(); aErr == nil {
				dst = append(dst, atoms...)
			}
		}
	}
	return dst
}

func (s *Service) collectActiveABoxFactsForShards(ctx context.Context, refs []reasoning.FragmentRef, maxBlockHeight int64, principal policy.Principal) []string {
	seenShards := make(map[string]bool)
	openOpts := verifierOpenOpts(s, principal)
	isOp := isOperatorPrincipal(principal)
	heightCache := make(map[string]map[int64]int64)
	var facts []string
	for _, ref := range refs {
		if ref.Shard == "" || seenShards[ref.Shard] {
			continue
		}
		seenShards[ref.Shard] = true
		sup := s.CollectSupersededSeqsAtHeight(ref.Shard, maxBlockHeight)
		recs, err := s.db.ListFragments(ref.Shard)
		if err != nil {
			continue
		}
		for _, r := range recs {
			if r.Forgotten || sup[r.Seq] > 0 || !verifyStoredFragmentLeaf(r) || !s.isVisibleAtRequestedHeight(r, maxBlockHeight, heightCache) {
				continue
			}
			if !isOp && !s.authorizeRecallRecord("", principal, "read", r) {
				continue
			}
			if pt, ok := s.openFragmentPlaintext(ctx, r, openOpts); ok {
				facts = appendTextABoxAtoms(facts, s.appendAcceptedEdgeAtoms(r.Shard, r.Seq, string(pt)))
			}
		}
	}
	return facts
}

func (s *Service) collectReceiptRuleTexts(ctx context.Context, rcp *reasoning.Receipt, principal policy.Principal) []string {
	s.mu.RLock()
	base := make([]reasoning.CommittedRule, len(s.committedRules))
	copy(base, s.committedRules)
	s.mu.RUnlock()
	base = filterRulesForPrincipal(s.mergeCitedDomainRules(ctx, rcp.GroundedClaims, base), principal)
	seen := make(map[string]bool, len(base)+len(rcp.Derivations))
	var out []string
	for _, cr := range base {
		if cr.RuleText != "" && !seen[cr.RuleText] {
			seen[cr.RuleText] = true
			out = append(out, cr.RuleText)
		}
	}
	var walk func(st *reasoning.DerivationStep)
	walk = func(st *reasoning.DerivationStep) {
		if st == nil {
			return
		}
		if st.RuleText != "" && !seen[st.RuleText] {
			seen[st.RuleText] = true
			out = append(out, st.RuleText)
		}
		for i := range st.Premises {
			walk(st.Premises[i].Step)
		}
	}
	for i := range rcp.Derivations {
		walk(&rcp.Derivations[i])
	}
	return out
}

func (s *Service) verifyReceiptDerivations(
	ctx context.Context,
	rcp *reasoning.Receipt,
	factPlaintextByRef map[reasoning.FragmentRef]verifiedFactInfo,
	ruleHashesByRef map[reasoning.FragmentRef]map[string]bool,
	maxBlockHeight int64,
	principal policy.Principal,
	out *ReceiptVerification,
) bool {
	factVer := func(ref reasoning.FragmentRef, expectedHDP string, atom string) error {
		return s.verifyDerivationFactAtom(factPlaintextByRef, ref, expectedHDP, atom)
	}
	ruleVer := func(ref *reasoning.FragmentRef, ruleHash string, _ string) error {
		if ref == nil {
			return errors.New("uncommitted rule (missing ruleRef)")
		}
		hset, ok := ruleHashesByRef[*ref]
		if !ok || !hset[ruleHash] {
			return fmt.Errorf("rule hash %s not committed at %s#%d", ruleHash, ref.Shard, ref.Seq)
		}
		return nil
	}
	var negFacts, negRules []string
	negLoaded := false
	negVer := func(positiveAtom string) error {
		if !negLoaded {
			negFacts = s.collectActiveABoxFactsForShards(ctx, rcp.FragmentRefs, maxBlockHeight, principal)
			negRules = s.collectReceiptRuleTexts(ctx, rcp, principal)
			negLoaded = true
		}
		return reasoning.CheckNotEntailed(negFacts, negRules, positiveAtom)
	}
	for i := range rcp.Derivations {
		if dErr := reasoning.VerifyDerivationProofWithNegation(&rcp.Derivations[i], factVer, ruleVer, negVer); dErr != nil {
			out.Verdict = "red"
			out.OK = false
			out.Reason = fmt.Sprintf("derivation proof %d invalid: %v", i, dErr)
			return false
		}
		out.DerivationsVerified++
	}
	return true
}

func (s *Service) verifyReceiptClaimsAndAnswer(
	ctx context.Context,
	rcp *reasoning.Receipt,
	factPlaintextByRef map[reasoning.FragmentRef]verifiedFactInfo,
	principal policy.Principal,
	out *ReceiptVerification,
) bool {
	if len(rcp.GroundedClaims) == 0 || rcp.ZKAttestation != nil {
		return true
	}
	texts := make([]string, len(rcp.GroundedClaims))
	for i, c := range rcp.GroundedClaims {
		texts[i] = c.Text
	}
	if rcp.Answer != strings.Join(texts, " ") {
		out.Verdict = "red"
		out.OK = false
		out.Reason = "receipt answer does not match committed groundedClaims"
		return false
	}
	if out.CitationsMissing > 0 || out.CitationsInvalid > 0 {
		return true
	}
	s.mu.RLock()
	rules := make([]reasoning.CommittedRule, len(s.committedRules))
	copy(rules, s.committedRules)
	s.mu.RUnlock()
	rules = filterRulesForPrincipal(s.mergeCitedDomainRules(ctx, rcp.GroundedClaims, rules), principal)
	rep, err := reasoning.GroundWithProofs(rcp.GroundedClaims, func(ref reasoning.FragmentRef) (bool, string, string) {
		info, ok := factPlaintextByRef[ref]
		if !ok {
			return false, "", ""
		}
		return true, s.appendAcceptedEdgeAtoms(ref.Shard, ref.Seq, info.text), info.hdp
	}, "remove", rules)
	if err != nil || len(rep.Kept) != len(rcp.GroundedClaims) {
		out.Verdict = "red"
		out.OK = false
		out.Reason = "receipt claims failed re-grounding against verified cited fragments"
		return false
	}
	return true
}

// VerifyReceipt validates a nektarr1.* token or 64-hex hash at current consensus tip (failing closed if
// any cited fragment was superseded, contradicted, retracted, or failed SPV verification per Paper §§8, 15).
func (s *Service) verifyReceiptShardTransitions(rcp *reasoning.Receipt, out *ReceiptVerification) bool {
	if s == nil || s.db == nil || rcp == nil {
		return true
	}
	seenShards := make(map[string]bool)
	for _, ref := range rcp.FragmentRefs {
		if ref.Shard == "" || IsSystemShard(ref.Shard) || seenShards[ref.Shard] {
			continue
		}
		seenShards[ref.Shard] = true
		rows, err := s.db.ListAllTransitions(ref.Shard)
		if err != nil || len(rows) == 0 {
			continue
		}
		records := make([]core.TransitionRecord, 0, len(rows))
		for _, r := range rows {
			dec, dErr := core.DecodeTransitionCBOR(r.BodyCBOR)
			if dErr != nil {
				out.Verdict = "red"
				out.OK = false
				out.Reason = fmt.Sprintf("corrupt transition CBOR in shard %s#%d: %v", ref.Shard, r.Seq, dErr)
				return false
			}
			records = append(records, dec)
		}
		if _, err := core.VerifyTransitionChain(core.Zero32Bytes(), records); err != nil {
			out.Verdict = "red"
			out.OK = false
			out.Reason = fmt.Sprintf("shard %s automaton transition chain invalid: %v", ref.Shard, err)
			return false
		}
	}
	return true
}

func (s *Service) VerifyReceipt(ctx context.Context, tokenOrHash string) (*ReceiptVerification, error) {
	return s.VerifyReceiptAtHeight(ctx, tokenOrHash, 0)
}

// VerifyReceiptAtHeight validates a nektarr1.* token or 64-hex hash against consensus state up to
// maxBlockHeight (when maxBlockHeight > 0, revisions anchored strictly above maxBlockHeight do not invalidate historical validity).
func (s *Service) VerifyReceiptAtHeight(ctx context.Context, tokenOrHash string, maxBlockHeight int64) (*ReceiptVerification, error) {
	return s.VerifyReceiptAuthorized(ctx, tokenOrHash, maxBlockHeight, ownerPrincipal())
}

// VerifyReceiptAuthorized validates a nektarr1.* token or 64-hex hash while strictly enforcing
// the caller's clearance level and Cedar read policy on the receipt, ontology rules, citations, and ABox negation facts.
func (s *Service) VerifyReceiptAuthorized(
	ctx context.Context,
	tokenOrHash string,
	maxBlockHeight int64,
	principal policy.Principal,
) (*ReceiptVerification, error) {
	if principal.ID == "" {
		principal = policy.Principal{Type: "Agent", ID: "verifier", Level: 0}
	}
	rec, rcp, out := s.loadAndCheckReceiptEnvelopeForPrincipal(ctx, tokenOrHash, principal)
	if rec == nil || rcp == nil {
		return out, nil
	}
	out.HistoricalMaxHeight = maxBlockHeight
	if rec.ShardSeq > 0 {
		if _, rvr, _, rpErr := s.proveWithMemo(ctx, ReceiptsShard, rec.ShardSeq, ownerPrincipal(), nil); rpErr == nil && rvr != nil && rvr.OK && rvr.Settled {
			out.ReceiptAnchored = true
		}
	}
	if !s.verifyReceiptPolicyCommitment(ctx, rcp, out) {
		return out, nil
	}
	ruleHashesByRef, ok := s.verifyReceiptOntologyRules(ctx, rcp, maxBlockHeight, principal, out)
	if !ok {
		return out, nil
	}
	if !s.verifyReceiptZKAttestation(ctx, rcp, out) {
		return out, nil
	}
	if !s.verifyReceiptBoxExecutions(rcp, out) {
		return out, nil
	}
	factPlaintextByRef := s.verifyReceiptCitationsAtHeight(ctx, rcp, maxBlockHeight, principal, out)
	if !s.verifyReceiptShardTransitions(rcp, out) {
		return out, nil
	}
	if !s.verifyReceiptDerivations(ctx, rcp, factPlaintextByRef, ruleHashesByRef, maxBlockHeight, principal, out) {
		return out, nil
	}
	if !s.verifyReceiptClaimsAndAnswer(ctx, rcp, factPlaintextByRef, principal, out) {
		return out, nil
	}
	finalizeReceiptVerificationVerdict(rcp, out)
	return out, nil
}

func finalizeReceiptVerificationVerdict(rcp *reasoning.Receipt, out *ReceiptVerification) {
	switch {
	case out.CitationsInvalid > 0:
		out.Verdict = "red"
		out.OK = false
		out.Reason = fmt.Sprintf("%d cited fragment(s) failed cryptographic SPV proof verification", out.CitationsInvalid)
	case out.CitationsMissing > 0:
		out.Verdict = "red"
		out.OK = false
		out.Reason = fmt.Sprintf("%d cited fragment(s) missing, forgotten, or not yet anchored at requested height", out.CitationsMissing)
	case out.CitationsContradicted > 0:
		out.Verdict = "red"
		out.OK = false
		out.Reason = fmt.Sprintf("%d cited fragment(s) have unresolved contradictions (§15)", out.CitationsContradicted)
	case out.CitationsSuperseded > 0:
		out.Verdict = "red"
		out.OK = false
		out.Reason = fmt.Sprintf("%d cited fragment(s) were superseded by a newer revision (§8/§15); use VerifyReceiptAtHeight for historical state", out.CitationsSuperseded)
	case out.CitationsUnavailable > 0:
		out.Verdict = "amber"
		out.OK = true
		out.Reason = fmt.Sprintf("header tracker unavailable while verifying %d cited fragment(s); retryable", out.CitationsUnavailable)
	case out.ZKVerified && out.CitationsChecked == 0:
		out.Verdict = "green"
		out.OK = true
		out.Reason = fmt.Sprintf("ZK private receipt verified (%s, %s)", out.ZKCircuitID, out.ZKTier)
	case rcp.GroundingTier == "quote-synthesis":
		out.Verdict = "amber"
		out.OK = true
		out.Reason = "receipt uses lexical quote synthesis without formal Mangle derivation or full verbatim span containment (§18)"
	case (len(rcp.RuleRefs) > 0 || len(rcp.Derivations) > 0) && !out.OntologyAnchored:
		out.Verdict = "amber"
		out.OK = true
		out.Reason = "cited fragments verified, but one or more cited ontology rules are not yet anchored on-chain"
	case out.CitationsChecked > 0 && out.CitationsMined == out.CitationsChecked:
		out.Verdict = "green"
		out.OK = true
		out.Reason = "all cited fragments SPV-verified against mined anchors"
	default:
		out.Verdict = "amber"
		out.OK = true
		out.Reason = "receipt valid locally; one or more cited fragments are not yet mined"
	}
}

// OnRevision traverses the full unbounded transitive cross-shard AORG descendant closure of (shard, seq)
// via SQLite aorg_edges, reconciles any invalidated receipts by appending signed withdrawal vertices into
// __receipts__, and returns all citing receipt hashes in the affected subgraph.
func (s *Service) OnRevision(ctx context.Context, shard string, seq int64) ([]string, error) {
	type coord struct {
		shard string
		seq   int64
	}
	startKey := fmt.Sprintf("%s#%d", shard, seq)
	visited := map[string]bool{startKey: true}
	queue := []coord{{shard: shard, seq: seq}}
	seenReceipts := make(map[string]bool)
	var out []string

	for len(queue) > 0 {
		cur := queue[0]
		queue = queue[1:]
		rcps, err := s.db.CitingReceipts(cur.shard, cur.seq)
		if err != nil && cur.shard == shard && cur.seq == seq {
			return nil, err
		}
		for _, rh := range rcps {
			if !seenReceipts[rh] {
				seenReceipts[rh] = true
				out = append(out, rh)
			}
		}
		var curHDP string
		if f, fErr := s.db.GetFragment(cur.shard, cur.seq); fErr == nil {
			curHDP = f.HDP
		}
		if children, cErr := s.db.ListAORGChildren(cur.shard, cur.seq, curHDP); cErr == nil {
			for _, ch := range children {
				if IsSystemShard(ch.FromShard) {
					continue
				}
				k := fmt.Sprintf("%s#%d", ch.FromShard, ch.FromSeq)
				if !visited[k] {
					visited[k] = true
					queue = append(queue, coord{shard: ch.FromShard, seq: ch.FromSeq})
				}
			}
		}
	}
	if ctx != nil && len(out) > 0 {
		s.reconcileImpactedReceipts(ctx, shard, seq, out)
	}
	return out, nil
}

// ReconcileRevisedReceipts walks the full OnRevision closure for (shard, seq) and commits signed
// receipt:withdrawal vertices in __receipts__ for every receipt whose claims no longer ground at tip.
func (s *Service) ReconcileRevisedReceipts(ctx context.Context, shard string, seq int64) ([]string, error) { //nolint:contextcheck // defensive nil-ctx fallback
	if ctx == nil {
		ctx = context.Background()
	}
	return s.OnRevision(ctx, shard, seq)
}

func (s *Service) reconcileImpactedReceipts(ctx context.Context, shard string, seq int64, receiptHashes []string) {
	if s == nil || s.db == nil || s.port == nil {
		return
	}
	now := time.Now().Unix()
	authorPub := s.commitAuthorPubHex(ctx)
	for _, rh := range receiptHashes {
		kvKey := "rcpt_withdrawn:" + strings.ToLower(strings.TrimSpace(rh))
		var already bool
		if okKV, _ := s.db.GetJSON(kvKey, &already); okKV && already {
			continue
		}
		vr, err := s.VerifyReceipt(ctx, rh)
		if err != nil || vr == nil || vr.OK {
			continue
		}
		bodyJSON, bErr := core.CanonicalJSON(map[string]any{
			"kind":         "receipt_withdrawal",
			"receiptHash":  rh,
			"triggerShard": shard,
			"triggerSeq":   seq,
			"reason":       vr.Reason,
			"timestamp":    now,
		})
		if bErr != nil {
			continue
		}
		prov := core.Provenance{
			Source:      "receipt_withdrawal",
			Time:        now,
			ModelID:     s.modelID.Provider + "/" + s.modelID.Release,
			SignerPub:   authorPub,
			SignerEpoch: s.SignerEpochForPub(authorPub),
		}
		sigBytes, sErr := s.port.SignDigest(ctx, core.ProvenanceDigest(bodyJSON, prov))
		if sErr != nil {
			continue
		}
		prov.Signature = sigBytes
		provBytes := core.SerializeProvenance(prov)
		hdp := core.ComputeHDPV2(bodyJSON, prov)
		hdpHex := core.ToHex(hdp)
		mpe, mErr := buildCommittedFragmentMPE(fragmentMPESpec{
			shard:       ReceiptsShard,
			hdpHex:      hdpHex,
			prov:        prov,
			level:       0,
			class:       "receipt:withdrawal",
			dataHashHex: core.ToHex(core.SHA256(bodyJSON)),
		})
		if mErr != nil || mpe == nil {
			continue
		}
		leaf := core.ComputeLeaf(core.Fragment{
			Data:       bodyJSON,
			Provenance: prov,
			HDP:        hdp,
			MPERoot:    mpe.Root,
		})
		if _, _, aErr := s.db.AppendFragment(store.FragmentRecord{
			Shard:      ReceiptsShard,
			HDP:        hdpHex,
			Leaf:       core.ToHex(leaf),
			MPERoot:    mpe.RootHex,
			Data:       bodyJSON,
			Provenance: provBytes,
			Class:      "receipt:withdrawal",
			Public:     true,
			BatchN:     -1,
			LeafIndex:  -1,
			CreatedAt:  now,
		}); aErr == nil {
			_ = s.db.SetJSON(kvKey, true)
			s.notifyRemember(ReceiptsShard)
		}
	}
}
