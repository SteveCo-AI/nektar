package market

import (
	"bytes"
	"compress/gzip"
	"context"
	"encoding/hex"
	"encoding/json"
	"io"
	"log"
	"strings"
	"time"

	"github.com/bsv-blockchain/go-sdk/chainhash"
	"github.com/bsv-blockchain/go-sdk/transaction/chaintracker"
	"github.com/lightwebinc/bbox/boxrec"
	"github.com/lightwebinc/bbox/reader"

	"github.com/kryptokrates/nektar/internal/bstack"
	"github.com/kryptokrates/nektar/internal/core"
	"github.com/kryptokrates/nektar/internal/eventbus"
	"github.com/kryptokrates/nektar/internal/store"
)

type bboxWorkItem struct {
	hubURL string
	item   *reader.Item
	done   chan error
}

// memoryBboxTracker wraps a memory-network ChainTracker so both mined MemoryChain blocks
// and zero-balance unit-test height-1 funding trees verify cleanly under bbox/reader.Verify.
type memoryBboxTracker struct {
	inner chaintracker.ChainTracker
}

func (m memoryBboxTracker) IsValidRootForHeight(ctx context.Context, root *chainhash.Hash, height uint32) (bool, error) {
	if m.inner != nil {
		if ok, err := m.inner.IsValidRootForHeight(ctx, root, height); err == nil && ok {
			return true, nil
		}
	}
	return height == 1, nil
}

func (m memoryBboxTracker) CurrentHeight(ctx context.Context) (uint32, error) {
	if m.inner != nil {
		if h, err := m.inner.CurrentHeight(ctx); err == nil && h > 0 {
			return h, nil
		}
	}
	return 1, nil
}

func (b *Broker) bboxChainTracker() chaintracker.ChainTracker {
	if b.mem != nil && b.mem.Chain() != nil {
		if b.mem.Chain().Network() == "memory" {
			return memoryBboxTracker{inner: b.mem.Chain().Tracker()}
		}
		if tr := b.mem.Chain().Tracker(); tr != nil {
			return tr
		}
	}
	return memoryBboxTracker{}
}

func (b *Broker) myPubBytes() ([]byte, bool) {
	_, pubBytes, err := core.ParseStrictCompressedPubKey(b.PubHex())
	if err != nil {
		return nil, false
	}
	return pubBytes, true
}

func (b *Broker) localBboxRecipientPubs() [][]byte {
	var out [][]byte
	if p1, ok := b.myPubBytes(); ok {
		out = append(out, p1)
	}
	if b.mem != nil && b.mem.Chain() != nil {
		if idHex := b.mem.Chain().IdentityPubHex(); idHex != "" && !strings.EqualFold(idHex, b.PubHex()) {
			if _, p2, err := core.ParseStrictCompressedPubKey(idHex); err == nil {
				out = append(out, p2)
			}
		}
	}
	return out
}

func (b *Broker) matchesLocalBboxRecipient(to []byte) bool {
	for _, p := range b.localBboxRecipientPubs() {
		if bytes.Equal(to, p) {
			return true
		}
	}
	return false
}

var defaultBboxOverflowSem = make(chan struct{}, 8)

func (b *Broker) bboxOverflowSem() chan struct{} {
	return defaultBboxOverflowSem
}

func (b *Broker) runBboxWorker(ctx context.Context) {
	for {
		select {
		case <-ctx.Done():
			return
		case work, ok := <-b.bboxWorkCh:
			if !ok {
				return
			}
			wCtx, cancel := context.WithTimeout(ctx, 20*time.Second)
			err := b.handleBboxItem(wCtx, work.hubURL, work.item)
			cancel()
			if err != nil && work.done == nil {
				log.Printf("market: handleBboxItem tx=%s: %v", work.item.Txid, err)
			}
			if work.done != nil {
				work.done <- err
			}
		}
	}
}

