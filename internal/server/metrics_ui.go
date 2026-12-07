package server

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"io"
	"net/http"
	"net/url"
	"os"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/kryptokrates/nektar/internal/chain"
	"github.com/kryptokrates/nektar/internal/core"
	"github.com/kryptokrates/nektar/internal/discovery"
)

const (
	hubMetricsTokensKVKey   = "ui.hub_metrics_tokens.v1"
	hubMetricsScrapeTimeout = 4 * time.Second
	maxHubMetricsBodyBytes  = 512 << 10
)

type localMetricsSnapshot struct {
	Network             string             `json:"network"`
	UptimeSeconds       float64            `json:"uptimeSeconds"`
	Goroutines          float64            `json:"goroutines"`
	HeapAllocBytes      float64            `json:"heapAllocBytes"`
	WalletConfirmedSats float64            `json:"walletConfirmedSats"`
	WalletPendingSats   float64            `json:"walletPendingSats"`
	WalletUTXOCount     float64            `json:"walletUtxoCount"`
	SPVTipHeight        float64            `json:"spvTipHeight"`
	SPVTipAgeSeconds    float64            `json:"spvTipAgeSeconds"`
	SPVValidTotal       float64            `json:"spvValidTotal"`
	SPVInvalidTotal     float64            `json:"spvInvalidTotal"`
	ActiveSubscriptions float64            `json:"activeSubscriptions"`
	GASPSyncLagSeconds  float64            `json:"gaspSyncLagSeconds"`
	SweepErrorsTotal    float64            `json:"sweepErrorsTotal"`
	DiskFreeBytes       float64            `json:"diskFreeBytes"`
	DiskFreeRatio       float64            `json:"diskFreeRatio"`
	PostageDepth        map[string]float64 `json:"postageDepth,omitempty"`
	FragmentsTotal      float64            `json:"fragmentsTotal"`
	ReceiptsTotal       float64            `json:"receiptsTotal"`
	DealsTotal          float64            `json:"dealsTotal"`
	RawText             string             `json:"rawText"`
}

type hubMetricsSnapshot struct {
	URL              string  `json:"url"`
	Reachable        bool    `json:"reachable"`
	Status           string  `json:"status"`
	Version          string  `json:"version,omitempty"`
	Network          string  `json:"network,omitempty"`
	LatencyMs        int64   `json:"latencyMs"`
	GASPPeers        int     `json:"gaspPeers"`
	GASPLagSeconds   int64   `json:"gaspLagSeconds"`
	GASPSyncErrors   int64   `json:"gaspSyncErrors"`
	SSESubscribers   int     `json:"sseSubscribers"`
	Topics           int     `json:"topics"`
	Lookups          int     `json:"lookups"`
	TokenConfigured  bool    `json:"tokenConfigured"`
	MetricsStatus    string  `json:"metricsStatus"` // "live", "forbidden", "no_token", "error"
	MetricsError     string  `json:"metricsError,omitempty"`
	UptimeSeconds    float64 `json:"uptimeSeconds,omitempty"`
	Goroutines       float64 `json:"goroutines,omitempty"`
	HeapAllocBytes   float64 `json:"heapAllocBytes,omitempty"`
	DiskFreeBytes    float64 `json:"diskFreeBytes,omitempty"`
	DiskFreeRatio    float64 `json:"diskFreeRatio,omitempty"`
	SPVTipHeight     float64 `json:"spvTipHeight,omitempty"`
	SPVTipAgeSeconds float64 `json:"spvTipAgeSeconds,omitempty"`
	Records          float64 `json:"records,omitempty"`
	JournalLines     float64 `json:"journalLines,omitempty"`
	RawText          string  `json:"rawText,omitempty"`
}

type metricsSummaryResponse struct {
	OK          bool                 `json:"ok"`
	GeneratedAt int64                `json:"generatedAt"`
	Local       localMetricsSnapshot `json:"local"`
	Hubs        []hubMetricsSnapshot `json:"hubs"`
}

