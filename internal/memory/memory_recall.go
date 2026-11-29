package memory

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"github.com/kryptokrates/nektar/internal/bstack"
	"github.com/kryptokrates/nektar/internal/codeindex"
	"github.com/kryptokrates/nektar/internal/contracts"
	"github.com/kryptokrates/nektar/internal/core"
	"github.com/kryptokrates/nektar/internal/lattice"
	"github.com/kryptokrates/nektar/internal/memrepo"
	"github.com/kryptokrates/nektar/internal/nmu"
	"github.com/kryptokrates/nektar/internal/policy"
	"github.com/kryptokrates/nektar/internal/semantic"
	"github.com/kryptokrates/nektar/internal/store"
)

// RecallInput specifies a shard/repo recall query (omit Shard/Repo to search across all non-system repos).
// Optionally pass Branch or AtCommit (commit hash/prefix or tag name) for epistemic time-travel recall,
// or Clearance for strict offline CLKA cryptographic lattice decryption.
type RecallInput struct {
	Memory              string             `json:"memory,omitempty"`   // canonical memory name
	Shard               string             `json:"shard,omitempty"`    // backward-compatible alias for Memory
	Repo                string             `json:"repo,omitempty"`     // backward-compatible alias for Memory
	Branch              string             `json:"branch,omitempty"`   // optional branch (defaults to main)
	AtCommit            string             `json:"atCommit,omitempty"` // optional historical commit SHA/prefix or tag for time-travel recall
	Query               string             `json:"query,omitempty"`
	Principal           policy.Principal   `json:"principal"`
	Clearance           *lattice.Clearance `json:"clearance,omitempty"`
	CallerPub           string             `json:"callerPub,omitempty"`
	Action              string             `json:"-"` // internal Cedar action ("read" default, or "disclose")
	DisallowBorg        bool               `json:"-"` // internal: when true, Borg-encrypted fragments are skipped
	DisallowPrivate     bool               `json:"-"` // internal: when true, CLKA-encrypted fragments are skipped
	IncludeSuperseded   bool               `json:"includeSuperseded,omitempty"`
	VerifySPV           bool               `json:"verifySpv,omitempty"`
	Limit               int                `json:"limit,omitempty"`
	Rerank              *bool              `json:"rerank,omitempty"`              // nil = node default (auto), true/false = explicit override
	RerankTimeout       time.Duration      `json:"-"`                             // internal Stage-2 kev-0.8b latency cap (e.g. 250ms on L0 proxy)
	AllowMarketFallback bool               `json:"allowMarketFallback,omitempty"` // opt-in per_query 402 fallback on local recall miss
	MaxFallbackSats     uint64             `json:"maxFallbackSats,omitempty"`     // optional satoshi cap for per_query fallback
}

// RecalledFragment is one authorized, decrypted, optionally SPV-verified fragment.
type RecalledFragment struct {
	Shard            string                   `json:"shard"`
	Seq              int64                    `json:"seq"`
	Path             string                   `json:"path,omitempty"`
	CommitHash       string                   `json:"commitHash,omitempty"`
	TransitionHash   string                   `json:"transitionHash,omitempty"`
	Text             string                   `json:"text"`
	HDP              string                   `json:"hdp"`
	Leaf             string                   `json:"leaf"`
	Level            int                      `json:"level"`
	Class            string                   `json:"class"`
	Public           bool                     `json:"public,omitempty"`
	LatticeEpoch     uint64                   `json:"latticeEpoch,omitempty"`
	BorgGroup        string                   `json:"borgGroup,omitempty"`
	BorgEpoch        int64                    `json:"borgEpoch,omitempty"`
	Modality         *core.Modality           `json:"modality,omitempty"`
	Refines          []core.RefinementEdge    `json:"refines,omitempty"`
	CodePins         []core.CodePinRef        `json:"codePins,omitempty"`
	WorkingTreeDrift []codeindex.DriftWarning `json:"workingTreeDrift,omitempty"`
	AnchorTxID       string                   `json:"anchorTxid,omitempty"`
	AnchorState      string                   `json:"anchorState,omitempty"`
	Tainted          bool                     `json:"tainted,omitempty"`
	Distilled        bool                     `json:"distilled,omitempty"`
	OntologyID       string                   `json:"ontologyId,omitempty"`
	NMU              *nmu.Spec                `json:"nmu,omitempty"`
	GradeMismatch    bool                     `json:"gradeMismatch,omitempty"`
	Score            float64                  `json:"score,omitempty"`
	MatchMode        string                   `json:"matchMode,omitempty"`
	SPV              *contracts.VerifyResult  `json:"spv,omitempty"`
	CreatedAt        int64                    `json:"createdAt"`
}

