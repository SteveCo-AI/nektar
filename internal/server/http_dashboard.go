package server

import (
	"context"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/kryptokrates/nektar/internal/discovery"
	"github.com/kryptokrates/nektar/internal/market"
	"github.com/kryptokrates/nektar/internal/memory"
	"github.com/kryptokrates/nektar/internal/memrepo"
	"github.com/kryptokrates/nektar/internal/policy"
	"github.com/kryptokrates/nektar/internal/store"
)

const (
	maxDashboardSSESubscribers = 64
	dashboardStateCacheTTL     = 2 * time.Second
)

// BuildDashboardState returns the exact typed `State` JSON expected by `ui/App.svelte`.
func (a *App) BuildDashboardState(ctx context.Context, baseURL string) map[string]any {
	if baseURL == "" {
		baseURL = strings.TrimRight(a.cfg.PublicURL, "/")
	}
	if baseURL == "" {
		baseURL = "http://127.0.0.1:18420"
	}
	var busSeq int64
	if a.mem != nil && a.mem.EventBus() != nil {
		busSeq = a.mem.EventBus().Seq()
	}
	cc, hasCaller := CallerAuthFromContext(ctx)
	isOp := !hasCaller || cc.IsOperator || (a.cfg.APIToken == "" && a.cfg.OperatorToken == "")
	sKey := stateCacheKey{
		baseURL:    baseURL,
		busSeq:     busSeq,
		dashGen:    a.dashGen.Load(),
		hasWF:      a.workflowClient() != nil,
		isOperator: isOp,
	}
	if cached, ok := a.stateCache.Get(sKey); ok {
		return cached
	}
	sfKey := fmt.Sprintf("%s|%d|%d|%t|%t", sKey.baseURL, sKey.busSeq, sKey.dashGen, sKey.hasWF, sKey.isOperator)
	val, _, _ := a.stateSF.Do(sfKey, func() (any, error) { //nolint:contextcheck // singleflight shares state snapshot across concurrent callers
		if cached, ok := a.stateCache.Get(sKey); ok {
			return cached, nil
		}
		sfCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 15*time.Second)
		defer cancel()
		built := a.buildDashboardStateUncached(sfCtx, baseURL, isOp)
		a.stateCache.Set(sKey, built, dashboardStateCacheTTL)
		return built, nil
	})
	if out, ok := val.(map[string]any); ok {
		return out
	}
	return a.buildDashboardStateUncached(ctx, baseURL, isOp)
}