type setHubMetricsTokenReq struct {
	URL   string `json:"url"`
	Token string `json:"token"`
}

func (a *App) handleMetricsSummary(w http.ResponseWriter, r *http.Request) {
	ctx, cancel := context.WithTimeout(r.Context(), 6*time.Second)
	defer cancel()

	rawLocal := string(a.buildMetricsPayload(ctx))
	localSnap := parseLocalPrometheusSnapshot(rawLocal, a.currentNetworkName())
	hubURLs := a.metricsHubTargets()
	tokens := a.loadHubMetricsTokens(ctx)
	hubSnaps := a.scrapeHubMetricsConcurrent(ctx, hubURLs, tokens)

	writeJSON(w, http.StatusOK, metricsSummaryResponse{
		OK:          true,
		GeneratedAt: time.Now().Unix(),
		Local:       localSnap,
		Hubs:        hubSnaps,
	})
}

func (a *App) handleSetHubMetricsToken(w http.ResponseWriter, r *http.Request) {
	var req setHubMetricsTokenReq
	if err := json.NewDecoder(io.LimitReader(r.Body, 16<<10)).Decode(&req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid JSON body"})
		return
	}
	normURL, ok := normalizeHubOriginURL(req.URL)
	if !ok {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "valid http(s) hub origin URL required"})
		return
	}
	if err := a.saveHubMetricsToken(r.Context(), normURL, strings.TrimSpace(req.Token)); err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":              true,
		"url":             normURL,
		"tokenConfigured": strings.TrimSpace(req.Token) != "",
	})
}

func (a *App) currentNetworkName() string {
	if a.mem != nil && a.mem.Chain() != nil && a.mem.Chain().Network() != "" {
		return core.NormalizeNetwork(a.mem.Chain().Network())
	}
	return "testnet"
}

func (a *App) metricsHubTargets() []string {
	var raw []string
	if a.disc != nil {
		raw = append(raw, a.disc.ActiveHosts()...)
	}
	if len(raw) == 0 {
		switch a.currentNetworkName() {
		case "main":
			raw = []string{"https://overlay.nektar.run", "https://overlay2.nektar.run"}
		case "testnet":
			raw = []string{"https://testnet.nektar.run"}
		}
	}
	seen := make(map[string]struct{}, len(raw))
	out := make([]string, 0, len(raw))
	for _, u := range raw {
		norm, ok := normalizeHubOriginURL(u)
		if !ok {
			continue
		}
		if _, dup := seen[norm]; dup {
			continue
		}
		seen[norm] = struct{}{}
		out = append(out, norm)
	}
	return out
}

func normalizeHubOriginURL(raw string) (string, bool) {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil || u.Host == "" || (u.Scheme != "https" && u.Scheme != "http") {
		return "", false
	}
	return strings.ToLower(u.Scheme) + "://" + strings.ToLower(u.Host), true
}

func (a *App) loadHubMetricsTokens(ctx context.Context) map[string]string {
	out := make(map[string]string)
	if tok := strings.TrimSpace(os.Getenv("OVERLAY_METRICS_TOKEN")); tok != "" {
		out["https://overlay.nektar.run"] = tok
		out["*"] = tok
	}
	if tok := strings.TrimSpace(os.Getenv("OVERLAY2_METRICS_TOKEN")); tok != "" {
		out["https://overlay2.nektar.run"] = tok
	}
	if a.mem == nil || a.mem.DB() == nil {
		return out
	}
	stored, ok, err := a.mem.DB().GetKV(hubMetricsTokensKVKey)
	if err != nil || !ok || strings.TrimSpace(stored) == "" {
		return out
	}
	var kvMap map[string]string
	if json.Unmarshal([]byte(stored), &kvMap) != nil {
		return out
	}
	for k, v := range kvMap {
		dec := a.decryptStoredHubToken(ctx, v)
		if dec != "" {
			out[k] = dec
		}
	}
	return out
}

