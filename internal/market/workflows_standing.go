package market

import (
	"context"
	"fmt"
	"log"
	"strings"
	"time"

	"github.com/kryptokrates/nektar/internal/bstack"
	"github.com/kryptokrates/nektar/internal/nmu"
	"github.com/kryptokrates/nektar/internal/policy"
	"github.com/kryptokrates/nektar/internal/reputation"
	"github.com/kryptokrates/nektar/internal/store"
)

const maxCarriedSeenOffers = 512

type standingOrderParams struct {
	ttl         time.Duration
	maxFills    int
	maxAttempts int
}

func normalizeStandingOrderParams(in StandingOrderInput) standingOrderParams {
	ttl := in.TTL
	if ttl <= 0 && in.TTLSeconds > 0 {
		ttl = time.Duration(in.TTLSeconds) * time.Second
	}
	if ttl <= 0 {
		ttl = 24 * time.Hour
	}
	if ttl > 30*24*time.Hour {
		ttl = 30 * 24 * time.Hour
	}
	maxFills := in.MaxFills
	if maxFills <= 0 {
		maxFills = 1
	}
	if maxFills > 50 {
		maxFills = 50
	}
	maxAttempts := in.MaxAttempts
	if maxAttempts <= 0 {
		maxAttempts = 16
	}
	if maxAttempts < maxFills {
		maxAttempts = maxFills * 4
	}
	return standingOrderParams{ttl: ttl, maxFills: maxFills, maxAttempts: maxAttempts}
}

type standingOrderRuntime struct {
	eng             *Engine
	acts            *workflowActivities
	orderID         string
	in              StandingOrderInput
	params          standingOrderParams
	st              StandingOrderState
	seenOffers      map[string]bool
	seenOrder       []string
	stateDirty      bool
	announcePending bool
	announceRetries int
}

func (e *Engine) prepareStandingOrderRuntime(ctx context.Context, orderID, invID string, in StandingOrderInput) (*standingOrderRuntime, error) {
	acts := &workflowActivities{eng: e}
	params := normalizeStandingOrderParams(in)
	rt := &standingOrderRuntime{
		eng:        e,
		acts:       acts,
		orderID:    orderID,
		in:         in,
		params:     params,
		seenOffers: make(map[string]bool, len(in.SeenOfferIDs)),
		stateDirty: in.ResumeState != nil,
	}
	if in.ResumeState != nil {
		rt.st = *in.ResumeState
		rt.st.OrderID = orderID
		rt.st.InvocationID = invID
		if rt.st.MaxFills <= 0 {
			rt.st.MaxFills = params.maxFills
		}
		for _, id := range append(append([]string(nil), rt.st.SeenOfferIDs...), in.SeenOfferIDs...) {
			if id != "" && !rt.seenOffers[id] {
				rt.seenOffers[id] = true
				rt.seenOrder = append(rt.seenOrder, id)
			}
		}
		rt.st.SeenOfferIDs = append([]string(nil), rt.seenOrder...)
		if _, err := acts.StandingOrderRegisterAndAnnounce(ctx, rt.st); err != nil {
			rt.announcePending = true
			log.Printf("market: standing order resume announce %s (will retry with backoff): %v", orderID, err)
		}
		return rt, nil
	}

	initNow := time.Now().Unix()
	doms := make([]string, 0, len(in.Domains))
	for _, d := range in.Domains {
		if s := strings.ToLower(strings.TrimSpace(d)); s != "" {
			doms = append(doms, s)
		}
	}
	if len(doms) == 0 {
		doms = []string{"ops"}
	}
	initCfg, err := acts.StandingOrderInit(ctx, in)
	if err != nil {
		return nil, err
	}
	rt.st = StandingOrderState{
		OrderID:                orderID,
		InvocationID:           invID,
		WaitingSeq:             1,
		Status:                 "watching",
		Domains:                doms,
		Query:                  strings.TrimSpace(in.Query),
		OntologyID:             strings.ToLower(strings.TrimSpace(in.OntologyID)),
		AllowBridge:            in.AllowBridge,
		RequireTrustedOrBonded: initCfg.RequireTrust,
		AllowUntrusted:         in.AllowUntrusted,
		MaxSats:                initCfg.MaxSats,
		MaxTotalSats:           in.MaxTotalSats,
		MinSettledDeals:        in.MinSettledDeals,
		MinSettledVolumeSats:   in.MinSettledVolumeSats,
		CedarPolicy:            strings.TrimSpace(in.CedarPolicy),
		MinGrade:               string(nmu.NormalizeGrade(in.MinGrade)),
		MaxSatsPer1kUnits:      in.MaxSatsPer1kUnits,
		FreshnessClass:         string(nmu.NormalizeFreshness(in.FreshnessClass)),
		RequiredRights:         string(nmu.NormalizeRights(in.RequiredRights)),
		PricingMode:            string(nmu.NormalizePricingMode(in.PricingMode)),
		TargetShard:            strings.TrimSpace(in.TargetShard),
		AgentID:                strings.TrimSpace(in.AgentID),
		ExpiresAtUnix:          initNow + int64(params.ttl.Seconds()),
		MaxFills:               params.maxFills,
		CreatedAt:              initNow,
		UpdatedAt:              initNow,
	}
	if _, err := acts.StandingOrderRegisterAndAnnounce(ctx, rt.st); err != nil {
		rt.announcePending = true
		log.Printf("market: standing order register/announce %s (will retry with backoff): %v", orderID, err)
	}
	return rt, nil
}

