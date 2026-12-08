package server

import (
	"context"
	"crypto/subtle"
	"fmt"
	"html"
	"net/http"
	"sort"
	"strings"
	"time"

	"github.com/kryptokrates/nektar/internal/core"
	"github.com/kryptokrates/nektar/internal/telemetry"
)

const (
	metricsCacheTTL     = 1 * time.Second
	maxMetricDomainsCap = 64
)

// Telemetry returns the server's shared Prometheus/OpenMetrics collector.
func (a *App) Telemetry() *telemetry.Collector {
	if a == nil {
		return nil
	}
	return a.tel
}

func (a *App) registerMetricsRoutes(mux *http.ServeMux) {
	mux.HandleFunc("GET /metrics", a.handlePublicGuardedMetrics)
	mux.Handle("GET /v1/metrics", a.withAuth(http.HandlerFunc(a.handleMetrics)))
	mux.Handle("GET /v1/metrics/summary", a.withAuth(http.HandlerFunc(a.handleMetricsSummary)))
	mux.Handle("GET /v1/telemetry", a.withAuth(http.HandlerFunc(a.handleTelemetry)))
	mux.Handle("POST /v1/hubs/probe", a.withOperatorAuth(http.HandlerFunc(a.handleHubsProbe)))
	mux.Handle("POST /v1/hubs/sync", a.withOperatorAuth(http.HandlerFunc(a.handleHubSync)))
	mux.Handle("PUT /v1/hubs/metrics-token", a.withOperatorAuth(http.HandlerFunc(a.handleSetHubMetricsToken)))
	mux.HandleFunc("GET /v1/widgets/badge/{token}", a.handleVerifyBadge)
}

// handlePublicGuardedMetrics serves GET /metrics strictly to direct loopback callers
// or requests authenticated with Bearer APIToken/OperatorToken (returning 403 to unauthenticated proxied/public traffic).
func (a *App) handlePublicGuardedMetrics(w http.ResponseWriter, r *http.Request) {
	if !core.IsStrictDirectLoopback(r) {
		if (a.cfg.APIToken == "" && a.cfg.OperatorToken == "") || !a.isBearerAuthorized(r) {
			writeJSON(w, http.StatusForbidden, map[string]string{
				"error": "metrics requires direct loopback or bearer authentication",
			})
			return
		}
	}
	a.handleMetrics(w, r)
}

func (a *App) isBearerAuthorized(r *http.Request) bool {
	auth := strings.TrimSpace(r.Header.Get("Authorization"))
	tok, ok := strings.CutPrefix(auth, "Bearer ")
	tok = strings.TrimSpace(tok)
	if !ok || tok == "" {
		return false
	}
	if a.cfg.APIToken != "" && subtle.ConstantTimeCompare([]byte(tok), []byte(a.cfg.APIToken)) == 1 {
		return true
	}
	if a.cfg.OperatorToken != "" && subtle.ConstantTimeCompare([]byte(tok), []byte(a.cfg.OperatorToken)) == 1 {
		return true
	}
	return false
}

func (a *App) recordTTFV() {
	if a.ttfvMs.Load() != 0 {
		return
	}
	ms := max(time.Since(a.startedAt).Milliseconds(), 1)
	a.ttfvMs.CompareAndSwap(0, ms)
}

func (a *App) handleMetrics(w http.ResponseWriter, r *http.Request) {
	workflowsAlive := a.workflowClient() != nil && a.isWorkflowAlive()
	wantWorkflowLine := "nektar_workflows_attached 0\n"
	if workflowsAlive {
		wantWorkflowLine = "nektar_workflows_attached 1\n"
	}
	if cached, ok := a.metricsCache.Get(wantWorkflowLine); ok && len(cached) > 0 {
		w.Header().Set("Content-Type", "text/plain; version=0.0.4; charset=utf-8")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write(cached)
		return
	}

	val, _, _ := a.metricsSF.Do(wantWorkflowLine, func() (any, error) { //nolint:contextcheck // singleflight callback uses WithoutCancel(r.Context())
		if cached, ok := a.metricsCache.Get(wantWorkflowLine); ok && len(cached) > 0 {
			return cached, nil
		}

		ctx, cancel := context.WithTimeout(context.WithoutCancel(r.Context()), 5*time.Second)
		defer cancel()
		built := a.buildMetricsPayload(ctx)
		a.metricsCache.Set(wantWorkflowLine, built, metricsCacheTTL)
		return built, nil
	})
	payload, _ := val.([]byte)
	w.Header().Set("Content-Type", "text/plain; version=0.0.4; charset=utf-8")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(payload)
}

