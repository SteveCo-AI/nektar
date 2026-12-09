package server

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/kryptokrates/nektar/internal/core"
	"github.com/kryptokrates/nektar/internal/memory"
	"github.com/kryptokrates/nektar/internal/policy"
)

const (
	kvKeyLifecycle  = "security_key_lifecycle_v1"
	kvAccessAudit   = "security_access_audit_v1"
	maxAuditEntries = 60
)

// AccessAuditEntry records a recall, grounded-answer, or verification clearance & SPV decision.
type AccessAuditEntry struct {
	ID                string `json:"id"`
	At                int64  `json:"at"`
	Actor             string `json:"actor"`
	Action            string `json:"action"`
	Shard             string `json:"shard"`
	Seq               int64  `json:"seq,omitempty"`
	CallerClearance   int    `json:"callerClearance"`
	RequiredClearance int    `json:"requiredClearance"`
	Outcome           string `json:"outcome"`
	SPVVerified       bool   `json:"spvVerified"`
	Detail            string `json:"detail,omitempty"`
}

// KeyLifecycleEvent records a signing/confidentiality epoch creation, rotation, or revocation.
type KeyLifecycleEvent struct {
	ID               string `json:"id"`
	Epoch            uint64 `json:"epoch"`
	Action           string `json:"action"`
	At               int64  `json:"at"`
	PubKeyPrefix     string `json:"pubKeyPrefix"`
	Reason           string `json:"reason"`
	ValidBeforeEpoch uint64 `json:"validBeforeEpoch,omitempty"`
}

// KeyLifecycleState summarizes the active author signing & CLKA v3 confidentiality epoch.
type KeyLifecycleState struct {
	ActiveEpoch     uint64              `json:"activeEpoch"`
	Status          string              `json:"status"`
	Scheme          string              `json:"scheme"`
	ActivePubPrefix string              `json:"activePubPrefix"`
	RotatedCount    int                 `json:"rotatedCount"`
	RevokedEpochs   []uint64            `json:"revokedEpochs"`
	LastRotatedAt   int64               `json:"lastRotatedAt,omitempty"`
	Events          []KeyLifecycleEvent `json:"events"`
}

// TrustReportSummary powers the 4-point plain-English trust verdict in ReceiptXRay.
type TrustReportSummary struct {
	RFC9162LogSize           int64  `json:"rfc9162LogSize"`
	RFC9162Verified          bool   `json:"rfc9162Verified"`
	KeyEpoch                 uint64 `json:"keyEpoch"`
	KeyStatus                string `json:"keyStatus"`
	ActiveClaimsCount        int    `json:"activeClaimsCount"`
	SupersededClaimsCount    int    `json:"supersededClaimsCount"`
	ContradictedClaimsCount  int    `json:"contradictedClaimsCount"`
	ClearanceRequired        int    `json:"clearanceRequired"`
	ClearanceSatisfied       bool   `json:"clearanceSatisfied"`
	EnvelopeScheme           string `json:"envelopeScheme"`
	PremiseAncestorsVerified int    `json:"premiseAncestorsVerified"`
	ProofMode                string `json:"proofMode,omitempty"`
	AutomatonVerified        bool   `json:"automatonVerified,omitempty"`
	AutomatonState           string `json:"automatonState,omitempty"`
	VerifiedAsOfBlock        int64  `json:"verifiedAsOfBlock,omitempty"`
	CombinedPolicyHash       string `json:"combinedPolicyHash,omitempty"`
}

func (a *App) registerSecurityTrustRoutes(mux *http.ServeMux) {
	mux.Handle("POST /v1/memories/{repo}/fragment/{seq}/claim", a.withAuth(http.HandlerFunc(a.handleFragmentClaimMutation)))
	mux.Handle("GET /v1/security/audit", a.withAuth(http.HandlerFunc(a.handleSecurityAudit)))
	mux.Handle("POST /v1/security/keys/rotate", a.withOperatorAuth(http.HandlerFunc(a.handleSecurityKeyRotate)))
	mux.Handle("POST /v1/security/keys/revoke", a.withOperatorAuth(http.HandlerFunc(a.handleSecurityKeyRevoke)))
}

