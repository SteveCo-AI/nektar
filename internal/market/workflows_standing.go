package market

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/cschleiden/go-workflows/workflow"

	"github.com/kryptokrates/nektar/internal/bstack"
	"github.com/kryptokrates/nektar/internal/nmu"
	"github.com/kryptokrates/nektar/internal/reputation"
)

const (
	defaultStandingRolloverIterations = 256
	maxCarriedSeenOffers              = 512
)

type standingOrderParams struct {
	ttl         time.Duration
	maxFills    int
	maxAttempts int
	maxRollover int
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
	maxRollover := in.MaxIterationsBeforeRollover
	if maxRollover <= 0 {
		maxRollover = defaultStandingRolloverIterations
	}
	return standingOrderParams{ttl: ttl, maxFills: maxFills, maxAttempts: maxAttempts, maxRollover: maxRollover}
}

type standingOrderRuntime struct {
	orderID    string
	in         StandingOrderInput
	params     standingOrderParams
	st         StandingOrderState
	seenOffers map[string]bool
	seenOrder  []string
	stateDirty bool
	loopIter   int
}

func initStandingOrderRuntime(ctx workflow.Context, in StandingOrderInput, params standingOrderParams) (*standingOrderRuntime, error) {
	var acts *workflowActivities
	inst := workflow.WorkflowInstance(ctx)
	orderID := inst.InstanceID
	rt := &standingOrderRuntime{
		orderID:    orderID,
		in:         in,
		params:     params,
		seenOffers: make(map[string]bool, len(in.SeenOfferIDs)),
		stateDirty: in.ResumeState != nil,
	}
	if in.ResumeState != nil {
		rt.st = *in.ResumeState
		rt.st.OrderID = orderID
		rt.st.InvocationID = inst.ExecutionID
		for _, id := range in.SeenOfferIDs {
			if id != "" && !rt.seenOffers[id] {
				rt.seenOffers[id] = true
				rt.seenOrder = append(rt.seenOrder, id)
			}
		}
		return rt, nil
	}

	initNow := workflow.Now(ctx).Unix()
	doms := make([]string, 0, len(in.Domains))
	for _, d := range in.Domains {
		if s := strings.ToLower(strings.TrimSpace(d)); s != "" {
			doms = append(doms, s)
		}
	}
	if len(doms) == 0 {
		doms = []string{"ops"}
	}
	initCfg, err := workflow.ExecuteActivity[standingInitConfig](ctx, dealActivityOpts(), acts.StandingOrderInit, in).Get(ctx)
	if err != nil {
		return nil, err
	}
	rt.st = StandingOrderState{
		OrderID:                orderID,
		InvocationID:           inst.ExecutionID,
		WaitingSeq:             1,
		Status:                 "watching",
		Domains:                doms,
		Query:                  strings.TrimSpace(in.Query),
		OntologyID:             strings.ToLower(strings.TrimSpace(in.OntologyID)),
		AllowBridge:            in.AllowBridge,
		RequireTrustedOrBonded: initCfg.RequireTrust,
		MaxSats:                initCfg.MaxSats,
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
	if _, err := workflow.ExecuteActivity[bool](ctx, dealActivityOpts(), acts.StandingOrderRegisterAndAnnounce, rt.st).Get(ctx); err != nil {
		workflow.Logger(ctx).Warn("market: standing order register/announce failed", "orderId", orderID, "err", err)
	}
	return rt, nil
}

// StandingOrderWorkflow implements a 0%-CPU limit-order for knowledge on pure-Go go-workflows.
// Uses native workflow.NewSignalChannel[standingOrderEvent](ctx, "events") so offers, steers, and cancels
// arriving even 0ms after creation are durably queued in workflows.sqlite (eliminating RT-2 & RT-4).
func StandingOrderWorkflow(ctx workflow.Context, in StandingOrderInput) (StandingOrderState, error) {
	var acts *workflowActivities
	eventsCh := workflow.NewSignalChannel[standingOrderEvent](ctx, "events")
	params := normalizeStandingOrderParams(in)
	rt, err := initStandingOrderRuntime(ctx, in, params)
	if err != nil {
		return StandingOrderState{}, err
	}

	for rt.st.Status == "watching" || rt.st.Status == "paused" {
		nowUnix := workflow.Now(ctx).Unix()
		if nowUnix >= rt.st.ExpiresAtUnix {
			rt.st.Status = "expired"
			rt.st.UpdatedAt = nowUnix
			break
		}

		ev, action, nextIn := rt.nextStandingEvent(ctx, eventsCh, nowUnix)
		switch action {
		case "rollover":
			return rt.st, workflow.ContinueAsNew(ctx, nextIn)
		case "continue":
			continue
		case "break":
			goto finish
		}

		nowUnix = workflow.Now(ctx).Unix()
		rt.loopIter++
		rt.st.LastProcessedSeq++
		rt.st.WaitingSeq = int(rt.st.LastProcessedSeq + 1)

		done, retErr := rt.handleStandingEvent(ctx, ev, nowUnix)
		if retErr != nil {
			return rt.st, retErr
		}
		if done {
			return rt.st, nil
		}
	}

finish:
	if _, err := workflow.ExecuteActivity[bool](ctx, dealActivityOpts(), acts.StandingOrderSaveState, rt.st, true).Get(ctx); err != nil {
		return rt.st, err
	}
	return rt.st, nil
}

func (rt *standingOrderRuntime) nextStandingEvent(
	ctx workflow.Context,
	eventsCh workflow.Channel[standingOrderEvent],
	nowUnix int64,
) (standingOrderEvent, string, StandingOrderInput) {
	var acts *workflowActivities
	if ev, got := eventsCh.ReceiveNonBlocking(); got {
		return ev, "event", StandingOrderInput{}
	}
	if rt.stateDirty {
		if _, err := workflow.ExecuteActivity[bool](ctx, dealActivityOpts(), acts.StandingOrderSaveState, rt.st, false).Get(ctx); err != nil {
			workflow.Logger(ctx).Warn("market: standing order save state failed", "orderId", rt.orderID, "err", err)
		}
		rt.stateDirty = false
	}
	if rt.loopIter >= rt.params.maxRollover {
		carry := rt.seenOrder
		if len(carry) > maxCarriedSeenOffers {
			carry = carry[len(carry)-maxCarriedSeenOffers:]
		}
		stCopy := rt.st
		nextIn := rt.in
		nextIn.ResumeState = &stCopy
		nextIn.SeenOfferIDs = append([]string(nil), carry...)
		return standingOrderEvent{}, "rollover", nextIn
	}
	remaining := time.Duration(rt.st.ExpiresAtUnix-nowUnix) * time.Second
	if remaining <= 0 {
		remaining = time.Second
	}
	waitSlice := remaining
	isRefreshWake := false
	if rt.st.Status == "watching" && waitSlice > 20*time.Minute {
		waitSlice = 20 * time.Minute
		isRefreshWake = true
	}
	tCtx, cancelTimer := workflow.WithCancel(ctx)
	expTimer := workflow.ScheduleTimer(tCtx, waitSlice)
	var ev standingOrderEvent
	got := false
	workflow.Select(ctx,
		workflow.Receive(eventsCh, func(_ workflow.Context, v standingOrderEvent, ok bool) {
			cancelTimer()
			if ok {
				ev = v
				got = true
			}
		}),
		workflow.Await(expTimer, func(_ workflow.Context, _ workflow.Future[any]) {}),
	)
	cancelTimer()
	if got {
		return ev, "event", StandingOrderInput{}
	}
	nowAfter := workflow.Now(ctx).Unix()
	if isRefreshWake && nowAfter < rt.st.ExpiresAtUnix && rt.st.Status == "watching" {
		rt.loopIter++
		rt.st.UpdatedAt = nowAfter
		if _, err := workflow.ExecuteActivity[bool](ctx, dealActivityOpts(), acts.StandingOrderRegisterAndAnnounce, rt.st).Get(ctx); err != nil {
			workflow.Logger(ctx).Warn("market: standing order refresh announce failed", "orderId", rt.orderID, "err", err)
		}
		return standingOrderEvent{}, "continue", StandingOrderInput{}
	}
	rt.st.Status = "expired"
	rt.st.UpdatedAt = nowAfter
	return standingOrderEvent{}, "break", StandingOrderInput{}
}

func (rt *standingOrderRuntime) handleStandingEvent(ctx workflow.Context, ev standingOrderEvent, nowUnix int64) (bool, error) {
	var acts *workflowActivities
	switch ev.Kind {
	case "cancel":
		rt.st.Status = "cancelled"
		rt.st.Error = strings.TrimSpace(ev.Reason)
		rt.st.UpdatedAt = nowUnix
		if _, err := workflow.ExecuteActivity[bool](ctx, dealActivityOpts(), acts.StandingOrderSaveState, rt.st, true).Get(ctx); err != nil {
			return false, err
		}
		return true, nil
	case "steer":
		rt.applyStandingSteer(ctx, ev.Steer, nowUnix)
	case "offer":
		rt.handleStandingOfferEvent(ctx, ev.Offer, nowUnix)
	}
	return false, nil
}

func (rt *standingOrderRuntime) applyStandingSteer(ctx workflow.Context, steer *SteerStandingOrderInput, nowUnix int64) {
	var acts *workflowActivities
	if steer != nil {
		rt.mutateStandingSteer(steer)
	}
	rt.st.UpdatedAt = nowUnix
	if _, err := workflow.ExecuteActivity[bool](ctx, dealActivityOpts(), acts.StandingOrderSaveState, rt.st, false).Get(ctx); err != nil {
		workflow.Logger(ctx).Warn("market: standing order steer save failed", "orderId", rt.orderID, "err", err)
	}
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

func (rt *standingOrderRuntime) handleStandingOfferEvent(ctx workflow.Context, offerPtr *bstack.OfferAd, nowUnix int64) {
	var acts *workflowActivities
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
	}
	rt.st.OffersSeen++
	if !rt.offerMatchesStandingFilters(off, nowUnix) {
		rt.st.UpdatedAt = nowUnix
		rt.stateDirty = true
		return
	}
	evalOK, eErr := workflow.ExecuteActivity[standingOfferEvalResult](ctx, dealActivityOpts(), acts.StandingOrderEvalOffer, rt.st, off).Get(ctx)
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

func (rt *standingOrderRuntime) executeStandingOfferFill(ctx workflow.Context, off bstack.OfferAd, buyerPub string, nowUnix int64) {
	var acts *workflowActivities
	rt.st.Attempts++
	dealID := fmt.Sprintf("so-%s-%d", rt.orderID, rt.st.Attempts)
	rt.st.Status = "matching"
	rt.st.LastDealID = dealID
	rt.st.Error = ""
	rt.st.UpdatedAt = nowUnix
	if _, err := workflow.ExecuteActivity[bool](ctx, dealActivityOpts(), acts.StandingOrderSaveState, rt.st, false).Get(ctx); err != nil {
		workflow.Logger(ctx).Warn("market: standing order matching save failed", "orderId", rt.orderID, "err", err)
	}

	wantAd := bstack.WantAd{
		WantID:            dealID,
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
	dealRes, dErr := workflow.CreateSubWorkflowInstance[DealState](ctx, workflow.SubWorkflowOptions{
		InstanceID: dealID,
	}, BuyerDealWorkflow, BuyerDealInput{
		Want:            wantAd,
		Offers:          []bstack.OfferAd{off},
		TargetShard:     rt.st.TargetShard,
		WaitTimeout:     rt.in.WaitTimeout,
		ApprovalTimeout: rt.in.ApprovalTimeout,
	}).Get(ctx)

	rt.st.UpdatedAt = workflow.Now(ctx).Unix()
	if dErr == nil && dealRes.Status == "settled" {
		rt.st.Fills++
		rt.st.PaymentTxID = dealRes.PaymentTxID
		rt.st.DeliveredText = dealRes.DeliveredTxt
		rt.st.TargetShard = dealRes.Shard
		rt.st.Error = ""
		if rt.st.Fills >= rt.st.MaxFills {
			rt.st.Status = "filled"
			return
		}
		rt.st.Status = "watching"
		if _, err := workflow.ExecuteActivity[bool](ctx, dealActivityOpts(), acts.StandingOrderSaveState, rt.st, false).Get(ctx); err != nil {
			workflow.Logger(ctx).Warn("market: standing order post-fill save failed", "orderId", rt.orderID, "err", err)
		}
		return
	}
	rt.st.Status = "watching"
	if dErr != nil {
		rt.st.Error = dErr.Error()
	} else if dealRes.Error != "" {
		rt.st.Error = dealRes.Error
	}
	if _, err := workflow.ExecuteActivity[bool](ctx, dealActivityOpts(), acts.StandingOrderSaveState, rt.st, false).Get(ctx); err != nil {
		workflow.Logger(ctx).Warn("market: standing order post-attempt save failed", "orderId", rt.orderID, "err", err)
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
		// Accept SPV-verified unbonded organic Sellers on micro-bounties <= ZeroConfMax;
		// require bond/reputation automatically when ZeroConfMax == 0 or bounty exceeds ZeroConfMax.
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
	if off.IsHub || e.mem == nil || e.mem.DB() == nil || off.Pub == "" {
		return standingOfferEvalResult{Accepted: true, BuyerPub: buyerPub}, nil
	}
	var bonds []reputation.PeerBondInfo
	if off.BondOutpoint != "" && off.BondBEEFHex != "" {
		if bSats := VerifyOfferBondSats(ctx, off, e.mem.Chain()); bSats > 0 {
			bonds = append(bonds, reputation.PeerBondInfo{
				Pub: off.Pub, BondSats: bSats, Status: "active",
			})
		}
	}
	evalOnt := st.OntologyID
	if evalOnt == "" {
		evalOnt = off.OntologyID
	}
	accepted := e.evalStandingOrderOfferTrust(evalOnt, off.Pub, st.RequireTrustedOrBonded, bonds) //nolint:contextcheck // external non-ctx dependency
	return standingOfferEvalResult{Accepted: accepted, BuyerPub: buyerPub}, nil
}

func (e *Engine) evalStandingOrderOfferTrust(evalOnt, sellerPub string, requireTrustedOrBonded bool, bonds []reputation.PeerBondInfo) bool {
	tEval, _, err := EvaluateTrustForOntology(e.mem.DB(), e.salePubHex(), evalOnt, e.policy, bonds, nil)
	if err != nil || tEval == nil {
		return !requireTrustedOrBonded
	}
	pubLower := strings.ToLower(strings.TrimSpace(sellerPub))
	if tEval.SybilOrUntrusted[pubLower] {
		return false
	}
	if requireTrustedOrBonded && !tEval.TrustedSellers[pubLower] {
		return false
	}
	return true
}
