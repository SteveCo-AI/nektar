package market

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"math/rand/v2"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/kryptokrates/nektar/internal/bstack"
	"github.com/kryptokrates/nektar/internal/discovery"
	"github.com/kryptokrates/nektar/internal/hub"
	"github.com/kryptokrates/nektar/internal/store"
)

func (b *Broker) isPlaneConnected(hubURL string) bool {
	b.mu.RLock()
	defer b.mu.RUnlock()
	return b.planeHosts[hubURL]
}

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

// electedPlaneTopics computes the exact BRC-149 / BRC-223 topic interest set for this agent:
//   - All 16 market nibble lanes (`tm_nektar_<net>_0..f`) + listed semantic `dom_*` topics
//   - Deterministic NAT settlement topics (`tm_bbox_<office>` + `tm_nektar_bbox_<office>`)
//   - LightBSV identity & capsule storage topics (`tm_finger`, `tm_bstore_<bucket>`)
func (b *Broker) electedPlaneTopics() []string {
	netName := "testnet"
	if b.mem != nil && b.mem.Chain() != nil && b.mem.Chain().Network() != "" {
		netName = b.mem.Chain().Network()
	}
	seen := make(map[string]bool, 24)
	out := make([]string, 0, 24)
	add := func(t string) {
		if t = strings.TrimSpace(t); t != "" && !seen[t] {
			seen[t] = true
			out = append(out, t)
		}
	}
	for _, t := range bstack.MarketTopics(netName) {
		add(t)
	}
	b.mu.RLock()
	office := b.cfg.BboxOffice
	b.mu.RUnlock()
	normOffice := bstack.NormalizeBboxOffice(office)
	add("tm_bbox_" + normOffice)
	add(hub.BboxPlaneTopic(normOffice))
	defaultOffice := bstack.NormalizeBboxOffice("nektar")
	if defaultOffice != normOffice {
		add("tm_bbox_" + defaultOffice)
		add(hub.BboxPlaneTopic(defaultOffice))
	}
	add("tm_finger")
	add("tm_bstore_" + bstack.NormalizeBstoreBucket("nektar"))

	for _, d := range b.activeListingDomains() {
		if dt := bstack.DomainTopic(netName, d); dt != "" {
			add(dt)
		}
	}
	return out
}

func (b *Broker) handlePlaneDelivery(ctx context.Context, hubURL string, seq int64, topic string, rawBEEF []byte) bool {
	if len(rawBEEF) == 0 {
		return false
	}
	if strings.HasPrefix(topic, "tm_nektar_bbox_") {
		var msg hub.BboxMessage
		if json.Unmarshal(rawBEEF, &msg) == nil && strings.EqualFold(msg.RecipientPub, b.PubHex()) {
			b.bboxWakes.Add(1)
			_ = b.enqueueBboxWork(ctx, hubURL, msg, false)
		}
		return false
	}
	if strings.HasPrefix(topic, "tm_bbox_") {
		b.WakeBbox()
		return false
	}
	if !strings.HasPrefix(topic, "tm_nektar_") {
		return false
	}
	myNet := b.mem.Chain().Network()
	isLive := myNet == "main" || myNet == "testnet"
	offchainAds := os.Getenv("NEKTAR_OFFCHAIN_ADS") == "1"
	_, tx, pErr := bstack.ParseCarrierBEEF(rawBEEF, !isLive || offchainAds)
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

type hubEgressGetReq struct {
	client   *http.Client
	urlStr   string
	authKind string
	hubURL   string
	cursor   int64
	extra    string
	setPub   bool
}

func (b *Broker) doHubEgressGet(ctx context.Context, r hubEgressGetReq) (*http.Response, int, error) {
	for attempt := 0; attempt < 2; attempt++ {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, r.urlStr, nil)
		if err != nil {
			return nil, 0, err
		}
		if r.setPub {
			if pub := b.PubHex(); pub != "" {
				req.Header.Set("X-Nektar-Pub", pub)
			}
		}
		b.attachHubEgressAuth(req, r.authKind, r.hubURL, r.cursor, r.extra)
		resp, err := r.client.Do(req)
		if err != nil {
			return nil, 0, err
		}
		if resp.StatusCode == http.StatusPaymentRequired && attempt == 0 {
			minTopup, _ := strconv.ParseUint(strings.TrimSpace(resp.Header.Get("X-BSV-Payment-Satoshis-Required")), 10, 64)
			resp.Body.Close()
			if _, tErr := b.disc.TopUpHubEgressCredits(ctx, r.hubURL, minTopup, b.PubHex()); tErr == nil {
				continue
			}
			return nil, http.StatusPaymentRequired, fmt.Errorf("%s 402 at %s", r.authKind, r.hubURL)
		}
		if resp.StatusCode != http.StatusOK {
			code := resp.StatusCode
			resp.Body.Close()
			return nil, code, fmt.Errorf("%s HTTP %d at %s", r.authKind, code, r.hubURL)
		}
		return resp, http.StatusOK, nil
	}
	return nil, 0, fmt.Errorf("%s empty response at %s", r.authKind, r.hubURL)
}

