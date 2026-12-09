package server

import (
	"context"
	"encoding/json"
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/kryptokrates/nektar/internal/discovery"
	"github.com/kryptokrates/nektar/internal/market"
	"github.com/kryptokrates/nektar/internal/nmu"
	"github.com/kryptokrates/nektar/internal/reasoning"
	"github.com/kryptokrates/nektar/internal/store"
)

type dashboardReceiptsSection struct {
	earned    uint64
	earned24h uint64
	spent     uint64
	spent24h  uint64
	amounts   []uint64
	list      []map[string]any
}

func (a *App) buildDashboardReceipts(
	ctx context.Context,
	rcps []store.ReceiptRecord,
	deals []store.DealRecord,
	cutoff24h int64,
	anchoredRecs int,
) dashboardReceiptsSection {
	sec := dashboardReceiptsSection{
		amounts: make([]uint64, 0, len(rcps)+len(deals)),
		list:    make([]map[string]any, 0, len(rcps)),
	}
	for idx, r := range rcps {
		sec.list = append(sec.list, a.buildDashboardReceiptRow(ctx, idx, r, cutoff24h, anchoredRecs, &sec))
	}
	accumulateSettledDealTotals(deals, cutoff24h, &sec)
	return sec
}

// buildShardReceipts returns dashboard-shaped receipt rows citing the given memory shard, newest first.
func (a *App) buildShardReceipts(ctx context.Context, shard string, limit int) []map[string]any {
	rcps, err := a.mem.DB().ListReceiptsForShard(shard, limit)
	if err != nil || len(rcps) == 0 {
		return []map[string]any{}
	}
	_, anchoredRecs, _ := a.mem.DB().CountFragments() //nolint:contextcheck // store.DB.CountFragments has no context parameter
	cutoff24h := time.Now().Add(-24 * time.Hour).Unix()
	sec := dashboardReceiptsSection{
		list: make([]map[string]any, 0, len(rcps)),
	}
	for idx, r := range rcps {
		sec.list = append(sec.list, a.buildDashboardReceiptRow(ctx, idx, r, cutoff24h, anchoredRecs, &sec))
	}
	return sec.list
}

func (a *App) buildDashboardReceiptRow(
	ctx context.Context,
	idx int,
	r store.ReceiptRecord,
	cutoff24h int64,
	anchoredRecs int,
	sec *dashboardReceiptsSection,
) map[string]any {
	tok, _ := reasoning.ReceiptToken(r.ReceiptHash)
	var parsed reasoning.Receipt
	_ = json.Unmarshal(r.BodyJSON, &parsed)
	shSeen := make(map[string]bool)
	var shList []string
	for _, ref := range parsed.FragmentRefs {
		if !shSeen[ref.Shard] {
			shSeen[ref.Shard] = true
			shList = append(shList, ref.Shard)
		}
	}
	var satsVal any
	if parsed.Payment != nil && parsed.Payment.AmountSats > 0 {
		satsVal = parsed.Payment.AmountSats
		sec.earned += parsed.Payment.AmountSats
		if r.CreatedAt >= cutoff24h {
			sec.earned24h += parsed.Payment.AmountSats
		}
		sec.amounts = append(sec.amounts, parsed.Payment.AmountSats)
	}
	verdict := "amber"
	if idx < 20 && tok != "" {
		verdict = a.cachedVerifyReceiptVerdict(ctx, tok, r.AnchorTxID != "", anchoredRecs)
	}
	row := map[string]any{
		"seq":      r.ShardSeq,
		"tool":     "groundedAnswer",
		"sats":     satsVal,
		"shards":   shList,
		"at":       r.CreatedAt * 1000,
		"url":      "/v1/verify/" + tok,
		"token":    tok,
		"answer":   shortStr(parsed.Answer, 300),
		"anchored": r.AnchorTxID != "",
		"verdict":  verdict,
	}
	if parsed.ZKAttestation != nil {
		row["zkAttested"] = true
		row["zkCircuitId"] = parsed.ZKAttestation.CircuitID
		row["zkTier"] = parsed.ZKAttestation.VerificationTier
		row["zkProofCommit"] = parsed.ZKAttestation.ProofCommit
	}
	return row
}