func (rt *standingOrderRuntime) announceRetryBackoff() time.Duration {
	switch rt.announceRetries {
	case 0:
		return 2 * time.Second
	case 1:
		return 5 * time.Second
	case 2:
		return 15 * time.Second
	case 3:
		return 30 * time.Second
	default:
		return 2 * time.Minute
	}
}

func (rt *standingOrderRuntime) run(ctx context.Context, wakeCh <-chan struct{}) (StandingOrderState, error) {
	for rt.st.Status == "watching" || rt.st.Status == "paused" {
		nowUnix := time.Now().Unix()
		if nowUnix >= rt.st.ExpiresAtUnix {
			rt.st.Status = "expired"
			rt.st.UpdatedAt = nowUnix
			break
		}

		batch, pErr := rt.eng.peekStandingOrderEvents(rt.orderID, rt.st.LastProcessedSeq)
		if pErr != nil {
			log.Printf("market: standing order peek inbox %s: %v", rt.orderID, pErr)
		}
		if len(batch) > 0 {
			var ackSeq int64
			for _, ev := range batch {
				nowUnix = time.Now().Unix()
				if ev.Seq > rt.st.LastProcessedSeq {
					rt.st.LastProcessedSeq = ev.Seq
				} else {
					rt.st.LastProcessedSeq++
				}
				rt.st.WaitingSeq = int(rt.st.LastProcessedSeq + 1)

				done, retErr := rt.handleStandingEvent(ctx, ev, nowUnix)
				if retErr != nil {
					return rt.st, retErr
				}
				ackSeq = rt.st.LastProcessedSeq
				if done {
					return rt.st, nil
				}
				if rt.st.Status != "watching" && rt.st.Status != "paused" {
					break
				}
			}
			// Persist durable state BEFORE acking the SQLite inbox so a crash or DB write error
			// never acknowledges away unprocessed state transitions.
			if rt.stateDirty {
				if _, err := rt.acts.StandingOrderSaveState(ctx, rt.st, false); err != nil {
					log.Printf("market: standing order save state %s: %v", rt.orderID, err)
					continue
				}
				rt.stateDirty = false
			}
			if ackSeq > 0 {
				if err := rt.eng.ackStandingOrderEvents(rt.orderID, ackSeq); err != nil {
					log.Printf("market: standing order ack inbox %s up to %d: %v", rt.orderID, ackSeq, err)
				}
			}
			continue
		}

		action := rt.waitStandingWake(ctx, wakeCh, nowUnix)
		switch action {
		case "ctx_done":
			return rt.st, ctx.Err()
		case "continue":
			continue
		case "break":
			goto finish
		}
	}

finish:
	if _, err := rt.acts.StandingOrderSaveState(ctx, rt.st, true); err != nil {
		return rt.st, err
	}
	return rt.st, nil
}

