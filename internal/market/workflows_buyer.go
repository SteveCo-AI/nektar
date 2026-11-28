package market

import (
	"encoding/json"
	"time"

	"github.com/cschleiden/go-workflows/workflow"

	"github.com/kryptokrates/nektar/internal/bstack"
	"github.com/kryptokrates/nektar/internal/store"
)

// BuyerDealWorkflow orchestrates a complete buyer knowledge acquisition saga on pure-Go go-workflows:
//  1. DB-authoritative operator policy & bounded approval override check (RCA-3 / STATE-7)
//  2. Durable signal-based operator approval gate (zero HTTP awakeables)
//  3. Offer collection + deterministic multi-hub fan-out + optional StandingOrder handoff
//  4. 6D reputation ranking + optional Jev semantic match & escalation gate
//  5. Atomic SQLite Custody spend reservation with Top-K pre-broadcast seller failover
//  6. Separated on-chain payment broadcast (STATE-2 pre-broadcast obligation) & idempotent purchase delivery (RT-3 / STATE-1)
//  7. Bounded claim signal wait -> zero-trust BRC-369 + SPV verification -> atomic settlement (RCA-2 / ARCH-F12)
func BuyerDealWorkflow(ctx workflow.Context, in BuyerDealInput) (DealState, error) {
	dealID := workflow.WorkflowInstance(ctx).InstanceID
	want := in.Want
	if want.WantID == "" {
		want.WantID = dealID
	}

	prep, done, err := buyerWFPrepareCandidates(ctx, dealID, want, in)
	if err != nil || done {
		return prep.st, err
	}

	// Open durable "claim" signal channel BEFORE broadcasting payment so fast/in-process seller reveals
	// arriving immediately after delivery are buffered cleanly with zero race window.
	claimCh := workflow.NewSignalChannel[ClaimSignal](ctx, "claim")

	for idx, cand := range prep.candidates {
		att := buyerWFAttempt{
			dealID:           dealID,
			want:             want,
			in:               in,
			chosen:           cand,
			attempt:          idx + 1,
			hasNext:          idx+1 < len(prep.candidates),
			bypassDomainRole: prep.bypassDomainRole,
			approvedCapSats:  prep.approvedCapSats,
			claimCh:          claimCh,
			st:               &prep.st,
		}
		finished, aErr := buyerWFAttemptCandidate(ctx, att)
		if aErr != nil || finished {
			return prep.st, aErr
		}
	}
	return prep.st, nil
}

type buyerWFPrepResult struct {
	st               DealState
	candidates       []bstack.OfferAd
	bypassDomainRole bool
	approvedCapSats  uint64
}

func buyerWFPrepareCandidates(ctx workflow.Context, dealID string, want bstack.WantAd, in BuyerDealInput) (buyerWFPrepResult, bool, error) {
	var acts *workflowActivities
	eval, err := workflow.ExecuteActivity[buyerPolicyEval](ctx, dealActivityOpts(), acts.BuyerEvalPolicy, dealID, want, in.ApprovedOverrideID).Get(ctx)
	if err != nil {
		return buyerWFPrepResult{}, true, err
	}
	res := buyerWFPrepResult{
		st:               DealState{DealID: dealID, Role: "buyer", Status: "open", Want: want, UpdatedAt: eval.NowUnix},
		approvedCapSats:  eval.ApprovedCapSats,
		bypassDomainRole: eval.BypassPolicy,
	}
	if eval.KillSwitch {
		res.st.Status = "failed"
		res.st.Error = "market: operator kill switch is engaged"
		return res, true, nil
	}
	if eval.NeedsApproval {
		approved, aErr := buyerAwaitApprovalSignal(ctx, buyerApprovalReq{
			DealID: dealID, Kind: "pol", Want: want, Reason: eval.ApprovalReason, MaxExtraSats: want.MaxSats, ApprovalTimeout: in.ApprovalTimeout,
		}, &res.st)
		if aErr != nil || !approved {
			return res, true, aErr
		}
		res.bypassDomainRole = true
		res.approvedCapSats = want.MaxSats
	}

	collectRes, done, err := buyerWFCollectOffers(ctx, dealID, want, in, &res.st)
	if err != nil || done {
		return res, true, err
	}

	rankedRes, err := workflow.ExecuteActivity[buyerRankResult](ctx, dealActivityOpts(), acts.BuyerRankAndMatch, dealID, want, collectRes, res.bypassDomainRole, res.approvedCapSats).Get(ctx)
	if err != nil {
		return res, true, err
	}
	if rankedRes.NoOffers {
		res.st.Status = "expired"
		res.st.Error = rankedRes.Error
		res.st.UpdatedAt = rankedRes.NowUnix
		return res, true, nil
	}
	if rankedRes.PolicyRejected || rankedRes.Chosen == nil {
		res.st.Status = "failed"
		res.st.MatchAudit = rankedRes.MatchAudit
		res.st.Error = rankedRes.Error
		res.st.UpdatedAt = rankedRes.NowUnix
		return res, true, nil
	}

	candidates := rankedRes.Candidates
	if len(candidates) == 0 {
		candidates = []bstack.OfferAd{*rankedRes.Chosen}
	}
	chosen := candidates[0]
	res.st.ChosenOffer = &chosen
	res.st.MatchAudit = rankedRes.MatchAudit
	res.st.ChirpURL = chosen.ChirpURL
	res.candidates = candidates

	if rankedRes.NeedsEscalation {
		approved, eErr := buyerAwaitApprovalSignal(ctx, buyerApprovalReq{
			DealID: dealID, Kind: "esc", Want: want, Chosen: &chosen, Reason: rankedRes.EscalationReason, MaxExtraSats: chosen.PriceSats, ApprovalTimeout: in.ApprovalTimeout,
		}, &res.st)
		if eErr != nil || !approved {
			return res, true, eErr
		}
	}

	res.st.Status = "offered"
	res.st.Error = ""
	res.st.UpdatedAt = rankedRes.NowUnix
	return res, false, nil
}

