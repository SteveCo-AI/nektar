package market

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"strings"
	"sync"
	"time"

	"github.com/lightwebinc/bcommon/guard"

	"github.com/kryptokrates/nektar/internal/bstack"
	"github.com/kryptokrates/nektar/internal/contracts"
	"github.com/kryptokrates/nektar/internal/core"
	"github.com/kryptokrates/nektar/internal/discovery"
	"github.com/kryptokrates/nektar/internal/memory"
	"github.com/kryptokrates/nektar/internal/store"
)

// verifySaleDelivery is the single zero-trust buyer verification path shared by the durable
// BuyerDeal workflow and local Broker.Want: decodes SaleOffer, extracts `k` from on-chain
// DisclosureSale.Buy(k) when ContentKeyHex is omitted, fetches offloaded CHIRP ciphertext,
// decrypts & verifies BRC-369 key commitment, and enforces live-network SPV ProofBundle checks
// (including 0-conf carried-ancestry policy + durable proof_upgrade_owed obligation).
type saleDeliveryVerifyInput struct {
	mem            *memory.Service
	disc           *discovery.Service
	pol            *Policy
	dealID         string
	chosen         bstack.OfferAd
	contentKeyHex  string
	claimTxBEEFHex string
	ciphertextHex  string
	proofBundle    *contracts.ProofBundle
}

func verifySaleDelivery(ctx context.Context, in saleDeliveryVerifyInput) ([]byte, string, *contracts.AnchorBatchMemo, string) {
	mem, disc, pol, dealID, chosen := in.mem, in.disc, in.pol, in.dealID, in.chosen
	contentKeyHex := strings.TrimSpace(in.contentKeyHex)
	claimTxBEEFHex := strings.TrimSpace(in.claimTxBEEFHex)
	ciphertextHex := in.ciphertextHex
	proofBundle := in.proofBundle
	if contentKeyHex == "" && claimTxBEEFHex == "" {
		return nil, "", nil, "missing contentKeyHex and claimTxBeefHex in seller claim signal"
	}
	if len(chosen.SaleOffer) == 0 {
		return nil, "", nil, "missing signed BRC-369 SaleOffer in chosen offer"
	}
	var saleOffer contracts.KeyedSaleOffer
	if err := json.Unmarshal(chosen.SaleOffer, &saleOffer); err != nil {
		return nil, "", nil, "decode saleOffer: " + err.Error()
	}
	// Trustless L1 fallback: if ContentKeyHex was omitted/dropped off HTTP, extract `k` directly
	// from the on-chain DisclosureSale.Buy(k) transaction's unlocking script!
	if contentKeyHex == "" && claimTxBEEFHex != "" {
		contentKeyHex = extractRevealedKeyFromClaimBEEFHex(claimTxBEEFHex, saleOffer.Config.HWrapped)
	}
	if contentKeyHex == "" {
		return nil, "", nil, "missing contentKeyHex in seller claim signal (and on-chain extraction failed)"
	}
	if errMsg := populateSaleCiphertextHex(ctx, disc, chosen, &saleOffer, ciphertextHex); errMsg != "" {
		return nil, "", nil, errMsg
	}
	if zkErr := verifyDeliveryZKBindings(chosen, &saleOffer, proofBundle); zkErr != "" {
		return nil, "", nil, zkErr
	}
	keyBytes, kErr := hex.DecodeString(contentKeyHex)
	if kErr != nil || len(keyBytes) != 32 {
		core.ZeroBytes(keyBytes)
		return nil, "", nil, "seller returned invalid 32-byte content key"
	}
	defer core.ZeroBytes(keyBytes)
	plaintext, pErr := contracts.ClaimKeyedSale(&saleOffer, keyBytes)
	if pErr != nil {
		return nil, "", nil, "BRC-369 key verification failed: " + pErr.Error()
	}
	anchorMemo, spvErr := verifySaleDeliverySPV(ctx, mem, pol, dealID, chosen, proofBundle)
	if spvErr != "" {
		return nil, "", nil, spvErr
	}
	return plaintext, contentKeyHex, anchorMemo, ""
}

func extractRevealedKeyFromClaimBEEFHex(claimTxBEEFHex, hWrapped string) string {
	rawClaim, dErr := hex.DecodeString(claimTxBEEFHex)
	if dErr != nil {
		return ""
	}
	_, claimTx, _, pErr := guard.ParseBEEF(rawClaim, guard.DefaultBound)
	if pErr != nil || claimTx == nil {
		return ""
	}
	extracted, eErr := contracts.ExtractRevealedKeyFromBuyTx(claimTx, 0, hWrapped)
	if eErr != nil {
		return ""
	}
	return hex.EncodeToString(extracted)
}