func (rt *standingOrderRuntime) waitStandingWake(
	ctx context.Context,
	wakeCh <-chan struct{},
	nowUnix int64,
) string {
	if rt.stateDirty {
		if _, err := rt.acts.StandingOrderSaveState(ctx, rt.st, false); err != nil {
			log.Printf("market: standing order save state %s: %v", rt.orderID, err)
		} else {
			rt.stateDirty = false
		}
	}

	remaining := time.Duration(rt.st.ExpiresAtUnix-nowUnix) * time.Second
	if remaining <= 0 {
		remaining = time.Second
	}
	waitSlice := remaining
	isRefreshWake := false
	if rt.st.Status == "watching" {
		if rt.announcePending {
			backoff := rt.announceRetryBackoff()
			if backoff < waitSlice {
				waitSlice = backoff
				isRefreshWake = true
			}
		} else if waitSlice > 20*time.Minute {
			waitSlice = 20 * time.Minute
			isRefreshWake = true
		}
	}
	timer := time.NewTimer(waitSlice)
	defer timer.Stop()

	select {
	case <-ctx.Done():
		return "ctx_done"
	case _, ok := <-wakeCh:
		if !ok {
			return "ctx_done"
		}
		return "continue"
	case <-timer.C:
		nowAfter := time.Now().Unix()
		if isRefreshWake && nowAfter < rt.st.ExpiresAtUnix && rt.st.Status == "watching" {
			rt.st.UpdatedAt = nowAfter
			if _, err := rt.acts.StandingOrderRegisterAndAnnounce(ctx, rt.st); err != nil {
				rt.announcePending = true
				rt.announceRetries++
				log.Printf("market: standing order refresh announce %s (retry %d): %v", rt.orderID, rt.announceRetries, err)
			} else {
				rt.announcePending = false
				rt.announceRetries = 0
			}
			return "continue"
		}
		rt.st.Status = "expired"
		rt.st.UpdatedAt = nowAfter
		return "break"
	}
}

func (rt *standingOrderRuntime) handleStandingEvent(ctx context.Context, ev standingOrderEvent, nowUnix int64) (bool, error) {
	switch ev.Kind {
	case "cancel":
		rt.st.Status = "cancelled"
		rt.st.Error = strings.TrimSpace(ev.Reason)
		rt.st.UpdatedAt = nowUnix
		if _, err := rt.acts.StandingOrderSaveState(ctx, rt.st, true); err != nil {
			return false, err
		}
		return true, nil
	case "steer":
		if ev.Steer != nil {
			rt.mutateStandingSteer(ev.Steer)
		}
		rt.st.UpdatedAt = nowUnix
		if _, err := rt.acts.StandingOrderSaveState(ctx, rt.st, false); err != nil {
			log.Printf("market: standing order steer save %s: %v", rt.orderID, err)
		}
	case "offer":
		rt.handleStandingOfferEvent(ctx, ev.Offer, nowUnix)
	}
	return false, nil
}

func (rt *standingOrderRuntime) mutateStandingSteer(steer *SteerStandingOrderInput) {
	if steer.MaxSats != nil && *steer.MaxSats > 0 {
		rt.st.MaxSats = *steer.MaxSats
	}
	if steer.Paused != nil {
		if *steer.Paused {
			rt.st.Status = "paused"
		} else if rt.st.Status == "paused" {
			rt.st.Status = "watching"
		}
	}
	if steer.ExtendSeconds > 0 {
		rt.st.ExpiresAtUnix += steer.ExtendSeconds
	}
}