type openPlaintextOpts struct {
	principal       policy.Principal
	callerPub       string
	clearance       *lattice.Clearance
	disallowBorg    bool
	disallowPrivate bool
}

func (s *Service) openLatticeEnvelope(ctx context.Context, env *lattice.SealedEnvelope, opts openPlaintextOpts) ([]byte, error) {
	switch {
	case opts.clearance != nil:
		var man *lattice.Manifest
		if s.lattice != nil {
			man, _ = s.lattice.BuildManifest(ctx, env.Shard, env.Epoch)
		}
		return lattice.OpenWithClearance(env, opts.clearance, man)
	case s.lattice != nil:
		return s.lattice.OpenFragmentForPrincipal(ctx, env, int(opts.principal.Level))
	default:
		return nil, fmt.Errorf("memory: lattice manager unavailable")
	}
}

func verifyContentSHA256(data []byte, wantHex string) bool {
	if wantHex == "" {
		return true
	}
	sum := sha256.Sum256(data)
	return strings.EqualFold(hex.EncodeToString(sum[:]), wantHex)
}

// openFragmentPlaintext decrypts a Borg- or CLKA-encrypted fragment (or returns public plaintext)
// and cryptographically verifies core.VerifyHDP(plaintext, r.Provenance, hdpBytes). Fails closed on any error.
func (s *Service) openFragmentPlaintext(ctx context.Context, r store.FragmentRecord, opts openPlaintextOpts) ([]byte, bool) {
	if r.Forgotten {
		return nil, false
	}
	hdpBytes, hErr := hex.DecodeString(strings.TrimSpace(r.HDP))
	if hErr != nil || len(hdpBytes) != 32 {
		return nil, false
	}
	var plaintext []byte
	switch {
	case r.BorgGroup != "":
		if opts.disallowBorg || opts.callerPub == "" || len(r.KeyedMeta) == 0 {
			return nil, false
		}
		var env bstack.SealedEnvelope
		if err := json.Unmarshal(r.KeyedMeta, &env); err != nil {
			return nil, false
		}
		epochSym, err := s.groups.EpochKey(r.BorgGroup, opts.callerPub, r.BorgEpoch)
		if err != nil {
			return nil, false
		}
		opened, err := bstack.OpenWithEpoch(&env, epochSym)
		core.Zero32Array(&epochSym)
		if err != nil {
			return nil, false
		}
		plaintext = opened
	case r.LatticeEpoch > 0:
		if opts.disallowPrivate || len(r.KeyedMeta) == 0 {
			return nil, false
		}
		var env lattice.SealedEnvelope
		if err := json.Unmarshal(r.KeyedMeta, &env); err != nil {
			return nil, false
		}
		opened, err := s.openLatticeEnvelope(ctx, &env, opts)
		if err != nil {
			return nil, false
		}
		plaintext = opened
	default:
		plaintext = r.Data
	}

	if len(r.Provenance) > 0 && !core.VerifyHDP(plaintext, r.Provenance, hdpBytes) {
		return nil, false
	}
	return plaintext, true
}

// OpenBlobAuthorized ephemerally decrypts an authorized CLKA BlobObject (or returns public blob bytes)
// for principal while never persisting plaintext to disk/SQLite/CHIRP. BorgGroup secrets require explicit group access.
func (s *Service) OpenBlobAuthorized(ctx context.Context, b memrepo.BlobObject, principal policy.Principal, disallowBorg bool) ([]byte, bool) {
	if principal.ID == "" {
		principal = ownerPrincipal()
	}
	return s.openBlobPlaintext(ctx, b, openPlaintextOpts{
		principal:    principal,
		disallowBorg: disallowBorg,
	})
}

func (s *Service) openUnencryptedBlob(b memrepo.BlobObject) ([]byte, bool) {
	if len(b.Inline) > 0 {
		if !verifyContentSHA256(b.Inline, b.ContentSHA256) {
			return nil, false
		}
		return b.Inline, true
	}
	if b.ChirpURL == "" || s.objects == nil {
		return nil, false
	}
	resolved, rErr := bstack.ResolveChirp(s.objects, b.ChirpURL)
	if rErr != nil || !verifyContentSHA256(resolved, b.ContentSHA256) {
		return nil, false
	}
	return resolved, true
}