func buyerWFCollectOffers(ctx workflow.Context, dealID string, want bstack.WantAd, in BuyerDealInput, st *DealState) (buyerCollectResult, bool, error) {
	var acts *workflowActivities
	collectRes, err := workflow.ExecuteActivity[buyerCollectResult](ctx, dealActivityOpts(), acts.BuyerCollectOffers, dealID, want, in).Get(ctx)
	if err != nil {
		return buyerCollectResult{}, true, err
	}
	if collectRes.NoOffers && len(in.Offers) == 0 && len(collectRes.ActiveHosts) > 1 {
		if extra := buyerLookupMultiHubParallelWF(ctx, collectRes.ActiveHosts, dealID, want); len(extra) > 0 {
			collectRes.Offers = extra
			collectRes.NoOffers = false
			collectRes.Error = ""
		}
	}
	if collectRes.NoOffers {
		if in.StandingTTL > 0 {
			return buyerCollectResult{}, true, buyerWFSpawnStandingOrder(ctx, dealID, want, in, st)
		}
		st.Status = "expired"
		st.Error = collectRes.Error
		st.UpdatedAt = collectRes.NowUnix
		return buyerCollectResult{}, true, nil
	}
	if collectRes.PolicyRejected || len(collectRes.Offers) == 0 {
		st.Status = "failed"
		st.Error = collectRes.Error
		st.UpdatedAt = collectRes.NowUnix
		return buyerCollectResult{}, true, nil
	}
	return collectRes, false, nil
}

func buyerWFSpawnStandingOrder(ctx workflow.Context, dealID string, want bstack.WantAd, in BuyerDealInput, st *DealState) error {
	var acts *workflowActivities
	orderID := "so-" + dealID
	soIn := StandingOrderInput{
		OrderID:           orderID,
		Domains:           want.Domains,
		Query:             want.Query,
		OntologyID:        want.OntologyID,
		MaxSats:           want.MaxSats,
		MinGrade:          want.MinGrade,
		MaxSatsPer1kUnits: want.MaxSatsPer1kUnits,
		FreshnessClass:    want.FreshnessClass,
		RequiredRights:    want.RequiredRights,
		PricingMode:       want.PricingMode,
		TargetShard:       in.TargetShard,
		TTL:               in.StandingTTL,
		WaitTimeout:       in.WaitTimeout,
		ApprovalTimeout:   in.ApprovalTimeout,
	}
	if _, err := workflow.ExecuteActivity[bool](ctx, dealActivityOpts(), acts.BuyerSpawnStandingOrder, orderID, soIn).Get(ctx); err != nil {
		return err
	}
	st.Status = "watching"
	st.StandingOrderID = orderID
	st.Error = ""
	st.UpdatedAt = workflow.Now(ctx).Unix()
	return nil
}

type buyerWFAttempt struct {
	dealID           string
	want             bstack.WantAd
	in               BuyerDealInput
	chosen           bstack.OfferAd
	attempt          int
	hasNext          bool
	bypassDomainRole bool
	approvedCapSats  uint64
	claimCh          workflow.Channel[ClaimSignal]
	st               *DealState
}

