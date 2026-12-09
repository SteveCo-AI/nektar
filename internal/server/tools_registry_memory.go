package server

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"math/big"
	"strings"
	"time"

	"github.com/kryptokrates/nektar/internal/bstack"
	"github.com/kryptokrates/nektar/internal/core"
	"github.com/kryptokrates/nektar/internal/lattice"
	"github.com/kryptokrates/nektar/internal/market"
	"github.com/kryptokrates/nektar/internal/memory"
	"github.com/kryptokrates/nektar/internal/policy"
	"github.com/kryptokrates/nektar/internal/reasoning"
	"github.com/kryptokrates/nektar/internal/store"
	"github.com/kryptokrates/nektar/internal/zk"
	"github.com/kryptokrates/nektar/internal/zk/clearance"
)

// RememberToolInput is the canonical input schema shared by MCP, REST /v1/tools/remember, and A2A.
type RememberToolInput struct {
	Memory        string                `json:"memory,omitempty"`
	Shard         string                `json:"shard,omitempty"`
	Repo          string                `json:"repo,omitempty"`
	Branch        string                `json:"branch,omitempty"`
	Path          string                `json:"path,omitempty"`
	MediaType     string                `json:"mediaType,omitempty"`
	Text          string                `json:"text,omitempty"`
	Data          string                `json:"data,omitempty"`
	BlobBase64    string                `json:"blobBase64,omitempty"`
	ChirpURL      string                `json:"chirpUrl,omitempty"`
	CommitMessage string                `json:"commitMessage,omitempty"`
	Source        string                `json:"source,omitempty"`
	Level          int                   `json:"level,omitempty"`
	Class          string                `json:"class,omitempty"`
	Public         bool                  `json:"public,omitempty"`
	Ontology       string                `json:"ontology,omitempty"`
	OntologyStrict bool                  `json:"ontologyStrict,omitempty"`
	BorgGroup      string                `json:"borgGroup,omitempty"`
	Modality       *core.Modality        `json:"modality,omitempty"`
	Refines        []core.RefinementEdge `json:"refines,omitempty"`
	Claims         []memory.ClaimSpec    `json:"claims,omitempty"`
	FromReceipt    string                `json:"fromReceipt,omitempty"`
	TargetClaim    *int                  `json:"targetClaim,omitempty"`
	Triples        []reasoning.Triple    `json:"triples,omitempty"`
	CallerPub      string                `json:"callerPub,omitempty"`
	Supersedes     int64                 `json:"supersedes,omitempty"`
	AutoAnchor     bool                  `json:"autoAnchor,omitempty"`
	FreshnessClass string                `json:"freshnessClass,omitempty"`
	ValidUntilUnix int64                 `json:"validUntilUnix,omitempty"`
	SubjectVersion string                `json:"subjectVersion,omitempty"`
	UsageRights    string                `json:"usageRights,omitempty"`
	Extra          map[string]string     `json:"extra,omitempty"`
}

// CommitOntologyInput commits DL-Lite / OWL 2 RL / deontic axioms into the __ontology__ system shard.
type CommitOntologyInput struct {
	Axioms     []reasoning.OntologyAxiom `json:"axioms"`
	AutoAnchor bool                      `json:"autoAnchor,omitempty"`
}

// LineageToolInput queries the verified cryptographic Knowledge DAG rooted at (shard, seq).
type LineageToolInput struct {
	Shard       string `json:"shard"`
	Seq         int64  `json:"seq"`
	IncludeText bool   `json:"includeText,omitempty"`
}

// ProvisionClearanceInput derives a downward-only CLKA clearance bundle for (shard, maxLevel, domains).
type ProvisionClearanceInput struct {
	Shard           string               `json:"shard"`
	MaxLevel        int                  `json:"maxLevel"`
	Domains         []string             `json:"domains,omitempty"`
	DomainEdges     []lattice.DomainEdge `json:"domainEdges,omitempty"`
	RecipientPubHex string               `json:"recipientPubHex,omitempty"`
}

// RotateLatticeInput bumps a shard's CLKA epoch for forward secrecy.
type RotateLatticeInput struct {
	Shard string `json:"shard"`
}

// CompactProveInput constructs an O(log N) MMR CompactProofBundle against the head anchor UTXO.
type CompactProveInput struct {
	Shard string `json:"shard"`
	Seq   int64  `json:"seq"`
}

// ConsistencyProofInput constructs an O(log N) MMR append-only consistency proof between batch fromN and toN.
type ConsistencyProofInput struct {
	Shard string `json:"shard"`
	FromN int64  `json:"fromN"`
	ToN   int64  `json:"toN"`
}

// WantToolInput is the canonical input schema shared by MCP, REST /v1/tools/want, and A2A.
type WantToolInput struct {
	Domains            []string `json:"domains,omitempty"`
	Domain             string   `json:"domain,omitempty"`
	Question           string   `json:"question,omitempty"`
	Query              string   `json:"query,omitempty"`
	OntologyID         string   `json:"ontologyId,omitempty"`
	MaxSats            uint64   `json:"maxSats,omitempty"`
	MinGrade           string   `json:"minGrade,omitempty"`
	MaxSatsPer1kUnits  uint64   `json:"maxSatsPer1kUnits,omitempty"`
	FreshnessClass     string   `json:"freshnessClass,omitempty"`
	RequiredRights     string   `json:"requiredRights,omitempty"`
	PricingMode        string   `json:"pricingMode,omitempty"`
	TargetShard        string   `json:"targetShard,omitempty"`
	StandingTTLSeconds int64    `json:"standingTtlSeconds,omitempty"`
	RequireZK          bool     `json:"requireZk,omitempty"`
	ZKOnChain          bool     `json:"zkOnChain,omitempty"`
	ZKMinUnits         uint32   `json:"zkMinUnits,omitempty"`
}

// ProveZKInput drives the `proveZK` MCP / REST / CLI tool for BN254 PLONK membership+clearance proofs and ZK engine status.
type ProveZKInput struct {
	Mode            string                `json:"mode,omitempty"` // membership_clearance (default) | status
	Shard           string                `json:"shard,omitempty"`
	Seq             int64                 `json:"seq,omitempty"`
	RequiredLevel   uint8                 `json:"requiredLevel,omitempty"`
	QueryID         string                `json:"queryId,omitempty"`
	HolderSecretHex string                `json:"holderSecretHex,omitempty"`
	Credential      *clearance.Credential `json:"credential,omitempty"`
}

// PackToolInput is the canonical input schema for exportPack and importPack.
type PackToolInput struct {
	Shard       string `json:"shard,omitempty"`
	ChirpURL    string `json:"chirpUrl,omitempty"`
	TargetShard string `json:"targetShard,omitempty"`
	PeerURL     string `json:"peerUrl,omitempty"`
}

// AuthorizeToolInput is the canonical input schema for the authorize tool.
type AuthorizeToolInput struct {
	Principal policy.Principal `json:"principal"`
	Action    string           `json:"action"`
	Resource  policy.Resource  `json:"resource"`
}