func accumulateSettledDealTotals(deals []store.DealRecord, cutoff24h int64, sec *dashboardReceiptsSection) {
	for _, d := range deals {
		if d.Status != "settled" || d.PriceSats == 0 {
			continue
		}
		if d.Role == "seller" && d.PaymentTxID != "" {
			sec.earned += d.PriceSats
			if d.UpdatedAt >= cutoff24h {
				sec.earned24h += d.PriceSats
			}
			sec.amounts = append(sec.amounts, d.PriceSats)
		} else if d.Role == "buyer" {
			sec.spent += d.PriceSats
			if d.UpdatedAt >= cutoff24h {
				sec.spent24h += d.PriceSats
			}
		}
	}
}

func (a *App) cachedVerifyReceiptVerdict(ctx context.Context, tok string, hasAnchor bool, anchoredRecs int) string {
	cacheKey := fmt.Sprintf("%s:%t", tok, hasAnchor)
	if entry, ok := a.rcpVerdictCache.Get(cacheKey); ok && entry.anchoredRecs == anchoredRecs {
		return entry.verdict
	}
	verdict := "amber"
	if vr, vErr := a.mem.VerifyReceipt(ctx, tok); vErr == nil && vr != nil && vr.Verdict != "" {
		verdict = vr.Verdict
	}
	ttl := 5 * time.Second
	if verdict == "green" {
		ttl = 300 * time.Second
	}
	a.rcpVerdictCache.Set(cacheKey, cachedReceiptVerdict{
		verdict:      verdict,
		anchoredRecs: anchoredRecs,
	}, ttl)
	return verdict
}

type dashboardPoliciesSection struct {
	policyRows      []map[string]any
	hasActivePolicy bool
	dailyCapSats    uint64
	perDealCapSats  uint64
}

func (a *App) buildDashboardPolicies(policies []store.OperatorPolicyRecord) dashboardPoliciesSection {
	sec := dashboardPoliciesSection{
		policyRows: make([]map[string]any, 0, len(policies)),
	}
	for _, p := range policies {
		if p.Active {
			sec.hasActivePolicy = true
			if p.MaxPerDay > sec.dailyCapSats {
				sec.dailyCapSats = p.MaxPerDay
			}
			if p.MaxPerDeal > sec.perDealCapSats {
				sec.perDealCapSats = p.MaxPerDeal
			}
		}
		policyBody := map[string]any{
			"roles":   p.Roles,
			"domains": p.Domains,
			"limits": map[string]any{
				"maxPerDeal":  p.MaxPerDeal,
				"maxPerDay":   p.MaxPerDay,
				"zeroConfMax": p.ZeroConfMax,
			},
		}
		if strings.TrimSpace(p.AIPolicyJSON) != "" {
			var aiPol market.AIMatchingPolicy
			if json.Unmarshal([]byte(p.AIPolicyJSON), &aiPol) == nil {
				policyBody["aiMatching"] = aiPol
			}
		}
		row := map[string]any{
			"policyHash": p.PolicyHash,
			"policyId":   p.PolicyID,
			"approvedAt": maxI64(0, time.Now().Unix()-p.ApprovedAt),
			"approvedBy": p.ApprovedBy,
			"active":     p.Active,
			"policy":     policyBody,
		}
		if p.RevokedAt > 0 {
			row["revokedAt"] = maxI64(0, time.Now().Unix()-p.RevokedAt)
		}
		sec.policyRows = append(sec.policyRows, row)
	}
	return sec
}

type dashboardNetSection struct {
	marketRows     []map[string]any
	unmatchedWants []store.UnmatchedWantRecord
	withholdings   []discovery.WithholdingWarning
	envHosts       []string
	addedHosts     []string
	blockedHosts   []string
	activeHostURLs []string
	hostRows       []map[string]any
	peers          []discovery.PeerInfo
	liquidity      map[string]any
}

