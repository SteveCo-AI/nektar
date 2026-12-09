package server

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/bsv-blockchain/go-sdk/overlay/lookup"

	"github.com/kryptokrates/nektar/internal/bstack"
	"github.com/kryptokrates/nektar/internal/core"
	"github.com/kryptokrates/nektar/internal/discovery"
	"github.com/kryptokrates/nektar/internal/market"
	"github.com/kryptokrates/nektar/internal/reputation"
	"github.com/kryptokrates/nektar/internal/store"
)

const (
	anchorPolicyKVKey     = "anchor_policy_v1"
	cedarPolicyPrefsKVKey = "cedar_policy_prefs_v1"
)

// AnchorPolicyState persists whether background batch-anchoring runs automatically or manually.
type AnchorPolicyState struct {
	Mode       string `json:"mode"` // auto | manual
	CadenceSec int64  `json:"cadenceSec"`
}

// CedarPolicyPrefs persists UI hyperpersonalization & guardrail preferences alongside OperatorPolicies.
type CedarPolicyPrefs struct {
	SortPreference  string `json:"sortPreference"` // policy_fit | best_price | domain_first
	PIIScrubMode    string `json:"piiScrubMode"`   // redact | block
	RequireAnchored *bool  `json:"requireAnchored,omitempty"`
}

// CedarDecision reports deterministic AWS Cedar ALLOW/DENY results for a market action.
type CedarDecision struct {
	Decision      string   `json:"decision"` // ALLOW | DENY
	Reasons       []string `json:"reasons"`
	ViolatedRules []string `json:"violatedRules"`
	PolicyHash    string   `json:"policyHash"`
}

// ActivePolicySummary is the unified AWS Cedar policy summary exposed on /state and /v1/policies/active.
type ActivePolicySummary struct {
	PolicyID        string   `json:"policyId"`
	PolicyHash      string   `json:"policyHash"`
	Roles           []string `json:"roles"`
	Domains         []string `json:"domains"`
	MaxPerDeal      uint64   `json:"maxPerDeal"`
	MaxPerDay       uint64   `json:"maxPerDay"`
	ZeroConfMax     uint64   `json:"zeroConfMax"`
	SortPreference  string   `json:"sortPreference"`
	PIIScrubMode    string   `json:"piiScrubMode"`
	RequireAnchored bool     `json:"requireAnchored"`
	KillSwitch      bool     `json:"killSwitch"`
	CedarDSL        string   `json:"cedarDsl"`
}

// NetworkOffer represents one real discovered remote Capsule offer from connected Hubs or Peers.
type NetworkOffer struct {
	ID             string                 `json:"id"`
	Shard          string                 `json:"shard,omitempty"`
	Title          string                 `json:"title"`
	Summary        string                 `json:"summary"`
	PreviewSample  string                 `json:"previewSample,omitempty"`
	Domain         string                 `json:"domain"`
	Domains        []string               `json:"domains"`
	SellerHandle   string                 `json:"sellerHandle"`
	SellerPub      string                 `json:"sellerPub"`
	HubURL         string                 `json:"hubUrl"`
	HubName        string                 `json:"hubName"`
	PriceSats      uint64                 `json:"priceSats"`
	SatsPer1kUnits uint64                 `json:"satsPer1kUnits,omitempty"`
	Grade          string                 `json:"grade,omitempty"`
	UnitCount      uint32                 `json:"unitCount,omitempty"`
	FreshnessClass string                 `json:"freshnessClass,omitempty"`
	SubjectVersion string                 `json:"subjectVersion,omitempty"`
	UsageRights    string                 `json:"usageRights,omitempty"`
	OntologyID     string                 `json:"ontologyId,omitempty"`
	EnabledModes   []string               `json:"enabledModes"`
	QueryPriceSats uint64                 `json:"queryPriceSats,omitempty"`
	QueryEndpoint  string                 `json:"queryEndpoint,omitempty"`
	HasBond          bool                   `json:"hasBond"`                    // strictly true ONLY for on-chain/SPV-verified NektarCheckpointBond >= DefaultMinBondSats
	BondSats         uint64                 `json:"bondSats,omitempty"`         // SPV-verified bond satoshis (0 if unverified)
	DeclaredBondSats uint64                 `json:"declaredBondSats,omitempty"` // unverified wire CBOR key 115 discovery hint (NEVER trusted by Cedar/Mangle)
	SettlementMode   string                 `json:"settlementMode"`             // escrow | brc29
	Reputation     OfferReputationSummary `json:"reputation"`
	Records        int                    `json:"records"`
	Sealed         bool                   `json:"sealed"`
	UpdatedAt      int64                  `json:"updatedAt"`
	DeliveredText  string                 `json:"deliveredText"`
}

// MarketQuoteEntry represents one policy-scored row in the LightBSV-honest Market Book.
type MarketQuoteEntry struct {
	ID                  string                  `json:"id"`
	Side                string                  `json:"side"` // ask | bid | my_ask
	PriceSats           uint64                  `json:"priceSats"`
	Domain              string                  `json:"domain"`
	Title               string                  `json:"title"`
	HubName             string                  `json:"hubName"`
	HubURL              string                  `json:"hubUrl"`
	Counterparty        string                  `json:"counterparty"`
	SellerPub           string                  `json:"sellerPub,omitempty"`
	RelevantToShelf     bool                    `json:"relevantToShelf"`
	Shard               string                  `json:"shard,omitempty"`
	Records             int                     `json:"records,omitempty"`
	Sealed              bool                    `json:"sealed,omitempty"`
	FillableNow         bool                    `json:"fillableNow,omitempty"`
	Grade               string                  `json:"grade,omitempty"`
	UnitCount           uint32                  `json:"unitCount,omitempty"`
	QueryPriceSats      uint64                  `json:"queryPriceSats,omitempty"`
	HasQueryProbe       bool                    `json:"hasQueryProbe,omitempty"`
	HasBond             bool                    `json:"hasBond,omitempty"`
	BondSats            uint64                  `json:"bondSats,omitempty"`
	Reputation          *OfferReputationSummary `json:"reputation,omitempty"`
	PolicyScore         int                     `json:"policyScore"`
	PolicyMatch         bool                    `json:"policyMatch"`
	WithinPolicyCap     bool                    `json:"withinPolicyCap"`
	MatchesPolicyDomain bool                    `json:"matchesPolicyDomain"`
	PolicyReasons       []string                `json:"policyReasons"`
	ViolatedRules       []string                `json:"violatedRules"`
}

// RealDealPoint plots one settled local buyer or seller deal on the Market Book chart.
type RealDealPoint struct {
	ID               string `json:"id"`
	At               int64  `json:"at"`
	Role             string `json:"role"`
	DeltaSats        int64  `json:"deltaSats"`
	PriceSats        uint64 `json:"priceSats"`
	Shard            string `json:"shard"`
	Cause            string `json:"cause"`
	TxID             string `json:"txid,omitempty"`
	CounterpartyPub  string `json:"counterpartyPub,omitempty"`
	DeliveredPreview string `json:"deliveredPreview,omitempty"`
	CanRate          bool   `json:"canRate,omitempty"`
}

// HubDepthEntry summarizes quote density per connected Hub.
type HubDepthEntry struct {
	URL           string `json:"url"`
	Name          string `json:"name"`
	Connected     bool   `json:"connected"`
	LatencyMs     int64  `json:"latencyMs"`
	OffersCount   int    `json:"offersCount"`
	RequestsCount int    `json:"requestsCount"`
	ToolsCount    int    `json:"toolsCount"`
	AvgPriceSats  uint64 `json:"avgPriceSats"`
	MinPriceSats  uint64 `json:"minPriceSats"`
	MaxPriceSats  uint64 `json:"maxPriceSats"`
}