func (a *App) buildDashboardStateUncached(ctx context.Context, baseURL string, isOp bool) map[string]any {
	cutoff24h := time.Now().Add(-24 * time.Hour).Unix()
	shards, _ := a.mem.ListUserShards()                //nolint:contextcheck // memory.Service.ListUserShards has no context parameter
	totalRecs, anchoredRecs, _ := a.mem.DB().CountFragments() //nolint:contextcheck // store.DB has no context parameter
	rcps, _ := a.mem.DB().ListReceipts(50)             //nolint:contextcheck // store.DB has no context parameter
	deals, _ := a.mem.DB().ListDeals(100)              //nolint:contextcheck // store.DB has no context parameter
	listings, _ := a.mem.DB().ListSellListings()       //nolint:contextcheck // store.DB has no context parameter
	policies, _ := a.mem.DB().ListOperatorPolicies()   //nolint:contextcheck // store.DB has no context parameter
	pendingApprs, _ := a.mem.DB().ListPendingApprovals() //nolint:contextcheck // store.DB has no context parameter

	rcpSec := a.buildDashboardReceipts(ctx, rcps, deals, cutoff24h, anchoredRecs)
	polSec := a.buildDashboardPolicies(policies)
	netSec := a.buildDashboardMarketAndNet(ctx, listings)
	autoSec := a.buildDashboardAutomation(ctx, deals, listings, pendingApprs)
	econSec := a.buildDashboardAutonomous(ctx, cutoff24h)
	treasury, bal := a.buildDashboardTreasury(ctx, rcpSec, polSec)

	repos, _ := a.mem.ListRepos(ctx)
	if repos == nil {
		repos = []memory.RepoSummary{}
	}
	var adminURL any
	if u := a.workflowAdminURL(); u != "" {
		adminURL = u
	}
	var pushURL any
	if a.broker != nil && a.broker.PublicURL() != "" {
		pushURL = a.broker.PublicURL()
	}
	coverage := 0.0
	if totalRecs > 0 {
		coverage = float64(anchoredRecs) / float64(totalRecs)
	}

	out := map[string]any{
		"network":       a.mem.Chain().Network(),
		"marketEnabled": a.MarketEnabled(),
		"model":         "nektar/v0.1-go",
		"pub":       shortStr(a.mem.Chain().IdentityPubHex(), 20),
		"uptimeSec": int64(time.Since(a.startedAt).Seconds()),
		"hub":       a.buildDashboardHubState(cutoff24h), //nolint:contextcheck // hub.Store has no context parameter
		"loop": buildDashboardLoop(dashboardLoopInput{
			marketEnabled:   a.MarketEnabled(),
			totalRecs:       totalRecs,
			anchoredRecs:    anchoredRecs,
			rcpCount:        len(rcps),
			bal:             bal,
			hasActivePolicy: polSec.hasActivePolicy,
			activeHostCount: len(netSec.activeHostURLs),
		}),
		"treasury":  treasury,
		"receipts": map[string]any{
			"count":     len(rcps),
			"earned":    rcpSec.earned,
			"earned24h": rcpSec.earned24h,
			"amounts":   rcpSec.amounts,
			"list":      rcpSec.list,
		},
		"memory": map[string]any{
			"shards":   len(shards),
			"repos":    len(repos),
			"records":  totalRecs,
			"anchored": anchoredRecs,
			"unproven": totalRecs - anchoredRecs,
			"coverage": coverage,
			"prover":   "SPV + Rúnar + Mangle + gnark BN254",
		},
		"zk":          a.buildDashboardZKReadiness(),
		"repos":       repos,
		"feed":        a.buildDashboardFeedForCaller(ctx, isOp, repos),
		"ai":          a.buildDashboardAIStatus(),
		"economics":  econSec.economics,
		"reputation": econSec.reputation,
		"distill":    econSec.distill,
		"autonomy":   a.buildDashboardAutonomy(),
		"market":     netSec.marketRows,
		"ticker":     a.BuildCommodityTicker(ctx, TickerFilter{}),
		"marketTape": autoSec.marketTape,
		"net": map[string]any{
			"hosts": netSec.hostRows, "seeds": discovery.DefaultSeedHosts(a.mem.Chain().Network()),
			"slots": map[string]int{"peers": len(netSec.peers), "bounties": len(netSec.unmatchedWants), "listings": len(listings)},
			"boot": "lightbsv-v1", "push": pushURL, "peers": netSec.peers, "bounties": []any{},
			"liquidity": netSec.liquidity, "unmatchedWants": netSec.unmatchedWants, "withholdings": netSec.withholdings,
		},
		"automation": map[string]any{
			"pending": autoSec.pendingRows, "standingOrders": autoSec.standingOrders, "ops": autoSec.ops, "deals": autoSec.dealFeed,
			"rt": map[string]any{"executor": autoSec.rtExecutor, "adminUrl": adminURL, "pending": autoSec.rtPending, "nextAt": autoSec.rtNextAt, "journal": autoSec.rtJournal},
		},
		"share":         map[string]any{"enabled": true, "url": baseURL + "/card"},
		"keyLifecycle":  a.buildKeyLifecycleState(),
		"accessAudit":   a.listAccessAudit(60),
		"governance":    a.buildGovernanceConfig(),
		"decisionChain": a.listDecisionChain(40),
		"settings": map[string]any{
			"policies": polSec.policyRows,
			"hosts":    map[string]any{"env": netSec.envHosts, "added": netSec.addedHosts, "blocked": netSec.blockedHosts},
		},
	}
	a.attachRetentionHooks(ctx, out, netSec.unmatchedWants, listings)
	claimableList, _ := out["claimable"].([]ClaimableMatch)
	hubsSnap := a.buildDashboardHubSnapshot(netSec)
	netOffers := a.buildNetworkOffers(ctx, netSec.peers, hubsSnap)
	activeCedar := a.buildActiveCedarPolicy(policies)
	spentToday, _ := a.mem.DB().DailySpend("market_daily_spend") //nolint:contextcheck // store.DB has no ctx
	out["anchorPolicy"] = a.getAnchorPolicy()
	out["hubs"] = hubsSnap
	out["networkOffers"] = netOffers
	out["marketBook"] = a.buildDashboardMarketBook(marketBookBuildInput{
		ActivePolicy:   activeCedar,
		Listings:       listings,
		NetOffers:      netOffers,
		Claimable:      claimableList,
		Wants:          netSec.unmatchedWants,
		Deals:          deals,
		Hubs:           hubsSnap,
		MutedSellers:   a.mem.DB().MutedSellers(), //nolint:contextcheck // store.DB has no ctx
		TotalNotebooks: len(repos),
		SpentToday:     spentToday,
	})
	return out
}

