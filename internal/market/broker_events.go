package market

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"math/rand/v2"
	"net/http"
	"strings"
	"time"

	"github.com/kryptokrates/nektar/internal/bstack"
	"github.com/kryptokrates/nektar/internal/store"
)

const maxSeenLookupOutpoints = 65536

func (b *Broker) setPlaneConnected(hubURL string, live bool) {
	b.mu.Lock()
	if b.planeHosts == nil {
		b.planeHosts = make(map[string]bool)
	}
	if live {
		b.planeHosts[hubURL] = true
	} else {
		delete(b.planeHosts, hubURL)
	}
	b.mu.Unlock()
}

// TouchSellActivity records recent seller-side activity (ArmSell, incoming WantAd, or quote)
// so live-network ls_nektar lookup cadence runs at a responsive sub-second burst window before
// decaying smoothly back to idle polling.
func (b *Broker) TouchSellActivity() {
	if b == nil {
		return
	}
	b.lastSellActivityUnix.Store(time.Now().UnixMilli())
}

const (
	activeSellHotWindow   = 10 * time.Second
	activeSellBurstWindow = 60 * time.Second
)

func (b *Broker) sellActivityAge(now time.Time) (time.Duration, bool) {
	if b == nil {
		return 0, false
	}
	tsMs := b.lastSellActivityUnix.Load()
	if tsMs <= 0 {
		return 0, false
	}
	age := now.Sub(time.UnixMilli(tsMs))
	if age < 0 {
		age = 0
	}
	return age, true
}

func (b *Broker) isRecentSellActivity(now time.Time) bool {
	age, ok := b.sellActivityAge(now)
	return ok && age < activeSellBurstWindow
}

// WakeLookup triggers an immediate non-blocking adaptive POST /lookup sweep across active overlay hosts.
func (b *Broker) WakeLookup() {
	if b == nil || b.lookupWakeCh == nil {
		return
	}
	select {
	case b.lookupWakeCh <- struct{}{}:
	default:
	}
}

// LiquidityMetrics reports local deal settlement and overlay wakeup telemetry.
func (b *Broker) LiquidityMetrics() map[string]any {
	if b == nil {
		return map[string]any{}
	}
	var buyerTotal, settled, zeroOffers int
	if b.mem != nil && b.mem.DB() != nil {
		deals, _ := b.mem.DB().ListDeals(200)
		for _, d := range deals {
			if d.Role != "buyer" {
				continue
			}
			buyerTotal++
			if d.Status == "settled" {
				settled++
			} else if len(d.ChosenOfferJSON) == 0 && (d.Status == "failed" || d.Status == "no_offers" || strings.Contains(strings.ToLower(d.Error), "no offer")) {
				zeroOffers++
			}
		}
	}
	var fillRate, zeroRate float64
	if buyerTotal > 0 {
		fillRate = float64(settled) / float64(buyerTotal)
		zeroRate = float64(zeroOffers) / float64(buyerTotal)
	}
	activePeers := 0
	if b.disc != nil {
		activePeers = len(b.disc.Peers())
	}
	return map[string]any{
		"fillRate":       fillRate,
		"zeroRate":       zeroRate,
		"hubSupplyShare": 0.0,
		"activePeers":    activePeers,
		"sseWakes":                  b.sseWakes.Load(),
		"pollWakes":                 b.pollWakes.Load(),
		"bboxWakes":                 b.bboxWakes.Load(),
		"offerVerifyTransportDrops": b.offerVerifyTransportDrops.Load(),
	}
}