func (a *App) saveHubMetricsToken(ctx context.Context, hubURL, token string) error {
	if a.mem == nil || a.mem.DB() == nil {
		return nil
	}
	kvMap := make(map[string]string)
	if stored, ok, err := a.mem.DB().GetKV(hubMetricsTokensKVKey); err == nil && ok && stored != "" {
		_ = json.Unmarshal([]byte(stored), &kvMap)
	}
	if token == "" {
		delete(kvMap, hubURL)
	} else {
		kvMap[hubURL] = a.encryptStoredHubToken(ctx, token)
	}
	raw, err := json.Marshal(kvMap)
	if err != nil {
		return err
	}
	return a.mem.DB().SetKV(hubMetricsTokensKVKey, string(raw))
}

func (a *App) encryptStoredHubToken(ctx context.Context, plain string) string {
	if a.mem != nil && a.mem.Chain() != nil {
		if enc, err := a.mem.Chain().EncryptAtRest(ctx, "nektar-hub-metrics-token", []byte(plain)); err == nil && len(enc) > 0 {
			return "enc:" + base64.StdEncoding.EncodeToString(enc)
		}
	}
	return "raw:" + base64.StdEncoding.EncodeToString([]byte(plain))
}

func (a *App) decryptStoredHubToken(ctx context.Context, val string) string {
	if b64, ok := strings.CutPrefix(val, "enc:"); ok {
		ct, err := base64.StdEncoding.DecodeString(b64)
		if err == nil && a.mem != nil && a.mem.Chain() != nil {
			if pt, dErr := a.mem.Chain().DecryptAtRest(ctx, "nektar-hub-metrics-token", ct); dErr == nil {
				return strings.TrimSpace(string(pt))
			}
		}
		return ""
	}
	if b64, ok := strings.CutPrefix(val, "raw:"); ok {
		pt, err := base64.StdEncoding.DecodeString(b64)
		if err == nil {
			return strings.TrimSpace(string(pt))
		}
	}
	return ""
}

func (a *App) scrapeHubMetricsConcurrent(ctx context.Context, urls []string, tokens map[string]string) []hubMetricsSnapshot {
	if len(urls) == 0 {
		return nil
	}
	client := core.SafeHTTPClientForNetwork(a.currentNetworkName(), hubMetricsScrapeTimeout)
	var port *chain.Port
	if a.mem != nil {
		port = a.mem.Chain()
	}
	out := make([]hubMetricsSnapshot, len(urls))
	var wg sync.WaitGroup
	for i, u := range urls {
		wg.Add(1)
		go func(idx int, base string) {
			defer wg.Done()
			tok := tokens[base]
			if tok == "" {
				tok = tokens["*"]
			}
			out[idx] = scrapeSingleHub(ctx, port, client, base, tok)
		}(i, u)
	}
	wg.Wait()
	return out
}

func scrapeSingleHub(ctx context.Context, port *chain.Port, client *http.Client, baseURL, token string) hubMetricsSnapshot {
	snap := hubMetricsSnapshot{
		URL:             baseURL,
		Status:          "offline",
		TokenConfigured: token != "",
		MetricsStatus:   "no_token",
	}
	fetchHubReadyz(ctx, client, baseURL, &snap)
	if !snap.Reachable {
		return snap
	}
	if token != "" {
		fetchHubPromMetrics(ctx, client, baseURL, token, &snap)
		return snap
	}
	if port != nil && port.WalletInterface() != nil {
		fetchHubPromMetricsBRC104(ctx, port, client, baseURL, &snap)
	}
	return snap
}

