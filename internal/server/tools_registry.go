package server

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/kryptokrates/nektar/internal/autonomy"
	"github.com/kryptokrates/nektar/internal/backup"
	"github.com/kryptokrates/nektar/internal/bstack"
	"github.com/kryptokrates/nektar/internal/core"
	"github.com/kryptokrates/nektar/internal/discovery"
	"github.com/kryptokrates/nektar/internal/hub"
	"github.com/kryptokrates/nektar/internal/market"
	"github.com/kryptokrates/nektar/internal/memory"
	"github.com/kryptokrates/nektar/internal/policy"
)

// ToolSpec describes one unified tool exposed across MCP, POST /v1/tools/{name}, GET /v1/tools, and A2A.
type ToolSpec struct {
	Name        string `json:"name"`
	Profile     string `json:"profile"` // memory | agent | operator
	Description string `json:"description"`
}

// Toolbox is the single source of truth backing MCP stdio/HTTP, REST /v1/tools/{name}, and A2A.
type Toolbox struct {
	mem             *memory.Service
	mkt             *market.Engine
	broker          *market.Broker
	disc            *discovery.Service
	hubNode         *hub.Node
	watchdog        *autonomy.Watchdog
	backupMgr       *backup.Manager
	xray            *XRayTracker
	activity        *dockActivityTracker
	profile         string // "memory" (5 core tools default) | "agent" (10 MECE tools) | "operator" (all 11/12 MECE tools)
	httpClient      *http.Client
	dataDir         string
	sessionAudit    *bstack.SessionAuditWriter
	workflowMu      sync.RWMutex
	workflowAliveFn func() bool
	onAccessAudit   func(AccessAuditEntry)
}

func NewToolbox(mem *memory.Service, mkt *market.Engine, broker *market.Broker, disc *discovery.Service, hubNode *hub.Node, profile string) *Toolbox {
	if profile == "" {
		profile = "operator"
	}
	if disc == nil && broker != nil {
		disc = broker.Discovery()
	}
	netName := ""
	if mem != nil && mem.Chain() != nil {
		netName = mem.Chain().Network()
	}
	return &Toolbox{
		mem:        mem,
		mkt:        mkt,
		broker:     broker,
		disc:       disc,
		hubNode:    hubNode,
		xray:       newXRayTracker(),
		activity:   newDockActivityTracker(),
		profile:    strings.ToLower(strings.TrimSpace(profile)),
		httpClient: core.SafeHTTPClientForNetwork(netName, 15*time.Second),
	}
}

func (tb *Toolbox) Profile() string { return tb.profile }

// SetDataDir records the active profile dataDir on Toolbox.
func (tb *Toolbox) SetDataDir(dir string) {
	tb.workflowMu.Lock()
	tb.dataDir = dir
	tb.workflowMu.Unlock()
}

// SetAccessAuditHook registers an App-level access audit sink for MCP/REST recall and grounding reads.
func (tb *Toolbox) SetAccessAuditHook(fn func(AccessAuditEntry)) {
	tb.workflowMu.Lock()
	tb.onAccessAudit = fn
	tb.workflowMu.Unlock()
}

func (tb *Toolbox) emitAccessAudit(entry AccessAuditEntry) {
	if tb == nil {
		return
	}
	tb.workflowMu.RLock()
	fn := tb.onAccessAudit
	tb.workflowMu.RUnlock()
	if fn != nil {
		fn(entry)
	}
}

func (tb *Toolbox) emitGroundedAudit(ctx context.Context, memoryName string, callerClearance *int, res *PlaygroundResult) {
	if tb == nil || res == nil {
		return
	}
	actor := firstNonEmpty(strings.TrimSpace(CallerLabelFromContext(ctx)), "MCP Agent")
	callerClr := 100
	if callerClearance != nil {
		callerClr = *callerClearance
	}
	shard := firstNonEmpty(strings.TrimSpace(memoryName), "all")
	var seq int64
	reqClr := 0
	if len(res.RecalledFragments) > 0 {
		shard = res.RecalledFragments[0].Shard
		seq = res.RecalledFragments[0].Seq
		reqClr = res.RecalledFragments[0].Level
	}
	outcome := "allowed"
	detail := fmt.Sprintf("%d fragment(s) grounded", len(res.RecalledFragments))
	if res.HiddenByClearance > 0 && len(res.RecalledFragments) == 0 {
		outcome = "blocked_clearance"
		detail = fmt.Sprintf("%d fragment(s) hidden above L%d", res.HiddenByClearance, callerClr)
	} else if res.BlockedUnanchored > 0 && len(res.RecalledFragments) == 0 {
		outcome = "blocked_spv"
		detail = fmt.Sprintf("%d unsealed draft(s) blocked", res.BlockedUnanchored)
	}
	tb.emitAccessAudit(AccessAuditEntry{
		Actor:             actor,
		Action:            "groundedAnswer",
		Shard:             shard,
		Seq:               seq,
		CallerClearance:   callerClr,
		RequiredClearance: reqClr,
		Outcome:           outcome,
		SPVVerified:       res.Grounded && res.BlockedUnanchored == 0,
		Detail:            detail,
	})
}