// electedPlaneTopics computes the exact topic-selective BRC-223 interest set for this agent
// (RFC-004 §4.3 — ZERO mandatory 16-nibble firehose subscription):
//   - Identity & storage (`tm_finger`, `tm_bstore_<bucket>`)
//   - Native Lightweb bbox settlement (`tm_bbox_<office>`)
//   - Specific semantic `dom_*` / `ont_*` topics (and their owning `a..p` shard lane) ONLY for active listings & wants
func (b *Broker) electedPlaneTopics() []string {
	netName := "testnet"
	if b.mem != nil && b.mem.Chain() != nil && b.mem.Chain().Network() != "" {
		netName = b.mem.Chain().Network()
	}
	seen := make(map[string]bool, 16)
	out := make([]string, 0, 16)
	add := func(t string) {
		if t = strings.TrimSpace(t); t != "" && bstack.CheckBRC87Topic(t) == nil && !seen[t] {
			seen[t] = true
			out = append(out, t)
		}
	}

	nowSec := time.Now().Unix()
	b.mu.RLock()
	office := b.cfg.BboxOffice
	wantDoms := make([]string, 0, len(b.wantDomains)+len(b.wantDomainStickyUntil))
	for d, n := range b.wantDomains {
		if n > 0 {
			wantDoms = append(wantDoms, d)
		}
	}
	for d, exp := range b.wantDomainStickyUntil {
		if exp > nowSec && b.wantDomains[d] <= 0 {
			wantDoms = append(wantDoms, d)
		}
	}
	feedTopics := make([]string, 0, len(b.feedSubs))
	for ft := range b.feedSubs {
		feedTopics = append(feedTopics, ft)
	}
	b.mu.RUnlock()

	for _, ft := range feedTopics {
		add(ft)
	}

	normOffice := bstack.NormalizeBboxOffice(office)
	add("tm_bbox_" + normOffice)
	if b.disc != nil {
		tCtx, cancel := context.WithTimeout(context.Background(), 500*time.Millisecond)
		for _, t := range b.disc.CarriedTopicsWithPrefix(tCtx, nil, "tm_bbox_") {
			add(t)
		}
		for _, t := range b.disc.CarriedTopicsWithPrefix(tCtx, nil, "tm_bstore_") {
			add(t)
		}
		cancel()
	}
	add("tm_finger")

	addDomain := func(d string) {
		d = strings.TrimSpace(d)
		if d == "" || d == "*" {
			return
		}
		if lane := bstack.LaneOf(netName, d); lane != "" {
			add(lane)
		}
	}
	listingDoms := b.activeListingDomains()
	standingDoms := b.activeStandingOrderDomains()
	for _, d := range listingDoms {
		addDomain(d)
	}
	for _, d := range standingDoms {
		addDomain(d)
	}
	for _, d := range wantDoms {
		addDomain(d)
	}
	return out
}

// allWantLanesCoveredLive reports whether at least one live SSE stream (or active BRC-223 fabric
// subscriber) already subscribes to every static shard lane needed for `domains`, avoiding redundant
// `electedPlaneTopics()` SQLite queries and SSE teardown/reconnects on repeat HFT buys.
func (b *Broker) allWantLanesCoveredLive(netName string, domains []string) bool {
	if b == nil || len(domains) == 0 {
		return false
	}
	if netName == "" && b.mem != nil && b.mem.Chain() != nil {
		netName = b.mem.Chain().Network()
	}
	lanes := make([]string, 0, len(domains))
	for _, d := range domains {
		if l := bstack.LaneOf(netName, d); l != "" {
			lanes = append(lanes, l)
		}
	}
	if len(lanes) == 0 {
		return false
	}
	b.mu.RLock()
	defer b.mu.RUnlock()
	if b.fabricSub != nil {
		return false
	}
	for h, live := range b.ssePushLive {
		if !live {
			continue
		}
		csv := "," + b.ssePushTopics[h] + ","
		allHit := true
		for _, l := range lanes {
			if !strings.Contains(csv, ","+l+",") {
				allHit = false
				break
			}
		}
		if allHit {
			return true
		}
	}
	return false
}

func (b *Broker) handlePlaneDelivery(ctx context.Context, hubURL string, seq int64, topic string, rawBEEF []byte) bool {
	if len(rawBEEF) == 0 {
		return false
	}
	if strings.HasPrefix(topic, "tm_bbox_") {
		return b.handleLiveBboxCarrier(ctx, hubURL, topic, rawBEEF)
	}
	if !strings.HasPrefix(topic, "tm_nektar_") {
		return false
	}
	_, tx, pErr := bstack.ParseCarrierBEEF(rawBEEF)
	if pErr != nil || tx == nil {
		return false
	}
	txidStr := tx.TxID().String()
	for vout, out := range tx.Outputs {
		if out == nil || out.LockingScript == nil {
			continue
		}
		p, isNkt, _ := bstack.ExtractNkt1Payload(out.LockingScript)
		if !isNkt {
			continue
		}
		b.markLookupOutpointSeen(hubURL, txidStr, uint32(vout), time.Now().Unix())
		b.sseWakes.Add(1)
		if b.handleMarketEvent(ctx, bstack.MarketEvent{
			Seq:     seq,
			Topic:   topic,
			TxID:    txidStr,
			Vout:    uint32(vout),
			Payload: p,
			BEEF:    rawBEEF,
		}) {
			return true
		}
	}
	return false
}