func (rt *standingOrderRuntime) handleStandingOfferEvent(ctx context.Context, offerPtr *bstack.OfferAd, nowUnix int64) {
	if offerPtr == nil || rt.st.Status != "watching" {
		rt.st.UpdatedAt = nowUnix
		rt.stateDirty = true
		return
	}
	off := *offerPtr
	if off.OfferID != "" {
		if rt.seenOffers[off.OfferID] {
			return
		}
		rt.seenOffers[off.OfferID] = true
		rt.seenOrder = append(rt.seenOrder, off.OfferID)
		if len(rt.seenOrder) > maxCarriedSeenOffers {
			drop := rt.seenOrder[0]
			rt.seenOrder = rt.seenOrder[1:]
			delete(rt.seenOffers, drop)
		}
		rt.st.SeenOfferIDs = append([]string(nil), rt.seenOrder...)
	}
	rt.st.OffersSeen++
	if !rt.offerMatchesStandingFilters(off, nowUnix) {
		rt.st.UpdatedAt = nowUnix
		rt.stateDirty = true
		return
	}
	evalOK, eErr := rt.acts.StandingOrderEvalOffer(ctx, rt.st, off)
	if eErr != nil || !evalOK.Accepted {
		rt.st.UpdatedAt = nowUnix
		rt.stateDirty = true
		return
	}
	rt.stateDirty = false
	if rt.st.Attempts >= rt.params.maxAttempts {
		rt.st.Status = "expired"
		rt.st.Error = fmt.Sprintf("standing order reached max attempts (%d)", rt.params.maxAttempts)
		rt.st.UpdatedAt = nowUnix
		return
	}
	rt.executeStandingOfferFill(ctx, off, evalOK.BuyerPub, nowUnix)
}

func (rt *standingOrderRuntime) offerMatchesStandingFilters(off bstack.OfferAd, nowUnix int64) bool {
	if rt.st.MaxSats > 0 && off.PriceSats > rt.st.MaxSats {
		return false
	}
	if rt.st.MaxTotalSats > 0 && rt.st.SpentSats+off.PriceSats > rt.st.MaxTotalSats {
		return false
	}
	if !standingOrderDomainMatches(rt.st.Domains, off.Domains) {
		return false
	}
	return standingOrderNMUMatches(standingNMUFilter{
		MinGrade:       rt.st.MinGrade,
		MaxSatsPer1k:   rt.st.MaxSatsPer1kUnits,
		FreshnessClass: rt.st.FreshnessClass,
		RequiredRights: rt.st.RequiredRights,
		PricingMode:    rt.st.PricingMode,
	}, off, nowUnix)
}

func (rt *standingOrderRuntime) executeStandingOfferFill(ctx context.Context, off bstack.OfferAd, buyerPub string, nowUnix int64) {
	rt.st.Attempts++
	dealID := fmt.Sprintf("so-%s-%d", rt.orderID, rt.st.Attempts)
	rt.st.Status = "matching"
	rt.st.LastDealID = dealID
	rt.st.Error = ""
	rt.st.UpdatedAt = nowUnix
	if _, err := rt.acts.StandingOrderSaveState(ctx, rt.st, false); err != nil {
		log.Printf("market: standing order matching save %s: %v", rt.orderID, err)
	}

	netName := off.Net
	if netName == "" && rt.eng.mem != nil && rt.eng.mem.Chain() != nil {
		netName = rt.eng.mem.Chain().Network()
	}
	wantAd := bstack.WantAd{
		WantID:            dealID,
		Net:               netName,
		Domains:           rt.st.Domains,
		Query:             rt.st.Query,
		OntologyID:        rt.st.OntologyID,
		MaxSats:           rt.st.MaxSats,
		MinGrade:          rt.st.MinGrade,
		MaxSatsPer1kUnits: rt.st.MaxSatsPer1kUnits,
		FreshnessClass:    rt.st.FreshnessClass,
		RequiredRights:    rt.st.RequiredRights,
		PricingMode:       rt.st.PricingMode,
		Pub:               buyerPub,
		RequireZK:         rt.in.RequireZK || rt.in.ZKOnChain,
		ZKOnChain:         rt.in.ZKOnChain,
		ZKMinUnits:        rt.in.ZKMinUnits,
	}
	dealInput := BuyerDealInput{
		Want:            wantAd,
		Offers:          []bstack.OfferAd{off},
		TargetShard:     rt.st.TargetShard,
		WaitTimeout:     rt.in.WaitTimeout,
		ApprovalTimeout: rt.in.ApprovalTimeout,
	}
	var dealRes *DealState
	var dErr error
	if wc := rt.eng.WorkflowClient(); wc != nil {
		if _, sErr := wc.StartBuyerDealAsync(ctx, dealID, dealInput); sErr != nil {
			dErr = sErr
		} else {
			dealRes, dErr = wc.AttachBuyerDeal(ctx, dealID)
		}
	} else {
		dealRes, _, dErr = rt.eng.ExecuteBuyerDealDirect(ctx, dealID, dealInput)
	}

	rt.st.UpdatedAt = time.Now().Unix()
	if dErr == nil && dealRes != nil && dealRes.Status == "settled" {
		rt.st.Fills++
		rt.st.SpentSats += off.PriceSats
		rt.st.PaymentTxID = dealRes.PaymentTxID
		rt.st.DeliveredText = dealRes.DeliveredTxt
		rt.st.TargetShard = dealRes.Shard
		rt.st.Error = ""
		if rt.st.Fills >= rt.st.MaxFills || (rt.st.MaxTotalSats > 0 && rt.st.SpentSats >= rt.st.MaxTotalSats) {
			rt.st.Status = "filled"
			return
		}
		rt.st.Status = "watching"
		if _, err := rt.acts.StandingOrderSaveState(ctx, rt.st, false); err != nil {
			log.Printf("market: standing order post-fill save %s: %v", rt.orderID, err)
		}
		return
	}
	rt.st.Status = "watching"
	if dErr != nil {
		rt.st.Error = dErr.Error()
	} else if dealRes != nil && dealRes.Error != "" {
		rt.st.Error = dealRes.Error
	}
	if _, err := rt.acts.StandingOrderSaveState(ctx, rt.st, false); err != nil {
		log.Printf("market: standing order post-attempt save %s: %v", rt.orderID, err)
	}
}

