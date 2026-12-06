package market

import (
	"context"
	"encoding/hex"
	"log"
	"os"
	"strings"
	"time"

	"github.com/lightwebinc/bcommon/verify"

	"github.com/kryptokrates/nektar/internal/bstack"
	"github.com/kryptokrates/nektar/internal/reputation"
	"github.com/kryptokrates/nektar/internal/store"
)

// verifyMarketEventBEEF validates carried BEEF bytes on an incoming Hub MarketEvent before trusting its payload.
// Returns (payload, ok, retryable): retryable is true ONLY when the header tracker suffered a transport outage,
// signaling callers not to advance the Hub cursor past an unverified event.
func (b *Broker) verifyMarketEventBEEF(ctx context.Context, ev bstack.MarketEvent) (bstack.MarketPayload, bool, bool) {
	myNet := b.mem.Chain().Network()
	isLive := myNet == "main" || myNet == "testnet"
	if isLive && len(ev.BEEF) == 0 {
		return bstack.MarketPayload{}, false, false
	}
	if len(ev.BEEF) == 0 {
		return ev.Payload, true, false
	}
	offchainAds := os.Getenv("NEKTAR_OFFCHAIN_ADS") == "1"
	_, tx, pErr := bstack.ParseCarrierBEEF(ev.BEEF, !isLive || offchainAds)
	if pErr != nil || tx == nil || (ev.TxID != "" && !strings.EqualFold(tx.TxID().String(), ev.TxID)) || int(ev.Vout) >= len(tx.Outputs) {
		return bstack.MarketPayload{}, false, false
	}
	if isLive && (len(tx.Inputs) > 0 || !offchainAds) {
		vout, p, cErr := bstack.VerifyMarketCarrier(tx, myNet, ev.Topic, time.Now())
		if cErr != nil || vout != ev.Vout {
			return bstack.MarketPayload{}, false, false
		}
		tracker := b.mem.Chain().Tracker()
		if tracker == nil {
			return bstack.MarketPayload{}, false, true
		}
		verdict, _ := verify.Check(ctx, tx, tracker)
		if verdict == verify.Transport {
			return bstack.MarketPayload{}, false, true
		}
		if verdict != verify.Passed {
			return bstack.MarketPayload{}, false, false
		}
		return p, true, false
	}
	p, ok, _ := bstack.ExtractNkt1Payload(tx.Outputs[ev.Vout].LockingScript)
	if !ok {
		return bstack.MarketPayload{}, false, false
	}
	if isLive {
		if vErr := bstack.ValidateMarketPayload(p, myNet, ev.Topic, time.Now()); vErr != nil {
			return bstack.MarketPayload{}, false, false
		}
	}
	return p, true, false
}

// handleMarketEvent processes one Hub event and returns true iff verification was deferred due to a
// transient header-tracker outage (caller must NOT advance the Hub cursor past it).
func (b *Broker) handleMarketEvent(ctx context.Context, ev bstack.MarketEvent) bool {
	payload, ok, retryable := b.verifyMarketEventBEEF(ctx, ev)
	if retryable {
		return true
	}
	if !ok {
		return false
	}
	b.dispatchVerifiedMarketEvent(ctx, payload)
	return false
}

func (b *Broker) dispatchVerifiedMarketEvent(ctx context.Context, payload bstack.MarketPayload) {
	nowMs := time.Now().UnixMilli()
	maxExpMs := nowMs + bstack.MaxLifetime.Milliseconds() + 60_000
	myNet := b.mem.Chain().Network()
	switch payload.Kind {
	case bstack.KindWant:
		b.TouchSellActivity()
		b.dispatchVerifiedWant(ctx, payload.Body, myNet, nowMs, maxExpMs)
	case bstack.KindOffer:
		b.dispatchVerifiedOffer(ctx, payload.Body, myNet, nowMs, maxExpMs)
	case bstack.KindAttestation:
		b.dispatchVerifiedAttestation(payload.Body, myNet, nowMs, maxExpMs) //nolint:contextcheck // external non-ctx dependency
	case bstack.KindFeedUpdate:
		b.dispatchVerifiedFeedUpdate(payload.Body, myNet, nowMs, maxExpMs)
	case bstack.KindBboxRelay:
		if sr, dErr := bstack.DecodeBboxRelayPayload(payload.Body); dErr == nil {
			for _, p := range b.localBboxRecipientPubs() {
				if strings.EqualFold(hex.EncodeToString(p), sr.Relay.RecipientPub) {
					b.WakeBbox()
					break
				}
			}
		}
	}
}

func (b *Broker) markSeenWantID(wantID string) bool {
	return b.seenWants.MarkOnce(wantID)
}