func (a *App) buildDashboardListingRow(ctx context.Context, l store.SellListing, hasActiveBond bool, baseURL string) map[string]any {
	frags, _ := a.mem.DB().ListFragments(l.Shard)          //nolint:contextcheck // store.DB has no context parameter
	works, shardEarned, _ := a.mem.DB().SellerShardStats(l.Shard) //nolint:contextcheck // store.DB has no context parameter
	feedEP := ""
	if baseURL != "" && l.SupportsMode(string(nmu.ModeSubscription)) {
		feedEP = baseURL + "/v1/market/feeds/" + l.Shard
	}
	bestGrade, totalUnits, _, _ := a.summarizeLocalListing(ctx, l, hasActiveBond, feedEP)
	enabled := l.EnabledModes()
	modeStrs := make([]string, 0, len(enabled))
	offerParts := make([]string, 0, len(enabled))
	for _, m := range enabled {
		modeStrs = append(modeStrs, m)
		switch nmu.PricingMode(m) {
		case nmu.ModeSpot:
			if l.PricePerUnit {
				offerParts = append(offerParts, fmt.Sprintf("%d sats/u", l.PriceSats))
			} else {
				offerParts = append(offerParts, fmt.Sprintf("%d sats", l.PriceSats))
			}
		case nmu.ModePerQuery:
			offerParts = append(offerParts, fmt.Sprintf("%d/q", l.QueryPriceSats))
		case nmu.ModeSubscription:
			offerParts = append(offerParts, fmt.Sprintf("%d/sub", l.SubscriptionPriceSats))
		}
	}
	offerSummary := strings.Join(offerParts, " · ")
	if offerSummary == "" {
		offerSummary = fmt.Sprintf("%d sats", l.PriceSats)
	}
	return map[string]any{
		"shard":                 l.Shard,
		"domains":               l.Domains,
		"records":               len(frags),
		"works":                 works,
		"earned":                shardEarned,
		"active":                l.Active,
		"offers":                offerSummary,
		"grade":                 string(bestGrade),
		"unitCount":             totalUnits,
		"modes":                 modeStrs,
		"priceSats":             l.PriceSats,
		"pricePerUnit":          l.PricePerUnit,
		"queryPriceSats":        l.QueryPriceSats,
		"subscriptionPriceSats": l.SubscriptionPriceSats,
		"freshnessClass":        l.FreshnessClass,
		"usageRights":           string(nmu.EffectiveRights(nmu.UsageRights(l.UsageRights))),
		"description":           l.Description,
		"previewSample":         l.PreviewSample,
	}
}

func (a *App) buildDashboardMarketAndNet(ctx context.Context, listings []store.SellListing) dashboardNetSection {
	hasActiveBond := false
	if bRec, _, bErr := market.LoadActiveBond(a.mem.DB()); bErr == nil && bRec != nil && !bRec.State.Seized { //nolint:contextcheck // market.LoadActiveBond has no context parameter
		hasActiveBond = true
	}
	baseURL := strings.TrimRight(strings.TrimSpace(a.cfg.PublicURL), "/")
	marketRows := make([]map[string]any, 0, len(listings))
	for _, l := range listings {
		marketRows = append(marketRows, a.buildDashboardListingRow(ctx, l, hasActiveBond, baseURL))
	}
	unmatchedWants, _ := a.mem.DB().ListUnmatchedWants(20) //nolint:contextcheck // store.DB has no context parameter
	if unmatchedWants == nil {
		unmatchedWants = []store.UnmatchedWantRecord{}
	}
	withholdings := a.disc.Withholdings()
	if withholdings == nil {
		withholdings = []discovery.WithholdingWarning{}
	}

	envHosts, addedHosts, blockedHosts := a.disc.HostLists() //nolint:contextcheck // discovery.HostLists has no context parameter
	if envHosts == nil {
		envHosts = []string{}
	}
	if addedHosts == nil {
		addedHosts = []string{}
	}
	if blockedHosts == nil {
		blockedHosts = []string{}
	}
	addedSet := make(map[string]bool, len(addedHosts))
	for _, u := range addedHosts {
		addedSet[u] = true
	}
	persistedHosts, _ := a.mem.DB().ListHosts() //nolint:contextcheck // store.DB.ListHosts has no context parameter
	hostState := make(map[string]string, len(persistedHosts))
	for _, h := range persistedHosts {
		hostState[h.URL] = h.State
	}
	activeHostURLs := a.disc.ActiveHosts() //nolint:contextcheck // discovery.ActiveHosts has no context parameter
	hostRows := make([]map[string]any, 0, len(activeHostURLs))
	for _, u := range activeHostURLs {
		st := hostState[u]
		if st == "" {
			st = "up"
		}
		hostRows = append(hostRows, map[string]any{
			"url":   u,
			"state": st,
			"saved": addedSet[u],
		})
	}
	peers := a.disc.Peers()
	if peers == nil {
		peers = []discovery.PeerInfo{}
	}
	var liquidity map[string]any
	if a.broker != nil {
		liquidity = a.broker.LiquidityMetrics() //nolint:contextcheck // market.Broker.LiquidityMetrics has no context parameter
	}
	return dashboardNetSection{
		marketRows:     marketRows,
		unmatchedWants: unmatchedWants,
		withholdings:   withholdings,
		envHosts:       envHosts,
		addedHosts:     addedHosts,
		blockedHosts:   blockedHosts,
		activeHostURLs: activeHostURLs,
		hostRows:       hostRows,
		peers:          peers,
		liquidity:      liquidity,
	}
}