func (a *App) buildDashboardTreasury(ctx context.Context, rcpSec dashboardReceiptsSection, polSec dashboardPoliciesSection) (map[string]any, uint64) {
	addr, _ := a.mem.Chain().FundAddress()
	balBreakdown, _ := a.mem.Chain().Balance(ctx)
	bal := balBreakdown.SpendableSats
	feeRate := a.mem.Chain().FeeRateSatPerKB(ctx)
	dailySpent, _ := a.mem.DB().DailySpend("market_daily_spend") //nolint:contextcheck // store.DB.DailySpend has no context parameter
	spent := max(rcpSec.spent, dailySpent)

	var activeVault map[string]any
	if vRec, _, vErr := market.LoadActiveVault(a.mem.DB()); vErr == nil && vRec != nil && vRec.Satoshis > 0 { //nolint:contextcheck // market.LoadActiveVault has no context parameter
		activeVault = map[string]any{
			"txid":            vRec.TxID,
			"sats":            vRec.Satoshis,
			"maxPerSpendSats": vRec.State.PerTxCap,
			"paused":          vRec.State.Paused,
		}
	}
	custody := "embedded"
	if a.mem.Chain().WalletMode() == "client" {
		custody = "bsv-desktop"
	}
	assetBaskets := a.mem.Chain().ListAssetBaskets(ctx)
	var basketLockedSats uint64
	var basketItems int
	for _, b := range assetBaskets {
		basketLockedSats += b.TotalSats
		basketItems += b.Count
	}
	var spendGuard map[string]any
	if sg := a.mem.Chain().SpendGuard(); sg != nil {
		spentToday, maxDay, maxFee, txCount := sg.Stats()
		spendGuard = map[string]any{
			"spentToday": spentToday,
			"maxPerDay":  maxDay,
			"maxFee":     maxFee,
			"txCount":    txCount,
		}
	}
	a.refreshDesktopBrc100Session(ctx, false)
	brc100State := a.buildBrc100WalletState(bal, balBreakdown.ConfirmedSats)
	return map[string]any{
		"address":          addr,
		"identityPub":      a.mem.Chain().IdentityPubHex(),
		"sats":             bal,
		"confirmedSats":    balBreakdown.ConfirmedSats,
		"unprovenSats":     balBreakdown.UnprovenSats,
		"reservedSats":     balBreakdown.ReservedSats,
		"spent":            spent,
		"spent24h":         rcpSec.spent24h,
		"dailySpent":       dailySpent,
		"dailyCapSats":     polSec.dailyCapSats,
		"perDealCapSats":   polSec.perDealCapSats,
		"limits": map[string]any{
			"maxPerDay":  polSec.dailyCapSats,
			"maxPerDeal": polSec.perDealCapSats,
		},
		"spendGuard":       spendGuard,
		"vault":            activeVault,
		"utxos":            balBreakdown.SpendableCount,
		"fuelUtxos":        balBreakdown.FuelCount,
		"reserveUtxos":     balBreakdown.ReserveCount,
		"defaultUtxos":     balBreakdown.DefaultCount,
		"walletMode":       a.mem.Chain().WalletMode(),
		"custody":          custody,
		"brc100":           brc100State,
		"baskets":          assetBaskets,
		"basketItems":      basketItems,
		"basketLockedSats": basketLockedSats,
		"feeRateSatPerKB":  feeRate,
		"funded":           bal > 0 || custody == "bsv-desktop",
		"payments":         "BRC-100 + BRC-29 + AtomicBEEF",
	}, bal
}