// MarketBookSummary aggregates top-line Market Book KPIs.
type MarketBookSummary struct {
	ListedCount          int    `json:"listedCount"`
	TotalNotebooks       int    `json:"totalNotebooks"`
	ShelfMinAsk          uint64 `json:"shelfMinAsk"`
	ShelfMaxAsk          uint64 `json:"shelfMaxAsk"`
	ShelfMedianAsk       uint64 `json:"shelfMedianAsk"`
	AllMinAsk            uint64 `json:"allMinAsk"`
	AllMaxAsk            uint64 `json:"allMaxAsk"`
	MatchingBidsCount    int    `json:"matchingBidsCount"`
	CompliantOffersCount int    `json:"compliantOffersCount"`
	TotalEarnedSats      uint64 `json:"totalEarnedSats"`
	TotalSpentSats       uint64 `json:"totalSpentSats"`
	NetSats              int64  `json:"netSats"`
	ActiveOffers         int    `json:"activeOffers"`
	OpenRequests         int    `json:"openRequests"`
	OnlineHubs           int    `json:"onlineHubs"`
}

// MarketBook is the complete LightBSV-honest order book + Cedar scoring payload for MarketDashboard.
type MarketBook struct {
	ShelfDomains []string            `json:"shelfDomains"`
	ActivePolicy ActivePolicySummary `json:"activePolicy"`
	Bids         []MarketQuoteEntry  `json:"bids"`
	Offers       []MarketQuoteEntry  `json:"offers"`
	Quotes       []MarketQuoteEntry  `json:"quotes"`
	MyDeals      []RealDealPoint     `json:"myDeals"`
	HubDepth     []HubDepthEntry     `json:"hubDepth"`
	MutedSellers []string            `json:"mutedSellers"`
	Summary      MarketBookSummary   `json:"summary"`
}

func defaultAnchorCadenceSec() int64 {
	if raw := strings.TrimSpace(os.Getenv("NEKTAR_ANCHOR_CADENCE_SEC")); raw != "" {
		if n, err := strconv.ParseInt(raw, 10, 64); err == nil && n > 0 {
			return n
		}
	}
	return 20
}

func (a *App) getAnchorPolicy() AnchorPolicyState {
	defaultMode := "auto"
	if a.mem != nil && a.mem.Chain() != nil && a.mem.Chain().WalletMode() == "client" {
		defaultMode = "manual"
	}
	st := AnchorPolicyState{Mode: defaultMode, CadenceSec: defaultAnchorCadenceSec()}
	if a.mem == nil || a.mem.DB() == nil {
		return st
	}
	var saved AnchorPolicyState
	ok, err := a.mem.DB().GetJSON(anchorPolicyKVKey, &saved)
	if err != nil || !ok {
		return st
	}
	if saved.Mode == "manual" || saved.Mode == "auto" {
		st.Mode = saved.Mode
	}
	if saved.CadenceSec > 0 {
		st.CadenceSec = saved.CadenceSec
	}
	return st
}