func buyerWFAttemptCandidate(ctx workflow.Context, a buyerWFAttempt) (bool, error) {
	var acts *workflowActivities
	chosenCopy := a.chosen
	a.st.ChosenOffer = &chosenCopy
	a.st.ChirpURL = a.chosen.ChirpURL
	a.st.ClaimPromise = "claim"
	if a.attempt > 1 {
		a.st.Status = "offered"
		a.st.Error = ""
	}
	if chosenRaw, mErr := json.Marshal(chosenCopy); mErr == nil {
		if _, pErr := workflow.ExecuteActivity[int64](ctx, dealActivityOpts(), acts.PersistDealState, store.DealRecord{
			DealID:          a.dealID,
			Role:            "buyer",
			Status:          "offered",
			ChosenOfferJSON: chosenRaw,
			CounterpartyPub: a.chosen.Pub,
			PriceSats:       a.chosen.PriceSats,
			ChirpURL:        a.chosen.ChirpURL,
		}).Get(ctx); pErr != nil {
			return true, pErr
		}
	}

	if outcome, err := buyerWFReserveCustody(ctx, a); outcome != "ok" || err != nil {
		return outcome == "stop", err
	}

	payDeliv, outcome, err := buyerWFPayAndDeliver(ctx, a)
	if outcome != "ok" || err != nil {
		return outcome == "stop", err
	}

	sig, gotClaim := buyerWFObtainClaim(ctx, a, payDeliv)
	if !gotClaim {
		return true, nil
	}

	return buyerWFVerifyAndSettle(ctx, a, sig)
}

func buyerWFReserveCustody(ctx workflow.Context, a buyerWFAttempt) (string, error) {
	if a.chosen.PriceSats == 0 {
		return "ok", nil
	}
	var acts *workflowActivities
	res, cErr := workflow.ExecuteActivity[CustodyReserveResult](ctx, dealActivityOpts(), acts.CustodyReserve, CustodyReserveInput{
		OperationID:     a.dealID,
		Attempt:         a.attempt,
		SellerPub:       a.chosen.Pub,
		Domains:         a.want.Domains,
		AmountSats:      a.chosen.PriceSats,
		BypassPolicy:    a.bypassDomainRole,
		ApprovedCapSats: a.approvedCapSats,
	}).Get(ctx)
	if cErr != nil {
		return "stop", cErr
	}
	if res.Approved {
		return "ok", nil
	}
	if a.hasNext && !res.KillSwitch {
		return "retry", nil
	}
	failNow, pErr := workflow.ExecuteActivity[int64](ctx, dealActivityOpts(), acts.PersistDealState, store.DealRecord{
		DealID: a.dealID,
		Role:   "buyer",
		Status: "failed",
		Error:  "custody reservation denied: " + res.Reason,
	}).Get(ctx)
	if pErr != nil {
		workflow.Logger(ctx).Warn("market: persist custody-denied buyer deal failed", "dealId", a.dealID, "err", pErr)
	}
	a.st.Status = "failed"
	a.st.Error = "custody reservation denied: " + res.Reason
	a.st.UpdatedAt = failNow
	return "stop", nil
}

type buyerWFPayDelivery struct {
	immediateClaim  *ClaimSignal
	awaitingConfirm bool
	requiredDepth   int
}