func fetchHubReadyz(ctx context.Context, client *http.Client, baseURL string, snap *hubMetricsSnapshot) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, baseURL+"/readyz", nil)
	if err != nil {
		return
	}
	t0 := time.Now()
	resp, err := client.Do(req)
	if err != nil {
		return
	}
	defer func() { _ = resp.Body.Close() }()
	snap.LatencyMs = max(time.Since(t0).Milliseconds(), 1)
	if resp.StatusCode != http.StatusOK {
		snap.Status = "http_" + strconv.Itoa(resp.StatusCode)
		return
	}
	var rz struct {
		Status         string `json:"status"`
		Version        string `json:"version"`
		Network        string `json:"network"`
		GASPPeers      int    `json:"gaspPeers"`
		GASPLagSeconds int64  `json:"gaspLagSeconds"`
		GASPSyncErrors int64  `json:"gaspSyncErrors"`
		SSESubscribers int    `json:"sseSubscribers"`
		Topics         int    `json:"topics"`
		Lookups        int    `json:"lookups"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 64<<10)).Decode(&rz); err != nil {
		return
	}
	snap.Reachable = true
	snap.Status = rz.Status
	snap.Version = rz.Version
	snap.Network = rz.Network
	snap.GASPPeers = rz.GASPPeers
	snap.GASPLagSeconds = rz.GASPLagSeconds
	snap.GASPSyncErrors = rz.GASPSyncErrors
	snap.SSESubscribers = rz.SSESubscribers
	snap.Topics = rz.Topics
	snap.Lookups = rz.Lookups
}

func fetchHubPromMetrics(ctx context.Context, client *http.Client, baseURL, token string, snap *hubMetricsSnapshot) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, baseURL+"/metrics", nil)
	if err != nil {
		snap.MetricsStatus = "error"
		snap.MetricsError = err.Error()
		return
	}
	req.Header.Set("Authorization", "Bearer "+token)
	resp, err := client.Do(req)
	if err != nil {
		snap.MetricsStatus = "error"
		snap.MetricsError = err.Error()
		return
	}
	defer func() { _ = resp.Body.Close() }()
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, maxHubMetricsBodyBytes))
	if resp.StatusCode == http.StatusForbidden || resp.StatusCode == http.StatusUnauthorized {
		snap.MetricsStatus = "forbidden"
		snap.MetricsError = "Bearer token rejected (HTTP " + strconv.Itoa(resp.StatusCode) + ")"
		return
	}
	if resp.StatusCode != http.StatusOK {
		snap.MetricsStatus = "error"
		snap.MetricsError = "HTTP " + strconv.Itoa(resp.StatusCode)
		return
	}
	applyPromSamplesToSnapshot(string(raw), snap)
}

func fetchHubPromMetricsBRC104(ctx context.Context, port *chain.Port, client *http.Client, baseURL string, snap *hubMetricsSnapshot) {
	resp, _, err := discovery.FetchWithBRC104And105Detailed(
		ctx,
		port,
		client,
		nil,
		nil,
		"hub_metrics",
		http.MethodGet,
		baseURL+"/metrics",
		nil,
		nil,
	)
	if err != nil || resp == nil {
		return
	}
	defer func() { _ = resp.Body.Close() }()
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, maxHubMetricsBodyBytes))
	if resp.StatusCode != http.StatusOK {
		return
	}
	applyPromSamplesToSnapshot(string(raw), snap)
}

func applyPromSamplesToSnapshot(text string, snap *hubMetricsSnapshot) {
	samples := parsePromTextSamples(text)
	snap.MetricsStatus = "live"
	snap.UptimeSeconds = firstPromMetric(samples, "nektar_uptime_seconds")
	snap.Goroutines = firstPromMetric(samples, "go_goroutines")
	snap.HeapAllocBytes = firstPromMetric(samples, "go_memstats_heap_alloc_bytes")
	snap.DiskFreeBytes = firstPromMetric(samples, "nektar_disk_free_bytes")
	snap.DiskFreeRatio = firstPromMetric(samples, "nektar_disk_free_ratio")
	snap.SPVTipHeight = firstPromMetric(samples, "nektar_spv_tip_height")
	snap.SPVTipAgeSeconds = firstPromMetric(samples, "nektar_spv_tip_age_seconds")
	snap.Records = firstPromMetric(samples, "nektar_records")
	snap.JournalLines = firstPromMetric(samples, "nektar_journal_lines")
	snap.RawText = text
}

type promSample struct {
	name   string
	labels string
	value  float64
}

func parsePromTextSamples(text string) []promSample {
	lines := strings.Split(text, "\n")
	out := make([]promSample, 0, len(lines)/3)
	for _, raw := range lines {
		line := strings.TrimSpace(raw)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		name, labels, valStr, ok := splitPromLine(line)
		if !ok {
			continue
		}
		v, err := strconv.ParseFloat(valStr, 64)
		if err != nil {
			continue
		}
		out = append(out, promSample{name: name, labels: labels, value: v})
	}
	return out
}

func splitPromLine(line string) (name, labels, valStr string, ok bool) {
	if idx := strings.IndexByte(line, '{'); idx > 0 {
		end := strings.IndexByte(line[idx:], '}')
		if end <= 0 {
			return "", "", "", false
		}
		name = line[:idx]
		labels = line[idx+1 : idx+end]
		rest := strings.Fields(line[idx+end+1:])
		if len(rest) == 0 {
			return "", "", "", false
		}
		return name, labels, rest[0], true
	}
	parts := strings.Fields(line)
	if len(parts) < 2 {
		return "", "", "", false
	}
	return parts[0], "", parts[1], true
}

func firstPromMetric(samples []promSample, name string) float64 {
	for _, s := range samples {
		if s.name == name {
			return s.value
		}
	}
	return 0
}

func extractPromLabel(labels, key string) string {
	needle := key + `="`
	idx := strings.Index(labels, needle)
	if idx < 0 {
		return ""
	}
	rest := labels[idx+len(needle):]
	end := strings.IndexByte(rest, '"')
	if end < 0 {
		return ""
	}
	return rest[:end]
}

