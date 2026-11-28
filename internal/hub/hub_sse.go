package hub

import (
	"context"
	"encoding/json"
	"fmt"
	"log"
	"net/http"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"github.com/kryptokrates/nektar/internal/bstack"
)

type sseSubscriber struct {
	ch       chan bstack.MarketEvent
	wake     chan struct{}
	overflow atomic.Bool
}

func (s *sseSubscriber) trySend(ev bstack.MarketEvent) {
	select {
	case s.ch <- ev:
	default:
		s.overflow.Store(true)
		select {
		case s.wake <- struct{}{}:
		default:
		}
	}
}

func (s *sseSubscriber) takeOverflow() bool {
	return s.overflow.Swap(false)
}

func matchesSubFilter(ev bstack.MarketEvent, domains []string, filter map[string]bool) bool {
	if len(filter) == 0 {
		return true
	}
	hasKindFilter := false
	kindMatched := false
	hasDomFilter := false
	domMatched := false
	for k := range filter {
		if strings.HasPrefix(k, "__kind:") {
			hasKindFilter = true
			if string(ev.Payload.Kind) == strings.TrimPrefix(k, "__kind:") {
				kindMatched = true
			}
		} else {
			hasDomFilter = true
		}
	}
	if hasKindFilter && !kindMatched {
		return false
	}
	if hasDomFilter {
		domMatched = matchesAnyDomain(domains, filter)
		if !domMatched {
			return false
		}
	}
	return true
}

func (n *Node) broadcastEvent(ev bstack.MarketEvent, domains []string) {
	n.mu.RLock()
	hasSubs := len(n.subs) > 0
	n.mu.RUnlock()
	if !hasSubs {
		return
	}
	// Pre-marshal only SlimJSON (omitting base64 BEEF); legacy non-slim subscribers marshal lazily in handleEvents.
	if len(ev.SlimJSON) == 0 {
		slim := ev
		slim.BEEF = nil
		slim.RawJSON = nil
		ev.SlimJSON, _ = json.Marshal(slim)
	}
	n.mu.RLock()
	// Targeted O(1) delivery for Buyer-addressed OfferAds when subscribers identified their pubkey!
	if ev.Payload.Kind == bstack.KindOffer && ev.BuyerPub != "" {
		bPub := strings.ToLower(strings.TrimSpace(ev.BuyerPub))
		if set := n.subsByPub[bPub]; len(set) > 0 {
			for sub := range set {
				// Deliver directly to the addressed Buyer even if they also sell different domains!
				sub.trySend(ev)
			}
		}
		if anonSet := n.subsByPub[""]; len(anonSet) > 0 {
			for sub := range anonSet {
				if filter := n.subs[sub]; !matchesSubFilter(ev, domains, filter) {
					continue
				}
				sub.trySend(ev)
			}
		}
		n.mu.RUnlock()
		return
	}
	for sub, filter := range n.subs {
		if !matchesSubFilter(ev, domains, filter) {
			continue
		}
		sub.trySend(ev)
	}
	n.mu.RUnlock()
}

func (n *Node) broadcastBboxWake(recipientPub string) {
	pub := strings.ToLower(strings.TrimSpace(recipientPub))
	if pub == "" {
		return
	}
	wakeEv := bstack.MarketEvent{Seq: -1, Topic: "bbox:" + pub}
	n.mu.RLock()
	if set := n.subsByPub[pub]; len(set) > 0 {
		for sub := range set {
			select {
			case sub.ch <- wakeEv:
			default:
			}
		}
	}
	if anonSet := n.subsByPub[""]; len(anonSet) > 0 {
		for sub := range anonSet {
			select {
			case sub.ch <- wakeEv:
			default:
			}
		}
	}
	n.mu.RUnlock()
}

// TrySubscribe registers an SSE subscriber if below maxHubSSESubs.
func (n *Node) TrySubscribe(domains ...string) (<-chan bstack.MarketEvent, func(), bool) {
	return n.TrySubscribeForPub("", domains...)
}