// SetSessionAudit attaches the verifiable LightBSV blogs SessionAuditWriter.
func (tb *Toolbox) SetSessionAudit(w *bstack.SessionAuditWriter) {
	tb.workflowMu.Lock()
	tb.sessionAudit = w
	tb.workflowMu.Unlock()
}

// SetWorkflowLiveness registers a liveness probe for the embedded go-workflows runtime.
func (tb *Toolbox) SetWorkflowLiveness(aliveFn func() bool) {
	tb.workflowMu.Lock()
	tb.workflowAliveFn = aliveFn
	tb.workflowMu.Unlock()
}

// SetWatchdog attaches the autonomy clock-skew & spend-breaker Watchdog for doctor diagnostics.
func (tb *Toolbox) SetWatchdog(w *autonomy.Watchdog) {
	tb.workflowMu.Lock()
	tb.watchdog = w
	tb.workflowMu.Unlock()
}

func (tb *Toolbox) currentWatchdog() *autonomy.Watchdog {
	tb.workflowMu.RLock()
	w := tb.watchdog
	tb.workflowMu.RUnlock()
	if w == nil && tb.broker != nil {
		return tb.broker.Watchdog()
	}
	return w
}

// SetBackup attaches the encrypted backup manager for doctor diagnostics.
func (tb *Toolbox) SetBackup(b *backup.Manager) {
	tb.workflowMu.Lock()
	tb.backupMgr = b
	tb.workflowMu.Unlock()
}

func (tb *Toolbox) currentBackup() *backup.Manager {
	tb.workflowMu.RLock()
	b := tb.backupMgr
	tb.workflowMu.RUnlock()
	return b
}

func (tb *Toolbox) isWorkflowAlive() bool {
	tb.workflowMu.RLock()
	fn := tb.workflowAliveFn
	tb.workflowMu.RUnlock()
	return fn == nil || fn()
}

// ListTools returns the canonical MECE catalog visible to the active MCP tool profile
// (`memory` = 5 provable-memory tools; `agent` = 10 tools; `operator` = 11/12 tools).
func (tb *Toolbox) ListTools() []ToolSpec {
	all := []ToolSpec{
		// Core 5-tool Provable Memory profile:
		{Name: "recall", Profile: "memory", Description: "Search Memories using 3-way hybrid recall (BM25 + HNSW + graph), time-travel, or Knowledge DAG lineage."},
		{Name: "remember", Profile: "memory", Description: "Save, update, supersede, or contradict a single provenance-signed fact or file in a Memory."},
		{Name: "groundedAnswer", Profile: "memory", Description: "Verify claims against recalled fragments (quote + Google Mangle Datalog), strip hallucinations, and emit a nektarr1.* receipt."},
		{Name: "verify", Profile: "memory", Description: "Verify any Memory Receipt (nektarr1.*) or Box Receipt (nektarx1.*), or generate SPV / MMR / selective-disclosure / ZK proofs."},
		{Name: "memory", Profile: "memory", Description: "Manage Git-versioned Memories, bulk ingest, workspace watching, anchoring, shredding, and .nkt Capsule export/import."},
		// Market / Box / Network / Node tools (included in default 10-tool "agent" profile):
		{Name: "ontology", Profile: "agent", Description: "Manage domain TBox ontologies (ont-*), Bridge Shards, JevGraph extraction, edge review, and axioms."},
		{Name: "market", Profile: "agent", Description: "Search Hubs, buy/sell scrubbed Capsules, manage Standing Orders, inspect deals, and read the NMU-1 ticker."},
		{Name: "box", Profile: "agent", Description: "List, call (auto local/remote), publish, or pipeline deterministic WASM Boxes returning signed nektarx1.* Box Receipts."},
		{Name: "network", Profile: "agent", Description: "Discover peers & BRC-180 Hubs, join/leave Hubs, or claim/show/resolve <handle>@nektar.run identities."},
		{Name: "node", Profile: "agent", Description: "Inspect active network profile, wallet balance, SpendGuard limits, funding/faucet, approvals, or run node health diagnostics."},
		// 1 MECE operator-only tool:
		{Name: "security", Profile: "operator", Description: "Manage BRC-369 Borg encryption groups, CLKA clearances, lattice epoch rotation, and Cedar policy authorization."},
	}
	switch tb.profile {
	case "memory":
		out := make([]ToolSpec, 0, 5)
		for _, t := range all {
			if t.Profile == "memory" {
				out = append(out, t)
			}
		}
		return out
	case "agent":
		out := make([]ToolSpec, 0, 10)
		for _, t := range all {
			if t.Profile == "memory" || t.Profile == "agent" {
				out = append(out, t)
			}
		}
		return out
	default:
		return all
	}
}