func writePromGauge(b *strings.Builder, name, help string, val float64) {
	fmt.Fprintf(b, "# HELP %s %s\n# TYPE %s gauge\n%s %g\n", name, help, name, name, val)
}

func writePromCounter(b *strings.Builder, name, help string, val float64) {
	fmt.Fprintf(b, "# HELP %s %s\n# TYPE %s counter\n%s %g\n", name, help, name, name, val)
}

func (a *App) buildMetricsPayload(ctx context.Context) []byte {
	var b strings.Builder
	a.syncTelemetrySnapshot(ctx)
	if a.tel != nil {
		if raw, err := a.tel.GatherText(); err == nil && len(raw) > 0 {
			b.Write(raw)
		}
	}
	writePromGauge(&b, "nektar_uptime_seconds", "Seconds since nektar server started.", time.Since(a.startedAt).Seconds())
	writePromGauge(&b, "nektar_ttfv_ms", "Milliseconds from boot to first recall or groundedAnswer (0 if none yet).", float64(a.ttfvMs.Load()))

	a.writeMemoryMetrics(&b)      //nolint:contextcheck // store.DB count methods have no context parameter
	a.writeWalletMetrics(ctx, &b) //nolint:contextcheck // store.DB.CountObligations has no context parameter
	a.writeAutonomyMetrics(&b)
	a.writeOperationalReadinessMetrics(&b)
	a.writeBrokerMetrics(&b) //nolint:contextcheck // market.Broker.LiquidityMetrics has no context parameter
	a.writeHubMetrics(&b)    //nolint:contextcheck // hub.Store methods have no context parameter
	return []byte(b.String())
}

func (a *App) syncTelemetrySnapshot(ctx context.Context) {
	if a.tel == nil {
		return
	}
	var snap telemetry.WalletHealthSnapshot
	if a.mem != nil && a.mem.Chain() != nil {
		if bal, err := a.mem.Chain().Balance(ctx); err == nil {
			snap.UTXOCount = bal.SpendableCount
			snap.ConfirmedSats = bal.ConfirmedSats
			snap.PendingSats = bal.UnprovenSats + bal.ReservedSats
		}
		snap.SweepErrors = a.mem.Chain().SweepErrorsTotal()
	}
	a.tel.SetWalletHealth(snap)

	if a.disc != nil {
		a.tel.SetPostageDepth("market", a.disc.MarketPostageDepth())
	}
	if a.broker != nil {
		for tree, depth := range a.broker.PostageDepths() {
			a.tel.SetPostageDepth(tree, depth)
		}
	}

	activeSubs := 0
	if a.cfg.Hub != nil {
		_, lagSec, _, _ := a.cfg.Hub.GASPSyncMetrics()
		a.tel.SetGASPSyncLag(lagSec)
		activeSubs += a.cfg.Hub.SSESubscriberCount()
	}
	if a.broker != nil && a.broker.Subscriptions() != nil {
		activeSubs += a.broker.Subscriptions().Status().ActiveCount
	}
	a.tel.SetHubActiveSubscriptions(activeSubs)
}