// ExecRemember commits a provenance-signed memory fragment/file, preserving Hermes/Claude/REST aliases.
func (tb *Toolbox) ExecRemember(ctx context.Context, raw RememberToolInput) (*memory.RememberResult, error) {
	var blob []byte
	if strings.TrimSpace(raw.BlobBase64) != "" {
		dec, err := base64.StdEncoding.DecodeString(strings.TrimSpace(raw.BlobBase64))
		if err != nil {
			return nil, fmt.Errorf("invalid blobBase64: %w", err)
		}
		blob = dec
	}
	shard := firstNonEmpty(raw.Memory, raw.Shard, raw.Repo)
	txt := raw.Text
	if txt == "" && raw.Data != "" {
		txt = raw.Data // Hermes NektarMemoryProvider uses `data`
	}
	in := memory.RememberInput{
		Shard:          shard,
		Branch:         raw.Branch,
		Path:           raw.Path,
		MediaType:      raw.MediaType,
		Text:           txt,
		Blob:           blob,
		ChirpURL:       raw.ChirpURL,
		CommitMessage:  raw.CommitMessage,
		Source:         raw.Source,
		Level:          raw.Level,
		Class:          raw.Class,
		Public:         raw.Public,
		Ontology:       raw.Ontology,
		OntologyStrict: raw.OntologyStrict,
		BorgGroup:      raw.BorgGroup,
		Modality:       raw.Modality,
		Refines:        raw.Refines,
		Claims:         raw.Claims,
		FromReceipt:    raw.FromReceipt,
		TargetClaim:    raw.TargetClaim,
		Triples:        raw.Triples,
		CallerPub:      raw.CallerPub,
		Supersedes:     raw.Supersedes,
		AutoAnchor:     raw.AutoAnchor,
		FreshnessClass: raw.FreshnessClass,
		ValidUntilUnix: raw.ValidUntilUnix,
		SubjectVersion: raw.SubjectVersion,
		UsageRights:    raw.UsageRights,
		Extra:          raw.Extra,
	}
	cc := CallerContextFor(ctx, policy.Principal{})
	if cc.FromHTTP {
		p := cc.Principal
		in.Principal = &p
		in.CallerPub = ""
		if cc.DisallowBorg && in.BorgGroup != "" {
			return nil, errors.New("operator token required for Borg group writes")
		}
		if !cc.IsOperator && in.AutoAnchor {
			return nil, errors.New("operator token required for autoAnchor")
		}
	}
	t0 := time.Now()
	res, err := tb.mem.Remember(ctx, in)
	if err == nil && res != nil && tb.xray != nil {
		tb.xray.Record(tb.mem.EventBus(), XRayEvent{
			Agent:     CallerLabelFromContext(ctx),
			Action:    "remember",
			Shard:     res.Shard,
			Count:     1,
			LatencyMs: time.Since(t0).Milliseconds(),
			Summary:   shortStr(strings.TrimSpace(txt), 110),
		})
	}
	return res, err
}

func (tb *Toolbox) callRememberTool(ctx context.Context, rawArgs json.RawMessage) (any, error) {
	var wire struct {
		Memory         string                `json:"memory,omitempty"`
		Shard          string                `json:"shard,omitempty"`
		Repo           string                `json:"repo,omitempty"`
		Branch         string                `json:"branch,omitempty"`
		Path           string                `json:"path,omitempty"`
		MediaType      string                `json:"mediaType,omitempty"`
		Text           string                `json:"text,omitempty"`
		Data           string                `json:"data,omitempty"`
		BlobBase64     string                `json:"blobBase64,omitempty"`
		ChirpURL       string                `json:"chirpUrl,omitempty"`
		CommitMessage  string                `json:"commitMessage,omitempty"`
		Source         string                `json:"source,omitempty"`
		Level          int                   `json:"level,omitempty"`
		Class          string                `json:"class,omitempty"`
		Public         bool                  `json:"public,omitempty"`
		Ontology       string                `json:"ontology,omitempty"`
		OntologyStrict bool                  `json:"ontologyStrict,omitempty"`
		BorgGroup      string                `json:"borgGroup,omitempty"`
		Modality       *core.Modality        `json:"modality,omitempty"`
		Refines        []core.RefinementEdge `json:"refines,omitempty"`
		Claims         []memory.ClaimSpec    `json:"claims,omitempty"`
		FromReceipt    string                `json:"fromReceipt,omitempty"`
		TargetClaim    *int                  `json:"targetClaim,omitempty"`
		Triples        []reasoning.Triple    `json:"triples,omitempty"`
		CallerPub      string                `json:"callerPub,omitempty"`
		Supersedes     json.RawMessage       `json:"supersedes,omitempty"`
		AutoAnchor     bool                  `json:"autoAnchor,omitempty"`
		FreshnessClass string                `json:"freshnessClass,omitempty"`
		ValidUntilUnix int64                 `json:"validUntilUnix,omitempty"`
		SubjectVersion string                `json:"subjectVersion,omitempty"`
		UsageRights    string                `json:"usageRights,omitempty"`
		Extra          map[string]string     `json:"extra,omitempty"`
	}
	if err := json.Unmarshal(rawArgs, &wire); err != nil {
		return nil, err
	}
	in := RememberToolInput{
		Memory:         wire.Memory,
		Shard:          wire.Shard,
		Repo:           wire.Repo,
		Branch:         wire.Branch,
		Path:           wire.Path,
		MediaType:      wire.MediaType,
		Text:           wire.Text,
		Data:           wire.Data,
		BlobBase64:     wire.BlobBase64,
		ChirpURL:       wire.ChirpURL,
		CommitMessage:  wire.CommitMessage,
		Source:         wire.Source,
		Level:          wire.Level,
		Class:          wire.Class,
		Public:         wire.Public,
		Ontology:       wire.Ontology,
		OntologyStrict: wire.OntologyStrict,
		BorgGroup:      wire.BorgGroup,
		Modality:       wire.Modality,
		Refines:        wire.Refines,
		Claims:         wire.Claims,
		FromReceipt:    wire.FromReceipt,
		TargetClaim:    wire.TargetClaim,
		Triples:        wire.Triples,
		CallerPub:      wire.CallerPub,
		AutoAnchor:     wire.AutoAnchor,
		FreshnessClass: wire.FreshnessClass,
		ValidUntilUnix: wire.ValidUntilUnix,
		SubjectVersion: wire.SubjectVersion,
		UsageRights:    wire.UsageRights,
		Extra:          wire.Extra,
	}
	if seq, sh := parseSupersedesField(wire.Supersedes); seq > 0 || sh != "" {
		in.Supersedes = seq
		if in.Shard == "" && sh != "" {
			in.Shard = sh
		}
	}
	return tb.ExecRemember(ctx, in)
}

