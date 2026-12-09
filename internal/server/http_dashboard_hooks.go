package server

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/kryptokrates/nektar/internal/distill"
	"github.com/kryptokrates/nektar/internal/eventbus"
	"github.com/kryptokrates/nektar/internal/memory"
	"github.com/kryptokrates/nektar/internal/policy"
	"github.com/kryptokrates/nektar/internal/store"
)

type callerLabelKey struct{}

// WithCallerLabel attaches a human-readable AI client label to ctx for X-Ray attribution.
func WithCallerLabel(ctx context.Context, label string) context.Context {
	if strings.TrimSpace(label) == "" {
		return ctx
	}
	return context.WithValue(ctx, callerLabelKey{}, strings.TrimSpace(label))
}

// CallerLabelFromContext returns the inferred AI client label from ctx, defaulting to "MCP Agent".
func CallerLabelFromContext(ctx context.Context) string {
	if ctx != nil {
		if v, ok := ctx.Value(callerLabelKey{}).(string); ok && v != "" {
			return v
		}
	}
	return "MCP Agent"
}

func inferCallerLabel(r *http.Request) string {
	if r == nil {
		return "MCP Agent"
	}
	if ag := strings.TrimSpace(r.Header.Get("X-Nektar-Agent")); ag != "" {
		return ag
	}
	ua := strings.ToLower(r.Header.Get("User-Agent"))
	switch {
	case strings.Contains(ua, "claude"):
		return "Claude Code"
	case strings.Contains(ua, "cursor"):
		return "Cursor"
	case strings.Contains(ua, "codex"):
		return "Codex CLI"
	case strings.Contains(ua, "hermes"):
		return "Hermes"
	case strings.Contains(ua, "openclaw"):
		return "OpenClaw"
	case strings.Contains(ua, "antigravity") || strings.Contains(ua, "gemini"):
		return "Antigravity"
	case strings.Contains(ua, "windsurf"):
		return "Windsurf"
	case strings.Contains(ua, "zed"):
		return "Zed"
	case strings.Contains(ua, "vscode") || strings.Contains(ua, "visual studio code"):
		return "VS Code"
	case strings.Contains(ua, "mozilla") || strings.Contains(ua, "chrome") || strings.Contains(ua, "safari"):
		return "Dashboard"
	default:
		return "MCP Agent"
	}
}

// XRayEvent captures one live cross-agent recall, write, grounding, ingest, or proxy operation.
type XRayEvent struct {
	ID          string `json:"id"`
	At          int64  `json:"at"`
	Agent       string `json:"agent"`
	Action      string `json:"action"` // recall | remember | ground | proxy | ingest | watch
	Shard       string `json:"shard"`
	Count       int    `json:"count"`
	TokensSaved int64  `json:"tokensSaved"`
	LatencyMs   int64  `json:"latencyMs"`
	Summary     string `json:"summary,omitempty"`
}

// ShardHandoff summarizes cross-agent collaboration on a single memory shard.
type ShardHandoff struct {
	Shard       string   `json:"shard"`
	WrittenBy   string   `json:"writtenBy,omitempty"`
	RecalledBy  []string `json:"recalledBy,omitempty"`
	RecallCount int      `json:"recallCount"`
	TokensSaved int64    `json:"tokensSaved"`
}

// XRayTracker maintains a bounded in-memory flight recorder of cross-agent memory activity.
type XRayTracker struct {
	mu       sync.RWMutex
	seq      atomic.Int64
	events   []XRayEvent
	handoffs map[string]*ShardHandoff
}

func newXRayTracker() *XRayTracker {
	return &XRayTracker{
		events:   make([]XRayEvent, 0, 48),
		handoffs: make(map[string]*ShardHandoff),
	}
}

// Record appends an X-Ray event, updates per-shard cross-agent handoff stats, and publishes onto bus.
func (x *XRayTracker) Record(bus *eventbus.Bus, ev XRayEvent) {
	if x == nil {
		return
	}
	idNum := x.seq.Add(1)
	if ev.ID == "" {
		ev.ID = fmt.Sprintf("xr-%d", idNum)
	}
	if ev.At == 0 {
		ev.At = time.Now().UnixMilli()
	}
	if ev.Agent == "" {
		ev.Agent = "MCP Agent"
	}
	x.mu.Lock()
	x.events = append([]XRayEvent{ev}, x.events...)
	if len(x.events) > 40 {
		x.events = x.events[:40]
	}
	x.recordShardHandoff(ev)
	x.mu.Unlock()
	if bus != nil {
		bus.Publish("system:xray", "xray", ev)
	}
}

