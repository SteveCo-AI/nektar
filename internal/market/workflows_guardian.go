package market

import (
	"context"
	"errors"
	"strings"
	"time"

	"github.com/cschleiden/go-workflows/workflow"
)

const escrowGuardianStatePrefix = "escrow_guardian_state_v1:"

// EscrowGuardianInput starts a durable EscrowGuardianWorkflow (keyed by "escrow-"+escrowTxID)
// that guarantees DisclosureSale buyer key extraction or Refund() automatically once RefundAfter elapses,
// even across multi-week locktimes, laptop sleeps, or process restarts (RT-8: zero artificial loop cap).
type EscrowGuardianInput struct {
	DealID                      string               `json:"dealId"`
	EscrowTxID                  string               `json:"escrowTxid"`
	RefundAfter                 uint64               `json:"refundAfter"`  // block height (<500M) or unix timestamp (>=500M)
	CheckEveryMs                int64                `json:"checkEveryMs"` // optional override for tests (default 60s)
	ResumeState                 *EscrowGuardianState `json:"resumeState,omitempty"`
	MaxIterationsBeforeRollover int                  `json:"maxIterationsBeforeRollover,omitempty"`
}

// EscrowGuardianState tracks the durable lifecycle of an EscrowGuardianWorkflow.
type EscrowGuardianState struct {
	DealID      string `json:"dealId"`
	EscrowTxID  string `json:"escrowTxid"`
	RefundAfter uint64 `json:"refundAfter"`
	Status      string `json:"status"` // watching | claimed | key_extracted | refunded | failed
	RefundTxID  string `json:"refundTxid,omitempty"`
	Error       string `json:"error,omitempty"`
	UpdatedAt   int64  `json:"updatedAt"`
}

type escrowCheckResult struct {
	NowUnix            int64  `json:"nowUnix"`
	Done               bool   `json:"done"`
	Status             string `json:"status"`
	RefundTxID         string `json:"refundTxid,omitempty"`
	ExtractedKeyHex    string `json:"extractedKeyHex,omitempty"`
	ExtractedClaimTxID string `json:"extractedClaimTxid,omitempty"`
	NextWaitSec        int64  `json:"nextWaitSec"`
	Error              string `json:"error,omitempty"`
}

func EscrowGuardianWorkflow(ctx workflow.Context, in EscrowGuardianInput) (EscrowGuardianState, error) {
	var acts *workflowActivities
	instID := workflow.WorkflowInstance(ctx).InstanceID
	escTxID := strings.TrimPrefix(instID, escrowWorkflowPrefix)
	if escTxID == "" {
		escTxID = in.EscrowTxID
	}
	checkEvery := 60 * time.Second
	if in.CheckEveryMs > 0 {
		checkEvery = time.Duration(in.CheckEveryMs) * time.Millisecond
	}

	claimedCh := workflow.NewSignalChannel[bool](ctx, "claimed")

	const defaultGuardianRolloverIterations = 256
	maxRollover := in.MaxIterationsBeforeRollover
	if maxRollover <= 0 {
		maxRollover = defaultGuardianRolloverIterations
	}

	var st EscrowGuardianState
	if in.ResumeState != nil {
		st = *in.ResumeState
		st.EscrowTxID = escTxID
	} else {
		st = EscrowGuardianState{
			DealID:      in.DealID,
			EscrowTxID:  escTxID,
			RefundAfter: in.RefundAfter,
			Status:      "watching",
			UpdatedAt:   workflow.Now(ctx).Unix(),
		}
		if _, err := workflow.ExecuteActivity[bool](ctx, singleAttemptActivityOpts(), acts.EscrowGuardianSaveState, st).Get(ctx); err != nil {
			workflow.Logger(ctx).Warn("market: save initial escrow guardian state failed", "escrowTxid", escTxID, "err", err)
		}
	}

	// Loop durably without any artificial ceiling (RT-8), compacting workflows.sqlite history via ContinueAsNew (RFC-003).
	for loopIter := 0; ; loopIter++ {
		if loopIter >= maxRollover {
			// Drain claimedCh before ContinueAsNew so a queued claimed signal is never lost across rollover.
			if v, ok := claimedCh.ReceiveNonBlocking(); ok && v {
				return finishEscrowGuardianClaimed(ctx, acts, st)
			}
			stCopy := st
			nextIn := in
			nextIn.ResumeState = &stCopy
			return st, workflow.ContinueAsNew(ctx, nextIn)
		}
		chk, err := workflow.ExecuteActivity[escrowCheckResult](ctx, dealActivityOpts(), acts.EscrowGuardianCheck, in.DealID, escTxID, in.RefundAfter, int64(checkEvery.Seconds())).Get(ctx)
		if err != nil {
			return st, err
		}

		st.UpdatedAt = chk.NowUnix
		st.Error = chk.Error
		if chk.Done {
			return finishEscrowGuardianDone(ctx, acts, st, in.DealID, chk)
		}
		if _, sErr := workflow.ExecuteActivity[bool](ctx, singleAttemptActivityOpts(), acts.EscrowGuardianSaveState, st).Get(ctx); sErr != nil {
			workflow.Logger(ctx).Warn("market: save escrow guardian state failed", "escrowTxid", escTxID, "err", sErr)
		}

		waitDur := computeGuardianSleepDuration(chk.NextWaitSec, in.CheckEveryMs)
		if awaitEscrowClaimedSignal(ctx, claimedCh, waitDur) {
			return finishEscrowGuardianClaimed(ctx, acts, st)
		}
	}
}