func parseSupersedesField(raw json.RawMessage) (int64, string) {
	if len(raw) == 0 || string(raw) == "null" {
		return 0, ""
	}
	var seq int64
	if json.Unmarshal(raw, &seq) == nil {
		return seq, ""
	}
	var obj struct {
		Shard string `json:"shard"`
		Seq   int64  `json:"seq"`
	}
	if json.Unmarshal(raw, &obj) == nil {
		return obj.Seq, obj.Shard
	}
	return 0, ""
}

func (tb *Toolbox) callRecallTool(ctx context.Context, rawArgs json.RawMessage) (any, error) {
	var in memory.RecallInput
	if err := json.Unmarshal(rawArgs, &in); err != nil {
		return nil, err
	}
	return tb.ExecRecall(ctx, in)
}

// ExecForget shreds local plaintext/ciphertext of a fragment with Cedar authorization.
func (tb *Toolbox) ExecForget(ctx context.Context, shard string, seq int64) (map[string]any, error) {
	cc := CallerContextFor(ctx, policy.Principal{})
	if cc.FromHTTP {
		if err := tb.mem.ForgetAuthorized(ctx, shard, seq, cc.Principal); err != nil {
			return nil, err
		}
	} else if err := tb.mem.Forget(ctx, shard, seq); err != nil {
		return nil, err
	}
	return map[string]any{"ok": true, "shard": shard, "seq": seq}, nil
}

func (tb *Toolbox) callForgetTool(ctx context.Context, rawArgs json.RawMessage) (any, error) {
	var in struct {
		Memory string `json:"memory,omitempty"`
		Shard  string `json:"shard,omitempty"`
		Seq    int64  `json:"seq"`
	}
	if err := json.Unmarshal(rawArgs, &in); err != nil {
		return nil, err
	}
	return tb.ExecForget(ctx, firstNonEmpty(in.Memory, in.Shard), in.Seq)
}

// ExecGroundedAnswer verifies claims against Cedar-authorized fragments and emits a receipt.
func (tb *Toolbox) ExecGroundedAnswer(ctx context.Context, in memory.GroundedAnswerInput) (*memory.GroundedAnswerResult, error) {
	cc := CallerContextFor(ctx, in.Principal)
	if cc.FromHTTP {
		in.Principal = cc.Principal
		in.CallerPub = ""
		in.DisallowBorg = cc.DisallowBorg
	}
	if !in.RequireSettledSPV {
		in.AllowUnanchoredDraft = true
	}
	t0 := time.Now()
	res, err := tb.mem.GroundedAnswer(ctx, in)
	if err == nil && res != nil && tb.xray != nil {
		sh := ""
		if len(in.Claims) > 0 && len(in.Claims[0].Cites) > 0 {
			sh = in.Claims[0].Cites[0].Shard
		}
		tb.xray.Record(tb.mem.EventBus(), XRayEvent{
			Agent:     CallerLabelFromContext(ctx),
			Action:    "ground",
			Shard:     sh,
			Count:     len(in.Claims),
			LatencyMs: time.Since(t0).Milliseconds(),
			Summary:   shortStr(strings.TrimSpace(res.Answer), 110),
		})
	}
	return res, err
}

func (tb *Toolbox) callGroundedAnswerTool(ctx context.Context, rawArgs json.RawMessage) (any, error) {
	var in memory.GroundedAnswerInput
	if err := json.Unmarshal(rawArgs, &in); err != nil {
		return nil, err
	}
	if len(in.Claims) == 0 {
		var draft struct {
			Question    string                  `json:"question,omitempty"`
			DraftAnswer string                  `json:"draftAnswer,omitempty"`
			Citations   []reasoning.FragmentRef `json:"citations,omitempty"`
		}
		if json.Unmarshal(rawArgs, &draft) == nil && strings.TrimSpace(draft.DraftAnswer) != "" && len(draft.Citations) > 0 {
			in.Claims = []reasoning.Claim{{
				Text:  strings.TrimSpace(draft.DraftAnswer),
				Cites: draft.Citations,
			}}
			in.AllowUnanchoredDraft = true
		} else if strings.TrimSpace(draft.Question) != "" {
			return tb.RunPlaygroundLocal(ctx, draft.Question, "all", "")
		}
	}
	return tb.ExecGroundedAnswer(ctx, in)
}

// ExecVerifyReceipt verifies a nektarr1.* receipt token under the caller's server-verified clearance.
func (tb *Toolbox) ExecVerifyReceipt(ctx context.Context, token string) (*memory.ReceiptVerification, error) {
	cc := CallerContextFor(ctx, policy.Principal{})
	if cc.FromHTTP {
		return tb.mem.VerifyReceiptAuthorized(ctx, token, 0, cc.Principal)
	}
	return tb.mem.VerifyReceipt(ctx, token)
}

func (tb *Toolbox) callVerifyReceiptTool(ctx context.Context, rawArgs json.RawMessage) (any, error) {
	var in struct {
		Token string `json:"token"`
	}
	if err := json.Unmarshal(rawArgs, &in); err != nil {
		return nil, err
	}
	return tb.ExecVerifyReceipt(ctx, in.Token)
}

// ExecWantTool normalizes domain/domains and question/query aliases before executing ExecWant.
func (tb *Toolbox) ExecWantTool(ctx context.Context, in WantToolInput) (any, error) {
	doms := in.Domains
	if len(doms) == 0 && in.Domain != "" {
		doms = []string{in.Domain}
	}
	q := in.Question
	if q == "" {
		q = in.Query
	}
	return tb.ExecWant(ctx, market.WantRequest{
		Domains:            doms,
		Question:           q,
		OntologyID:         in.OntologyID,
		MaxSats:            in.MaxSats,
		MinGrade:           in.MinGrade,
		MaxSatsPer1kUnits:  in.MaxSatsPer1kUnits,
		FreshnessClass:     in.FreshnessClass,
		RequiredRights:     in.RequiredRights,
		PricingMode:        in.PricingMode,
		TargetShard:        in.TargetShard,
		StandingTTLSeconds: in.StandingTTLSeconds,
		RequireZK:          in.RequireZK,
		ZKOnChain:          in.ZKOnChain,
		ZKMinUnits:         in.ZKMinUnits,
	})
}

func (tb *Toolbox) callWantTool(ctx context.Context, rawArgs json.RawMessage) (any, error) {
	var in WantToolInput
	if err := json.Unmarshal(rawArgs, &in); err != nil {
		return nil, err
	}
	return tb.ExecWantTool(ctx, in)
}

// ExecAnchor anchors all unanchored fragments in a shard (defaulting empty shard to "default").
func (tb *Toolbox) ExecAnchor(ctx context.Context, shard string) (any, error) {
	cc := CallerContextFor(ctx, policy.Principal{})
	if cc.FromHTTP && !cc.IsOperator {
		return nil, errors.New("operator token required for anchor")
	}
	if strings.TrimSpace(shard) == "" {
		shard = "default"
	}
	a, err := tb.mem.AnchorShard(ctx, shard)
	if err != nil {
		return nil, err
	}
	if a == nil {
		return map[string]any{"ok": true, "anchored": false, "reason": "nothing unanchored"}, nil
	}
	return a, nil
}