func (x *XRayTracker) recordShardHandoff(ev XRayEvent) {
	sh := strings.TrimSpace(ev.Shard)
	if sh == "" {
		return
	}
	h := x.handoffs[sh]
	if h == nil {
		h = &ShardHandoff{Shard: sh}
		x.handoffs[sh] = h
	}
	switch ev.Action {
	case "remember", "ingest", "watch":
		h.WrittenBy = ev.Agent
	case "recall", "proxy", "ground":
		h.RecallCount++
		h.TokensSaved += ev.TokensSaved
		if ev.Agent != "Dashboard" && !containsString(h.RecalledBy, ev.Agent) {
			h.RecalledBy = append(h.RecalledBy, ev.Agent)
		}
	}
}

func containsString(list []string, target string) bool {
	for _, s := range list {
		if strings.EqualFold(s, target) {
			return true
		}
	}
	return false
}

// Snapshot returns recent X-Ray events and per-shard cross-agent handoffs for /state.
func (x *XRayTracker) Snapshot() ([]XRayEvent, map[string]ShardHandoff) {
	if x == nil {
		return []XRayEvent{}, map[string]ShardHandoff{}
	}
	x.mu.RLock()
	defer x.mu.RUnlock()
	evs := make([]XRayEvent, len(x.events))
	copy(evs, x.events)
	ho := make(map[string]ShardHandoff, len(x.handoffs))
	for k, v := range x.handoffs {
		cp := *v
		if len(v.RecalledBy) > 0 {
			cp.RecalledBy = append([]string(nil), v.RecalledBy...)
		}
		ho[k] = cp
	}
	return evs, ho
}

// ClaimableMatch represents a live Hub bounty or buyer want that overlaps with existing local memories.
type ClaimableMatch struct {
	ID              string `json:"id"`
	Kind            string `json:"kind"` // bounty | want
	BountyID        string `json:"bountyId,omitempty"`
	Domain          string `json:"domain"`
	Question        string `json:"question"`
	RewardSats      uint64 `json:"rewardSats"`
	MatchShard      string `json:"matchShard"`
	MatchSeq        int64  `json:"matchSeq"`
	RawPreview      string `json:"rawPreview"`
	ScrubbedPreview string `json:"scrubbedPreview"`
	Redactions      int    `json:"redactions"`
	Verdict         string `json:"verdict"` // clean | redacted
}

type scrubPreviewResult struct {
	Verdict       string `json:"verdict"` // clean | redacted | blocked
	SanitizedText string `json:"sanitizedText"`
	Redactions    int    `json:"redactions"`
	BlockedRule   string `json:"blockedRule,omitempty"`
}

func previewScrubText(txt string) scrubPreviewResult {
	sr := distill.Scrub(txt)
	if sr.Verdict == distill.ScrubBlocked {
		rule := "secret-detected"
		if len(sr.BlockedRules) > 0 {
			rule = sr.BlockedRules[0]
		}
		return scrubPreviewResult{Verdict: "blocked", BlockedRule: rule}
	}
	psr := policy.Scrub(sr.SanitizedText)
	if psr.Verdict == policy.ScrubBlocked {
		rule := "secret-detected"
		if len(psr.BlockedRules) > 0 {
			rule = psr.BlockedRules[0]
		}
		return scrubPreviewResult{Verdict: "blocked", BlockedRule: rule}
	}
	clean := psr.SanitizedText
	if clean == "" {
		clean = sr.SanitizedText
	}
	reds := len(sr.Redactions) + len(psr.Redactions)
	verdict := "clean"
	if reds > 0 {
		verdict = "redacted"
	}
	return scrubPreviewResult{
		Verdict:       verdict,
		SanitizedText: clean,
		Redactions:    reds,
	}
}

