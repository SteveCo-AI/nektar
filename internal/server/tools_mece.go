package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/kryptokrates/nektar/internal/contracts"
	"github.com/kryptokrates/nektar/internal/core"
	"github.com/kryptokrates/nektar/internal/ingest"
	"github.com/kryptokrates/nektar/internal/market"
	"github.com/kryptokrates/nektar/internal/memory"
	"github.com/kryptokrates/nektar/internal/policy"
	"github.com/kryptokrates/nektar/internal/reasoning"
	"github.com/kryptokrates/nektar/internal/sandbox"
)

// --- Lean MECE MCP Input Structs (10 agent + 2 operator = 12 total) ---
// These omit HTTP-discarded auth fields (principal, callerPub), redundant aliases (shard/repo),
// and unused nested structs so MCP tools/list stays compact (~2.8k tokens vs ~10.5k before).

type MCPRecallInput struct {
	Memory            string `json:"memory,omitempty" jsonschema:"Memory name (omit for all)"`
	Query             string `json:"query,omitempty" jsonschema:"Search query"`
	Limit             int    `json:"limit,omitempty" jsonschema:"Max results"`
	Branch            string `json:"branch,omitempty" jsonschema:"Branch (default main)"`
	AtCommit          string `json:"atCommit,omitempty" jsonschema:"Commit hash or anchor/<N>"`
	IncludeSuperseded bool   `json:"includeSuperseded,omitempty" jsonschema:"Include superseded revisions"`
	IncludeCode       bool   `json:"includeCode,omitempty" jsonschema:"Include repo-* code shards"`
	LineageSeq        int64  `json:"lineageSeq,omitempty" jsonschema:"Return DAG lineage for seq"`
	IncludeText       bool   `json:"includeText,omitempty" jsonschema:"Include plaintext in lineage"`
}

type MCPEdgeSpec struct {
	Memory      string `json:"memory,omitempty" jsonschema:"Target Memory"`
	Seq         int64  `json:"seq" jsonschema:"Target seq"`
	Claim       *int   `json:"claim,omitempty" jsonschema:"Target 0-based claim index"`
	SourceClaim *int   `json:"sourceClaim,omitempty" jsonschema:"Source 0-based claim index"`
	Kind        string `json:"kind,omitempty" jsonschema:"derived_from|refines|supersedes|qualifies|contradicts|corroborates"`
	Reason      string `json:"reason,omitempty" jsonschema:"Edge rationale"`
}

type MCPRememberInput struct {
	Memory        string        `json:"memory" jsonschema:"Target Memory name"`
	Text          string        `json:"text,omitempty" jsonschema:"Fact, note, or file content"`
	Claims        []string      `json:"claims,omitempty" jsonschema:"Explicit atomic claims"`
	FromReceipt   string        `json:"fromReceipt,omitempty" jsonschema:"nektarr1.* receipt to store as derived vertex"`
	Refines       []MCPEdgeSpec `json:"refines,omitempty" jsonschema:"Parent/premise AORG edges"`
	Path          string        `json:"path,omitempty" jsonschema:"File path inside Memory"`
	Branch        string        `json:"branch,omitempty" jsonschema:"Branch (default main)"`
	CommitMessage string        `json:"commitMessage,omitempty" jsonschema:"Revision message"`
	Source        string        `json:"source,omitempty" jsonschema:"Originator/source label"`
	Public        bool          `json:"public,omitempty" jsonschema:"Public plaintext (default false = CLKA)"`
	AutoAnchor    bool          `json:"autoAnchor,omitempty" jsonschema:"Anchor immediately on BSV"`
	Supersedes    int64         `json:"supersedes,omitempty" jsonschema:"Prior seq superseded"`
	Contradicts   int64         `json:"contradicts,omitempty" jsonschema:"Prior seq contradicted"`
	TargetClaim   *int          `json:"targetClaim,omitempty" jsonschema:"0-based claim index for supersedes/contradicts"`
	BlobBase64    string        `json:"blobBase64,omitempty" jsonschema:"Base64 binary payload"`
	MediaType     string        `json:"mediaType,omitempty" jsonschema:"Binary MIME type"`
	BorgGroup     string        `json:"borgGroup,omitempty" jsonschema:"BRC-369 Borg group ID"`
}

type MCPCite struct {
	Shard string `json:"shard" jsonschema:"Cited Memory"`
	Seq   int64  `json:"seq" jsonschema:"Cited seq"`
	Claim *int   `json:"claim,omitempty" jsonschema:"0-based claim index"`
}

type MCPQuoteCite struct {
	Quote string `json:"quote" jsonschema:"Verbatim quote"`
	Shard string `json:"shard" jsonschema:"Cited Memory"`
	Seq   int64  `json:"seq" jsonschema:"Cited seq"`
	Claim *int   `json:"claim,omitempty" jsonschema:"0-based claim index"`
}

type MCPClaim struct {
	Text    string         `json:"text" jsonschema:"Atomic factual claim"`
	Literal string         `json:"literal,omitempty" jsonschema:"Mangle Datalog goal atom"`
	Cites   []MCPCite      `json:"cites" jsonschema:"Cited fragment/claim refs"`
	Quotes  []MCPQuoteCite `json:"quotes,omitempty" jsonschema:"Supporting verbatim quotes"`
}

type MCPGroundedAnswerInput struct {
	Claims               []MCPClaim `json:"claims,omitempty" jsonschema:"Claims grounded to recalled fragments"`
	Question             string     `json:"question,omitempty" jsonschema:"Factual question to auto-recall and ground"`
	Scope                string     `json:"scope,omitempty" jsonschema:"all|mine|bought"`
	Memory               string     `json:"memory,omitempty" jsonschema:"Memory filter for question"`
	Mode                 string     `json:"mode,omitempty" jsonschema:"remove (default)|flag"`
	AutoAnchor           bool       `json:"autoAnchor,omitempty" jsonschema:"Anchor receipt on BSV"`
	AllowUnanchoredDraft bool       `json:"allowUnanchoredDraft,omitempty" jsonschema:"Allow unanchored drafts"`
	RequireSettledSPV    bool       `json:"requireSettledSPV,omitempty" jsonschema:"Require mined SPV proofs"`
	PrivateMode          bool       `json:"privateMode,omitempty" jsonschema:"[Experimental] Gear 1 PLONK ZK attestation (--enable-zk)"`
	IncludeBundle        bool       `json:"includeBundle,omitempty" jsonschema:"Include .receipt.json AuditBundle"`
	PersistDerived       bool       `json:"persistDerived,omitempty" jsonschema:"Persist answer as derived vertex"`
	DerivedMemory        string     `json:"derivedMemory,omitempty" jsonschema:"Target Memory for derived vertex"`
	CallerClearance      *int       `json:"callerClearance,omitempty" jsonschema:"Max clearance level"`
	AllowUnanchored      *bool      `json:"allowUnanchored,omitempty" jsonschema:"Allow unsealed drafts"`
	ProofMode            string     `json:"proofMode,omitempty" jsonschema:"exact (default)|derivation|zk_private"`
	PinnedSnapshot       *bool      `json:"pinnedSnapshot,omitempty" jsonschema:"Pin recall to current snapshot root"`
}