type standingInitConfig struct {
	RequireTrust bool   `json:"requireTrust"`
	MaxSats      uint64 `json:"maxSats"`
}

type standingOfferEvalResult struct {
	Accepted bool   `json:"accepted"`
	BuyerPub string `json:"buyerPub,omitempty"`
}

func (a *workflowActivities) StandingOrderInit(_ context.Context, in StandingOrderInput) (standingInitConfig, error) {
	e := a.eng
	maxSats := in.MaxSats
	var zcMax uint64
	if e.policy != nil {
		zcMax, _, _ = e.policy.ZeroConfLimits()
	}
	if maxSats == 0 {
		var maxPolicyDeal uint64 = 500
		if e.policy != nil {
			_, mpd, _, _, _, _, _ := e.policy.Snapshot() //nolint:contextcheck // external non-ctx dependency
			if mpd > 0 {
				maxPolicyDeal = mpd
			}
		}
		qTok := uint64(DefaultTokenCounter().CountTokens(in.Query))
		bid := ComputeAutoBidSats(ArbitrageBidInput{
			EstTokensSaved:    DefaultEstimatedReasoningTokens + qTok*10,
			MaxPolicyDealSats: maxPolicyDeal,
			SellerBonded:      true,
		})
		maxSats = bid.MaxBidSats
	}
	reqTrust := in.RequireTrustedOrBonded
	if !in.AllowUntrusted && !in.RequireTrustedOrBonded && e.mem != nil && e.mem.Chain() != nil {
		net := e.mem.Chain().Network()
		if (net == "main" || net == "testnet") && (zcMax == 0 || maxSats > zcMax) {
			reqTrust = true
		}
	}
	return standingInitConfig{RequireTrust: reqTrust, MaxSats: maxSats}, nil
}

func (a *workflowActivities) StandingOrderRegisterAndAnnounce(ctx context.Context, st StandingOrderState) (bool, error) {
	if err := a.eng.saveStandingOrderState(st); err != nil { //nolint:contextcheck // external non-ctx dependency
		return false, err
	}
	if err := a.eng.upsertStandingOrderIndex(st); err != nil { //nolint:contextcheck // external non-ctx dependency
		return false, err
	}
	if br := a.eng.getBroker(); br != nil {
		if err := br.PublishWantForStandingOrderNMU(ctx, st); err != nil {
			return false, err
		}
	}
	return true, nil
}

func (a *workflowActivities) StandingOrderSaveState(_ context.Context, st StandingOrderState, clearInbox bool) (bool, error) {
	if err := a.eng.saveStandingOrderState(st); err != nil { //nolint:contextcheck // external non-ctx dependency
		return false, err
	}
	if err := a.eng.upsertStandingOrderIndex(st); err != nil { //nolint:contextcheck // external non-ctx dependency
		return false, err
	}
	if clearInbox {
		if err := a.eng.clearStandingOrderInbox(st.OrderID); err != nil { //nolint:contextcheck // external non-ctx dependency
			return false, err
		}
	}
	return true, nil
}

