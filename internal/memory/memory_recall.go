package memory

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"log/slog"
	"math"
	"os"
	"strings"
	"time"
	"unicode"

	"github.com/kryptokrates/nektar/internal/bstack"
	"github.com/kryptokrates/nektar/internal/codeindex"
	"github.com/kryptokrates/nektar/internal/contracts"
	"github.com/kryptokrates/nektar/internal/core"
	"github.com/kryptokrates/nektar/internal/lattice"
	"github.com/kryptokrates/nektar/internal/memrepo"
	"github.com/kryptokrates/nektar/internal/nmu"
	"github.com/kryptokrates/nektar/internal/policy"
	"github.com/kryptokrates/nektar/internal/store"
	"github.com/kryptokrates/nektar/internal/vector"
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
	Principal           policy.Principal   `json:"principal,omitempty"`
	Clearance           *lattice.Clearance `json:"clearance,omitempty"`
	CallerPub           string             `json:"callerPub,omitempty"`
	Action               string             `json:"-"` // internal Cedar action ("read" default, or "disclose")
	DisallowBorg         bool               `json:"-"` // internal: when true, Borg-encrypted fragments are skipped
	DisallowPrivate      bool               `json:"-"` // internal: when true, CLKA-encrypted fragments are skipped
	ExcludeShardPrefixes []string           `json:"-"` // internal: skip matching shard prefixes before scanning in RecallAllShards
	IncludeCode          bool               `json:"includeCode,omitempty"`
	IncludeSuperseded    bool               `json:"includeSuperseded,omitempty"`
	VerifySPV                bool               `json:"verifySpv,omitempty"`
	AllowUnanchoredDraft     bool               `json:"allowUnanchoredDraft,omitempty"` // explicit opt-in to inspect unanchored BatchN<0 staging drafts
	DeterministicLexicalOnly bool               `json:"deterministicLexicalOnly,omitempty"`
	Limit                    int                `json:"limit,omitempty"`
	AllowMarketFallback bool               `json:"allowMarketFallback,omitempty"` // opt-in per_query 402 fallback on local recall miss
	MaxFallbackSats     uint64             `json:"maxFallbackSats,omitempty"`     // optional satoshi cap for per_query fallback
}

// RecalledFragment is one authorized, decrypted, optionally SPV-verified fragment.
type RecalledFragment struct {
	Shard            string                   `json:"shard"`
	Seq              int64                    `json:"seq"`
	AORGKind         core.AORGKind            `json:"aorgKind,omitempty"`
	Claims           []RecalledClaim          `json:"claims,omitempty"`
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
	OriginTier       string                   `json:"originTier,omitempty"` // self | purchased | imported_capsule | wasm_skill | external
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
		epochSym, _, err := s.groups.AuthorizeEpochKey(ctx, r.BorgGroup, opts.callerPub, "read", r.BorgEpoch)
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

	if len(r.Provenance) == 0 || !core.VerifyHDP(plaintext, r.Provenance, hdpBytes) {
		return nil, false
	}
	if prov, pErr := core.ParseProvenance(r.Provenance); pErr != nil || !s.IsKeyValidAt(prov.SignerPub, prov.Time) {
		return nil, false
	}
	return plaintext, true
}