type MCPVerifyInput struct {
	Action          string   `json:"action,omitempty" jsonschema:"receipt (default)|prove|spv|compact|consistency|fields|claims|zk"`
	Token           string   `json:"token,omitempty" jsonschema:"nektarr1.* or nektarx1.* receipt token"`
	Query           string   `json:"query,omitempty" jsonschema:"Query/claim to prove into .receipt.json (action=prove)"`
	Memory          string   `json:"memory,omitempty" jsonschema:"Memory filter"`
	Seq             int64    `json:"seq,omitempty" jsonschema:"Fragment seq"`
	Claim           *int     `json:"claim,omitempty" jsonschema:"0-based claim index (action=prove)"`
	Claims          []int    `json:"claims,omitempty" jsonschema:"0-based claim indices (action=claims|fields)"`
	AllowUnanchored bool     `json:"allowUnanchored,omitempty" jsonschema:"Allow unanchored draft (action=prove)"`
	FromN           int64    `json:"fromN,omitempty" jsonschema:"Start anchor batch"`
	ToN             int64    `json:"toN,omitempty" jsonschema:"End anchor batch"`
	Fields          []string `json:"fields,omitempty" jsonschema:"MPE fields (action=fields)"`
	ZKMode          string   `json:"zkMode,omitempty" jsonschema:"[Experimental] membership_clearance|status"`
	Level           uint8    `json:"level,omitempty" jsonschema:"[Experimental] Clearance level for ZK proof"`
}

type MCPMemoryInput struct {
	Action        string                `json:"action" jsonschema:"list|read|tree|log|show|diff|blame|branch|fork|merge|revert|cherryPick|tag|bisect|rm|forget|anchor|export|import|ingest|watch|unwatch|pinSymbol"`
	Memory        string                `json:"memory,omitempty" jsonschema:"Target Memory name"`
	Branch        string                `json:"branch,omitempty" jsonschema:"Branch name (default main)"`
	SourceBranch  string                `json:"sourceBranch,omitempty" jsonschema:"Source branch for merge or fork"`
	Path          string                `json:"path,omitempty" jsonschema:"File path inside Memory for read/blame/rm/pinSymbol"`
	Commit        string                `json:"commit,omitempty" jsonschema:"Commit hash or ref for show/tree/revert/cherryPick/tag"`
	From          string                `json:"from,omitempty" jsonschema:"Base commit or goodRef for diff/bisect"`
	To            string                `json:"to,omitempty" jsonschema:"Head commit or badRef for diff/bisect"`
	Tag           string                `json:"tag,omitempty" jsonschema:"Tag name"`
	Message       string                `json:"message,omitempty" jsonschema:"Optional commit or tag message"`
	Seq           int64                 `json:"seq,omitempty" jsonschema:"Fragment seq for forget or pinSymbol"`
	Source        string                `json:"source,omitempty" jsonschema:"Local file/folder/git dir/URL/chirp URI for import/ingest/watch/unwatch"`
	CapsuleBase64 string                `json:"capsuleBase64,omitempty" jsonschema:"Base64-encoded .nkt Capsule for import"`
	Strategy      string                `json:"strategy,omitempty" jsonschema:"Merge or import conflict strategy"`
	DryRun        bool                  `json:"dryRun,omitempty" jsonschema:"Preview ingest without committing"`
	Limit         int                   `json:"limit,omitempty" jsonschema:"Result limit for log"`
	SymbolID      string                `json:"symbolId,omitempty" jsonschema:"AST symbol ID for pinSymbol"`
	CreatorHandle string                `json:"creatorHandle,omitempty" jsonschema:"Optional creator handle@domain for import"`
	ExtractedDocs []ingest.ExtractedDoc `json:"extractedDocs,omitempty" jsonschema:"Extracted rich documents for ingest"`
}

type MCPOntologyInput struct {
	Action       string `json:"action" jsonschema:"init|list|show|validate|extract|edges|review|align|commitAxioms"`
	Ontology     string `json:"ontology,omitempty" jsonschema:"Ontology domain or ID (e.g. finops or ont-finops)"`
	Memory       string `json:"memory,omitempty" jsonschema:"Target Memory or repo for extract/edges/init"`
	Seq          int64  `json:"seq,omitempty" jsonschema:"Fragment seq for extract"`
	YAML         string `json:"yaml,omitempty" jsonschema:"TBox YAML for init/validate"`
	Text         string `json:"text,omitempty" jsonschema:"Text for extract"`
	TripleHash   string `json:"tripleHash,omitempty" jsonschema:"Candidate edge hash for review"`
	Accept       *bool                     `json:"accept,omitempty" jsonschema:"Accept (true) or reject (false) a candidate edge during review"`
	Source       string `json:"source,omitempty" jsonschema:"Source ontology for align"`
	Target       string `json:"target,omitempty" jsonschema:"Target ontology for align"`
	Axioms     []reasoning.OntologyAxiom `json:"axioms,omitempty" jsonschema:"DL-Lite/OWL axioms for operator commitAxioms"`
	AutoAnchor bool                      `json:"autoAnchor,omitempty" jsonschema:"Anchor immediately"`
	Limit        int    `json:"limit,omitempty" jsonschema:"Maximum edges to return"`
}