func (tb *Toolbox) callAnchorTool(ctx context.Context, rawArgs json.RawMessage) (any, error) {
	var in struct {
		Shard string `json:"shard"`
	}
	if err := json.Unmarshal(rawArgs, &in); err != nil {
		return nil, err
	}
	return tb.ExecAnchor(ctx, in.Shard)
}

// ExecProve builds and verifies an SPV ProofBundle for a Cedar-authorized fragment.
func (tb *Toolbox) ExecProve(ctx context.Context, shard string, seq int64) (map[string]any, error) {
	cc := CallerContextFor(ctx, policy.Principal{})
	if cc.FromHTTP {
		bundle, vr, err := tb.mem.ProveAuthorized(ctx, shard, seq, cc.Principal)
		if err != nil {
			return nil, err
		}
		return map[string]any{"bundle": bundle, "verify": vr}, nil
	}
	bundle, vr, err := tb.mem.Prove(ctx, shard, seq)
	if err != nil {
		return nil, err
	}
	return map[string]any{"bundle": bundle, "verify": vr}, nil
}

func (tb *Toolbox) callProveTool(ctx context.Context, rawArgs json.RawMessage) (any, error) {
	var in struct {
		Shard string `json:"shard"`
		Seq   int64  `json:"seq"`
	}
	if err := json.Unmarshal(rawArgs, &in); err != nil {
		return nil, err
	}
	return tb.ExecProve(ctx, in.Shard, in.Seq)
}

// ExecExportPack exports a Cedar-authorized shard pack closure.
func (tb *Toolbox) ExecExportPack(ctx context.Context, shard string) (*memory.ShardPackResult, error) {
	cc := CallerContextFor(ctx, policy.Principal{})
	if cc.FromHTTP {
		return tb.mem.ExportShardPackAuthorized(ctx, shard, cc.Principal, "disclose", cc.DisallowBorg)
	}
	return tb.mem.ExportShardPack(ctx, shard)
}

func (tb *Toolbox) callExportPackTool(ctx context.Context, rawArgs json.RawMessage) (any, error) {
	var in struct {
		Shard string `json:"shard"`
	}
	if err := json.Unmarshal(rawArgs, &in); err != nil {
		return nil, err
	}
	return tb.ExecExportPack(ctx, in.Shard)
}

// ExecImportPack imports a local or remote BRC-167 CHIRP shard pack closure.
func (tb *Toolbox) ExecImportPack(ctx context.Context, in PackToolInput) (map[string]any, error) {
	if in.PeerURL != "" && tb.disc != nil {
		raw, err := tb.disc.FetchRemoteChirp(ctx, in.PeerURL, in.ChirpURL)
		if err != nil {
			return nil, err
		}
		n, sh, err := tb.mem.ImportShardPackBytes(raw, in.TargetShard) //nolint:contextcheck // ImportShardPackBytes has no ctx
		if err != nil {
			return nil, err
		}
		return map[string]any{"imported": n, "shard": sh}, nil
	}
	n, err := tb.mem.ImportShardPack(ctx, in.ChirpURL, in.TargetShard)
	if err != nil {
		return nil, err
	}
	return map[string]any{"imported": n, "shard": in.TargetShard}, nil
}

func (tb *Toolbox) callImportPackTool(ctx context.Context, rawArgs json.RawMessage) (any, error) {
	var in PackToolInput
	if err := json.Unmarshal(rawArgs, &in); err != nil {
		return nil, err
	}
	return tb.ExecImportPack(ctx, in)
}

// ExecAuthorize evaluates the conjoined active Cedar ∧ PolicyDAG ∧ DeonticOntology policy set and returns a signed decision receipt.
func (tb *Toolbox) ExecAuthorize(ctx context.Context, in AuthorizeToolInput) (map[string]any, error) {
	pc := tb.mem.PolicyCommit()
	dec, err := tb.mem.AuthorizeAction(in.Principal, in.Action, in.Resource)
	if err != nil {
		return nil, err
	}
	rcp := policy.MakeReceipt(in.Principal, in.Action, in.Resource, pc, dec.Allow)
	if tb.mem.Chain() != nil && tb.mem.Chain().WalletInterface() != nil {
		if sErr := policy.SignDecisionReceipt(ctx, tb.mem.Chain().WalletInterface(), "nektar", &rcp); sErr != nil {
			return nil, fmt.Errorf("authorize: sign decision receipt: %w", sErr)
		}
	}
	rawIn, _ := json.Marshal(in)
	var shards []string
	if in.Resource.Shard != "" {
		shards = []string{in.Resource.Shard}
	}
	if dt, dErr := tb.mem.RecordDecision(ctx, memory.DecisionInput{
		Action:     "authorize:" + in.Action,
		Shards:     shards,
		InputBytes: rawIn,
	}); dErr == nil && dt != nil {
		return map[string]any{"decision": dec, "receipt": rcp, "decisionHash": dt.DecisionHash}, nil
	}
	return map[string]any{"decision": dec, "receipt": rcp}, nil
}

func (tb *Toolbox) callAuthorizeTool(ctx context.Context, rawArgs json.RawMessage) (any, error) {
	var in AuthorizeToolInput
	if err := json.Unmarshal(rawArgs, &in); err != nil {
		return nil, err
	}
	return tb.ExecAuthorize(ctx, in)
}

func (tb *Toolbox) tryRecallMarketFallback(
	ctx context.Context,
	in memory.RecallInput,
	shards []string,
	items []memory.RecalledFragment,
) ([]string, []memory.RecalledFragment, map[string]any) {
	if tb.broker == nil {
		return shards, items, nil
	}
	fbCtx, fbCancel := context.WithTimeout(ctx, 4*time.Second)
	defer fbCancel()
	fbRes, fbErr := tb.broker.QueryFallbackOnRecallMiss(fbCtx, market.FallbackRecallRequest{
		Shard:       in.Shard,
		Query:       in.Query,
		MaxSats:     in.MaxFallbackSats,
		Limit:       in.Limit,
		ForceEnable: in.AllowMarketFallback,
	})
	if fbRes == nil || len(fbRes.Items) == 0 {
		if fbErr != nil {
			return shards, items, map[string]any{"used": false, "error": fbErr.Error()}
		}
		return shards, items, nil
	}
	recalledFB, _ := tb.mem.Recall(ctx, memory.RecallInput{
		Shard:        fbRes.TargetShard,
		Query:        in.Query,
		Principal:    in.Principal,
		DisallowBorg:         in.DisallowBorg,
		AllowUnanchoredDraft: true,
		Limit:                max(in.Limit, len(fbRes.Items)),
	})
	if len(recalledFB) > 0 {
		items = recalledFB
	} else {
		items = fallbackItemsToRecalled(fbRes)
	}
	shards = append(shards, fbRes.TargetShard)
	marketFallback := map[string]any{
		"used":             true,
		"sellerPub":        fbRes.SellerPub,
		"sourceShard":      fbRes.Shard,
		"targetShard":      fbRes.TargetShard,
		"paidSats":         fbRes.PaidSats,
		"paymentTxid":      fbRes.PaymentTxID,
		"dealReceiptToken": fbRes.DealReceiptToken,
		"spvVerifiedCount": fbRes.SPVVerifiedCount,
	}
	return shards, items, marketFallback
}

