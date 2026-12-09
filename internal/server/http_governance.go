package server

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"slices"
	"strings"
	"time"
)

const (
	kvGovernanceConfig = "security_governance_v1"
	kvDecisionChain    = "security_decision_chain_v1"
	maxDecisionEntries = 60
)

// GovernanceRuntimeConfig persists jurisdiction packs, quorum thresholds, and deterministic retrieval settings.
type GovernanceRuntimeConfig struct {
	ActiveJurisdictions    []string `json:"activeJurisdictions"`
	DeprecationHorizonDays int      `json:"deprecationHorizonDays"`
	QuorumRequired         int      `json:"quorumRequired"`
	QuorumTotal            int      `json:"quorumTotal"`
	QuorumCoSigners        []string `json:"quorumCoSigners"`
	RecursiveZKRoot        string   `json:"recursiveZkRoot"`
	PrivateZKDefault       bool     `json:"privateZkDefault"`
	PinnedSnapshotRoot     string   `json:"pinnedSnapshotRoot"`
	PinnedEmbedderID       string   `json:"pinnedEmbedderId"`
	DeterministicRetrieval bool     `json:"deterministicRetrieval"`
	StrictGroundedProxy    bool     `json:"strictGroundedProxy"`
	CombinedPolicyHash     string   `json:"combinedPolicyHash"`
}

// DecisionChainEntry records one finite-state automaton decision for the dashboard governance trail.
type DecisionChainEntry struct {
	ID                string `json:"id"`
	At                int64  `json:"at"`
	Kind              string `json:"kind"`
	AutomatonState    string `json:"automatonState"`
	Actor             string `json:"actor"`
	Summary           string `json:"summary"`
	BlockHeight       int64  `json:"blockHeight"`
	ConsensusTimeUnix int64  `json:"consensusTimeUnix"`
	PolicyHash        string `json:"policyHash"`
	ReceiptToken      string `json:"receiptToken,omitempty"`
	Shard             string `json:"shard,omitempty"`
	Sats              uint64 `json:"sats,omitempty"`
}

func (a *App) registerGovernanceRoutes(mux *http.ServeMux) {
	mux.Handle("GET /v1/governance", a.withAuth(http.HandlerFunc(a.handleGetGovernance)))
	mux.Handle("POST /v1/governance", a.withOperatorAuth(http.HandlerFunc(a.handlePostGovernance)))
	mux.Handle("POST /v1/market/listings", a.withOperatorAuth(http.HandlerFunc(a.handleUpsertSellListing)))
	mux.Handle("POST /v1/market/listings/{shard}/suggest-preview", a.withAuth(http.HandlerFunc(a.handleSuggestListingPreview)))
}

func computeGovernanceHash(cfg GovernanceRuntimeConfig) string {
	jurs := append([]string(nil), cfg.ActiveJurisdictions...)
	slices.Sort(jurs)
	raw := fmt.Sprintf("gov|%s|d=%d|q=%d/%d|det=%t|strict=%t",
		strings.Join(jurs, ","),
		cfg.DeprecationHorizonDays,
		cfg.QuorumRequired,
		cfg.QuorumTotal,
		cfg.DeterministicRetrieval,
		cfg.StrictGroundedProxy,
	)
	sum := sha256.Sum256([]byte(raw))
	return "dag:" + hex.EncodeToString(sum[:8])
}

func (a *App) defaultGovernanceConfig() GovernanceRuntimeConfig {
	cfg := GovernanceRuntimeConfig{
		ActiveJurisdictions:    []string{"global"},
		DeprecationHorizonDays: 90,
		QuorumRequired:         1,
		QuorumTotal:            1,
		QuorumCoSigners:        []string{},
		RecursiveZKRoot:        "zk:local-off",
		PrivateZKDefault:       false,
		PinnedSnapshotRoot:     "head",
		PinnedEmbedderID:       "local-fts5+neural",
		DeterministicRetrieval: true,
		StrictGroundedProxy:    true,
	}
	cfg.CombinedPolicyHash = computeGovernanceHash(cfg)
	return cfg
}