// OpenLocalFragmentPreview ephemerally decrypts a local CLKA-encrypted fragment for the
// authenticated operator dashboard timeline (never opening BorgGroup secrets, enforcing leaf & SPV Verify-Before-Decrypt on anchored batches).
func (s *Service) OpenLocalFragmentPreview(ctx context.Context, r store.FragmentRecord) (string, bool) {
	if s == nil || r.Forgotten || r.BorgGroup != "" {
		return "", false
	}
	if !verifyStoredFragmentLeaf(r) {
		return "", false
	}
	if r.BatchN >= 0 {
		st := &recallBuildState{
			allowUnanchoredDraft: true,
			spvMemos:             make(map[recallBatchKey]*contracts.AnchorBatchMemo),
		}
		if _, okSPV := s.verifyRecallRecordSPV(ctx, r, st); !okSPV {
			return "", false
		}
	}
	if r.LatticeEpoch == 0 {
		return string(r.Data), len(r.Data) > 0
	}
	plain, ok := s.openFragmentPlaintext(ctx, r, openPlaintextOpts{
		disallowBorg: true,
		principal:    policy.Principal{Type: "Agent", ID: "owner", Level: 100},
		callerPub:    s.port.IdentityPubHex(),
	})
	if !ok {
		return "", false
	}
	return string(plain), true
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
		epochSym, _, kErr := s.groups.AuthorizeEpochKey(ctx, b.BorgGroup, opts.callerPub, "read", b.BorgEpoch)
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

func (s *Service) verifyEncryptedBlobDigest(ctx context.Context, b memrepo.BlobObject, opened []byte) bool {
	if b.ContentSHA256 == "" || verifyContentSHA256(opened, b.ContentSHA256) {
		return true
	}
	if b.BorgGroup != "" && len(b.KeyedMeta) > 0 {
		return strings.EqualFold(computeBorgBlobContentMAC(b.KeyedMeta, opened), b.ContentSHA256)
	}
	if b.LatticeEpoch > 0 && len(b.KeyedMeta) > 0 {
		var env lattice.SealedEnvelope
		if json.Unmarshal(b.KeyedMeta, &env) == nil && env.Shard != "" {
			return strings.EqualFold(s.computePrivateContentDigest(ctx, env.Shard, b.LatticeEpoch, env.Level, opened), b.ContentSHA256)
		}
	}
	return false
}

// openBlobPlaintext decrypts an encrypted BlobObject (BorgGroup or CLKA) ephemerally in memory
// and verifies ContentSHA256 (or tier-keyed content HMAC). Never writes plaintext to disk/SQLite/CHIRP.
func (s *Service) openBlobPlaintext(ctx context.Context, b memrepo.BlobObject, opts openPlaintextOpts) ([]byte, bool) {
	if b.Forgotten {
		return nil, false
	}
	if !b.Encrypted {
		return s.openUnencryptedBlob(b)
	}
	opened, ok := s.openEncryptedBlob(ctx, b, opts)
	if !ok || !s.verifyEncryptedBlobDigest(ctx, b, opened) {
		return nil, false
	}
	return opened, true
}

type recallBatchKey struct {
	shard string
	n     int64
}

type recallBuildState struct {
	nmuMap               map[int64]store.FragmentNMUMeta
	anchorSettled        map[int64]bool
	verifySPV            bool
	allowUnanchoredDraft bool
	includeSuperseded    bool
	spvMemos             map[recallBatchKey]*contracts.AnchorBatchMemo
}

func (s *Service) buildRecalledFragment(ctx context.Context, r store.FragmentRecord, text string, st *recallBuildState) RecalledFragment {
	var mod *core.Modality
	var refines []core.RefinementEdge
	var codePins []core.CodePinRef
	var provSource string
	if len(r.Provenance) > 0 {
		if prov, pErr := core.ParseProvenance(r.Provenance); pErr == nil {
			mod = prov.Modality
			refines = prov.Refines
			codePins = prov.CodePins
			provSource = prov.Source
		}
	}
	originTier := classifyOriginTier(r, provSource)
	safeText := text
	if r.Tainted || originTier != "self" {
		safeText = policy.ScanInboundKnowledge(text).SanitizedText
	}
	val := s.EvaluateFragmentValidity(r.Shard, r.Seq)
	recalledClaims := s.buildRecalledClaims(r, []byte(safeText), val)
	projectedText := projectActiveRecalledText(safeText, recalledClaims, val, st != nil && st.includeSuperseded)
	item := RecalledFragment{
		Shard:            r.Shard,
		Seq:              r.Seq,
		AORGKind:         core.ClassifyAORGKind(refines),
		Claims:           recalledClaims,
		Path:             r.Path,
		CommitHash:       r.CommitHash,
		TransitionHash:   r.TransitionHash,
		Text:             projectedText,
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
		OriginTier:       originTier,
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
	if err := ctx.Err(); err != nil {
		return nil, err
	}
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
		nmuMap:               nmuMap,
		anchorSettled:        anchorSettled,
		verifySPV:            in.VerifySPV,
		allowUnanchoredDraft: in.AllowUnanchoredDraft,
		includeSuperseded:    in.IncludeSuperseded,
		spvMemos:             make(map[recallBatchKey]*contracts.AnchorBatchMemo),
	}
	openOpts := openPlaintextOpts{
		principal:       principal,
		callerPub:       callerPub,
		clearance:       in.Clearance,
		disallowBorg:    in.DisallowBorg,
		disallowPrivate: in.DisallowPrivate,
	}

	if qLower != "" {
		return s.recallKeywordQuery(ctx, in, recallQueryCtx{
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
	for i, r := range records {
		if i&31 == 0 && ctx.Err() != nil {
			return out, ctx.Err()
		}
		if r.Forgotten || (!in.IncludeSuperseded && (superseded[r.Seq] > 0 || r.Class == "retraction")) {
			continue
		}
		if !s.authorizeRecallRecord(polText, principal, action, r) {
			s.logAccessEvent(ctx, action, r.Shard, r.Seq, principal, false)
			continue
		}
		if !verifyStoredFragmentLeaf(r) {
			continue
		}
		var preSPV *contracts.VerifyResult
		if r.BatchN < 0 {
			if !in.AllowUnanchoredDraft {
				continue
			}
		} else {
			// Paper §6 & §13 Verify-Before-Decrypt: anchored fragments MUST pass VerifyFragment SPV before decryption.
			var okSPV bool
			preSPV, okSPV = s.verifyRecallRecordSPV(ctx, r, buildState)
			if !okSPV {
				continue
			}
		}
		plaintext, ok := s.openFragmentPlaintext(ctx, r, openOpts)
		if !ok {
			continue
		}
		noSPV := *buildState
		noSPV.verifySPV = false
		item := s.buildRecalledFragment(ctx, r, string(plaintext), &noSPV)
		if preSPV != nil {
			item.SPV = preSPV
			if preSPV.AnchorState != "" {
				item.AnchorState = preSPV.AnchorState
			}
		}
		out = append(out, item)
		s.logAccessEvent(ctx, action, r.Shard, r.Seq, principal, true)
		if in.Limit > 0 && len(out) >= in.Limit {
			break
		}
	}
	return out, nil
}

// logAccessEvent appends a signed access-audit vertex into __access__ (default-on unless NEKTAR_ACCESS_LOG=0)
// and forwards it to the LightBSV `blogs` audit stream when attached (Paper Appendix E).
func (s *Service) logAccessEvent(ctx context.Context, action, shard string, seq int64, principal policy.Principal, allowed bool) {
	if s == nil || s.db == nil || s.port == nil || IsSystemShard(shard) || os.Getenv("NEKTAR_ACCESS_LOG") == "0" {
		return
	}
	now := time.Now().UnixNano()
	evPayload := map[string]any{
		"kind":           "access_audit",
		"action":         action,
		"shard":          shard,
		"seq":            seq,
		"principalId":    principal.ID,
		"principalLevel": principal.Level,
		"allowed":        allowed,
		"timestampNs":    now,
	}
	_ = s.EnqueueAuditEvent(ctx, evPayload)
	bodyJSON, err := core.CanonicalJSON(evPayload)
	if err != nil {
		return
	}
	signerPub, signerEpoch := s.activeSignerIdentity(ctx)
	if signerPub == "" {
		return
	}
	nowSec := now / 1e9
	prov := core.Provenance{
		Source:      "access_audit",
		Time:        nowSec,
		ModelID:     s.modelID.Provider + "/" + s.modelID.Release,
		SignerPub:   signerPub,
		SignerEpoch: signerEpoch,
	}
	sigBytes, sErr := s.port.SignDigest(ctx, core.ProvenanceDigest(bodyJSON, prov))
	if sErr != nil {
		return
	}
	prov.Signature = sigBytes
	provBytes := core.SerializeProvenance(prov)
	hdp := core.ComputeHDPV2(bodyJSON, prov)
	hdpHex := core.ToHex(hdp)
	mpe, mErr := buildCommittedFragmentMPE(fragmentMPESpec{
		shard:       AccessLogShard,
		hdpHex:      hdpHex,
		prov:        prov,
		level:       0,
		class:       "access_audit",
		dataHashHex: core.ToHex(core.SHA256(bodyJSON)),
	})
	if mErr != nil || mpe == nil {
		return
	}
	leaf := core.ComputeLeaf(core.Fragment{
		Data:       bodyJSON,
		Provenance: prov,
		HDP:        hdp,
		MPERoot:    mpe.Root,
	})
	if _, dedup, aErr := s.db.AppendFragment(store.FragmentRecord{
		Shard:      AccessLogShard,
		HDP:        hdpHex,
		Leaf:       core.ToHex(leaf),
		MPERoot:    mpe.RootHex,
		Data:       bodyJSON,
		Provenance: provBytes,
		Class:      "access_audit",
		Public:     true,
		BatchN:     -1,
		LeafIndex:  -1,
		CreatedAt:  nowSec,
	}); aErr == nil && !dedup {
		s.notifyRemember(AccessLogShard)
	}
}

func (s *Service) verifyRecallRecordSPV(ctx context.Context, r store.FragmentRecord, st *recallBuildState) (*contracts.VerifyResult, bool) {
	if r.BatchN < 0 {
		return nil, false
	}
	spvCtx := ctx
	var cancel context.CancelFunc
	if st.allowUnanchoredDraft {
		spvCtx, cancel = context.WithTimeout(ctx, 600*time.Millisecond)
		defer cancel()
	}
	bk := recallBatchKey{shard: r.Shard, n: r.BatchN}
	_, vr, nextMemo, pErr := s.proveWithMemo(spvCtx, r.Shard, r.Seq, policy.Principal{Type: "Agent", ID: "owner", Level: 100}, st.spvMemos[bk])
	if nextMemo != nil {
		st.spvMemos[bk] = nextMemo
	}
	if pErr != nil || vr == nil {
		return nil, false
	}
	if vr.OK {
		return vr, true
	}
	// When 0-conf/draft inspection is enabled, broadcast-but-unmined batches (Reason=="Unsettled"),
	// mined batches below full settleDepth (Reason=="InsufficientDepth"), AND airplane-mode local
	// batches whose Merkle leaf->R_n, NektarAnchor script, R'/Q_n/MMR, and UTXO Script VM lineage
	// passed while remote header witnesses are unreachable (Reason=="TrackerUnavailable" && AncestryVerified)
	// remain immediately recallable! Any ChainInconsistent/LeafPathMismatch/BadBundle/BEEFInvalid still fails closed.
	if st.allowUnanchoredDraft && (vr.Reason == "Unsettled" || vr.Reason == "InsufficientDepth" || (vr.Reason == "TrackerUnavailable" && vr.AncestryVerified)) {
		return vr, true
	}
	return nil, false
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
	rec       store.FragmentRecord
	rawText   string
	matchText string
	preSPV    *contracts.VerifyResult
}

func (s *Service) authorizeRecallRecord(_ string, principal policy.Principal, action string, r store.FragmentRecord) bool {
	dec, err := s.AuthorizeAction(principal, action, policy.Resource{
		Type:      "Fragment",
		ID:        fmt.Sprintf("%s#%d", r.Shard, r.Seq),
		Level:     int64(r.Level),
		Shard:     r.Shard,
		Class:     r.Class,
		Distilled: r.Distilled,
	})
	return err == nil && dec.Allow
}

func hasBM25TermOverlap(query, text string) bool {
	qTerms := tokenizeBM25(query)
	if len(qTerms) == 0 {
		return false
	}
	dTerms := tokenizeBM25(text)
	if len(dTerms) == 0 {
		return false
	}
	dSet := make(map[string]bool, len(dTerms))
	for _, t := range dTerms {
		dSet[t] = true
	}
	for _, qt := range qTerms {
		if dSet[qt] {
			return true
		}
	}
	return false
}

func (s *Service) projectQueryMatchText(r store.FragmentRecord, plaintext []byte, includeSuperseded bool, query string) (string, bool) {
	rawText := string(plaintext)
	if includeSuperseded {
		return rawText, true
	}
	val := s.EvaluateFragmentValidity(r.Shard, r.Seq)
	if !val.HasPartialClaimInvalidation() {
		return rawText, true
	}
	rc := s.buildRecalledClaims(r, plaintext, val)
	activeText := projectActiveRecalledText(rawText, rc, val, false)
	return activeText, hasBM25TermOverlap(query, activeText)
}

func tokenizeBM25(s string) []string {
	var out []string
	var cur strings.Builder
	flush := func() {
		if cur.Len() >= 2 {
			out = append(out, vector.StemToken(cur.String()))
		}
		cur.Reset()
	}
	for _, r := range strings.ToLower(s) {
		if unicode.IsLetter(r) || unicode.IsDigit(r) {
			cur.WriteRune(r)
		} else {
			flush()
		}
	}
	flush()
	return out
}

func scoreBM25Batch(query string, texts []string) []float64 {
	scores := make([]float64, len(texts))
	qTerms := tokenizeBM25(query)
	if len(qTerms) == 0 || len(texts) == 0 {
		return scores
	}
	docTF := make([]map[string]int, len(texts))
	docLen := make([]int, len(texts))
	df := make(map[string]int, len(qTerms))
	totalLen := 0
	for i, txt := range texts {
		toks := tokenizeBM25(txt)
		docLen[i] = len(toks)
		totalLen += len(toks)
		tf := make(map[string]int, len(toks))
		for _, t := range toks {
			tf[t]++
		}
		docTF[i] = tf
		for _, qt := range qTerms {
			if tf[qt] > 0 {
				df[qt]++
			}
		}
	}
	avgDL := float64(totalLen) / float64(len(texts))
	if avgDL < 1 {
		avgDL = 1
	}
	const k1, b = 1.2, 0.75
	nDocs := float64(len(texts))
	for i := range texts {
		tf := docTF[i]
		dl := float64(docLen[i])
		var sum float64
		for _, qt := range qTerms {
			f := float64(tf[qt])
			if f == 0 {
				continue
			}
			nq := float64(df[qt])
			idf := math.Log(1.0 + (nDocs-nq+0.5)/(nq+0.5))
			sum += idf * (f * (k1 + 1.0)) / (f + k1*(1.0-b+b*(dl/avgDL)))
		}
		scores[i] = sum
	}
	return scores
}

func (s *Service) recallKeywordQuery(ctx context.Context, in RecallInput, qctx recallQueryCtx) []RecalledFragment {
	ftsCoords := make(map[store.FragmentCoord]int, len(qctx.ftsRank))
	topLexSeeds := make([]store.FragmentCoord, 0, 8)
	for seq, rank := range qctx.ftsRank {
		if !in.IncludeSuperseded && qctx.superseded[seq] > 0 {
			continue
		}
		coord := store.FragmentCoord{Shard: in.Shard, Seq: seq}
		ftsCoords[coord] = rank
		if rank < 6 {
			topLexSeeds = append(topLexSeeds, coord)
		}
	}

	maxLvl := int(qctx.principal.Level)
	var vecRanks map[store.FragmentCoord]int
	if !in.DeterministicLexicalOnly {
		vecRanks, _ = s.searchVectorCandidates(ctx, vecSearchOpts{
			shard:        in.Shard,
			query:        in.Query,
			limit:        100,
			allowPrivate: !qctx.openOpts.disallowPrivate && !qctx.openOpts.disallowBorg,
			maxLevel:     maxLvl,
		})
	}
	seedCoords := append([]store.FragmentCoord(nil), topLexSeeds...)
	for c, r := range vecRanks {
		if r < 4 {
			seedCoords = append(seedCoords, c)
		}
	}
	graphRanks := s.searchGraphCandidates(in.Shard, nil, in.Query, seedCoords, 100, maxLvl)

	var matched []authorizedRecallRecord
	byCoord := make(map[store.FragmentCoord]authorizedRecallRecord)
	for i, r := range qctx.records {
		if i&31 == 0 && ctx.Err() != nil {
			break
		}
		if r.Forgotten || (!in.IncludeSuperseded && (qctx.superseded[r.Seq] > 0 || r.Class == "retraction")) {
			continue
		}
		if !s.authorizeRecallRecord(qctx.polText, qctx.principal, qctx.action, r) {
			s.logAccessEvent(ctx, qctx.action, r.Shard, r.Seq, qctx.principal, false)
			continue
		}
		if !verifyStoredFragmentLeaf(r) {
			continue
		}
		coord := store.FragmentCoord{Shard: r.Shard, Seq: r.Seq}
		_, ftsHit := ftsCoords[coord]
		_, vecHit := vecRanks[coord]
		_, graphHit := graphRanks[coord]
		isPrivate := r.LatticeEpoch > 0 || r.BorgGroup != ""

		var preSPV *contracts.VerifyResult
		if r.BatchN < 0 {
			if !in.AllowUnanchoredDraft {
				continue
			}
		} else {
			// Paper §6 & §13 Verify-Before-Decrypt: anchored fragments MUST pass VerifyFragment SPV before decryption.
			var okSPV bool
			preSPV, okSPV = s.verifyRecallRecordSPV(ctx, r, qctx.buildState)
			if !okSPV {
				continue
			}
		}
		plaintext, ok := s.openFragmentPlaintext(ctx, r, qctx.openOpts)
		if !ok {
			continue
		}
		rawText := string(plaintext)
		matchText, keepFTS := s.projectQueryMatchText(r, plaintext, in.IncludeSuperseded, in.Query)
		if ftsHit && !keepFTS {
			ftsHit = false
			delete(ftsCoords, coord)
		}
		subHit := strings.Contains(strings.ToLower(matchText), qctx.qLower) ||
			strings.Contains(strings.ToLower(r.Path), qctx.qLower)
		if ftsHit || subHit || vecHit || graphHit || isPrivate {
			ar := authorizedRecallRecord{rec: r, rawText: rawText, matchText: matchText, preSPV: preSPV}
			matched = append(matched, ar)
			byCoord[coord] = ar
		}
	}
	if len(matched) == 0 {
		return nil
	}

	coords := make([]store.FragmentCoord, len(matched))
	texts := make([]string, len(matched))
	subHits := make(map[store.FragmentCoord]bool, len(matched))
	for i, m := range matched {
		c := store.FragmentCoord{Shard: m.rec.Shard, Seq: m.rec.Seq}
		coords[i] = c
		texts[i] = composeEmbeddingText(m.rec.Path, m.rec.Class, m.matchText)
		if strings.Contains(strings.ToLower(m.matchText), qctx.qLower) ||
			strings.Contains(strings.ToLower(m.rec.Path), qctx.qLower) {
			subHits[c] = true
		}
	}
	bm25Scores := scoreBM25Batch(in.Query, texts)
	lexRanks := buildLexicalRankMap(coords, bm25Scores, ftsCoords)
	fused := fuseHybridRRF(rrfFusionInput{
		coords:     coords,
		lexRanks:   lexRanks,
		vecRanks:   vecRanks,
		graphRanks: graphRanks,
		subHits:    subHits,
	})
	if len(fused) == 0 {
		return nil
	}
	if in.Limit > 0 && len(fused) > in.Limit {
		fused = fused[:in.Limit]
	}

	noSPVState := *qctx.buildState
	noSPVState.verifySPV = false
	items := make([]RecalledFragment, 0, len(fused))
	for _, f := range fused {
		ar := byCoord[f.Coord]
		it := s.buildRecalledFragment(ctx, ar.rec, ar.rawText, &noSPVState)
		it.Score = f.Score
		it.MatchMode = f.MatchMode
		if ar.preSPV != nil {
			it.SPV = ar.preSPV
			if ar.preSPV.AnchorState != "" {
				it.AnchorState = ar.preSPV.AnchorState
			}
		}
		items = append(items, it)
		s.logAccessEvent(ctx, qctx.action, ar.rec.Shard, ar.rec.Seq, qctx.principal, true)
		s.recordConsumedDealFromFragment(ar.rec)
	}
	return items
}

func (s *Service) recordConsumedDealFromFragment(rec store.FragmentRecord) {
	if s == nil || s.db == nil {
		return
	}
	dealID := ""
	sellerPub := ""
	if len(rec.Provenance) > 0 {
		if prov, err := core.ParseProvenance(rec.Provenance); err == nil {
			sellerPub = prov.SignerPub
			if strings.HasPrefix(prov.Source, "market:") {
				dealID = strings.TrimSpace(strings.TrimPrefix(prov.Source, "market:"))
			} else if strings.HasPrefix(prov.Source, "deal:") {
				dealID = strings.TrimSpace(strings.TrimPrefix(prov.Source, "deal:"))
			}
		}
	}
	fragKey := fmt.Sprintf("%s:%d", rec.Shard, rec.Seq)
	if dealID == "" {
		if kvDeal, ok, _ := s.db.GetKV("frag_deal:" + fragKey); ok && strings.TrimSpace(kvDeal) != "" {
			dealID = strings.TrimSpace(kvDeal)
		}
	}
	if kvSeller, ok, _ := s.db.GetKV("frag_seller:" + fragKey); ok && strings.TrimSpace(kvSeller) != "" {
		sellerPub = strings.TrimSpace(kvSeller)
	}
	if dealID == "" {
		return
	}
	if recErr := s.db.RecordSessionConsumedDeal(store.SessionConsumedDeal{
		DealID:    dealID,
		Shard:     rec.Shard,
		Seq:       rec.Seq,
		SellerPub: sellerPub,
	}); recErr != nil {
		slog.Debug("memory: record session consumed deal failed", "deal", dealID, "err", recErr)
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
		var metaHex string
		if mh, ok := store.RecomputeBatchMetaHash(a.BatchMetaJSON); ok {
			metaHex = core.ToHex(mh)
		}
		hdrHex, hdrTime := extractAnchorHeaderFields(a.BatchMetaJSON)
		link := contracts.AnchorLink{
			TxID:           a.TxID,
			OutputIndex:    0,
			N:              uint64(max(a.N, 0)),    //nolint:gosec // clamped >= 0
			Size:           uint64(max(a.Size, 0)), //nolint:gosec // clamped >= 0
			R:              a.RootHex,
			Rp:             a.ChainedHex,
			StateHash:      a.StateHash,
			BatchMetaHash:  metaHex,
			MmrRoot:        a.MmrRoot,
			BlockHeaderHex: hdrHex,
			HeaderTimeUnix: hdrTime,
			AnchorBEEF:     a.Beef,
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
	var targetMetaHex string
	if mh, ok := store.RecomputeBatchMetaHash(target.BatchMetaJSON); ok {
		targetMetaHex = core.ToHex(mh)
	}
	targetHdrHex, targetHdrTime := extractAnchorHeaderFields(target.BatchMetaJSON)
	bundle := &contracts.ProofBundle{
		Version:   1,
		Shard:     target.ShardID,
		N:         uint64(target.N),
		Size:      uint64(target.Size),
		Leaf:      rec.Leaf,
		LeafIndex: rec.LeafIndex,
		Path:      pathHex,
		Anchor: contracts.AnchorLink{
			TxID:           target.TxID,
			OutputIndex:    0,
			N:              uint64(max(target.N, 0)),    //nolint:gosec // clamped >= 0
			Size:           uint64(max(target.Size, 0)), //nolint:gosec // clamped >= 0
			R:              target.RootHex,
			Rp:             target.ChainedHex,
			StateHash:      target.StateHash,
			BatchMetaHash:  targetMetaHex,
			MmrRoot:        target.MmrRoot,
			BlockHeaderHex: targetHdrHex,
			HeaderTimeUnix: targetHdrTime,
		},
		ChainTail:  tail,
		AnchorBEEF: target.Beef,
	}
	minDepth := 1
	if s.port != nil && s.port.SettleDepth() > 0 {
		minDepth = s.port.SettleDepth()
	}
	vr, outMemo := contracts.VerifyFragmentWithMemo(ctx, *bundle, s.port.Tracker(), minDepth, memo)
	if !vr.OK && vr.Reason == "BEEFInvalid" && s.port != nil && s.port.Network() == "memory" {
		// Isolated ephemeral in-memory testchains do not share RAM block headers across separate test nodes;
		// VerifyFragmentStructural still enforces Merkle leaf->R_n, NektarAnchor script, R'/Q_n/MMR, and UTXO Script VM lineage.
		svr := contracts.VerifyFragmentStructural(*bundle)
		if svr.OK {
			svr.Settled = true
			svr.AnchorState = "mined"
			vr = svr
		}
	}
	return bundle, &vr, outMemo, nil
}