func (a *workflowActivities) StandingOrderEvalOffer(ctx context.Context, st StandingOrderState, off bstack.OfferAd) (standingOfferEvalResult, error) {
	e := a.eng
	buyerPub := off.BuyerPub
	if buyerPub == "" && e.mem != nil && e.mem.Chain() != nil {
		buyerPub = e.mem.Chain().IdentityPubHex()
	}
	if st.OntologyID != "" && !standingOrderOntologyMatches(ctx, e.mem, st.OntologyID, st.AllowBridge, off.OntologyID) {
		return standingOfferEvalResult{Accepted: false, BuyerPub: buyerPub}, nil
	}
	if e.mem == nil || e.mem.DB() == nil || off.Pub == "" {
		return standingOfferEvalResult{Accepted: !st.RequireTrustedOrBonded && st.MinSettledDeals == 0 && st.MinSettledVolumeSats == 0, BuyerPub: buyerPub}, nil
	}
	if st.MaxTotalSats > 0 && st.SpentSats+off.PriceSats > st.MaxTotalSats {
		return standingOfferEvalResult{Accepted: false, BuyerPub: buyerPub}, nil
	}
	evalOnt := st.OntologyID
	if evalOnt == "" {
		evalOnt = off.OntologyID
	}
	if br := e.getBroker(); br != nil {
		br.SyncAttestationsForSubjects(ctx, nil, []string{off.Pub})
	}
	// Enforce EigenTrust-backed SPV-settled counterparty & volume predicates (blocking 1-sat Sybil self-rings).
	settledDeals, settledVol := e.countSellerSPVSettledStats(off.Pub, evalOnt)
	if st.MinSettledDeals > 0 || st.MinSettledVolumeSats > 0 {
		if settledDeals < st.MinSettledDeals || settledVol < st.MinSettledVolumeSats {
			return standingOfferEvalResult{Accepted: false, BuyerPub: buyerPub}, nil
		}
	}
	// Optional Cedar policy predicate on standing-order offer admission (with full 6D reputation context).
	if st.CedarPolicy != "" {
		normNet := activeMarketNet(e.mem.Chain())
		normPub := strings.ToLower(strings.TrimSpace(off.Pub))
		var domTrust, accBP, dispBP, eigenBP, failed int64
		if row, rErr := e.mem.DB().GetReputation6DForRole(normNet, normPub, reputation.NormalizeOntologyID(evalOnt), store.RepSubjectSeller); rErr == nil { //nolint:contextcheck // store.DB has no ctx
			domTrust = row.CompositeBP
			accBP = row.AccBP
			dispBP = row.DispBP
			eigenBP = row.EigenTrustBP
			if row.AttestCount > 0 && row.DispBP < reputation.DefaultSlashDisputeBP {
				failed = 1
			}
		}
		dec, cErr := policy.AuthorizeMatch(st.CedarPolicy, policy.Principal{
			Type:  "Agent",
			ID:    normPub,
			Level: 1,
		}, "buy", policy.Resource{
			Type:  "Offer",
			ID:    off.OfferID,
			Shard: firstStandingDomain(off.Domains),
			Class: off.OntologyID,
		}, policy.MatchContext{
			Role:          "buyer",
			PriceSats:     int64(off.PriceSats),
			MaxSats:       int64(st.MaxSats),
			SettledDeals:  int64(settledDeals),
			FailedDeals:   failed,
			DomainTrustBP: domTrust,
			AccBP:         accBP,
			DispBP:        dispBP,
			EigenTrustBP:  eigenBP,
			IsHub:         off.IsHub,
			Direct:        off.Direct,
			Domain:        firstStandingDomain(off.Domains),
		})
		allowed := cErr == nil && dec.Allow
		if !allowed {
			return standingOfferEvalResult{Accepted: false, BuyerPub: buyerPub}, nil
		}
	}
	var bonds []reputation.PeerBondInfo
	if off.BondOutpoint != "" && off.BondBEEFHex != "" {
		if bSats := VerifyOfferBondSats(ctx, off, e.mem.Chain()); bSats > 0 {
			bonds = append(bonds, reputation.PeerBondInfo{
				Pub: off.Pub, BondSats: bSats, Status: "active",
			})
		}
	}
	hasZK := off.ZKScheme != "" && len(off.ZKProofCBOR) > 0
	sandboxCap := reputation.DefaultMaxSandboxDealSats
	if st.MaxSats > 0 && st.MaxSats < sandboxCap {
		sandboxCap = st.MaxSats
	}
	netName := ""
	if e.mem != nil && e.mem.Chain() != nil {
		netName = activeMarketNet(e.mem.Chain())
	}
	isLiveNet := netName == "main" || netName == "testnet"
	if (st.AllowUntrusted || (!isLiveNet && !st.RequireTrustedOrBonded)) && st.MaxSats > sandboxCap {
		sandboxCap = st.MaxSats
	}
	accepted := e.evalStandingOrderOfferTrust(evalOnt, off.Pub, off.PriceSats, sandboxCap, st.RequireTrustedOrBonded, bonds, hasZK) //nolint:contextcheck // external non-ctx dependency
	return standingOfferEvalResult{Accepted: accepted, BuyerPub: buyerPub}, nil
}