func (a *App) defaultKeyLifecycleState() KeyLifecycleState {
	pubPrefix := ""
	if a.mem != nil && a.mem.Chain() != nil {
		pubPrefix = shortStr(a.mem.Chain().IdentityPubHex(), 16)
	}
	if pubPrefix == "" {
		pubPrefix = "local-key"
	}
	now := time.Now().Unix()
	return KeyLifecycleState{
		ActiveEpoch:     1,
		Status:          "active",
		Scheme:          "CLKA v3 Two-Party ECDH · secp256k1",
		ActivePubPrefix: pubPrefix,
		RotatedCount:    0,
		RevokedEpochs:   []uint64{},
		Events: []KeyLifecycleEvent{
			{
				ID:           fmt.Sprintf("kl-%d-1", now),
				Epoch:        1,
				Action:       "created",
				At:           now,
				PubKeyPrefix: pubPrefix,
				Reason:       "Initial identity & CLKA epoch initialized",
			},
		},
	}
}

func (a *App) loadKeyLifecycleLocked() KeyLifecycleState {
	st := a.defaultKeyLifecycleState()
	if a.mem == nil || a.mem.DB() == nil {
		return st
	}
	raw, ok, err := a.mem.DB().GetKV(kvKeyLifecycle)
	if err != nil || !ok || strings.TrimSpace(raw) == "" {
		return st
	}
	var parsed KeyLifecycleState
	if err := json.Unmarshal([]byte(raw), &parsed); err != nil || parsed.ActiveEpoch == 0 {
		return st
	}
	if parsed.RevokedEpochs == nil {
		parsed.RevokedEpochs = []uint64{}
	}
	if parsed.Events == nil {
		parsed.Events = []KeyLifecycleEvent{}
	}
	if parsed.ActivePubPrefix == "" {
		parsed.ActivePubPrefix = st.ActivePubPrefix
	}
	if parsed.Scheme == "" {
		parsed.Scheme = st.Scheme
	}
	return parsed
}

func (a *App) saveKeyLifecycleLocked(st KeyLifecycleState) {
	if a.mem == nil || a.mem.DB() == nil {
		return
	}
	if raw, err := json.Marshal(st); err == nil {
		_ = a.mem.DB().SetKV(kvKeyLifecycle, string(raw))
	}
}

func (a *App) buildKeyLifecycleState() KeyLifecycleState {
	a.secMu.Lock()
	defer a.secMu.Unlock()
	return a.loadKeyLifecycleLocked()
}

func (a *App) rotateLatticeEpochs(ctx context.Context) uint64 {
	if a.mem == nil || a.mem.Lattice() == nil {
		return 0
	}
	var maxEpoch uint64
	shards, _ := a.mem.ListUserShards()
	if len(shards) == 0 {
		shards = []string{"default"}
	}
	for _, sh := range shards {
		if ctx.Err() != nil {
			break
		}
		if ep, err := a.mem.Lattice().RotateEpoch(sh); err == nil && ep > maxEpoch {
			maxEpoch = ep
		}
	}
	return maxEpoch
}

func (a *App) recordAccessAudit(entry AccessAuditEntry) {
	if a == nil || a.mem == nil || a.mem.DB() == nil {
		return
	}
	now := time.Now().Unix()
	if entry.At == 0 {
		entry.At = now
	}
	if entry.ID == "" {
		entry.ID = fmt.Sprintf("aud-%d-%d", now, time.Now().UnixNano()%1_000_000)
	}
	a.secMu.Lock()
	defer a.secMu.Unlock()
	var list []AccessAuditEntry
	if raw, ok, err := a.mem.DB().GetKV(kvAccessAudit); err == nil && ok && strings.TrimSpace(raw) != "" {
		_ = json.Unmarshal([]byte(raw), &list)
	}
	list = append([]AccessAuditEntry{entry}, list...)
	if len(list) > maxAuditEntries {
		list = list[:maxAuditEntries]
	}
	if raw, err := json.Marshal(list); err == nil {
		_ = a.mem.DB().SetKV(kvAccessAudit, string(raw))
	}
}