func (a *App) writeOperationalReadinessMetrics(b *strings.Builder) {
	// 1. SPV Header freshness & height
	var spvAgeSec float64
	var spvHeight float64
	if a.mem != nil && a.mem.Chain() != nil && a.mem.Chain().WitnessedTracker() != nil {
		if age, h, ok := a.mem.Chain().WitnessedTracker().LatestHeaderAge(); ok {
			spvAgeSec = age.Seconds()
			spvHeight = float64(h)
		}
	}
	writePromGauge(b, "nektar_spv_tip_height", "Highest witnessed PoW block header height.", spvHeight)
	writePromGauge(b, "nektar_spv_tip_age_seconds", "Age in seconds of the highest witnessed PoW block header.", spvAgeSec)

	// 2. Multi-ARC Broadcaster health & circuit breakers
	var arcTotal, arcHealthy, arcOpen float64
	if a.mem != nil && a.mem.Chain() != nil {
		eps := a.mem.Chain().BroadcasterHealth()
		arcTotal = float64(len(eps))
		for _, ep := range eps {
			if ep.BreakerState == "open" {
				arcOpen++
			} else if !ep.Degraded {
				arcHealthy++
			}
		}
	}
	writePromGauge(b, "nektar_arc_endpoints_total", "Total configured BSV ARC broadcaster endpoints.", arcTotal)
	writePromGauge(b, "nektar_arc_endpoints_healthy", "Healthy BSV ARC broadcaster endpoints with closed circuit breakers.", arcHealthy)
	writePromGauge(b, "nektar_arc_endpoints_open_breaker", "BSV ARC broadcaster endpoints with open circuit breakers.", arcOpen)

	// 3. Sponsor-Treasury & Faucet circuit breaker telemetry
	var sponsorBal uint64
	if a.mem != nil && a.mem.Chain() != nil {
		sponsorBal = a.mem.Chain().BalanceSats()
	}
	spSt := a.SponsorStatusSnapshot()
	sponsorTripped := 0.0
	if spSt.CircuitTripped {
		sponsorTripped = 1.0
	}
	writePromGauge(b, "nektar_sponsor_balance_sats", "Current Hub/node wallet balance backing sponsor outlays in satoshis.", float64(sponsorBal))
	writePromGauge(b, "nektar_sponsor_reserve_floor_sats", "Protected Hub wallet reserve floor in satoshis below which sponsorship halts.", float64(spSt.ReserveFloorSats))
	writePromGauge(b, "nektar_sponsor_remaining_budget_sats", "Remaining satoshis available for sponsorship above reserve floor.", float64(spSt.RemainingBudgetSats))
	writePromGauge(b, "nektar_sponsor_dispensed_hourly_sats", "Satoshis dispensed by POST /v1/postage/sponsor in the active UTC hour.", float64(spSt.HourlySpentSats))
	writePromGauge(b, "nektar_sponsor_dispensed_daily_sats", "Satoshis dispensed by POST /v1/postage/sponsor in the active UTC day.", float64(spSt.DailySpentSats))
	writePromGauge(b, "nektar_sponsor_circuit_tripped", "1 if Sponsor-Treasury circuit breaker is tripped, 0 otherwise.", sponsorTripped)

	// 4. Filesystem free capacity
	dataDir := strings.TrimSpace(a.cfg.DataDir)
	if dataDir == "" && a.mem != nil && a.mem.Chain() != nil {
		dataDir = a.mem.Chain().DataDir()
	}
	if dataDir == "" {
		dataDir = "."
	}
	var diskFreeBytes, diskFreeRatio float64
	if ds, err := core.DiskUsage(dataDir); err == nil {
		diskFreeBytes = float64(ds.FreeBytes)
		diskFreeRatio = ds.AvailRatio
	}
	writePromGauge(b, "nektar_disk_free_bytes", "Free filesystem bytes on the Nektar data directory mount.", diskFreeBytes)
	writePromGauge(b, "nektar_disk_free_ratio", "Fraction of free filesystem capacity (0.0..1.0) on the data mount.", diskFreeRatio)

	// 5. Feed & Hub SSE subscribers + Dual-Hub GASP sync lag
	a.feedMu.Lock()
	feedSubs := a.feedSubCount
	a.feedMu.Unlock()
	writePromGauge(b, "nektar_feed_sse_subscribers", "Connected market shard feed SSE subscribers.", float64(feedSubs))

	var gaspLastUnix, gaspLagSec, gaspErrs, hubSSESubs float64
	if a.cfg.Hub != nil {
		lastSync, lagSec, syncErrs, _ := a.cfg.Hub.GASPSyncMetrics()
		gaspLastUnix = float64(lastSync)
		gaspLagSec = lagSec
		gaspErrs = float64(syncErrs)
		hubSSESubs = float64(a.cfg.Hub.SSESubscriberCount())
	}
	writePromGauge(b, "nektar_hub_gasp_last_sync_unix", "Unix timestamp of last clean BRC-88 GASP peer sync round.", gaspLastUnix)
	writePromGauge(b, "nektar_hub_gasp_lag_seconds", "Seconds elapsed since last clean BRC-88 GASP sync with configured peers.", gaspLagSec)
	writePromCounter(b, "nektar_hub_gasp_errors_total", "Total failed BRC-88 GASP or Replayer sync rounds.", gaspErrs)
	writePromGauge(b, "nektar_hub_sse_subscribers", "Connected WAN/NAT topic stream SSE subscribers on the embedded Hub.", hubSSESubs)
}