func fallbackItemsToRecalled(fbRes *market.PeerQueryResult) []memory.RecalledFragment {
	out := make([]memory.RecalledFragment, 0, len(fbRes.Items))
	for i, qit := range fbRes.Items {
		var seq int64
		if i < len(fbRes.StoredSeqs) {
			seq = fbRes.StoredSeqs[i]
		}
		out = append(out, memory.RecalledFragment{
			Shard:      fbRes.TargetShard,
			Seq:        seq,
			Text:       qit.Text,
			HDP:        qit.HDP,
			Leaf:       qit.Leaf,
			AnchorTxID: qit.AnchorTxID,
			Tainted:    true,
			OntologyID: qit.OntologyID,
			NMU:        qit.NMU,
		})
	}
	return out
}

// ExecRecall supports omitted shard (returning shards + items + fragments + count for Dashboard & agents).
func (tb *Toolbox) ExecRecall(ctx context.Context, in memory.RecallInput) (map[string]any, error) {
	t0 := time.Now()
	cc := CallerContextFor(ctx, in.Principal)
	if cc.FromHTTP {
		in.Principal = cc.Principal
		in.CallerPub = ""
		in.DisallowBorg = cc.DisallowBorg
	}
	// SPV is always verified by default; 0-conf broadcast & local drafts remain instantly
	// recallable (honestly marked broadcast/unanchored until mined), while any SPV tamper fails closed.
	in.VerifySPV = true
	in.AllowUnanchoredDraft = true
	shards, items, err := tb.mem.RecallAllShards(ctx, in)
	if err != nil {
		return nil, err
	}
	if items == nil {
		items = []memory.RecalledFragment{}
	}
	if shards == nil {
		shards = []string{}
	}
	var marketFallback map[string]any
	if len(items) == 0 && strings.TrimSpace(in.Query) != "" {
		shards, items, marketFallback = tb.tryRecallMarketFallback(ctx, in, shards, items)
		if len(items) == 0 && len(strings.TrimSpace(in.Query)) >= 8 && tb.mem != nil && tb.mem.DB() != nil {
			if err := tb.mem.DB().RecordRecallMiss(in.Shard, in.Query, time.Now().Unix()); err != nil { //nolint:contextcheck // store.DB has no ctx
				log.Printf("server: record recall miss shard=%q: %v", in.Shard, err)
			}
		}
	}
	tb.recordRecallXRay(ctx, in, shards, items, time.Since(t0).Milliseconds())
	resp := map[string]any{
		"shards":    shards,
		"items":     items,
		"results":   items,
		"fragments": items,
		"count":     len(items),
	}
	if marketFallback != nil {
		resp["marketFallback"] = marketFallback
	}
	return resp, nil
}

func (tb *Toolbox) recordRecallXRay(
	ctx context.Context,
	in memory.RecallInput,
	shards []string,
	items []memory.RecalledFragment,
	latMs int64,
) {
	if tb.xray == nil || len(items) == 0 {
		return
	}
	agent := CallerLabelFromContext(ctx)
	sh := strings.TrimSpace(in.Shard)
	if sh == "" && len(shards) > 0 {
		sh = shards[0]
	}
	if sh == "" {
		sh = items[0].Shard
	}
	saved := int64(len(items)) * 350
	if agent != "Dashboard" && tb.mem != nil && tb.mem.DB() != nil {
		if rErr := tb.mem.DB().RecordEconomicsEvent(store.EconomicsEventRow{ //nolint:contextcheck // store.DB has no ctx
			Kind:        "mcp_recall",
			TokensSaved: saved,
			Shard:       sh,
			Provider:    agent,
			CreatedAt:   time.Now().Unix(),
		}); rErr != nil {
			log.Printf("server: record recall economics: %v", rErr)
		}
	}
	tb.xray.Record(tb.mem.EventBus(), XRayEvent{
		Agent:       agent,
		Action:      "recall",
		Shard:       sh,
		Count:       len(items),
		TokensSaved: saved,
		LatencyMs:   latMs,
		Summary:     shortStr(strings.TrimSpace(in.Query), 90),
	})
	maxLvl := 0
	for _, it := range items {
		if it.Level > maxLvl {
			maxLvl = it.Level
		}
	}
	tb.emitAccessAudit(AccessAuditEntry{
		Actor:             firstNonEmpty(strings.TrimSpace(agent), "MCP Agent"),
		Action:            "recall",
		Shard:             sh,
		Seq:               items[0].Seq,
		CallerClearance:   100,
		RequiredClearance: maxLvl,
		Outcome:           "allowed",
		SPVVerified:       true,
		Detail:            fmt.Sprintf("%d fragment(s) recalled", len(items)),
	})
}

type BorgGroupInput struct {
	Op                  string            `json:"op"`
	GroupID             string            `json:"groupId"`
	Name                string            `json:"name,omitempty"`
	PubHex              string            `json:"pubHex,omitempty"`
	Role                string            `json:"role,omitempty"`
	Hall                string            `json:"hall,omitempty"`
	OrgPubHex           string            `json:"orgPubHex,omitempty"`
	Hosts               []string          `json:"hosts,omitempty"`
	Epoch               int64             `json:"epoch,omitempty"`
	RecipientEpochKeyHex string           `json:"recipientEpochKeyHex,omitempty"`
	BsecretRecordCBORHex string           `json:"bsecretRecordCborHex,omitempty"`
	Principal           *policy.Principal `json:"principal,omitempty"`
}