func (a *App) handleClaimPreview(w http.ResponseWriter, r *http.Request) {
	var in struct {
		Text string `json:"text"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 1<<20)).Decode(&in); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, previewScrubText(strings.TrimSpace(in.Text)))
}

func (a *App) attachRetentionHooks(
	ctx context.Context,
	out map[string]any,
	wants []store.UnmatchedWantRecord,
	listings []store.SellListing,
) {
	var xrayEvs []XRayEvent
	var handoffs map[string]ShardHandoff
	if a.toolbox != nil && a.toolbox.xray != nil {
		xrayEvs, handoffs = a.toolbox.xray.Snapshot()
	} else {
		xrayEvs = []XRayEvent{}
		handoffs = map[string]ShardHandoff{}
	}
	watched, _ := a.mem.ListWatchedRepos() //nolint:contextcheck // memory.Service.ListWatchedRepos has no context parameter
	if watched == nil {
		watched = []store.WatchedRepo{}
	}
	out["xray"] = xrayEvs
	out["handoffs"] = handoffs
	out["claimable"] = a.buildDashboardClaimable(ctx, wants, listings)
	out["watchedRepos"] = watched
}

type demandProbe struct {
	id       string
	kind     string
	bountyID string
	domain   string
	query    string
	sats     uint64
}

const (
	claimableCacheTTL    = 60 * time.Second
	claimableProbeBudget = 2500 * time.Millisecond
)

func buildClaimableCacheKey(busSeq int64, wants []store.UnmatchedWantRecord, listings []store.SellListing) string {
	var b strings.Builder
	fmt.Fprintf(&b, "seq=%d|", busSeq)
	for i, uw := range wants {
		if i >= 5 {
			break
		}
		fmt.Fprintf(&b, "%s:%d:%s|", uw.WantID, uw.MaxSats, strings.TrimSpace(uw.Query))
	}
	for _, l := range listings {
		if l.Active {
			b.WriteString(strings.ToLower(l.Shard))
			b.WriteByte(',')
		}
	}
	return b.String()
}

func (a *App) buildDashboardClaimable(
	ctx context.Context,
	wants []store.UnmatchedWantRecord,
	listings []store.SellListing,
) []ClaimableMatch {
	if a.mem == nil || len(wants) == 0 {
		return []ClaimableMatch{}
	}
	var busSeq int64
	if a.mem.EventBus() != nil {
		busSeq = a.mem.EventBus().Seq()
	}
	cacheKey := buildClaimableCacheKey(busSeq, wants, listings)
	if a.claimableCache != nil {
		if cached, ok := a.claimableCache.Get(cacheKey); ok {
			return cached
		}
	}
	listed := make(map[string]bool, len(listings))
	for _, l := range listings {
		if l.Active {
			listed[strings.ToLower(l.Shard)] = true
		}
	}
	probeCtx, cancel := context.WithTimeout(ctx, claimableProbeBudget)
	defer cancel()
	out := make([]ClaimableMatch, 0, 6)
	seen := make(map[string]bool)
	for i, uw := range wants {
		if i >= 5 || len(out) >= 6 || probeCtx.Err() != nil {
			break
		}
		q := strings.TrimSpace(uw.Query)
		if q == "" {
			q = uw.Domain
		}
		probe := demandProbe{id: "want:" + uw.WantID, kind: "want", domain: uw.Domain, query: q, sats: uw.MaxSats}
		if m, ok := a.matchLocalMemoryForDemand(probeCtx, probe, listed, seen); ok {
			out = append(out, m)
		}
	}
	sort.SliceStable(out, func(i, j int) bool { return out[i].RewardSats > out[j].RewardSats })
	if a.claimableCache != nil {
		a.claimableCache.Set(cacheKey, out, claimableCacheTTL)
	}
	return out
}

func (a *App) matchLocalMemoryForDemand(
	ctx context.Context,
	p demandProbe,
	listed, seen map[string]bool,
) (ClaimableMatch, bool) {
	if seen[p.id] || strings.TrimSpace(p.query) == "" {
		return ClaimableMatch{}, false
	}
	_, items, err := a.mem.RecallAllShards(ctx, memory.RecallInput{
		Query:        p.query,
		Limit:        3,
		Principal:    policy.Principal{Type: "Agent", ID: "owner", Level: 100},
		DisallowBorg: true,
	})
	if err != nil {
		return ClaimableMatch{}, false
	}
	for _, it := range items {
		shLower := strings.ToLower(it.Shard)
		if shLower == "welcome" || strings.HasPrefix(shLower, "__") || strings.HasPrefix(shLower, "market-") || strings.HasPrefix(shLower, "repo-") || listed[shLower] {
			continue
		}
		txt := strings.TrimSpace(it.Text)
		if len(txt) < 16 {
			continue
		}
		sp := previewScrubText(txt)
		if sp.Verdict == "blocked" || strings.TrimSpace(sp.SanitizedText) == "" {
			continue
		}
		seen[p.id] = true
		return ClaimableMatch{
			ID:              p.id,
			Kind:            p.kind,
			BountyID:        p.bountyID,
			Domain:          strings.TrimPrefix(strings.TrimSpace(p.domain), "#"),
			Question:        shortStr(p.query, 180),
			RewardSats:      p.sats,
			MatchShard:      it.Shard,
			MatchSeq:        it.Seq,
			RawPreview:      shortStr(txt, 360),
			ScrubbedPreview: shortStr(sp.SanitizedText, 360),
			Redactions:      sp.Redactions,
			Verdict:         sp.Verdict,
		}, true
	}
	return ClaimableMatch{}, false
}