func (b *Broker) repairHubPlaneGap(ctx context.Context, hubURL string, fromSeq, toSeq uint64, topicsCSV string, topicByID map[[32]byte]string) error {
	base := strings.TrimRight(hubURL, "/")
	for chunkFrom := fromSeq; chunkFrom <= toSeq; {
		chunkTo := min(toSeq, chunkFrom+499)
		u := fmt.Sprintf("%s/plane/nack?from=%d&to=%d", base, chunkFrom, chunkTo)
		if topicsCSV != "" {
			u += "&topics=" + url.QueryEscape(topicsCSV)
		}
		if err := b.fetchAndConsumePlaneNackChunk(ctx, hubEgressGetReq{
			client: b.httpClient, urlStr: u, authKind: "hub_plane_nack", hubURL: hubURL, cursor: int64(chunkFrom), extra: topicsCSV,
		}, topicByID); err != nil {
			return err
		}
		chunkFrom = chunkTo + 1
	}
	return nil
}

func (b *Broker) fetchAndConsumePlaneNackChunk(ctx context.Context, req hubEgressGetReq, topicByID map[[32]byte]string) error {
	resp, _, err := b.doHubEgressGet(ctx, req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	for {
		frame, dErr := hub.DecodePlaneFrame(resp.Body, hub.MaxPlaneObjectLen)
		if dErr != nil {
			if errors.Is(dErr, io.EOF) {
				return nil
			}
			return dErr
		}
		if topic, ok := topicByID[frame.TopicID]; ok {
			if b.handlePlaneDelivery(ctx, req.hubURL, int64(frame.FlowSeq), topic, frame.BEEF) {
				return errors.New("transient tracker outage during plane nack")
			}
		}
	}
}

// ReconnectStreams cancels and restarts active Hub /plane/stream (or /events fallback) loops
// and refreshes BRC-223 UDP multicast interest whenever local SellListings change at runtime.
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
	for h, cancel := range b.activeLoops {
		cancel()
		delete(b.activeLoops, h)
	}
	b.mu.Unlock()
	if fab != nil {
		fab.SetTopics(elected)
	}
	if started && runCtx != nil && runCtx.Err() == nil {
		b.ensureHostLoops(runCtx)
	}
}

func (b *Broker) ensureHostLoops(ctx context.Context) {
	active := b.disc.ActiveHosts() //nolint:contextcheck // external non-ctx dependency
	activeSet := make(map[string]bool, len(active))
	for _, h := range active {
		activeSet[h] = true
	}
	b.mu.Lock()
	// Cancel SSE loops for hosts that were removed or blocked!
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
	b.wg.Add(1)
	go func() {
		defer b.wg.Done()
		b.sseHostLoop(hCtx, h)
	}()
}

func (b *Broker) loadCursor(hubURL string) int64 {
	b.cursorMu.Lock()
	defer b.cursorMu.Unlock()
	if b.hubCursors == nil {
		b.hubCursors = make(map[string]int64)
	}
	if v, ok := b.hubCursors[hubURL]; ok {
		return v
	}
	var v int64
	if b.mem != nil && b.mem.DB() != nil {
		ok, _ := b.mem.DB().GetJSON("hub_cursor:"+hubURL, &v)
		if !ok {
			v = 0
		}
	}
	b.hubCursors[hubURL] = v
	return v
}

