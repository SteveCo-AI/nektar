package market

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/lightwebinc/bbox/boxrec"

	"github.com/kryptokrates/nektar/internal/bstack"
	"github.com/kryptokrates/nektar/internal/eventbus"
	"github.com/kryptokrates/nektar/internal/hub"
)

func (b *Broker) loadBboxCursor(hubURL string) int64 {
	var v int64
	if ok, _ := b.mem.DB().GetJSON("bbox_cursor:"+hubURL, &v); ok {
		return v
	}
	return 0
}

func (b *Broker) saveBboxCursor(hubURL string, seq int64) {
	if seq <= 0 {
		return
	}
	if err := b.mem.DB().SetJSON("bbox_cursor:"+hubURL, seq); err != nil {
		log.Printf("market: save bbox_cursor %s seq=%d: %v", hubURL, seq, err)
	}
}

func (b *Broker) runBboxWorker(ctx context.Context) {
	for {
		select {
		case <-ctx.Done():
			return
		case item, ok := <-b.bboxWorkCh:
			if !ok {
				return
			}
			wCtx, cancel := context.WithTimeout(ctx, 20*time.Second)
			err := b.handleBboxMessage(wCtx, item.hubURL, item.msg)
			cancel()
			if item.done != nil {
				item.done <- err
			}
		}
	}
}