// ReconnectStreams refreshes active host lookup loops, BRC-223 UDP multicast interest,
// and local loopback engineask.Asker topic leases whenever local SellListings or wants change.
func (b *Broker) ReconnectStreams() {
	if b == nil {
		return
	}
	b.startMu.Lock()
	started := b.started
	runCtx := b.runCtx
	b.startMu.Unlock()

	elected := b.electedPlaneTopics()
	b.mu.Lock()
	fab := b.fabricSub
	b.mu.Unlock()
	if fab != nil {
		fab.SetTopics(elected)
	}
	if started && runCtx != nil && runCtx.Err() == nil {
		b.ensureHostLoops(runCtx)
		b.syncHostSSEPush(runCtx, elected)
		b.syncLocalEngineAskers(runCtx, elected)
		b.WakeLookup()
	}
}

func (b *Broker) ensureHostLoops(ctx context.Context) {
	active := b.disc.ActiveHosts()
	activeSet := make(map[string]bool, len(active))
	for _, h := range active {
		activeSet[h] = true
	}
	b.mu.Lock()
	for h, cancel := range b.activeLoops {
		if !activeSet[h] {
			cancel()
			delete(b.activeLoops, h)
		}
	}
	var toStart []string
	for _, h := range active {
		if _, exists := b.activeLoops[h]; !exists {
			toStart = append(toStart, h)
		}
	}
	b.mu.Unlock()
	for _, h := range toStart {
		b.startHostLoopIfMissing(ctx, h)
	}
}

func (b *Broker) startHostLoopIfMissing(ctx context.Context, h string) {
	b.mu.Lock()
	if _, exists := b.activeLoops[h]; exists {
		b.mu.Unlock()
		return
	}
	hCtx, cancel := context.WithCancel(ctx)
	b.activeLoops[h] = cancel
	b.mu.Unlock()
	b.wg.Go(func() {
		b.lookupHostLoop(hCtx, h)
	})
}

func (b *Broker) flushDirtyCursors() {}

// lookupHostLoop runs LightBSV's stateless wakeup fallback alongside `interest-relay`:
// polite adaptive free `POST /lookup` queries (`ls_nektar` live class + `WakeBbox` when deals are active)
// with zero Hub SSE (`GET /events`) or custom `/sync` endpoints.
func (b *Broker) lookupHostLoop(ctx context.Context, hubURL string) {
	connected := false
	markUp := func(up bool) {
		if up == connected {
			return
		}
		connected = up
		if up {
			b.setPlaneConnected(hubURL, true)
			b.sseConnected.Add(1)
			b.signalSSEConnected()
		} else {
			b.sseConnected.Add(-1)
			b.setPlaneConnected(hubURL, false)
		}
	}
	defer func() {
		markUp(false)
	}()

	for {
		if ctx.Err() != nil {
			return
		}
		queries := b.buildLiveLookupQueries()
		var ok bool
		if len(queries) == 0 {
			if connected {
				ok = true
			} else {
				ok = b.probeHostReady(ctx, hubURL)
			}
		} else {
			ok = b.pollHostQueries(ctx, hubURL, queries)
		}
		markUp(ok)
		hasBbox := b.hasPendingBboxActivity()
		needsBoxFallback := !hasBbox && b.hasPublishedBoxes() && !b.hasActivePushForHost(hubURL)
		if hasBbox || needsBoxFallback {
			b.WakeBbox()
		}

		// DEV-05 (Paper 006 §5, Paper 009 §4.3): "polling becomes silence until there is something to say."
		// When connected AND either BRC-223 UDP fabric (which carries tm_bbox_*) is live, OR WAN SSE topic
		// push is live with no pending NAT bbox work, OR the node has zero active listings/wants/bbox deals,
		// block strictly on explicit wakeups with ZERO periodic POST /lookup timer!
		if ok && (b.hasActiveFabricSub() || (!hasBbox && !needsBoxFallback && (b.hasActivePushForHost(hubURL) || len(queries) == 0))) {
			select {
			case <-ctx.Done():
				return
			case <-b.lookupWakeCh:
			}
			continue
		}

		wait := b.nextLookupInterval(ok)
		timer := time.NewTimer(wait)
		select {
		case <-ctx.Done():
			timer.Stop()
			return
		case <-b.lookupWakeCh:
			timer.Stop()
		case <-timer.C:
		}
	}
}