func (s *Service) openEncryptedBlob(ctx context.Context, b memrepo.BlobObject, opts openPlaintextOpts) ([]byte, bool) {
	if len(b.KeyedMeta) == 0 {
		return nil, false
	}
	switch {
	case b.BorgGroup != "":
		if opts.disallowBorg || opts.callerPub == "" {
			return nil, false
		}
		var env bstack.SealedEnvelope
		if jErr := json.Unmarshal(b.KeyedMeta, &env); jErr != nil || env.GroupID != b.BorgGroup || env.Epoch != b.BorgEpoch {
			return nil, false
		}
		epochSym, kErr := s.groups.EpochKey(b.BorgGroup, opts.callerPub, b.BorgEpoch)
		if kErr != nil {
			return nil, false
		}
		opened, oErr := bstack.OpenWithEpoch(&env, epochSym)
		core.Zero32Array(&epochSym)
		return opened, oErr == nil
	case b.LatticeEpoch > 0:
		if opts.disallowPrivate {
			return nil, false
		}
		var env lattice.SealedEnvelope
		if jErr := json.Unmarshal(b.KeyedMeta, &env); jErr != nil || env.Epoch != b.LatticeEpoch {
			return nil, false
		}
		opened, oErr := s.openLatticeEnvelope(ctx, &env, opts)
		return opened, oErr == nil
	default:
		return nil, false
	}
}

// openBlobPlaintext decrypts an encrypted BlobObject (BorgGroup or CLKA) ephemerally in memory
// and verifies ContentSHA256. Never writes plaintext to disk/SQLite/CHIRP.
func (s *Service) openBlobPlaintext(ctx context.Context, b memrepo.BlobObject, opts openPlaintextOpts) ([]byte, bool) {
	if b.Forgotten {
		return nil, false
	}
	if !b.Encrypted {
		return s.openUnencryptedBlob(b)
	}
	opened, ok := s.openEncryptedBlob(ctx, b, opts)
	if !ok || !verifyContentSHA256(opened, b.ContentSHA256) {
		return nil, false
	}
	return opened, true
}

type recallBatchKey struct {
	shard string
	n     int64
}

type recallBuildState struct {
	nmuMap        map[int64]store.FragmentNMUMeta
	anchorSettled map[int64]bool
	verifySPV     bool
	spvMemos      map[recallBatchKey]*contracts.AnchorBatchMemo
}

func (s *Service) buildRecalledFragment(ctx context.Context, r store.FragmentRecord, text string, st *recallBuildState) RecalledFragment {
	var mod *core.Modality
	var refines []core.RefinementEdge
	var codePins []core.CodePinRef
	if len(r.Provenance) > 0 {
		if prov, pErr := core.ParseProvenance(r.Provenance); pErr == nil {
			mod = prov.Modality
			refines = prov.Refines
			codePins = prov.CodePins
		}
	}
	item := RecalledFragment{
		Shard:            r.Shard,
		Seq:              r.Seq,
		Path:             r.Path,
		CommitHash:       r.CommitHash,
		TransitionHash:   r.TransitionHash,
		Text:             text,
		HDP:              r.HDP,
		Leaf:             r.Leaf,
		Level:            r.Level,
		Class:            r.Class,
		Public:           r.Public,
		LatticeEpoch:     r.LatticeEpoch,
		BorgGroup:        r.BorgGroup,
		BorgEpoch:        r.BorgEpoch,
		Modality:         mod,
		Refines:          refines,
		CodePins:         codePins,
		WorkingTreeDrift: s.WorkingTreeDrift(r.Shard, r.Seq),
		AnchorTxID:       r.AnchorTxID,
		Tainted:          r.Tainted,
		Distilled:        r.Distilled,
		OntologyID:       r.OntologyID,
		CreatedAt:        r.CreatedAt,
	}
	if nm, hasNMU := st.nmuMap[r.Seq]; hasNMU {
		item.NMU = &nmu.Spec{
			Version:        nmu.SpecVersion,
			Grade:          nmu.Grade(nm.Grade),
			UnitCount:      nm.UnitCount,
			FreshnessClass: nmu.FreshnessClass(nm.FreshnessClass),
			ValidUntilUnix: nm.ValidUntilUnix,
			SubjectVersion: nm.SubjectVersion,
			UsageRights:    nmu.EffectiveRights(nmu.UsageRights(nm.UsageRights)),
			AdvisoryNote:   nmu.AdvisoryNMUNote,
		}
		item.GradeMismatch = nm.GradeMismatch
	}
	switch {
	case r.BatchN < 0:
		item.AnchorState = "unanchored"
	case st.anchorSettled[r.BatchN]:
		item.AnchorState = "mined"
	default:
		item.AnchorState = "broadcast"
	}
	if st.verifySPV && r.BatchN >= 0 {
		bk := recallBatchKey{shard: r.Shard, n: r.BatchN}
		_, vr, nextMemo, pErr := s.proveWithMemo(ctx, r.Shard, r.Seq, policy.Principal{Type: "Agent", ID: "owner", Level: 100}, st.spvMemos[bk])
		if nextMemo != nil {
			st.spvMemos[bk] = nextMemo
		}
		if pErr == nil && vr != nil {
			item.SPV = vr
			if vr.AnchorState != "" {
				item.AnchorState = vr.AnchorState
			}
		}
	}
	return item
}