func (b *Broker) enqueueBboxWork(ctx context.Context, hubURL string, msg hub.BboxMessage, wait bool) error {
	if b.bboxWorkCh == nil {
		return b.handleBboxMessage(ctx, hubURL, msg)
	}
	var done chan error
	if wait {
		done = make(chan error, 1)
	}
	select {
	case b.bboxWorkCh <- bboxWorkItem{hubURL: hubURL, msg: msg, done: done}:
	case <-ctx.Done():
		return ctx.Err()
	default:
		if !wait {
			b.spawnTracked(20*time.Second, func(wCtx context.Context) { //nolint:contextcheck // external non-ctx dependency
				if err := b.handleBboxMessage(wCtx, hubURL, msg); err != nil {
					log.Printf("market: overflow handleBboxMessage %s seq=%d: %v", hubURL, msg.Seq, err)
				}
			})
			return nil
		}
		return b.handleBboxMessage(ctx, hubURL, msg)
	}
	if !wait {
		return nil
	}
	select {
	case err := <-done:
		return err
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (b *Broker) bboxLoop(ctx context.Context) {
	cursors := make(map[string]int64)
	var busSub *eventbus.Subscription
	var busCh <-chan eventbus.Event
	if b.mem != nil && b.mem.EventBus() != nil {
		topics := []string{
			"hub:bbox:" + strings.ToLower(b.PubHex()),
			"hub:admit:tm_bbox_*",
			"fabric:tm_bbox_*",
		}
		if sub := b.mem.EventBus().Subscribe(topics, 32); sub != nil {
			busSub = sub
			busCh = sub.Events()
			defer busSub.Close()
		}
	}

	// Initial catch-up drain on boot, then strictly event-driven wakes (EventBus + SSE bbox_wake + 30s safety net).
	_ = b.drainBboxHostsOnce(ctx, cursors)
	reconcileTicker := time.NewTicker(30 * time.Second)
	defer reconcileTicker.Stop()

	for {
		select {
		case <-ctx.Done():
			return
		case <-b.bboxWakeCh:
			if b.drainBboxHostsOnce(ctx, cursors) {
				b.WakeBbox()
			}
		case <-busCh:
			if b.drainBboxHostsOnce(ctx, cursors) {
				b.WakeBbox()
			}
		case <-reconcileTicker.C:
			_ = b.drainBboxHostsOnce(ctx, cursors)
		}
	}
}

func (b *Broker) drainBboxHostsOnce(ctx context.Context, cursors map[string]int64) bool {
	now := time.Now().Unix()
	b.mu.Lock()
	b.pruneBboxExpectedLocked(now)
	b.mu.Unlock()

	gotAny := false
	for _, h := range b.disc.ActiveHosts() { //nolint:contextcheck // external non-ctx dependency
		since, loaded := cursors[h]
		if !loaded {
			since = b.loadBboxCursor(h) //nolint:contextcheck // external non-ctx dependency
			cursors[h] = since
		}
		msgs := b.fetchBboxInboxForHost(ctx, h, since)
		if len(msgs) == 0 {
			continue
		}
		gotAny = true
		if nextSeq, advanced := b.processBboxBatch(ctx, h, since, msgs); advanced {
			cursors[h] = nextSeq
			b.saveBboxCursor(h, nextSeq) //nolint:contextcheck // external non-ctx dependency
		}
		if ctx.Err() != nil {
			return gotAny
		}
	}
	return gotAny
}

func (b *Broker) fetchBboxInboxForHost(ctx context.Context, h string, since int64) []hub.BboxMessage {
	u := fmt.Sprintf("%s/bbox/inbox?pub=%s&since=%d", strings.TrimRight(h, "/"), b.PubHex(), since)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return nil
	}
	tsNow := time.Now().Unix()
	nonce := randNonceHex()
	authPayload := bstack.BboxInboxAuth{
		Pub:   b.PubHex(),
		TS:    tsNow,
		Nonce: nonce,
		Aud:   hubAudience(h),
		Since: since,
	}
	if inSig, sErr := bstack.SignArtifactWithSigner(b.engine.signer, authPayload); sErr == nil {
		req.Header.Set("X-Nektar-Pub", b.PubHex())
		req.Header.Set("X-Nektar-Ts", strconv.FormatInt(tsNow, 10))
		req.Header.Set("X-Nektar-Nonce", nonce)
		req.Header.Set("X-Nektar-Sig", inSig)
	}
	resp, err := b.httpClient.Do(req)
	if err != nil || resp.StatusCode != http.StatusOK {
		if resp != nil {
			resp.Body.Close()
		}
		return nil
	}
	defer resp.Body.Close()
	var parsed struct {
		Messages []hub.BboxMessage `json:"messages"`
	}
	_ = json.NewDecoder(io.LimitReader(resp.Body, 4<<20)).Decode(&parsed)
	return parsed.Messages
}

func (b *Broker) processBboxBatch(ctx context.Context, h string, curSeq int64, msgs []hub.BboxMessage) (int64, bool) {
	errs := make([]chan error, len(msgs))
	for i, m := range msgs {
		b.bboxWakes.Add(1)
		done := make(chan error, 1)
		errs[i] = done
		select {
		case b.bboxWorkCh <- bboxWorkItem{hubURL: h, msg: m, done: done}:
		default:
			go func(msg hub.BboxMessage, d chan error) {
				wCtx, cancel := context.WithTimeout(ctx, 20*time.Second)
				d <- b.handleBboxMessage(wCtx, h, msg)
				cancel()
			}(m, done)
		}
	}
	advanced := false
	for i, m := range msgs {
		var hErr error
		select {
		case hErr = <-errs[i]:
		case <-ctx.Done():
			return curSeq, advanced
		}
		if hErr != nil {
			break
		}
		if m.Seq > curSeq {
			curSeq = m.Seq
			advanced = true
		}
	}
	return curSeq, advanced
}

func (b *Broker) hasSeenBboxNonce(sender, nonce string) bool {
	if strings.TrimSpace(nonce) == "" {
		return true
	}
	key := sender + ":" + nonce
	b.mu.RLock()
	_, seen := b.seenBboxNonces[key]
	b.mu.RUnlock()
	return seen
}

func (b *Broker) markSeenBboxNonce(sender, nonce string, now int64) {
	if strings.TrimSpace(nonce) == "" {
		return
	}
	key := sender + ":" + nonce
	b.mu.Lock()
	defer b.mu.Unlock()
	if len(b.seenBboxNonces) >= maxSeenBboxNonces {
		cutoff := now - 600
		removed := 0
		for k, ts := range b.seenBboxNonces {
			if ts < cutoff {
				delete(b.seenBboxNonces, k)
				removed++
			}
		}
		if len(b.seenBboxNonces) >= maxSeenBboxNonces {
			// Drop 25% arbitrary entries in a single pass so subsequent inserts run in O(1) without quadratic scans.
			target := maxSeenBboxNonces * 3 / 4
			for k := range b.seenBboxNonces {
				delete(b.seenBboxNonces, k)
				if len(b.seenBboxNonces) <= target {
					break
				}
			}
		}
		_ = removed
	}
	b.seenBboxNonces[key] = now
}

func (b *Broker) handleBboxMessage(ctx context.Context, hubURL string, m hub.BboxMessage) error {
	now := time.Now().Unix()
	normOffice := bstack.NormalizeBboxOffice(m.Office)
	plainBody, ok, retryErr := b.verifyAndOpenBboxMessage(ctx, hubURL, normOffice, m, now)
	if retryErr != nil {
		return retryErr
	}
	if !ok {
		return nil
	}
	switch m.Kind {
	case "purchase_beef":
		return b.handleBboxPurchaseBeef(ctx, hubURL, normOffice, m, plainBody, now)
	case "reveal_key":
		return b.handleBboxRevealKey(ctx, m, plainBody, now)
	}
	return nil
}

func (b *Broker) verifyAndOpenBboxMessage(ctx context.Context, hubURL, normOffice string, m hub.BboxMessage, now int64) ([]byte, bool, error) {
	if m.RecipientPub != b.PubHex() {
		return nil, false, nil
	}
	if m.TS < now-300 || m.TS > now+300 || strings.TrimSpace(m.Nonce) == "" {
		return nil, false, nil
	}
	isOfficeAud := strings.EqualFold(strings.TrimSpace(m.Aud), "office:"+normOffice)
	isLive := b.mem != nil && b.mem.Chain() != nil && b.mem.Chain().Network() != "memory"
	if !isOfficeAud && hubURL != "" && (m.Aud != "" || isLive) && !strings.EqualFold(m.Aud, hubAudience(hubURL)) {
		return nil, false, nil
	}
	if m.Sig == "" || !verifyBboxSignature(m) {
		return nil, false, nil
	}
	if b.hasSeenBboxNonce(m.SenderPub, m.Nonce) {
		return nil, false, nil
	}
	plainBody, opened := b.decryptBboxMessageBody(ctx, m)
	if !opened {
		return nil, false, nil
	}
	// Transparently unwrap CHIRP-offloaded oversized bbox payloads (authenticated via AEAD over EnvelopeChirpURL!).
	var envWrap bboxChirpEnvelope
	if len(plainBody) < 512 && json.Unmarshal(plainBody, &envWrap) == nil && envWrap.EnvelopeChirpURL != "" && b.disc != nil {
		var candidates []string
		if hubURL != "" {
			candidates = append(candidates, hubURL)
		}
		candidates = append(candidates, b.peerBboxHosts(ctx, m.SenderPub, b.disc.ActiveHosts())...) //nolint:contextcheck // external non-ctx dependency
		unwrapped, fErr := b.disc.FetchRemoteChirpMulti(ctx, candidates, envWrap.EnvelopeChirpURL)
		if fErr != nil {
			return nil, false, fErr // transient fetch error: retry on next wake without losing message
		}
		plainBody = unwrapped
	}
	return plainBody, true, nil
}

func verifyBboxSignature(m hub.BboxMessage) bool {
	return bstack.VerifyArtifact(m.SenderPub, m.Sig, m.Signable()) == nil
}

func (b *Broker) decryptBboxMessageBody(ctx context.Context, m hub.BboxMessage) ([]byte, bool) {
	aad := bstack.BboxAAD(m.Office, m.SenderPub, m.RecipientPub, m.DealID, m.Kind)
	var decWallet boxrec.Decrypter
	if b.engine != nil && b.engine.signer != nil {
		if w, wErr := b.engine.signer.ProtoWallet(); wErr == nil {
			decWallet = w
		}
	}
	plainBody, decErr := bstack.OpenBboxMessageBody(ctx, decWallet, b.engine.signer, m.Office, m.Kind, m.SenderPub, m.RecipientPub, m.TS, aad, m.Body)
	if decErr != nil {
		return nil, false
	}
	return plainBody, true
}

func (b *Broker) handleBboxPurchaseBeef(ctx context.Context, hubURL, normOffice string, m hub.BboxMessage, plainBody []byte, now int64) error {
	pReq, ok := unmarshalPurchaseRequest(plainBody)
	if !ok {
		return nil
	}
	pResp, err := b.HandlePurchase(ctx, pReq)
	if err != nil {
		pResp = &PurchaseResponse{OK: false, OfferID: pReq.OfferID, SellerPub: b.PubHex(), Error: err.Error()}
	}
	if pResp != nil && len(pResp.CiphertextHex) > bstack.InlineOfferMaxHexLen && pResp.ChirpURL != "" {
		cp := *pResp
		cp.CiphertextHex = ""
		pResp = &cp
	}
	replyTS := time.Now().Unix()
	bodyRaw, _ := json.Marshal(pResp)
	replyAAD := bstack.BboxAAD(normOffice, b.PubHex(), m.SenderPub, m.DealID, "reveal_key")
	sealedReply, encErr := b.sealBboxPayloadUnderLimit(ctx, bboxSealInput{
		Office: normOffice, Kind: "reveal_key", FromPub: b.PubHex(), ToPub: m.SenderPub, NowTS: replyTS, AAD: replyAAD, BodyRaw: bodyRaw,
	})
	if encErr != nil {
		return encErr
	}
	replyHosts := b.collectBboxReplyHosts(ctx, hubURL, m.SenderPub)
	if err := b.postOfficeBboxMessage(ctx, bboxPostInput{
		Hosts: replyHosts, Office: normOffice, RecipientPub: m.SenderPub, DealID: m.DealID, Kind: "reveal_key", NowTS: replyTS, SealedBody: sealedReply,
	}); err != nil {
		return err
	}
	b.markSeenBboxNonce(m.SenderPub, m.Nonce, now)
	return nil
}

func (b *Broker) collectBboxReplyHosts(ctx context.Context, hubURL, senderPub string) []string {
	replyHosts := b.peerBboxHosts(ctx, "", b.disc.ActiveHosts()) //nolint:contextcheck // external non-ctx dependency
	if hubURL != "" {
		replyHosts = append([]string{hubURL}, replyHosts...)
	}
	seen := make(map[string]struct{}, len(replyHosts))
	for _, eh := range replyHosts {
		seen[eh] = struct{}{}
	}
	for _, ph := range b.peerBboxHosts(ctx, senderPub, nil) {
		if _, ok := seen[ph]; !ok {
			seen[ph] = struct{}{}
			replyHosts = append(replyHosts, ph)
		}
	}
	return replyHosts
}

func unmarshalPurchaseRequest(raw []byte) (PurchaseRequest, bool) {
	var pReq PurchaseRequest
	if json.Unmarshal(raw, &pReq) != nil {
		return PurchaseRequest{}, false
	}
	return pReq, true
}

func unmarshalPurchaseResponse(raw []byte) (PurchaseResponse, bool) {
	var pResp PurchaseResponse
	if json.Unmarshal(raw, &pResp) != nil {
		return PurchaseResponse{}, false
	}
	return pResp, true
}

func (b *Broker) handleBboxRevealKey(ctx context.Context, m hub.BboxMessage, plainBody []byte, now int64) error {
	pResp, ok := unmarshalPurchaseResponse(plainBody)
	if !ok {
		return nil
	}
	b.mu.RLock()
	ch := b.bboxReplies[pResp.OfferID]
	expSeller := b.bboxExpected[pResp.OfferID]
	wantID := b.bboxWantByOffer[pResp.OfferID]
	b.mu.RUnlock()
	rc := b.WorkflowClient()
	if wantID == "" {
		wantID = m.DealID
	}
	// Durable anti-spoofing: if RAM bboxExpected is missing (after restart or spoofed OfferID),
	// verify m.SenderPub against the persisted SQLite buyer DealRecord.CounterpartyPub (fail CLOSED!).
	if expSeller == "" && wantID != "" && b.mem != nil && b.mem.DB() != nil {
		if deal, dErr := b.mem.DB().GetDeal(wantID); dErr == nil && deal.Role == "buyer" { //nolint:contextcheck // external non-ctx dependency
			expSeller = deal.CounterpartyPub
		}
	}
	if expSeller == "" || !strings.EqualFold(m.SenderPub, expSeller) {
		return nil // reject spoofed reveal_key from unknown or non-seller pubkey!
	}
	// Wake suspended Restate BuyerDeal workflow synchronously BEFORE advancing bbox_cursor!
	if rc != nil && wantID != "" && pResp.OK {
		dCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
		_, kErr := rc.DeliverBuyerKey(dCtx, wantID, ClaimSignal{
			ClaimTxID:      pResp.ClaimTxID,
			ClaimTxBEEFHex: pResp.ClaimTxBEEFHex,
			ContentKeyHex:  pResp.ContentKeyHex,
			CiphertextHex:  pResp.CiphertextHex,
			ChirpURL:       pResp.ChirpURL,
			ProofBundle:    pResp.ProofBundle,
			DealReceipt:    pResp.DealReceipt,
		})
		cancel()
		if kErr != nil {
			return kErr
		}
		// Clean up RAM correlation entries after successful delivery so maps never leak unboundedly.
		b.mu.Lock()
		delete(b.bboxExpected, pResp.OfferID)
		delete(b.bboxWantByOffer, pResp.OfferID)
		delete(b.bboxExpectedAt, pResp.OfferID)
		b.mu.Unlock()
	}
	if ch != nil {
		select {
		case ch <- pResp:
		default:
		}
	}
	b.markSeenBboxNonce(m.SenderPub, m.Nonce, now)
	return nil
}
