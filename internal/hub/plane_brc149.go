package hub

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"log"
	"net/http"
	"strconv"
	"strings"
)

func (n *Node) broadcastPlaneFrame(f PlaneFrame) {
	if len(f.BEEF) == 0 {
		return
	}
	n.mu.RLock()
	for ch, filter := range n.planeSubs {
		if len(filter) > 0 && !filter[f.TopicID] {
			continue
		}
		select {
		case ch <- f:
		default:
			// Slow consumer detects gap via FlowSeq and repairs cleanly via GET /plane/nack.
		}
	}
	n.mu.RUnlock()
}

// handlePlanePublish accepts a single BRC-149 publication ([32B TopicID][4B len][BEEF]) or
// X-Topics + raw BEEF, admits locally via the Hub engine (returning real STEAK), and emits
// ONCE onto the Spine's numbered BRC-149 stream to all subscribed Leaf Hubs.
func (n *Node) handlePlanePublish(w http.ResponseWriter, r *http.Request) {
	raw, err := io.ReadAll(io.LimitReader(r.Body, int64(MaxPlaneObjectLen)+BRC149HeaderBytes))
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	beef, topics, ok := n.decodePlanePublishRequest(w, r, raw)
	if !ok {
		return
	}
	// Valve 1: enforce shared submission fee gate (bilateral Spine peers exempt).
	collectedTxID, ok := n.enforceSubmitFee(w, r, "hub_plane_publish", beef, topics)
	if !ok {
		return
	}
	// Suppress upstream re-forwarding on Spine relay publish; emit locally once via broadcastPlaneFrame.
	steak, err := n.submitInternal(r.Context(), beef, topics, false)
	if err != nil {
		if collectedTxID != "" {
			if rErr := n.store.ReleaseFeeClaimCtx(r.Context(), collectedTxID); rErr != nil {
				log.Printf("hub: ReleaseFeeClaim failed txid=%s: %v", collectedTxID, rErr)
			}
		}
		code := hubSubmitHTTPStatus(err)
		writeJSON(w, code, map[string]string{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, steak)
}

func (n *Node) decodePlanePublishRequest(w http.ResponseWriter, r *http.Request, raw []byte) ([]byte, []string, bool) {
	if r.Header.Get("Content-Type") == "application/vnd.nektar.brc149" {
		tid, obj, dErr := DecodeBRC149Record(bytes.NewReader(raw), MaxPlaneObjectLen)
		if dErr != nil {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": dErr.Error()})
			return nil, nil, false
		}
		topicName := n.topicNameForID(tid)
		if topicName == "" {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "plane: unknown elected TopicID"})
			return nil, nil, false
		}
		return obj, []string{topicName}, true
	}
	var topics []string
	if hdr := r.Header.Get("X-Topics"); hdr != "" {
		for t := range strings.SplitSeq(strings.Trim(hdr, "[]\" "), ",") {
			t = strings.Trim(strings.TrimSpace(t), `"`)
			if t != "" {
				topics = append(topics, t)
			}
		}
	}
	if len(topics) == 0 {
		topics = n.Topics()
	}
	return raw, topics, true
}

func (n *Node) authenticateMeteredPlaneCaller(w http.ResponseWriter, r *http.Request, action string, fromSeq int64, rawT string, msatsPerEvent int64) (callerPub string, isSpinePeer bool, ok bool) {
	var authErr error
	callerPub, isSpinePeer, authErr = n.authenticateEgressCaller(r, action, fromSeq, rawT)
	if authErr != nil {
		writeJSON(w, http.StatusUnauthorized, map[string]string{"error": authErr.Error()})
		return "", false, false
	}
	if isSpinePeer {
		return callerPub, true, true
	}
	cred, gErr := n.store.GetEgressCreditCtx(r.Context(), callerPub)
	if gErr != nil {
		writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": "egress credit lookup failed: " + gErr.Error()})
		return "", false, false
	}
	if cred.BalanceMilliSats < msatsPerEvent {
		n.writeFeeOutcome(w, ActionEgressTopup, n.fees.EgressMinTopupSats, feeCollectOutcome{
			HTTPStatus: http.StatusPaymentRequired,
			Code:       "ERR_PAYMENT_REQUIRED",
			Error:      fmt.Sprintf("egress credit balance %d msats below 1-frame cost %d msats (top up >= %d sats at /v1/credits/topup)", cred.BalanceMilliSats, msatsPerEvent, n.fees.EgressMinTopupSats),
		})
		return "", false, false
	}
	return callerPub, false, true
}