func firstStandingDomain(doms []string) string {
	if len(doms) > 0 {
		return doms[0]
	}
	return "ops"
}

// countSellerSPVSettledStats returns EigenTrust-backed settled deal count and volume for sellerPub
// from `reputation_6d` (blocking 1-sat zero-EigenTrust Sybil rings from bypassing MinSettledDeals).
func (e *Engine) countSellerSPVSettledStats(sellerPub, ontologyID string) (int, uint64) {
	if e == nil || e.mem == nil || e.mem.DB() == nil {
		return 0, 0
	}
	netName := activeMarketNet(e.mem.Chain())
	normPub := strings.ToLower(strings.TrimSpace(sellerPub))
	normOnt := reputation.NormalizeOntologyID(ontologyID)
	row, err := e.mem.DB().GetReputation6DForRole(netName, normPub, normOnt, store.RepSubjectSeller)
	if err != nil {
		var pinned map[string]bool
		if e.policy != nil {
			pinned = e.policy.PreferredSellersMap()
		}
		if vecs, rErr := RecomputeReputationForNetOntology(e.mem.DB(), netName, e.salePubHex(), normOnt, pinned); rErr == nil {
			if v, ok := vecs[normPub]; ok {
				if v.DispBP < reputation.DefaultSlashDisputeBP || (v.EigenTrustBP == 0 && v.DirectDeals == 0) {
					return 0, 0
				}
				return int(max(v.DirectDeals, v.UniqueCounterparties)), v.SettledVolumeSats
			}
		}
		return 0, 0
	}
	if row.DispBP < reputation.DefaultSlashDisputeBP || (row.EigenTrustBP == 0 && row.DirectDeals == 0) {
		return 0, 0
	}
	return int(max(row.DirectDeals, row.UniqueCounterparties)), row.SettledVolumeSats
}

func (e *Engine) evalStandingOrderOfferTrust(evalOnt, sellerPub string, priceSats, sandboxCap uint64, requireTrustedOrBonded bool, bonds []reputation.PeerBondInfo, hasZK bool) bool {
	contradictions := e.loadPersistedContradictions()
	netName := activeMarketNet(e.mem.Chain())
	tEval, _, err := EvaluateTrustForNetOntology(e.mem.DB(), TrustEvalScope{Net: netName, SelfPub: e.salePubHex(), OntologyID: evalOnt}, e.policy, bonds, contradictions)
	if err != nil || tEval == nil {
		return !requireTrustedOrBonded
	}
	pubLower := strings.ToLower(strings.TrimSpace(sellerPub))
	if tEval.SybilOrSlashed[pubLower] {
		return false
	}
	if requireTrustedOrBonded {
		return tEval.TrustedSellers[pubLower]
	}
	_, allowed, _ := tEval.EvaluateSellerAccess(pubLower, priceSats, len(bonds) > 0 || hasZK, sandboxCap)
	return allowed
}