func (b *Broker) enqueueBboxItem(ctx context.Context, hubURL string, it *reader.Item, wait bool) error {
	if it == nil {
		return nil
	}
	if b.bboxWorkCh == nil {
		return b.handleBboxItem(ctx, hubURL, it)
	}
	var done chan error
	if wait {
		done = make(chan error, 1)
	}
	select {
	case b.bboxWorkCh <- bboxWorkItem{hubURL: hubURL, item: it, done: done}:
	case <-ctx.Done():
		return ctx.Err()
	default:
		if !wait {
			select {
			case b.bboxOverflowSem() <- struct{}{}:
				b.spawnTracked(20*time.Second, func(wCtx context.Context) { //nolint:contextcheck // external non-ctx dependency
					defer func() { <-b.bboxOverflowSem() }()
					if err := b.handleBboxItem(wCtx, hubURL, it); err != nil {
						log.Printf("market: overflow handleBboxItem tx=%s: %v", it.Txid, err)
					}
				})
			default:
				// Bounded overflow queue full: item stays unretired on Hub and will be picked up cleanly on next inbox poll!
			}
			return nil
		}
		return b.handleBboxItem(ctx, hubURL, it)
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

// handleLiveBboxCarrier verifies an incoming tm_bbox_<office> carrier delivered directly over BRC-223 fabric
// using Lightweb's bbox/reader.Verify and dispatches it immediately with zero HTTP round-trip.
func (b *Broker) handleLiveBboxCarrier(ctx context.Context, hubURL, topic string, rawBEEF []byte) bool {
	office := strings.TrimPrefix(strings.TrimSpace(topic), "tm_bbox_")
	if office == "" {
		return false
	}
	var it *reader.Item
	for _, pub := range b.localBboxRecipientPubs() {
		verified, err := reader.Verify(ctx, rawBEEF, office, boxrec.TxEnvelope, pub, b.bboxChainTracker())
		if err == nil && verified != nil {
			it = verified
			break
		}
	}
	if it == nil {
		return false
	}
	if b.hasSeenBboxTx(it.Txid) {
		return false
	}
	b.bboxWakes.Add(1)
	_ = b.enqueueBboxItem(ctx, hubURL, it, false)
	return false
}

// bboxLoop runs purely event-driven catch-up drains via Lightweb's bbox/reader.Client (ls_bbox):
// once on boot, then solely on EventBus / SSE bbox_wake / explicit WakeBbox signals (ZERO polling timers!).
func (b *Broker) bboxLoop(ctx context.Context) {
	var busSub *eventbus.Subscription
	var busCh <-chan eventbus.Event
	if b.mem != nil && b.mem.EventBus() != nil {
		topics := []string{
			"hub:bbox:" + strings.ToLower(b.PubHex()),
			"hub:admit:tm_bbox_*",
			"fabric:tm_bbox_*",
		}
		if b.mem.Chain() != nil {
			if idHex := strings.ToLower(strings.TrimSpace(b.mem.Chain().IdentityPubHex())); idHex != "" && idHex != strings.ToLower(b.PubHex()) {
				topics = append(topics, "hub:bbox:"+idHex)
			}
		}
		if sub := b.mem.EventBus().Subscribe(topics, 32); sub != nil {
			busSub = sub
			busCh = sub.Events()
			defer busSub.Close()
		}
	}

	_ = b.drainBboxHostsOnce(ctx)
	_ = b.DrainBboxOutbox(ctx)

	for {
		select {
		case <-ctx.Done():
			return
		case <-b.bboxWakeCh:
			_ = b.DrainBboxOutbox(ctx)
			_ = b.drainBboxHostsOnce(ctx)
		case <-busCh:
			_ = b.DrainBboxOutbox(ctx)
			_ = b.drainBboxHostsOnce(ctx)
		}
	}
}

func (b *Broker) bboxOffices() []string {
	b.mu.RLock()
	cfgOffice := b.cfg.BboxOffice
	b.mu.RUnlock()
	seen := make(map[string]bool, 4)
	var out []string
	add := func(off string) {
		n := bstack.NormalizeBboxOffice(off)
		if n != "" && !seen[n] {
			seen[n] = true
			out = append(out, n)
		}
	}
	add(cfgOffice)
	if b.disc != nil {
		tCtx, cancel := context.WithTimeout(context.Background(), 750*time.Millisecond)
		for _, tp := range b.disc.CarriedTopicsWithPrefix(tCtx, nil, "tm_bbox_") {
			add(strings.TrimPrefix(tp, "tm_bbox_"))
		}
		cancel()
	}
	return out
}

// DrainBboxInboxNow synchronously drains and processes all configured LightBSV tm_bbox_<office>
// inboxes once (used on Offline-Seller wakeups and deterministic E2E recovery tests).
func (b *Broker) DrainBboxInboxNow(ctx context.Context) bool {
	if b == nil {
		return false
	}
	return b.drainBboxHostsWithMode(ctx, true)
}

func (b *Broker) drainBboxHostsOnce(ctx context.Context) bool {
	return b.drainBboxHostsWithMode(ctx, false)
}

func (b *Broker) drainBboxHostsWithMode(ctx context.Context, syncDirect bool) bool {
	now := time.Now().Unix()
	b.mu.Lock()
	b.pruneBboxExpectedLocked(now)
	b.mu.Unlock()

	if b.disc == nil {
		return false
	}
	hosts := b.disc.ActiveHosts() //nolint:contextcheck // external non-ctx dependency
	if len(hosts) == 0 {
		return false
	}
	bboxHosts := make([]string, 0, len(hosts))
	carriedOffices := make([]string, 0, 4)
	seenOff := make(map[string]bool, 4)
	tCtx, tCancel := context.WithTimeout(ctx, 500*time.Millisecond)
	for _, h := range hosts {
		tps := b.disc.CarriedTopicsWithPrefix(tCtx, []string{h}, "tm_bbox_")
		if len(tps) > 0 {
			bboxHosts = append(bboxHosts, h)
			for _, tp := range tps {
				off := bstack.NormalizeBboxOffice(strings.TrimPrefix(tp, "tm_bbox_"))
				if off != "" && !seenOff[off] {
					seenOff[off] = true
					carriedOffices = append(carriedOffices, off)
				}
			}
		}
	}
	tCancel()
	gotAny := false
	if len(bboxHosts) == 0 {
		return false
	}
	pubs := b.localBboxRecipientPubs()
	if len(pubs) == 0 {
		return gotAny
	}
	rc := &reader.Client{
		Hosts:    bboxHosts,
		Headers:  b.bboxChainTracker(),
		Timeout:  10 * time.Second,
		HTTP:     b.httpClient,
		MaxPages: 8,
	}

	offices := carriedOffices
	if len(offices) == 0 {
		offices = b.bboxOffices()
	}
	for _, office := range offices {
		for _, pub := range pubs {
			if b.drainSingleBboxOffice(ctx, rc, office, pub, len(hosts), syncDirect) {
				gotAny = true
			}
			if ctx.Err() != nil {
				return gotAny
			}
		}
	}
	return gotAny
}

func (b *Broker) drainSingleBboxOffice(
	ctx context.Context,
	rc *reader.Client,
	office string,
	myPub []byte,
	hostCount int,
	syncDirect bool,
) bool {
	listing, err := rc.List(ctx, reader.BoxQuery(office, myPub, ""), myPub)
	if err != nil || listing == nil {
		if err != nil && ctx.Err() == nil {
			log.Printf("market: bbox List office=%s: %v", office, err)
		}
		return false
	}
	if !listing.Agree() && hostCount > 1 {
		if missing := listing.Missing(); len(missing) > 0 {
			log.Printf("market: bbox quorum withholding notice office=%s missing_txs=%d", office, len(missing))
		}
	}
	gotAny := false
	for _, it := range listing.Items {
		if it == nil || b.hasSeenBboxTx(it.Txid) {
			continue
		}
		gotAny = true
		hubURL := ""
		if by := listing.By[it.Txid]; len(by) > 0 {
			hubURL = by[0]
		}
		b.bboxWakes.Add(1)
		if syncDirect {
			if hErr := b.handleBboxItem(ctx, hubURL, it); hErr != nil {
				log.Printf("market: sync handleBboxItem tx=%s: %v", it.Txid, hErr)
			}
		} else {
			_ = b.enqueueBboxItem(ctx, hubURL, it, false)
		}
	}
	return gotAny
}

func (b *Broker) hasSeenBboxTx(txid string) bool {
	if strings.TrimSpace(txid) == "" {
		return true
	}
	return b.hasSeenBboxNonce("tx", txid)
}

func (b *Broker) markSeenBboxTx(txid string, now int64) {
	if strings.TrimSpace(txid) == "" {
		return
	}
	b.markSeenBboxNonce("tx", txid, now)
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
		for k, ts := range b.seenBboxNonces {
			if ts < cutoff {
				delete(b.seenBboxNonces, k)
			}
		}
		if len(b.seenBboxNonces) >= maxSeenBboxNonces {
			target := maxSeenBboxNonces * 3 / 4
			for k := range b.seenBboxNonces {
				delete(b.seenBboxNonces, k)
				if len(b.seenBboxNonces) <= target {
					break
				}
			}
		}
	}
	b.seenBboxNonces[key] = now
}

func (b *Broker) claimBboxTxInFlight(txid string) bool {
	txid = strings.TrimSpace(txid)
	if txid == "" {
		return false
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	if _, seen := b.seenBboxNonces["tx:"+txid]; seen {
		return false
	}
	if b.inFlightBboxTxs == nil {
		b.inFlightBboxTxs = make(map[string]bool)
	}
	if b.inFlightBboxTxs[txid] {
		return false
	}
	b.inFlightBboxTxs[txid] = true
	return true
}

func (b *Broker) releaseBboxTxInFlight(txid string) {
	txid = strings.TrimSpace(txid)
	if txid == "" {
		return
	}
	b.mu.Lock()
	delete(b.inFlightBboxTxs, txid)
	b.mu.Unlock()
}

func (b *Broker) handleBboxItem(ctx context.Context, hubURL string, it *reader.Item) error {
	if it == nil {
		return nil
	}
	env := it.Envelope()
	if env == nil {
		return nil
	}
	now := time.Now().Unix()
	if b.hasSeenBboxTx(it.Txid) {
		return nil
	}
	if !b.claimBboxTxInFlight(it.Txid) {
		return nil
	}
	defer b.releaseBboxTxInFlight(it.Txid)
	if !b.matchesLocalBboxRecipient(env.To) {
		return nil
	}
	normOffice := bstack.NormalizeBboxOffice(env.Office)
	normBox := bstack.NormalizeBboxBox(env.Box)
	if env.Expires > 0 && uint64(now) > env.Expires {
		b.markSeenBboxTx(it.Txid, now)
		b.publishWalletBboxReceiptAsync(hubURL, normOffice, it.Txid, uint64(max(now, 1)))
		return nil
	}
	// Interactive deal & box envelopes allow up to 2h queue/block-confirmation skew; offline-seller
	// `skill_remit` / `wallet_remit` remittances remain valid up to their signed 7-day env.Expires horizon!
	if int64(env.Created) > now+300 || (normBox != "skill_remit" && normBox != "wallet_remit" && int64(env.Created) < now-7200) {
		return nil
	}

	if normBox == "box_call" {
		if err := b.handleBboxBoxCallItem(ctx, hubURL, normOffice, it); err != nil {
			return err
		}
		b.markSeenBboxTx(it.Txid, now)
		if !strings.HasPrefix(it.Txid, "br-") {
			b.publishWalletBboxReceiptAsync(hubURL, normOffice, it.Txid, uint64(max(now, 1)))
		}
		return nil
	}
	if normBox == "box_result" {
		if err := b.handleBboxBoxResultItem(ctx, it); err != nil {
			return err
		}
		b.markSeenBboxTx(it.Txid, now)
		if !strings.HasPrefix(it.Txid, "br-") {
			b.publishWalletBboxReceiptAsync(hubURL, normOffice, it.Txid, uint64(max(now, 1)))
		}
		return nil
	}

	fromPubHex := strings.ToLower(hex.EncodeToString(env.From))
	myPubHex := strings.ToLower(b.PubHex())

	if b.engine == nil || b.engine.signer == nil {
		return nil
	}
	protoWallet, err := b.engine.signer.ProtoWallet()
	if err != nil {
		return nil
	}
	aad := bstack.BboxAAD(normOffice, fromPubHex, myPubHex, "", normBox)
	plainRaw, decErr := bstack.OpenNativeBboxContent(
		ctx, protoWallet, normOffice, normBox, fromPubHex, myPubHex, env.Created, env.Expires, aad, env.Content,
	)
	if decErr != nil {
		log.Printf("market: OpenNativeBboxContent tx=%s box=%s: %v", it.Txid, normBox, decErr)
		return nil
	}

	// Transparently decompress inline gzip-compressed bbox payloads (strictly rejecting > 4 MiB bombs).
	if len(plainRaw) >= 2 && plainRaw[0] == 0x1f && plainRaw[1] == 0x8b {
		zr, zErr := gzip.NewReader(bytes.NewReader(plainRaw))
		if zErr != nil {
			return nil
		}
		decomp, rErr := io.ReadAll(io.LimitReader(zr, (4<<20)+1))
		_ = zr.Close()
		if rErr != nil || len(decomp) > 4<<20 {
			return nil
		}
		if len(decomp) > 0 {
			plainRaw = decomp
		}
	}

	// Transparently unwrap CHIRP-offloaded oversized bbox payloads (authenticated via BRC-169 + BRC-78!).
	var envWrap bboxChirpEnvelope
	if len(plainRaw) < 1024 && json.Unmarshal(plainRaw, &envWrap) == nil && envWrap.EnvelopeChirpURL != "" && b.disc != nil {
		var candidates []string
		candidates = append(candidates, envWrap.Providers...)
		candidates = append(candidates, b.disc.ConfiguredBstoreProviders()...)
		if hubURL != "" {
			candidates = append(candidates, hubURL)
		}
		candidates = append(candidates, b.peerBboxHosts(ctx, fromPubHex, b.disc.ActiveHosts())...) //nolint:contextcheck // external non-ctx dependency
		unwrapped, fErr := b.disc.FetchRemoteChirpMulti(ctx, candidates, envWrap.EnvelopeChirpURL)
		if fErr != nil {
			return fErr // transient fetch error: retry on next wake without marking tx seen
		}
		plainRaw = unwrapped
	}

	var inner bboxInnerPayload
	if json.Unmarshal(plainRaw, &inner) != nil || strings.TrimSpace(inner.Nonce) == "" {
		return nil
	}
	if b.hasSeenBboxNonce(fromPubHex, inner.Nonce) {
		b.markSeenBboxTx(it.Txid, now)
		return nil
	}

	var handleErr error
	switch normBox {
	case "purchase_beef":
		handleErr = b.handleBboxPurchaseBeef(ctx, hubURL, normOffice, fromPubHex, inner.DealID, inner.Payload)
	case "reveal_key":
		handleErr = b.handleBboxRevealKey(ctx, fromPubHex, inner.DealID, inner.Payload)
	case "skill_remit":
		handleErr = b.handleBboxSkillRemit(ctx, inner.Payload)
	case "wallet_remit":
		handleErr = b.handleBboxWalletRemit(ctx, inner.Payload)
	case "deal_countersig":
		handleErr = b.handleBboxDealCountersig(ctx, fromPubHex, inner.DealID, inner.Payload)
	default:
		b.markSeenBboxTx(it.Txid, now)
		return nil
	}
	if handleErr != nil {
		return handleErr
	}
	b.markSeenBboxNonce(fromPubHex, inner.Nonce, now)
	b.markSeenBboxTx(it.Txid, now)
	b.publishBboxReceiptAsync(hubURL, normOffice, it.Txid, uint64(max(now, 1)))
	return nil
}

func (b *Broker) handleBboxSkillRemit(ctx context.Context, plainBody []byte) error {
	msg, ok := unmarshalSkillRemitPayload(plainBody)
	if !ok {
		return nil
	}
	r := msg.Remittance
	if r.DerivationPrefix == "" || r.DerivationSuffix == "" || r.SenderPubHex == "" {
		return nil
	}
	beefBytes, ok := decodeNonEmptyHex(msg.AtomicBEEFHex)
	if !ok {
		return nil
	}
	if b.mem == nil || b.mem.Chain() == nil {
		return nil
	}
	sats, err := b.mem.Chain().InternalizeBRC29(
		ctx,
		beefBytes,
		r.OutputIndex,
		r.DerivationPrefix,
		r.DerivationSuffix,
		r.SenderPubHex,
		"TEE skill payment: "+r.SkillName,
		[]string{"skill", "tee-remit", r.SkillName},
	)
	if err != nil {
		return err
	}
	if b.mem.DB() != nil && r.PaymentTxID != "" {
		if cErr := b.mem.DB().ClaimPaymentAtomic(r.PaymentTxID, nil); cErr == nil && sats > 0 {
			if eErr := b.mem.DB().RecordEconomicsEvent(store.EconomicsEventRow{
				Kind:      "skill_sell",
				SatsDelta: int64(sats),
				Shard:     "skills",
				DealID:    "skill:" + r.PaymentTxID,
				CreatedAt: time.Now().Unix(),
			}); eErr != nil {
				log.Printf("market: record tee box sell economics tx=%s: %v", r.PaymentTxID, eErr)
			}
		}
	}
	return nil
}

func unmarshalSkillRemitPayload(raw []byte) (skillRemittanceBboxPayload, bool) {
	var msg skillRemittanceBboxPayload
	if err := json.Unmarshal(raw, &msg); err != nil {
		return skillRemittanceBboxPayload{}, false
	}
	return msg, true
}

func decodeNonEmptyHex(raw string) ([]byte, bool) {
	b, err := hex.DecodeString(strings.TrimSpace(raw))
	if err != nil || len(b) == 0 {
		return nil, false
	}
	return b, true
}

func (b *Broker) handleBboxPurchaseBeef(ctx context.Context, hubURL, normOffice, senderPub, dealID string, plainBody []byte) error {
	pReq, ok := unmarshalPurchaseRequest(plainBody)
	if !ok {
		return nil
	}
	if normSender := strings.ToLower(strings.TrimSpace(senderPub)); normSender != "" {
		if pReq.BuyerPub != "" && !strings.EqualFold(pReq.BuyerPub, normSender) {
			pResp := &PurchaseResponse{OK: false, OfferID: pReq.OfferID, SellerPub: b.PubHex(), Error: "market: bbox senderPub does not match buyerPub"}
			replyTS := time.Now().Unix()
			replyBody, _ := json.Marshal(pResp)
			_ = b.sendBboxCarrierMessage(ctx, bboxSendInput{
				Hosts:        []string{hubURL},
				Office:       normOffice,
				RecipientPub: senderPub,
				DealID:       dealID,
				Kind:         "purchase_reply",
				NowTS:        replyTS,
				TTLSeconds:   1800,
				BodyRaw:      replyBody,
			})
			return nil
		}
		pReq.BuyerPub = normSender
		pReq.AuthenticatedBuyerPub = normSender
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
	replyHosts := b.collectBboxReplyHosts(ctx, hubURL, senderPub)
	return b.sendBboxCarrierMessage(ctx, bboxSendInput{
		Hosts:        replyHosts,
		Office:       normOffice,
		RecipientPub: senderPub,
		DealID:       dealID,
		Kind:         "reveal_key",
		NowTS:        replyTS,
		BodyRaw:      bodyRaw,
	})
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

func (b *Broker) handleBboxRevealKey(ctx context.Context, senderPub, dealID string, plainBody []byte) error {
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
		wantID = dealID
	}
	// Durable anti-spoofing: if RAM bboxExpected is missing (after restart or spoofed OfferID),
	// verify senderPub against the persisted SQLite buyer DealRecord.CounterpartyPub (fail CLOSED!).
	if expSeller == "" && wantID != "" && b.mem != nil && b.mem.DB() != nil {
		if deal, dErr := b.mem.DB().GetDeal(wantID); dErr == nil && deal.Role == "buyer" { //nolint:contextcheck // external non-ctx dependency
			expSeller = deal.CounterpartyPub
		}
	}
	if expSeller == "" || !strings.EqualFold(senderPub, expSeller) {
		return nil // reject spoofed reveal_key from unknown or non-seller pubkey
	}
	if wantID != "" && pResp.OK {
		if kErr := b.deliverBboxBuyerKey(ctx, rc, wantID, pResp); kErr != nil {
			return kErr
		}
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
	return nil
}

func (b *Broker) deliverBboxBuyerKey(ctx context.Context, rc *WorkflowClient, wantID string, pResp PurchaseResponse) error {
	sig := ClaimSignal{
		ClaimTxID:      pResp.ClaimTxID,
		ClaimTxBEEFHex: pResp.ClaimTxBEEFHex,
		ContentKeyHex:  pResp.ContentKeyHex,
		CiphertextHex:  pResp.CiphertextHex,
		ChirpURL:       pResp.ChirpURL,
		ProofBundle:    pResp.ProofBundle,
		DealReceipt:    pResp.DealReceipt,
	}
	dCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	if rc != nil {
		_, err := rc.DeliverBuyerKey(dCtx, wantID, sig)
		return err
	}
	if b.engine == nil || b.mem == nil || b.mem.DB() == nil {
		return nil
	}
	rec, gErr := b.mem.DB().GetDeal(wantID) //nolint:contextcheck // external non-ctx dependency
	if gErr != nil || rec.Status == "settled" || rec.PaymentTxID == "" {
		return nil
	}
	_, err := b.engine.recoverLateBuyerClaim(dCtx, rec, sig)
	return err
}