func (a *App) buildGovernanceConfig() GovernanceRuntimeConfig {
	a.secMu.Lock()
	defer a.secMu.Unlock()
	cfg := a.defaultGovernanceConfig()
	if a.mem == nil || a.mem.DB() == nil {
		return cfg
	}
	raw, ok, err := a.mem.DB().GetKV(kvGovernanceConfig)
	if err != nil || !ok || strings.TrimSpace(raw) == "" {
		return cfg
	}
	var parsed GovernanceRuntimeConfig
	if err := json.Unmarshal([]byte(raw), &parsed); err != nil {
		return cfg
	}
	if len(parsed.ActiveJurisdictions) == 0 {
		parsed.ActiveJurisdictions = []string{"global"}
	}
	if parsed.QuorumRequired <= 0 {
		parsed.QuorumRequired = 1
	}
	if parsed.QuorumTotal < parsed.QuorumRequired {
		parsed.QuorumTotal = parsed.QuorumRequired
	}
	if parsed.QuorumCoSigners == nil {
		parsed.QuorumCoSigners = []string{}
	}
	if parsed.CombinedPolicyHash == "" {
		parsed.CombinedPolicyHash = computeGovernanceHash(parsed)
	}
	return parsed
}

func (a *App) handleGetGovernance(w http.ResponseWriter, _ *http.Request) {
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":         true,
		"governance": a.buildGovernanceConfig(),
	})
}