func (b *Broker) dispatchVerifiedWant(ctx context.Context, body []byte, myNet string, nowMs, maxExpMs int64) {
	sw, err := bstack.DecodeWantPayload(body)
	if err != nil || sw.Want.Net != myNet || sw.Want.Exp <= nowMs || sw.Want.Exp > maxExpMs {
		return
	}
	if sw.Want.Pub == b.PubHex() {
		return
	}
	if b.seenWants.Has(sw.Want.WantID) {
		return
	}
	if bstack.VerifyArtifactRaw(sw.Want.Pub, sw.Sig, sw.Want.DomainTag(), sw.RawCBOR) != nil {
		return
	}
	if !b.markSeenWantID(sw.Want.WantID) {
		return
	}
	b.RecordMarketTape("market_want", MarketTapeEvent{
		ID:      sw.Want.WantID,
		Kind:    "want",
		Side:    "buy",
		Domains: append([]string(nil), sw.Want.Domains...),
		Summary: sw.Want.Query,
		Sats:    sw.Want.MaxSats,
		Pub:     shortPub(sw.Want.Pub),
		Status:  "open",
		At:      nowMs,
	})
	// Detach async quoting from transient per-stream/per-host contexts (e.g. SSE reconnects
	// triggered by ReconnectStreams) onto the Broker's lifecycle context with a bounded timeout.
	quoteBase := ctx
	b.startMu.Lock()
	if b.runCtx != nil {
		quoteBase = b.runCtx //nolint:contextcheck // detach async quote from transient stream ctx onto broker lifecycle
	}
	b.startMu.Unlock()
	b.wg.Add(1)
	go func(w bstack.WantAd) {
		defer b.wg.Done()
		qCtx, cancel := context.WithTimeout(quoteBase, 45*time.Second) //nolint:contextcheck // inherits detached broker lifecycle ctx
		defer cancel()
		if b.quoteSem != nil {
			select {
			case b.quoteSem <- struct{}{}:
				defer func() { <-b.quoteSem }()
			case <-qCtx.Done():
				return
			}
		}
		b.autoQuoteWant(qCtx, w)
	}(sw.Want)
}

func (b *Broker) dispatchVerifiedOffer(ctx context.Context, body []byte, myNet string, nowMs, maxExpMs int64) {
	so, err := bstack.DecodeOfferPayload(body)
	if err != nil || so.Offer.Net != myNet || so.Offer.Exp <= nowMs || so.Offer.Exp > maxExpMs {
		return
	}
	if leafRaw, lErr := hex.DecodeString(strings.TrimSpace(so.Offer.Leaf)); lErr != nil || len(leafRaw) != 32 {
		return
	}
	if bstack.VerifyArtifactRaw(so.Offer.Pub, so.Sig, so.Offer.DomainTag(), so.RawCBOR) != nil {
		return
	}
	if so.Offer.BuyerPub != "" && so.Offer.BuyerPub != b.PubHex() {
		return
	}
	summary := strings.TrimSpace(so.Offer.Description)
	if summary == "" {
		summary = so.Offer.Shard
	}
	b.RecordMarketTape("market_offer", MarketTapeEvent{
		ID:      so.Offer.OfferID,
		Kind:    "offer",
		Side:    "sell",
		Domains: append([]string(nil), so.Offer.Domains...),
		Summary: summary,
		Sats:    so.Offer.PriceSats,
		Pub:     shortPub(so.Offer.Pub),
		Shard:   so.Offer.Shard,
		Status:  "quoted",
		At:      nowMs,
	})
	if b.mem != nil && b.mem.DB() != nil && so.Offer.OfferID != "" && so.Sig != "" {
		_ = b.mem.DB().SetKV("offer_sig:"+so.Offer.OfferID, so.Sig) //nolint:contextcheck // KV has no ctx
	}
	b.mu.RLock()
	ch := b.offerInbox[so.Offer.WantID]
	b.mu.RUnlock()
	if ch != nil {
		select {
		case ch <- so.Offer:
		default:
		}
	}
	b.dispatchOfferToStandingOrders(ctx, so.Offer)
}