func populateSaleCiphertextHex(ctx context.Context, disc *discovery.Service, chosen bstack.OfferAd, saleOffer *contracts.KeyedSaleOffer, ciphertextHex string) string {
	if saleOffer.CiphertextHex != "" {
		return ""
	}
	if ciphertextHex != "" {
		saleOffer.CiphertextHex = ciphertextHex
		return ""
	}
	if chosen.ChirpURL == "" || disc == nil {
		return ""
	}
	var candidates []string
	if chosen.SellerURL != "" {
		candidates = append(candidates, chosen.SellerURL)
	}
	for _, p := range disc.Peers() {
		if strings.EqualFold(p.Pub, chosen.Pub) {
			candidates = append(candidates, p.Hosts...)
			break
		}
	}
	candidates = append(candidates, disc.ConfiguredBstoreProviders()...)
	candidates = append(candidates, disc.ActiveHosts()...) //nolint:contextcheck // external non-ctx dependency
	ct, cErr := disc.FetchRemoteChirpMulti(ctx, candidates, chosen.ChirpURL)
	if cErr != nil {
		return "remote CHIRP verification failed: " + cErr.Error()
	}
	saleOffer.CiphertextHex = hex.EncodeToString(ct)
	return ""
}

func verifySaleDeliverySPV(
	ctx context.Context,
	mem *memory.Service,
	pol *Policy,
	dealID string,
	chosen bstack.OfferAd,
	proofBundle *contracts.ProofBundle,
) (*contracts.AnchorBatchMemo, string) {
	isLive := mem != nil && mem.Chain() != nil && mem.Chain().Network() != "memory"
	if proofBundle == nil {
		if isLive {
			return nil, "missing SPV ProofBundle from seller"
		}
		return nil, ""
	}
	if !strings.EqualFold(proofBundle.Leaf, chosen.Leaf) {
		return nil, "seller SPV ProofBundle leaf mismatches signed offer leaf"
	}
	vr, anchorMemo := runSaleProofBundleCheck(ctx, mem, *proofBundle, isLive)
	zeroConfAnchorOK := isZeroConfAnchorAllowed(vr, pol, chosen.PriceSats)
	if !vr.OK && !zeroConfAnchorOK {
		return nil, fmt.Sprintf("seller SPV ProofBundle invalid (%s: %s)", vr.Reason, vr.Detail)
	}
	if !vr.Settled {
		if zeroConfAnchorOK {
			if mem != nil && mem.DB() != nil {
				if rErr := RecordProofUpgradeOwed(mem.DB(), dealID, "buyer", chosen.Pub, proofBundle.Anchor.TxID, chosen.PriceSats); rErr != nil { //nolint:contextcheck // external non-ctx dependency
					return nil, "record proof_upgrade_owed obligation failed: " + rErr.Error()
				}
			}
		} else if isLive {
			return nil, "seller SPV ProofBundle is not settled in a mined block"
		}
	}
	return anchorMemo, ""
}

func runSaleProofBundleCheck(ctx context.Context, mem *memory.Service, pb contracts.ProofBundle, isLive bool) (contracts.VerifyResult, *contracts.AnchorBatchMemo) {
	if isLive {
		return contracts.VerifyFragmentWithMemo(ctx, pb, mem.Chain().Tracker(), mem.Chain().SettleDepth(), nil)
	}
	vr, anchorMemo := contracts.VerifyFragmentWithMemo(ctx, pb, mem.Chain().Tracker(), 1, nil)
	if !vr.OK && vr.Reason == "BEEFInvalid" && strings.Contains(vr.Detail, "BUMP root not valid in header chain") {
		return contracts.VerifyFragmentStructural(pb), nil //nolint:contextcheck // external non-ctx dependency
	}
	return vr, anchorMemo
}

func isZeroConfAnchorAllowed(vr contracts.VerifyResult, pol *Policy, priceSats uint64) bool {
	if vr.OK || !vr.AncestryVerified || pol == nil {
		return false
	}
	if vr.Reason != "Unsettled" && vr.Reason != "InsufficientDepth" {
		return false
	}
	zeroConfMax, _, _ := pol.ZeroConfLimits()
	return zeroConfMax > 0 && priceSats <= zeroConfMax
}