type dashboardLoopInput struct {
	marketEnabled   bool
	totalRecs       int
	anchoredRecs    int
	rcpCount        int
	bal             uint64
	hasActivePolicy bool
	activeHostCount int
}

func buildDashboardLoop(in dashboardLoopInput) map[string]any {
	var steps []map[string]any
	nextStep := "verify"
	if !in.marketEnabled {
		steps = []map[string]any{
			{"name": "remember", "done": in.totalRecs > 0},
			{"name": "anchor", "done": in.anchoredRecs > 0},
			{"name": "prove", "done": in.rcpCount > 0},
			{"name": "verify", "done": in.rcpCount > 0 && in.anchoredRecs > 0},
		}
	} else {
		nextStep = "trade & earn"
		steps = []map[string]any{
			{"name": "memory seeded", "done": in.totalRecs > 0},
			{"name": "receipt issued", "done": in.rcpCount > 0},
			{"name": "wallet funded", "done": in.bal > 0},
			{"name": "policy approved", "done": in.hasActivePolicy},
			{"name": "network joined", "done": in.activeHostCount > 0},
		}
	}
	doneCount := 0
	for _, st := range steps {
		if st["done"].(bool) {
			doneCount++
		} else if nextStep == "verify" || nextStep == "trade & earn" {
			nextStep = st["name"].(string)
		}
	}
	return map[string]any{
		"steps":    steps,
		"done":     doneCount,
		"frontier": fmt.Sprintf("%d/%d", doneCount, len(steps)),
		"next":     nextStep,
	}
}

func (a *App) buildDashboardAIStatus() map[string]any {
	if a.broker == nil {
		return nil
	}
	mm := a.broker.MatcherMetrics()
	aiStatus := map[string]any{
		"enabled":      mm.Enabled,
		"mode":         mm.DefaultMode,
		"requests":     mm.Requests,
		"rejections":   mm.Rejections,
		"escalations":  mm.Escalations,
		"fallbacks":    mm.Fallbacks,
		"errors":       mm.Errors,
		"avgLatencyMs": mm.AvgLatencyMs,
	}
	if mm.ClientHealth != nil {
		aiStatus["endpoint"] = mm.ClientHealth.Endpoint
		aiStatus["model"] = mm.ClientHealth.Model
		aiStatus["circuitOpen"] = mm.ClientHealth.CircuitOpen
	}
	return aiStatus
}

func (a *App) buildDashboardHubState(_ int64) map[string]any {
	if a.cfg.Hub == nil {
		return nil
	}
	return map[string]any{
		"ready":               a.cfg.Hub.Ready(),
		"overlayOrigin":       a.resolvedOverlayOrigin(""),
		"topics":              len(a.cfg.Hub.Topics()),
		"lookups":             len(a.cfg.Hub.Lookups()),
		"defaultBboxOffice":   a.cfg.Hub.DefaultBboxOffice(),
		"defaultBstoreBucket": a.cfg.Hub.DefaultBstoreBucket(),
	}
}

// buildDashboardAutonomy exposes live Watchdog (consensus BSV PoW MTP clock-skew + circuit breaker),
// operator kill switch, BRC-42 encrypted backups, and Grade S subscription supervision status.
func (a *App) buildDashboardAutonomy() map[string]any {
	out := map[string]any{}
	if a.mkt != nil && a.mkt.Policy() != nil {
		kill, _, _, _, _, _, _ := a.mkt.Policy().Snapshot() //nolint:contextcheck // spendpolicy.Policy.Snapshot has no context parameter
		out["killSwitch"] = kill
	}
	if a.watchdog != nil {
		out["watchdog"] = a.watchdog.Status()
	}
	if a.broker != nil && a.broker.Subscriptions() != nil {
		out["subscriptions"] = a.broker.Subscriptions().Status()
	}
	if a.backupMgr != nil {
		out["backup"] = a.backupMgr.Status()
	}
	return out
}