func (a *App) writeMemoryMetrics(b *strings.Builder) {
	var totalFrags, anchoredFrags, unsettledAnchors, pendingAnchors int
	var receiptCount, dealCount, walBytes int64
	if a.mem != nil && a.mem.DB() != nil {
		totalFrags, anchoredFrags, _ = a.mem.DB().CountFragments()
		receiptCount, _ = a.mem.DB().CountReceipts()
		dealCount, _ = a.mem.DB().CountDeals()
		unsettledAnchors, _ = a.mem.DB().CountUnsettledAnchors()
		pendingAnchors, _ = a.mem.DB().CountPendingAnchors()
		walBytes = a.mem.DB().WALSizeBytes()
	}
	unanchoredFrags := max(0, totalFrags-anchoredFrags)
	writePromGauge(b, "nektar_fragments_total", "Total active memory fragments stored.", float64(totalFrags))
	writePromGauge(b, "nektar_anchored_fragments_total", "Total anchored memory fragments.", float64(anchoredFrags))
	writePromGauge(b, "nektar_unanchored_fragments", "Active memory fragments not yet included in an anchor batch.", float64(unanchoredFrags))
	writePromGauge(b, "nektar_unsettled_anchors", "Broadcast batch anchors awaiting a mined BUMP Merkle proof.", float64(unsettledAnchors))
	writePromGauge(b, "nektar_pending_anchors", "In-flight anchor batches awaiting broadcast completion.", float64(pendingAnchors))
	writePromGauge(b, "nektar_receipts_total", "Total issued nektarr1 receipts.", float64(receiptCount))
	writePromCounter(b, "nektar_verify_views_total", "Total receipt verification views.", float64(a.verifyViews.Load()))
	writePromGauge(b, "nektar_deals_total", "Total market deals recorded.", float64(dealCount))
	writePromGauge(b, "nektar_sqlite_wal_bytes", "Current on-disk byte size of nektar.sqlite-wal.", float64(walBytes))
}

func (a *App) writeWalletMetrics(ctx context.Context, b *strings.Builder) {
	var feeBalanceSats, confirmedSats, unprovenSats, spentTodaySats, dailyCapSats, zeroConfExposure uint64
	var utxoCount, provenFuel, unprovenFuel, maxUnprovenDepth, spendTxCount, settleDepth int
	if a.mem != nil && a.mem.Chain() != nil {
		if bal, bErr := a.mem.Chain().Balance(ctx); bErr == nil {
			feeBalanceSats = bal.SpendableSats
			confirmedSats = bal.ConfirmedSats
			unprovenSats = bal.UnprovenSats
			utxoCount = bal.SpendableCount
			provenFuel = bal.ProvenFuelCount
			unprovenFuel = bal.UnprovenFuelCount
			maxUnprovenDepth = bal.MaxUnprovenDepth
		}
		if sg := a.mem.Chain().SpendGuard(); sg != nil {
			spentTodaySats, dailyCapSats, _, spendTxCount = sg.Stats()
		}
		zeroConfExposure, _ = a.mem.Chain().ZeroConfExposure()
		settleDepth = a.mem.Chain().SettleDepth()
	}
	writePromGauge(b, "nektar_fee_balance_sats", "Spendable wallet balance in satoshis.", float64(feeBalanceSats))
	if a.tel == nil {
		writePromGauge(b, "nektar_wallet_confirmed_sats", "Confirmed BUMP-verified wallet balance in satoshis.", float64(confirmedSats))
	}
	writePromGauge(b, "nektar_wallet_unproven_sats", "Unconfirmed wallet balance in satoshis.", float64(unprovenSats))
	writePromGauge(b, "nektar_wallet_utxos", "Spendable UTXO count in the wallet pool.", float64(utxoCount))
	writePromGauge(b, "nektar_wallet_proven_fuel_utxos", "Confirmed proven fuel UTXO count.", float64(provenFuel))
	writePromGauge(b, "nektar_wallet_unproven_fuel_utxos", "Unconfirmed fuel UTXO count.", float64(unprovenFuel))
	writePromGauge(b, "nektar_wallet_max_unproven_depth", "Maximum unconfirmed ancestor chain depth in wallet.", float64(maxUnprovenDepth))
	writePromGauge(b, "nektar_zeroconf_exposure_sats", "Active unconfirmed counterparty 0-conf exposure in satoshis.", float64(zeroConfExposure))
	writePromGauge(b, "nektar_settle_depth", "Required confirmation depth for value-final settlement.", float64(settleDepth))
	writePromGauge(b, "nektar_spend_guard_spent_sats", "Satoshis spent today under SpendGuard.", float64(spentTodaySats))
	writePromGauge(b, "nektar_spend_guard_daily_cap_sats", "Daily satoshi spend cap enforced by SpendGuard.", float64(dailyCapSats))
	writePromCounter(b, "nektar_spend_guard_tx_total", "Total broadcasts recorded by SpendGuard today.", float64(spendTxCount))

	if openOb, overdueOb, err := a.mem.DB().CountObligations(); err == nil { //nolint:contextcheck // store.DB.CountObligations has no context parameter
		writePromGauge(b, "nektar_obligations_open", "Open surviving commercial obligations.", float64(openOb))
		writePromGauge(b, "nektar_obligations_overdue", "Overdue surviving commercial obligations requiring attention.", float64(overdueOb))
	}
}

