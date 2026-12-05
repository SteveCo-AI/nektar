package market

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/kryptokrates/nektar/internal/bstack"
	"github.com/kryptokrates/nektar/internal/discovery"
	"github.com/kryptokrates/nektar/internal/eventbus"
	"github.com/kryptokrates/nektar/internal/nmu"
	"github.com/kryptokrates/nektar/internal/reputation"
	"github.com/kryptokrates/nektar/internal/store"
)

// ExecuteBuyerDealDirect executes the complete P2P BuyerDeal state machine over Nektar's single
// SQLite database (`nektar.sqlite` + `wallet.sqlite`) — including operator approval suspension,
// semantic Jev escalation, 0%-CPU StandingOrder spawning, CustodyReserve, pre-broadcast
// SaveDealWithObligations, SpendGuard, and SettleDealAndFulfillObligations.
func (e *Engine) ExecuteBuyerDealDirect(ctx context.Context, dealID string, in BuyerDealInput) (*DealState, bool, error) {
	if e == nil {
		return nil, false, nil
	}
	wc := e.WorkflowClient()
	allowSuspend := wc != nil && wc.hasActiveBuyerRun(dealID)

	acts := &workflowActivities{eng: e}
	want := in.Want
	if want.WantID == "" {
		want.WantID = dealID
	}
	eval, err := acts.BuyerEvalPolicy(ctx, dealID, want, in.ApprovedOverrideID)
	if err != nil {
		return nil, true, err
	}
	st := &DealState{DealID: dealID, Role: "buyer", Status: "open", Want: want, UpdatedAt: eval.NowUnix}
	if eval.KillSwitch {
		st.Status = "failed"
		st.Error = "market: operator kill switch is engaged"
		return st, true, nil
	}
	if eval.NeedsApproval {
		if !allowSuspend {
			return nil, false, nil
		}
		approved, aErr := e.awaitBuyerApprovalDirect(ctx, acts, buyerApprovalReq{
			DealID:          dealID,
			Kind:            "policy",
			Want:            want,
			Reason:          eval.ApprovalReason,
			MaxExtraSats:    want.MaxSats,
			ApprovalTimeout: in.ApprovalTimeout,
		}, st)
		if aErr != nil || !approved {
			return st, true, aErr
		}
		eval.BypassPolicy = true
		eval.ApprovedCapSats = want.MaxSats
	}

	collectRes, err := acts.BuyerCollectOffers(ctx, dealID, want, in)
	if err != nil {
		return st, true, err
	}
	if collectRes.NoOffers && len(in.Offers) == 0 && len(collectRes.ActiveHosts) > 1 {
		hrwKey := dealID
		if ts := topicsForMarketAd(want.Net, want.Domains, want.OntologyID); len(ts) > 0 {
			hrwKey = ts[0]
		}
		if out := fanoutLookupOffersDirect(ctx, acts, collectRes.ActiveHosts, hrwKey, dealID, want.Pub); len(out) > 0 {
			collectRes.Offers = out
			collectRes.NoOffers = false
			collectRes.Error = ""
		}
	}
	if collectRes.NoOffers {
		if in.StandingTTL > 0 {
			orderID := "so-" + dealID
			if _, sErr := acts.BuyerSpawnStandingOrder(ctx, orderID, StandingOrderInput{
				OrderID:         orderID,
				Domains:         want.Domains,
				Query:           want.Query,
				OntologyID:      want.OntologyID,
				MaxSats:         want.MaxSats,
				TargetShard:     in.TargetShard,
				TTL:             in.StandingTTL,
				MaxFills:        1,
				ApprovalTimeout: in.ApprovalTimeout,
			}); sErr != nil {
				log.Printf("market: spawn standing order %s: %v", orderID, sErr)
			} else {
				st.StandingOrderID = orderID
			}
		}
		st.Status = "expired"
		st.Error = collectRes.Error
		st.UpdatedAt = collectRes.NowUnix
		return st, true, nil
	}
	if collectRes.PolicyRejected || len(collectRes.Offers) == 0 {
		st.Status = "failed"
		st.Error = collectRes.Error
		st.UpdatedAt = collectRes.NowUnix
		return st, true, nil
	}

	rankedRes, err := acts.BuyerRankAndMatch(ctx, dealID, want, collectRes, eval.BypassPolicy, eval.ApprovedCapSats)
	if err != nil {
		return st, true, err
	}
	if rankedRes.NeedsEscalation {
		if !allowSuspend || rankedRes.Chosen == nil {
			return nil, false, nil
		}
		st.MatchAudit = rankedRes.MatchAudit
		approved, aErr := e.awaitBuyerApprovalDirect(ctx, acts, buyerApprovalReq{
			DealID:          dealID,
			Kind:            "escalation",
			Want:            want,
			Chosen:          rankedRes.Chosen,
			MatchAudit:      rankedRes.MatchAudit,
			Reason:          rankedRes.EscalationReason,
			MaxExtraSats:    rankedRes.Chosen.PriceSats,
			ApprovalTimeout: in.ApprovalTimeout,
		}, st)
		if aErr != nil || !approved {
			return st, true, aErr
		}
		eval.BypassPolicy = true
		if rankedRes.Chosen.PriceSats > eval.ApprovedCapSats {
			eval.ApprovedCapSats = rankedRes.Chosen.PriceSats
		}
	}
	if rankedRes.NoOffers {
		st.Status = "expired"
		st.Error = rankedRes.Error
		st.UpdatedAt = rankedRes.NowUnix
		return st, true, nil
	}
	if rankedRes.PolicyRejected || rankedRes.Chosen == nil {
		st.Status = "failed"
		st.MatchAudit = rankedRes.MatchAudit
		st.Error = rankedRes.Error
		st.UpdatedAt = rankedRes.NowUnix
		return st, true, nil
	}

	candidates := rankedRes.Candidates
	if len(candidates) == 0 {
		candidates = []bstack.OfferAd{*rankedRes.Chosen}
	}
	st.MatchAudit = rankedRes.MatchAudit

	for idx, cand := range candidates {
		done, resSt, cErr := e.executeBuyerCandidateDirect(ctx, buyerDirectAttempt{
			acts: acts, dealID: dealID, want: want, in: in, eval: eval,
			chosen: cand, attempt: idx + 1, hasNext: idx+1 < len(candidates), st: st,
		})
		if done || cErr != nil {
			return resSt, true, cErr
		}
	}
	return st, true, nil
}