// TrySubscribeForPub registers an SSE subscriber indexed by callerPub (for targeted O(1) bbox_wake delivery).
func (n *Node) TrySubscribeForPub(callerPub string, domains ...string) (<-chan bstack.MarketEvent, func(), bool) {
	sub, unsub, ok := n.trySubscribeInternal(callerPub, domains...)
	if !ok {
		return nil, func() {}, false
	}
	return sub.ch, unsub, true
}

func (n *Node) trySubscribeInternal(callerPub string, domains ...string) (*sseSubscriber, func(), bool) {
	bufSize := 2048
	n.mu.RLock()
	if n.sseBufSize > 0 {
		bufSize = n.sseBufSize
	}
	n.mu.RUnlock()
	sub := &sseSubscriber{
		ch:   make(chan bstack.MarketEvent, bufSize),
		wake: make(chan struct{}, 1),
	}
	pubKey := strings.ToLower(strings.TrimSpace(callerPub))
	filter := make(map[string]bool)
	for _, d := range domains {
		if d = strings.ToLower(strings.TrimSpace(d)); d != "" {
			filter[d] = true
		}
	}
	n.mu.Lock()
	if len(n.subs) >= maxHubSSESubs {
		n.mu.Unlock()
		return nil, func() {}, false
	}
	n.subs[sub] = filter
	if n.subsByPub == nil {
		n.subsByPub = make(map[string]map[*sseSubscriber]struct{})
	}
	pset := n.subsByPub[pubKey]
	if pset == nil {
		pset = make(map[*sseSubscriber]struct{}, 2)
		n.subsByPub[pubKey] = pset
	}
	pset[sub] = struct{}{}
	n.mu.Unlock()
	return sub, func() {
		n.mu.Lock()
		delete(n.subs, sub)
		if ps := n.subsByPub[pubKey]; ps != nil {
			delete(ps, sub)
			if len(ps) == 0 {
				delete(n.subsByPub, pubKey)
			}
		}
		close(sub.ch)
		n.mu.Unlock()
	}, true
}

func (n *Node) authenticateAndCheckMeteredEgress(w http.ResponseWriter, r *http.Request, action, endpoint string, cursor int64, rawDoms string, msatsPerEvent int64) (callerPub string, isSpinePeer bool, ok bool) {
	var authErr error
	callerPub, isSpinePeer, authErr = n.authenticateEgressCaller(r, action, cursor, rawDoms)
	if authErr != nil {
		writeJSON(w, http.StatusUnauthorized, map[string]string{"error": authErr.Error()})
		return "", false, false
	}
	if isSpinePeer {
		return callerPub, true, true
	}
	// Optional inline BRC-105 credit top-up right on the request.
	if strings.TrimSpace(r.Header.Get("X-BSV-Payment")) != "" {
		out := n.verifyAndCollectFee(r.Context(), ActionEgressTopup, "egress", n.fees.EgressMinTopupSats, r.Header.Get("X-BSV-Payment"))
		if out.HTTPStatus != http.StatusOK {
			n.writeFeeOutcome(w, ActionEgressTopup, n.fees.EgressMinTopupSats, out)
			return "", false, false
		}
		if _, cErr := n.store.CreditEgressMilliSatsCtx(r.Context(), callerPub, int64(out.PaidSats)*1000, out.PaidSats); cErr != nil {
			log.Printf("hub: CreditEgressMilliSats failed on %s txid=%s payer=%s: %v", endpoint, out.TxID, callerPub, cErr)
			writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "failed to credit egress balance: " + cErr.Error()})
			return "", false, false
		}
	}
	// Require at least 1 event worth of credit upfront so 0-credit free-riders cannot poll endlessly.
	cred, gErr := n.store.GetEgressCreditCtx(r.Context(), callerPub)
	if gErr != nil {
		writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": "egress credit lookup failed: " + gErr.Error()})
		return "", false, false
	}
	if cred.BalanceMilliSats < msatsPerEvent {
		n.writeFeeOutcome(w, ActionEgressTopup, n.fees.EgressMinTopupSats, feeCollectOutcome{
			HTTPStatus: http.StatusPaymentRequired,
			Code:       "ERR_PAYMENT_REQUIRED",
			Error:      fmt.Sprintf("egress credit balance %d msats below 1-event cost %d msats (top up >= %d sats at /v1/credits/topup)", cred.BalanceMilliSats, msatsPerEvent, n.fees.EgressMinTopupSats),
		})
		return "", false, false
	}
	return callerPub, false, true
}