// CollectOffersForWant publishes a signed WantAd across active hubs and collects cryptographically verified OfferAds.
// Called by both the BuyerDeal workflow activity and direct local unit tests.
func (b *Broker) CollectOffersForWant(ctx context.Context, want bstack.WantAd, collectTimeout time.Duration) ([]bstack.OfferAd, int64, error) {
	if warmOffers, warmFirstMs := b.TryWarmDirectQuotes(ctx, want); len(warmOffers) > 0 {
		return warmOffers, warmFirstMs, nil
	}
	hosts := b.disc.ActiveHosts() //nolint:contextcheck // external non-ctx dependency
	if len(hosts) == 0 {
		return nil, 0, errors.New("market: no active hub hosts configured (join a hub first)")
	}
	wantID := want.WantID
	inbox := make(chan bstack.OfferAd, 32)
	trackedDoms := make([]string, 0, len(want.Domains))
	for _, d := range want.Domains {
		if dl := strings.ToLower(strings.TrimSpace(d)); dl != "" {
			trackedDoms = append(trackedDoms, dl)
		}
	}
	if len(trackedDoms) == 0 {
		trackedDoms = []string{"general"}
	}
	const wantStickyTTLSeconds = 60
	const maxStickyWantDomains = 32
	nowSec := time.Now().Unix()
	b.mu.Lock()
	b.offerInbox[wantID] = inbox
	if b.wantDomains == nil {
		b.wantDomains = make(map[string]int)
	}
	if b.wantDomainStickyUntil == nil {
		b.wantDomainStickyUntil = make(map[string]int64)
	}
	for sd, exp := range b.wantDomainStickyUntil {
		if exp <= nowSec {
			delete(b.wantDomainStickyUntil, sd)
		}
	}
	for _, dl := range trackedDoms {
		b.wantDomains[dl]++
		if len(b.wantDomainStickyUntil) < maxStickyWantDomains || b.wantDomainStickyUntil[dl] > 0 {
			b.wantDomainStickyUntil[dl] = nowSec + wantStickyTTLSeconds
		}
	}
	b.mu.Unlock()
	defer func() {
		b.mu.Lock()
		delete(b.offerInbox, wantID)
		for _, dl := range trackedDoms {
			b.wantDomains[dl]--
			if b.wantDomains[dl] <= 0 {
				delete(b.wantDomains, dl)
			}
		}
		b.mu.Unlock()
	}()

	// Subscribe buyer to the target static shard lane(s) BEFORE publishing WantAd so fast (< 5ms)
	// Seller OfferAds never slip into an SSE reconnection window; skip ReconnectStreams/WaitConnected
	// completely when the active SSE stream already covers the owning lane(s).
	if !b.allWantLanesCoveredLive(want.Net, trackedDoms) {
		b.ReconnectStreams()
		b.WaitConnected(ctx, 1, 250*time.Millisecond)
	}

	sig, err := bstack.SignArtifactWithSigner(b.engine.signer, want)
	if err != nil {
		return nil, 0, err
	}
	wantPayload, err := bstack.NewWantPayload(bstack.SignedWant{Want: want, Sig: sig})
	if err != nil {
		return nil, 0, err
	}
	startTime := time.Now()
	topics := topicsForMarketAd(want.Net, want.Domains, want.OntologyID)
	submitted, subErr := b.disc.BuildAndSubmitMarketAd(ctx, b.engine.signer, wantPayload, hosts, topics)
	if submitted == 0 {
		if subErr != nil {
			return nil, 0, fmt.Errorf("failed to submit WantAd to any active hub: %w", subErr)
		}
		return nil, 0, errors.New("failed to submit WantAd to any active hub")
	}

	timeout := collectTimeout
	if timeout <= 0 {
		timeout = b.cfg.CollectTimeout
	}
	return b.awaitCollectedOffers(ctx, hosts, wantID, want.Domains, inbox, startTime, timeout)
}