func (s *Service) loadRecallIndex(shard, query string) (ftsRank map[int64]int, anchorSettled map[int64]bool, nmuMap map[int64]store.FragmentNMUMeta) {
	if strings.TrimSpace(query) != "" {
		if hits, err := s.db.SearchFTS(shard, query, 200); err == nil && len(hits) > 0 {
			ftsRank = make(map[int64]int, len(hits))
			for idx, h := range hits {
				ftsRank[h.Seq] = idx
			}
		}
	}
	anchorSettled = make(map[int64]bool)
	if shardAnchors, aErr := s.db.ListAnchorSummaries(shard); aErr == nil {
		for _, a := range shardAnchors {
			anchorSettled[a.N] = a.Settled
		}
	}
	nmuMap, _ = s.db.ListFragmentNMUMeta(shard)
	return ftsRank, anchorSettled, nmuMap
}

func (s *Service) normalizeRecallDefaults(in *RecallInput) (policy.Principal, string, string) {
	if in.Shard == "" && strings.TrimSpace(in.Memory) != "" {
		in.Shard = strings.TrimSpace(in.Memory)
	}
	if in.Shard == "" && strings.TrimSpace(in.Repo) != "" {
		in.Shard = strings.TrimSpace(in.Repo)
	}
	if in.Shard == "" {
		in.Shard = "default"
	}
	principal := in.Principal
	if principal.ID == "" {
		principal = policy.Principal{Type: "Agent", ID: "owner", Level: 100}
	}
	action := strings.TrimSpace(in.Action)
	if action == "" {
		action = "read"
	}
	callerPub := in.CallerPub
	if callerPub == "" && !in.DisallowBorg {
		callerPub = s.port.IdentityPubHex()
	}
	return principal, action, callerPub
}

// Recall returns active, Cedar-authorized, CLKA/Borg-decrypted fragments from shard/repo.
// When AtCommit (or a non-main Branch) is specified, performs epistemic time-travel recall
// against the exact immutable TreeObject at that commit/branch.
func (s *Service) Recall(ctx context.Context, in RecallInput) ([]RecalledFragment, error) {
	s.TouchActivity()
	principal, action, callerPub := s.normalizeRecallDefaults(&in)
	if err := ValidateShardName(in.Shard, false); err != nil {
		return nil, err
	}
	if strings.TrimSpace(in.AtCommit) != "" || (strings.TrimSpace(in.Branch) != "" && strings.TrimSpace(in.Branch) != "main") {
		return s.recallAtCommit(ctx, in)
	}

	records, err := s.db.ListFragments(in.Shard)
	if err != nil {
		return nil, err
	}
	superseded := s.CollectSupersededSeqs(in.Shard)

	s.mu.RLock()
	polText := s.policyText
	s.mu.RUnlock()

	qLower := strings.ToLower(strings.TrimSpace(in.Query))
	ftsRank, anchorSettled, nmuMap := s.loadRecallIndex(in.Shard, in.Query)
	buildState := &recallBuildState{
		nmuMap:        nmuMap,
		anchorSettled: anchorSettled,
		verifySPV:     in.VerifySPV,
		spvMemos:      make(map[recallBatchKey]*contracts.AnchorBatchMemo),
	}
	openOpts := openPlaintextOpts{
		principal:       principal,
		callerPub:       callerPub,
		clearance:       in.Clearance,
		disallowBorg:    in.DisallowBorg,
		disallowPrivate: in.DisallowPrivate,
	}

	if qLower != "" {
		return s.recallHybridQuery(ctx, in, recallQueryCtx{
			principal:  principal,
			action:     action,
			polText:    polText,
			qLower:     qLower,
			records:    records,
			superseded: superseded,
			ftsRank:    ftsRank,
			buildState: buildState,
			openOpts:   openOpts,
		}), nil
	}

	var out []RecalledFragment
	for _, r := range records {
		if r.Forgotten || (!in.IncludeSuperseded && superseded[r.Seq] > 0) {
			continue
		}
		if !s.authorizeRecallRecord(polText, principal, action, r) {
			continue
		}
		plaintext, ok := s.openFragmentPlaintext(ctx, r, openOpts)
		if !ok {
			continue
		}
		out = append(out, s.buildRecalledFragment(ctx, r, string(plaintext), buildState))
		if in.Limit > 0 && len(out) >= in.Limit {
			break
		}
	}
	return out, nil
}