func finishEscrowGuardianClaimed(ctx workflow.Context, acts *workflowActivities, st EscrowGuardianState) (EscrowGuardianState, error) {
	st.Status = "claimed"
	st.UpdatedAt = workflow.Now(ctx).Unix()
	if _, sErr := workflow.ExecuteActivity[bool](ctx, dealActivityOpts(), acts.EscrowGuardianSaveState, st).Get(ctx); sErr != nil {
		return st, sErr
	}
	return st, nil
}

func finishEscrowGuardianDone(ctx workflow.Context, acts *workflowActivities, st EscrowGuardianState, dealID string, chk escrowCheckResult) (EscrowGuardianState, error) {
	if chk.Status == "key_extracted" && chk.ExtractedKeyHex != "" && dealID != "" {
		if _, dErr := workflow.ExecuteActivity[bool](ctx, dealActivityOpts(), acts.EscrowGuardianDeliverExtractedKey, dealID, ClaimSignal{
			ClaimTxID:     chk.ExtractedClaimTxID,
			ContentKeyHex: chk.ExtractedKeyHex,
		}).Get(ctx); dErr != nil {
			return st, dErr
		}
	}
	st.Status = chk.Status
	st.RefundTxID = chk.RefundTxID
	if _, sErr := workflow.ExecuteActivity[bool](ctx, dealActivityOpts(), acts.EscrowGuardianSaveState, st).Get(ctx); sErr != nil {
		return st, sErr
	}
	return st, nil
}

func computeGuardianSleepDuration(nextWaitSec, checkEveryMs int64) time.Duration {
	waitDur := time.Duration(nextWaitSec) * time.Second
	if waitDur <= 0 {
		waitDur = time.Second
	}
	if checkEveryMs > 0 && time.Duration(checkEveryMs)*time.Millisecond < waitDur {
		waitDur = time.Duration(checkEveryMs) * time.Millisecond
	}
	return waitDur
}

func awaitEscrowClaimedSignal(ctx workflow.Context, claimedCh workflow.Channel[bool], waitDur time.Duration) bool {
	tCtx, cancelTimer := workflow.WithCancel(ctx)
	timerFut := workflow.ScheduleTimer(tCtx, waitDur)
	claimed := false
	workflow.Select(ctx,
		workflow.Receive(claimedCh, func(_ workflow.Context, v bool, ok bool) {
			cancelTimer()
			if ok && v {
				claimed = true
			}
		}),
		workflow.Await(timerFut, func(_ workflow.Context, _ workflow.Future[any]) {
		}),
	)
	cancelTimer()
	return claimed
}

func (a *workflowActivities) EscrowGuardianSaveState(_ context.Context, st EscrowGuardianState) (bool, error) {
	if err := a.eng.saveEscrowGuardianState(st); err != nil { //nolint:contextcheck // external non-ctx dependency
		return false, err
	}
	return true, nil
}

func (a *workflowActivities) EscrowGuardianDeliverExtractedKey(ctx context.Context, dealID string, sig ClaimSignal) (bool, error) {
	if wc := a.eng.WorkflowClient(); wc != nil {
		return wc.DeliverBuyerKey(ctx, dealID, sig)
	}
	if a.eng.mem != nil && a.eng.mem.DB() != nil {
		if rec, err := a.eng.mem.DB().GetDeal(dealID); err == nil { //nolint:contextcheck // external non-ctx dependency
			return a.eng.recoverLateBuyerClaim(ctx, rec, sig)
		}
	}
	return false, nil
}

func (a *workflowActivities) EscrowGuardianCheck(ctx context.Context, dealID, escTxID string, refundAfter uint64, defaultWaitSec int64) (escrowCheckResult, error) {
	return a.eng.escrowGuardianCheck(ctx, dealID, escTxID, refundAfter, defaultWaitSec), nil
}