// legacyRestToolProfile maps backward-compatible REST /v1/tools/{name} shims (used by OpenClaw, A2A, and CLI)
// to their required profile without inflating MCP tools/list.
var legacyRestToolProfile = map[string]string{
	"repo":              "agent",
	"forget":            "agent",
	"runPipeline":       "agent",
	"verifyReceipt":     "agent",
	"proveZK":           "agent",
	"searchMarket":      "agent",
	"buyCapsule":        "agent",
	"sellCapsule":       "agent",
	"importCapsule":     "agent",
	"ingest":            "agent",
	"want":              "agent",
	"watchKnowledge":    "agent",
	"sell":              "agent",
	"deals":             "agent",
	"fund":              "agent",
	"doctor":            "agent",
	"peers":             "agent",
	"handle":            "agent",
	"lineage":           "agent",
	"watchWorkspace":    "agent",
	"listBoxes":         "agent",
	"runBox":            "agent",
	"publishBox":        "agent",
	"callBox":           "agent",
	"anchor":            "operator",
	"prove":             "operator",
	"borgGroup":         "operator",
	"exportPack":        "operator",
	"importPack":        "operator",
	"authorize":         "operator",
	"status":            "operator",
	"commitOntology":    "operator",
	"provisionClearance": "operator",
	"rotateLattice":     "operator",
	"compactProve":      "operator",
	"consistencyProof":  "operator",
}

// IsAllowedTool reports whether tool name is permitted on REST /v1/tools/{name} under the active tool profile.
// Note: MCP tools/list is strictly gated by NewMCPServerWithToolbox + ListTools(); on authenticated REST,
// non-operator profiles ("memory" and "agent") permit "agent"-tier CLI shims (node, wallet, market, etc.)
// so all CLI commands remain callable while blocking "operator"-only tools (security, borgGroup, authorize).
func (tb *Toolbox) IsAllowedTool(name string) bool {
	if strings.HasPrefix(name, "_app_") {
		return true
	}
	for _, t := range tb.ListTools() {
		if t.Name == name {
			return true
		}
	}
	if tb.profile == "memory" {
		switch name {
		case "ontology", "market", "box", "network", "node":
			return true
		}
	}
	if prof, ok := legacyRestToolProfile[name]; ok {
		return (tb.profile != "agent" && tb.profile != "memory") || prof == "agent"
	}
	return false
}

func callTypedTool[In any, Out any](ctx context.Context, rawArgs json.RawMessage, fn func(context.Context, In) (Out, error)) (any, error) {
	var in In
	if err := json.Unmarshal(rawArgs, &in); err != nil {
		return nil, err
	}
	return fn(ctx, in)
}