func (n *Node) chargeSyncEgress(ctx context.Context, w http.ResponseWriter, callerPub string, items []StoredEvent, msatsPerEvent int64) bool {
	var billable int64
	for _, it := range items {
		if it.Kind != bstack.KindAnnounce {
			billable++
		}
	}
	if billable == 0 {
		return true
	}
	_, ok, cErr := n.store.ChargeEgressEventsCtx(ctx, callerPub, billable, msatsPerEvent)
	if cErr != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": cErr.Error()})
		return false
	}
	if !ok {
		n.writeFeeOutcome(w, ActionEgressTopup, n.fees.EgressMinTopupSats, feeCollectOutcome{
			HTTPStatus: http.StatusPaymentRequired,
			Code:       "ERR_PAYMENT_REQUIRED",
			Error:      fmt.Sprintf("insufficient egress credits for %d market events (top up >= %d sats at /v1/credits/topup)", billable, n.fees.EgressMinTopupSats),
		})
		return false
	}
	return true
}

func (n *Node) handleSync(w http.ResponseWriter, r *http.Request) {
	cursor, _ := strconv.ParseInt(r.URL.Query().Get("cursor"), 10, 64)
	rawDoms := strings.TrimSpace(r.URL.Query().Get("domains"))
	var doms []string
	if rawDoms != "" {
		doms = strings.Split(rawDoms, ",")
	}
	msatsPerEvent := n.fees.EgressMilliSatsPerEvent()
	metered := msatsPerEvent > 0 && !domainsOnlyDir(doms)
	var callerPub string
	var isSpinePeer bool
	if metered {
		var ok bool
		callerPub, isSpinePeer, ok = n.authenticateAndCheckMeteredEgress(w, r, "hub_sync", "/sync", cursor, rawDoms, msatsPerEvent)
		if !ok {
			return
		}
	}
	latestSeq := n.store.LatestSeqCtx(r.Context())
	w.Header().Set("X-Nektar-Latest-Seq", strconv.FormatInt(latestSeq, 10))
	if cursor > latestSeq {
		// Hub DB was reset/migrated so client cursor is ahead of the entire log; resync cleanly from 0.
		cursor = 0
	}
	const syncPageSize = 200
	scanCursor := cursor
	var items []StoredEvent
	totalRaw := 0
	for pages := 0; pages < 25; pages++ {
		chunk, nextCursor, rawCount, err := n.store.EventsSinceScannedCtx(r.Context(), scanCursor, doms, syncPageSize)
		if err != nil {
			writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
			return
		}
		totalRaw += rawCount
		if nextCursor > scanCursor {
			scanCursor = nextCursor
		}
		items = append(items, chunk...)
		if rawCount < syncPageSize || len(doms) == 0 || len(items) >= syncPageSize {
			break
		}
	}
	if len(items) > syncPageSize {
		items = items[:syncPageSize]
		scanCursor = items[len(items)-1].Seq
	}
	w.Header().Set("X-Nektar-Next-Cursor", strconv.FormatInt(scanCursor, 10))
	w.Header().Set("X-Nektar-Raw-Count", strconv.Itoa(totalRaw))
	if metered && !isSpinePeer {
		if !n.chargeSyncEgress(r.Context(), w, callerPub, items, msatsPerEvent) {
			return
		}
	}
	writeJSON(w, http.StatusOK, items)
}