func (a *App) handleAnchorPolicy(w http.ResponseWriter, r *http.Request) {
	var in struct {
		Mode       string `json:"mode"`
		CadenceSec int64  `json:"cadenceSec,omitempty"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 4096)).Decode(&in); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	st := a.getAnchorPolicy()
	if strings.EqualFold(strings.TrimSpace(in.Mode), "manual") {
		st.Mode = "manual"
	} else {
		st.Mode = "auto"
	}
	if in.CadenceSec >= 5 && in.CadenceSec <= 3600 {
		st.CadenceSec = in.CadenceSec
	}
	if a.mem != nil && a.mem.DB() != nil {
		if err := a.mem.DB().SetJSON(anchorPolicyKVKey, st); err != nil {
			writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
			return
		}
	}
	a.BroadcastDashboardEvent("policy_updated")
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "anchorPolicy": st})
}

func (a *App) loadCedarPolicyPrefs() CedarPolicyPrefs {
	reqTrue := true
	prefs := CedarPolicyPrefs{
		SortPreference:  "policy_fit",
		PIIScrubMode:    "redact",
		RequireAnchored: &reqTrue,
	}
	if a.mem == nil || a.mem.DB() == nil {
		return prefs
	}
	var saved CedarPolicyPrefs
	ok, err := a.mem.DB().GetJSON(cedarPolicyPrefsKVKey, &saved)
	if err != nil || !ok {
		return prefs
	}
	if saved.SortPreference == "policy_fit" || saved.SortPreference == "best_price" || saved.SortPreference == "domain_first" {
		prefs.SortPreference = saved.SortPreference
	}
	if saved.PIIScrubMode == "redact" || saved.PIIScrubMode == "block" {
		prefs.PIIScrubMode = saved.PIIScrubMode
	}
	if saved.RequireAnchored != nil {
		v := *saved.RequireAnchored
		prefs.RequireAnchored = &v
	}
	return prefs
}

func (a *App) saveCedarPolicyPrefs(p CedarPolicyPrefs) {
	if a.mem == nil || a.mem.DB() == nil {
		return
	}
	_ = a.mem.DB().SetJSON(cedarPolicyPrefsKVKey, p)
}

func escapeCedarStr(v string) string {
	v = strings.ReplaceAll(v, `\`, `\\`)
	return strings.ReplaceAll(v, `"`, `\"`)
}

// generateCedarDSL emits the deterministic AWS Cedar policy text matching ui/lib/cedar.ts.
func generateCedarDSL(ap ActivePolicySummary) string {
	canBuy := slices.Contains(ap.Roles, "buyer")
	canSell := slices.Contains(ap.Roles, "seller")
	quotedDoms := make([]string, 0, len(ap.Domains))
	for _, d := range ap.Domains {
		clean := strings.ToLower(strings.TrimSpace(d))
		if clean != "" {
			quotedDoms = append(quotedDoms, `"`+escapeCedarStr(clean)+`"`)
		}
	}
	lines := []string{
		fmt.Sprintf("// Nektar AWS Cedar Policy (%s)", ap.PolicyID),
		fmt.Sprintf("// Sort ranking: %s · PII scrubber: %s", ap.SortPreference, ap.PIIScrubMode),
	}
	if ap.KillSwitch {
		lines = append(lines,
			"",
			`@id("nektar-kill-switch")`,
			"forbid(",
			`  principal == Nektar::Agent::"local",`,
			"  action,",
			"  resource",
			") when {",
			"  context.killSwitch == true",
			"};",
		)
	}
	if canBuy {
		ancCond := ""
		if ap.RequireAnchored {
			ancCond = " &&\n  resource.sealed == true"
		}
		lines = append(lines,
			"",
			`@id("nektar-permit-buy")`,
			"permit(",
			`  principal == Nektar::Agent::"local",`,
			`  action in [Nektar::Action::"buy_capsule", Nektar::Action::"invoke_box"],`,
			"  resource is Nektar::Offer",
			") when {",
			fmt.Sprintf("  context.priceSats <= %d &&", maxU64(1, ap.MaxPerDeal)),
			fmt.Sprintf("  context.dailySpent + context.priceSats <= %d &&", maxU64(1, ap.MaxPerDay)),
			fmt.Sprintf("  context.zeroConfSats <= %d%s", ap.ZeroConfMax, ancCond),
			"};",
		)
	}
	if canSell {
		piiCond := "  context.piiScrubbed == true"
		if ap.PIIScrubMode == "block" {
			piiCond = "  context.piiRedactions == 0"
		}
		lines = append(lines,
			"",
			`@id("nektar-permit-sell")`,
			"permit(",
			`  principal == Nektar::Agent::"local",`,
			`  action in [Nektar::Action::"sell_capsule", Nektar::Action::"fill_bid"],`,
			"  resource is Nektar::Memory",
			") when {",
			piiCond,
			"};",
		)
	}
	if !canBuy && !canSell {
		lines = append(lines,
			"",
			`@id("nektar-default-deny")`,
			"// No buyer or seller roles enabled — all autonomous trades denied by default.",
		)
	}
	lines = append(lines,
		"",
		`@id("nektar-forbid-spend-cap")`,
		"forbid(",
		`  principal == Nektar::Agent::"local",`,
		`  action in [Nektar::Action::"buy_capsule", Nektar::Action::"invoke_box"],`,
		"  resource",
		") when {",
		fmt.Sprintf("  context.priceSats > %d ||", maxU64(1, ap.MaxPerDeal)),
		fmt.Sprintf("  context.dailySpent + context.priceSats > %d", maxU64(1, ap.MaxPerDay)),
		"};",
	)
	if len(quotedDoms) > 0 {
		lines = append(lines,
			"",
			`@id("nektar-forbid-outside-domains")`,
			"forbid(",
			`  principal == Nektar::Agent::"local",`,
			`  action in [Nektar::Action::"buy_capsule", Nektar::Action::"fill_bid"],`,
			"  resource",
			") when {",
			fmt.Sprintf("  !(resource.domain in [%s])", strings.Join(quotedDoms, ", ")),
			"};",
		)
	}
	if ap.RequireAnchored {
		lines = append(lines,
			"",
			`@id("nektar-forbid-unsealed")`,
			"forbid(",
			`  principal == Nektar::Agent::"local",`,
			`  action == Nektar::Action::"buy_capsule",`,
			"  resource",
			") when {",
			"  resource.sealed == false",
			"};",
		)
	}
	lines = append(lines,
		"",
		`@id("nektar-forbid-untrusted-sandbox")`,
		"forbid(",
		`  principal == Nektar::Agent::"local",`,
		`  action == Nektar::Action::"buy_capsule",`,
		"  resource",
		") when {",
		"  resource.sellerTrusted == false &&",
		fmt.Sprintf("  context.priceSats > %d", reputation.DefaultMaxSandboxDealSats),
		"};",
	)
	return strings.Join(lines, "\n")
}

type cedarActionInput struct {
	Action        string
	PriceSats     uint64
	SpentToday    uint64
	Domain        string
	Sealed        bool
	SellerTrusted bool
	SellerBlocked bool
}

func matchesCedarDomain(allowed []string, hay string) bool {
	if len(allowed) == 0 {
		return true
	}
	low := strings.ToLower(strings.TrimSpace(hay))
	if low == "" {
		return false
	}
	for _, d := range allowed {
		dl := strings.ToLower(strings.TrimSpace(d))
		if dl != "" && (strings.Contains(low, dl) || strings.Contains(dl, low)) {
			return true
		}
	}
	return false
}

func evaluateCedarAction(ap ActivePolicySummary, in cedarActionInput) CedarDecision {
	violated := []string{}
	reasons := []string{}
	if ap.KillSwitch {
		violated = append(violated, "nektar-kill-switch")
		reasons = append(reasons, "Kill switch active — all trading is paused")
	}
	isBuy := in.Action == "buy_capsule" || in.Action == "invoke_box"
	isSell := in.Action == "sell_capsule" || in.Action == "fill_bid"
	if isBuy && !slices.Contains(ap.Roles, "buyer") {
		violated = append(violated, "nektar-permit-buy")
		reasons = append(reasons, "Buyer role disabled in Cedar policy")
	}
	if isSell && !slices.Contains(ap.Roles, "seller") {
		violated = append(violated, "nektar-permit-sell")
		reasons = append(reasons, "Seller role disabled in Cedar policy")
	}
	if isBuy {
		if in.SellerBlocked {
			violated = append(violated, "nektar-forbid-slashed-seller")
			reasons = append(reasons, "Seller is slashed or blocked by Mangle trust policy")
		}
		if in.Action == "buy_capsule" && !in.SellerTrusted && in.PriceSats > reputation.DefaultMaxSandboxDealSats {
			violated = append(violated, "nektar-forbid-untrusted-sandbox")
			reasons = append(reasons, fmt.Sprintf("Unknown seller (0 deals, unbonded) exceeds %ds newcomer sandbox cap", reputation.DefaultMaxSandboxDealSats))
		}
		if in.PriceSats > ap.MaxPerDeal {
			violated = append(violated, "nektar-forbid-spend-cap")
			reasons = append(reasons, fmt.Sprintf("Price %ds exceeds %ds per-deal cap", in.PriceSats, ap.MaxPerDeal))
		}
		if in.SpentToday+in.PriceSats > ap.MaxPerDay {
			violated = append(violated, "nektar-forbid-spend-cap")
			reasons = append(reasons, fmt.Sprintf("Daily spend (%ds) exceeds %ds daily cap", in.SpentToday+in.PriceSats, ap.MaxPerDay))
		}
		if ap.RequireAnchored && !in.Sealed {
			violated = append(violated, "nektar-forbid-unsealed")
			reasons = append(reasons, "Offer is not cryptographically sealed on-chain")
		}
	}
	if (in.Action == "buy_capsule" || in.Action == "fill_bid") && len(ap.Domains) > 0 && !matchesCedarDomain(ap.Domains, in.Domain) {
		violated = append(violated, "nektar-forbid-outside-domains")
		reasons = append(reasons, fmt.Sprintf("Domain %q not in allowlist (%s)", in.Domain, strings.Join(ap.Domains, ", ")))
	}
	dec := "ALLOW"
	if len(violated) > 0 {
		dec = "DENY"
	}
	return CedarDecision{
		Decision:      dec,
		Reasons:       reasons,
		ViolatedRules: sortedUniqueStrings(violated),
		PolicyHash:    ap.PolicyHash,
	}
}

func (a *App) buildActiveCedarPolicy(policies []store.OperatorPolicyRecord) ActivePolicySummary {
	prefs := a.loadCedarPolicyPrefs()
	reqAnc := true
	if prefs.RequireAnchored != nil {
		reqAnc = *prefs.RequireAnchored
	}
	kill := false
	if a.mkt != nil && a.mkt.Policy() != nil {
		kill, _, _, _, _, _, _ = a.mkt.Policy().Snapshot() //nolint:contextcheck // spendpolicy.Snapshot has no ctx
	}
	ap := ActivePolicySummary{
		PolicyID:        "pol-standard",
		Roles:           []string{},
		Domains:         []string{},
		MaxPerDeal:      250,
		MaxPerDay:       20000,
		ZeroConfMax:     1000,
		SortPreference:  prefs.SortPreference,
		PIIScrubMode:    prefs.PIIScrubMode,
		RequireAnchored: reqAnc,
		KillSwitch:      kill,
	}
	var active *store.OperatorPolicyRecord
	for i := range policies {
		if policies[i].Active && policies[i].RevokedAt == 0 {
			active = &policies[i]
			break
		}
	}
	if active != nil {
		ap.PolicyID = active.PolicyID
		ap.Roles = append([]string{}, active.Roles...)
		ap.Domains = append([]string{}, active.Domains...)
		if active.MaxPerDeal > 0 {
			ap.MaxPerDeal = active.MaxPerDeal
		}
		if active.MaxPerDay > 0 {
			ap.MaxPerDay = active.MaxPerDay
		}
		ap.ZeroConfMax = active.ZeroConfMax
	} else if a.mem != nil && a.mem.Chain() != nil && a.mem.Chain().SpendGuard() != nil {
		_, maxDay, _, _ := a.mem.Chain().SpendGuard().Stats()
		if maxDay > 0 {
			ap.MaxPerDay = maxDay
		}
	}
	ap.CedarDSL = generateCedarDSL(ap)
	sum := sha256.Sum256([]byte(ap.CedarDSL))
	ap.PolicyHash = hex.EncodeToString(sum[:])
	return ap
}

func (a *App) handleActivePolicy(w http.ResponseWriter, _ *http.Request) {
	policies, _ := a.mem.DB().ListOperatorPolicies()
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":           true,
		"activePolicy": a.buildActiveCedarPolicy(policies),
	})
}