func buyerWFPayAndDeliver(ctx workflow.Context, a buyerWFAttempt) (buyerWFPayDelivery, string, error) {
	if a.chosen.PayAddress == "" && a.chosen.PayIdentityKey == "" {
		return buyerWFPayDelivery{}, "ok", nil
	}
	var acts *workflowActivities
	payRes, pErr := workflow.ExecuteActivity[buyerPayResult](ctx, dealActivityOpts(), acts.BuyerBroadcastPayment, a.dealID, a.chosen).Get(ctx)
	if pErr != nil {
		return buyerWFPayDelivery{}, "stop", pErr
	}
	if payRes.PreBroadcastErr != "" {
		return buyerWFPayDelivery{}, buyerWFHandlePreBroadcastFailure(ctx, a, payRes.PreBroadcastErr), nil
	}
	if payRes.TxID != "" {
		a.st.PaymentTxID = payRes.TxID
		a.st.Status = "paid_awaiting_reveal"
		a.st.UpdatedAt = payRes.NowUnix
		if payRes.EscrowTxID != "" {
			a.st.EscrowTxID = payRes.EscrowTxID
			if _, aErr := workflow.ExecuteActivity[bool](ctx, dealActivityOpts(), acts.ArmEscrowGuardian, EscrowGuardianInput{
				DealID:      a.dealID,
				EscrowTxID:  payRes.EscrowTxID,
				RefundAfter: payRes.EscrowRefundAfter,
			}).Get(ctx); aErr != nil {
				workflow.Logger(ctx).Error("market: arm escrow guardian failed", "dealId", a.dealID, "escrowTxid", payRes.EscrowTxID, "err", aErr)
			}
		}
	}

	delivRes, dErr := workflow.ExecuteActivity[buyerDeliverResult](ctx, dealActivityOpts(), acts.BuyerDeliverPurchase, a.dealID, a.chosen, payRes).Get(ctx)
	if dErr != nil || delivRes.DeliveryErr != "" {
		errMsg := delivRes.DeliveryErr
		if dErr != nil && errMsg == "" {
			errMsg = dErr.Error()
		}
		if a.st.EscrowTxID == "" {
			failNow, rErr := workflow.ExecuteActivity[int64](ctx, dealActivityOpts(), acts.BuyerRecordDeliveryFailure, a.dealID, a.chosen.Pub, errMsg).Get(ctx)
			if rErr != nil {
				workflow.Logger(ctx).Warn("market: record delivery failure failed", "dealId", a.dealID, "err", rErr)
			}
			a.st.Status = "failed"
			a.st.Error = "purchase delivery failed: " + errMsg
			a.st.UpdatedAt = failNow
			return buyerWFPayDelivery{}, "stop", nil
		}
		return buyerWFPayDelivery{}, "ok", nil
	}
	return buyerWFPayDelivery{
		immediateClaim:  delivRes.ImmediateClaim,
		awaitingConfirm: delivRes.AwaitingConfirmation,
		requiredDepth:   delivRes.RequiredDepth,
	}, "ok", nil
}

func buyerWFHandlePreBroadcastFailure(ctx workflow.Context, a buyerWFAttempt, reason string) string {
	var acts *workflowActivities
	if a.chosen.PriceSats > 0 {
		if _, rErr := workflow.ExecuteActivity[bool](ctx, dealActivityOpts(), acts.CustodyRelease, CustodyReleaseInput{
			OperationID: a.dealID,
			Attempt:     a.attempt,
		}).Get(ctx); rErr != nil {
			workflow.Logger(ctx).Warn("market: custody release failed", "dealId", a.dealID, "attempt", a.attempt, "err", rErr)
		}
	}
	if a.hasNext {
		return "retry"
	}
	failNow, pErr := workflow.ExecuteActivity[int64](ctx, dealActivityOpts(), acts.PersistDealState, store.DealRecord{
		DealID: a.dealID,
		Role:   "buyer",
		Status: "failed",
		Error:  "payment failed: " + reason,
	}).Get(ctx)
	if pErr != nil {
		workflow.Logger(ctx).Warn("market: persist payment-failed buyer deal failed", "dealId", a.dealID, "err", pErr)
	}
	a.st.Status = "failed"
	a.st.Error = "payment failed: " + reason
	a.st.UpdatedAt = failNow
	return "stop"
}

func buyerWFObtainClaim(ctx workflow.Context, a buyerWFAttempt, pd buyerWFPayDelivery) (ClaimSignal, bool) {
	if pd.immediateClaim != nil {
		return *pd.immediateClaim, true
	}
	var acts *workflowActivities
	if a.st.PaymentTxID == "" {
		wantJSON, _ := workflow.ExecuteActivity[[]byte](ctx, singleAttemptActivityOpts(), acts.MarshalJSONValue, a.want).Get(ctx)
		chosenJSON, _ := workflow.ExecuteActivity[[]byte](ctx, singleAttemptActivityOpts(), acts.MarshalJSONValue, a.chosen).Get(ctx)
		offNow, pErr := workflow.ExecuteActivity[int64](ctx, dealActivityOpts(), acts.PersistDealState, store.DealRecord{
			DealID:          a.dealID,
			Role:            "buyer",
			Status:          "offered",
			WantJSON:        wantJSON,
			ChosenOfferJSON: chosenJSON,
			CounterpartyPub: a.chosen.Pub,
			ChirpURL:        a.chosen.ChirpURL,
			PriceSats:       a.chosen.PriceSats,
			Error:           "",
		}).Get(ctx)
		if pErr != nil {
			workflow.Logger(ctx).Warn("market: persist offered buyer deal failed", "dealId", a.dealID, "err", pErr)
		}
		a.st.Status = "offered"
		a.st.UpdatedAt = offNow
	}

	timeout := computeBuyerClaimTimeout(a.in.WaitTimeout, pd.awaitingConfirm, pd.requiredDepth)
	tCtx, cancelTimer := workflow.WithCancel(ctx)
	timerFut := workflow.ScheduleTimer(tCtx, timeout)
	var sig ClaimSignal
	gotClaim := false
	workflow.Select(ctx,
		workflow.Receive(a.claimCh, func(_ workflow.Context, v ClaimSignal, ok bool) {
			cancelTimer()
			if ok {
				sig = v
				gotClaim = true
			}
		}),
		workflow.Await(timerFut, func(_ workflow.Context, _ workflow.Future[any]) {}),
	)
	cancelTimer()
	if !gotClaim {
		expNow, rErr := workflow.ExecuteActivity[int64](ctx, dealActivityOpts(), acts.BuyerRecordClaimExpired, a.dealID, a.chosen.Pub, a.st.PaymentTxID != "").Get(ctx)
		if rErr != nil {
			workflow.Logger(ctx).Warn("market: record claim expired failed", "dealId", a.dealID, "err", rErr)
		}
		a.st.Status = "expired"
		a.st.Error = "timed out waiting for seller claim reveal"
		a.st.UpdatedAt = expNow
		return ClaimSignal{}, false
	}
	return sig, true
}