func (a *App) writeAutonomyMetrics(b *strings.Builder) {
	if a.mkt != nil {
		writePromGauge(b, "nektar_policy_tampered_total", "Active operator policy rows rejected for hash or signature tamper.", float64(a.mkt.Policy().TamperedPoliciesCount()))
	}
	if a.watchdog != nil {
		wst := a.watchdog.Status()
		paused := 0.0
		if wst.SpendPaused {
			paused = 1.0
		}
		writePromGauge(b, "nektar_autonomy_clock_offset_ms", "Median SNTP clock offset in milliseconds.", float64(wst.ClockOffsetMs))
		writePromGauge(b, "nektar_autonomy_spend_paused", "1 if Watchdog has paused autonomous spending, 0 otherwise.", paused)
		writePromGauge(b, "nektar_autonomy_slash_events_window", "Dead-feed slashing events recorded in the active breaker window.", float64(wst.SlashEventsWindow))
		writePromGauge(b, "nektar_autonomy_isolated_peers", "Number of per_query peer sellers currently isolated by circuit breaker.", float64(len(wst.IsolatedPeers)))
	}
	if a.broker != nil && a.broker.Subscriptions() != nil {
		sst := a.broker.Subscriptions().Status()
		writePromGauge(b, "nektar_subscriptions_active", "Active supervised Grade S buyer subscriptions.", float64(sst.ActiveCount))
		writePromCounter(b, "nektar_subscriptions_events_total", "Total Grade S subscription SSE events applied locally.", float64(sst.EventsTotal))
		writePromCounter(b, "nektar_subscriptions_slashes_total", "Total Grade S dead-feed slashing attestations emitted.", float64(sst.SlashesTotal))
	}
	if a.backupMgr != nil {
		bst := a.backupMgr.Status()
		writePromGauge(b, "nektar_backup_last_unix", "Unix timestamp of the last successful encrypted state backup.", float64(bst.LastBackupAt))
		writePromGauge(b, "nektar_backup_size_bytes", "Byte size of the last encrypted backup archive.", float64(bst.LastSizeBytes))
		writePromCounter(b, "nektar_backup_total", "Total completed encrypted state backups.", float64(bst.TotalBackups))
	}
	workflowsUp := 0.0
	if a.workflowClient() != nil && a.isWorkflowAlive() {
		workflowsUp = 1.0
	}
	writePromGauge(b, "nektar_workflows_attached", "1 if embedded go-workflows durable execution plane is attached, 0 otherwise.", workflowsUp)

	a.evMu.Lock()
	sseClients := len(a.evSubs)
	a.evMu.Unlock()
	writePromGauge(b, "nektar_sse_clients", "Connected dashboard SSE clients.", float64(sseClients))
	if a.sessionAudit != nil {
		_, auditEvents := a.sessionAudit.SnapshotRoot()
		writePromCounter(b, "nektar_session_audit_events_total", "Total structured session audit events committed to the LightBSV blogs Merkle buffer.", float64(auditEvents))
	}
}