type sseSession struct {
	node          *Node
	w             http.ResponseWriter
	flusher       http.Flusher
	ctx           context.Context
	callerPub     string
	subPub        string
	doms          []string
	metered       bool
	isSpinePeer   bool
	slimMode      bool
	msatsPerEvent int64
	prepaid       int64
	lastSent      int64
}

func (s *sseSession) emitPaymentRequired(rem int64) {
	msg, _ := json.Marshal(map[string]any{
		"code":               "ERR_PAYMENT_REQUIRED",
		"remainingMilliSats": rem,
		"topupPath":          "/v1/credits/topup",
		"minTopupSats":       s.node.fees.EgressMinTopupSats,
		"satsPer100Events":   s.node.fees.EgressSatsPer100Events,
		"identityKey":        s.node.PayeeIdentityKey(),
	})
	_, _ = fmt.Fprintf(s.w, "event: payment_required\ndata: %s\n\n", msg)
	s.flusher.Flush()
}

func (s *sseSession) emitStreamError(code, errMsg string) {
	msg, _ := json.Marshal(map[string]any{
		"code":  code,
		"error": errMsg,
	})
	_, _ = fmt.Fprintf(s.w, "event: error\ndata: %s\n\n", msg)
	s.flusher.Flush()
}

func (s *sseSession) emitGapAndClose() {
	msg, _ := json.Marshal(map[string]any{
		"reason":    "slow_consumer",
		"latestSeq": s.node.store.LatestSeqCtx(s.ctx),
		"lastSent":  s.lastSent,
	})
	_, _ = fmt.Fprintf(s.w, "event: gap\ndata: %s\n\n", msg)
	s.flusher.Flush()
}

func (s *sseSession) consumeEgressOne() (rem int64, ok bool, err error) {
	if !s.metered || s.isSpinePeer {
		return 0, true, nil
	}
	if s.prepaid > 0 {
		s.prepaid--
		return s.prepaid * s.msatsPerEvent, true, nil
	}
	granted, remBal, rErr := s.node.store.ReserveEgressBatchCtx(s.ctx, s.callerPub, 200, s.msatsPerEvent)
	if rErr != nil {
		return 0, false, rErr
	}
	if granted <= 0 {
		return remBal, false, nil
	}
	s.prepaid = granted - 1
	return remBal, true, nil
}

func (s *sseSession) chargeOrEmitError(kind bstack.ArtifactKind, phase string) bool {
	if !s.metered || s.isSpinePeer || kind == bstack.KindAnnounce {
		return true
	}
	rem, ok, cErr := s.consumeEgressOne()
	if cErr != nil {
		log.Printf("hub: ReserveEgressBatch failed on /events %s payer=%s: %v", phase, s.callerPub, cErr)
		s.emitStreamError("ERR_HUB_STORE_UNAVAILABLE", cErr.Error())
		return false
	}
	if !ok {
		s.emitPaymentRequired(rem)
		return false
	}
	return true
}

func (s *sseSession) replayBacklog(cursor int64) bool {
	// Drain full backlog in paginated 200-row chunks using raw scanned cursor so domain filtering never truncates replay!
	scanCursor := cursor
	for {
		select {
		case <-s.ctx.Done():
			return false
		case <-s.node.sseStopCh:
			return false
		case <-s.node.stopCh:
			return false
		default:
		}
		backlog, nextCursor, rawCount, bErr := s.node.store.EventsSinceScannedCtx(s.ctx, scanCursor, s.doms, 200)
		if bErr != nil || rawCount == 0 {
			return true
		}
		scanCursor = nextCursor
		for _, st := range backlog {
			if !s.chargeOrEmitError(st.Kind, "backlog") {
				return false
			}
			ev := bstack.MarketEvent{
				Seq:        st.Seq,
				Topic:      st.Topic,
				TxID:       st.TxID,
				Vout:       st.Vout,
				AdmittedAt: st.AdmittedAt,
				Payload:    st.Payload,
				BEEF:       st.BEEF,
			}
			b, _ := json.Marshal(ev)
			_, _ = fmt.Fprintf(s.w, "id: %d\nevent: market\ndata: %s\n\n", ev.Seq, b)
			if ev.Seq > s.lastSent {
				s.lastSent = ev.Seq
			}
		}
		if len(backlog) > 0 {
			s.flusher.Flush()
		}
		if rawCount < 200 {
			return true
		}
	}
}