func (e *Engine) awaitBuyerApprovalDirect(ctx context.Context, acts *workflowActivities, req buyerApprovalReq, st *DealState) (bool, error) {
	wc := e.WorkflowClient()
	if wc == nil {
		return false, errors.New("workflows: approval coordinator unavailable")
	}
	kind := req.Kind
	if kind == "" {
		kind = "policy"
	}
	apprID := fmt.Sprintf("appr-%s-%s", req.DealID, kind)
	sigToken := fmt.Sprintf("wf:%s:approval:%s", req.DealID, apprID)
	waitDur := req.ApprovalTimeout
	if waitDur <= 0 {
		waitDur = 15 * time.Minute
	}
	req.ApprID = apprID
	req.SigToken = sigToken
	req.TimeoutSec = max(int64(waitDur.Seconds()), 1)

	ch := wc.registerApprovalChannel(sigToken)
	defer wc.unregisterApprovalChannel(sigToken)

	nowUnix, err := acts.BuyerPersistApproval(ctx, req)
	if err != nil {
		return false, err
	}
	st.Status = "approval_pending"
	st.ApprovalID = apprID
	st.AwakeableID = sigToken
	st.Error = req.Reason + " [approvalId=" + apprID + "]"
	st.UpdatedAt = nowUnix
	e.publishDealEvent(req.DealID, "approval_pending")

	timer := time.NewTimer(waitDur)
	defer timer.Stop()

	select {
	case <-ctx.Done():
		return false, ctx.Err()
	case <-timer.C:
		expNow, pErr := acts.PersistDealState(ctx, store.DealRecord{
			DealID: req.DealID,
			Role:   "buyer",
			Status: "expired",
			Error:  "operator approval timed out",
		})
		if pErr != nil {
			log.Printf("market: persist approval timeout for %s: %v", req.DealID, pErr)
		}
		st.Status = "expired"
		st.Error = "operator approval timed out"
		st.UpdatedAt = expNow
		return false, nil
	case dec := <-ch:
		if !dec.Approved {
			if e.mem != nil && e.mem.DB() != nil {
				if _, mErr := e.mem.DB().MarkApprovalResolvedAwakeable(apprID, false); mErr != nil && !errors.Is(mErr, store.ErrApprovalNotPending) { //nolint:contextcheck // external non-ctx dependency
					log.Printf("market: mark approval %s denied: %v", apprID, mErr)
				}
			}
			denyMsg := dec.Reason
			if denyMsg == "" {
				denyMsg = "operator denied deal approval"
			}
			failNow, pErr := acts.PersistDealState(ctx, store.DealRecord{
				DealID: req.DealID,
				Role:   "buyer",
				Status: "failed",
				Error:  denyMsg,
			})
			if pErr != nil {
				log.Printf("market: persist approval denial for %s: %v", req.DealID, pErr)
			}
			st.Status = "failed"
			st.Error = denyMsg
			st.UpdatedAt = failNow
			return false, nil
		}
		if _, cErr := acts.BuyerConsumeResolvedApproval(ctx, req.DealID, apprID, req.Chosen != nil); cErr != nil {
			return false, cErr
		}
		if req.Chosen != nil {
			st.Status = "offered"
		} else {
			st.Status = "open"
		}
		st.Error = ""
		return true, nil
	}
}