func (b *Broker) dispatchVerifiedAttestation(body []byte, myNet string, nowMs, maxExpMs int64) {
	sat, err := bstack.DecodeAttestationPayload(body)
	if err != nil {
		return
	}
	ad := sat.Attestation
	if ad.Net != myNet || ad.Exp <= nowMs || ad.Exp > maxExpMs {
		return
	}
	if bstack.VerifyArtifactRaw(ad.Pub, sat.Sig, ad.DomainTag(), sat.RawCBOR) != nil && bstack.VerifyArtifact(ad.Pub, sat.Sig, ad) != nil {
		return
	}
	att, decErr := reputation.DecodeAttestationToken(ad.Token)
	if decErr != nil {
		return
	}
	if !strings.EqualFold(att.IssuerPub, ad.Pub) || !strings.EqualFold(att.SubjectPub, ad.SubjectPub) {
		return
	}
	if b.mem != nil && b.mem.DB() != nil {
		if ad.CounterProofToken != "" {
			b.ingestVerifiedCounterProof(myNet, ad.CounterProofToken, ad.OntologyID)
		}
		if ont, rErr := SaveVerifiedAttestationWithChain(context.Background(), b.mem.DB(), b.mem.Chain(), myNet, att, nil); rErr == nil {
			b.scheduleReputationRecompute(ont)
			b.notify("reputation_attestation", map[string]any{
				"attestHash":  att.AttestHash,
				"role":        att.Role,
				"issuerPub":   shortPub(att.IssuerPub),
				"subjectPub":  shortPub(att.SubjectPub),
				"ontologyId":  att.OntologyID,
				"compositeBp": att.Scores.CompositeBP,
			})
			// Honest seller auto-defense: if a remote buyer publishes a unilateral fault targeting us
			// on a deal for which we hold a bilaterally countersigned receipt, publish our counter-proof.
			if att.Role == reputation.RoleBuyerUnilateralFault && strings.EqualFold(att.SubjectPub, b.PubHex()) && b.engine != nil && att.DealID != "" {
				dealID := att.DealID
				b.spawnTracked(10*time.Second, func(pCtx context.Context) {
					_, _ = b.engine.EmitSellerCounterProofIfHonest(pCtx, dealID)
				})
			}
		}
	}
}

func (b *Broker) ingestVerifiedCounterProof(myNet, token, ontologyID string) {
	if b == nil || b.mem == nil || b.mem.DB() == nil || strings.TrimSpace(token) == "" {
		return
	}
	cp, err := reputation.DecodeSellerCounterProofToken(token)
	if err != nil {
		return
	}
	if !dealReceiptNetsMatch(myNet, cp.Net) {
		return
	}
	dr, err := DecodeDealReceiptToken(cp.DealReceiptToken)
	if err != nil {
		return
	}
	vr := VerifyDealReceiptForNetwork(*dr, myNet, true)
	if !vr.OK || !vr.Bilateral {
		return
	}
	if !strings.EqualFold(dr.SellerPub, cp.SellerPub) || !strings.EqualFold(dr.BuyerPub, cp.BuyerPub) || dr.DealID != cp.DealID {
		return
	}
	if err := b.mem.DB().SaveUnilateralCounterProof(store.UnilateralCounterProofRow{ //nolint:contextcheck // store.DB has no ctx
		Net:        cp.Net,
		DealID:     cp.DealID,
		SellerPub:  cp.SellerPub,
		ProofToken: token,
		VerifiedAt: cp.Timestamp,
	}); err == nil {
		b.scheduleReputationRecompute(ontologyID)
	}
}

// dispatchOfferToStandingOrders wakes any active durable StandingOrder workflows whose
// domain & maxSats match an incoming verified OfferAd from the Hub SSE stream.
func (b *Broker) dispatchOfferToStandingOrders(ctx context.Context, off bstack.OfferAd) {
	rc := b.WorkflowClient()
	if rc == nil || b.mem == nil || b.mem.DB() == nil {
		return
	}
	entries := LoadStandingOrderIndex(b.mem.DB()) //nolint:contextcheck // external non-ctx dependency
	if len(entries) == 0 {
		return
	}
	now := time.Now().Unix()
	var targets []string
	for _, entry := range entries {
		if entry.Status != "watching" || entry.OrderID == "" {
			continue
		}
		if entry.ExpiresAtUnix > 0 && entry.ExpiresAtUnix <= now {
			continue
		}
		if entry.MaxSats > 0 && off.PriceSats > entry.MaxSats {
			continue
		}
		if !standingOrderDomainMatches(entry.Domains, off.Domains) {
			continue
		}
		if !standingOrderOntologyMatches(ctx, b.mem, entry.OntologyID, entry.AllowBridge, off.OntologyID) {
			continue
		}
		if !standingOrderNMUMatches(standingNMUFilter{
			MinGrade:       entry.MinGrade,
			MaxSatsPer1k:   entry.MaxSatsPer1kUnits,
			FreshnessClass: entry.FreshnessClass,
			RequiredRights: entry.RequiredRights,
			PricingMode:    entry.PricingMode,
		}, off, now) {
			continue
		}
		targets = append(targets, entry.OrderID)
	}
	if len(targets) == 0 {
		return
	}
	b.spawnTracked(10*time.Second, func(ctx context.Context) { //nolint:contextcheck // external non-ctx dependency
		for _, orderID := range targets {
			if _, err := rc.SignalStandingOrderOfferAsync(ctx, orderID, off); err != nil {
				log.Printf("market: signal standing order %s with offer %s: %v", orderID, off.OfferID, err)
			}
		}
	})
}