func (b *Broker) saveCursor(hubURL string, seq int64) {
	if seq <= 0 {
		return
	}
	var flushBatch map[string]int64
	b.cursorMu.Lock()
	if b.hubCursors == nil {
		b.hubCursors = make(map[string]int64)
	}
	if b.dirtyCursors == nil {
		b.dirtyCursors = make(map[string]int64)
	}
	cur, loaded := b.hubCursors[hubURL]
	if !loaded && b.mem != nil && b.mem.DB() != nil {
		_, _ = b.mem.DB().GetJSON("hub_cursor:"+hubURL, &cur)
		b.hubCursors[hubURL] = cur
	}
	if seq > cur {
		b.hubCursors[hubURL] = seq
		b.dirtyCursors[hubURL] = seq
		b.cursorDirtyN++
		if b.cursorDirtyN >= 250 {
			flushBatch = make(map[string]int64, len(b.dirtyCursors))
			for k, v := range b.dirtyCursors {
				flushBatch[k] = v
			}
			clear(b.dirtyCursors)
			b.cursorDirtyN = 0
		}
	}
	b.cursorMu.Unlock()
	if len(flushBatch) > 0 && b.mem != nil && b.mem.DB() != nil {
		for k, v := range flushBatch {
			if err := b.mem.DB().SetJSON("hub_cursor:"+k, v); err != nil {
				log.Printf("market: save hub_cursor %s=%d: %v", k, v, err)
			}
		}
	}
}

func (b *Broker) flushDirtyCursors() {
	if b == nil || b.mem == nil || b.mem.DB() == nil {
		return
	}
	b.cursorMu.Lock()
	if len(b.dirtyCursors) == 0 {
		b.cursorMu.Unlock()
		return
	}
	batch := make(map[string]int64, len(b.dirtyCursors))
	for k, v := range b.dirtyCursors {
		batch[k] = v
	}
	clear(b.dirtyCursors)
	b.cursorDirtyN = 0
	b.cursorMu.Unlock()
	for k, v := range batch {
		if err := b.mem.DB().SetJSON("hub_cursor:"+k, v); err != nil {
			log.Printf("market: flush hub_cursor %s=%d: %v", k, v, err)
		}
	}
}

func (b *Broker) resetCursor(hubURL string) {
	b.cursorMu.Lock()
	if b.hubCursors == nil {
		b.hubCursors = make(map[string]int64)
	}
	b.hubCursors[hubURL] = 0
	if b.dirtyCursors != nil {
		delete(b.dirtyCursors, hubURL)
	}
	b.cursorMu.Unlock()
	if b.mem != nil && b.mem.DB() != nil {
		if err := b.mem.DB().SetJSON("hub_cursor:"+hubURL, int64(0)); err != nil {
			log.Printf("market: reset hub_cursor %s=0: %v", hubURL, err)
		}
	}
}

func (b *Broker) attachHubEgressAuth(req *http.Request, action, hubURL string, cursor int64, domainsCSV string) {
	if b == nil || b.engine == nil || b.engine.signer == nil {
		return
	}
	if pub, ts, nonce, sig, err := discovery.SignEgressAuthHeaders(b.engine.signer, action, hubURL, cursor, domainsCSV); err == nil {
		req.Header.Set("X-Nektar-Pub", pub)
		req.Header.Set("X-Nektar-Ts", ts)
		req.Header.Set("X-Nektar-Nonce", nonce)
		req.Header.Set("X-Nektar-Sig", sig)
	}
}

func (b *Broker) sseHostLoop(ctx context.Context, hubURL string) {
	backoff := 250 * time.Millisecond
	// Fast-journal mode uses targeted O(1) pubkey/domain-filtered slim SSE (?format=slim) with 8-worker
	// parallel dispatch (avoiding 12x full-BEEF broadcast amplification across all nibble lanes);
	// standard mode uses numbered binary BRC-149 /plane/stream with /plane/nack gap repair.
	useSSEFallback := b.engine.FastJournal() != nil
	for {
		if ctx.Err() != nil {
			return
		}
		if !useSSEFallback {
			status, ok := b.consumeHubPlaneOnce(ctx, hubURL)
			if ctx.Err() != nil {
				return
			}
			if status == http.StatusNotFound {
				useSSEFallback = true
				continue
			}
			backoff = b.sleepReconnectBackoff(ctx, backoff, ok)
			continue
		}
		ok, retryQuick, fatal := b.consumeSSEHostOnce(ctx, hubURL)
		if fatal || ctx.Err() != nil {
			return
		}
		if retryQuick {
			backoff = 100 * time.Millisecond
			continue
		}
		backoff = b.sleepReconnectBackoff(ctx, backoff, ok)
	}
}

func (b *Broker) sleepReconnectBackoff(ctx context.Context, backoff time.Duration, reset bool) time.Duration {
	if reset {
		backoff = 250 * time.Millisecond
	}
	jitter := time.Duration(float64(backoff) * (0.5 + rand.Float64()))
	select {
	case <-ctx.Done():
	case <-time.After(jitter):
	}
	if backoff < 2*time.Second {
		backoff *= 2
	}
	return backoff
}