func hostShortName(rawURL string) string {
	u, err := url.Parse(strings.TrimSpace(rawURL))
	if err == nil && u.Host != "" {
		return u.Host
	}
	return strings.TrimPrefix(strings.TrimPrefix(strings.TrimSpace(rawURL), "https://"), "http://")
}

func (a *App) buildDashboardHubSnapshot(netSec dashboardNetSection) []discovery.HubCatalogEntry {
	out := make([]discovery.HubCatalogEntry, 0, len(netSec.hostRows))
	seen := make(map[string]bool, len(netSec.hostRows))
	for _, row := range netSec.hostRows {
		u, _ := row["url"].(string)
		if u == "" || seen[u] {
			continue
		}
		seen[u] = true
		st, _ := row["state"].(string)
		src := "seed"
		if saved, _ := row["saved"].(bool); saved {
			src = "joined"
		}
		out = append(out, discovery.HubCatalogEntry{
			URL:        u,
			Name:       hostShortName(u),
			Source:     src,
			Connected:  st != "down",
			Reachable:  st != "down",
			LatencyMs:  0,
			Network:    a.mem.Chain().Network(),
			FeePreset:  "termsroute",
			Topics:     []string{"tm_nektar_market"},
			PeersCount: len(netSec.peers),
		})
	}
	return out
}

func (a *App) buildNetworkOffers(ctx context.Context, peers []discovery.PeerInfo, hubs []discovery.HubCatalogEntry) []NetworkOffer {
	selfPub := ""
	if a.mem != nil && a.mem.Chain() != nil {
		selfPub = strings.ToLower(strings.TrimSpace(a.mem.Chain().IdentityPubHex()))
	}
	hubNameByURL := make(map[string]string, len(hubs))
	defaultHubURL := ""
	for _, h := range hubs {
		hubNameByURL[h.URL] = h.Name
		if defaultHubURL == "" && h.Connected {
			defaultHubURL = h.URL
		}
	}
	seen := make(map[string]bool)
	offers := collectPeerNetworkOffers(peers, selfPub, hubNameByURL, defaultHubURL, seen)
	hubOffers := a.collectLocalHubNetworkOffers(ctx, selfPub, seen)
	// Propagate ONLY SPV-verified on-chain bonds by SellerPub (never wire CBOR key 115 DeclaredBondSats).
	verifiedBondByPub := make(map[string]uint64)
	for _, ho := range hubOffers {
		if ho.HasBond && ho.BondSats >= reputation.DefaultMinBondSats {
			pub := strings.ToLower(strings.TrimSpace(ho.SellerPub))
			if ho.BondSats > verifiedBondByPub[pub] {
				verifiedBondByPub[pub] = ho.BondSats
			}
		}
	}
	for i := range offers {
		pub := strings.ToLower(strings.TrimSpace(offers[i].SellerPub))
		if vs := verifiedBondByPub[pub]; vs >= reputation.DefaultMinBondSats {
			offers[i].HasBond = true
			offers[i].BondSats = vs
		}
	}
	offers = append(offers, hubOffers...)
	remoteOffers := a.collectRemoteHubNetworkOffers(ctx, selfPub, hubNameByURL, seen)
	offers = append(offers, remoteOffers...)
	return a.enrichOffersWithTrustAndFilterMuted(offers)
}

type peerOfferMeta struct {
	PeerPub string
	Handle  string
	HubURL  string
	HubName string
	Now     int64
}

func collectPeerNetworkOffers(
	peers []discovery.PeerInfo,
	selfPub string,
	hubNameByURL map[string]string,
	defaultHubURL string,
	seen map[string]bool,
) []NetworkOffer {
	offers := make([]NetworkOffer, 0)
	now := time.Now().Unix()
	for _, peer := range peers {
		if strings.EqualFold(peer.Pub, selfPub) {
			continue
		}
		hubURL := defaultHubURL
		if len(peer.SeenOnHosts) > 0 {
			hubURL = peer.SeenOnHosts[0]
		}
		meta := peerOfferMeta{
			PeerPub: peer.Pub,
			Handle:  firstNonEmpty(peer.Handle, shortStr(peer.Pub, 14)),
			HubURL:  hubURL,
			HubName: firstNonEmpty(hubNameByURL[hubURL], hostShortName(hubURL)),
			Now:     now,
		}
		for _, pk := range peer.Packs {
			offer, ok := peerPackToNetworkOffer(meta, pk, seen)
			if ok {
				offers = append(offers, offer)
			}
		}
	}
	return offers
}

func peerPackToNetworkOffer(meta peerOfferMeta, pk bstack.PackRef, seen map[string]bool) (NetworkOffer, bool) {
	price := pk.PriceSats
	if price == 0 {
		price = pk.QueryPriceSats
	}
	if price == 0 {
		return NetworkOffer{}, false
	}
	id := fmt.Sprintf("peer-%s-%s", shortStr(meta.PeerPub, 10), pk.Shard)
	if seen[id] {
		return NetworkOffer{}, false
	}
	seen[id] = true
	dom := "general"
	doms := append([]string{}, pk.Domains...)
	if len(doms) > 0 && strings.TrimSpace(doms[0]) != "" {
		dom = strings.TrimSpace(doms[0])
	} else {
		doms = []string{dom}
	}
	title := core.SanitizeUntrustedText(strings.ReplaceAll(pk.Shard, "-", " "), market.MaxPublicPreviewChars)
	summary := core.SanitizeUntrustedText(pk.Description, market.MaxPublicPreviewChars)
	if summary == "" {
		summary = fmt.Sprintf("Verified %s capsule (%d records) offered by %s.", dom, max(1, pk.Count), meta.Handle)
	}
	modes := append([]string{}, pk.EnabledModes...)
	if len(modes) == 0 {
		if pk.PricingMode != "" {
			modes = []string{pk.PricingMode}
		} else {
			modes = []string{"spot"}
		}
	}
	return NetworkOffer{
		ID:               id,
		Shard:            pk.Shard,
		Title:            title,
		Summary:          summary,
		PreviewSample:    core.SanitizeUntrustedText(pk.PreviewSample, market.MaxPublicPreviewChars),
		Domain:           dom,
		Domains:          doms,
		SellerHandle:     meta.Handle,
		SellerPub:        meta.PeerPub,
		HubURL:           meta.HubURL,
		HubName:          meta.HubName,
		PriceSats:        price,
		SatsPer1kUnits:   pk.SatsPer1kUnits,
		Grade:            strings.ToUpper(strings.TrimSpace(pk.Grade)),
		UnitCount:        pk.UnitCount,
		FreshnessClass:   strings.TrimSpace(pk.FreshnessClass),
		UsageRights:      strings.TrimSpace(pk.UsageRights),
		OntologyID:       strings.TrimSpace(pk.OntologyID),
		EnabledModes:     modes,
		QueryPriceSats:   pk.QueryPriceSats,
		QueryEndpoint:    strings.TrimSpace(pk.QueryEndpoint),
		HasBond:          false,
		BondSats:         0,
		DeclaredBondSats: pk.BondSats,
		SettlementMode:   "brc29",
		Records:          max(1, pk.Count),
		Sealed:           true,
		UpdatedAt:        meta.Now,
	}, true
}