func (b *Broker) awaitCollectedOffers(
	ctx context.Context,
	hosts []string,
	wantID string,
	wantDomains []string,
	inbox <-chan bstack.OfferAd,
	startTime time.Time,
	timeout time.Duration,
) ([]bstack.OfferAd, int64, error) {
	timer := time.NewTimer(timeout)
	defer timer.Stop()
	lookupInterval := 100 * time.Millisecond
	maxLookupInterval := 250 * time.Millisecond
	if b.mem != nil && b.mem.Chain() != nil && b.mem.Chain().Network() == "memory" {
		lookupInterval = 60 * time.Millisecond
		maxLookupInterval = 120 * time.Millisecond
	}
	lookupTick := time.NewTimer(lookupInterval)
	defer lookupTick.Stop()

	seenOffers := make(map[string]bstack.OfferAd)
	var firstOfferMs int64
	hasExactDomainOffer := false
	collectOffers := func(o bstack.OfferAd) {
		if !b.isValidOfferForWant(o, wantID, seenOffers) {
			return
		}
		if firstOfferMs == 0 {
			firstOfferMs = max(time.Since(startTime).Milliseconds(), 1)
		}
		if HasExactUserDomainOverlap(wantDomains, o.Domains) {
			hasExactDomainOffer = true
		}
		seenOffers[o.OfferID] = o
	}

	var graceTimer *time.Timer
	var graceCh <-chan time.Time
	armGrace := func(d time.Duration) {
		if len(seenOffers) > 0 && graceTimer == nil {
			graceTimer = time.NewTimer(d)
			graceCh = graceTimer.C
		}
	}

collectLoop:
	for {
		select {
		case <-ctx.Done():
			break collectLoop
		case o := <-inbox:
			collectOffers(o)
			if len(seenOffers) > 0 && graceTimer == nil && hasExactDomainOffer && b.shouldStopCollectingImmediately() {
				break collectLoop
			}
			armGrace(b.cfg.GraceTimeout)
		case <-lookupTick.C:
			for _, o := range b.lookupOffers(ctx, hosts, wantID) {
				collectOffers(o)
			}
			if len(seenOffers) == 0 {
				if lookupInterval < maxLookupInterval {
					lookupInterval = min(lookupInterval+50*time.Millisecond, maxLookupInterval)
				}
				lookupTick.Reset(lookupInterval)
			} else if !hasExactDomainOffer {
				// Only cluster-expanded offers have arrived so far: wait the full GraceTimeout
				// and keep polling lookupTick so exact-domain sellers are never cut off early.
				fallbackGrace := max(b.cfg.GraceTimeout, 500*time.Millisecond)
				armGrace(fallbackGrace)
				lookupTick.Reset(lookupInterval)
			} else {
				if graceTimer == nil && b.shouldStopCollectingImmediately() {
					break collectLoop
				}
				postLookupGrace := b.cfg.GraceTimeout
				if postLookupGrace <= 0 {
					postLookupGrace = 100 * time.Millisecond
				}
				armGrace(postLookupGrace)
				lookupTick.Reset(lookupInterval)
			}
		case <-graceCh:
			if !hasExactDomainOffer || b.sseConnected.Load() == 0 {
				for _, o := range b.lookupOffers(ctx, hosts, wantID) {
					collectOffers(o)
				}
			}
			break collectLoop
		case <-timer.C:
			for _, o := range b.lookupOffers(ctx, hosts, wantID) {
				collectOffers(o)
			}
			break collectLoop
		}
	}
	if graceTimer != nil {
		graceTimer.Stop()
	}

	offers := make([]bstack.OfferAd, 0, len(seenOffers))
	sellerPubs := make([]string, 0, len(seenOffers))
	for _, o := range seenOffers {
		offers = append(offers, o)
		b.RecordWarmSeller(o)
		if o.Pub != "" {
			sellerPubs = append(sellerPubs, o.Pub)
		}
	}
	if len(sellerPubs) > 0 {
		b.SyncAttestationsForSubjects(ctx, hosts, sellerPubs)
	}
	return offers, firstOfferMs, nil
}

func (b *Broker) isValidOfferForWant(o bstack.OfferAd, wantID string, seenOffers map[string]bstack.OfferAd) bool {
	if o.WantID != wantID {
		return false
	}
	if _, dup := seenOffers[o.OfferID]; dup {
		return false
	}
	var so contracts.KeyedSaleOffer
	if err := json.Unmarshal(o.SaleOffer, &so); err != nil {
		return false
	}
	if err := contracts.VerifySaleOffer(&so, b.PubHex(), o.Leaf); err != nil {
		return false
	}
	return strings.EqualFold(so.SellerPub, o.Pub) && so.Config.Price == o.PriceSats && strings.EqualFold(so.KeyCommitment, o.KeyCommitHex)
}

func (b *Broker) shouldStopCollectingImmediately() bool {
	return b.cfg.GraceTimeout <= 0
}