func (b *Broker) buildSSEEventsURL(hubURL string, cursor int64) (string, string) {
	urlStr := fmt.Sprintf("%s/events?cursor=%d&format=slim", strings.TrimRight(hubURL, "/"), cursor)
	fj := b.engine.FastJournal()
	if fj == nil {
		return urlStr, ""
	}
	listings, lErr := fj.CachedListings(b.mem.DB())
	if lErr != nil {
		return urlStr, ""
	}
	if len(listings) == 0 {
		return urlStr + "&kinds=offer", ""
	}
	domainsCSV, hasWild := activeListedDomainsCSV(listings)
	if !hasWild && domainsCSV != "" {
		return urlStr + "&domains=" + domainsCSV, domainsCSV
	}
	return urlStr, ""
}

func activeListedDomainsCSV(listings []store.SellListing) (string, bool) {
	domSeen := make(map[string]bool, 8)
	var listedDoms []string
	for i := range listings {
		if !listings[i].Active {
			continue
		}
		for _, d := range listings[i].Domains {
			dl := strings.ToLower(strings.TrimSpace(d))
			if dl == "*" {
				return "", true
			}
			if dl != "" && !domSeen[dl] {
				domSeen[dl] = true
				listedDoms = append(listedDoms, dl)
			}
		}
	}
	return strings.Join(listedDoms, ","), false
}

func (b *Broker) consumeSSEHostOnce(ctx context.Context, hubURL string) (connected, retryQuick, fatal bool) {
	cursor := b.loadCursor(hubURL) //nolint:contextcheck // external non-ctx dependency
	urlStr, domainsCSV := b.buildSSEEventsURL(hubURL, cursor) //nolint:contextcheck // external non-ctx dependency
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, urlStr, nil)
	if err != nil {
		return false, false, true
	}
	if cursor > 0 {
		req.Header.Set("Last-Event-ID", strconv.FormatInt(cursor, 10))
	}
	if pub := b.PubHex(); pub != "" {
		req.Header.Set("X-Nektar-Pub", pub)
	}
	b.attachHubEgressAuth(req, "hub_events", hubURL, cursor, domainsCSV)
	resp, err := b.sseClient.Do(req)
	if err == nil && resp.StatusCode == http.StatusPaymentRequired {
		minTopup, _ := strconv.ParseUint(strings.TrimSpace(resp.Header.Get("X-BSV-Payment-Satoshis-Required")), 10, 64)
		resp.Body.Close()
		if _, tErr := b.disc.TopUpHubEgressCredits(ctx, hubURL, minTopup, b.PubHex()); tErr == nil {
			return false, true, false
		}
		select {
		case <-ctx.Done():
		case <-time.After(3 * time.Second):
		}
		return false, false, false
	}
	if err != nil || resp.StatusCode != http.StatusOK {
		if resp != nil {
			resp.Body.Close()
		}
		return false, false, false
	}
	defer resp.Body.Close()
	if lsStr := strings.TrimSpace(resp.Header.Get("X-Nektar-Latest-Seq")); lsStr != "" {
		if latest, pErr := strconv.ParseInt(lsStr, 10, 64); pErr == nil && latest < cursor {
			b.resetCursor(hubURL) //nolint:contextcheck // external non-ctx dependency
		}
	}
	b.sseConnected.Add(1)
	b.signalSSEConnected()
	defer b.sseConnected.Add(-1)

	b.scanSSEEventStream(ctx, hubURL, resp.Body)
	return true, false, false
}

func (b *Broker) scanSSEEventStream(ctx context.Context, hubURL string, body io.Reader) {
	sc := bufio.NewScanner(body)
	sc.Buffer(make([]byte, 0, 64*1024), 4*1024*1024)
	dispatchCh, stopWorkers := b.startFastSSEWorkers(ctx, hubURL)
	defer stopWorkers()

	var pendingEvent string
	for sc.Scan() {
		line := sc.Text()
		if strings.HasPrefix(line, "event: ") {
			pendingEvent = strings.TrimSpace(strings.TrimPrefix(line, "event: "))
			continue
		}
		if !strings.HasPrefix(line, "data: ") {
			continue
		}
		evType := pendingEvent
		pendingEvent = ""
		if b.dispatchSSEDataLine(ctx, hubURL, evType, strings.TrimPrefix(line, "data: "), dispatchCh) {
			return
		}
	}
}