func (tb *Toolbox) toolHandlers() map[string]func(context.Context, json.RawMessage) (any, error) {
	return map[string]func(context.Context, json.RawMessage) (any, error){
		// Canonical 12 MECE tools:
		"recall":         tb.callRecallTool,
		"remember":       tb.callRememberTool,
		"groundedAnswer": tb.callGroundedAnswerTool,
		"verify":         func(ctx context.Context, raw json.RawMessage) (any, error) { return callTypedTool(ctx, raw, tb.ExecVerifyMECE) },
		"memory":         func(ctx context.Context, raw json.RawMessage) (any, error) { return callTypedTool(ctx, raw, tb.ExecRepo) },
		"ontology":       func(ctx context.Context, raw json.RawMessage) (any, error) { return callTypedTool(ctx, raw, tb.ExecOntology) },
		"market":         func(ctx context.Context, raw json.RawMessage) (any, error) { return callTypedTool(ctx, raw, tb.ExecMarketMECE) },
		"box":            func(ctx context.Context, raw json.RawMessage) (any, error) { return callTypedTool(ctx, raw, tb.ExecBoxMECE) },
		"network":        func(ctx context.Context, raw json.RawMessage) (any, error) { return callTypedTool(ctx, raw, tb.ExecNetworkMECE) },
		"node":           func(ctx context.Context, raw json.RawMessage) (any, error) { return callTypedTool(ctx, raw, tb.ExecNodeMECE) },
		"security":       func(ctx context.Context, raw json.RawMessage) (any, error) { return callTypedTool(ctx, raw, tb.ExecSecurityMECE) },
		// Backward-compatible REST /v1/tools/* & A2A shims (not exposed on MCP tools/list):
		"repo":           func(ctx context.Context, raw json.RawMessage) (any, error) { return callTypedTool(ctx, raw, tb.ExecRepo) },
		"forget":         tb.callForgetTool,
		"runPipeline":    func(ctx context.Context, raw json.RawMessage) (any, error) { return callTypedTool(ctx, raw, tb.ExecRunPipeline) },
		"verifyReceipt":  tb.callVerifyReceiptTool,
		"proveZK":        func(ctx context.Context, raw json.RawMessage) (any, error) { return callTypedTool(ctx, raw, tb.ExecProveZK) },
		"searchMarket":   func(ctx context.Context, raw json.RawMessage) (any, error) { return callTypedTool(ctx, raw, tb.ExecSearchMarket) },
		"buyCapsule":     func(ctx context.Context, raw json.RawMessage) (any, error) { return callTypedTool(ctx, raw, tb.ExecBuyCapsule) },
		"sellCapsule":    func(ctx context.Context, raw json.RawMessage) (any, error) { return callTypedTool(ctx, raw, tb.ExecSellCapsule) },
		"importCapsule":  func(ctx context.Context, raw json.RawMessage) (any, error) { return callTypedTool(ctx, raw, tb.ExecImportCapsule) },
		"ingest":         func(ctx context.Context, raw json.RawMessage) (any, error) { return callTypedTool(ctx, raw, tb.ExecIngest) },
		"want":           tb.callWantTool,
		"watchKnowledge": func(ctx context.Context, raw json.RawMessage) (any, error) { return callTypedTool(ctx, raw, tb.ExecWatchKnowledge) },
		"sell":           func(ctx context.Context, raw json.RawMessage) (any, error) { return callTypedTool(ctx, raw, tb.ExecSell) },
		"deals":          func(ctx context.Context, _ json.RawMessage) (any, error) { return tb.ExecDeals(ctx), nil },
		"fund":           func(ctx context.Context, raw json.RawMessage) (any, error) { return callTypedTool(ctx, raw, tb.ExecFund) },
		"doctor":         func(ctx context.Context, raw json.RawMessage) (any, error) { return callTypedTool(ctx, raw, tb.ExecDoctorWithInput) },
		"peers":          func(ctx context.Context, raw json.RawMessage) (any, error) { return callTypedTool(ctx, raw, tb.ExecPeersWithInput) },
		"handle":         func(ctx context.Context, raw json.RawMessage) (any, error) { return callTypedTool(ctx, raw, tb.ExecHandle) },
		"lineage":        func(ctx context.Context, raw json.RawMessage) (any, error) { return callTypedTool(ctx, raw, tb.ExecLineage) },
		"watchWorkspace": func(ctx context.Context, raw json.RawMessage) (any, error) { return callTypedTool(ctx, raw, tb.ExecWatchWorkspace) },
		"listBoxes":      func(ctx context.Context, raw json.RawMessage) (any, error) { return callTypedTool(ctx, raw, tb.ExecListSkills) },
		"runBox":         func(ctx context.Context, raw json.RawMessage) (any, error) { return callTypedTool(ctx, raw, tb.ExecRunSkill) },
		"publishBox":     func(ctx context.Context, raw json.RawMessage) (any, error) { return callTypedTool(ctx, raw, tb.ExecPublishSkill) },
		"callBox":        func(ctx context.Context, raw json.RawMessage) (any, error) { return callTypedTool(ctx, raw, tb.ExecCallSkill) },
		"anchor":         tb.callAnchorTool,
		"prove":          tb.callProveTool,
		"borgGroup":      func(ctx context.Context, raw json.RawMessage) (any, error) { return callTypedTool(ctx, raw, tb.ExecBorgGroupCtx) },
		"exportPack":     tb.callExportPackTool,
		"importPack":     tb.callImportPackTool,
		"authorize":      tb.callAuthorizeTool,
		"status":         func(ctx context.Context, _ json.RawMessage) (any, error) { return BuildStatus(ctx, tb.mem, tb.mkt), nil },
		"commitOntology": func(ctx context.Context, raw json.RawMessage) (any, error) { return callTypedTool(ctx, raw, tb.ExecCommitOntology) },
		"provisionClearance": func(ctx context.Context, raw json.RawMessage) (any, error) {
			return callTypedTool(ctx, raw, tb.ExecProvisionClearance)
		},
		"rotateLattice":    func(ctx context.Context, raw json.RawMessage) (any, error) { return callTypedTool(ctx, raw, tb.ExecRotateLattice) },
		"compactProve":     func(ctx context.Context, raw json.RawMessage) (any, error) { return callTypedTool(ctx, raw, tb.ExecCompactProve) },
		"consistencyProof": func(ctx context.Context, raw json.RawMessage) (any, error) { return callTypedTool(ctx, raw, tb.ExecConsistencyProof) },
		"_app_network_profile": func(ctx context.Context, _ json.RawMessage) (any, error) { return tb.BuildNetworkProfile(ctx), nil },
		"_app_switch_network":  func(ctx context.Context, raw json.RawMessage) (any, error) { return callTypedTool(ctx, raw, tb.ExecSwitchNetwork) },
		"_app_update_spendguard": func(ctx context.Context, raw json.RawMessage) (any, error) {
			return callTypedTool(ctx, raw, tb.ExecUpdateSpendGuard)
		},
		"_app_list_approvals": func(ctx context.Context, _ json.RawMessage) (any, error) {
			return tb.ExecListApprovals(ctx)
		},
		"_app_decide_approval": func(ctx context.Context, raw json.RawMessage) (any, error) {
			return callTypedTool(ctx, raw, tb.ExecDecideApproval)
		},
		"_app_contradict": func(ctx context.Context, raw json.RawMessage) (any, error) {
			return callTypedTool(ctx, raw, tb.ExecFeedbackContradicts)
		},
	}
}