func parsePlaneTopicFilter(rawT string) ([]string, map[[32]byte]bool) {
	var topicFilter []string
	tidFilter := make(map[[32]byte]bool)
	if rawT == "" {
		return nil, tidFilter
	}
	for t := range strings.SplitSeq(rawT, ",") {
		if t = strings.TrimSpace(t); t != "" {
			topicFilter = append(topicFilter, t)
			tidFilter[TopicIDOf(t)] = true
		}
	}
	return topicFilter, tidFilter
}

func (n *Node) topicNameForID(tid [32]byte) string {
	n.mu.RLock()
	defer n.mu.RUnlock()
	for name := range n.topics {
		if TopicIDOf(name) == tid {
			return name
		}
	}
	return ""
}

type planeStreamSession struct {
	node          *Node
	ctx           context.Context
	w             http.ResponseWriter
	flusher       http.Flusher
	callerPub     string
	metered       bool
	isSpinePeer   bool
	msatsPerEvent int64
	prepaid       int64
	sentSeq       uint64
}

func (ps *planeStreamSession) chargeOne() bool {
	if !ps.metered || ps.isSpinePeer {
		return true
	}
	if ps.prepaid > 0 {
		ps.prepaid--
		return true
	}
	granted, _, cErr := ps.node.store.ReserveEgressBatchCtx(ps.ctx, ps.callerPub, 20, ps.msatsPerEvent)
	if cErr != nil || granted <= 0 {
		return false
	}
	ps.prepaid = granted - 1
	return true
}

func (ps *planeStreamSession) writeFrame(f PlaneFrame) bool {
	if !ps.chargeOne() {
		ps.flusher.Flush()
		return false
	}
	frameBytes, err := EncodePlaneFrame(f)
	if err != nil {
		return true
	}
	if _, err := ps.w.Write(frameBytes); err != nil {
		return false
	}
	ps.sentSeq = f.FlowSeq
	return true
}

func (ps *planeStreamSession) replayRange(fromSeq, latest int64, topicFilter []string) bool {
	for curFrom := fromSeq + 1; curFrom <= latest; {
		backlog, nextSeq, rawCount, bErr := ps.node.store.EventsInRangeScannedCtx(ps.ctx, curFrom, latest, topicFilter, 500)
		if bErr != nil || rawCount == 0 {
			return true
		}
		for _, ev := range backlog {
			if len(ev.BEEF) == 0 {
				continue
			}
			if !ps.writeFrame(PlaneFrame{
				FlowSeq: uint64(ev.Seq),
				TopicID: TopicIDOf(ev.Topic),
				Topic:   ev.Topic,
				BEEF:    ev.BEEF,
			}) {
				return false
			}
		}
		ps.flusher.Flush()
		if nextSeq < curFrom || rawCount < 500 {
			return true
		}
		curFrom = nextSeq + 1
	}
	return true
}

// handlePlaneStream serves the numbered Application-Layer BRC-149 Object Plane stream
// (GET /plane/stream?from=<seq>&topics=<csv>). Backfills missed frames > from, then pushes live.
// When the Hub meters egress (EgressSatsPer100Events > 0), callers must authenticate via signed
// X-Nektar-* headers and maintain positive egress credits (bilateral Spine peers are exempt).
func (n *Node) handlePlaneStream(w http.ResponseWriter, r *http.Request) {
	flusher, ok := w.(http.Flusher)
	if !ok {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "streaming unsupported"})
		return
	}
	fromSeq, _ := strconv.ParseInt(r.URL.Query().Get("from"), 10, 64)
	rawT := strings.TrimSpace(r.URL.Query().Get("topics"))
	topicFilter, tidFilter := parsePlaneTopicFilter(rawT)

	msatsPerEvent := n.fees.EgressMilliSatsPerEvent()
	metered := msatsPerEvent > 0
	var callerPub string
	var isSpinePeer bool
	if metered {
		callerPub, isSpinePeer, ok = n.authenticateMeteredPlaneCaller(w, r, "hub_plane", fromSeq, rawT, msatsPerEvent)
		if !ok {
			return
		}
	}

	ch := make(chan PlaneFrame, 128)
	n.mu.Lock()
	if len(n.planeSubs) >= maxPlaneSubs {
		n.mu.Unlock()
		writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": "too many active plane subscribers"})
		return
	}
	n.planeSubs[ch] = tidFilter
	n.mu.Unlock()
	downTopics := topicFilter
	if len(downTopics) == 0 {
		downTopics = n.Topics()
	}
	releaseDownTopics := n.AcquireDownstreamTopics(downTopics)
	defer func() {
		releaseDownTopics()
		n.mu.Lock()
		delete(n.planeSubs, ch)
		n.mu.Unlock()
	}()

	latest := n.store.LatestSeqCtx(r.Context())
	w.Header().Set("Content-Type", "application/vnd.nektar.brc149-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("X-Nektar-Latest-Seq", strconv.FormatInt(latest, 10))
	w.WriteHeader(http.StatusOK)
	flusher.Flush()

	ps := &planeStreamSession{
		node:          n,
		ctx:           r.Context(),
		w:             w,
		flusher:       flusher,
		callerPub:     callerPub,
		metered:       metered,
		isSpinePeer:   isSpinePeer,
		msatsPerEvent: msatsPerEvent,
	}
	if metered && !isSpinePeer {
		defer func() {
			if ps.prepaid > 0 {
				n.store.RefundUnusedEgressCtx(context.WithoutCancel(r.Context()), callerPub, ps.prepaid, msatsPerEvent)
			}
		}()
	}

	if fromSeq > latest {
		fromSeq = 0
	}
	if fromSeq < latest {
		if !ps.replayRange(fromSeq, latest, topicFilter) {
			return
		}
	}

	for {
		select {
		case <-ps.ctx.Done():
			return
		case <-n.sseStopCh:
			return
		case <-n.stopCh:
			return
		case f := <-ch:
			if f.FlowSeq <= ps.sentSeq {
				continue
			}
			if !ps.writeFrame(f) {
				return
			}
			flusher.Flush()
		}
	}
}