func (a *App) writeBrokerMetrics(b *strings.Builder) {
	if a.broker == nil {
		return
	}
	liq := a.broker.LiquidityMetrics()
	writePromGauge(b, "nektar_liquidity_fill_rate", "Fraction of buyer wants that settled.", metricFloat(liq, "fillRate"))
	writePromGauge(b, "nektar_liquidity_zero_rate", "Fraction of buyer wants receiving zero offers.", metricFloat(liq, "zeroRate"))
	writePromGauge(b, "nektar_liquidity_hub_supply_share", "Share of settled deals filled by Hub supply.", metricFloat(liq, "hubSupplyShare"))
	writePromGauge(b, "nektar_liquidity_active_peers", "Verified peers announced on the directory lane.", metricFloat(liq, "activePeers"))

	mm := a.broker.MatcherMetrics()
	jevEnabled := 0.0
	if mm.Enabled {
		jevEnabled = 1.0
	}
	writePromGauge(b, "nektar_jev_enabled", "1 if Jev System One semantic matcher is enabled, 0 otherwise.", jevEnabled)
	writePromCounter(b, "nektar_jev_requests_total", "Total Jev AI semantic match evaluations executed.", float64(mm.Requests))
	writePromCounter(b, "nektar_jev_rejections_total", "Total wants or offers rejected by Jev semantic/policy post-gates.", float64(mm.Rejections))
	writePromCounter(b, "nektar_jev_escalations_total", "Total buyer deals escalated to operator Awakeable approval by Jev matcher.", float64(mm.Escalations))
	writePromCounter(b, "nektar_jev_fallbacks_total", "Total Jev matcher fallbacks to deterministic ranking.", float64(mm.Fallbacks))
	writePromCounter(b, "nektar_jev_input_tokens_total", "Total Jev AI input tokens consumed.", float64(mm.InputTokens))
	writePromGauge(b, "nektar_jev_avg_latency_ms", "Average Jev AI evaluation latency in milliseconds.", float64(mm.AvgLatencyMs))
	circuitOpen := 0.0
	if mm.ClientHealth != nil && mm.ClientHealth.CircuitOpen {
		circuitOpen = 1.0
	}
	writePromGauge(b, "nektar_jev_circuit_open", "1 if Jev AI client circuit breaker is currently open.", circuitOpen)
}

func (a *App) writeHubMetrics(b *strings.Builder) {
	if a.cfg.Hub == nil || a.cfg.Hub.MarketLookup() == nil {
		return
	}
	a.writeHubDomainMetrics(b)
}