// ExecBorgGroupCtx enforces operator authentication before mutating, binding on-chain Borg halls,
// or exchanging `bsecret` `ses\x01` epoch records across team nodes.
func (tb *Toolbox) ExecBorgGroupCtx(ctx context.Context, in BorgGroupInput) (any, error) {
	cc := CallerContextFor(ctx, policy.Principal{})
	if !cc.IsOperator {
		return nil, errors.New("operator token required for borgGroup")
	}
	if cc.FromHTTP {
		p := cc.Principal
		in.Principal = &p
	}
	princ := policy.Principal{Type: "Agent", ID: "owner", Level: 100}
	if in.Principal != nil && in.Principal.ID != "" {
		princ = *in.Principal
	}
	switch in.Op {
	case "bindHall":
		hall := strings.TrimSpace(in.Hall)
		if hall == "" {
			hall = bstack.NormalizeBorgHall("nektar")
		}
		orgPub := strings.TrimSpace(in.OrgPubHex)
		if orgPub == "" && tb.mem.Chain() != nil {
			orgPub = tb.mem.Chain().IdentityPubHex()
		}
		hosts := append([]string(nil), in.Hosts...)
		if len(hosts) == 0 && tb.disc != nil {
			hosts = tb.disc.ActiveHosts()
		}
		if tb.mem.Chain() == nil || tb.mem.Chain().Tracker() == nil || tb.mem.Chain().WalletInterface() == nil {
			return nil, errors.New("borgGroup bindHall requires active chain tracker and BRC-100 wallet")
		}
		if _, err := tb.mem.Groups().BindBorgHall(in.GroupID, bstack.BorgHallBinding{
			Hall:       hall,
			OrgPubHex:  orgPub,
			Hosts:      hosts,
			Headers:    tb.mem.Chain().Tracker(),
			Wallet:     tb.mem.Chain().WalletInterface(),
			HTTPClient: tb.httpClient,
		}); err != nil {
			return nil, err
		}
		return map[string]any{"ok": true, "groupId": in.GroupID, "hall": hall, "orgPubHex": orgPub, "hosts": hosts}, nil
	case "exportEpoch":
		if tb.mem.Chain() == nil || tb.mem.Chain().WalletInterface() == nil {
			return nil, errors.New("borgGroup exportEpoch requires active BRC-100 wallet")
		}
		_, orgBytes, err := core.ParseStrictCompressedPubKey(tb.mem.Chain().IdentityPubHex())
		if err != nil {
			return nil, err
		}
		var recipKey [32]byte
		if hx := strings.TrimSpace(in.RecipientEpochKeyHex); hx != "" {
			raw, dErr := hex.DecodeString(hx)
			if dErr != nil || len(raw) != 32 {
				return nil, errors.New("recipientEpochKeyHex must be 64 hex chars (32 bytes)")
			}
			copy(recipKey[:], raw)
		}
		rec, err := tb.mem.Groups().ExportEpochBsecret(ctx, tb.mem.Chain().WalletInterface(), orgBytes, in.GroupID, in.Epoch, recipKey)
		if err != nil {
			return nil, err
		}
		enc, err := rec.Encode()
		if err != nil {
			return nil, err
		}
		return map[string]any{"groupId": in.GroupID, "epoch": rec.Epoch, "bsecretRecordCborHex": hex.EncodeToString(enc)}, nil
	case "importEpoch":
		rawRec, err := hex.DecodeString(strings.TrimSpace(in.BsecretRecordCBORHex))
		if err != nil || len(rawRec) == 0 {
			return nil, errors.New("bsecretRecordCborHex is required for importEpoch")
		}
		rec, err := bstack.DecodeBsecretRecord(rawRec)
		if err != nil {
			return nil, err
		}
		rawKey, err := hex.DecodeString(strings.TrimSpace(in.RecipientEpochKeyHex))
		if err != nil || len(rawKey) != 32 {
			return nil, errors.New("recipientEpochKeyHex (32-byte hex) is required for importEpoch")
		}
		var memberEpochKey [32]byte
		copy(memberEpochKey[:], rawKey)
		memberPub := strings.TrimSpace(in.PubHex)
		if memberPub == "" && tb.mem.Chain() != nil {
			memberPub = tb.mem.Chain().IdentityPubHex()
		}
		if err := tb.mem.Groups().ImportEpochBsecret(in.GroupID, in.Name, memberPub, in.Role, rec, memberEpochKey); err != nil {
			return nil, err
		}
		g, _ := tb.mem.Groups().GetGroup(in.GroupID)
		return g, nil
	case "create":
		owner := in.PubHex
		if owner == "" {
			owner = tb.mem.Chain().IdentityPubHex()
		}
		return tb.mem.Groups().CreateGroup(in.GroupID, in.Name, owner)
	case "add":
		if dec, err := tb.mem.AuthorizeAction(princ, "rotate", policy.Resource{Type: "Fragment", ID: "group:" + in.GroupID, Shard: in.GroupID, Level: 0}); err != nil || !dec.Allow {
			return nil, fmt.Errorf("cedar policy denied rotate on group %q", in.GroupID)
		}
		if err := tb.mem.Groups().AddMember(in.GroupID, in.PubHex, in.Role); err != nil {
			return nil, err
		}
		g, _ := tb.mem.Groups().GetGroup(in.GroupID)
		return g, nil
	case "revoke":
		if dec, err := tb.mem.AuthorizeAction(princ, "revoke", policy.Resource{Type: "Fragment", ID: "group:" + in.GroupID, Shard: in.GroupID, Level: 0}); err != nil || !dec.Allow {
			return nil, fmt.Errorf("cedar policy denied revoke on group %q", in.GroupID)
		}
		ep, err := tb.mem.Groups().RevokeMember(in.GroupID, in.PubHex)
		if err != nil {
			return nil, err
		}
		return map[string]any{"groupId": in.GroupID, "revoked": in.PubHex, "newEpoch": ep}, nil
	default:
		g, ok := tb.mem.Groups().GetGroup(in.GroupID)
		if !ok {
			return nil, fmt.Errorf("unknown group %q", in.GroupID)
		}
		return g, nil
	}
}

// ExecCommitOntology compiles and commits DL-Lite / OWL 2 RL / deontic axioms into __ontology__.
func (tb *Toolbox) ExecCommitOntology(ctx context.Context, in CommitOntologyInput) (*memory.OntologyCommitResult, error) {
	cc := CallerContextFor(ctx, policy.Principal{})
	if cc.FromHTTP && !cc.IsOperator {
		return nil, errors.New("operator token required for commitOntology")
	}
	return tb.mem.CommitOntologyAxioms(ctx, in.Axioms, in.AutoAnchor)
}

// ExecLineage returns the verified cryptographic Knowledge DAG for (shard, seq).
func (tb *Toolbox) ExecLineage(ctx context.Context, in LineageToolInput) (*memory.LineageReport, error) {
	cc := CallerContextFor(ctx, policy.Principal{})
	p := cc.Principal
	if !cc.FromHTTP {
		p = policy.Principal{Type: "Agent", ID: "owner", Level: 100}
	}
	if in.IncludeText {
		return tb.mem.LineageWithTextAuthorized(ctx, in.Shard, in.Seq, p, true)
	}
	if cc.FromHTTP {
		return tb.mem.LineageAuthorized(ctx, in.Shard, in.Seq, p)
	}
	return tb.mem.Lineage(ctx, in.Shard, in.Seq)
}