// ApproveAndExecute settles a pending operator approval with atomic SQLite CAS and signals the
// suspended BuyerDealWorkflow on its durable go-workflows SignalChannel.
func (b *Broker) ApproveAndExecute(ctx context.Context, approvalID string, approve bool) (store.ApprovalRecord, *store.DealRecord, error) {
	existing, err := b.mem.DB().GetApproval(approvalID) //nolint:contextcheck // external non-ctx dependency
	if err != nil {
		return store.ApprovalRecord{}, nil, err
	}
	if existing.AwakeableID != "" {
		return b.approveAwakeableDeal(ctx, existing, approvalID, approve)
	}
	appr, dErr := b.mem.DB().DecideApproval(approvalID, approve) //nolint:contextcheck // external non-ctx dependency
	if dErr != nil {
		return store.ApprovalRecord{}, nil, dErr
	}
	if !approve {
		return appr, nil, nil
	}
	origDeal, gErr := b.mem.DB().GetDeal(appr.DealID) //nolint:contextcheck // external non-ctx dependency
	if gErr != nil {
		return appr, nil, fmt.Errorf("market: load approval deal %s: %w", appr.DealID, gErr)
	}
	var want bstack.WantAd
	if err := json.Unmarshal(origDeal.WantJSON, &want); err != nil {
		return appr, nil, fmt.Errorf("market: decode approval want payload: %w", err)
	}
	deal, wErr := b.Want(ctx, WantRequest{
		Domains:            want.Domains,
		Question:           want.Query,
		MaxSats:            want.MaxSats,
		ApprovedOverrideID: appr.ID,
	})
	return appr, deal, wErr
}

func (b *Broker) approveAwakeableDeal(ctx context.Context, existing store.ApprovalRecord, approvalID string, approve bool) (store.ApprovalRecord, *store.DealRecord, error) {
	if existing.Status != "pending" && existing.Status != "approved" {
		return existing, nil, store.ErrApprovalNotPending
	}
	if existing.ExpiresAt <= time.Now().Unix() {
		return existing, nil, store.ErrApprovalNotPending
	}
	wc, wErr := b.EnsureWorkflowClient() //nolint:contextcheck // external non-ctx dependency
	if wErr != nil {
		return existing, nil, wErr
	}
	dec := ApprovalDecision{Approved: approve, DecidedBy: "operator"}
	if !approve {
		dec.Reason = "denied by operator"
	}
	if rErr := wc.ResolveApproval(ctx, existing.AwakeableID, dec); rErr != nil {
		return existing, nil, rErr
	}
	appr, mErr := b.mem.DB().MarkApprovalResolvedAwakeable(approvalID, approve) //nolint:contextcheck // external non-ctx dependency
	if mErr != nil {
		appr = existing
		if approve {
			appr.Status = "consumed"
		} else {
			appr.Status = "denied"
		}
	}
	aCtx, cancel := context.WithTimeout(ctx, 2*time.Minute)
	defer cancel()
	if st, aErr := wc.AttachBuyerDeal(aCtx, appr.DealID); aErr == nil && st != nil {
		if deal, dErr := b.mem.DB().GetDeal(appr.DealID); dErr == nil { //nolint:contextcheck // external non-ctx dependency
			return appr, &deal, nil
		}
		return appr, &store.DealRecord{
			DealID:        appr.DealID,
			Role:          "buyer",
			Status:        st.Status,
			Shard:         st.Shard,
			PaymentTxID:   st.PaymentTxID,
			DeliveredText: st.DeliveredTxt,
			Error:         st.Error,
		}, nil
	}
	if deal, dErr := b.mem.DB().GetDeal(appr.DealID); dErr == nil { //nolint:contextcheck // external non-ctx dependency
		return appr, &deal, nil
	}
	return appr, nil, nil
}

