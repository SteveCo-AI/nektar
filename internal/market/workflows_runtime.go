package market

import (
	"context"
	"errors"
	"fmt"
	"log"
	"strings"
	"time"

	"github.com/bsv-blockchain/go-sdk/chainhash"
	"github.com/bsv-blockchain/go-sdk/transaction"

	"github.com/kryptokrates/nektar/internal/spendpolicy"
	nwallet "github.com/kryptokrates/nektar/internal/wallet"
)

const (
	txStateKVPrefix       = "tx_state_v1:"
	anchorCadenceKVPrefix = "anchor_cadence_v1:"
)

// CustodyReserve serializes spend reservations atomically inside SQLite BEGIN IMMEDIATE (`ReserveSpendAtomic`),
// enforcing bounded ApprovedCapSats on operator overrides instead of infinite caps (STATE-7).
func (a *workflowActivities) CustodyReserve(ctx context.Context, in CustodyReserveInput) (CustodyReserveResult, error) {
	e := a.eng
	attempt := in.Attempt
	if attempt <= 0 {
		attempt = 1
	}
	if e.policy != nil {
		if err := e.policy.Refresh(); err != nil { //nolint:contextcheck // external non-ctx dependency
			return CustodyReserveResult{}, err
		}
	}
	kill, maxDeal, maxDay, _, _, _, _ := e.policy.Snapshot() //nolint:contextcheck // external non-ctx dependency
	if kill {
		return CustodyReserveResult{Approved: false, KillSwitch: true, Reason: "market: operator kill switch is engaged"}, nil
	}
	if reason := e.checkCustodyPolicy(in, &maxDeal, &maxDay); reason != "" { //nolint:contextcheck // external non-ctx dependency
		return CustodyReserveResult{Approved: false, Reason: reason}, nil
	}
	bal, balErr := e.mem.Chain().BalanceChecked(ctx)
	if balErr != nil {
		return CustodyReserveResult{}, fmt.Errorf("custody balance check failed: %w", balErr)
	}
	if bal < in.AmountSats {
		return CustodyReserveResult{Approved: false, BalanceSats: bal, Reason: "insufficient balance"}, nil
	}
	return e.reserveCustodySpend(in, attempt, maxDeal, maxDay, bal), nil //nolint:contextcheck // external non-ctx dependency
}

func (e *Engine) checkCustodyPolicy(in CustodyReserveInput, maxDeal, maxDay *uint64) string {
	if !in.BypassPolicy {
		if err := e.policy.CanSpendForDomains(in.SellerPub, in.Domains, 0); err != nil {
			return err.Error()
		}
		return ""
	}
	// Even on operator override, explicitly blocked sellers stay blocked!
	if err := e.policy.CanSpend(in.SellerPub, 0); errors.Is(err, spendpolicy.ErrSellerBlocked) {
		return err.Error()
	}
	// STATE-7 fix: bind override ceiling strictly to ApprovedCapSats (never ^uint64(0) infinite!).
	capBound := in.ApprovedCapSats
	if capBound == 0 {
		capBound = in.AmountSats
	}
	if capBound > *maxDeal {
		*maxDeal = capBound
	}
	*maxDay += capBound
	return ""
}

func (e *Engine) reserveCustodySpend(in CustodyReserveInput, attempt int, maxDeal, maxDay, bal uint64) CustodyReserveResult {
	already, rErr := e.mem.DB().ReserveSpendAtomic(in.OperationID, attempt, in.AmountSats, maxDeal, maxDay)
	if rErr != nil {
		return CustodyReserveResult{Approved: false, BalanceSats: bal, Reason: rErr.Error()}
	}
	remBal := bal
	if remBal >= in.AmountSats {
		remBal -= in.AmountSats
	} else {
		remBal = 0
	}
	return CustodyReserveResult{
		Approved:        true,
		AlreadyReserved: already,
		BalanceSats:     remBal,
	}
}

func (a *workflowActivities) CustodyRelease(_ context.Context, in CustodyReleaseInput) (bool, error) {
	attempt := in.Attempt
	if attempt <= 0 {
		attempt = 1
	}
	if a.eng.mem == nil || a.eng.mem.DB() == nil {
		return true, nil
	}
	if err := a.eng.mem.DB().ReleaseSpendReservation(in.OperationID, attempt); err != nil { //nolint:contextcheck // external non-ctx dependency
		return false, err
	}
	return true, nil
}