func parseLocalPrometheusSnapshot(text, network string) localMetricsSnapshot {
	samples := parsePromTextSamples(text)
	snap := localMetricsSnapshot{
		Network:             network,
		UptimeSeconds:       firstPromMetric(samples, "nektar_uptime_seconds"),
		Goroutines:          firstPromMetric(samples, "go_goroutines"),
		HeapAllocBytes:      firstPromMetric(samples, "go_memstats_heap_alloc_bytes"),
		WalletConfirmedSats: firstPromMetric(samples, "nektar_wallet_confirmed_sats"),
		WalletPendingSats:   firstPromMetric(samples, "nektar_wallet_pending_sats"),
		WalletUTXOCount:     firstPromMetric(samples, "nektar_wallet_utxo_count"),
		SPVTipHeight:        firstPromMetric(samples, "nektar_spv_tip_height"),
		SPVTipAgeSeconds:    firstPromMetric(samples, "nektar_spv_tip_age_seconds"),
		ActiveSubscriptions: firstPromMetric(samples, "nektar_hub_active_subscriptions"),
		GASPSyncLagSeconds:  firstPromMetric(samples, "nektar_gasp_sync_lag_seconds"),
		SweepErrorsTotal:    firstPromMetric(samples, "nektar_sweep_errors_total"),
		DiskFreeBytes:       firstPromMetric(samples, "nektar_disk_free_bytes"),
		DiskFreeRatio:       firstPromMetric(samples, "nektar_disk_free_ratio"),
		FragmentsTotal:      firstPromMetric(samples, "nektar_fragments_total"),
		ReceiptsTotal:       firstPromMetric(samples, "nektar_receipts_total"),
		DealsTotal:          firstPromMetric(samples, "nektar_deals_total"),
		PostageDepth:        make(map[string]float64),
		RawText:             text,
	}
	for _, s := range samples {
		switch s.name {
		case "nektar_spv_verifications_total":
			res := extractPromLabel(s.labels, "result")
			if res == "valid" {
				snap.SPVValidTotal += s.value
			} else if slices.Contains([]string{"invalid", "timeout"}, res) {
				snap.SPVInvalidTotal += s.value
			}
		case "nektar_postage_tree_depth":
			if tree := extractPromLabel(s.labels, "tree"); tree != "" {
				snap.PostageDepth[tree] = s.value
			}
		}
	}
	return snap
}