func (a *App) writeHubDomainMetrics(b *strings.Builder) {
	stats := a.cfg.Hub.MarketLookup().DomainDensityStats()
	if len(stats) == 0 {
		return
	}
	sort.Slice(stats, func(i, j int) bool {
		ti := stats[i].Wants + stats[i].Offers
		tj := stats[j].Wants + stats[j].Offers
		if ti != tj {
			return ti > tj
		}
		return stats[i].Domain < stats[j].Domain
	})
	top := stats
	if len(top) > maxMetricDomainsCap {
		var otherWants, otherOffers int64
		for _, extra := range top[maxMetricDomainsCap:] {
			otherWants += extra.Wants
			otherOffers += extra.Offers
		}
		capped := make([]struct {
			Domain string
			Wants  int64
			Offers int64
		}, maxMetricDomainsCap+1)
		for i := range maxMetricDomainsCap {
			capped[i].Domain = stats[i].Domain
			capped[i].Wants = stats[i].Wants
			capped[i].Offers = stats[i].Offers
		}
		capped[maxMetricDomainsCap].Domain = "_other"
		capped[maxMetricDomainsCap].Wants = otherWants
		capped[maxMetricDomainsCap].Offers = otherOffers
		sort.Slice(capped, func(i, j int) bool { return capped[i].Domain < capped[j].Domain })
		fmt.Fprintln(b, "# HELP nektar_hub_wants_total Hub wants observed per domain.")
		fmt.Fprintln(b, "# TYPE nektar_hub_wants_total counter")
		for _, st := range capped {
			fmt.Fprintf(b, "nektar_hub_wants_total{domain=%q} %d\n", st.Domain, st.Wants)
		}
		fmt.Fprintln(b, "# HELP nektar_hub_offers_total Hub offers observed per domain.")
		fmt.Fprintln(b, "# TYPE nektar_hub_offers_total counter")
		for _, st := range capped {
			fmt.Fprintf(b, "nektar_hub_offers_total{domain=%q} %d\n", st.Domain, st.Offers)
		}
		return
	}
	sort.Slice(top, func(i, j int) bool { return top[i].Domain < top[j].Domain })
	fmt.Fprintln(b, "# HELP nektar_hub_wants_total Hub wants observed per domain.")
	fmt.Fprintln(b, "# TYPE nektar_hub_wants_total counter")
	for _, st := range top {
		fmt.Fprintf(b, "nektar_hub_wants_total{domain=%q} %d\n", st.Domain, st.Wants)
	}
	fmt.Fprintln(b, "# HELP nektar_hub_offers_total Hub offers observed per domain.")
	fmt.Fprintln(b, "# TYPE nektar_hub_offers_total counter")
	for _, st := range top {
		fmt.Fprintf(b, "nektar_hub_offers_total{domain=%q} %d\n", st.Domain, st.Offers)
	}
}

func (a *App) handleVerifyBadge(w http.ResponseWriter, r *http.Request) {
	if !a.allowVerifyIP(r) {
		http.Error(w, "rate limit exceeded", http.StatusTooManyRequests)
		return
	}
	releaseVerify, ok := a.acquireVerifySlot(r.Context())
	if !ok {
		http.Error(w, "verification capacity busy", http.StatusTooManyRequests)
		return
	}
	defer releaseVerify()
	tok := strings.TrimSpace(r.PathValue("token"))
	ver, err := a.mem.VerifyReceipt(r.Context(), tok)
	label := "nektar receipt"
	status := "unverified"
	color := "#dc2626"
	if err != nil {
		status = "tracker unavailable"
		color = "#d97706"
	} else if ver != nil {
		switch ver.Verdict {
		case "green":
			status = "verified"
			color = "#16a34a"
		case "amber":
			switch {
			case ver.CitationsUnavailable > 0:
				status = "tracker unavailable"
			case ver.CitationsSuperseded > 0:
				status = "superseded"
			default:
				status = "anchored pending"
			}
			color = "#d97706"
		default:
			switch {
			case ver.CitationsContradicted > 0:
				status = "contradicted"
			case ver.CitationsSuperseded > 0:
				status = "superseded"
			default:
				status = "unverified"
			}
			color = "#dc2626"
		}
	}
	leftW := 96
	rightW := max(10+len(status)*7, 76)
	totalW := leftW + rightW
	svg := fmt.Sprintf(`<svg xmlns="http://www.w3.org/2000/svg" width="%d" height="20" role="img" aria-label="%s: %s">
<linearGradient id="s" x2="0" y2="100%%"><stop offset="0" stop-color="#bbb" stop-opacity=".1"/><stop offset="1" stop-opacity=".1"/></linearGradient>
<clipPath id="r"><rect width="%d" height="20" rx="3" fill="#fff"/></clipPath>
<g clip-path="url(#r)">
  <rect width="%d" height="20" fill="#221e1d"/>
  <rect x="%d" width="%d" height="20" fill="%s"/>
  <rect width="%d" height="20" fill="url(#s)"/>
</g>
<g fill="#fff" text-anchor="middle" font-family="Verdana,Geneva,DejaVu Sans,sans-serif" font-size="11">
  <text x="%d" y="14">%s</text>
  <text x="%d" y="14">%s</text>
</g>
</svg>`,
		totalW, html.EscapeString(label), html.EscapeString(status),
		totalW, leftW, leftW, rightW, color, totalW,
		leftW/2, html.EscapeString(label),
		leftW+rightW/2, html.EscapeString(status),
	)
	w.Header().Set("Content-Type", "image/svg+xml; charset=utf-8")
	w.Header().Set("Cache-Control", "public, max-age=60")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write([]byte(svg))
}