func (b *Broker) probeHostReady(ctx context.Context, hubURL string) bool {
	pCtx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	for _, path := range []string{"/readyz", "/healthz", "/listTopicManagers"} {
		req, err := http.NewRequestWithContext(pCtx, http.MethodGet, strings.TrimRight(hubURL, "/")+path, nil)
		if err != nil {
			continue
		}
		resp, doErr := b.httpClient.Do(req)
		if doErr != nil {
			continue
		}
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
		_ = resp.Body.Close()
		if resp.StatusCode == http.StatusOK {
			return true
		}
	}
	return false
}

func (b *Broker) hasPublishedBoxes() bool {
	if b == nil || b.mem == nil {
		return false
	}
	skills, err := b.mem.ListPublishedTEESkills()
	return err == nil && len(skills) > 0
}

func (b *Broker) hasPendingBboxActivity() bool {
	b.mu.RLock()
	hasBbox := len(b.bboxReplies) > 0 || len(b.bboxExpected) > 0 || len(b.pendingSales) > 0 || len(b.bboxBoxReplies) > 0
	b.mu.RUnlock()
	return hasBbox
}

func (b *Broker) hasInFlightDealActivity() bool {
	b.mu.RLock()
	active := len(b.offerInbox) > 0 || len(b.bboxReplies) > 0 || len(b.bboxExpected) > 0 || len(b.pendingSales) > 0 || len(b.bboxBoxReplies) > 0
	b.mu.RUnlock()
	if active {
		return true
	}
	netName := ""
	if b.mem != nil && b.mem.Chain() != nil {
		netName = b.mem.Chain().Network()
	}
	if netName == "memory" || netName == "regtest" {
		return len(b.activeListingDomains()) > 0 || b.hasPublishedBoxes()
	}
	return false
}

func (b *Broker) hasActiveFabricSub() bool {
	b.mu.RLock()
	active := b.fabricSub != nil
	b.mu.RUnlock()
	return active
}

func (b *Broker) nextLookupInterval(lastOK bool) time.Duration {
	if !lastOK {
		return time.Duration(float64(500*time.Millisecond) * (0.75 + 0.5*rand.Float64()))
	}
	netName := "testnet"
	if b.mem != nil && b.mem.Chain() != nil && b.mem.Chain().Network() != "" {
		netName = b.mem.Chain().Network()
	}
	// LightBSV Paper 008: when BRC-223 push delivery (fabricSub) is active, POST /lookup is strictly
	// a slow safety-net catch-up rather than an aggressive polling loop.
	if b.hasActiveFabricSub() {
		if netName == "memory" || netName == "regtest" {
			return 2 * time.Second
		}
		return 15 * time.Second
	}
	if b.hasInFlightDealActivity() {
		switch netName {
		case "memory":
			return 60 * time.Millisecond
		case "regtest":
			return 150 * time.Millisecond
		default:
			return 500 * time.Millisecond
		}
	}
	if netName == "memory" || netName == "regtest" {
		return 500 * time.Millisecond
	}
	if len(b.activeListingDomains()) > 0 {
		if age, ok := b.sellActivityAge(time.Now()); ok {
			if age < activeSellHotWindow {
				return 150 * time.Millisecond
			}
			if age < activeSellBurstWindow {
				return 500 * time.Millisecond
			}
		}
		return 4 * time.Second
	}
	return 15 * time.Second
}

func (b *Broker) hasSeenLookupOutpoint(hubURL, txid string, vout uint32) bool {
	if txid == "" {
		return false
	}
	return b.seenLookupOutpoints.Has(fmt.Sprintf("%s|%s.%d", hubURL, txid, vout))
}