func (b *Broker) startFastSSEWorkers(ctx context.Context, hubURL string) (chan bstack.MarketEvent, func()) {
	if b.engine.FastJournal() == nil {
		return nil, func() {}
	}
	dispatchCh := make(chan bstack.MarketEvent, 512)
	var dispatchWG sync.WaitGroup
	for i := 0; i < 8; i++ {
		dispatchWG.Add(1)
		go func() {
			defer dispatchWG.Done()
			for ev := range dispatchCh {
				if !b.handleMarketEvent(ctx, ev) {
					b.saveCursor(hubURL, ev.Seq) //nolint:contextcheck // external non-ctx dependency
				}
			}
		}()
	}
	return dispatchCh, func() {
		close(dispatchCh)
		dispatchWG.Wait()
	}
}

func (b *Broker) dispatchSSEDataLine(ctx context.Context, hubURL, evType, raw string, dispatchCh chan bstack.MarketEvent) bool {
	if b.handleSSEControlEvent(ctx, hubURL, evType, raw) {
		return true
	}
	if evType == "cursor_reset" || evType == "bbox_wake" {
		return false
	}
	var ev bstack.MarketEvent
	if json.Unmarshal([]byte(raw), &ev) != nil {
		return false
	}
	b.sseWakes.Add(1)
	if dispatchCh != nil {
		select {
		case dispatchCh <- ev:
		case <-ctx.Done():
		}
		return false
	}
	if prev := b.loadCursor(hubURL); prev > 0 && ev.Seq > prev+1 { //nolint:contextcheck // external non-ctx dependency
		b.pollHostOnce(ctx, hubURL)
	}
	if !b.handleMarketEvent(ctx, ev) {
		b.saveCursor(hubURL, ev.Seq) //nolint:contextcheck // external non-ctx dependency
	}
	return false
}

func (b *Broker) handleSSEControlEvent(ctx context.Context, hubURL, evType, raw string) (shouldBreak bool) {
	switch evType {
	case "cursor_reset":
		b.resetCursor(hubURL) //nolint:contextcheck // external non-ctx dependency
		return false
	case "gap":
		return true
	case "bbox_wake":
		var bw struct {
			Pub string `json:"pub"`
		}
		if json.Unmarshal([]byte(raw), &bw) == nil && (bw.Pub == "" || strings.EqualFold(bw.Pub, b.PubHex())) {
			b.WakeBbox()
		}
		return false
	case "payment_required":
		var pr struct {
			MinTopupSats uint64 `json:"minTopupSats"`
		}
		_ = json.Unmarshal([]byte(raw), &pr)
		if _, err := b.disc.TopUpHubEgressCredits(ctx, hubURL, pr.MinTopupSats, b.PubHex()); err != nil {
			log.Printf("market: top up hub egress credits %s: %v", hubURL, err)
		}
		return true
	default:
		return false
	}
}

func (b *Broker) consumeHubPlaneOnce(ctx context.Context, hubURL string) (int, bool) {
	elected := b.electedPlaneTopics() //nolint:contextcheck // external non-ctx dependency
	topicByID := make(map[[32]byte]string, len(elected))
	for _, t := range elected {
		topicByID[hub.TopicIDOf(t)] = t
	}
	topicsCSV := strings.Join(elected, ",")
	cursor := max(b.loadCursor(hubURL), 0) //nolint:contextcheck // external non-ctx dependency
	u := fmt.Sprintf("%s/plane/stream?from=%d", strings.TrimRight(hubURL, "/"), cursor)
	if topicsCSV != "" {
		u += "&topics=" + url.QueryEscape(topicsCSV)
	}
	resp, status, err := b.doHubEgressGet(ctx, hubEgressGetReq{
		client: b.sseClient, urlStr: u, authKind: "hub_plane", hubURL: hubURL, cursor: cursor, extra: topicsCSV, setPub: true,
	})
	if err != nil {
		if status == http.StatusPaymentRequired {
			select {
			case <-ctx.Done():
			case <-time.After(3 * time.Second):
			}
		}
		return status, false
	}
	defer resp.Body.Close()
	if lsStr := strings.TrimSpace(resp.Header.Get("X-Nektar-Latest-Seq")); lsStr != "" {
		if latest, pErr := strconv.ParseInt(lsStr, 10, 64); pErr == nil && latest < cursor {
			b.resetCursor(hubURL) //nolint:contextcheck // external non-ctx dependency
			cursor = 0
		}
	}
	b.setPlaneConnected(hubURL, true)
	b.sseConnected.Add(1)
	b.signalSSEConnected()
	defer func() {
		b.sseConnected.Add(-1)
		b.setPlaneConnected(hubURL, false)
	}()

	b.streamPlaneFrames(ctx, hubURL, resp.Body, uint64(cursor), topicsCSV, topicByID)
	return http.StatusOK, true
}