type dashboardAutomationSection struct {
	pendingRows    []map[string]any
	standingOrders []market.StandingOrderState
	dealFeed       []map[string]any
	marketTape     []market.MarketTapeEvent
	ops            []map[string]any
	rtExecutor     string
	rtPending      []map[string]any
	rtJournal      []map[string]any
	rtNextAt       any
}

func (a *App) buildDashboardAutomation(
	ctx context.Context,
	deals []store.DealRecord,
	listings []store.SellListing,
	pendingApprs []store.ApprovalRecord,
) dashboardAutomationSection {
	pendingRows := make([]map[string]any, 0, len(pendingApprs))
	for _, p := range pendingApprs {
		pendingRows = append(pendingRows, map[string]any{
			"id":           p.ID,
			"reason":       p.Reason,
			"maxExtraSats": p.MaxExtraSats,
			"operationId":  p.DealID,
			"awakeableId":  p.AwakeableID,
			"expiresAt":    time.Unix(p.ExpiresAt, 0).UTC().Format(time.RFC3339),
		})
	}
	standingOrders := make([]market.StandingOrderState, 0)
	if a.broker != nil {
		for _, so := range a.broker.ListStandingOrders(ctx) {
			switch strings.ToLower(so.Status) {
			case "watching", "matching", "paused":
				standingOrders = append(standingOrders, so)
			}
		}
	}
	dealFeed := buildDashboardDealFeed(deals)
	marketTape := a.buildDashboardMarketTape(deals)
	rtExecutor, rtPending, rtJournal, rtNextAt := a.queryDashboardWorkflowTelemetry(ctx)

	ops := []map[string]any{}
	if a.broker != nil {
		ops = append(ops,
			map[string]any{"role": "broker", "kind": "overlay-lookup-feed", "state": "running"},
			map[string]any{"role": "broker", "kind": "nat-bbox-relay", "state": "running"},
		)
		if len(listings) > 0 {
			ops = append(ops, map[string]any{"role": "seller", "kind": fmt.Sprintf("auto-quote (%d shard)", len(listings)), "state": "running"})
		}
	}

	return dashboardAutomationSection{
		pendingRows:    pendingRows,
		standingOrders: standingOrders,
		dealFeed:       dealFeed,
		marketTape:     marketTape,
		ops:            ops,
		rtExecutor:     rtExecutor,
		rtPending:      rtPending,
		rtJournal:      rtJournal,
		rtNextAt:       rtNextAt,
	}
}

func buildDashboardDealFeed(deals []store.DealRecord) []map[string]any {
	dealFeed := make([]map[string]any, 0, min(len(deals), 24))
	for i, d := range deals {
		if i >= 24 {
			break
		}
		cause := d.Error
		if cause == "" {
			cause = fmt.Sprintf("%s · %d sats", d.Role, d.PriceSats)
		}
		entry := map[string]any{
			"op":            d.DealID,
			"at":            d.UpdatedAt * 1000,
			"to":            d.Status,
			"cause":         cause,
			"role":          d.Role,
			"priceSats":     d.PriceSats,
			"shard":         d.Shard,
			"paymentTxid":   d.PaymentTxID,
			"deliveredText": shortStr(d.DeliveredText, 180),
		}
		if len(d.MatchAuditJSON) > 0 {
			var ma market.MatchAudit
			if json.Unmarshal(d.MatchAuditJSON, &ma) == nil {
				entry["matchAudit"] = ma
			}
		}
		attachDealFeedZKMeta(entry, d.ChosenOfferJSON)
		dealFeed = append(dealFeed, entry)
	}
	return dealFeed
}