type recallQueryCtx struct {
	principal  policy.Principal
	action     string
	polText    string
	qLower     string
	records    []store.FragmentRecord
	superseded map[int64]int64
	ftsRank    map[int64]int
	buildState *recallBuildState
	openOpts   openPlaintextOpts
}

type authorizedRecallRecord struct {
	rec  store.FragmentRecord
	text string
}

func (s *Service) authorizeRecallRecord(polText string, principal policy.Principal, action string, r store.FragmentRecord) bool {
	dec, err := policy.Authorize(polText, principal, action, policy.Resource{
		Type:  "Fragment",
		ID:    fmt.Sprintf("%s#%d", r.Shard, r.Seq),
		Level: int64(r.Level),
		Shard: r.Shard,
		Class: r.Class,
	})
	return err == nil && dec.Allow
}

type hybridCandidateSet struct {
	authorized   map[semantic.VectorKey]authorizedRecallRecord
	keywordRanks map[semantic.VectorKey]int
	authVecRank  map[semantic.VectorKey]int
}

func (s *Service) collectAuthorizedRecallCandidates(
	ctx context.Context,
	in RecallInput,
	qctx recallQueryCtx,
	rawVecRank map[semantic.VectorKey]int,
) hybridCandidateSet {
	cs := hybridCandidateSet{
		authorized:   make(map[semantic.VectorKey]authorizedRecallRecord),
		keywordRanks: make(map[semantic.VectorKey]int),
		authVecRank:  make(map[semantic.VectorKey]int),
	}
	var privateDocs []semantic.TextDoc
	var substringHits []semantic.VectorKey

	for _, r := range qctx.records {
		if r.Forgotten || (!in.IncludeSuperseded && qctx.superseded[r.Seq] > 0) {
			continue
		}
		if !s.authorizeRecallRecord(qctx.polText, qctx.principal, qctx.action, r) {
			continue
		}
		plaintext, ok := s.openFragmentPlaintext(ctx, r, qctx.openOpts)
		if !ok {
			continue
		}
		text := string(plaintext)
		vk := semantic.VectorKey{Shard: r.Shard, Seq: r.Seq}
		cs.authorized[vk] = authorizedRecallRecord{rec: r, text: text}

		if rank, hit := qctx.ftsRank[r.Seq]; hit {
			cs.keywordRanks[vk] = rank
		}
		if r.LatticeEpoch > 0 || r.BorgGroup != "" {
			privateDocs = append(privateDocs, semantic.TextDoc{Key: vk, Text: text})
		}
		if strings.Contains(strings.ToLower(text), qctx.qLower) {
			substringHits = append(substringHits, vk)
		}
		if rank, hit := rawVecRank[vk]; hit {
			cs.authVecRank[vk] = rank
		}
	}
	mergePrivateAndSubstringRanks(in.Query, privateDocs, substringHits, cs.keywordRanks)
	return cs
}