func (a *App) collectLocalHubNetworkOffers(ctx context.Context, selfPub string, seen map[string]bool) []NetworkOffer {
	if a.cfg.Hub == nil || a.cfg.Hub.MarketLookup() == nil {
		return nil
	}
	qBytes, _ := json.Marshal(bstack.MarketQuery{Kind: bstack.KindOffer, Limit: 60})
	ans, err := a.cfg.Hub.MarketLookup().Lookup(ctx, &lookup.LookupQuestion{Service: bstack.LookupService, Query: qBytes})
	if err != nil || ans == nil {
		return nil
	}
	evs, ok := ans.Result.([]bstack.MarketEvent)
	if !ok {
		return nil
	}
	offers := make([]NetworkOffer, 0, len(evs))
	now := time.Now().Unix()
	origin := a.resolvedOverlayOrigin("")
	for _, ev := range evs {
		so, decErr := bstack.DecodeOfferPayload(ev.Payload.Body)
		if decErr != nil || strings.EqualFold(so.Offer.Pub, selfPub) || so.Offer.PriceSats == 0 {
			continue
		}
		off := so.Offer
		id := firstNonEmpty(off.OfferID, fmt.Sprintf("hub-%s-%s", shortStr(off.Pub, 8), off.Shard))
		if seen[id] {
			continue
		}
		seen[id] = true
		dom := "general"
		doms := append([]string{}, off.Domains...)
		if len(doms) > 0 && strings.TrimSpace(doms[0]) != "" {
			dom = strings.TrimSpace(doms[0])
		} else {
			doms = []string{dom}
		}
		summary := core.SanitizeUntrustedText(off.Description, market.MaxPublicPreviewChars)
		if summary == "" {
			summary = fmt.Sprintf("Anchored %s capsule from %s.", dom, shortStr(off.Pub, 12))
		}
		settleMode := "brc29"
		if len(off.SaleOffer) > 0 {
			settleMode = "escrow"
		}
		modes := []string{"spot"}
		if off.PricingMode != "" {
			modes = []string{off.PricingMode}
		}
		var verifiedBond uint64
		if a.mem != nil && a.mem.Chain() != nil {
			verifiedBond = market.VerifyOfferBondSats(ctx, off, a.mem.Chain())
		}
		offers = append(offers, NetworkOffer{
			ID:             id,
			Shard:          off.Shard,
			Title:          core.SanitizeUntrustedText(strings.ReplaceAll(off.Shard, "-", " "), market.MaxPublicPreviewChars),
			Summary:        summary,
			Domain:         dom,
			Domains:        doms,
			SellerHandle:   shortStr(off.Pub, 14),
			SellerPub:      off.Pub,
			HubURL:         origin,
			HubName:        "Local Hub",
			PriceSats:      off.PriceSats,
			SatsPer1kUnits: off.SatsPer1kUnits,
			Grade:          strings.ToUpper(strings.TrimSpace(off.Grade)),
			UnitCount:      off.UnitCount,
			FreshnessClass: strings.TrimSpace(off.FreshnessClass),
			SubjectVersion: strings.TrimSpace(off.SubjectVersion),
			UsageRights:    strings.TrimSpace(off.UsageRights),
			OntologyID:     strings.TrimSpace(off.OntologyID),
			EnabledModes:   modes,
			HasBond:        verifiedBond >= reputation.DefaultMinBondSats,
			BondSats:       verifiedBond,
			SettlementMode: settleMode,
			Records:        max(1, int(off.UnitCount)),
			Sealed:         true,
			UpdatedAt:      now,
		})
	}
	return offers
}

func (a *App) collectRemoteHubNetworkOffers(ctx context.Context, selfPub string, hubNameByURL map[string]string, seen map[string]bool) []NetworkOffer {
	if a.disc == nil {
		return nil
	}
	items := a.disc.LookupCatalogOffers(ctx, nil)
	if len(items) == 0 {
		return nil
	}
	offers := make([]NetworkOffer, 0, len(items))
	now := time.Now().Unix()
	for _, item := range items {
		off := item.Offer
		if strings.EqualFold(off.Pub, selfPub) || off.PriceSats == 0 {
			continue
		}
		id := firstNonEmpty(off.OfferID, fmt.Sprintf("hub-%s-%s", shortStr(off.Pub, 8), off.Shard))
		if seen[id] {
			continue
		}
		seen[id] = true
		dom := "general"
		doms := append([]string{}, off.Domains...)
		if len(doms) > 0 && strings.TrimSpace(doms[0]) != "" {
			dom = strings.TrimSpace(doms[0])
		} else {
			doms = []string{dom}
		}
		summary := core.SanitizeUntrustedText(off.Description, market.MaxPublicPreviewChars)
		if summary == "" {
			summary = fmt.Sprintf("Anchored %s capsule from %s.", dom, shortStr(off.Pub, 12))
		}
		handle := shortStr(off.Pub, 14)
		if peer, ok := a.disc.ResolveHandle(off.Pub); ok {
			handle = firstNonEmpty(peer.Handle, peer.ClaimedHandle, handle)
		}
		settleMode := "brc29"
		if len(off.SaleOffer) > 0 {
			settleMode = "escrow"
		}
		modes := []string{"spot"}
		if off.PricingMode != "" {
			modes = []string{off.PricingMode}
		}
		var verifiedBond uint64
		if a.mem != nil && a.mem.Chain() != nil {
			verifiedBond = market.VerifyOfferBondSats(ctx, off, a.mem.Chain())
		}
		hubURL := strings.TrimSpace(item.HostURL)
		offers = append(offers, NetworkOffer{
			ID:             id,
			Shard:          off.Shard,
			Title:          core.SanitizeUntrustedText(strings.ReplaceAll(off.Shard, "-", " "), market.MaxPublicPreviewChars),
			Summary:        summary,
			PreviewSample:  summary,
			Domain:         dom,
			Domains:        doms,
			SellerHandle:   handle,
			SellerPub:      off.Pub,
			HubURL:         hubURL,
			HubName:        firstNonEmpty(hubNameByURL[hubURL], hostShortName(hubURL), "Hub"),
			PriceSats:      off.PriceSats,
			SatsPer1kUnits: off.SatsPer1kUnits,
			Grade:          strings.ToUpper(strings.TrimSpace(off.Grade)),
			UnitCount:      off.UnitCount,
			FreshnessClass: strings.TrimSpace(off.FreshnessClass),
			SubjectVersion: strings.TrimSpace(off.SubjectVersion),
			UsageRights:    strings.TrimSpace(off.UsageRights),
			OntologyID:     strings.TrimSpace(off.OntologyID),
			EnabledModes:   modes,
			HasBond:        verifiedBond >= reputation.DefaultMinBondSats,
			BondSats:       verifiedBond,
			SettlementMode: settleMode,
			Records:        max(1, int(off.UnitCount)),
			Sealed:         true,
			UpdatedAt:      now,
		})
	}
	return offers
}