type MCPMarketInput struct {
	Action                 string   `json:"action" jsonschema:"search|buy|sell|orders|orderCreate|orderSteer|orderCancel|deals|ticker|subscriptions|revokeSubscription"`
	Query                  string   `json:"query,omitempty" jsonschema:"Search query or buyer question"`
	Memory                 string   `json:"memory,omitempty" jsonschema:"Target Memory (buy/orderCreate) or source Memory (sell)"`
	Text                   string   `json:"text,omitempty" jsonschema:"Inline facts/runbook text to scrub, commit, anchor, and sell"`
	File                   string   `json:"file,omitempty" jsonschema:"Local file path to package and sell"`
	Domains                []string `json:"domains,omitempty" jsonschema:"Market discovery domains"`
	PriceSats              uint64   `json:"priceSats,omitempty" jsonschema:"Ask price in sats for sell"`
	MaxSats                uint64   `json:"maxSats,omitempty" jsonschema:"Max bid in sats for buy or orderCreate/orderSteer"`
	MaxTotalSats           uint64   `json:"maxTotalSats,omitempty" jsonschema:"Total satoshi budget for StandingOrder"`
	MinSettledDeals        int      `json:"minSettledDeals,omitempty" jsonschema:"Minimum seller settled deals"`
	OrderID                string   `json:"orderId,omitempty" jsonschema:"StandingOrder or subscription ID for steer/cancel/revoke"`
	Paused                 *bool    `json:"paused,omitempty" jsonschema:"Pause/resume flag for orderSteer"`
	Seller                 string   `json:"seller,omitempty" jsonschema:"Optional seller handle@domain or pubkey for buy"`
	Description            string   `json:"description,omitempty" jsonschema:"Offer summary shown to buyers"`
	ExportPath             string   `json:"exportPath,omitempty" jsonschema:"Optional local path to export .nkt Capsule on sell"`
	OntologyID             string   `json:"ontologyId,omitempty" jsonschema:"Optional ontology filter"`
	RequireTrustedOrBonded bool     `json:"requireTrustedOrBonded,omitempty" jsonschema:"Require EigenTrust trusted or bonded seller"`
	Limit                  int      `json:"limit,omitempty" jsonschema:"Max results for search"`
}

type MCPBoxInput struct {
	Action        string        `json:"action" jsonschema:"list|call|publish|pipeline"`
	Box           string        `json:"box,omitempty" jsonschema:"WASM Box name"`
	Memory        string        `json:"memory,omitempty" jsonschema:"Local Memory name for list/publish/pipeline"`
	Input         FlexJSONInput `json:"input,omitempty" jsonschema:"JSON object or string payload passed to Box stdin"`
	Query         string        `json:"query,omitempty" jsonschema:"Recall query for action=pipeline"`
	SellerURL     string        `json:"sellerUrl,omitempty" jsonschema:"Optional handle@domain or Hub/seller URL for remote Box call/pipeline"`
	MaxSats       uint64        `json:"maxSats,omitempty" jsonschema:"Maximum satoshis willing to pay (default 100)"`
	PriceSats     uint64        `json:"priceSats,omitempty" jsonschema:"Per-call satoshi price for publish"`
	WasmPath      string        `json:"wasmPath,omitempty" jsonschema:"Local .wasm file path for publish"`
	WasmBase64    string        `json:"wasmBase64,omitempty" jsonschema:"Base64-encoded .wasm bytes for publish"`
	Demo          bool          `json:"demo,omitempty" jsonschema:"Publish built-in deterministic demo Box"`
	ExecutionMode string        `json:"executionMode,omitempty" jsonschema:"hosted (default) | tee-only | both"`
	InputSchema   string        `json:"inputSchema,omitempty" jsonschema:"JSON Schema string for Box input validation"`
	OutputSchema  string        `json:"outputSchema,omitempty" jsonschema:"JSON Schema string for Box output validation"`
	Domains       []string      `json:"domains,omitempty" jsonschema:"Discovery domains"`
}

type MCPNetworkInput struct {
	Action  string `json:"action" jsonschema:"peers|joinHub|leaveHub|handleClaim|handleShow|handleResolve"`
	Hub     string `json:"hub,omitempty" jsonschema:"Hub domain or origin URL for joinHub/leaveHub"`
	Handle  string `json:"handle,omitempty" jsonschema:"Handle name or <name>@<domain> for handle actions"`
	Domain  string `json:"domain,omitempty" jsonschema:"Handle domain (default nektar.run)"`
	Refresh bool   `json:"refresh,omitempty" jsonschema:"Force fresh peer/Hub discovery"`
}

type MCPNodeInput struct {
	Action          string `json:"action,omitempty" jsonschema:"status (default) | fund | doctor | approvals"`
	Faucet          bool   `json:"faucet,omitempty" jsonschema:"Request testnet faucet drip (action=fund)"`
	Sync            bool   `json:"sync,omitempty" jsonschema:"Sync wallet UTXOs from chain (action=fund)"`
	Mainnet         bool   `json:"mainnet,omitempty" jsonschema:"Run mainnet pre-flight checks (action=doctor)"`
	Hub             bool   `json:"hub,omitempty" jsonschema:"Run Hub diagnostics (action=doctor)"`
	Network         string `json:"network,omitempty" jsonschema:"Target profile for UI switchNetwork (main|test|regtest)"`
	Confirm         string `json:"confirm,omitempty" jsonschema:"Deprecated no-op field kept for backwards compatibility"`
	MaxPerDaySats   uint64 `json:"maxPerDaySats,omitempty" jsonschema:"Daily SpendGuard cap in sats"`
	MaxFeePerTxSats uint64 `json:"maxFeePerTxSats,omitempty" jsonschema:"Per-tx SpendGuard fee cap in sats"`
	ApprovalID      string `json:"approvalId,omitempty" jsonschema:"Pending SpendPolicy approval ID"`
	Approve         bool   `json:"approve,omitempty" jsonschema:"Approve (true) or deny (false)"`
	SetKillSwitch   *bool  `json:"setKillSwitch,omitempty" jsonschema:"Toggle SpendPolicy KILL switch"`
	UICapToken      string `json:"uiCapToken,omitempty" jsonschema:"UI-only capability token for Wallet Switchboard actions"`
}

type MCPSecurityInput struct {
	Action          string                  `json:"action" jsonschema:"borg|clearance|rotateLattice|authorize|rotateKey|revokeKey"`
	Op              string                  `json:"op,omitempty" jsonschema:"Borg op: create|add|revoke|get|bindHall|exportEpoch|importEpoch"`
	GroupID         string                  `json:"groupId,omitempty" jsonschema:"Borg group ID"`
	Memory          string                  `json:"memory,omitempty" jsonschema:"Target Memory name for clearance/rotateLattice/authorize/rotateKey"`
	PubHex          string                  `json:"pubHex,omitempty" jsonschema:"Member, recipient, new owner, or revoked compressed secp256k1 pubkey hex"`
	GenesisPubHex   string                  `json:"genesisPubHex,omitempty" jsonschema:"Genesis pubkey hex for dual-signed RotationCert"`
	RotationCert    *contracts.RotationCert `json:"rotationCert,omitempty" jsonschema:"Dual-signed §19 RotationCert to append to __identity__"`
	Reason          string                  `json:"reason,omitempty" jsonschema:"Revocation reason for action=revokeKey"`
	AutoAnchor      bool                    `json:"autoAnchor,omitempty" jsonschema:"Anchor __identity__/__revocations__ immediately"`
	MaxLevel        int                     `json:"maxLevel,omitempty" jsonschema:"Max clearance level"`
	Domains         []string                `json:"domains,omitempty" jsonschema:"Clearance domains"`
	PrincipalID     string                  `json:"principalId,omitempty" jsonschema:"Principal ID for Cedar dry-run authorize"`
	PrincipalLevel  int64                   `json:"principalLevel,omitempty" jsonschema:"Principal clearance level for authorize"`
	AuthAction      string                  `json:"authAction,omitempty" jsonschema:"Cedar action name for authorize"`
	ResourceID      string                  `json:"resourceId,omitempty" jsonschema:"Cedar resource ID for authorize"`
}