func fanoutLookupOffersDirect(ctx context.Context, acts *workflowActivities, hosts []string, hrwKey, dealID, buyerPub string) []bstack.OfferAd {
	// DEV-13: in plane/lan-relay mode, query 1 deterministic HRW primary replica with failover
	// on transport error or empty result (O(1) on synced plane, resilient across unbridged/catching-up replicas);
	// keep parallel multi-host fan-out only in unicast mode.
	if discovery.TransportMode() != "unicast" && len(hosts) > 1 {
		var disc *discovery.Service
		if acts != nil && acts.eng != nil && acts.eng.getBroker() != nil {
			disc = acts.eng.getBroker().Discovery()
		}
		return discovery.HedgedLookupRendezvous(ctx, disc, hosts, hrwKey, 180*time.Millisecond, func(hCtx context.Context, hostURL string) ([]bstack.OfferAd, error) {
			return acts.LookupOffersSingleHost(hCtx, hostURL, dealID, buyerPub)
		})
	}
	var (
		mu   sync.Mutex
		seen = make(map[string]bool)
		out  []bstack.OfferAd
		wg   sync.WaitGroup
	)
	for _, h := range hosts {
		wg.Add(1)
		go func(hostURL string) {
			defer wg.Done()
			batch, lErr := acts.LookupOffersSingleHost(ctx, hostURL, dealID, buyerPub)
			if lErr != nil {
				return
			}
			mu.Lock()
			for _, off := range batch {
				if off.OfferID != "" && seen[off.OfferID] {
					continue
				}
				if off.OfferID != "" {
					seen[off.OfferID] = true
				}
				out = append(out, off)
			}
			mu.Unlock()
		}(h)
	}
	wg.Wait()
	return out
}

type buyerDirectAttempt struct {
	acts    *workflowActivities
	dealID  string
	want    bstack.WantAd
	in      BuyerDealInput
	eval    buyerPolicyEval
	chosen  bstack.OfferAd
	attempt int
	hasNext bool
	st      *DealState
}

func (e *Engine) executeBuyerCandidateDirect(ctx context.Context, a buyerDirectAttempt) (bool, *DealState, error) {
	chosenCopy := a.chosen
	a.st.ChosenOffer = &chosenCopy
	a.st.ChirpURL = a.chosen.ChirpURL
	if err := e.persistBuyerDirectOffer(ctx, a.acts, a.dealID, a.in.TargetShard, a.want, a.chosen); err != nil {
		return true, a.st, err
	}
	if a.chosen.PriceSats > 0 {
		done, err := e.reserveBuyerDirectCustody(ctx, a)
		if done || err != nil {
			return true, a.st, err
		}
		if a.st.Status == "retry_next" {
			a.st.Status = "open"
			return false, a.st, nil
		}
	}

	immediateClaim, done, err := e.payAndDeliverBuyerDirect(ctx, a)
	if done || err != nil {
		return true, a.st, err
	}
	if a.st.Status == "retry_next" {
		a.st.Status = "open"
		return false, a.st, nil
	}

	if immediateClaim == nil {
		ds, wErr := e.awaitBuyerDirectClaim(ctx, a)
		return true, ds, wErr
	}
	return e.verifyAndCommitBuyerDirect(ctx, a, *immediateClaim)
}