// buildDashboardFeedForCaller builds the recent memory audit trail with automatic SPV settlement state,
// opening local CLKA previews for the authenticated local operator while failing closed for non-operator callers.
func (a *App) buildDashboardFeedForCaller(ctx context.Context, isOperator bool, repos []memory.RepoSummary) []map[string]any {
	recentFrags, _ := a.mem.DB().ListRecentFragments(60)
	return a.formatDashboardFeedRows(ctx, isOperator, recentFrags, repos)
}

func (a *App) formatDashboardFeedRows(ctx context.Context, isOperator bool, frags []store.FragmentRecord, repos []memory.RepoSummary) []map[string]any {
	unsettledList, uErr := a.mem.DB().ListUnsettledAnchors()
	unsettledKeys := make(map[string]bool, len(unsettledList))
	for _, ua := range unsettledList {
		unsettledKeys[fmt.Sprintf("%s#%d", ua.Shard, ua.N)] = true
	}
	anchorHeight := make(map[string]int64, len(repos)*2)
	repoBranches := make(map[string][]string, len(repos))
	for _, r := range repos {
		if len(r.Branches) > 0 {
			repoBranches[r.Repo] = append([]string(nil), r.Branches...)
		}
		for _, anc := range r.Anchors {
			if anc.BlockHeight > 0 {
				anchorHeight[fmt.Sprintf("%s#%d", r.Repo, anc.N)] = anc.BlockHeight
			}
		}
	}
	boughtMap := buildBoughtProvenanceMap(a.mem.DB())
	commitMetaByShard := make(map[string]map[string]memrepo.CommitObject, 8)
	feedRows := make([]map[string]any, 0, len(frags))
	for _, f := range frags {
		encrypted := f.BorgGroup != "" || f.LatticeEpoch > 0
		restricted := !isOperator && (f.Level > 0 || strings.HasPrefix(f.Shard, "repo-") || strings.HasPrefix(f.Shard, "code-"))
		rawPlain, hasPlain := a.dashboardReadablePlaintext(ctx, isOperator, restricted, f)
		aorgKind, claims, refines, projectedPlain := a.mem.InspectDashboardFragmentClaims(f, rawPlain)
		txt := a.dashboardFeedText(ctx, isOperator, restricted, f)
		if hasPlain && projectedPlain != "" {
			txt = shortStr(projectedPlain, 500)
		}
		batchKey := fmt.Sprintf("%s#%d", f.Shard, f.BatchN)
		// Fail closed if unsettled anchor lookup errored or fragment has no recorded anchor txid.
		settled := uErr == nil && f.BatchN >= 0 && f.AnchorTxID != "" && !unsettledKeys[batchKey]
		activeBranch := readActiveBranchKV(a.mem.DB(), f.Shard)
		branches := repoBranches[f.Shard]
		if len(branches) == 0 {
			branches = []string{"main"}
		}
		origin, purch := fragmentOriginAndPurchase(f.Shard, "", boughtMap)
		cMeta, hasCM := commitMetaByShard[f.Shard]
		if !hasCM {
			cMeta = a.loadCommitMetaMap(ctx, f.Shard)
			commitMetaByShard[f.Shard] = cMeta
		}
		revs := a.buildFragmentRevisions(ctx, f, fragmentRevisionBuildCtx{
			isOperator:    isOperator,
			activeBranch:  activeBranch,
			unsettledKeys: unsettledKeys,
			anchorHeight:  anchorHeight,
			commitMeta:    cMeta,
		})
		keyEpoch := f.LatticeEpoch
		if keyEpoch == 0 {
			keyEpoch = 1
		}
		envelopeScheme := "plaintext-spv"
		if encrypted {
			envelopeScheme = "clka-v3-ecdh"
		}
		row := map[string]any{
			"shard":          f.Shard,
			"seq":            f.Seq,
			"hdp":            f.HDP,
			"text":           txt,
			"encrypted":      encrypted,
			"borgGroup":      f.BorgGroup,
			"level":          f.Level,
			"class":          f.Class,
			"batchN":         f.BatchN,
			"anchorTxid":     f.AnchorTxID,
			"blockHeight":    anchorHeight[batchKey],
			"settled":        settled,
			"tainted":        f.Tainted,
			"createdAt":      f.CreatedAt,
			"path":           f.Path,
			"mediaType":      f.MediaType,
			"chirpUrl":       f.ChirpURL,
			"mpeRoot":        f.MPERoot,
			"commitHash":     f.CommitHash,
			"activeBranch":   activeBranch,
			"branches":       branches,
			"origin":         origin,
			"revisions":      revs,
			"aorgKind":       aorgKind,
			"keyEpoch":       keyEpoch,
			"envelopeScheme": envelopeScheme,
		}
		if len(claims) > 0 {
			row["claims"] = claims
		}
		if len(refines) > 0 {
			row["refines"] = refines
		}
		if purch != nil {
			row["purchase"] = purch
		}
		feedRows = append(feedRows, row)
	}
	return feedRows
}