func (a *App) listAccessAudit(limit int) []AccessAuditEntry {
	if a == nil || a.mem == nil || a.mem.DB() == nil {
		return []AccessAuditEntry{}
	}
	a.secMu.Lock()
	defer a.secMu.Unlock()
	var list []AccessAuditEntry
	if raw, ok, err := a.mem.DB().GetKV(kvAccessAudit); err == nil && ok && strings.TrimSpace(raw) != "" {
		_ = json.Unmarshal([]byte(raw), &list)
	}
	if list == nil {
		return []AccessAuditEntry{}
	}
	if limit > 0 && len(list) > limit {
		return list[:limit]
	}
	return list
}

func (a *App) handleSecurityAudit(w http.ResponseWriter, _ *http.Request) {
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":           true,
		"accessAudit":  a.listAccessAudit(maxAuditEntries),
		"keyLifecycle": a.buildKeyLifecycleState(),
	})
}

func (a *App) handleSecurityKeyRotate(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Reason string `json:"reason"`
	}
	_ = json.NewDecoder(io.LimitReader(r.Body, 64<<10)).Decode(&body)
	reason := strings.TrimSpace(body.Reason)
	if reason == "" {
		reason = "Scheduled operator rotation"
	}

	rotEp := a.rotateLatticeEpochs(r.Context())

	a.secMu.Lock()
	st := a.loadKeyLifecycleLocked()
	nextEpoch := st.ActiveEpoch + 1
	if rotEp > nextEpoch {
		nextEpoch = rotEp
	}
	now := time.Now().Unix()
	st.ActiveEpoch = nextEpoch
	st.Status = "active"
	st.RotatedCount++
	st.LastRotatedAt = now
	st.Events = append([]KeyLifecycleEvent{{
		ID:               fmt.Sprintf("kl-%d-%d", now, nextEpoch),
		Epoch:            nextEpoch,
		Action:           "rotated",
		At:               now,
		PubKeyPrefix:     st.ActivePubPrefix,
		Reason:           reason,
		ValidBeforeEpoch: nextEpoch,
	}}, st.Events...)
	if len(st.Events) > 30 {
		st.Events = st.Events[:30]
	}
	a.saveKeyLifecycleLocked(st)
	a.secMu.Unlock()

	a.BroadcastDashboardEvent("keys_updated")
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":           true,
		"keyLifecycle": st,
	})
}

func (a *App) handleSecurityKeyRevoke(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Epoch  uint64 `json:"epoch"`
		Reason string `json:"reason"`
	}
	_ = json.NewDecoder(io.LimitReader(r.Body, 64<<10)).Decode(&body)
	reason := strings.TrimSpace(body.Reason)
	if reason == "" {
		reason = "Operator emergency revocation"
	}

	rotEp := a.rotateLatticeEpochs(r.Context())

	a.secMu.Lock()
	st := a.loadKeyLifecycleLocked()
	targetEpoch := body.Epoch
	if targetEpoch == 0 {
		targetEpoch = st.ActiveEpoch
	}
	if !slices.Contains(st.RevokedEpochs, targetEpoch) {
		st.RevokedEpochs = append(st.RevokedEpochs, targetEpoch)
	}
	nextEpoch := max(st.ActiveEpoch+1, targetEpoch+1)
	if rotEp > nextEpoch {
		nextEpoch = rotEp
	}
	now := time.Now().Unix()
	st.ActiveEpoch = nextEpoch
	st.Status = "active"
	st.RotatedCount++
	st.LastRotatedAt = now
	st.Events = append([]KeyLifecycleEvent{{
		ID:           fmt.Sprintf("kl-%d-%d", now, targetEpoch),
		Epoch:        targetEpoch,
		Action:       "revoked",
		At:           now,
		PubKeyPrefix: st.ActivePubPrefix,
		Reason:       reason,
	}}, st.Events...)
	if len(st.Events) > 30 {
		st.Events = st.Events[:30]
	}
	a.saveKeyLifecycleLocked(st)
	a.secMu.Unlock()

	a.BroadcastDashboardEvent("keys_updated")
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":           true,
		"keyLifecycle": st,
	})
}