func (e *Engine) persistBuyerDirectOffer(ctx context.Context, acts *workflowActivities, dealID, targetShard string, want bstack.WantAd, chosen bstack.OfferAd) error {
	wantRaw, _ := json.Marshal(want)
	chosenRaw, mErr := json.Marshal(chosen)
	if mErr != nil {
		return mErr
	}
	_, pErr := acts.PersistDealState(ctx, store.DealRecord{
		DealID:          dealID,
		Role:            "buyer",
		Status:          "offered",
		Shard:           targetShard,
		WantJSON:        wantRaw,
		ChosenOfferJSON: chosenRaw,
		CounterpartyPub: chosen.Pub,
		PriceSats:       chosen.PriceSats,
		ChirpURL:        chosen.ChirpURL,
	})
	return pErr
}

func (e *Engine) reserveBuyerDirectCustody(ctx context.Context, a buyerDirectAttempt) (bool, error) {
	res, cErr := a.acts.CustodyReserve(ctx, CustodyReserveInput{
		OperationID:     a.dealID,
		Attempt:         a.attempt,
		SellerPub:       a.chosen.Pub,
		Domains:         a.want.Domains,
		AmountSats:      a.chosen.PriceSats,
		BypassPolicy:    a.eval.BypassPolicy,
		ApprovedCapSats: a.eval.ApprovedCapSats,
	})
	if cErr != nil {
		return true, cErr
	}
	if res.Approved {
		return false, nil
	}
	if a.hasNext && !res.KillSwitch {
		a.st.Status = "retry_next"
		return false, nil
	}
	failNow, pErr := a.acts.PersistDealState(ctx, store.DealRecord{
		DealID: a.dealID,
		Role:   "buyer",
		Status: "failed",
		Error:  "custody reservation denied: " + res.Reason,
	})
	if pErr != nil {
		log.Printf("market: persist custody-denied buyer deal %s: %v", a.dealID, pErr)
	}
	a.st.Status = "failed"
	a.st.Error = "custody reservation denied: " + res.Reason
	a.st.UpdatedAt = failNow
	return true, nil
}

func (e *Engine) payAndDeliverBuyerDirect(ctx context.Context, a buyerDirectAttempt) (*ClaimSignal, bool, error) {
	if a.chosen.PayAddress == "" && a.chosen.PayIdentityKey == "" {
		return nil, false, nil
	}
	payRes, pErr := a.acts.BuyerBroadcastPayment(ctx, a.dealID, a.chosen)
	if pErr != nil {
		return nil, true, pErr
	}
	if payRes.PreBroadcastErr != "" {
		return nil, e.handleBuyerDirectPreBroadcastErr(ctx, a, payRes.PreBroadcastErr), nil
	}
	if payRes.TxID != "" {
		a.st.PaymentTxID = payRes.TxID
		a.st.Status = "paid_awaiting_reveal"
		a.st.UpdatedAt = payRes.NowUnix
		if payRes.EscrowTxID != "" {
			a.st.EscrowTxID = payRes.EscrowTxID
			if _, aErr := a.acts.ArmEscrowGuardian(ctx, EscrowGuardianInput{
				DealID:      a.dealID,
				EscrowTxID:  payRes.EscrowTxID,
				RefundAfter: payRes.EscrowRefundAfter,
			}); aErr != nil {
				log.Printf("market: CRITICAL arm escrow guardian %s (%s): %v", a.dealID, payRes.EscrowTxID, aErr)
			}
		}
	}
	delivRes, dErr := a.acts.BuyerDeliverPurchase(ctx, a.dealID, a.chosen, payRes)
	if dErr == nil && delivRes.DeliveryErr == "" {
		return delivRes.ImmediateClaim, false, nil
	}
	errMsg := delivRes.DeliveryErr
	if dErr != nil && errMsg == "" {
		errMsg = dErr.Error()
	}
	if a.st.EscrowTxID == "" && payRes.DeferredNoSend {
		var stErr directPurchaseStatusError
		if errors.As(dErr, &stErr) && stErr.statusCode >= 400 && stErr.statusCode < 500 {
			failNow, rErr := a.acts.BuyerRecordDeliveryFailure(ctx, a.dealID, a.chosen.Pub, errMsg)
			if rErr != nil {
				log.Printf("market: record delivery failure for buyer deal %s: %v", a.dealID, rErr)
			}
			a.st.Status = "failed"
			a.st.Error = "purchase delivery refused pre-broadcast: " + errMsg
			a.st.UpdatedAt = failNow
			return nil, true, nil
		}
	}
	// Payment tx was already broadcast (or outcome uncertain): NEVER mark deal "failed" or strand sats!
	// Leave Status = "paid_awaiting_reveal" and let RetryPendingPurchaseDeliveries complete delivery.
	a.st.Status = "paid_awaiting_reveal"
	a.st.Error = "purchase delivery pending retry: " + errMsg
	if _, pErr := a.acts.PersistDealState(ctx, store.DealRecord{
		DealID: a.dealID,
		Role:   "buyer",
		Status: "paid_awaiting_reveal",
		Error:  a.st.Error,
	}); pErr != nil {
		log.Printf("market: persist paid_awaiting_reveal %s: %v", a.dealID, pErr)
	}
	return nil, false, nil
}