func (b *Broker) streamPlaneFrames(ctx context.Context, hubURL string, body io.Reader, lastSeq uint64, topicsCSV string, topicByID map[[32]byte]string) {
	type planeJob struct {
		seq   int64
		topic string
		beef  []byte
	}
	jobCh := make(chan planeJob, 512)
	var workerWG sync.WaitGroup
	for i := 0; i < 8; i++ {
		workerWG.Add(1)
		go func() {
			defer workerWG.Done()
			for j := range jobCh {
				if !b.handlePlaneDelivery(ctx, hubURL, j.seq, j.topic, j.beef) {
					b.saveCursor(hubURL, j.seq) //nolint:contextcheck // external non-ctx dependency
				}
			}
		}()
	}
	defer func() {
		close(jobCh)
		workerWG.Wait()
	}()

	for {
		frame, err := hub.DecodePlaneFrame(body, hub.MaxPlaneObjectLen)
		if err != nil {
			return
		}
		if lastSeq > 0 && frame.FlowSeq > lastSeq+1 {
			if gErr := b.repairHubPlaneGap(ctx, hubURL, lastSeq+1, frame.FlowSeq-1, topicsCSV, topicByID); gErr != nil {
				return
			}
		}
		if frame.FlowSeq > lastSeq {
			lastSeq = frame.FlowSeq
		}
		if topic, ok := topicByID[frame.TopicID]; ok {
			select {
			case jobCh <- planeJob{seq: int64(frame.FlowSeq), topic: topic, beef: frame.BEEF}:
			case <-ctx.Done():
				return
			}
		} else {
			b.saveCursor(hubURL, int64(frame.FlowSeq)) //nolint:contextcheck // external non-ctx dependency
		}
	}
}

func (b *Broker) pollHostOnce(ctx context.Context, hubURL string) {
	// Paginate across full /sync backlog (200 events/page) so SSE gaps > 200 never skip events!
	for page := 0; page < 50; page++ {
		cursor := b.loadCursor(hubURL) //nolint:contextcheck // external non-ctx dependency
		resp, _, err := b.doHubEgressGet(ctx, hubEgressGetReq{
			client: b.httpClient, urlStr: fmt.Sprintf("%s/sync?cursor=%d", strings.TrimRight(hubURL, "/"), cursor),
			authKind: "hub_sync", hubURL: hubURL, cursor: cursor,
		})
		if err != nil {
			return
		}
		if lsStr := strings.TrimSpace(resp.Header.Get("X-Nektar-Latest-Seq")); lsStr != "" {
			if latest, pErr := strconv.ParseInt(lsStr, 10, 64); pErr == nil && latest < cursor {
				b.resetCursor(hubURL) //nolint:contextcheck // external non-ctx dependency
				cursor = 0
			}
		}
		var items []hub.StoredEvent
		dErr := json.NewDecoder(io.LimitReader(resp.Body, 8<<20)).Decode(&items)
		resp.Body.Close()
		if dErr != nil || len(items) == 0 {
			return
		}
		b.pollWakes.Add(1)
		maxSeq, hitRetryable := b.processPolledEvents(ctx, items)
		if maxSeq <= cursor {
			return
		}
		b.saveCursor(hubURL, maxSeq) //nolint:contextcheck // external non-ctx dependency
		if hitRetryable || len(items) < 200 {
			return
		}
	}
}

func (b *Broker) processPolledEvents(ctx context.Context, items []hub.StoredEvent) (int64, bool) {
	var maxSeq int64
	for _, it := range items {
		retryable := b.handleMarketEvent(ctx, bstack.MarketEvent{
			Seq:        it.Seq,
			Topic:      it.Topic,
			TxID:       it.TxID,
			Vout:       it.Vout,
			AdmittedAt: it.AdmittedAt,
			Payload:    it.Payload,
			BEEF:       it.BEEF,
		})
		if retryable {
			return maxSeq, true
		}
		if it.Seq > maxSeq {
			maxSeq = it.Seq
		}
	}
	return maxSeq, false
}