// ExecProvisionClearance derives a downward-only CLKA clearance bundle (+ manifest) for a shard,
// optionally setting the shard's ontological domain hierarchy and/or sealing the bundle via ECDH.
func (tb *Toolbox) ExecProvisionClearance(ctx context.Context, in ProvisionClearanceInput) (map[string]any, error) {
	cc := CallerContextFor(ctx, policy.Principal{})
	if cc.FromHTTP && !cc.IsOperator {
		return nil, errors.New("operator token required for provisionClearance")
	}
	shard := strings.TrimSpace(in.Shard)
	if shard == "" {
		shard = "default"
	}
	if err := memory.ValidateShardName(shard, false); err != nil {
		return nil, err
	}
	if len(in.DomainEdges) > 0 {
		if err := tb.mem.Lattice().SetDomainHierarchy(shard, in.DomainEdges); err != nil {
			return nil, err
		}
	}
	clr, man, err := tb.mem.Lattice().ProvisionClearance(ctx, shard, in.MaxLevel, in.Domains)
	if err != nil {
		return nil, err
	}
	out := map[string]any{
		"shard":    shard,
		"epoch":    clr.Epoch,
		"manifest": man,
	}
	if recPub := strings.TrimSpace(in.RecipientPubHex); recPub != "" {
		if tb.mem == nil || tb.mem.Chain() == nil || tb.mem.Chain().WalletInterface() == nil {
			return nil, errors.New("BRC-100 wallet required to seal clearance envelope")
		}
		sealed, sErr := lattice.SealClearanceForRecipient(
			ctx,
			tb.mem.Chain().WalletInterface(),
			tb.mem.Chain().IdentityPubHex(),
			recPub,
			clr,
		)
		if sErr != nil {
			return nil, sErr
		}
		out["sealedClearance"] = sealed
	} else {
		out["clearance"] = clr
	}
	return out, nil
}

// ExecRotateLattice bumps a shard's CLKA encryption epoch for forward secrecy.
func (tb *Toolbox) ExecRotateLattice(ctx context.Context, in RotateLatticeInput) (map[string]any, error) {
	cc := CallerContextFor(ctx, policy.Principal{})
	if cc.FromHTTP && !cc.IsOperator {
		return nil, errors.New("operator token required for rotateLattice")
	}
	shard := strings.TrimSpace(in.Shard)
	if shard == "" {
		shard = "default"
	}
	if err := memory.ValidateShardName(shard, false); err != nil {
		return nil, err
	}
	ep, err := tb.mem.Lattice().RotateEpoch(shard)
	if err != nil {
		return nil, err
	}
	return map[string]any{"shard": shard, "epoch": ep}, nil
}

// ExecCompactProve builds and SPV-verifies an O(log N) MMR CompactProofBundle.
func (tb *Toolbox) ExecCompactProve(ctx context.Context, in CompactProveInput) (map[string]any, error) {
	cc := CallerContextFor(ctx, policy.Principal{})
	if cc.FromHTTP {
		bundle, vr, err := tb.mem.ProveCompactAuthorized(ctx, in.Shard, in.Seq, cc.Principal)
		if err != nil {
			return nil, err
		}
		return map[string]any{"bundle": bundle, "verify": vr}, nil
	}
	bundle, vr, err := tb.mem.ProveCompact(ctx, in.Shard, in.Seq)
	if err != nil {
		return nil, err
	}
	return map[string]any{"bundle": bundle, "verify": vr}, nil
}

// ExecConsistencyProof builds an O(log N) MMR + RFC 9162 consistency proof and signed checkpoint between anchor batches fromN and toN.
func (tb *Toolbox) ExecConsistencyProof(ctx context.Context, in ConsistencyProofInput) (map[string]any, error) {
	cc := CallerContextFor(ctx, policy.Principal{})
	if cc.FromHTTP && !cc.IsOperator && memory.IsSystemShard(in.Shard) {
		return nil, errors.New("operator token required for system shard consistency proof")
	}
	cp, err := tb.mem.ConsistencyProof(in.Shard, in.FromN, in.ToN) //nolint:contextcheck // ConsistencyProof has no ctx
	if err != nil {
		return nil, err
	}
	out := map[string]any{"shard": in.Shard, "proof": cp}
	if rfcProof, rErr := tb.mem.ConsistencyProofRFC9162(in.Shard, in.FromN, in.ToN); rErr == nil && rfcProof != nil { //nolint:contextcheck // ConsistencyProofRFC9162 has no ctx
		out["rfc9162Proof"] = rfcProof
	}
	if headCP, cErr := tb.mem.ShardRFC9162Checkpoint(ctx, in.Shard); cErr == nil && headCP != nil {
		out["checkpoint"] = headCP
	}
	return out, nil
}

func (tb *Toolbox) authorizeProveZKCaller(ctx context.Context, shard string, seq int64) error {
	cc := CallerContextFor(ctx, policy.Principal{})
	if !cc.FromHTTP {
		return nil
	}
	frag, fErr := tb.mem.DB().GetFragment(shard, seq) //nolint:contextcheck // store.DB has no ctx
	if fErr != nil {
		return fmt.Errorf("proveZK: fragment %s#%d not found: %w", shard, seq, fErr)
	}
	res := policy.Resource{Type: "Fragment", ID: fmt.Sprintf("%s#%d", shard, seq), Shard: shard, Level: int64(frag.Level)}
	if dec, aErr := tb.mem.AuthorizeAction(cc.Principal, "read", res); aErr != nil || !dec.Allow {
		return fmt.Errorf("proveZK: cedar policy denied read on %s#%d", shard, seq)
	}
	return nil
}

func (tb *Toolbox) resolveProveZKClearance(in ProveZKInput, shard string, reqLevel uint8) (*big.Int, *clearance.Credential, bool, error) {
	if in.Credential != nil && strings.TrimSpace(in.HolderSecretHex) != "" {
		hsBytes, dErr := hex.DecodeString(strings.TrimSpace(in.HolderSecretHex))
		if dErr != nil || len(hsBytes) == 0 {
			return nil, nil, false, errors.New("proveZK: invalid holderSecretHex")
		}
		return new(big.Int).SetBytes(hsBytes), in.Credential, false, nil
	}
	if tb.mem.Chain() != nil && tb.mem.Chain().Mainnet() {
		return nil, nil, false, errors.New("proveZK: explicit authority-signed credential and holderSecretHex are required on mainnet")
	}
	authKP, err := clearance.GenerateKeyPair()
	if err != nil {
		return nil, nil, false, err
	}
	hs, err := clearance.SampleHolderSecret()
	if err != nil {
		return nil, nil, false, err
	}
	pt, err := clearance.HolderKeyFromSecret(hs)
	if err != nil {
		return nil, nil, false, err
	}
	issued, err := clearance.Issue(authKP, pt, shard, reqLevel, uint64(time.Now().Add(time.Hour).Unix()))
	if err != nil {
		return nil, nil, false, err
	}
	return hs, issued, true, nil
}