func (e *Engine) handleBuyerDirectPreBroadcastErr(ctx context.Context, a buyerDirectAttempt, preErr string) bool {
	if a.chosen.PriceSats > 0 {
		if _, rErr := a.acts.CustodyRelease(ctx, CustodyReleaseInput{OperationID: a.dealID, Attempt: a.attempt}); rErr != nil {
			log.Printf("market: custody release %s attempt %d: %v", a.dealID, a.attempt, rErr)
		}
	}
	if a.hasNext {
		a.st.Status = "retry_next"
		return false
	}
	failNow, pErr := a.acts.PersistDealState(ctx, store.DealRecord{
		DealID: a.dealID,
		Role:   "buyer",
		Status: "failed",
		Error:  "payment failed: " + preErr,
	})
	if pErr != nil {
		log.Printf("market: persist payment-failed buyer deal %s: %v", a.dealID, pErr)
	}
	a.st.Status = "failed"
	a.st.Error = "payment failed: " + preErr
	a.st.UpdatedAt = failNow
	return true
}

func (e *Engine) awaitBuyerDirectClaim(ctx context.Context, a buyerDirectAttempt) (*DealState, error) {
	waitDur := a.in.WaitTimeout
	if waitDur <= 0 {
		waitDur = 30 * time.Second
	}
	var claimCh <-chan ClaimSignal
	if wc := e.WorkflowClient(); wc != nil {
		claimCh = wc.buyerClaimChannel(a.dealID)
	}
	var evCh <-chan eventbus.Event
	if e.mem != nil && e.mem.EventBus() != nil {
		if sub := e.mem.EventBus().Subscribe([]string{"deal:" + a.dealID}, 8); sub != nil {
			evCh = sub.Events()
			defer sub.Close()
		}
	}
	deadline := time.NewTimer(waitDur)
	defer deadline.Stop()
	// DEV-13: wait purely on EventBus "deal:<id>" or claimCh wakeups when subscribed (zero 25ms spin ticker);
	// only allocate a 100ms fallback ticker when EventBus is unavailable.
	var fallbackCh <-chan time.Time
	if evCh == nil {
		fb := time.NewTicker(100 * time.Millisecond)
		defer fb.Stop()
		fallbackCh = fb.C
	}
	for {
		if ds, settled := e.checkBuyerDealSettled(a.dealID); settled { //nolint:contextcheck // external non-ctx dependency
			return ds, nil
		}
		select {
		case <-ctx.Done():
			return a.st, ctx.Err()
		case sig := <-claimCh:
			_, ds, vErr := e.verifyAndCommitBuyerDirect(ctx, a, sig)
			return ds, vErr
		case <-deadline.C:
			expNow, rErr := a.acts.BuyerRecordClaimExpired(ctx, a.dealID, a.chosen.Pub, a.st.PaymentTxID != "")
			if rErr != nil {
				log.Printf("market: record claim expired for buyer deal %s: %v", a.dealID, rErr)
			}
			if a.st.PaymentTxID != "" {
				if _, fErr := e.EmitAndBroadcastUnilateralFault(ctx, a.dealID, reputation.FaultNonDeliveryTimeout, []byte("claim_timeout")); fErr != nil {
					log.Printf("market: unilateral fault emit (timeout) %s: %v", a.dealID, fErr)
				}
			}
			a.st.Status = "expired"
			a.st.Error = "timed out waiting for seller claim reveal"
			a.st.UpdatedAt = expNow
			return a.st, nil
		case <-evCh:
		case <-fallbackCh:
		}
	}
}