func (s *sseSession) writeLiveEvent(ev bstack.MarketEvent, chLen int, backlogWatermark int64) bool {
	if ev.Seq == -1 && strings.HasPrefix(ev.Topic, "bbox:") {
		recPub := strings.TrimPrefix(ev.Topic, "bbox:")
		if s.subPub == "" || strings.EqualFold(s.subPub, recPub) {
			wData, _ := json.Marshal(map[string]string{"pub": recPub})
			_, _ = fmt.Fprintf(s.w, "event: bbox_wake\ndata: %s\n\n", wData)
			s.flusher.Flush()
		}
		return true
	}
	// Deduplicate strictly against backlogWatermark (NOT live lastSent!) so concurrent
	// 16-lane parallel admissions arriving slightly out of seq order are NEVER dropped!
	if ev.Seq > 0 && ev.Seq <= backlogWatermark {
		return true
	}
	if !s.chargeOrEmitError(ev.Payload.Kind, "live") {
		return false
	}
	b := encodeSSEMarketEvent(ev, s.slimMode)
	_, _ = fmt.Fprintf(s.w, "id: %d\nevent: market\ndata: %s\n\n", ev.Seq, b)
	if ev.Seq > s.lastSent {
		s.lastSent = ev.Seq
	}
	// Coalesce kernel flushes under burst load while preserving 0ms immediate flush when idle.
	if chLen == 0 {
		s.flusher.Flush()
	}
	return true
}

func encodeSSEMarketEvent(ev bstack.MarketEvent, slimMode bool) []byte {
	if slimMode && len(ev.SlimJSON) > 0 {
		return ev.SlimJSON
	}
	if !slimMode && len(ev.RawJSON) > 0 {
		return ev.RawJSON
	}
	if slimMode {
		slim := ev
		slim.BEEF = nil
		slim.RawJSON = nil
		slim.SlimJSON = nil
		b, _ := json.Marshal(slim)
		return b
	}
	b, _ := json.Marshal(ev)
	return b
}

func (n *Node) collectSSEDownstreamTopics(doms []string) []string {
	if len(doms) == 0 {
		return n.Topics()
	}
	var topics []string
	for _, d := range doms {
		if d = strings.TrimSpace(d); d != "" {
			topics = append(topics, bstack.LaneOf(n.net, d))
			if dt := bstack.DomainTopic(n.net, d); dt != "" {
				topics = append(topics, dt)
			}
		}
	}
	return topics
}