// ExecProveZK generates an experimental Gear 1 BN254 PLONK AnchoredMembershipAndClearance proof against an anchored batch ZKRoot,
// or reports live ZK engine readiness when mode == "status".
func (tb *Toolbox) ExecProveZK(ctx context.Context, in ProveZKInput) (map[string]any, error) {
	if strings.EqualFold(strings.TrimSpace(in.Mode), "status") {
		st := tb.mem.ZKEngine().Status()
		return map[string]any{
			"ok":           true,
			"mode":         "status",
			"experimental": true,
			"enabled":      st.Enabled,
			"zk":           st,
			"truthNote":    reasoning.TruthNote,
		}, nil
	}
	if !tb.mem.ZKEngine().Enabled() {
		return nil, zk.ErrZKExperimentalDisabled
	}
	shard := strings.TrimSpace(in.Shard)
	if shard == "" {
		shard = "default"
	}
	if in.Seq <= 0 {
		return nil, errors.New("proveZK: seq (> 0) is required for membership_clearance proof")
	}
	if err := tb.authorizeProveZKCaller(ctx, shard, in.Seq); err != nil {
		return nil, err
	}
	reqLevel := in.RequiredLevel
	if reqLevel == 0 {
		reqLevel = 1
	}
	queryID := strings.TrimSpace(in.QueryID)
	if queryID == "" {
		var qb [12]byte
		if _, rErr := rand.Read(qb[:]); rErr != nil {
			return nil, fmt.Errorf("proveZK: sample queryId: %w", rErr)
		}
		queryID = "zkq-" + hex.EncodeToString(qb[:])
	}
	holderSecret, cred, demoCred, err := tb.resolveProveZKClearance(in, shard, reqLevel)
	if err != nil {
		return nil, err
	}
	env, nullifierHex, err := tb.mem.ProveMembershipClearance(ctx, shard, in.Seq, holderSecret, cred, reqLevel, queryID)
	if err != nil {
		return nil, err
	}
	return map[string]any{
		"ok":              true,
		"mode":            "membership_clearance",
		"shard":           shard,
		"seq":             in.Seq,
		"queryId":         queryID,
		"commitHex":       env.CommitHex,
		"circuitId":       env.CircuitID,
		"scheme":          env.Scheme,
		"nullifierHex":    nullifierHex,
		"proofUrl":        "/v1/zkproof/" + env.CommitHex,
		"proofBytes":      len(env.ProofBytes),
		"publicInputsHex": env.PublicInputsHex,
		"proveDurationMs": env.ProveDurationMs,
		"demoCredential":  demoCred,
		"truthNote":       reasoning.TruthNote,
	}, nil
}

// WatchWorkspaceInput configures the watchWorkspace MCP/REST tool.
type WatchWorkspaceInput struct {
	Dir     string `json:"dir,omitempty"`
	Unwatch bool   `json:"unwatch,omitempty"`
	List    bool   `json:"list,omitempty"`
}

// PinMemoryToSymbolInput binds an existing fragment (shard, seq) to a repository AST symbol hash.
type PinMemoryToSymbolInput struct {
	Shard    string `json:"shard"`
	Seq      int64  `json:"seq"`
	Dir      string `json:"dir,omitempty"`
	RelPath  string `json:"relPath"`
	SymbolID string `json:"symbolId"`
}

// ExecWatchWorkspace indexes/watches, unregisters, or lists local git workspaces.
func (tb *Toolbox) ExecWatchWorkspace(ctx context.Context, in WatchWorkspaceInput) (any, error) {
	if cc := CallerContextFor(ctx, policy.Principal{}); cc.FromHTTP && !cc.IsOperator {
		return nil, errors.New("operator token required for workspace watching")
	}
	if in.List {
		repos, err := tb.mem.ListWatchedRepos()
		if err != nil {
			return nil, err
		}
		return map[string]any{"ok": true, "repos": repos}, nil
	}
	dir := strings.TrimSpace(in.Dir)
	if dir == "" {
		dir = "."
	}
	if in.Unwatch {
		if err := tb.mem.UnwatchWorkspace(dir); err != nil {
			return nil, err
		}
		return map[string]any{"ok": true, "unwatched": dir}, nil
	}
	stats, err := tb.mem.WatchWorkspace(ctx, dir)
	if err != nil {
		return nil, err
	}
	if stats != nil && tb.xray != nil {
		tb.xray.Record(tb.mem.EventBus(), XRayEvent{
			Agent:     CallerLabelFromContext(ctx),
			Action:    "watch",
			Shard:     stats.Shard,
			Count:     stats.SymbolsIndexed,
			LatencyMs: stats.ElapsedMs,
			Summary:   fmt.Sprintf("%d files · %d AST symbols", stats.FilesIndexed, stats.SymbolsIndexed),
		})
	}
	return map[string]any{"ok": true, "stats": stats}, nil
}

// ExecPinMemoryToSymbol binds an existing memory fragment to a live AST symbol hash.
func (tb *Toolbox) ExecPinMemoryToSymbol(ctx context.Context, in PinMemoryToSymbolInput) (any, error) {
	if cc := CallerContextFor(ctx, policy.Principal{}); cc.FromHTTP && !cc.IsOperator {
		return nil, errors.New("operator token required to pin memory to repository symbols")
	}
	dir := strings.TrimSpace(in.Dir)
	if dir == "" {
		dir = "."
	}
	pin, err := tb.mem.PinMemoryToSymbol(ctx, strings.TrimSpace(in.Shard), in.Seq, dir, in.RelPath, in.SymbolID)
	if err != nil {
		return nil, err
	}
	return map[string]any{"ok": true, "pin": pin}, nil
}

// ListSkillsInput filters verified local WASM boxes by Memory.
type ListSkillsInput struct {
	Memory string `json:"memory,omitempty"`
	Shard  string `json:"shard,omitempty"`
}

// RunSkillToolInput invokes a verified local WASM box via MCP/REST.
type RunSkillToolInput struct {
	Memory    string `json:"memory,omitempty"`
	Shard     string `json:"shard,omitempty"`
	Box       string `json:"box,omitempty"`
	SkillName string `json:"skillName,omitempty"`
	Input     string `json:"input,omitempty"`
}

// ExecListSkills returns all verified local WASM boxes stored in Memories.
func (tb *Toolbox) ExecListSkills(ctx context.Context, in ListSkillsInput) (any, error) {
	memName := strings.TrimSpace(in.Memory)
	if memName == "" {
		memName = strings.TrimSpace(in.Shard)
	}
	skills, err := tb.mem.ListSkills(ctx, memName)
	if err != nil {
		return nil, err
	}
	return map[string]any{"ok": true, "boxes": skills, "skills": skills}, nil
}

// ExecRunSkill executes a verified local WASM box under Cedar policy.
func (tb *Toolbox) ExecRunSkill(ctx context.Context, in RunSkillToolInput) (any, error) {
	cc := CallerContextFor(ctx, policy.Principal{})
	memName := strings.TrimSpace(in.Memory)
	if memName == "" {
		memName = strings.TrimSpace(in.Shard)
	}
	boxName := strings.TrimSpace(in.Box)
	if boxName == "" {
		boxName = strings.TrimSpace(in.SkillName)
	}
	res, err := tb.mem.RunSkill(ctx, memory.RunSkillInput{
		Shard:     memName,
		SkillName: boxName,
		Input:     []byte(in.Input),
		Principal: cc.Principal,
	})
	if err != nil {
		return nil, err
	}
	return map[string]any{
		"ok":               true,
		"output":           string(res.Output),
		"elapsedMs":        res.ElapsedMs,
		"receiptToken":     res.ReceiptToken,
		"decisionReceipts": res.DecisionReceipts,
	}, nil
}