func (a *App) dashboardReadablePlaintext(ctx context.Context, isOperator, restricted bool, f store.FragmentRecord) (string, bool) {
	if restricted || f.BorgGroup != "" {
		return "", false
	}
	if f.LatticeEpoch > 0 {
		if !isOperator {
			return "", false
		}
		plain, ok := a.mem.OpenLocalFragmentPreview(ctx, f)
		return plain, ok && strings.TrimSpace(plain) != ""
	}
	return string(f.Data), len(f.Data) > 0
}

func (a *App) dashboardFeedText(ctx context.Context, isOperator, restricted bool, f store.FragmentRecord) string {
	switch {
	case f.BorgGroup != "":
		return fmt.Sprintf("[encrypted · borg:%s · epoch %d]", f.BorgGroup, f.BorgEpoch)
	case f.LatticeEpoch > 0:
		if isOperator {
			if plain, ok := a.mem.OpenLocalFragmentPreview(ctx, f); ok && strings.TrimSpace(plain) != "" {
				return shortStr(plain, 500)
			}
		}
		return fmt.Sprintf("[encrypted · clka · L%d · epoch %d]", f.Level, f.LatticeEpoch)
	case restricted:
		return fmt.Sprintf("[redacted · operator clearance required · L%d]", f.Level)
	default:
		return shortStr(string(f.Data), 500)
	}
}

// handleDashboardFeed serves server-filtered Audit Trail entries (`GET /v1/feed?memory=<shard>&q=<query>&limit=60`)
// so smaller Memories and commit/txid searches stay reachable even when a large Memory has thousands of entries.
func (a *App) handleDashboardFeed(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	memName := strings.TrimSpace(r.URL.Query().Get("memory"))
	query := strings.TrimSpace(r.URL.Query().Get("q"))
	limit := 60
	if raw := strings.TrimSpace(r.URL.Query().Get("limit")); raw != "" {
		if n, err := strconv.Atoi(raw); err == nil && n > 0 {
			if n > 120 {
				n = 120
			}
			limit = n
		}
	}
	cc, hasCaller := CallerAuthFromContext(ctx)
	isOp := !hasCaller || cc.IsOperator || (a.cfg.APIToken == "" && a.cfg.OperatorToken == "")
	if memName != "" {
		if err := memory.ValidateShardName(memName, isOp); err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
			return
		}
	}
	repos, _ := a.mem.ListRepos(ctx)
	frags := a.collectDashboardFeedFragments(ctx, isOp, memName, query, limit)
	rows := a.formatDashboardFeedRows(ctx, isOp, frags, repos)
	writeJSON(w, http.StatusOK, map[string]any{
		"memory":  memName,
		"query":   query,
		"entries": rows,
	})
}