type marketBookBuildInput struct {
	ActivePolicy   ActivePolicySummary
	Listings       []store.SellListing
	NetOffers      []NetworkOffer
	Claimable      []ClaimableMatch
	Wants          []store.UnmatchedWantRecord
	Deals          []store.DealRecord
	Hubs           []discovery.HubCatalogEntry
	MutedSellers   []string
	TotalNotebooks int
	SpentToday     uint64
}

func collectShelfDomains(listings []store.SellListing) []string {
	shelfDomSet := make(map[string]bool)
	for _, l := range listings {
		for _, d := range l.Domains {
			if dl := strings.ToLower(strings.TrimSpace(d)); dl != "" {
				shelfDomSet[dl] = true
			}
		}
		if sh := strings.ToLower(strings.TrimSpace(l.Shard)); sh != "" {
			shelfDomSet[sh] = true
		}
	}
	return sortedMapKeys(shelfDomSet)
}

func buildMyShelfOfferQuotes(listings []store.SellListing) ([]MarketQuoteEntry, int) {
	offers := make([]MarketQuoteEntry, 0, len(listings))
	activeListings := 0
	for _, l := range listings {
		if !l.Active {
			continue
		}
		activeListings++
		dom := l.Shard
		if len(l.Domains) > 0 && l.Domains[0] != "" {
			dom = l.Domains[0]
		}
		offers = append(offers, MarketQuoteEntry{
			ID:                  "my:" + l.Shard,
			Side:                "my_ask",
			PriceSats:           l.PriceSats,
			Domain:              dom,
			Title:               strings.ReplaceAll(l.Shard, "-", " ") + " (My Shelf)",
			HubName:             "My Shelf",
			HubURL:              "local",
			Counterparty:        "You",
			RelevantToShelf:     true,
			Shard:               l.Shard,
			Sealed:              true,
			PolicyScore:         100,
			PolicyMatch:         true,
			WithinPolicyCap:     true,
			MatchesPolicyDomain: true,
			PolicyReasons:       []string{"Your live ask"},
			ViolatedRules:       []string{},
		})
	}
	return offers, activeListings
}

func (a *App) buildDashboardMarketBook(in marketBookBuildInput) MarketBook {
	shelfDomains := collectShelfDomains(in.Listings)
	isShelfRel := func(hay string) bool {
		low := strings.ToLower(hay)
		for _, d := range shelfDomains {
			if strings.Contains(low, d) || strings.Contains(d, low) {
				return true
			}
		}
		return false
	}

	myOffers, activeListings := buildMyShelfOfferQuotes(in.Listings)
	offers := make([]MarketQuoteEntry, 0, len(myOffers)+len(in.NetOffers))
	offers = append(offers, myOffers...)
	for _, o := range in.NetOffers {
		hay := o.Domain + " " + o.Title + " " + o.Summary
		offers = append(offers, scoreOfferQuote(in.ActivePolicy, o, hay, isShelfRel(hay), in.SpentToday))
	}

	defaultHub := ""
	if len(in.Hubs) > 0 {
		defaultHub = in.Hubs[0].URL
	}
	bids := make([]MarketQuoteEntry, 0, len(in.Claimable)+len(in.Wants))
	for _, c := range in.Claimable {
		hay := c.Domain + " " + c.Question + " " + c.MatchShard
		bids = append(bids, scoreBidQuote(in.ActivePolicy, bidQuoteInput{
			ID:           c.ID,
			Domain:       firstNonEmpty(c.Domain, "general"),
			Title:        c.Question,
			HubURL:       defaultHub,
			HubName:      hostShortName(defaultHub),
			Counterparty: "Matching buyer",
			Shard:        c.MatchShard,
			PriceSats:    c.RewardSats,
			Hay:          hay,
			Rel:          true,
			Fillable:     true,
			SpentToday:   in.SpentToday,
		}))
	}
	for _, w := range in.Wants {
		hay := w.Domain + " " + w.Query
		bids = append(bids, scoreBidQuote(in.ActivePolicy, bidQuoteInput{
			ID:           w.WantID,
			Domain:       firstNonEmpty(w.Domain, "general"),
			Title:        w.Query,
			HubURL:       defaultHub,
			HubName:      hostShortName(defaultHub),
			Counterparty: "Hub buyer",
			PriceSats:    w.MaxSats,
			Hay:          hay,
			Rel:          isShelfRel(hay),
			Fillable:     false,
			SpentToday:   in.SpentToday,
		}))
	}

	sortMarketQuotes(offers, bids, in.ActivePolicy.SortPreference)
	quotes := make([]MarketQuoteEntry, 0, len(bids)+len(offers))
	quotes = append(quotes, bids...)
	quotes = append(quotes, offers...)

	myDeals, totalEarned, totalSpent := buildMarketBookDeals(in.Deals)
	hubDepth := buildMarketHubDepth(in.Hubs, in.NetOffers, in.Wants, in.Claimable)
	summary := buildMarketBookSummary(marketBookSummaryInput{
		ListedCount:    activeListings,
		TotalNotebooks: in.TotalNotebooks,
		Offers:         offers,
		Bids:           bids,
		NetOffers:      in.NetOffers,
		Claimable:      in.Claimable,
		Wants:          in.Wants,
		Hubs:           in.Hubs,
		Earned:         totalEarned,
		Spent:          totalSpent,
	})

	muted := append([]string{}, in.MutedSellers...)
	return MarketBook{
		ShelfDomains: shelfDomains,
		ActivePolicy: in.ActivePolicy,
		Bids:         bids,
		Offers:       offers,
		Quotes:       quotes,
		MyDeals:      myDeals,
		HubDepth:     hubDepth,
		MutedSellers: muted,
		Summary:      summary,
	}
}

func scoreOfferQuote(ap ActivePolicySummary, o NetworkOffer, hay string, rel bool, spentToday uint64) MarketQuoteEntry {
	capSats := maxU64(1, ap.MaxPerDeal)
	withinCap := o.PriceSats <= capSats
	matchDom := matchesCedarDomain(ap.Domains, hay)
	dec := evaluateCedarAction(ap, cedarActionInput{
		Action:        "buy_capsule",
		PriceSats:     o.PriceSats,
		SpentToday:    spentToday,
		Domain:        firstNonEmpty(o.Domain, hay),
		Sealed:        o.Sealed,
		SellerTrusted: offerSellerTrusted(o),
		SellerBlocked: o.Reputation.TrustTier == "blocked",
	})
	match := dec.Decision == "ALLOW"
	score := 34
	if withinCap {
		score += 30
		score += int((1.0 - min(1.0, float64(o.PriceSats)/float64(capSats))) * 10)
	} else {
		score -= 22
	}
	if matchDom {
		score += 26
	}
	if rel {
		score += 10
	}
	if !match && score > 44 {
		score = 44
	}
	score = max(5, min(99, score))
	reasons := make([]string, 0, 4)
	if ap.KillSwitch {
		reasons = append(reasons, "Kill switch")
	}
	if matchDom {
		reasons = append(reasons, "Policy domain")
	} else {
		reasons = append(reasons, "Outside domains")
	}
	if withinCap {
		reasons = append(reasons, fmt.Sprintf("≤%ds cap", capSats))
	} else {
		reasons = append(reasons, fmt.Sprintf("Over %ds cap", capSats))
	}
	if o.HasBond {
		reasons = append(reasons, "Bonded")
	}
	repCopy := o.Reputation
	return MarketQuoteEntry{
		ID:                  o.ID,
		Side:                "ask",
		PriceSats:           o.PriceSats,
		Domain:              o.Domain,
		Title:               o.Title,
		HubName:             o.HubName,
		HubURL:              o.HubURL,
		Counterparty:        o.SellerHandle,
		SellerPub:           o.SellerPub,
		RelevantToShelf:     rel,
		Shard:               o.Shard,
		Records:             o.Records,
		Sealed:              o.Sealed,
		Grade:               o.Grade,
		UnitCount:           o.UnitCount,
		QueryPriceSats:      o.QueryPriceSats,
		HasQueryProbe:       strings.TrimSpace(o.QueryEndpoint) != "" && o.QueryPriceSats > 0,
		HasBond:             o.HasBond,
		BondSats:            o.BondSats,
		Reputation:          &repCopy,
		PolicyScore:         score,
		PolicyMatch:         match,
		WithinPolicyCap:     withinCap,
		MatchesPolicyDomain: matchDom,
		PolicyReasons:       reasons,
		ViolatedRules:       dec.ViolatedRules,
	}
}