func (b *Broker) markLookupOutpointSeen(hubURL, txid string, vout uint32, _ int64) {
	if txid == "" {
		return
	}
	b.seenLookupOutpoints.MarkOnce(fmt.Sprintf("%s|%s.%d", hubURL, txid, vout))
}

func (b *Broker) pollHostQueries(ctx context.Context, hubURL string, queries []bstack.MarketQuery) bool {
	reached := false
	now := time.Now().Unix()
	for _, q := range queries {
		// DEV-11: omit AfterSeq on free live fallback queries (AfterSeq classifies as priced "history");
		// duplicate outpoints are deduplicated client-side via b.seenLookupOutpoints.
		qRaw, err := json.Marshal(map[string]any{
			"service": bstack.LookupService,
			"query":   q,
		})
		if err != nil {
			continue
		}
		pCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
		req, rErr := http.NewRequestWithContext(pCtx, http.MethodPost, strings.TrimRight(hubURL, "/")+"/lookup", bytes.NewReader(qRaw))
		if rErr != nil {
			cancel()
			continue
		}
		req.Header.Set("Content-Type", "application/json")
		resp, doErr := b.httpClient.Do(req)
		if doErr != nil {
			cancel()
			continue
		}
		if resp.StatusCode != http.StatusOK {
			_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
			_ = resp.Body.Close()
			cancel()
			continue
		}
		reached = true
		var ans struct {
			Result []bstack.MarketEvent `json:"result"`
		}
		dErr := json.NewDecoder(io.LimitReader(resp.Body, 8<<20)).Decode(&ans)
		_ = resp.Body.Close()
		cancel()
		if dErr != nil || len(ans.Result) == 0 {
			continue
		}
		for _, ev := range ans.Result {
			if b.hasSeenLookupOutpoint(hubURL, ev.TxID, ev.Vout) {
				continue
			}
			b.pollWakes.Add(1)
			if retryable := b.handleMarketEvent(ctx, ev); !retryable {
				b.markLookupOutpointSeen(hubURL, ev.TxID, ev.Vout, now)
			}
		}
	}
	return reached
}

func (b *Broker) buildLiveLookupQueries() []bstack.MarketQuery {
	var listings []store.SellListing
	if b.mem != nil && b.mem.DB() != nil {
		listings, _ = b.mem.DB().ListSellListings()
	}
	b.mu.RLock()
	hasOpenWants := len(b.offerInbox) > 0
	var wantDoms []string
	for d, n := range b.wantDomains {
		if n > 0 {
			wantDoms = append(wantDoms, d)
		}
	}
	b.mu.RUnlock()
	soDoms := b.activeStandingOrderDomains()

	if len(listings) == 0 && !hasOpenWants && len(wantDoms) == 0 && len(soDoms) == 0 {
		// DEV-05 (Paper 009 §4.3): an idle node with 0 listings, 0 wants, and 0 active standing orders stays completely silent.
		return nil
	}
	domSeen := make(map[string]bool, 8)
	var doms []string
	hasWildcard := false
	addDom := func(d string) {
		dl := strings.ToLower(strings.TrimSpace(d))
		if dl == "*" {
			hasWildcard = true
			return
		}
		if dl != "" && !domSeen[dl] {
			domSeen[dl] = true
			doms = append(doms, dl)
		}
	}
	for i := range listings {
		if listings[i].Active {
			for _, d := range listings[i].Domains {
				addDom(d)
			}
		}
	}
	for _, d := range wantDoms {
		addDom(d)
	}
	for _, d := range soDoms {
		addDom(d)
	}
	if hasWildcard || len(doms) == 0 || len(doms) > 4 {
		return []bstack.MarketQuery{{Limit: 100}}
	}
	out := make([]bstack.MarketQuery, 0, len(doms))
	for _, d := range doms {
		out = append(out, bstack.MarketQuery{Domain: d, Limit: 100})
	}
	return out
}

func (b *Broker) activeStandingOrderDomains() []string {
	if b.mem == nil || b.mem.DB() == nil {
		return nil
	}
	now := time.Now().Unix()
	var out []string
	for _, e := range LoadStandingOrderIndex(b.mem.DB()) {
		if e.Status != "watching" && e.Status != "" {
			continue
		}
		if e.ExpiresAtUnix > 0 && e.ExpiresAtUnix < now {
			continue
		}
		out = append(out, e.Domains...)
	}
	return out
}