// --- MECE Executors ---

func (tb *Toolbox) ExecRecallMECE(ctx context.Context, in MCPRecallInput) (any, error) {
	if in.LineageSeq > 0 {
		memName := strings.TrimSpace(in.Memory)
		if memName == "" {
			return nil, errors.New("recall: memory is required when lineageSeq > 0")
		}
		return tb.ExecLineage(ctx, LineageToolInput{
			Shard:       memName,
			Seq:         in.LineageSeq,
			IncludeText: in.IncludeText,
		})
	}
	return tb.ExecRecall(ctx, memory.RecallInput{
		Memory:            in.Memory,
		Query:             in.Query,
		Limit:             in.Limit,
		Branch:            in.Branch,
		AtCommit:          in.AtCommit,
		IncludeSuperseded: in.IncludeSuperseded,
		IncludeCode:       in.IncludeCode,
	})
}

func (tb *Toolbox) ExecRememberMECE(ctx context.Context, in MCPRememberInput) (any, error) {
	if in.Contradicts > 0 {
		return tb.ExecFeedbackContradicts(ctx, FeedbackContradictsInput{
			Shard:       in.Memory,
			Seq:         in.Contradicts,
			TargetClaim: in.TargetClaim,
			Reason:      in.Text,
		})
	}
	var claimSpecs []memory.ClaimSpec
	for _, ct := range in.Claims {
		if trimmed := strings.TrimSpace(ct); trimmed != "" {
			claimSpecs = append(claimSpecs, memory.ClaimSpec{Text: trimmed})
		}
	}
	var edges []core.RefinementEdge
	for _, es := range in.Refines {
		kind := core.RefinementKind(strings.ToLower(strings.TrimSpace(es.Kind)))
		if kind == "" {
			kind = core.RefinementDerivedFrom
		}
		tShard := strings.TrimSpace(es.Memory)
		if tShard == "" {
			tShard = strings.TrimSpace(in.Memory)
		}
		edges = append(edges, core.RefinementEdge{
			TargetShard: tShard,
			TargetSeq:   es.Seq,
			TargetClaim: es.Claim,
			SourceClaim: es.SourceClaim,
			Kind:        kind,
			Reason:      es.Reason,
		})
	}
	return tb.ExecRemember(ctx, RememberToolInput{
		Memory:        in.Memory,
		Text:          in.Text,
		Claims:        claimSpecs,
		FromReceipt:   in.FromReceipt,
		Refines:       edges,
		Path:          in.Path,
		Branch:        in.Branch,
		CommitMessage: in.CommitMessage,
		Source:        in.Source,
		Public:        in.Public,
		AutoAnchor:    in.AutoAnchor,
		Supersedes:    in.Supersedes,
		TargetClaim:   in.TargetClaim,
		BlobBase64:    in.BlobBase64,
		MediaType:     in.MediaType,
		BorgGroup:     in.BorgGroup,
	})
}

func (tb *Toolbox) ExecGroundedAnswerMECE(ctx context.Context, in MCPGroundedAnswerInput) (any, error) {
	if strings.EqualFold(strings.TrimSpace(in.ProofMode), "zk_private") {
		in.PrivateMode = true
	}
	if len(in.Claims) == 0 && strings.TrimSpace(in.Question) != "" {
		playRes, err := tb.RunPlaygroundLocalWithGates(ctx, in.Question, in.Scope, in.Memory, playgroundGateOpts{
			callerClearance: in.CallerClearance,
			allowUnanchored: in.AllowUnanchored,
		})
		if err != nil || playRes == nil {
			return playRes, err
		}
		if pm := strings.TrimSpace(in.ProofMode); pm != "" {
			playRes.ProofMode = pm
		}
		playRes.PinnedSnapshot = in.PinnedSnapshot
		tb.emitGroundedAudit(ctx, in.Memory, in.CallerClearance, playRes)
		if playRes.Grounded && playRes.ReceiptToken != "" && (in.PersistDerived || strings.TrimSpace(in.DerivedMemory) != "") {
			targetMem := firstNonEmpty(strings.TrimSpace(in.DerivedMemory), strings.TrimSpace(in.Memory), "default")
			remRes, rErr := tb.ExecRemember(ctx, RememberToolInput{
				Memory:      targetMem,
				FromReceipt: playRes.ReceiptToken,
				AutoAnchor:  in.AutoAnchor,
			})
			if rErr != nil {
				return nil, rErr
			}
			playRes.DerivedVertex = remRes
		}
		return playRes, nil
	}
	claims := make([]reasoning.Claim, 0, len(in.Claims))
	for _, c := range in.Claims {
		cites := make([]reasoning.FragmentRef, len(c.Cites))
		for i, ct := range c.Cites {
			cites[i] = reasoning.FragmentRef{
				Shard: ct.Shard,
				Seq:   ct.Seq,
				Claim: reasoning.ClaimSelectorFromPtr(ct.Claim),
			}
		}
		quotes := make([]reasoning.QuoteCite, len(c.Quotes))
		for i, qc := range c.Quotes {
			quotes[i] = reasoning.QuoteCite{
				Quote: qc.Quote,
				Shard: qc.Shard,
				Seq:   qc.Seq,
				Claim: reasoning.ClaimSelectorFromPtr(qc.Claim),
			}
		}
		claims = append(claims, reasoning.Claim{
			Text:    c.Text,
			Literal: c.Literal,
			Cites:   cites,
			Quotes:  quotes,
		})
	}
	res, err := tb.ExecGroundedAnswer(ctx, memory.GroundedAnswerInput{
		Claims:               claims,
		Mode:                 in.Mode,
		AutoAnchor:           in.AutoAnchor,
		AllowUnanchoredDraft: in.AllowUnanchoredDraft,
		RequireSettledSPV:    in.RequireSettledSPV,
		PrivateMode:          in.PrivateMode,
		PersistDerived:       in.PersistDerived,
		DerivedMemory:        in.DerivedMemory,
	})
	if err != nil || !in.IncludeBundle || res == nil || res.ReceiptToken == "" {
		return res, err
	}
	bundle, bErr := tb.ExecProveBundle(ctx, MCPVerifyInput{
		Action:          "prove",
		Token:           res.ReceiptToken,
		AllowUnanchored: in.AllowUnanchoredDraft,
	})
	if bErr != nil {
		return nil, bErr
	}
	raw, _ := json.Marshal(res)
	var out map[string]any
	_ = json.Unmarshal(raw, &out)
	if out == nil {
		out = map[string]any{}
	}
	out["bundle"] = bundle
	return out, nil
}