func (e *Engine) checkBuyerDealSettled(dealID string) (*DealState, bool) {
	if e.mem != nil && e.mem.DB() != nil {
		if rec, gErr := e.mem.DB().GetDeal(dealID); gErr == nil && rec.Status == "settled" {
			ds := dealStateFromRecord(rec)
			return &ds, true
		}
	}
	return nil, false
}

func (e *Engine) verifyAndCommitBuyerDirect(ctx context.Context, a buyerDirectAttempt, claim ClaimSignal) (bool, *DealState, error) {
	verRes, err := a.acts.BuyerVerifyAndCommit(ctx, buyerVerifyInput{
		DealID: a.dealID, Want: a.want, TargetShard: a.in.TargetShard, Chosen: a.chosen,
		PaymentTxID: a.st.PaymentTxID, MatchAudit: a.st.MatchAudit, Sig: claim,
	})
	if err != nil {
		return true, a.st, err
	}
	if verRes.FailedReason != "" {
		return handleBuyerDirectVerifyFailure(ctx, a, verRes)
	}
	if a.st.EscrowTxID != "" {
		if _, dErr := a.acts.DisarmEscrowGuardian(ctx, a.st.EscrowTxID); dErr != nil {
			log.Printf("market: disarm escrow guardian %s: %v", a.st.EscrowTxID, dErr)
		}
	}
	a.st.ClaimTxID = claim.ClaimTxID
	a.st.Shard = verRes.TargetShard
	a.st.DeliveredTxt = verRes.DeliveredText
	a.st.DealReceipt = verRes.DealReceipt
	a.st.Status = "settled"
	a.st.Error = ""
	a.st.UpdatedAt = verRes.NowUnix
	return true, a.st, nil
}

func handleBuyerDirectVerifyFailure(ctx context.Context, a buyerDirectAttempt, verRes buyerVerifyResult) (bool, *DealState, error) {
	if a.st.PaymentTxID == "" && a.hasNext {
		if a.chosen.PriceSats > 0 {
			if _, rErr := a.acts.CustodyRelease(ctx, CustodyReleaseInput{OperationID: a.dealID, Attempt: a.attempt}); rErr != nil {
				log.Printf("market: custody release %s attempt %d: %v", a.dealID, a.attempt, rErr)
			}
		}
		return false, a.st, nil
	}
	if _, vfErr := a.acts.BuyerRecordVerifyFailure(ctx, a.dealID, a.chosen.Pub, verRes.FailedReason); vfErr != nil {
		return true, a.st, vfErr
	}
	if a.st.PaymentTxID != "" {
		if _, fErr := a.acts.eng.EmitAndBroadcastUnilateralFault(ctx, a.dealID, reputation.FaultCorruptPayload, []byte(verRes.FailedReason)); fErr != nil {
			log.Printf("market: unilateral fault emit (corrupt) %s: %v", a.dealID, fErr)
		}
	}
	a.st.Status = "failed"
	a.st.Error = verRes.FailedReason
	a.st.UpdatedAt = verRes.NowUnix
	return true, a.st, nil
}