func (a *App) handleFragmentClaimMutation(w http.ResponseWriter, r *http.Request) {
	repo := strings.TrimSpace(r.PathValue("repo"))
	seq, err := strconv.ParseInt(strings.TrimSpace(r.PathValue("seq")), 10, 64)
	if repo == "" || err != nil || seq <= 0 {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "valid memory repo and seq are required"})
		return
	}
	var body struct {
		ClaimIndex      int    `json:"claimIndex"`
		Action          string `json:"action"`
		ReplacementText string `json:"replacementText"`
		Reason          string `json:"reason"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 512<<10)).Decode(&body); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	if body.ClaimIndex < 0 || body.ClaimIndex >= core.MaxClaimsPerFragment {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "valid claimIndex is required"})
		return
	}

	cc := CallerContextFor(r.Context(), policy.Principal{})
	action := strings.ToLower(strings.TrimSpace(body.Action))
	if action == "" {
		action = "supersede"
	}
	claimIdx := body.ClaimIndex

	in := memory.RememberInput{
		Shard:       repo,
		TargetClaim: &claimIdx,
	}
	if cc.FromHTTP {
		p := cc.Principal
		in.Principal = &p
	}

	switch action {
	case "contradict":
		reason := strings.TrimSpace(body.Reason)
		if reason == "" {
			reason = fmt.Sprintf("Contradicted claim #%d of %s#%d", claimIdx+1, repo, seq)
		}
		in.Text = reason
		in.TargetClaim = nil
		in.Refines = []core.RefinementEdge{{
			TargetShard: repo,
			TargetSeq:   seq,
			TargetClaim: &claimIdx,
			Kind:        core.RefinementContradicts,
			Reason:      reason,
		}}
		in.CommitMessage = fmt.Sprintf("contradict claim #%d", claimIdx+1)
	default:
		nextText := strings.TrimSpace(body.ReplacementText)
		if nextText == "" {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "replacementText is required to supersede a claim"})
			return
		}
		in.Text = nextText
		in.Supersedes = seq
		in.CommitMessage = fmt.Sprintf("supersede claim #%d", claimIdx+1)
	}

	res, err := a.mem.Remember(r.Context(), in)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	a.BroadcastDashboardEvent("remember")
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":       true,
		"fragment": res,
	})
}

type receiptClaimTally struct {
	active       int
	superseded   int
	contradicted int
	maxLevel     int
	scheme       string
}

func (a *App) tallyReceiptClaimValidity(ver *memory.ReceiptVerification) receiptClaimTally {
	t := receiptClaimTally{scheme: "plaintext-spv"}
	if a.mem == nil || a.mem.DB() == nil || ver == nil || ver.Receipt == nil {
		return t
	}
	for _, ref := range ver.Receipt.FragmentRefs {
		frag, err := a.mem.DB().GetFragment(ref.Shard, ref.Seq)
		if err != nil {
			continue
		}
		if frag.Level > t.maxLevel {
			t.maxLevel = frag.Level
		}
		if frag.LatticeEpoch > 0 || frag.BorgGroup != "" {
			t.scheme = "clka-v3-ecdh"
		}
		val := a.mem.EvaluateFragmentValidity(ref.Shard, ref.Seq)
		if ref.Claim.HasIndex() && val.IsClaimInvalid(ref.Claim.Index()) {
			if _, isContra := val.ClaimContradictedBy[ref.Claim.Index()]; isContra || val.FragmentContradicted != "" {
				t.contradicted++
			} else {
				t.superseded++
			}
			continue
		}
		if !ref.Claim.HasIndex() && val.FragmentInvalid() {
			if val.FragmentContradicted != "" {
				t.contradicted++
			} else {
				t.superseded++
			}
			continue
		}
		t.active++
	}
	return t
}

func (a *App) buildReceiptTrustReport(ver *memory.ReceiptVerification, asOfBlock int64) *TrustReportSummary {
	if ver == nil {
		return nil
	}
	kl := a.buildKeyLifecycleState()
	gov := a.buildGovernanceConfig()
	var logSize int64
	if a.mem != nil && a.mem.DB() != nil {
		if total, _, err := a.mem.DB().CountFragments(); err == nil {
			logSize = int64(total)
		}
	}
	tally := a.tallyReceiptClaimValidity(ver)
	keyStatus := "valid"
	if !ver.OK {
		keyStatus = "invalid"
	} else if len(kl.RevokedEpochs) > 0 && slices.Contains(kl.RevokedEpochs, kl.ActiveEpoch) {
		keyStatus = "revoked"
	}
	autoState := "q_accept"
	if !ver.OK {
		autoState = "q_reject"
	}
	proofMode := "exact"
	if ver.Receipt != nil && ver.Receipt.ZKAttestation != nil {
		proofMode = "zk_private"
	} else if ver.Receipt != nil && len(ver.Receipt.Derivations) > 0 {
		proofMode = "derivation"
	}
	clearanceFailed := !ver.OK && strings.Contains(strings.ToLower(ver.Reason), "clearance")
	return &TrustReportSummary{
		RFC9162LogSize:           logSize,
		RFC9162Verified:          ver.OK,
		KeyEpoch:                 kl.ActiveEpoch,
		KeyStatus:                keyStatus,
		ActiveClaimsCount:        tally.active,
		SupersededClaimsCount:    tally.superseded,
		ContradictedClaimsCount:  tally.contradicted,
		ClearanceRequired:        tally.maxLevel,
		ClearanceSatisfied:       !clearanceFailed,
		EnvelopeScheme:           tally.scheme,
		PremiseAncestorsVerified: len(ver.Sources),
		ProofMode:                proofMode,
		AutomatonVerified:        ver.OK,
		AutomatonState:           autoState,
		VerifiedAsOfBlock:        asOfBlock,
		CombinedPolicyHash:       gov.CombinedPolicyHash,
	}
}

func (a *App) buildBundleTrustReport(bundle *memory.AuditBundle, ver *memory.AuditBundleVerification) *TrustReportSummary {
	if bundle == nil || ver == nil {
		return nil
	}
	kl := a.buildKeyLifecycleState()
	gov := a.buildGovernanceConfig()
	scheme := "plaintext-spv"
	for _, ev := range bundle.Citations {
		if ev.CiphertextSHA256 != "" {
			scheme = "clka-v3-ecdh"
			break
		}
	}
	keyStatus := "valid"
	autoState := "q_accept"
	if !ver.OK {
		keyStatus = "invalid"
		autoState = "q_reject"
	}
	clearanceFailed := !ver.OK && strings.Contains(strings.ToLower(ver.Reason), "clearance")
	return &TrustReportSummary{
		RFC9162LogSize:           int64(len(bundle.Citations)),
		RFC9162Verified:          ver.OK,
		KeyEpoch:                 kl.ActiveEpoch,
		KeyStatus:                keyStatus,
		ActiveClaimsCount:        ver.CitationsVerified,
		SupersededClaimsCount:    0,
		ContradictedClaimsCount:  0,
		ClearanceRequired:        0,
		ClearanceSatisfied:       !clearanceFailed,
		EnvelopeScheme:           scheme,
		PremiseAncestorsVerified: ver.PremiseAncestorsVerified,
		ProofMode:                "exact",
		AutomatonVerified:        ver.OK,
		AutomatonState:           autoState,
		CombinedPolicyHash:       gov.CombinedPolicyHash,
	}
}