// ExecVerifyMECE handles receipt verification (both nektarr1.* Memory Receipts and nektarx1.* Box Receipts)
// plus standalone .receipt.json bundle generation (`action=prove`), SPV, MMR compact/consistency, MPE selective-disclosure, and BN254 PLONK ZK proofs.
func (tb *Toolbox) ExecVerifyMECE(ctx context.Context, in MCPVerifyInput) (any, error) {
	action := strings.ToLower(strings.TrimSpace(in.Action))
	if action == "" {
		action = "receipt"
	}
	switch action {
	case "receipt":
		tok := strings.TrimSpace(in.Token)
		if tok == "" {
			return nil, errors.New("verify: token is required for action=receipt")
		}
		if strings.HasPrefix(tok, sandbox.ExecutionReceiptPrefix) {
			return verifyBoxReceiptPayload(tok), nil
		}
		return tb.ExecVerifyReceipt(ctx, tok)
	case "prove", "bundle", "exportbundle":
		return tb.ExecProveBundle(ctx, in)
	case "spv":
		return tb.ExecProve(ctx, in.Memory, in.Seq)
	case "compact":
		return tb.ExecCompactProve(ctx, CompactProveInput{Shard: in.Memory, Seq: in.Seq})
	case "consistency":
		return tb.ExecConsistencyProof(ctx, ConsistencyProofInput{Shard: in.Memory, FromN: in.FromN, ToN: in.ToN})
	case "fields":
		fields := append([]string(nil), in.Fields...)
		for _, cIdx := range in.Claims {
			fields = append(fields, core.MPEClaimKey(cIdx))
		}
		return tb.ExecRepo(ctx, RepoToolInput{Action: "prove", Memory: in.Memory, Seq: in.Seq, Fields: fields})
	case "claims":
		cc := CallerContextFor(ctx, policy.Principal{})
		return tb.mem.ProveFragmentClaimsAuthorized(ctx, in.Memory, in.Seq, in.Claims, cc.Principal)
	case "zk":
		return tb.ExecProveZK(ctx, ProveZKInput{
			Mode:          in.ZKMode,
			Shard:         in.Memory,
			Seq:           in.Seq,
			RequiredLevel: in.Level,
		})
	default:
		return nil, fmt.Errorf("verify: unknown action %q (want receipt|prove|spv|compact|consistency|fields|zk)", in.Action)
	}
}

func (tb *Toolbox) proveExistingReceiptToken(ctx context.Context, token string, allowUnanchored bool) (*memory.AuditBundle, error) {
	ver, err := tb.ExecVerifyReceipt(ctx, token)
	if err != nil {
		return nil, fmt.Errorf("prove: verify receipt token: %w", err)
	}
	if ver == nil || ver.Receipt == nil {
		reason := "unknown receipt token"
		if ver != nil && ver.Reason != "" {
			reason = ver.Reason
		}
		return nil, fmt.Errorf("prove: invalid receipt token: %s", reason)
	}
	if err := tb.anchorRefsForProve(ctx, ver.Receipt.FragmentRefs, allowUnanchored); err != nil {
		return nil, err
	}
	return tb.mem.ExportAuditBundleWithOpts(ctx, token, memory.ExportAuditOptions{
		AutoAnchorLaw:   false,
		AllowUnanchored: allowUnanchored,
	})
}

func filterProveCandidates(items []memory.RecalledFragment, memFilter string, seq int64) []memory.RecalledFragment {
	var candidates []memory.RecalledFragment
	for _, it := range items {
		if memFilter == "" && it.Shard == "welcome" {
			continue
		}
		if memFilter != "" && it.Shard != memFilter {
			continue
		}
		if seq > 0 && it.Seq != seq {
			continue
		}
		if strings.TrimSpace(it.Text) == "" {
			continue
		}
		candidates = append(candidates, it)
	}
	return candidates
}

func formatProveAmbiguityError(target string, candidates []memory.RecalledFragment) error {
	var b strings.Builder
	fmt.Fprintf(&b, "prove: ambiguous query %q matched %d fragments (refusing to pick automatically):\n", target, len(candidates))
	limit := min(len(candidates), 10)
	for i := range limit {
		c := candidates[i]
		prev := strings.Join(strings.Fields(c.Text), " ")
		if len(prev) > 96 {
			prev = prev[:96] + "…"
		}
		fmt.Fprintf(&b, "  - %s#%d: %q\n", c.Shard, c.Seq, prev)
	}
	if len(candidates) > limit {
		fmt.Fprintf(&b, "  … and %d more\n", len(candidates)-limit)
	}
	first := candidates[0]
	fmt.Fprintf(&b, "Disambiguate with: nektar prove %q -memory %s -seq %d -o receipt.json", target, first.Shard, first.Seq)
	return errors.New(b.String())
}