// Want publishes a signed WantAd across active hubs, collects & ranks verified offers,
// executes AtomicBEEF payment (direct HTTP or NAT bbox fallback), verifies the revealed
// BRC-369 content key + remote CHIRP closure + SPV Merkle ProofBundle, and commits the knowledge!
// Execution runs durably through the embedded pure-Go go-workflows BuyerDealWorkflow (or zero-overhead
// in-process fast path when NEKTAR_FAST_DEALS=1 and no suspension gate is needed).
func (b *Broker) Want(ctx context.Context, req WantRequest) (*store.DealRecord, error) {
	if len(req.Domains) == 0 {
		req.Domains = []string{"ops"}
	}
	if strings.TrimSpace(req.Question) == "" {
		return nil, errors.New("market: question is required")
	}
	if err := nmu.ValidateWantFilters(req.MinGrade, req.FreshnessClass, req.RequiredRights, req.PricingMode); err != nil {
		return nil, err
	}
	if req.MaxSats == 0 {
		req.MaxSats = b.resolveWantAutoBidSats(req) //nolint:contextcheck // external non-ctx dependency
	}
	if len(b.disc.ActiveHosts()) == 0 { //nolint:contextcheck // external non-ctx dependency
		return nil, errors.New("market: no active hub hosts configured (join a hub first)")
	}

	wantDomains := ExpandDomainsWithCorrelations(ctx, b.Matcher(), req.Domains, req.Question, b.ActiveNetworkTopics()) //nolint:contextcheck // external non-ctx dependency
	if len(wantDomains) > bstack.MaxDomains {
		wantDomains = wantDomains[:bstack.MaxDomains]
	}
	wantID := fmt.Sprintf("want-%s-%s", shortPub(b.PubHex()), randIDHex())
	reqZK := req.RequireZK || req.ZKOnChain
	if !reqZK && b.engine != nil && b.engine.Policy() != nil && b.engine.Policy().AutonomyConfig().RequireZK {
		reqZK = true
	}
	var zkNonceHex string
	if reqZK || req.ZKOnChain || req.ZKMinUnits > 0 {
		var nb [16]byte
		if _, rErr := rand.Read(nb[:]); rErr != nil {
			return nil, fmt.Errorf("market: sample zkNonce: %w", rErr)
		}
		zkNonceHex = hex.EncodeToString(nb[:])
	}
	want := bstack.WantAd{
		WantID:            wantID,
		Pub:               b.PubHex(),
		Net:               b.mem.Chain().Network(),
		Domains:           wantDomains,
		Query:             req.Question,
		OntologyID:        strings.ToLower(strings.TrimSpace(req.OntologyID)),
		MaxSats:           req.MaxSats,
		MinGrade:          string(nmu.NormalizeGrade(req.MinGrade)),
		MaxSatsPer1kUnits: req.MaxSatsPer1kUnits,
		FreshnessClass:    string(nmu.NormalizeFreshness(req.FreshnessClass)),
		RequiredRights:    string(nmu.NormalizeRights(req.RequiredRights)),
		PricingMode:       string(nmu.NormalizePricingMode(req.PricingMode)),
		Revision:          1,
		Exp:               time.Now().Add(30 * time.Minute).UnixMilli(),
		RequireZK:         reqZK,
		ZKOnChain:         req.ZKOnChain,
		ZKMinUnits:        req.ZKMinUnits,
		ZKNonce:           zkNonceHex,
	}

	if err := b.syncAndCheckWantPolicy(); err != nil { //nolint:contextcheck // external non-ctx dependency
		return nil, err
	}

	dealInput := BuyerDealInput{
		Want:               want,
		TargetShard:        req.TargetShard,
		CollectTimeout:     req.CollectTimeout,
		WaitTimeout:        5 * time.Minute,
		StandingTTL:        time.Duration(req.StandingTTLSeconds) * time.Second,
		ApprovedOverrideID: req.ApprovedOverrideID,
	}
	useDirect := os.Getenv("NEKTAR_FAST_DEALS") != "0" &&
		b.engine != nil &&
		b.Matcher() == nil &&
		dealInput.StandingTTL <= 0 &&
		!want.RequireZK &&
		!want.ZKOnChain
	if (useDirect || os.Getenv("NEKTAR_FAST_DEALS") == "1") && b.engine != nil && b.Matcher() == nil && dealInput.StandingTTL <= 0 {
		if rec, handled, dErr := b.tryDirectBuyerDeal(ctx, wantID, dealInput); handled {
			return rec, dErr
		}
	}
	return b.runWorkflowBuyerDeal(ctx, wantID, dealInput)
}

func (b *Broker) resolveWantAutoBidSats(req WantRequest) uint64 {
	var maxPolicyDeal uint64 = 500
	if b.engine != nil && b.engine.Policy() != nil {
		_, mpd, _, _, _, _, _ := b.engine.Policy().Snapshot()
		if mpd > 0 {
			maxPolicyDeal = mpd
		}
	}
	estTok := req.EstTokensSaved
	if estTok == 0 {
		qTok := uint64(DefaultTokenCounter().CountTokens(req.Question))
		estTok = DefaultEstimatedReasoningTokens + qTok*10
	}
	bid := ComputeAutoBidSats(ArbitrageBidInput{
		EstTokensSaved:    estTok,
		MaxPolicyDealSats: maxPolicyDeal,
		SellerBonded:      true,
	})
	return bid.MaxBidSats
}