func (e *Engine) escrowGuardianCheck(ctx context.Context, dealID, escTxID string, refundAfter uint64, defaultWaitSec int64) escrowCheckResult {
	now := time.Now().Unix()
	if e.mem == nil || e.mem.DB() == nil || e.mem.Chain() == nil {
		return escrowCheckResult{NowUnix: now, Done: true, Status: "failed", Error: "memory/chain unavailable"}
	}
	if res, done := e.checkTerminalEscrowDeal(dealID, now); done { //nolint:contextcheck // external non-ctx dependency
		return res
	}
	waitSec := defaultWaitSec
	if waitSec <= 0 {
		waitSec = 60
	}
	rep, rErr := ReconcileSingleEscrowObligation(ctx, e.mem.DB(), e.mem.Chain(), dealID, escTxID, now)
	if rErr != nil {
		return escrowCheckResult{NowUnix: now, NextWaitSec: waitSec, Error: rErr.Error()}
	}
	if res, handled := classifyEscrowReconcileReport(rep, now, waitSec); handled {
		return res
	}
	waitSec = e.nextEscrowGuardianWait(ctx, refundAfter, now, waitSec)
	return escrowCheckResult{NowUnix: now, Done: false, Status: "watching", NextWaitSec: waitSec}
}

func (e *Engine) checkTerminalEscrowDeal(dealID string, now int64) (escrowCheckResult, bool) {
	if dealID == "" {
		return escrowCheckResult{}, false
	}
	d, dErr := e.mem.DB().GetDeal(dealID)
	if dErr != nil {
		return escrowCheckResult{}, false
	}
	switch d.Status {
	case "settled":
		return escrowCheckResult{NowUnix: now, Done: true, Status: "claimed"}, true
	case "refunded":
		return escrowCheckResult{NowUnix: now, Done: true, Status: "refunded"}, true
	case "key_extracted_onchain":
		return escrowCheckResult{NowUnix: now, Done: true, Status: "key_extracted", ExtractedKeyHex: d.ClaimKeyHex}, true
	default:
		return escrowCheckResult{}, false
	}
}

func classifyEscrowReconcileReport(rep ObligationReconcileReport, now, waitSec int64) (escrowCheckResult, bool) {
	if rep.KeysExtractedOnChain > 0 {
		return escrowCheckResult{
			NowUnix:            now,
			Done:               true,
			Status:             "key_extracted",
			ExtractedKeyHex:    rep.ExtractedKeyHex,
			ExtractedClaimTxID: rep.ExtractedClaimTxID,
		}, true
	}
	if rep.RefundsSettled > 0 {
		refTx := ""
		if len(rep.RefundTxIDs) > 0 {
			refTx = rep.RefundTxIDs[0]
		}
		return escrowCheckResult{NowUnix: now, Done: true, Status: "refunded", RefundTxID: refTx}, true
	}
	if rep.RefundsBroadcast > 0 || rep.RefundPendingTxID != "" {
		refTx := rep.RefundPendingTxID
		if refTx == "" && len(rep.RefundTxIDs) > 0 {
			refTx = rep.RefundTxIDs[0]
		}
		return escrowCheckResult{NowUnix: now, Done: false, Status: "refund_broadcast", RefundTxID: refTx, NextWaitSec: waitSec}, true
	}
	return escrowCheckResult{}, false
}

func (e *Engine) nextEscrowGuardianWait(ctx context.Context, refundAfter uint64, now, waitSec int64) int64 {
	if refundAfter >= 500_000_000 && int64(refundAfter) > now {
		if rem := int64(refundAfter) - now; rem > waitSec {
			return rem
		}
		return waitSec
	}
	if refundAfter == 0 || refundAfter >= 500_000_000 {
		return waitSec
	}
	curHeight, hErr := e.mem.Chain().Height(ctx)
	if hErr != nil || uint64(curHeight) >= refundAfter {
		return waitSec
	}
	est := min(int64(refundAfter-uint64(curHeight))*60, 600)
	if est > waitSec {
		return est
	}
	return waitSec
}

func (e *Engine) saveEscrowGuardianState(st EscrowGuardianState) error {
	if e == nil || e.mem == nil || e.mem.DB() == nil || st.EscrowTxID == "" {
		return nil
	}
	return e.mem.DB().SetJSON(escrowGuardianStatePrefix+st.EscrowTxID, st)
}

func (e *Engine) GetEscrowGuardianState(escrowTxID string) (*EscrowGuardianState, error) {
	if e == nil || e.mem == nil || e.mem.DB() == nil || strings.TrimSpace(escrowTxID) == "" {
		return nil, errors.New("market: escrow guardian state unavailable")
	}
	var st EscrowGuardianState
	ok, err := e.mem.DB().GetJSON(escrowGuardianStatePrefix+strings.TrimSpace(escrowTxID), &st)
	if err != nil {
		return nil, err
	}
	if !ok || st.EscrowTxID == "" {
		return nil, errors.New("market: escrow guardian not found")
	}
	return &st, nil
}