func (a *App) collectDashboardFeedFragments(ctx context.Context, isOp bool, memName, query string, limit int) []store.FragmentRecord {
	if query == "" {
		if memName != "" {
			frags, _ := a.mem.DB().ListRecentShardFragments(memName, limit)
			return frags
		}
		frags, _ := a.mem.DB().ListRecentFragments(limit)
		return frags
	}
	seen := make(map[string]bool, limit)
	out := make([]store.FragmentRecord, 0, limit)
	addFrag := func(f store.FragmentRecord) {
		key := fmt.Sprintf("%s#%d", f.Shard, f.Seq)
		if seen[key] || len(out) >= limit {
			return
		}
		seen[key] = true
		out = append(out, f)
	}
	if meta, err := a.mem.DB().SearchFragmentsMeta(memName, query, limit); err == nil {
		for _, f := range meta {
			addFrag(f)
		}
	}
	principal := policy.Principal{Type: "Agent", ID: "owner", Level: 100}
	if !isOp {
		principal = policy.Principal{Type: "Agent", ID: "viewer", Level: 0}
	}
	if rec, err := a.mem.Recall(ctx, memory.RecallInput{
		Memory:               memName,
		Query:                query,
		Principal:            principal,
		DisallowPrivate:      !isOp,
		DisallowBorg:         !isOp,
		IncludeCode:          true,
		AllowUnanchoredDraft: true,
		Limit:                limit,
	}); err == nil {
		for _, h := range rec {
			if f, fErr := a.mem.DB().GetFragment(h.Shard, h.Seq); fErr == nil && !f.Forgotten {
				addFrag(f)
			}
		}
	}
	if memName != "" && len(out) < limit {
		qLow := strings.ToLower(query)
		if recent, err := a.mem.DB().ListRecentShardFragments(memName, 120); err == nil {
			for _, f := range recent {
				txt := a.dashboardFeedText(ctx, isOp, !isOp && f.Level > 0, f)
				if strings.Contains(strings.ToLower(txt), qLow) {
					addFrag(f)
				}
			}
		}
	}
	return out
}

// handleDashboardFragment hydrates a single Memory fragment (`GET /v1/memory-fragment?shard=<shard>&seq=<seq>`)
// with full revision/branch/anchor metadata so deep links (`/m/<shard>/<seq>`) work reliably even for older
// fragments outside the top-60 dashboard feed.
func (a *App) handleDashboardFragment(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	shard := strings.TrimSpace(r.URL.Query().Get("shard"))
	if shard == "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "shard query parameter is required"})
		return
	}
	cc, hasCaller := CallerAuthFromContext(ctx)
	isOp := !hasCaller || cc.IsOperator || (a.cfg.APIToken == "" && a.cfg.OperatorToken == "")
	if err := memory.ValidateShardName(shard, isOp); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}

	var seq int64
	if rawSeq := strings.TrimSpace(r.URL.Query().Get("seq")); rawSeq != "" {
		parsed, err := strconv.ParseInt(rawSeq, 10, 64)
		if err != nil || parsed <= 0 {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid seq parameter"})
			return
		}
		seq = parsed
	}

	var frag store.FragmentRecord
	var found bool
	if seq > 0 {
		if f, err := a.mem.DB().GetFragment(shard, seq); err == nil {
			frag = f
			found = true
		}
	} else {
		if recent, err := a.mem.DB().ListRecentShardFragments(shard, 1); err == nil && len(recent) > 0 {
			frag = recent[0]
			found = true
		}
	}
	if !found || frag.Forgotten {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "memory fragment not found"})
		return
	}

	repos, _ := a.mem.ListRepos(ctx)
	rows := a.formatDashboardFeedRows(ctx, isOp, []store.FragmentRecord{frag}, repos)
	if len(rows) == 0 {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "memory fragment unavailable"})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":    true,
		"entry": rows[0],
	})
}