// ExecProveBundle resolves either an existing nektarr1.* receipt token or an unambiguous single memory fragment
// (failing closed on 0 or >1 candidate matches), auto-anchors unanchored citations on BSV (using Testnet starter
// fuel when balance is 0), and returns a standalone zero-SQLite AuditBundle (.receipt.json).
func (tb *Toolbox) ExecProveBundle(ctx context.Context, in MCPVerifyInput) (*memory.AuditBundle, error) {
	if tb == nil || tb.mem == nil {
		return nil, errors.New("prove: memory service unavailable")
	}
	target := strings.TrimSpace(in.Token)
	if target == "" {
		target = strings.TrimSpace(in.Query)
	}
	memFilter := strings.TrimSpace(in.Memory)

	if strings.HasPrefix(target, "nektarr1.") {
		return tb.proveExistingReceiptToken(ctx, target, in.AllowUnanchored)
	}
	if target == "" && (memFilter == "" || in.Seq <= 0) {
		return nil, errors.New("prove: provide a query, a nektarr1.* receipt token, or both -memory <name> and -seq <n>")
	}

	_, items, err := tb.mem.RecallAllShards(ctx, memory.RecallInput{
		Memory:               memFilter,
		Shard:                memFilter,
		Query:                target,
		Limit:                50,
		AllowUnanchoredDraft: true,
	})
	if err != nil {
		return nil, fmt.Errorf("prove: recall failed: %w", err)
	}
	candidates := filterProveCandidates(items, memFilter, in.Seq)
	if len(candidates) == 0 {
		if memFilter != "" && in.Seq > 0 {
			return nil, fmt.Errorf("prove: fragment %s#%d not found (or did not match query)", memFilter, in.Seq)
		}
		return nil, fmt.Errorf("prove: no matching memory found for %q", target)
	}
	if len(candidates) > 1 {
		return nil, formatProveAmbiguityError(target, candidates)
	}

	chosen := candidates[0]
	ref := reasoning.FragmentRef{Shard: chosen.Shard, Seq: chosen.Seq}
	quoteText := strings.TrimSpace(chosen.Text)
	quoteCite := reasoning.QuoteCite{
		Quote: quoteText,
		Shard: chosen.Shard,
		Seq:   chosen.Seq,
	}
	if in.Claim != nil {
		cIdx := *in.Claim
		if cIdx < 0 || cIdx >= len(chosen.Claims) {
			return nil, fmt.Errorf("prove: claim index %d out of range [0, %d) for %s#%d", cIdx, len(chosen.Claims), chosen.Shard, chosen.Seq)
		}
		selectedClaim := chosen.Claims[cIdx]
		if !selectedClaim.Active {
			return nil, fmt.Errorf("prove: claim %s#%d#%d is invalidated (superseded or contradicted)", chosen.Shard, chosen.Seq, cIdx)
		}
		ref.Claim = reasoning.ClaimAt(cIdx)
		ref.ClaimHash = selectedClaim.ClaimHash
		quoteText = strings.TrimSpace(selectedClaim.Text)
		quoteCite.Quote = quoteText
		quoteCite.Claim = reasoning.ClaimAt(cIdx)
	}
	if err := tb.anchorRefsForProve(ctx, []reasoning.FragmentRef{ref}, in.AllowUnanchored); err != nil {
		return nil, err
	}
	ga, err := tb.mem.GroundedAnswer(ctx, memory.GroundedAnswerInput{
		Claims: []reasoning.Claim{{
			Text:   quoteText,
			Cites:  []reasoning.FragmentRef{ref},
			Quotes: []reasoning.QuoteCite{quoteCite},
		}},
		AutoAnchor:           false,
		AllowUnanchoredDraft: in.AllowUnanchored,
	})
	if err != nil {
		return nil, fmt.Errorf("prove: ground claim against %s#%d: %w", chosen.Shard, chosen.Seq, err)
	}
	if ga == nil || ga.Ungrounded || ga.ReceiptToken == "" {
		return nil, fmt.Errorf("prove: failed to mint grounded receipt for %s#%d", chosen.Shard, chosen.Seq)
	}
	return tb.mem.ExportAuditBundleWithOpts(ctx, ga.ReceiptToken, memory.ExportAuditOptions{
		AutoAnchorLaw:   false,
		AllowUnanchored: in.AllowUnanchored,
	})
}

func (tb *Toolbox) anchorRefsForProve(ctx context.Context, refs []reasoning.FragmentRef, allowUnanchored bool) error {
	if len(refs) == 0 {
		return nil
	}
	needShards := make(map[string]bool)
	for _, ref := range refs {
		if ref.Shard == "" || ref.Seq <= 0 {
			continue
		}
		f, err := tb.mem.DB().GetFragment(ref.Shard, ref.Seq) //nolint:contextcheck // store.DB has no ctx
		if err != nil || f.Forgotten {
			return fmt.Errorf("prove: cited fragment %s#%d missing or forgotten", ref.Shard, ref.Seq)
		}
		if f.BatchN < 0 {
			needShards[ref.Shard] = true
		}
	}
	if len(needShards) == 0 {
		return nil
	}
	ch := tb.mem.Chain()
	if ch != nil && ch.Network() == "testnet" && ch.BalanceSats() == 0 && tb.disc != nil { //nolint:contextcheck // BalanceSats has no ctx
		_, _, _ = tb.disc.EnsureTestnetStarterFuel(ctx)
	}
	for sh := range needShards {
		if _, aErr := tb.mem.AnchorShard(ctx, sh); aErr != nil {
			if allowUnanchored {
				continue
			}
			addr := ""
			netName := "testnet"
			if ch != nil {
				addr, _ = ch.FundAddress()
				netName = ch.Network()
			}
			if netName == "memory" {
				return fmt.Errorf("cannot anchor %q on ephemeral memory chain across separate CLI processes (run `nektar serve -network memory` to keep the local chain alive, or pass --allow-unanchored): %w", sh, aErr)
			}
			if ch != nil && ch.BalanceSats() == 0 { //nolint:contextcheck // BalanceSats has no ctx
				return fmt.Errorf("cannot anchor %q on %s (0 spendable sats — fund %s via `nektar wallet fund`, or pass --allow-unanchored for a signed local draft): %w", sh, netName, addr, aErr)
			}
			return fmt.Errorf("anchor %q failed: %w", sh, aErr)
		}
	}
	return nil
}

func verifyBoxReceiptPayload(tok string) map[string]any {
	rcp, err := sandbox.VerifyExecutionReceipt(tok)
	if err != nil {
		return map[string]any{
			"ok":           false,
			"kind":         "box",
			"verdict":      "red",
			"receiptToken": tok,
			"reason":       err.Error(),
			"truthNote":    reasoning.TruthNote,
		}
	}
	return map[string]any{
		"ok":           true,
		"kind":         "box",
		"verdict":      "green",
		"receiptToken": tok,
		"receipt":      rcp,
		"truthNote":    reasoning.TruthNote,
	}
}

func (tb *Toolbox) ExecMemoryMECE(ctx context.Context, in MCPMemoryInput) (any, error) {
	action := strings.ToLower(strings.TrimSpace(in.Action))
	switch action {
	case "forget":
		return tb.ExecForget(ctx, in.Memory, in.Seq)
	case "anchor":
		return tb.ExecAnchor(ctx, in.Memory)
	case "import":
		return tb.ExecImportCapsule(ctx, ImportCapsuleInput{
			Source:        in.Source,
			CapsuleBase64: in.CapsuleBase64,
			Memory:        in.Memory,
			Branch:        in.Branch,
			Strategy:      in.Strategy,
			CreatorHandle: in.CreatorHandle,
		})
	case "ingest":
		return tb.ExecIngest(ctx, IngestToolInput{
			Source:        in.Source,
			Repo:          in.Memory,
			Branch:        in.Branch,
			DryRun:        in.DryRun,
			ExtractedDocs: in.ExtractedDocs,
		})
	case "watch":
		return tb.ExecWatchWorkspace(ctx, WatchWorkspaceInput{Dir: in.Source, List: in.Source == ""})
	case "unwatch":
		return tb.ExecWatchWorkspace(ctx, WatchWorkspaceInput{Dir: in.Source, Unwatch: true})
	case "pinsymbol":
		return tb.ExecPinMemoryToSymbol(ctx, PinMemoryToSymbolInput{
			Shard:    in.Memory,
			Seq:      in.Seq,
			Dir:      in.Source,
			RelPath:  in.Path,
			SymbolID: in.SymbolID,
		})
	default:
		return tb.ExecRepo(ctx, RepoToolInput{
			Action:       in.Action,
			Memory:       in.Memory,
			Branch:       in.Branch,
			SourceBranch: in.SourceBranch,
			Path:         in.Path,
			Commit:       in.Commit,
			From:         in.From,
			To:           in.To,
			Tag:          in.Tag,
			Message:      in.Message,
			Strategy:     in.Strategy,
			Limit:        in.Limit,
		})
	}
}