// handlePlaneNACK serves exact missing numbered BRC-149 frames in [from, to] for lossless gap repair
// (GET /plane/nack?from=<seq>&to=<seq>&topics=<csv>).
// When egress metering is active, callers must authenticate via signed X-Nektar-* headers and pay Valve 2
// egress credits per delivered frame (bilateral Spine peers are exempt).
func (n *Node) handlePlaneNACK(w http.ResponseWriter, r *http.Request) {
	fromSeq, _ := strconv.ParseInt(r.URL.Query().Get("from"), 10, 64)
	toSeq, _ := strconv.ParseInt(r.URL.Query().Get("to"), 10, 64)
	if fromSeq <= 0 || toSeq < fromSeq {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "valid from and to sequence numbers required"})
		return
	}
	if toSeq-fromSeq >= 500 {
		toSeq = fromSeq + 499
	}
	rawT := strings.TrimSpace(r.URL.Query().Get("topics"))
	topics, _ := parsePlaneTopicFilter(rawT)
	msatsPerEvent := n.fees.EgressMilliSatsPerEvent()
	metered := msatsPerEvent > 0
	var callerPub string
	var isSpinePeer bool
	if metered {
		var ok bool
		callerPub, isSpinePeer, ok = n.authenticateMeteredPlaneCaller(w, r, "hub_plane_nack", fromSeq, rawT, msatsPerEvent)
		if !ok {
			return
		}
	}
	events, err := n.store.EventsInRangeCtx(r.Context(), fromSeq, toSeq, topics, 500)
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	frames := make([][]byte, 0, len(events))
	for _, ev := range events {
		if len(ev.BEEF) == 0 {
			continue
		}
		b, err := EncodePlaneFrame(PlaneFrame{
			FlowSeq: uint64(ev.Seq),
			TopicID: TopicIDOf(ev.Topic),
			Topic:   ev.Topic,
			BEEF:    ev.BEEF,
		})
		if err != nil {
			continue
		}
		frames = append(frames, b)
	}
	if metered && !isSpinePeer && len(frames) > 0 {
		if _, ok, cErr := n.store.ChargeEgressEventsCtx(r.Context(), callerPub, int64(len(frames)), msatsPerEvent); cErr != nil {
			writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": "egress charge failed: " + cErr.Error()})
			return
		} else if !ok {
			n.writeFeeOutcome(w, ActionEgressTopup, n.fees.EgressMinTopupSats, feeCollectOutcome{
				HTTPStatus: http.StatusPaymentRequired,
				Code:       "ERR_PAYMENT_REQUIRED",
				Error:      fmt.Sprintf("insufficient egress credits for %d nack frames (top up >= %d sats at /v1/credits/topup)", len(frames), n.fees.EgressMinTopupSats),
			})
			return
		}
	}
	w.Header().Set("Content-Type", "application/vnd.nektar.brc149-stream")
	w.WriteHeader(http.StatusOK)
	for _, b := range frames {
		if _, wErr := w.Write(b); wErr != nil {
			return
		}
	}
}