func (b *Broker) lookupOffers(ctx context.Context, hosts []string, wantID string) []bstack.OfferAd {
	if len(hosts) == 0 {
		return nil
	}
	qBytes, _ := json.Marshal(map[string]any{
		"service": bstack.LookupService,
		"query":   bstack.MarketQuery{Kind: bstack.KindOffer, WantID: wantID, Limit: 50},
	})
	myNet := b.mem.Chain().Network()
	myPub := b.PubHex()
	if len(hosts) == 1 {
		nowMs := time.Now().UnixMilli()
		maxExpMs := nowMs + bstack.MaxLifetime.Milliseconds() + 60_000
		var out []bstack.OfferAd
		for _, ev := range b.fetchHubLookupEvents(ctx, hosts[0], qBytes) {
			if off, ok := b.decodeVerifiedOfferEvent(ctx, ev, myNet, myPub, nowMs, maxExpMs); ok {
				out = append(out, off)
			}
		}
		return out
	}
	var (
		mu  sync.Mutex
		wg  sync.WaitGroup
		out []bstack.OfferAd
	)
	for _, h := range hosts {
		wg.Add(1)
		go func(hubURL string) {
			defer wg.Done()
			nowMs := time.Now().UnixMilli()
			maxExpMs := nowMs + bstack.MaxLifetime.Milliseconds() + 60_000
			var local []bstack.OfferAd
			for _, ev := range b.fetchHubLookupEvents(ctx, hubURL, qBytes) {
				if off, ok := b.decodeVerifiedOfferEvent(ctx, ev, myNet, myPub, nowMs, maxExpMs); ok {
					local = append(local, off)
				}
			}
			if len(local) > 0 {
				mu.Lock()
				out = append(out, local...)
				mu.Unlock()
			}
		}(h)
	}
	wg.Wait()
	return out
}

func (b *Broker) decodeVerifiedOfferEvent(ctx context.Context, ev bstack.MarketEvent, myNet, myPub string, nowMs, maxExpMs int64) (bstack.OfferAd, bool) {
	payload, ok, transportErr := b.verifyMarketEventBEEF(ctx, ev)
	if !ok && transportErr && ctx.Err() == nil {
		b.offerVerifyTransportDrops.Add(1)
		// Transient header-witness outage (e.g. HTTP 429): retry once after a short backoff
		// instead of silently dropping a valid seller offer.
		timer := time.NewTimer(300 * time.Millisecond)
		select {
		case <-ctx.Done():
			timer.Stop()
			return bstack.OfferAd{}, false
		case <-timer.C:
		}
		payload, ok, transportErr = b.verifyMarketEventBEEF(ctx, ev)
		if !ok && transportErr {
			log.Printf("market: offer carrier %s dropped after transient witness transport error (retries exhausted)", ev.TxID)
		}
	}
	if !ok || payload.Kind != bstack.KindOffer {
		return bstack.OfferAd{}, false
	}
	so, decErr := bstack.DecodeOfferPayload(payload.Body)
	if decErr != nil || so.Offer.Net != myNet || so.Offer.Exp <= nowMs || so.Offer.Exp > maxExpMs {
		return bstack.OfferAd{}, false
	}
	if leafRaw, lErr := hex.DecodeString(strings.TrimSpace(so.Offer.Leaf)); lErr != nil || len(leafRaw) != 32 {
		return bstack.OfferAd{}, false
	}
	if so.Offer.BuyerPub != "" && so.Offer.BuyerPub != myPub {
		return bstack.OfferAd{}, false
	}
	if bstack.VerifyArtifactRaw(so.Offer.Pub, so.Sig, so.Offer.DomainTag(), so.RawCBOR) != nil {
		return bstack.OfferAd{}, false
	}
	if b.mem != nil && b.mem.DB() != nil && so.Offer.OfferID != "" && so.Sig != "" {
		_ = b.mem.DB().SetKV("offer_sig:"+so.Offer.OfferID, so.Sig) //nolint:contextcheck // KV has no ctx
	}
	return so.Offer, true
}

// LookupOffersSingleHost queries a single hub's /lookup endpoint for wantID and cryptographically verifies
// each returned OfferAd and its embedded BRC-369 SaleOffer. Invoked concurrently as workflow activities.
func (b *Broker) LookupOffersSingleHost(ctx context.Context, host, wantID, buyerPub string) []bstack.OfferAd {
	raw := b.lookupOffers(ctx, []string{host}, wantID)
	if len(raw) == 0 {
		return nil
	}
	if buyerPub == "" {
		buyerPub = b.PubHex()
	}
	out := make([]bstack.OfferAd, 0, len(raw))
	for _, o := range raw {
		if o.WantID != wantID {
			continue
		}
		var so contracts.KeyedSaleOffer
		if err := json.Unmarshal(o.SaleOffer, &so); err != nil {
			continue
		}
		if err := contracts.VerifySaleOffer(&so, buyerPub, o.Leaf); err != nil {
			continue
		}
		if !strings.EqualFold(so.SellerPub, o.Pub) || so.Config.Price != o.PriceSats || !strings.EqualFold(so.KeyCommitment, o.KeyCommitHex) {
			continue
		}
		out = append(out, o)
	}
	return out
}