func (tb *Toolbox) ExecOntologyMECE(ctx context.Context, in MCPOntologyInput) (any, error) {
	if strings.EqualFold(strings.TrimSpace(in.Action), "commitaxioms") {
		return tb.ExecCommitOntology(ctx, CommitOntologyInput{
			Axioms:     in.Axioms,
			AutoAnchor: in.AutoAnchor,
		})
	}
	return tb.ExecOntology(ctx, OntologyToolInput{
		Action:     in.Action,
		Ontology:   in.Ontology,
		Repo:       in.Memory,
		Shard:      in.Memory,
		Seq:        in.Seq,
		YAML:       in.YAML,
		Text:       in.Text,
		TripleHash: in.TripleHash,
		Accept:     in.Accept,
		Source:     in.Source,
		Target:     in.Target,
		AutoAnchor: in.AutoAnchor,
		Limit:      in.Limit,
	})
}

func (tb *Toolbox) ExecMarketMECE(ctx context.Context, in MCPMarketInput) (any, error) {
	action := strings.ToLower(strings.TrimSpace(in.Action))
	switch action {
	case "", "search":
		return tb.ExecSearchMarket(ctx, market.SearchMarketInput{
			Query:   in.Query,
			Domains: in.Domains,
			Limit:   in.Limit,
		})
	case "buy":
		return tb.ExecBuyCapsule(ctx, BuyCapsuleInput{
			Question:   in.Query,
			Domains:    in.Domains,
			MaxSats:    in.MaxSats,
			Memory:     in.Memory,
			OntologyID: in.OntologyID,
		})
	case "sell":
		return tb.ExecSellCapsule(ctx, SellCapsuleInput{
			Text:        in.Text,
			File:        in.File,
			Memory:      in.Memory,
			Domains:     in.Domains,
			PriceSats:   in.PriceSats,
			Description: in.Description,
			OntologyID:  in.OntologyID,
			ExportPath:  in.ExportPath,
		})
	case "orders":
		return tb.ExecWatchKnowledge(ctx, WatchKnowledgeInput{Action: "list"})
	case "ordercreate":
		return tb.ExecWatchKnowledge(ctx, WatchKnowledgeInput{
			Action:          "create",
			Domains:         in.Domains,
			Query:           in.Query,
			OntologyID:      in.OntologyID,
			MaxSats:         in.MaxSats,
			MaxTotalSats:    in.MaxTotalSats,
			MinSettledDeals: in.MinSettledDeals,
			TargetShard:     in.Memory,
		})
	case "ordersteer":
		return tb.ExecWatchKnowledge(ctx, WatchKnowledgeInput{
			Action:  "steer",
			OrderID: in.OrderID,
			MaxSats: in.MaxSats,
			Paused:  in.Paused,
		})
	case "ordercancel":
		return tb.ExecWatchKnowledge(ctx, WatchKnowledgeInput{
			Action:  "cancel",
			OrderID: in.OrderID,
		})
	case "deals":
		return tb.ExecDeals(ctx), nil
	case "ticker", "subscriptions", "revokesubscription":
		return tb.ExecMarketContract(ctx, MarketContractInput{
			Action:     in.Action,
			OntologyID: in.OntologyID,
			Shard:      in.Memory,
			SubID:      in.OrderID,
		})
	default:
		return nil, fmt.Errorf("market: unknown action %q", in.Action)
	}
}

func (tb *Toolbox) ExecBoxMECE(ctx context.Context, in MCPBoxInput) (any, error) {
	action := strings.ToLower(strings.TrimSpace(in.Action))
	switch action {
	case "", "list":
		return tb.ExecListSkills(ctx, ListSkillsInput{Memory: in.Memory})
	case "publish":
		var inSchema, outSchema json.RawMessage
		if s := strings.TrimSpace(in.InputSchema); s != "" {
			inSchema = json.RawMessage(s)
		}
		if s := strings.TrimSpace(in.OutputSchema); s != "" {
			outSchema = json.RawMessage(s)
		}
		return tb.ExecPublishSkill(ctx, PublishSkillToolInput{
			Memory:        in.Memory,
			Name:          in.Box,
			WasmPath:      in.WasmPath,
			WasmBase64:    in.WasmBase64,
			Demo:          in.Demo,
			PriceSats:     in.PriceSats,
			ExecutionMode: in.ExecutionMode,
			InputSchema:   inSchema,
			OutputSchema:  outSchema,
			Domains:       in.Domains,
		})
	case "pipeline":
		return tb.ExecRunPipeline(ctx, RunPipelineToolInput{
			Query:   in.Query,
			Memory:  in.Memory,
			Box:     in.Box,
			Seller:  in.SellerURL,
			MaxSats: in.MaxSats,
		})
	case "call":
		return tb.execBoxCallAuto(ctx, in)
	default:
		return nil, fmt.Errorf("box: unknown action %q (want list|call|publish|pipeline)", in.Action)
	}
}

func (tb *Toolbox) execBoxCallAuto(ctx context.Context, in MCPBoxInput) (any, error) {
	if strings.TrimSpace(in.SellerURL) == "" && strings.TrimSpace(in.Box) != "" && tb.mem != nil {
		if skills, err := tb.mem.ListSkills(ctx, strings.TrimSpace(in.Memory)); err == nil {
			for _, sk := range skills {
				if strings.EqualFold(sk.Name, strings.TrimSpace(in.Box)) {
					return tb.ExecRunSkill(ctx, RunSkillToolInput{
						Memory: in.Memory,
						Box:    in.Box,
						Input:  string(in.Input),
					})
				}
			}
		}
	}
	return tb.ExecCallSkill(ctx, CallSkillToolInput{
		SellerURL: in.SellerURL,
		Box:       in.Box,
		Input:     in.Input,
		MaxSats:   in.MaxSats,
		Domains:   in.Domains,
	})
}