func (e *Engine) verifyMerklePathProof(ctx context.Context, txid, mpHex string, enforceDepth bool) (uint32, error) {
	if e.mem == nil || e.mem.Chain() == nil || e.mem.Chain().Network() == "memory" {
		return 0, nil
	}
	if strings.TrimSpace(mpHex) == "" {
		return 0, fmt.Errorf("nektar: merklePathHex proof is required to confirm/mine tx %s on live networks", txid)
	}
	mp, err := transaction.NewMerklePathFromHex(strings.TrimSpace(mpHex))
	if err != nil || mp == nil {
		return 0, fmt.Errorf("nektar: invalid merklePathHex for tx %s: %w", txid, err)
	}
	txHash, err := chainhash.NewHashFromHex(strings.TrimSpace(txid))
	if err != nil || txHash == nil {
		return 0, fmt.Errorf("nektar: invalid txid %q: %w", txid, err)
	}
	root, err := mp.ComputeRoot(txHash)
	if err != nil || root == nil {
		return 0, fmt.Errorf("nektar: BUMP ComputeRoot failed for %s: %w", txid, err)
	}
	tracker := e.mem.Chain().Tracker()
	if tracker == nil {
		return 0, fmt.Errorf("nektar: header tracker unavailable while verifying tx %s", txid)
	}
	valid, vErr := tracker.IsValidRootForHeight(ctx, root, mp.BlockHeight)
	if vErr != nil {
		return 0, fmt.Errorf("nektar: header tracker error verifying tx %s: %w", txid, vErr)
	}
	if !valid {
		return 0, fmt.Errorf("nektar: REFUSED-BUMP merkle root invalid at height %d for tx %s", mp.BlockHeight, txid)
	}
	if enforceDepth {
		tip, tErr := tracker.CurrentHeight(ctx)
		if tErr != nil {
			return 0, fmt.Errorf("nektar: header tracker height error for tx %s: %w", txid, tErr)
		}
		if tip < mp.BlockHeight || int(tip-mp.BlockHeight)+1 < e.mem.Chain().SettleDepth() {
			return 0, fmt.Errorf("nektar: tx %s at height %d has not reached settleDepth %d (tip=%d)", txid, mp.BlockHeight, e.mem.Chain().SettleDepth(), tip)
		}
	}
	return mp.BlockHeight, nil
}

func txStatusRank(status string) int {
	switch status {
	case "prepared":
		return 1
	case "submission_unknown":
		return 2
	case "broadcast":
		return 3
	case "mempool":
		return 4
	case "mined":
		return 5
	default:
		return 0
	}
}

func shouldAdvanceTxStatus(cur, next string) bool {
	if next == "" {
		return false
	}
	if cur == "" {
		return true
	}
	if next == "mined" {
		return true
	}
	if cur == "mined" && next == "reorged" {
		return true
	}
	if cur == "mined" {
		return false
	}
	if next == "failed" || next == "aborted" {
		return cur != "failed" && cur != "aborted"
	}
	if cur == "failed" || cur == "aborted" {
		return false
	}
	if cur == "reorged" {
		return next == "broadcast" || next == "mempool" || next == "mined" || next == "failed" || next == "aborted"
	}
	return txStatusRank(next) > txStatusRank(cur)
}

func txEventExists(events []TxEventInput, ev TxEventInput) bool {
	for _, prev := range events {
		if prev.Kind == ev.Kind && prev.Shard == ev.Shard && prev.BlockHeight == ev.BlockHeight && prev.Detail == ev.Detail {
			return true
		}
	}
	return false
}