type bidQuoteInput struct {
	ID           string
	Domain       string
	Title        string
	HubURL       string
	HubName      string
	Counterparty string
	Shard        string
	PriceSats    uint64
	Hay          string
	Rel          bool
	Fillable     bool
	SpentToday   uint64
}

func boundedBidPriceBonus(priceSats uint64) int {
	bonus := 0
	for step := uint64(20); step <= priceSats && bonus < 15; step += 20 {
		bonus++
	}
	return bonus
}

func scoreBidQuote(ap ActivePolicySummary, in bidQuoteInput) MarketQuoteEntry {
	matchDom := matchesCedarDomain(ap.Domains, in.Hay)
	dec := evaluateCedarAction(ap, cedarActionInput{
		Action:     "fill_bid",
		PriceSats:  in.PriceSats,
		SpentToday: in.SpentToday,
		Domain:     in.Domain,
		Sealed:     true,
	})
	match := dec.Decision == "ALLOW"
	score := 32
	if in.Fillable {
		score += 32
	}
	if matchDom {
		score += 22
	}
	if in.Rel {
		score += 8
	}
	score += boundedBidPriceBonus(in.PriceSats)
	if !match && score > 48 {
		score = 48
	}
	score = max(5, min(99, score))
	reasons := make([]string, 0, 3)
	if ap.KillSwitch {
		reasons = append(reasons, "Kill switch")
	}
	if in.Fillable {
		reasons = append(reasons, "Fillable now")
	}
	switch {
	case matchDom:
		reasons = append(reasons, "Policy domain")
	case in.Rel:
		reasons = append(reasons, "Shelf match")
	default:
		reasons = append(reasons, "Outside policy")
	}
	return MarketQuoteEntry{
		ID:                  in.ID,
		Side:                "bid",
		PriceSats:           in.PriceSats,
		Domain:              in.Domain,
		Title:               in.Title,
		HubName:             in.HubName,
		HubURL:              in.HubURL,
		Counterparty:        in.Counterparty,
		RelevantToShelf:     in.Rel,
		Shard:               in.Shard,
		FillableNow:         in.Fillable,
		PolicyScore:         score,
		PolicyMatch:         match,
		WithinPolicyCap:     true,
		MatchesPolicyDomain: matchDom,
		PolicyReasons:       reasons,
		ViolatedRules:       dec.ViolatedRules,
	}
}

func sortMarketQuotes(offers, bids []MarketQuoteEntry, sortPref string) {
	sortMarketOffers(offers, sortPref)
	sortMarketBids(bids, sortPref)
}

func sortMarketOffers(offers []MarketQuoteEntry, sortPref string) {
	sort.Slice(offers, func(i, j int) bool {
		a, b := offers[i], offers[j]
		switch sortPref {
		case "best_price":
			if a.WithinPolicyCap != b.WithinPolicyCap {
				return a.WithinPolicyCap
			}
			return a.PriceSats < b.PriceSats
		case "domain_first":
			if a.MatchesPolicyDomain != b.MatchesPolicyDomain {
				return a.MatchesPolicyDomain
			}
			if a.WithinPolicyCap != b.WithinPolicyCap {
				return a.WithinPolicyCap
			}
			if a.PolicyScore != b.PolicyScore {
				return a.PolicyScore > b.PolicyScore
			}
			return a.PriceSats < b.PriceSats
		default:
			if a.PolicyScore != b.PolicyScore {
				return a.PolicyScore > b.PolicyScore
			}
			if a.WithinPolicyCap != b.WithinPolicyCap {
				return a.WithinPolicyCap
			}
			return a.PriceSats < b.PriceSats
		}
	})
}

func sortMarketBids(bids []MarketQuoteEntry, sortPref string) {
	sort.Slice(bids, func(i, j int) bool {
		a, b := bids[i], bids[j]
		switch sortPref {
		case "best_price":
			return a.PriceSats > b.PriceSats
		case "domain_first":
			if a.MatchesPolicyDomain != b.MatchesPolicyDomain {
				return a.MatchesPolicyDomain
			}
			if a.PolicyScore != b.PolicyScore {
				return a.PolicyScore > b.PolicyScore
			}
			return a.PriceSats > b.PriceSats
		default:
			if a.PolicyScore != b.PolicyScore {
				return a.PolicyScore > b.PolicyScore
			}
			return a.PriceSats > b.PriceSats
		}
	})
}

func buildMarketBookDeals(deals []store.DealRecord) ([]RealDealPoint, uint64, uint64) {
	pts := make([]RealDealPoint, 0, len(deals))
	var earned, spent uint64
	for _, d := range deals {
		if d.Status != "settled" || d.PriceSats == 0 {
			continue
		}
		var delta int64
		if d.Role == "seller" {
			earned += d.PriceSats
			delta = int64(d.PriceSats) //nolint:gosec // priceSats fits comfortably in int64
		} else {
			spent += d.PriceSats
			delta = -int64(d.PriceSats) //nolint:gosec // priceSats fits comfortably in int64
		}
		preview := strings.TrimSpace(d.DeliveredText)
		if runes := []rune(preview); len(runes) > 180 {
			preview = strings.TrimSpace(string(runes[:179])) + "…"
		}
		pts = append(pts, RealDealPoint{
			ID:               d.DealID,
			At:               d.UpdatedAt * 1000,
			Role:             d.Role,
			DeltaSats:        delta,
			PriceSats:        d.PriceSats,
			Shard:            d.Shard,
			Cause:            fmt.Sprintf("%s · %d sats", d.Role, d.PriceSats),
			TxID:             d.PaymentTxID,
			CounterpartyPub:  d.CounterpartyPub,
			DeliveredPreview: preview,
			CanRate:          d.Role == "buyer" && len(d.DealReceiptJSON) > 0,
		})
	}
	sort.Slice(pts, func(i, j int) bool { return pts[i].At < pts[j].At })
	return pts, earned, spent
}