func mergePrivateAndSubstringRanks(query string, privateDocs []semantic.TextDoc, substringHits []semantic.VectorKey, keywordRanks map[semantic.VectorKey]int) {
	if len(privateDocs) > 0 {
		for vk, rank := range semantic.ScoreInMemoryBM25(query, privateDocs) {
			if prev, exists := keywordRanks[vk]; !exists || rank < prev {
				keywordRanks[vk] = rank
			}
		}
	}
	subRank := len(keywordRanks)
	for _, vk := range substringHits {
		if _, exists := keywordRanks[vk]; !exists {
			keywordRanks[vk] = subRank
			subRank++
		}
	}
}

func (s *Service) recallHybridQuery(ctx context.Context, in RecallInput, qctx recallQueryCtx) []RecalledFragment {
	maxLevel := int(qctx.principal.Level)
	if in.Clearance != nil && in.Clearance.MaxLevel < maxLevel {
		maxLevel = in.Clearance.MaxLevel
	}
	var rawVecRank map[semantic.VectorKey]int
	if qVec, ok := s.embedRecallQuery(ctx, in.Query); ok {
		rawVecRank = s.searchShardVectors(in.Shard, maxLevel, qVec, max(100, in.Limit*4))
	}

	cs := s.collectAuthorizedRecallCandidates(ctx, in, qctx, rawVecRank)
	fused := semantic.FuseRRF(cs.keywordRanks, cs.authVecRank, semantic.DefaultRRFK)
	if len(fused) == 0 {
		return nil
	}

	items := s.buildHybridRecalledItems(ctx, in, fused, cs.authorized, qctx.buildState)
	items = s.rerankRecallItems(ctx, in, items)
	if in.Limit > 0 && len(items) > in.Limit {
		items = items[:in.Limit]
	}
	if in.VerifySPV {
		s.attachRecallSPV(ctx, items, cs.authorized, qctx.buildState)
	}
	return items
}

func (s *Service) buildHybridRecalledItems(
	ctx context.Context,
	in RecallInput,
	fused []semantic.ScoredKey,
	authorized map[semantic.VectorKey]authorizedRecallRecord,
	buildState *recallBuildState,
) []RecalledFragment {
	// Defer SPV verification until after Stage-2 reranking and Limit truncation.
	noSPVState := *buildState
	noSPVState.verifySPV = false
	candCap := len(fused)
	if in.Limit > 0 {
		candCap = min(len(fused), max(12, in.Limit*3))
	}
	items := make([]RecalledFragment, 0, candCap)
	for i := 0; i < candCap; i++ {
		sk := fused[i]
		ar, ok := authorized[sk.Key]
		if !ok {
			continue
		}
		it := s.buildRecalledFragment(ctx, ar.rec, ar.text, &noSPVState)
		it.Score = sk.Score
		it.MatchMode = matchModeForScoredKey(sk)
		items = append(items, it)
	}
	return items
}

func matchModeForScoredKey(sk semantic.ScoredKey) string {
	switch {
	case sk.HasKeyword && sk.HasVector:
		return "hybrid"
	case sk.HasVector:
		return "semantic"
	default:
		return "keyword"
	}
}

func (s *Service) attachRecallSPV(
	ctx context.Context,
	items []RecalledFragment,
	authorized map[semantic.VectorKey]authorizedRecallRecord,
	st *recallBuildState,
) {
	for i := range items {
		vk := semantic.VectorKey{Shard: items[i].Shard, Seq: items[i].Seq}
		ar, ok := authorized[vk]
		if !ok || ar.rec.BatchN < 0 {
			continue
		}
		bk := recallBatchKey{shard: ar.rec.Shard, n: ar.rec.BatchN}
		_, vr, nextMemo, pErr := s.proveWithMemo(ctx, ar.rec.Shard, ar.rec.Seq, policy.Principal{Type: "Agent", ID: "owner", Level: 100}, st.spvMemos[bk])
		if nextMemo != nil {
			st.spvMemos[bk] = nextMemo
		}
		if pErr == nil && vr != nil {
			items[i].SPV = vr
			if vr.AnchorState != "" {
				items[i].AnchorState = vr.AnchorState
			}
		}
	}
}

// Prove constructs a self-contained ProofBundle for (shard, seq) and runs full offline SPV verification.
func (s *Service) Prove(ctx context.Context, shard string, seq int64) (*contracts.ProofBundle, *contracts.VerifyResult, error) {
	return s.ProveAuthorized(ctx, shard, seq, policy.Principal{Type: "Agent", ID: "owner", Level: 100})
}