// EmitTxEventLocal records a deduplicated, BUMP-verified monotonic tx lifecycle transition in SQLite KV.
func (e *Engine) EmitTxEventLocal(ctx context.Context, txid string, ev TxEventInput) (*TxState, error) {
	txid = strings.TrimSpace(txid)
	if txid == "" || strings.TrimSpace(ev.Kind) == "" {
		return nil, errors.New("nektar: txid and event.kind are required")
	}
	if ev.Kind == "mined" && e.mem != nil && e.mem.Chain() != nil && e.mem.Chain().Network() != "memory" {
		verifiedHeight, vErr := e.verifyMerklePathProof(ctx, txid, ev.MerklePathHex, false)
		if vErr != nil {
			return nil, vErr
		}
		if verifiedHeight > 0 {
			ev.BlockHeight = verifiedHeight
		}
	}
	if ev.ObservedAt == 0 {
		ev.ObservedAt = time.Now().Unix()
	}

	e.txStateMu.Lock()
	defer e.txStateMu.Unlock()

	st := TxState{TxID: txid}
	if e.mem != nil && e.mem.DB() != nil {
		_, _ = e.mem.DB().GetJSON(txStateKVPrefix+txid, &st) //nolint:contextcheck // external non-ctx dependency
		st.TxID = txid
	}
	if txEventExists(st.Events, ev) {
		return &st, nil
	}
	if shouldAdvanceTxStatus(st.Status, ev.Kind) {
		st.Status = ev.Kind
		if ev.Kind == "reorged" {
			st.BlockHeight = 0
		}
	}
	if ev.Kind != "reorged" && ev.BlockHeight > st.BlockHeight {
		st.BlockHeight = ev.BlockHeight
	}
	st.Events = append(st.Events, ev)
	if len(st.Events) > 128 {
		st.Events = st.Events[len(st.Events)-128:]
	}
	st.UpdatedAt = ev.ObservedAt
	if e.mem != nil && e.mem.DB() != nil {
		if err := e.mem.DB().SetJSON(txStateKVPrefix+txid, st); err != nil { //nolint:contextcheck // external non-ctx dependency
			return nil, err
		}
	}
	return &st, nil
}

// GetTxStateLocal reads the persisted TxState for txid from SQLite KV.
func (e *Engine) GetTxStateLocal(txid string) (*TxState, error) {
	txid = strings.TrimSpace(txid)
	st := TxState{TxID: txid}
	if e != nil && e.mem != nil && e.mem.DB() != nil && txid != "" {
		e.txStateMu.Lock()
		_, _ = e.mem.DB().GetJSON(txStateKVPrefix+txid, &st)
		e.txStateMu.Unlock()
	}
	return &st, nil
}