func (a *App) handlePostGovernance(w http.ResponseWriter, r *http.Request) {
	var patch struct {
		ActiveJurisdictions    []string `json:"activeJurisdictions"`
		DeprecationHorizonDays *int     `json:"deprecationHorizonDays"`
		QuorumRequired         *int     `json:"quorumRequired"`
		QuorumTotal            *int     `json:"quorumTotal"`
		QuorumCoSigners        []string `json:"quorumCoSigners"`
		PrivateZKDefault       *bool    `json:"privateZkDefault"`
		DeterministicRetrieval *bool    `json:"deterministicRetrieval"`
		StrictGroundedProxy    *bool    `json:"strictGroundedProxy"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 128<<10)).Decode(&patch); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"ok": false, "error": err.Error()})
		return
	}

	cur := a.buildGovernanceConfig()
	if len(patch.ActiveJurisdictions) > 0 {
		valid := make([]string, 0, len(patch.ActiveJurisdictions))
		for _, j := range patch.ActiveJurisdictions {
			switch strings.ToLower(strings.TrimSpace(j)) {
			case "global", "eu_gdpr", "ch_finma", "us_soc2":
				if !slices.Contains(valid, strings.ToLower(strings.TrimSpace(j))) {
					valid = append(valid, strings.ToLower(strings.TrimSpace(j)))
				}
			}
		}
		if len(valid) > 0 {
			cur.ActiveJurisdictions = valid
		}
	}
	if patch.DeprecationHorizonDays != nil && *patch.DeprecationHorizonDays > 0 && *patch.DeprecationHorizonDays <= 3650 {
		cur.DeprecationHorizonDays = *patch.DeprecationHorizonDays
	}
	if patch.QuorumRequired != nil && *patch.QuorumRequired >= 1 && *patch.QuorumRequired <= 9 {
		cur.QuorumRequired = *patch.QuorumRequired
	}
	if patch.QuorumTotal != nil && *patch.QuorumTotal >= cur.QuorumRequired && *patch.QuorumTotal <= 9 {
		cur.QuorumTotal = *patch.QuorumTotal
	}
	if cur.QuorumTotal < cur.QuorumRequired {
		cur.QuorumTotal = cur.QuorumRequired
	}
	if patch.QuorumCoSigners != nil {
		cur.QuorumCoSigners = patch.QuorumCoSigners
	}
	if patch.PrivateZKDefault != nil {
		cur.PrivateZKDefault = *patch.PrivateZKDefault
	}
	if patch.DeterministicRetrieval != nil {
		cur.DeterministicRetrieval = *patch.DeterministicRetrieval
	}
	if patch.StrictGroundedProxy != nil {
		cur.StrictGroundedProxy = *patch.StrictGroundedProxy
	}
	cur.CombinedPolicyHash = computeGovernanceHash(cur)

	a.secMu.Lock()
	if a.mem != nil && a.mem.DB() != nil {
		if raw, err := json.Marshal(cur); err == nil {
			_ = a.mem.DB().SetKV(kvGovernanceConfig, string(raw))
		}
	}
	a.secMu.Unlock()

	a.recordDecisionChain(DecisionChainEntry{
		Kind:           "policy",
		AutomatonState: "q_accept",
		Actor:          CallerLabelFromContext(r.Context()),
		Summary:        fmt.Sprintf("Updated governance packs (%s)", strings.Join(cur.ActiveJurisdictions, ", ")),
		PolicyHash:     cur.CombinedPolicyHash,
	})
	a.BroadcastDashboardEvent("governance_updated")
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":         true,
		"governance": cur,
	})
}

func (a *App) recordDecisionChain(entry DecisionChainEntry) {
	if a == nil || a.mem == nil || a.mem.DB() == nil {
		return
	}
	now := time.Now().Unix()
	if entry.At == 0 {
		entry.At = now
	}
	if entry.ConsensusTimeUnix == 0 {
		entry.ConsensusTimeUnix = now
	}
	if entry.ID == "" {
		entry.ID = fmt.Sprintf("dec-%d-%d", now, time.Now().UnixNano()%1_000_000)
	}
	if entry.AutomatonState == "" {
		entry.AutomatonState = "q_accept"
	}
	if entry.Actor == "" {
		entry.Actor = "operator"
	}
	a.secMu.Lock()
	defer a.secMu.Unlock()
	var list []DecisionChainEntry
	if raw, ok, err := a.mem.DB().GetKV(kvDecisionChain); err == nil && ok && strings.TrimSpace(raw) != "" {
		_ = json.Unmarshal([]byte(raw), &list)
	}
	list = append([]DecisionChainEntry{entry}, list...)
	if len(list) > maxDecisionEntries {
		list = list[:maxDecisionEntries]
	}
	if raw, err := json.Marshal(list); err == nil {
		_ = a.mem.DB().SetKV(kvDecisionChain, string(raw))
	}
}

func (a *App) listDecisionChain(limit int) []DecisionChainEntry {
	if a == nil || a.mem == nil || a.mem.DB() == nil {
		return []DecisionChainEntry{}
	}
	a.secMu.Lock()
	defer a.secMu.Unlock()
	var list []DecisionChainEntry
	if raw, ok, err := a.mem.DB().GetKV(kvDecisionChain); err == nil && ok && strings.TrimSpace(raw) != "" {
		_ = json.Unmarshal([]byte(raw), &list)
	}
	if list == nil {
		return []DecisionChainEntry{}
	}
	if limit > 0 && len(list) > limit {
		return list[:limit]
	}
	return list
}

func (a *App) handleUpsertSellListing(w http.ResponseWriter, r *http.Request) {
	var in struct {
		Shard          string   `json:"shard"`
		Memory         string   `json:"memory"`
		PriceSats      uint64   `json:"priceSats"`
		QueryPriceSats uint64   `json:"queryPriceSats"`
		UsageRights    string   `json:"usageRights"`
		FreshnessClass string   `json:"freshnessClass"`
		Domains        []string `json:"domains"`
		Description    string   `json:"description"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 256<<10)).Decode(&in); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"ok": false, "error": err.Error()})
		return
	}
	target := firstNonEmpty(strings.TrimSpace(in.Shard), strings.TrimSpace(in.Memory))
	if target == "" {
		writeJSON(w, http.StatusBadRequest, map[string]any{"ok": false, "error": "shard is required"})
		return
	}
	price := in.PriceSats
	if price == 0 {
		price = 120
	}
	res, err := a.toolbox.ExecSell(r.Context(), SellToolInput{
		Shard:          target,
		Domains:        in.Domains,
		PriceSats:      price,
		QueryPriceSats: in.QueryPriceSats,
		FreshnessClass: in.FreshnessClass,
		UsageRights:    in.UsageRights,
		Description:    in.Description,
	})
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"ok": false, "error": err.Error()})
		return
	}
	a.BroadcastDashboardEvent("listing_updated")
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":      true,
		"listing": res,
	})
}