func (tb *Toolbox) ExecNetworkMECE(ctx context.Context, in MCPNetworkInput) (any, error) {
	action := strings.ToLower(strings.TrimSpace(in.Action))
	switch action {
	case "", "peers":
		return tb.ExecPeersWithInput(ctx, PeersToolInput{Refresh: in.Refresh})
	case "joinhub":
		return tb.ExecPeersWithInput(ctx, PeersToolInput{JoinHub: in.Hub})
	case "leavehub":
		return tb.ExecPeersWithInput(ctx, PeersToolInput{LeaveHub: in.Hub})
	case "handleclaim":
		return tb.ExecHandle(ctx, HandleToolInput{Action: "claim", Handle: in.Handle, Domain: in.Domain})
	case "handleshow":
		return tb.ExecHandle(ctx, HandleToolInput{Action: "show", Handle: in.Handle, Domain: in.Domain})
	case "handleresolve":
		return tb.ExecHandle(ctx, HandleToolInput{Action: "resolve", Handle: in.Handle, Domain: in.Domain})
	default:
		return nil, fmt.Errorf("network: unknown action %q", in.Action)
	}
}

func (tb *Toolbox) ExecNodeMECE(ctx context.Context, in MCPNodeInput) (any, error) {
	action := strings.ToLower(strings.TrimSpace(in.Action))
	switch action {
	case "", "status":
		return tb.ExecWalletStatus(ctx), nil
	case "fund":
		return tb.ExecFund(ctx, FundToolInput{Faucet: in.Faucet, Sync: in.Sync})
	case "doctor":
		return tb.ExecDoctorWithInput(ctx, DoctorToolInput{Mainnet: in.Mainnet, Hub: in.Hub})
	case "approvals":
		return tb.ExecListApprovals(ctx)
	case "switchnetwork":
		return tb.ExecSwitchNetwork(ctx, SwitchNetworkInput{
			Network:    in.Network,
			Confirm:    in.Confirm,
			UICapToken: in.UICapToken,
		})
	case "updatespendguard":
		return tb.ExecUpdateSpendGuard(ctx, UpdateSpendGuardInput{
			MaxPerDaySats:   in.MaxPerDaySats,
			MaxFeePerTxSats: in.MaxFeePerTxSats,
			UICapToken:      in.UICapToken,
		})
	case "decideapproval":
		return tb.ExecDecideApproval(ctx, DecideApprovalInput{
			ApprovalID:    in.ApprovalID,
			Approve:       in.Approve,
			SetKillSwitch: in.SetKillSwitch,
			UICapToken:    in.UICapToken,
		})
	default:
		return nil, fmt.Errorf("node: unknown action %q (want status|fund|doctor|approvals)", in.Action)
	}
}

func (tb *Toolbox) ExecSecurityMECE(ctx context.Context, in MCPSecurityInput) (any, error) {
	action := strings.ToLower(strings.TrimSpace(in.Action))
	switch action {
	case "borg":
		return tb.ExecBorgGroupCtx(ctx, BorgGroupInput{
			Op:      in.Op,
			GroupID: in.GroupID,
			PubHex:  in.PubHex,
		})
	case "clearance":
		return tb.ExecProvisionClearance(ctx, ProvisionClearanceInput{
			Shard:           in.Memory,
			MaxLevel:        in.MaxLevel,
			Domains:         in.Domains,
			RecipientPubHex: in.PubHex,
		})
	case "rotatelattice":
		return tb.ExecRotateLattice(ctx, RotateLatticeInput{Shard: in.Memory})
	case "authorize":
		return tb.ExecAuthorize(ctx, AuthorizeToolInput{
			Principal: policy.Principal{Type: "Agent", ID: firstNonEmpty(in.PrincipalID, "agent"), Level: in.PrincipalLevel},
			Action:    in.AuthAction,
			Resource:  policy.Resource{Type: "Fragment", ID: in.ResourceID, Shard: in.Memory},
		})
	case "rotatekey":
		return tb.execSecurityRotateKey(ctx, in)
	case "revokekey":
		return tb.execSecurityRevokeKey(ctx, in)
	default:
		return nil, fmt.Errorf("security: unknown action %q (want borg|clearance|rotateLattice|authorize|rotateKey|revokeKey)", in.Action)
	}
}

func (tb *Toolbox) execSecurityRotateKey(ctx context.Context, in MCPSecurityInput) (any, error) {
	if cc := CallerContextFor(ctx, policy.Principal{}); cc.FromHTTP && !cc.IsOperator {
		return nil, errors.New("operator token required for rotateKey")
	}
	out := map[string]any{}
	if in.RotationCert != nil {
		genPub := strings.TrimSpace(in.GenesisPubHex)
		if genPub == "" {
			genPub = in.RotationCert.PrevPubHex
		}
		batch, err := tb.mem.AppendRotationCert(ctx, genPub, *in.RotationCert, in.AutoAnchor)
		if err != nil {
			return nil, err
		}
		out["epoch"] = in.RotationCert.Epoch
		out["newPubHex"] = in.RotationCert.NewPubHex
		out["revocationSmtRoot"] = tb.mem.RevocationSMTRoot()
		if batch != nil {
			out["identityAnchorTxid"] = batch.TxID
		}
	}
	if strings.TrimSpace(in.Memory) != "" && strings.TrimSpace(in.PubHex) != "" {
		rotBatch, err := tb.mem.RotateShardOwner(ctx, strings.TrimSpace(in.Memory), strings.TrimSpace(in.PubHex))
		if err != nil {
			return nil, err
		}
		out["memory"] = in.Memory
		out["rotateTxid"] = rotBatch.TxID
	}
	if len(out) == 0 {
		return nil, errors.New("security rotateKey requires rotationCert or (memory + pubHex)")
	}
	return out, nil
}

func (tb *Toolbox) execSecurityRevokeKey(ctx context.Context, in MCPSecurityInput) (any, error) {
	if cc := CallerContextFor(ctx, policy.Principal{}); cc.FromHTTP && !cc.IsOperator {
		return nil, errors.New("operator token required for revokeKey")
	}
	smtRoot, err := tb.mem.RevokeKey(ctx, in.PubHex, firstNonEmpty(strings.TrimSpace(in.Reason), "operator-revocation"))
	if err != nil {
		return nil, err
	}
	out := map[string]any{"keyId": strings.ToLower(strings.TrimSpace(in.PubHex)), "revocationSmtRoot": smtRoot}
	if in.AutoAnchor {
		if batch, aErr := tb.mem.AnchorShard(ctx, memory.RevocationsShard); aErr == nil && batch != nil {
			out["anchorTxid"] = batch.TxID
		}
	}
	return out, nil
}