// TriggerAnchorCadenceLocal runs a serialized per-shard unanchored check & batch anchor,
// persisting status in SQLite KV without external HTTP RPCs.
func (e *Engine) TriggerAnchorCadenceLocal(ctx context.Context, shard string, intervalSec int64) (*AnchorCadenceState, error) {
	shard = strings.TrimSpace(shard)
	if shard == "" {
		return nil, errors.New("nektar: shard is required")
	}
	if e.mem == nil || e.mem.DB() == nil {
		return &AnchorCadenceState{Shard: shard}, nil
	}

	e.cadenceMu.Lock()
	var st AnchorCadenceState
	_, _ = e.mem.DB().GetJSON(anchorCadenceKVPrefix+shard, &st) //nolint:contextcheck // external non-ctx dependency
	st.Shard = shard
	e.cadenceMu.Unlock()

	now := time.Now().Unix()
	unanchored, uErr := e.mem.DB().ListUnanchored(shard) //nolint:contextcheck // external non-ctx dependency
	if uErr != nil {
		return nil, uErr
	}
	if len(unanchored) == 0 {
		st.LastRunAt = now
		st.DeferredReason = ""
		st.NextSlot = 0
		e.saveAnchorCadenceState(st) //nolint:contextcheck // external non-ctx dependency
		return &st, nil
	}
	// Enforce real cadence batching after the initial anchor run so high-TPS purchases/writes
	// never trigger synchronous per-fragment AnchorShard broadcasts inside intervalSec!
	if intervalSec > 0 && st.LastRunAt > 0 && now < st.LastRunAt+intervalSec {
		nextSlot := st.LastRunAt + intervalSec
		if st.NextSlot != nextSlot {
			st.NextSlot = nextSlot
			st.DeferredReason = "cadence_window"
			e.saveAnchorCadenceState(st) //nolint:contextcheck // external non-ctx dependency
		}
		return &st, nil
	}

	a, aErr := e.mem.AnchorShard(ctx, shard)
	if aErr != nil {
		msg := aErr.Error()
		isClient := e.mem.Chain() != nil && e.mem.Chain().WalletMode() == "client"
		if isClient && nwallet.IsDesktopPromptRejected(aErr) {
			// User denied or timed out a BSV Desktop spending prompt — switch auto-anchor
			// to manual and stop re-prompting until they click "Seal now" explicitly.
			st.LastRunAt = now
			st.DeferredReason = "desktop_prompt_denied: " + msg
			st.NextSlot = 0
			e.saveAnchorCadenceState(st) //nolint:contextcheck // external non-ctx dependency
			_ = e.mem.DB().SetJSON("anchor_policy_v1", map[string]any{
				"mode":       "manual",
				"cadenceSec": max(intervalSec, 20),
			})
			return &st, nil
		}
		if errors.Is(aErr, nwallet.ErrInsufficient) || errors.Is(aErr, nwallet.ErrSpendRejected) || strings.Contains(msg, "spendguard") {
			st.LastRunAt = now
			st.DeferredReason = msg
			if intervalSec > 0 {
				st.NextSlot = (now/intervalSec + 1) * intervalSec
			}
			e.saveAnchorCadenceState(st) //nolint:contextcheck // external non-ctx dependency
			return &st, nil
		}
		// Back off transient anchor errors (e.g. desktop unreachable / network error) so the
		// 5s cadence ticker never hammers the wallet or node in a tight loop.
		backoffSec := max(intervalSec, 60)
		st.LastRunAt = now
		st.DeferredReason = msg
		st.NextSlot = now + backoffSec
		e.saveAnchorCadenceState(st) //nolint:contextcheck // external non-ctx dependency
		return nil, aErr
	}

	e.cadenceMu.Lock()
	_, _ = e.mem.DB().GetJSON(anchorCadenceKVPrefix+shard, &st) //nolint:contextcheck // external non-ctx dependency
	st.Shard = shard
	st.LastRunAt = now
	st.DeferredReason = ""
	if a != nil && a.TxID != "" {
		st.LastTxID = a.TxID
		st.AnchorRuns++
	}
	if intervalSec > 0 {
		if rem, _ := e.mem.DB().ListUnanchored(shard); len(rem) > 0 { //nolint:contextcheck // external non-ctx dependency
			st.NextSlot = (now/intervalSec + 1) * intervalSec
		} else {
			st.NextSlot = 0
		}
	}
	if sErr := e.mem.DB().SetJSON(anchorCadenceKVPrefix+shard, st); sErr != nil { //nolint:contextcheck // external non-ctx dependency
		e.cadenceMu.Unlock()
		return nil, sErr
	}
	e.cadenceMu.Unlock()

	if a != nil && a.TxID != "" {
		if _, eErr := e.EmitTxEventLocal(ctx, a.TxID, TxEventInput{
			Kind:       "broadcast",
			Shard:      shard,
			ObservedAt: now,
		}); eErr != nil {
			log.Printf("market: emit anchor broadcast tx event %s: %v", a.TxID, eErr)
		}
	}
	return &st, nil
}

func (e *Engine) saveAnchorCadenceState(st AnchorCadenceState) {
	if e == nil || e.mem == nil || e.mem.DB() == nil || st.Shard == "" {
		return
	}
	e.cadenceMu.Lock()
	if sErr := e.mem.DB().SetJSON(anchorCadenceKVPrefix+st.Shard, st); sErr != nil {
		log.Printf("market: save anchor cadence state %s: %v", st.Shard, sErr)
	}
	e.cadenceMu.Unlock()
}

func (e *Engine) GetAnchorCadenceStatusLocal(shard string) (*AnchorCadenceState, error) {
	shard = strings.TrimSpace(shard)
	st := AnchorCadenceState{Shard: shard}
	if e != nil && e.mem != nil && e.mem.DB() != nil && shard != "" {
		e.cadenceMu.Lock()
		_, _ = e.mem.DB().GetJSON(anchorCadenceKVPrefix+shard, &st)
		e.cadenceMu.Unlock()
	}
	return &st, nil
}