func (b *Broker) syncAndCheckWantPolicy() error {
	if b.engine == nil || b.engine.Policy() == nil {
		return nil
	}
	if err := b.engine.Policy().Refresh(); err != nil {
		return err
	}
	if kill, _, _, _, _, _, _ := b.engine.Policy().Snapshot(); kill {
		return errors.New("market: operator kill switch is engaged")
	}
	return nil
}

func (b *Broker) tryDirectBuyerDeal(ctx context.Context, wantID string, dealInput BuyerDealInput) (*store.DealRecord, bool, error) {
	st, handled, dErr := b.engine.ExecuteBuyerDealDirect(ctx, wantID, dealInput)
	if !handled {
		return nil, false, nil
	}
	if st != nil && (st.Status == "failed" || st.Status == "expired") {
		return dealStateToRecord(wantID, st), true, dErr
	}
	if rec, gErr := b.mem.DB().GetDeal(wantID); gErr == nil { //nolint:contextcheck // external non-ctx dependency
		return &rec, true, dErr
	}
	if dErr != nil {
		return nil, true, dErr
	}
	return dealStateToRecord(wantID, st), true, nil
}

func dealStateToRecord(wantID string, st *DealState) *store.DealRecord {
	return &store.DealRecord{
		DealID:        wantID,
		Role:          "buyer",
		Status:        st.Status,
		Shard:         st.Shard,
		PaymentTxID:   st.PaymentTxID,
		DeliveredText: st.DeliveredTxt,
		Error:         st.Error,
	}
}

func (b *Broker) runWorkflowBuyerDeal(ctx context.Context, wantID string, dealInput BuyerDealInput) (*store.DealRecord, error) {
	wc, err := b.EnsureWorkflowClient() //nolint:contextcheck // external non-ctx dependency
	if err != nil {
		return nil, err
	}

	// Subscribe to EventBus "deal:<wantID>" BEFORE starting workflow so approval_pending wakes in 0ms with zero polling (PERF-12)!
	var dealCh <-chan eventbus.Event
	if b.mem != nil && b.mem.EventBus() != nil {
		if sub := b.mem.EventBus().Subscribe([]string{"deal:" + wantID}, 16); sub != nil {
			dealCh = sub.Events()
			defer sub.Close()
		}
	}

	if _, err := wc.StartBuyerDealAsync(ctx, wantID, dealInput); err != nil {
		return nil, err
	}

	attachCtx, attachCancel := context.WithCancel(ctx)
	defer attachCancel()
	type attachRes struct {
		st  *DealState
		err error
	}
	attachCh := make(chan attachRes, 1)
	b.wg.Go(func() {
		st, aErr := wc.AttachBuyerDeal(attachCtx, wantID)
		attachCh <- attachRes{st: st, err: aErr}
	})

	var fallbackCh <-chan time.Time
	if dealCh == nil {
		fb := time.NewTicker(100 * time.Millisecond)
		defer fb.Stop()
		fallbackCh = fb.C
	}

	for {
		select {
		case ar := <-attachCh:
			if rec, gErr := b.mem.DB().GetDeal(wantID); gErr == nil { //nolint:contextcheck // external non-ctx dependency
				return &rec, nil
			}
			if ar.err != nil {
				return nil, ar.err
			}
			return dealStateToRecord(wantID, ar.st), nil
		case <-dealCh:
			if rec, gErr := b.mem.DB().GetDeal(wantID); gErr == nil && rec.Status == "approval_pending" { //nolint:contextcheck // external non-ctx dependency
				return &rec, nil
			}
		case <-fallbackCh:
			if rec, gErr := b.mem.DB().GetDeal(wantID); gErr == nil && rec.Status == "approval_pending" { //nolint:contextcheck // external non-ctx dependency
				return &rec, nil
			}
		case <-ctx.Done():
			if rec, gErr := b.mem.DB().GetDeal(wantID); gErr == nil { //nolint:contextcheck // external non-ctx dependency
				return &rec, ctx.Err()
			}
			return nil, ctx.Err()
		}
	}
}