func (n *Node) handleEvents(w http.ResponseWriter, r *http.Request) {
	flusher, ok := w.(http.Flusher)
	if !ok {
		http.Error(w, "streaming unsupported", http.StatusInternalServerError)
		return
	}
	var cursor int64
	if c := r.URL.Query().Get("cursor"); c != "" {
		cursor, _ = strconv.ParseInt(c, 10, 64)
	} else if lei := r.Header.Get("Last-Event-ID"); lei != "" {
		cursor, _ = strconv.ParseInt(strings.TrimSpace(lei), 10, 64)
	}
	rawDoms := strings.TrimSpace(r.URL.Query().Get("domains"))
	var doms []string
	if rawDoms != "" {
		doms = strings.Split(rawDoms, ",")
	}
	msatsPerEvent := n.fees.EgressMilliSatsPerEvent()
	metered := msatsPerEvent > 0 && !domainsOnlyDir(doms)
	var callerPub string
	var isSpinePeer bool
	if metered {
		callerPub, isSpinePeer, ok = n.authenticateAndCheckMeteredEgress(w, r, "hub_events", "/events", cursor, rawDoms, msatsPerEvent)
		if !ok {
			return
		}
	}

	// Subscribe BEFORE replaying SQLite so zero events slip through the gap!
	subPub := strings.ToLower(strings.TrimSpace(callerPub))
	if subPub == "" {
		subPub = strings.ToLower(strings.TrimSpace(r.Header.Get("X-Nektar-Pub")))
	}
	subFilters := append([]string(nil), doms...)
	if rawKinds := strings.TrimSpace(r.URL.Query().Get("kinds")); rawKinds != "" {
		for _, k := range strings.Split(rawKinds, ",") {
			if k = strings.ToLower(strings.TrimSpace(k)); k != "" {
				subFilters = append(subFilters, "__kind:"+k)
			}
		}
	}
	sub, unsub, subOK := n.trySubscribeInternal(subPub, subFilters...)
	if !subOK {
		writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": "hub SSE subscriber limit reached"})
		return
	}
	defer unsub()
	releaseDown := n.AcquireDownstreamTopics(n.collectSSEDownstreamTopics(doms))
	defer releaseDown()

	latestSeq := n.store.LatestSeqCtx(r.Context())
	cursorReset := cursor > latestSeq
	if cursorReset {
		cursor = 0
	}

	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("Connection", "keep-alive")
	w.Header().Set("X-Nektar-Latest-Seq", strconv.FormatInt(latestSeq, 10))
	w.WriteHeader(http.StatusOK)
	if cursorReset {
		_, _ = fmt.Fprintf(w, "event: cursor_reset\ndata: {\"latestSeq\":%d}\n\n", latestSeq)
	}
	flusher.Flush()

	sess := &sseSession{
		node:          n,
		w:             w,
		flusher:       flusher,
		ctx:           r.Context(),
		callerPub:     callerPub,
		subPub:        subPub,
		doms:          doms,
		metered:       metered,
		isSpinePeer:   isSpinePeer,
		slimMode:      strings.EqualFold(strings.TrimSpace(r.URL.Query().Get("format")), "slim"),
		msatsPerEvent: msatsPerEvent,
		lastSent:      cursor,
	}
	if metered && !isSpinePeer {
		defer func() {
			if sess.prepaid > 0 {
				n.store.RefundUnusedEgressCtx(context.WithoutCancel(r.Context()), callerPub, sess.prepaid, msatsPerEvent)
			}
		}()
	}

	if cursor >= 0 && (r.URL.Query().Has("cursor") || r.Header.Get("Last-Event-ID") != "") {
		if !sess.replayBacklog(cursor) {
			return
		}
	}
	sess.streamLive(sub)
}

func (s *sseSession) streamLive(sub *sseSubscriber) {
	backlogWatermark := s.lastSent
	if sub.takeOverflow() {
		s.emitGapAndClose()
		return
	}
	keepalive := time.NewTicker(15 * time.Second)
	defer keepalive.Stop()
	for {
		select {
		case <-s.ctx.Done():
			return
		case <-s.node.sseStopCh:
			return
		case <-s.node.stopCh:
			return
		case <-sub.wake:
			if sub.takeOverflow() {
				s.emitGapAndClose()
				return
			}
		case ev, ok := <-sub.ch:
			if !ok {
				return
			}
			if !s.writeLiveEvent(ev, len(sub.ch), backlogWatermark) {
				return
			}
		case <-keepalive.C:
			_, _ = fmt.Fprint(s.w, ": ping\n\n")
			s.flusher.Flush()
		}
	}
}