// ProveAuthorized enforces Cedar read authorization before constructing a ProofBundle for (shard, seq).
func (s *Service) ProveAuthorized(ctx context.Context, shard string, seq int64, principal policy.Principal) (*contracts.ProofBundle, *contracts.VerifyResult, error) {
	bundle, vr, _, err := s.proveWithMemo(ctx, shard, seq, principal, nil)
	return bundle, vr, err
}

func (s *Service) proveWithMemo(ctx context.Context, shard string, seq int64, principal policy.Principal, memo *contracts.AnchorBatchMemo) (*contracts.ProofBundle, *contracts.VerifyResult, *contracts.AnchorBatchMemo, error) {
	if err := ValidateShardName(shard, true); err != nil {
		return nil, nil, memo, err
	}
	rec, err := s.db.GetFragment(shard, seq)
	if err != nil {
		return nil, nil, memo, err
	}
	if principal.ID == "" {
		principal = policy.Principal{Type: "Agent", ID: "owner", Level: 100}
	}
	if dec, aErr := s.AuthorizeAction(principal, "read", policy.Resource{
		Type:  "Fragment",
		ID:    fmt.Sprintf("%s#%d", rec.Shard, rec.Seq),
		Level: int64(rec.Level),
		Shard: rec.Shard,
		Class: rec.Class,
	}); aErr != nil || !dec.Allow {
		if aErr != nil {
			return nil, nil, memo, fmt.Errorf("memory: cedar prove policy error: %w", aErr)
		}
		return nil, nil, memo, fmt.Errorf("memory: cedar policy denied prove on %s#%d", rec.Shard, rec.Seq)
	}
	if rec.BatchN < 0 {
		return nil, &contracts.VerifyResult{OK: false, AnchorState: "unanchored", Reason: "fragment not yet anchored"}, memo, nil
	}
	leafHashes, err := s.db.ListBatchLeafHashes(shard, rec.BatchN)
	if err != nil {
		return nil, nil, memo, err
	}
	leaves := make([][]byte, len(leafHashes))
	for i, lh := range leafHashes {
		lb, err := hex.DecodeString(lh)
		if err != nil {
			return nil, nil, memo, err
		}
		leaves[i] = lb
	}
	mp, err := core.ComputeMerkleProof(leaves, rec.LeafIndex)
	if err != nil {
		return nil, nil, memo, err
	}
	pathHex := make([]string, len(mp.Siblings))
	for i, p := range mp.Siblings {
		pathHex[i] = core.ToHex(p)
	}
	anchors, err := s.db.ListAnchors(shard)
	if err != nil {
		return nil, nil, memo, err
	}
	var target *store.BatchAnchor
	var tail []contracts.AnchorLink
	for i := range anchors {
		a := anchors[i]
		link := contracts.AnchorLink{
			TxID:        a.TxID,
			OutputIndex: 0,
			N:           uint64(a.N),
			Size:        uint64(a.Size),
			R:           a.RootHex,
			Rp:          a.ChainedHex,
			StateHash:   a.StateHash,
			MmrRoot:     a.MmrRoot,
			AnchorBEEF:  a.Beef,
		}
		if a.N <= rec.BatchN {
			tail = append(tail, link)
		}
		if a.N == rec.BatchN {
			cp := a
			target = &cp
		}
	}
	if target == nil {
		return nil, nil, memo, fmt.Errorf("memory: missing anchor batch %d for shard %q", rec.BatchN, shard)
	}
	bundle := &contracts.ProofBundle{
		Version:   1,
		Shard:     target.ShardID,
		N:         uint64(target.N),
		Size:      uint64(target.Size),
		Leaf:      rec.Leaf,
		LeafIndex: rec.LeafIndex,
		Path:      pathHex,
		Anchor: contracts.AnchorLink{
			TxID:        target.TxID,
			OutputIndex: 0,
			N:           uint64(target.N),
			Size:        uint64(target.Size),
			R:           target.RootHex,
			Rp:          target.ChainedHex,
			StateHash:   target.StateHash,
			MmrRoot:     target.MmrRoot,
		},
		ChainTail:  tail,
		AnchorBEEF: target.Beef,
	}
	minDepth := 1
	if s.port != nil && s.port.SettleDepth() > 0 {
		minDepth = s.port.SettleDepth()
	}
	vr, outMemo := contracts.VerifyFragmentWithMemo(ctx, *bundle, s.port.Tracker(), minDepth, memo)
	return bundle, &vr, outMemo, nil
}
