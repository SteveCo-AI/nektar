package server

import (
	"context"
	"encoding/json"
	"io"
	"math"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/kryptokrates/nektar/internal/core"
	"github.com/kryptokrates/nektar/internal/discovery"
)

type arcEndpointTelemetry struct {
	Name            string `json:"name"`
	URL             string `json:"url"`
	Healthy         bool   `json:"healthy"`
	BreakerOpen     bool   `json:"breakerOpen"`
	LatencyMs       int64  `json:"latencyMs"`
	LastBroadcastAt int64  `json:"lastBroadcastAt"`
}

type hubTelemetryEntry struct {
	URL                     string   `json:"url"`
	Name                    string   `json:"name"`
	Provider                string   `json:"provider"`
	Source                  string   `json:"source"`
	Connected               bool     `json:"connected"`
	Reachable               bool     `json:"reachable"`
	Status                  string   `json:"status"`
	LatencyMs               int64    `json:"latencyMs"`
	PeersCount              int      `json:"peersCount"`
	Topics                  []string `json:"topics"`
	FeePreset               string   `json:"feePreset"`
	GaspLagSec              int64    `json:"gaspLagSec"`
	GaspErrorsTotal         int64    `json:"gaspErrorsTotal"`
	SponsorBalanceSats      uint64   `json:"sponsorBalanceSats"`
	SponsorReserveFloorSats uint64   `json:"sponsorReserveFloorSats"`
	OffersCount             int      `json:"offersCount"`
	RequestsCount           int      `json:"requestsCount"`
	ToolsCount              int      `json:"toolsCount"`
	LastSyncAt              int64    `json:"lastSyncAt"`
	LastProbedAt            int64    `json:"lastProbedAt"`
}

type telemetryMetricsPayload struct {
	MemoriesTotal           int     `json:"memoriesTotal"`
	UnanchoredFragments     int     `json:"unanchoredFragments"`
	AnchorsTotal            int     `json:"anchorsTotal"`
	PendingAnchors          int     `json:"pendingAnchors"`
	UnsettledAnchors        int     `json:"unsettledAnchors"`
	ReceiptsTotal           int64   `json:"receiptsTotal"`
	FeeBalanceSats          uint64  `json:"feeBalanceSats"`
	WalletUTXOs             int     `json:"walletUtxos"`
	SpendGuardSpentSats     uint64  `json:"spendGuardSpentSats"`
	SpendGuardDailyCapSats  uint64  `json:"spendGuardDailyCapSats"`
	WorkflowsAttached       int     `json:"workflowsAttached"`
	HubGaspLagSeconds       int64   `json:"hubGaspLagSeconds"`
	HubGaspErrorsTotal      int64   `json:"hubGaspErrorsTotal"`
	SPVTipAgeSeconds        int64   `json:"spvTipAgeSeconds"`
	SponsorBalanceSats      uint64  `json:"sponsorBalanceSats"`
	SponsorReserveFloorSats uint64  `json:"sponsorReserveFloorSats"`
	DiskFreeBytes           uint64  `json:"diskFreeBytes"`
	DiskFreeRatio           float64 `json:"diskFreeRatio"`
	ArcEndpointsTotal       int     `json:"arcEndpointsTotal"`
	ArcEndpointsHealthy     int     `json:"arcEndpointsHealthy"`
	ArcEndpointsOpenBreaker int     `json:"arcEndpointsOpenBreaker"`
	SQLiteWALBytes          int64   `json:"sqliteWalBytes"`
}

type telemetrySnapshotResponse struct {
	CollectedAt   int64                   `json:"collectedAt"`
	Network       string                  `json:"network"`
	MarketEnabled bool                    `json:"marketEnabled"`
	UptimeSeconds int64                   `json:"uptimeSeconds"`
	Metrics       telemetryMetricsPayload `json:"metrics"`
	Hubs          []hubTelemetryEntry     `json:"hubs"`
	ArcEndpoints  []arcEndpointTelemetry  `json:"arcEndpoints"`
}

func (a *App) handleTelemetry(w http.ResponseWriter, r *http.Request) {
	ctx, cancel := context.WithTimeout(r.Context(), 6*time.Second)
	defer cancel()
	force := r.URL.Query().Get("refresh") == "1" || r.URL.Query().Get("refresh") == "true"
	writeJSON(w, http.StatusOK, a.buildTelemetrySnapshot(ctx, force))
}

func (a *App) handleHubsProbe(w http.ResponseWriter, r *http.Request) {
	ctx, cancel := context.WithTimeout(r.Context(), 8*time.Second)
	defer cancel()
	snap := a.buildTelemetrySnapshot(ctx, true)
	a.BroadcastDashboardEvent("telemetry_updated")
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":        true,
		"telemetry": snap,
	})
}