func computeBuyerClaimTimeout(waitTimeout time.Duration, awaitingConfirm bool, requiredDepth int) time.Duration {
	timeout := waitTimeout
	if timeout <= 0 {
		timeout = 5 * time.Minute
	}
	if awaitingConfirm {
		minConfirmWait := 2 * time.Hour
		if requiredDepth > 0 {
			if depthWait := time.Duration(requiredDepth) * 30 * time.Minute; depthWait > minConfirmWait {
				minConfirmWait = depthWait
			}
		}
		if timeout < minConfirmWait {
			timeout = minConfirmWait
		}
	}
	return timeout
}

func buyerWFVerifyAndSettle(ctx workflow.Context, a buyerWFAttempt, sig ClaimSignal) (bool, error) {
	var acts *workflowActivities
	verRes, err := workflow.ExecuteActivity[buyerVerifyResult](ctx, dealActivityOpts(), acts.BuyerVerifyAndCommit, buyerVerifyInput{
		DealID: a.dealID, Want: a.want, TargetShard: a.in.TargetShard, Chosen: a.chosen, PaymentTxID: a.st.PaymentTxID, MatchAudit: a.st.MatchAudit, Sig: sig,
	}).Get(ctx)
	if err != nil {
		return true, err
	}
	if verRes.FailedReason != "" {
		return handleBuyerWFVerifyFailure(ctx, a, verRes)
	}

	if a.st.EscrowTxID != "" {
		if _, dErr := workflow.ExecuteActivity[bool](ctx, singleAttemptActivityOpts(), acts.DisarmEscrowGuardian, a.st.EscrowTxID).Get(ctx); dErr != nil {
			workflow.Logger(ctx).Warn("market: disarm escrow guardian failed", "escrowTxid", a.st.EscrowTxID, "err", dErr)
		}
	}

	a.st.ClaimTxID = sig.ClaimTxID
	a.st.Shard = verRes.TargetShard
	a.st.DeliveredTxt = verRes.DeliveredText
	a.st.DealReceipt = verRes.DealReceipt
	a.st.Status = "settled"
	a.st.Error = ""
	a.st.UpdatedAt = verRes.NowUnix
	return true, nil
}

func handleBuyerWFVerifyFailure(ctx workflow.Context, a buyerWFAttempt, verRes buyerVerifyResult) (bool, error) {
	var acts *workflowActivities
	if a.st.PaymentTxID == "" && a.hasNext {
		if a.chosen.PriceSats > 0 {
			if _, rErr := workflow.ExecuteActivity[bool](ctx, dealActivityOpts(), acts.CustodyRelease, CustodyReleaseInput{
				OperationID: a.dealID,
				Attempt:     a.attempt,
			}).Get(ctx); rErr != nil {
				workflow.Logger(ctx).Warn("market: custody release after verify failure failed", "dealId", a.dealID, "attempt", a.attempt, "err", rErr)
			}
		}
		return false, nil
	}
	if _, vfErr := workflow.ExecuteActivity[bool](ctx, dealActivityOpts(), acts.BuyerRecordVerifyFailure, a.dealID, a.chosen.Pub, verRes.FailedReason).Get(ctx); vfErr != nil {
		return true, vfErr
	}
	a.st.Status = "failed"
	a.st.Error = verRes.FailedReason
	a.st.UpdatedAt = verRes.NowUnix
	return true, nil
}