// Call executes any tool by name from raw JSON args (used identically by HTTP /v1/tools/{name}, A2A, and CLI).
func (tb *Toolbox) Call(ctx context.Context, name string, rawArgs json.RawMessage) (any, error) {
	cc := CallerContextFor(ctx, policy.Principal{})
	if !tb.IsAllowedTool(name) && !cc.IsOperator {
		return nil, fmt.Errorf("%w: tool %q is disabled under profile %q (set NEKTAR_TOOL_PROFILE=operator to enable)", errToolForbidden, name, tb.profile)
	}
	if len(rawArgs) == 0 {
		rawArgs = json.RawMessage(`{}`)
	}
	fn, ok := tb.toolHandlers()[name]
	if !ok {
		return nil, fmt.Errorf("unknown tool %q", name)
	}
	out, err := fn(ctx, rawArgs)
	if err == nil && tb.mem != nil {
		switch name {
		case "box", "callBox", "runBox", "runPipeline":
			_, _ = tb.mem.RecordDecision(ctx, memory.DecisionInput{
				Action:     "box:" + name,
				InputBytes: rawArgs,
			})
		case "market", "buyCapsule", "sellCapsule", "want", "sell":
			_, _ = tb.mem.RecordDecision(ctx, memory.DecisionInput{
				Action:     "market:" + name,
				InputBytes: rawArgs,
			})
		}
	}
	return out, err
}