func attachDealFeedZKMeta(entry map[string]any, chosenOfferJSON []byte) {
	if len(chosenOfferJSON) == 0 {
		return
	}
	var offZK struct {
		ZKScheme        string `json:"zkScheme"`
		VerdictOutpoint string `json:"verdictOutpoint"`
		CiphertextMode  string `json:"ciphertextMode"`
	}
	if json.Unmarshal(chosenOfferJSON, &offZK) != nil || offZK.ZKScheme == "" {
		return
	}
	entry["zkScheme"] = offZK.ZKScheme
	if offZK.VerdictOutpoint != "" {
		entry["zkTier"] = "gear2_groth16"
		entry["verdictOutpoint"] = offZK.VerdictOutpoint
	} else {
		entry["zkTier"] = "gear1_plonk"
	}
	if offZK.CiphertextMode != "" {
		entry["ciphertextMode"] = offZK.CiphertextMode
	}
}

func (a *App) buildDashboardMarketTape(deals []store.DealRecord) []market.MarketTapeEvent {
	tapeSeen := make(map[string]bool)
	marketTape := make([]market.MarketTapeEvent, 0, 60)
	if a.broker != nil {
		for _, ev := range a.broker.RecentMarketEvents(48) {
			if ev.ID != "" && tapeSeen[ev.ID] {
				continue
			}
			if ev.ID != "" {
				tapeSeen[ev.ID] = true
			}
			marketTape = append(marketTape, ev)
		}
	}
	for i, d := range deals {
		if i >= 32 {
			break
		}
		if d.DealID != "" && tapeSeen[d.DealID] {
			continue
		}
		if d.DealID != "" {
			tapeSeen[d.DealID] = true
		}
		marketTape = append(marketTape, dealToTapeEvent(d))
	}
	sort.SliceStable(marketTape, func(i, j int) bool {
		return marketTape[i].At > marketTape[j].At
	})
	if len(marketTape) > 60 {
		marketTape = marketTape[:60]
	}
	return marketTape
}

func dealToTapeEvent(d store.DealRecord) market.MarketTapeEvent {
	side := "buy"
	if d.Role == "seller" {
		side = "sell"
	}
	var doms []string
	if d.Shard != "" {
		doms = []string{d.Shard}
	}
	summary := shortStr(strings.TrimSpace(d.DeliveredText), 140)
	if summary == "" {
		summary = d.Error
	}
	if summary == "" && d.Shard != "" {
		summary = "#" + d.Shard
	}
	return market.MarketTapeEvent{
		ID:      d.DealID,
		Kind:    "deal",
		Side:    side,
		Domains: doms,
		Summary: summary,
		Sats:    d.PriceSats,
		Shard:   d.Shard,
		Status:  d.Status,
		IsSelf:  true,
		At:      d.UpdatedAt * 1000,
	}
}

func isActiveWorkflowStatus(stLower string) bool {
	switch stLower {
	case "pending", "scheduled", "running", "suspended", "backing-off", "paused", "ready":
		return true
	default:
		return false
	}
}

func (a *App) queryDashboardWorkflowTelemetry(ctx context.Context) (rtExecutor string, rtPending, rtJournal []map[string]any, rtNextAt any) {
	rtExecutor = "unattached"
	rtPending = make([]map[string]any, 0)
	rtJournal = make([]map[string]any, 0)
	rc := a.workflowClient()
	if rc == nil {
		return rtExecutor, rtPending, rtJournal, nil
	}
	invs, qErr := rc.QueryInvocations(ctx, 25)
	if qErr != nil {
		return "workflows-unavailable", rtPending, rtJournal, nil
	}
	rtExecutor = "go-workflows"
	var earliestNext int64
	for _, inv := range invs {
		if isActiveWorkflowStatus(strings.ToLower(inv.Status)) {
			nextAt := inv.NextRetryAt
			if nextAt == 0 {
				nextAt = inv.ModifiedAt
			}
			if nextAt > 0 && (earliestNext == 0 || nextAt < earliestNext) {
				earliestNext = nextAt
			}
			rtPending = append(rtPending, map[string]any{
				"kind":        inv.Target,
				"operationId": inv.ID,
				"status":      inv.Status,
				"attempts":    inv.RetryCount,
				"nextAt":      nextAt,
				"lastError":   inv.LastFailureErr,
			})
		}
		cause := inv.LastFailureErr
		if cause == "" {
			cause = inv.ID
		}
		rtJournal = append(rtJournal, map[string]any{
			"op":    inv.Target,
			"at":    inv.ModifiedAt,
			"to":    inv.Status,
			"cause": cause,
		})
	}
	if earliestNext > 0 {
		rtNextAt = earliestNext
	}
	return rtExecutor, rtPending, rtJournal, rtNextAt
}