func (a *App) handleHubSync(w http.ResponseWriter, r *http.Request) {
	var in struct {
		URL string `json:"url"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 16<<10)).Decode(&in); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid JSON body"})
		return
	}
	normURL, ok := normalizeHubOriginURL(in.URL)
	if !ok {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "valid http(s) hub URL required"})
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 8*time.Second)
	defer cancel()
	snap := a.buildTelemetrySnapshot(ctx, true)
	var matched *hubTelemetryEntry
	for i := range snap.Hubs {
		if n, nOK := normalizeHubOriginURL(snap.Hubs[i].URL); nOK && n == normURL {
			matched = &snap.Hubs[i]
			break
		}
	}
	if matched == nil {
		writeJSON(w, http.StatusNotFound, map[string]any{"ok": false, "error": "hub not found in catalog"})
		return
	}
	a.BroadcastDashboardEvent("telemetry_updated")
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":        true,
		"hub":       matched,
		"telemetry": snap,
	})
}

func (a *App) buildTelemetrySnapshot(ctx context.Context, forceProbe bool) telemetrySnapshotResponse {
	now := time.Now().Unix()
	netName := a.currentNetworkName()
	switch netName {
	case "main", "memory", "regtest":
	default:
		netName = "testnet"
	}
	m, arcEps := a.collectTelemetryMetricsAndArc(ctx)
	hubs, maxHubLag, totalHubErrs := a.collectHubTelemetry(ctx, forceProbe, m.SponsorBalanceSats, m.SponsorReserveFloorSats)
	if maxHubLag > m.HubGaspLagSeconds {
		m.HubGaspLagSeconds = maxHubLag
	}
	if totalHubErrs > m.HubGaspErrorsTotal {
		m.HubGaspErrorsTotal = totalHubErrs
	}
	return telemetrySnapshotResponse{
		CollectedAt:   now,
		Network:       netName,
		MarketEnabled: a.MarketEnabled(),
		UptimeSeconds: max(int64(time.Since(a.startedAt).Seconds()), 0),
		Metrics:       m,
		Hubs:          hubs,
		ArcEndpoints:  arcEps,
	}
}

func (a *App) collectTelemetryMetricsAndArc(ctx context.Context) (telemetryMetricsPayload, []arcEndpointTelemetry) {
	var m telemetryMetricsPayload

	if a.mem != nil && a.mem.DB() != nil {
		total, anchored, _ := a.mem.DB().CountFragments()
		m.MemoriesTotal = total
		m.UnanchoredFragments = max(0, total-anchored)
		m.AnchorsTotal, _ = a.mem.DB().CountAnchors()
		m.PendingAnchors, _ = a.mem.DB().CountPendingAnchors()
		m.UnsettledAnchors, _ = a.mem.DB().CountUnsettledAnchors()
		m.ReceiptsTotal, _ = a.mem.DB().CountReceipts()
		m.SQLiteWALBytes = a.mem.DB().WALSizeBytes()
	}

	arcEps := a.collectChainTelemetry(ctx, &m)

	spSt := a.SponsorStatusSnapshot()
	m.SponsorReserveFloorSats = spSt.ReserveFloorSats

	if a.workflowClient() != nil && a.isWorkflowAlive() {
		m.WorkflowsAttached = 1
	}

	if a.cfg.Hub != nil {
		_, lagSec, syncErrs, _ := a.cfg.Hub.GASPSyncMetrics()
		m.HubGaspLagSeconds = max(int64(lagSec), 0)
		m.HubGaspErrorsTotal = clampUint64ToInt64(syncErrs)
	}

	dataDir := strings.TrimSpace(a.cfg.DataDir)
	if dataDir == "" && a.mem != nil && a.mem.Chain() != nil {
		dataDir = a.mem.Chain().DataDir()
	}
	if dataDir == "" {
		dataDir = "."
	}
	if ds, err := core.DiskUsage(dataDir); err == nil {
		m.DiskFreeBytes = ds.FreeBytes
		m.DiskFreeRatio = ds.AvailRatio
	}
	return m, arcEps
}

func (a *App) collectChainTelemetry(ctx context.Context, m *telemetryMetricsPayload) []arcEndpointTelemetry {
	arcEps := make([]arcEndpointTelemetry, 0)
	if a.mem == nil || a.mem.Chain() == nil {
		return arcEps
	}
	ch := a.mem.Chain()
	if bal, err := ch.Balance(ctx); err == nil {
		m.FeeBalanceSats = bal.SpendableSats
		m.WalletUTXOs = bal.SpendableCount
	}
	if sg := ch.SpendGuard(); sg != nil {
		m.SpendGuardSpentSats, m.SpendGuardDailyCapSats, _, _ = sg.Stats()
	}
	if tr := ch.WitnessedTracker(); tr != nil {
		if age, _, ok := tr.LatestHeaderAge(); ok {
			m.SPVTipAgeSeconds = max(int64(age.Seconds()), 0)
		}
	}
	m.SponsorBalanceSats = ch.BalanceSats()
	for _, ep := range ch.BroadcasterHealth() {
		breakerOpen := ep.BreakerState == "open"
		healthy := !breakerOpen && !ep.Degraded
		m.ArcEndpointsTotal++
		if breakerOpen {
			m.ArcEndpointsOpenBreaker++
		} else if healthy {
			m.ArcEndpointsHealthy++
		}
		arcEps = append(arcEps, arcEndpointTelemetry{
			Name:        friendlyHostLabel(ep.URL),
			URL:         ep.URL,
			Healthy:     healthy,
			BreakerOpen: breakerOpen,
			LatencyMs:   int64(ep.EWMARTTMs),
		})
	}
	return arcEps
}

func clampUint64ToInt64(v uint64) int64 {
	if v > math.MaxInt64 {
		return math.MaxInt64
	}
	return int64(v)
}

func (a *App) collectHubTelemetry(ctx context.Context, forceProbe bool, localSponsorBal, localSponsorFloor uint64) ([]hubTelemetryEntry, int64, int64) {
	now := time.Now().Unix()
	var catalog []discovery.HubCatalogEntry
	if a.disc != nil {
		catalog = a.disc.ProbeHubCatalog(ctx, forceProbe)
	}
	scraped := a.scrapeCatalogMetrics(ctx, catalog)

	hubs := make([]hubTelemetryEntry, 0, len(catalog))
	var maxLag, sumErrs int64
	sponsor := [2]uint64{localSponsorBal, localSponsorFloor}
	for _, c := range catalog {
		norm, _ := normalizeHubOriginURL(c.URL)
		hs, hasScrape := scraped[norm]
		entry := buildHubTelemetryEntry(c, hs, hasScrape, now, sponsor)
		if entry.GaspLagSec > maxLag {
			maxLag = entry.GaspLagSec
		}
		sumErrs += entry.GaspErrorsTotal
		hubs = append(hubs, entry)
	}
	return hubs, maxLag, sumErrs
}

func (a *App) scrapeCatalogMetrics(ctx context.Context, catalog []discovery.HubCatalogEntry) map[string]hubMetricsSnapshot {
	urls := make([]string, 0, len(catalog))
	for _, c := range catalog {
		if !c.Reachable || c.NetworkMismatch {
			continue
		}
		if norm, ok := normalizeHubOriginURL(c.URL); ok {
			urls = append(urls, norm)
		}
	}
	scraped := make(map[string]hubMetricsSnapshot, len(urls))
	if len(urls) == 0 {
		return scraped
	}
	tokens := a.loadHubMetricsTokens(ctx)
	for _, hs := range a.scrapeHubMetricsConcurrent(ctx, urls, tokens) {
		if norm, ok := normalizeHubOriginURL(hs.URL); ok {
			scraped[norm] = hs
		}
	}
	return scraped
}

func buildHubTelemetryEntry(c discovery.HubCatalogEntry, hs hubMetricsSnapshot, hasScrape bool, now int64, sponsor [2]uint64) hubTelemetryEntry {
	status := "offline"
	if c.Connected && c.Reachable {
		status = "nominal"
		if hasScrape && (hs.GASPLagSeconds > 120 || hs.GASPSyncErrors > 0) {
			status = "degraded"
		}
	}
	src := c.Source
	if src != "seed" && src != "joined" && src != "discovered" {
		src = "discovered"
	}
	fee := "free"
	if c.FeePreset == "termsroute" {
		fee = "termsroute"
	}
	topics := c.Topics
	if topics == nil {
		topics = []string{}
	}
	peers := c.PeersCount
	var lag, errs int64
	if hasScrape {
		peers = max(peers, hs.GASPPeers)
		lag = max(hs.GASPLagSeconds, 0)
		errs = max(hs.GASPSyncErrors, 0)
	}
	name := strings.TrimSpace(c.Name)
	if name == "" {
		name = friendlyHostLabel(c.URL)
	}
	return hubTelemetryEntry{
		URL:                     c.URL,
		Name:                    name,
		Provider:                inferHubProvider(c.URL),
		Source:                  src,
		Connected:               c.Connected,
		Reachable:               c.Reachable,
		Status:                  status,
		LatencyMs:               c.LatencyMs,
		PeersCount:              peers,
		Topics:                  topics,
		FeePreset:               fee,
		GaspLagSec:              lag,
		GaspErrorsTotal:         errs,
		SponsorBalanceSats:      sponsor[0],
		SponsorReserveFloorSats: sponsor[1],
		LastSyncAt:              max(now-lag, 0),
		LastProbedAt:            now,
	}
}

func friendlyHostLabel(rawURL string) string {
	u, err := url.Parse(strings.TrimSpace(rawURL))
	if err != nil || u.Host == "" {
		return rawURL
	}
	return u.Host
}

func inferHubProvider(rawURL string) string {
	low := strings.ToLower(rawURL)
	switch {
	case strings.Contains(low, "127.0.0.1") || strings.Contains(low, "localhost"):
		return "local"
	case strings.Contains(low, "overlay2") || strings.Contains(low, "gcp"):
		return "gcp"
	case strings.Contains(low, "nektar.run"):
		return "hetzner"
	default:
		return "custom"
	}
}