func buildMarketHubDepth(hubs []discovery.HubCatalogEntry, offers []NetworkOffer, wants []store.UnmatchedWantRecord, claimable []ClaimableMatch) []HubDepthEntry {
	out := make([]HubDepthEntry, 0, len(hubs))
	for i, h := range hubs {
		var prices []uint64
		for _, o := range offers {
			if o.HubURL == h.URL && o.PriceSats > 0 {
				prices = append(prices, o.PriceSats)
			}
		}
		reqCnt := 0
		if i == 0 {
			reqCnt += len(wants) + len(claimable)
		}
		var minP, maxP, sumP uint64
		for idx, p := range prices {
			sumP += p
			if idx == 0 || p < minP {
				minP = p
			}
			if p > maxP {
				maxP = p
			}
		}
		var avgP uint64
		if len(prices) > 0 {
			avgP = sumP / uint64(len(prices))
		}
		out = append(out, HubDepthEntry{
			URL:           h.URL,
			Name:          h.Name,
			Connected:     h.Connected,
			LatencyMs:     h.LatencyMs,
			OffersCount:   len(prices),
			RequestsCount: reqCnt,
			ToolsCount:    0,
			AvgPriceSats:  avgP,
			MinPriceSats:  minP,
			MaxPriceSats:  maxP,
		})
	}
	return out
}

type marketBookSummaryInput struct {
	ListedCount    int
	TotalNotebooks int
	Offers         []MarketQuoteEntry
	Bids           []MarketQuoteEntry
	NetOffers      []NetworkOffer
	Claimable      []ClaimableMatch
	Wants          []store.UnmatchedWantRecord
	Hubs           []discovery.HubCatalogEntry
	Earned         uint64
	Spent          uint64
}

func buildMarketBookSummary(in marketBookSummaryInput) MarketBookSummary {
	var shelfPrices, allPrices []uint64
	compliantOffers := 0
	for _, o := range in.Offers {
		if o.PriceSats > 0 {
			allPrices = append(allPrices, o.PriceSats)
			if o.RelevantToShelf {
				shelfPrices = append(shelfPrices, o.PriceSats)
			}
		}
		if o.Side == "ask" && o.PolicyMatch {
			compliantOffers++
		}
	}
	slices.Sort(shelfPrices)
	slices.Sort(allPrices)
	medianU64 := func(a []uint64) uint64 {
		if len(a) == 0 {
			return 0
		}
		mid := len(a) / 2
		if len(a)%2 == 1 {
			return a[mid]
		}
		return (a[mid-1] + a[mid]) / 2
	}
	firstU64 := func(a []uint64) uint64 {
		if len(a) == 0 {
			return 0
		}
		return a[0]
	}
	lastU64 := func(a []uint64) uint64 {
		if len(a) == 0 {
			return 0
		}
		return a[len(a)-1]
	}
	matchingBids := 0
	for _, b := range in.Bids {
		if b.RelevantToShelf {
			matchingBids++
		}
	}
	onlineHubs := 0
	for _, h := range in.Hubs {
		if h.Connected {
			onlineHubs++
		}
	}
	shelfPool := shelfPrices
	if len(shelfPool) == 0 {
		shelfPool = allPrices
	}
	return MarketBookSummary{
		ListedCount:          in.ListedCount,
		TotalNotebooks:       in.TotalNotebooks,
		ShelfMinAsk:          firstU64(shelfPool),
		ShelfMaxAsk:          lastU64(shelfPool),
		ShelfMedianAsk:       medianU64(shelfPool),
		AllMinAsk:            firstU64(allPrices),
		AllMaxAsk:            lastU64(allPrices),
		MatchingBidsCount:    matchingBids,
		CompliantOffersCount: compliantOffers,
		TotalEarnedSats:      in.Earned,
		TotalSpentSats:       in.Spent,
		NetSats:              int64(in.Earned) - int64(in.Spent), //nolint:gosec // bounded satoshi sum
		ActiveOffers:         len(in.NetOffers),
		OpenRequests:         len(in.Claimable) + len(in.Wants),
		OnlineHubs:           onlineHubs,
	}
}

// handleMarketAcquire enforces active AWS Cedar policy (or explicit 1-time override) and executes a real
// atomic purchase via the connected Market Broker for a discovered NetworkOffer.
func (a *App) handleMarketAcquire(w http.ResponseWriter, r *http.Request) {
	if a.broker == nil {
		writeJSON(w, http.StatusServiceUnavailable, map[string]any{"ok": false, "error": "market broker not attached"})
		return
	}
	var in struct {
		OfferID        string `json:"offerId"`
		OverridePolicy bool   `json:"overridePolicy"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 16384)).Decode(&in); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"ok": false, "error": err.Error()})
		return
	}
	offerID := strings.TrimSpace(in.OfferID)
	if offerID == "" {
		writeJSON(w, http.StatusBadRequest, map[string]any{"ok": false, "error": "offerId is required"})
		return
	}
	policies, _ := a.mem.DB().ListOperatorPolicies()
	activePolicy := a.buildActiveCedarPolicy(policies)
	target := a.findNetworkOfferByID(r.Context(), offerID)
	if target == nil {
		writeJSON(w, http.StatusNotFound, map[string]any{"ok": false, "error": "offer not found on connected hubs"})
		return
	}
	spentToday, _ := a.mem.DB().DailySpend("market_daily_spend")
	dec := evaluateCedarAction(activePolicy, cedarActionInput{
		Action:        "buy_capsule",
		PriceSats:     target.PriceSats,
		SpentToday:    spentToday,
		Domain:        target.Domain,
		Sealed:        target.Sealed,
		SellerTrusted: offerSellerTrusted(*target),
		SellerBlocked: target.Reputation.TrustTier == "blocked",
	})
	if dec.Decision == "DENY" && !in.OverridePolicy {
		writeJSON(w, http.StatusForbidden, map[string]any{
			"ok":            false,
			"error":         "CEDAR DENY: " + strings.Join(dec.Reasons, "; "),
			"cedarDecision": dec,
		})
		return
	}
	if okSign, signCode, signReason := a.checkBrc100SigningAllowed(r.Context()); !okSign {
		writeJSON(w, http.StatusConflict, map[string]any{
			"ok":    false,
			"code":  signCode,
			"error": signReason,
		})
		return
	}
	postBounty := false
	doms := append([]string{}, target.Domains...)
	if len(doms) == 0 && target.Domain != "" {
		doms = []string{target.Domain}
	}
	res, err := a.toolbox.ExecBuyCapsule(r.Context(), BuyCapsuleInput{
		Question:    firstNonEmpty(target.PreviewSample, target.Summary, target.Title),
		Domains:     doms,
		MaxSats:     target.PriceSats,
		TargetShard: "bought-" + target.Domain,
		PostBounty:  &postBounty,
	})
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"ok": false, "error": err.Error()})
		return
	}
	if resMap, isMap := res.(map[string]any); isMap {
		if okVal, hasOK := resMap["ok"].(bool); hasOK && !okVal {
			errMsg, _ := resMap["error"].(string)
			writeJSON(w, http.StatusBadRequest, map[string]any{
				"ok":     false,
				"error":  firstNonEmpty(errMsg, "purchase did not settle on connected hubs"),
				"result": res,
			})
			return
		}
	}
	a.BroadcastDashboardEvent("deal_settled")
	resp := map[string]any{
		"ok":                true,
		"shard":             "bought-" + target.Domain,
		"priceSats":         target.PriceSats,
		"cedarOverrideUsed": dec.Decision == "DENY",
		"result":            res,
	}
	for k, v := range buildAcquireAuditFields(a.mem.DB(), *target, res) {
		resp[k] = v
	}
	writeJSON(w, http.StatusOK, resp)
}
