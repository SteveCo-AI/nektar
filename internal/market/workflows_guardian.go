package market

import (
	"context"
	"errors"
	"log"
	"strings"
	"time"
)

const escrowGuardianStatePrefix = "escrow_guardian_state_v1:"

// EscrowGuardianInput configures a persistent single-SQLite DisclosureSale EscrowGuardian
// that extracts the on-chain content key or broadcasts Refund() once RefundAfter elapses.
type EscrowGuardianInput struct {
	DealID                      string               `json:"dealId"`
	EscrowTxID                  string               `json:"escrowTxid"`
	RefundAfter                 uint64               `json:"refundAfter"`  // block height (<500M) or unix timestamp (>=500M)
	CheckEveryMs                int64                `json:"checkEveryMs"` // optional override for tests (default 60s)
	ResumeState                 *EscrowGuardianState `json:"resumeState,omitempty"`
	MaxIterationsBeforeRollover int                  `json:"maxIterationsBeforeRollover,omitempty"`
}

// EscrowGuardianState tracks the durable lifecycle of an EscrowGuardian in nektar.sqlite KV.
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

func (e *Engine) runEscrowGuardian(ctx context.Context, escTxID string, in EscrowGuardianInput, claimedCh <-chan bool) (EscrowGuardianState, error) {
	acts := &workflowActivities{eng: e}
	if escTxID == "" {
		escTxID = in.EscrowTxID
	}
	checkEvery := 60 * time.Second
	if in.CheckEveryMs > 0 {
		checkEvery = time.Duration(in.CheckEveryMs) * time.Millisecond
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
			UpdatedAt:   time.Now().Unix(),
		}
		if err := e.saveEscrowGuardianState(st); err != nil {
			log.Printf("market: save initial escrow guardian state %s: %v", escTxID, err)
		}
	}

	for {
		select {
		case <-ctx.Done():
			return st, ctx.Err()
		case v, ok := <-claimedCh:
			if ok && v {
				return e.finishEscrowGuardianClaimed(st)
			}
		default:
		}

		chk := e.escrowGuardianCheck(ctx, in.DealID, escTxID, in.RefundAfter, int64(checkEvery.Seconds()))
		st.UpdatedAt = chk.NowUnix
		st.Error = chk.Error
		if chk.Done {
			return e.finishEscrowGuardianDone(ctx, acts, st, in.DealID, chk)
		}
		if err := e.saveEscrowGuardianState(st); err != nil {
			log.Printf("market: save escrow guardian state %s: %v", escTxID, err)
		}

		waitDur := computeGuardianSleepDuration(chk.NextWaitSec, in.CheckEveryMs)
		timer := time.NewTimer(waitDur)
		select {
		case <-ctx.Done():
			timer.Stop()
			return st, ctx.Err()
		case v, ok := <-claimedCh:
			timer.Stop()
			if ok && v {
				return e.finishEscrowGuardianClaimed(st)
			}
		case <-timer.C:
		}
	}
}

func (e *Engine) finishEscrowGuardianClaimed(st EscrowGuardianState) (EscrowGuardianState, error) {
	st.Status = "claimed"
	st.UpdatedAt = time.Now().Unix()
	if err := e.saveEscrowGuardianState(st); err != nil {
		return st, err
	}
	return st, nil
}

func (e *Engine) finishEscrowGuardianDone(ctx context.Context, acts *workflowActivities, st EscrowGuardianState, dealID string, chk escrowCheckResult) (EscrowGuardianState, error) {
	if chk.Status == "key_extracted" && chk.ExtractedKeyHex != "" && dealID != "" {
		if _, dErr := acts.EscrowGuardianDeliverExtractedKey(ctx, dealID, ClaimSignal{
			ClaimTxID:     chk.ExtractedClaimTxID,
			ContentKeyHex: chk.ExtractedKeyHex,
		}); dErr != nil {
			return st, dErr
		}
	}
	st.Status = chk.Status
	st.RefundTxID = chk.RefundTxID
	if err := e.saveEscrowGuardianState(st); err != nil {
		return st, err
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