// handleDashboardBacklinks returns other Memories whose plaintext explicitly references
// `[[shard#seq]]`, `[[shard]]`, or `/m/<shard>/<seq>` (strictly honoring operator clearance).
func (a *App) handleDashboardBacklinks(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	shard := strings.TrimSpace(r.URL.Query().Get("shard"))
	if shard == "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "shard query parameter is required"})
		return
	}
	cc, hasCaller := CallerAuthFromContext(ctx)
	isOp := !hasCaller || cc.IsOperator || (a.cfg.APIToken == "" && a.cfg.OperatorToken == "")
	if err := memory.ValidateShardName(shard, isOp); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	var seq int64
	if rawSeq := strings.TrimSpace(r.URL.Query().Get("seq")); rawSeq != "" {
		if parsed, err := strconv.ParseInt(rawSeq, 10, 64); err == nil && parsed > 0 {
			seq = parsed
		}
	}

	type backlinkHit struct {
		Shard   string `json:"shard"`
		Seq     int64  `json:"seq"`
		Snippet string `json:"snippet"`
		Kind    string `json:"kind"` // wiki | link
	}
	patterns := buildBacklinkPatterns(shard, seq)
	recent, _ := a.mem.DB().ListRecentFragments(300)
	hits := make([]backlinkHit, 0, 8)
	for _, f := range recent {
		if f.Forgotten || (f.Shard == shard && (seq == 0 || f.Seq == seq)) {
			continue
		}
		if isInternalSkillShard(f.Shard, "") {
			continue
		}
		txt := a.dashboardFeedText(ctx, isOp, !isOp && f.Level > 0, f)
		if txt == "" || strings.HasPrefix(txt, "[redacted") || strings.HasPrefix(txt, "[encrypted") {
			continue
		}
		low := strings.ToLower(txt)
		kind := matchBacklinkKind(low, patterns)
		if kind == "" {
			continue
		}
		hits = append(hits, backlinkHit{
			Shard:   f.Shard,
			Seq:     f.Seq,
			Snippet: shortStr(strings.TrimSpace(txt), 140),
			Kind:    kind,
		})
		if len(hits) >= 20 {
			break
		}
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":        true,
		"shard":     shard,
		"seq":       seq,
		"backlinks": hits,
	})
}

type backlinkPattern struct {
	needle string
	kind   string
}

func buildBacklinkPatterns(shard string, seq int64) []backlinkPattern {
	sLow := strings.ToLower(strings.TrimSpace(shard))
	out := []backlinkPattern{
		{needle: "[[" + sLow + "]]", kind: "wiki"},
		{needle: "[[" + sLow + "|", kind: "wiki"},
	}
	if seq > 0 {
		seqStr := strconv.FormatInt(seq, 10)
		out = append(out,
			backlinkPattern{needle: "[[" + sLow + "#" + seqStr + "]]", kind: "wiki"},
			backlinkPattern{needle: "[[" + sLow + "#" + seqStr + "|", kind: "wiki"},
			backlinkPattern{needle: "/m/" + sLow + "/" + seqStr, kind: "link"},
		)
	}
	return out
}

func matchBacklinkKind(lowText string, patterns []backlinkPattern) string {
	for _, p := range patterns {
		idx := strings.Index(lowText, p.needle)
		if idx < 0 {
			continue
		}
		if p.kind == "link" {
			// Guard against prefix collisions like /m/policy/10 matching /m/policy/1.
			for offset := idx; offset >= 0; {
				after := offset + len(p.needle)
				if after >= len(lowText) || lowText[after] < '0' || lowText[after] > '9' {
					return p.kind
				}
				nextRel := strings.Index(lowText[after:], p.needle)
				if nextRel < 0 {
					break
				}
				offset = after + nextRel
			}
			continue
		}
		return p.kind
	}
	return ""
}

func (a *App) handleDashboardSSE(w http.ResponseWriter, r *http.Request) {
	flusher, ok := w.(http.Flusher)
	if !ok {
		http.Error(w, "streaming unsupported", http.StatusInternalServerError)
		return
	}
	ch := make(chan []byte, 32)
	a.evMu.Lock()
	if len(a.evSubs) >= maxDashboardSSESubscribers {
		a.evMu.Unlock()
		writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": "dashboard SSE subscriber limit reached"})
		return
	}
	a.evSubs[ch] = struct{}{}
	a.evMu.Unlock()
	defer func() {
		a.evMu.Lock()
		delete(a.evSubs, ch)
		close(ch)
		a.evMu.Unlock()
	}()

	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("Connection", "keep-alive")
	w.WriteHeader(http.StatusOK)
	_, _ = fmt.Fprint(w, "data: {\"event\":\"connected\"}\n\n")
	flusher.Flush()

	keepalive := time.NewTicker(15 * time.Second)
	defer keepalive.Stop()
	for {
		select {
		case <-r.Context().Done():
			return
		case <-a.stopCh:
			return
		case frame, ok := <-ch:
			if !ok {
				return
			}
			_, _ = fmt.Fprintf(w, "data: %s\n\n", frame)
			flusher.Flush()
		case <-keepalive.C:
			_, _ = fmt.Fprint(w, ": ping\n\n")
			flusher.Flush()
		}
	}
}
