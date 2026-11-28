package hub

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"log"
	"strings"
	"time"
)

// -----------------------------------------------------------------------------
// Hub Fee Claims, Earnings Ledger, Metered Egress Credits & Flagged Payers
// -----------------------------------------------------------------------------

var (
	ErrFeePaymentReplayed = errors.New("hub: payment txid already claimed")
	ErrFeePaymentConflict = errors.New("hub: payment input outpoint already spent by another claimed payment")
)

// FeeLedgerEntry records one collected or held Hub operator fee payment.
type FeeLedgerEntry struct {
	ID          int64  `json:"id,omitempty"`
	TxID        string `json:"txid"`
	Action      string `json:"action"` // submit:want | submit:offer | submit:announce | bbox:send | lookup:history | lookup:export | egress:topup
	Kind        string `json:"kind,omitempty"`
	PayerPub    string `json:"payerPub,omitempty"`
	Sats        uint64 `json:"sats"`
	Decision    string `json:"decision"` // fast | hold | mined
	Status      string `json:"status"`   // unmined | mined | lost | held
	BlockHeight uint32 `json:"blockHeight,omitempty"`
	CreatedAt   int64  `json:"createdAt"`
}

// FeeEarningsSummary aggregates operator revenue across all 4 Spine-and-Leaf fee valves.
type FeeEarningsSummary struct {
	TotalEarnedSats      uint64            `json:"totalEarnedSats"`
	Earned24hSats        uint64            `json:"earned24hSats"`
	MinedEarnedSats      uint64            `json:"minedEarnedSats"`
	UnminedFastSats      uint64            `json:"unminedFastSats"`
	TotalPayments        int64             `json:"totalPayments"`
	ByActionSats         map[string]uint64 `json:"byActionSats"`
	ByActionCount        map[string]int64  `json:"byActionCount"`
	TotalEgressDelivered int64             `json:"totalEgressDelivered"`
	ActiveCreditAccounts int64             `json:"activeCreditAccounts"`
	FlaggedPayers        int64             `json:"flaggedPayers"`
}

// EgressCredit tracks one downstream Leaf Hub's or Agent's prepaid BRC-105 egress meter balance.
type EgressCredit struct {
	PayerPub             string `json:"payerPub"`
	BalanceMilliSats     int64  `json:"balanceMilliSats"`
	TotalFundedSats      uint64 `json:"totalFundedSats"`
	TotalEventsDelivered int64  `json:"totalEventsDelivered"`
	UpdatedAt            int64  `json:"updatedAt"`
}

// ClaimFeePaymentAtomic atomically locks txid AND every spent input outpoint in SQLite
// (matching Lightweb bcommon/payee.Claims anti-replay & anti-conflict semantics).
// If txid was previously recorded as 'held' for the exact same (action, payerPub) and status == "claimed",
// it atomically promotes the held claim to 'claimed' so held payments succeed cleanly once mined.
func (s *Store) ClaimFeePaymentAtomic(txid string, inputs []string, action, payerPub string, sats uint64, status string) error {
	return s.ClaimFeePaymentAtomicCtx(context.Background(), txid, inputs, action, payerPub, sats, status)
}

// ClaimFeePaymentAtomicCtx claims a fee payment atomically with ctx.
//
//nolint:revive // mirrors ClaimFeePaymentAtomic arguments with leading ctx
func (s *Store) ClaimFeePaymentAtomicCtx(ctx context.Context, txid string, inputs []string, action, payerPub string, sats uint64, status string) error {
	txid = strings.ToLower(strings.TrimSpace(txid))
	if txid == "" {
		return errors.New("hub: empty payment txid")
	}
	if status == "" {
		status = "claimed"
	}
	now := time.Now().Unix()
	s.mu.Lock()
	defer s.mu.Unlock()

	tx, err := s.sql.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()

	var existingAction, existingPayer, existingStatus string
	err = tx.QueryRowContext(ctx, `SELECT action, payer_pub, status FROM hub_fee_claims WHERE txid = ?`, txid).
		Scan(&existingAction, &existingPayer, &existingStatus)
	if err == nil {
		// Allow idempotent upgrade of a previously held payment once mined for the exact same action & payer.
		if existingStatus == "held" && status == "claimed" && existingAction == action && strings.EqualFold(existingPayer, payerPub) {
			if _, uErr := tx.ExecContext(ctx, `UPDATE hub_fee_claims SET status = 'claimed' WHERE txid = ?`, txid); uErr != nil {
				return uErr
			}
			return tx.Commit()
		}
		if existingStatus == "held" && status == "held" && existingAction == action && strings.EqualFold(existingPayer, payerPub) {
			return tx.Commit()
		}
		return ErrFeePaymentReplayed
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return err
	}

	// Enforce spent-input-outpoint uniqueness across distinct txids (blocks conflicting 0-conf double-spends).
	for _, op := range inputs {
		op = strings.ToLower(strings.TrimSpace(op))
		if op == "" {
			continue
		}
		if _, iErr := tx.ExecContext(ctx, `INSERT INTO hub_fee_claim_inputs (outpoint, txid, created_at) VALUES (?, ?, ?)`, op, txid, now); iErr != nil {
			if isSQLiteConstraintErr(iErr) {
				return ErrFeePaymentConflict
			}
			return iErr
		}
	}

	inJSON, _ := json.Marshal(inputs)
	if _, err := tx.ExecContext(ctx, `
		INSERT INTO hub_fee_claims (txid, input_outpoints_json, action, payer_pub, sats, status, created_at)
		VALUES (?, ?, ?, ?, ?, ?, ?)`,
		txid, string(inJSON), action, strings.ToLower(strings.TrimSpace(payerPub)), sats, status, now); err != nil {
		if isSQLiteConstraintErr(err) {
			return ErrFeePaymentReplayed
		}
		return err
	}
	return tx.Commit()
}

// ReleaseFeeClaim removes a claimed payment and its input locks on pre-admission / pre-internalize rollback.
func (s *Store) ReleaseFeeClaim(txid string) error {
	return s.ReleaseFeeClaimCtx(context.Background(), txid)
}

// ReleaseFeeClaimCtx removes a claimed payment and its input locks with ctx.
func (s *Store) ReleaseFeeClaimCtx(ctx context.Context, txid string) error {
	txid = strings.ToLower(strings.TrimSpace(txid))
	if txid == "" {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	tx, err := s.sql.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	if _, err := tx.ExecContext(ctx, `DELETE FROM hub_fee_claim_inputs WHERE txid = ?`, txid); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM hub_fee_claims WHERE txid = ?`, txid); err != nil {
		return err
	}
	return tx.Commit()
}

// RecordFeeLedger inserts or updates a durable Hub operator earnings row.
func (s *Store) RecordFeeLedger(e FeeLedgerEntry) error {
	return s.RecordFeeLedgerCtx(context.Background(), e)
}

// RecordFeeLedgerCtx inserts or updates a durable Hub operator earnings row with ctx.
func (s *Store) RecordFeeLedgerCtx(ctx context.Context, e FeeLedgerEntry) error {
	e.TxID = strings.ToLower(strings.TrimSpace(e.TxID))
	if e.TxID == "" {
		return errors.New("hub: fee ledger requires txid")
	}
	if e.CreatedAt == 0 {
		e.CreatedAt = time.Now().Unix()
	}
	if e.Decision == "" {
		e.Decision = "fast"
	}
	if e.Status == "" {
		e.Status = "unmined"
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	_, err := s.sql.ExecContext(ctx, `
		INSERT INTO hub_fee_ledger (txid, action, kind, payer_pub, sats, decision, status, block_height, created_at)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT(txid) DO UPDATE SET
			decision = excluded.decision,
			status = excluded.status,
			block_height = CASE WHEN excluded.block_height > 0 THEN excluded.block_height ELSE hub_fee_ledger.block_height END`,
		e.TxID, e.Action, e.Kind, strings.ToLower(strings.TrimSpace(e.PayerPub)), e.Sats, e.Decision, e.Status, e.BlockHeight, e.CreatedAt)
	return err
}

// MarkFeeMined promotes a collected fee payment to status='mined' once confirmed at settleDepth.
func (s *Store) MarkFeeMined(txid string, height uint32) error {
	txid = strings.ToLower(strings.TrimSpace(txid))
	if txid == "" {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	_, err := s.sql.ExecContext(context.Background(), `UPDATE hub_fee_ledger SET status = 'mined', block_height = ? WHERE txid = ? AND status != 'lost'`, height, txid)
	return err
}

// MarkFeeLost marks an unsettleable/double-spent fast fee payment as 'lost'.
func (s *Store) MarkFeeLost(txid string) error {
	txid = strings.ToLower(strings.TrimSpace(txid))
	if txid == "" {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	_, err := s.sql.ExecContext(context.Background(), `UPDATE hub_fee_ledger SET status = 'lost' WHERE txid = ?`, txid)
	return err
}

// UnminedFastExposure returns unmined fast-path satoshis accepted within the rolling window
// for payerPub and globally across all payers (matching Lightweb bcommon/acceptance.Exposure).
func (s *Store) UnminedFastExposure(payerPub string, windowSec int64) (payerSats uint64, totalSats uint64, err error) {
	return s.UnminedFastExposureCtx(context.Background(), payerPub, windowSec)
}

// UnminedFastExposureCtx returns unmined fast-path satoshis accepted within the rolling window with ctx.
func (s *Store) UnminedFastExposureCtx(ctx context.Context, payerPub string, windowSec int64) (payerSats uint64, totalSats uint64, err error) {
	if windowSec <= 0 {
		windowSec = 3600
	}
	cutoff := time.Now().Unix() - windowSec
	payerPub = strings.ToLower(strings.TrimSpace(payerPub))
	s.mu.Lock()
	defer s.mu.Unlock()
	if err = s.sql.QueryRowContext(ctx, `SELECT COALESCE(SUM(sats), 0) FROM hub_fee_ledger WHERE decision = 'fast' AND status = 'unmined' AND created_at >= ?`, cutoff).Scan(&totalSats); err != nil {
		return 0, 0, err
	}
	if payerPub != "" {
		if err = s.sql.QueryRowContext(ctx, `SELECT COALESCE(SUM(sats), 0) FROM hub_fee_ledger WHERE decision = 'fast' AND status = 'unmined' AND payer_pub = ? AND created_at >= ?`, payerPub, cutoff).Scan(&payerSats); err != nil {
			return 0, 0, err
		}
	}
	return payerSats, totalSats, nil
}

// FlagPayer permanently flags a payer pubkey whose fast payment double-spent or failed to mine
// (durable SQLite twin of Lightweb's unsettleable.jsonl), forcing future payments into 202 hold.
func (s *Store) FlagPayer(payerPub, txid, reason string) error {
	return s.FlagPayerCtx(context.Background(), payerPub, txid, reason)
}

// FlagPayerCtx permanently flags a payer pubkey with ctx.
func (s *Store) FlagPayerCtx(ctx context.Context, payerPub, txid, reason string) error {
	payerPub = strings.ToLower(strings.TrimSpace(payerPub))
	if payerPub == "" {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	_, err := s.sql.ExecContext(ctx, `
		INSERT INTO hub_flagged_payers (payer_pub, txid, reason, flagged_at) VALUES (?, ?, ?, ?)
		ON CONFLICT(payer_pub) DO UPDATE SET txid = excluded.txid, reason = excluded.reason, flagged_at = excluded.flagged_at`,
		payerPub, strings.ToLower(strings.TrimSpace(txid)), reason, time.Now().Unix())
	return err
}

// IsPayerFlagged reports whether payerPub is currently flagged as unsettleable.
func (s *Store) IsPayerFlagged(payerPub string) (bool, string, error) {
	return s.IsPayerFlaggedCtx(context.Background(), payerPub)
}

// IsPayerFlaggedCtx reports whether payerPub is currently flagged as unsettleable with ctx.
func (s *Store) IsPayerFlaggedCtx(ctx context.Context, payerPub string) (bool, string, error) {
	payerPub = strings.ToLower(strings.TrimSpace(payerPub))
	if payerPub == "" {
		return false, "", nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	var reason string
	err := s.sql.QueryRowContext(ctx, `SELECT reason FROM hub_flagged_payers WHERE payer_pub = ?`, payerPub).Scan(&reason)
	if errors.Is(err, sql.ErrNoRows) {
		return false, "", nil
	}
	if err != nil {
		return false, "", err
	}
	return true, reason, nil
}

// CreditEgressMilliSats atomically adds prepaid egress credit to payerPub's metered account.
func (s *Store) CreditEgressMilliSats(payerPub string, addMilliSats int64, fundedSats uint64) (EgressCredit, error) {
	return s.CreditEgressMilliSatsCtx(context.Background(), payerPub, addMilliSats, fundedSats)
}

// CreditEgressMilliSatsCtx atomically adds prepaid egress credit with ctx.
func (s *Store) CreditEgressMilliSatsCtx(ctx context.Context, payerPub string, addMilliSats int64, fundedSats uint64) (EgressCredit, error) {
	payerPub = strings.ToLower(strings.TrimSpace(payerPub))
	if payerPub == "" {
		return EgressCredit{}, errors.New("hub: payerPub required for egress credit")
	}
	if addMilliSats <= 0 {
		return EgressCredit{}, errors.New("hub: egress credit increment must be > 0")
	}
	now := time.Now().Unix()
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, err := s.sql.ExecContext(ctx, `
		INSERT INTO hub_egress_credits (payer_pub, balance_msats, total_funded_sats, total_events_delivered, updated_at)
		VALUES (?, ?, ?, 0, ?)
		ON CONFLICT(payer_pub) DO UPDATE SET
			balance_msats = hub_egress_credits.balance_msats + excluded.balance_msats,
			total_funded_sats = hub_egress_credits.total_funded_sats + excluded.total_funded_sats,
			updated_at = excluded.updated_at`,
		payerPub, addMilliSats, fundedSats, now); err != nil {
		return EgressCredit{}, err
	}
	var out EgressCredit
	err := s.sql.QueryRowContext(ctx, `SELECT payer_pub, balance_msats, total_funded_sats, total_events_delivered, updated_at FROM hub_egress_credits WHERE payer_pub = ?`, payerPub).
		Scan(&out.PayerPub, &out.BalanceMilliSats, &out.TotalFundedSats, &out.TotalEventsDelivered, &out.UpdatedAt)
	return out, err
}

// ChargeEgressEvents atomically deducts eventCount * msatsPerEvent from payerPub's egress meter.
// Returns (remainingBalance, true, nil) on success, or (currentBalance, false, nil) if insufficient credit.
func (s *Store) ChargeEgressEvents(payerPub string, eventCount, msatsPerEvent int64) (int64, bool, error) {
	return s.ChargeEgressEventsCtx(context.Background(), payerPub, eventCount, msatsPerEvent)
}

// ChargeEgressEventsCtx atomically deducts eventCount * msatsPerEvent with ctx.
func (s *Store) ChargeEgressEventsCtx(ctx context.Context, payerPub string, eventCount, msatsPerEvent int64) (int64, bool, error) {
	payerPub = strings.ToLower(strings.TrimSpace(payerPub))
	if eventCount <= 0 || msatsPerEvent <= 0 {
		return 0, true, nil
	}
	if payerPub == "" {
		return 0, false, nil
	}
	cost := eventCount * msatsPerEvent
	now := time.Now().Unix()
	s.mu.Lock()
	defer s.mu.Unlock()
	res, err := s.sql.ExecContext(ctx, `
		UPDATE hub_egress_credits
		SET balance_msats = balance_msats - ?,
		    total_events_delivered = total_events_delivered + ?,
		    updated_at = ?
		WHERE payer_pub = ? AND balance_msats >= ?`,
		cost, eventCount, now, payerPub, cost)
	if err != nil {
		return 0, false, err
	}
	n, _ := res.RowsAffected()
	var bal int64
	if qErr := s.sql.QueryRowContext(ctx, `SELECT COALESCE(balance_msats, 0) FROM hub_egress_credits WHERE payer_pub = ?`, payerPub).Scan(&bal); qErr != nil && !errors.Is(qErr, sql.ErrNoRows) {
		return 0, false, qErr
	}
	return bal, n == 1, nil
}

// GetEgressCredit returns the current egress credit balance for payerPub (zero-valued if unseen).
func (s *Store) GetEgressCredit(payerPub string) (EgressCredit, error) {
	return s.GetEgressCreditCtx(context.Background(), payerPub)
}

// GetEgressCreditCtx returns the current egress credit balance for payerPub with ctx.
func (s *Store) GetEgressCreditCtx(ctx context.Context, payerPub string) (EgressCredit, error) {
	payerPub = strings.ToLower(strings.TrimSpace(payerPub))
	if payerPub == "" {
		return EgressCredit{}, nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	var out EgressCredit
	err := s.sql.QueryRowContext(ctx, `SELECT payer_pub, balance_msats, total_funded_sats, total_events_delivered, updated_at FROM hub_egress_credits WHERE payer_pub = ?`, payerPub).
		Scan(&out.PayerPub, &out.BalanceMilliSats, &out.TotalFundedSats, &out.TotalEventsDelivered, &out.UpdatedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return EgressCredit{PayerPub: payerPub}, nil
	}
	return out, err
}

// ReserveEgressBatch atomically reserves up to maxEvents prepaid egress events from payerPub's balance
// in a single SQLite write (PERF-11: reduces SSE SQLite write frequency by 20x while keeping exact cutoff).
func (s *Store) ReserveEgressBatch(payerPub string, maxEvents, msatsPerEvent int64) (granted int64, remMilliSats int64, err error) {
	return s.ReserveEgressBatchCtx(context.Background(), payerPub, maxEvents, msatsPerEvent)
}

// ReserveEgressBatchCtx atomically reserves up to maxEvents prepaid egress events with ctx.
func (s *Store) ReserveEgressBatchCtx(ctx context.Context, payerPub string, maxEvents, msatsPerEvent int64) (granted int64, remMilliSats int64, err error) {
	payerPub = strings.ToLower(strings.TrimSpace(payerPub))
	if maxEvents <= 0 || msatsPerEvent <= 0 {
		return maxEvents, 0, nil
	}
	if payerPub == "" {
		return 0, 0, nil
	}
	now := time.Now().Unix()
	s.mu.Lock()
	defer s.mu.Unlock()
	var bal int64
	qErr := s.sql.QueryRowContext(ctx, `SELECT COALESCE(balance_msats, 0) FROM hub_egress_credits WHERE payer_pub = ?`, payerPub).Scan(&bal)
	if errors.Is(qErr, sql.ErrNoRows) {
		return 0, 0, nil
	}
	if qErr != nil {
		return 0, 0, qErr
	}
	avail := bal / msatsPerEvent
	if avail <= 0 {
		return 0, bal, nil
	}
	if avail > maxEvents {
		avail = maxEvents
	}
	cost := avail * msatsPerEvent
	if _, err := s.sql.ExecContext(ctx, `
		UPDATE hub_egress_credits
		SET balance_msats = balance_msats - ?,
		    total_events_delivered = total_events_delivered + ?,
		    updated_at = ?
		WHERE payer_pub = ?`, cost, avail, now, payerPub); err != nil {
		return 0, bal, err
	}
	return avail, bal - cost, nil
}

// RefundUnusedEgress credits back unused prepaid batch events when an SSE/plane subscriber disconnects early.
func (s *Store) RefundUnusedEgress(payerPub string, unusedEvents, msatsPerEvent int64) {
	s.RefundUnusedEgressCtx(context.Background(), payerPub, unusedEvents, msatsPerEvent)
}

// RefundUnusedEgressCtx credits back unused prepaid batch events with ctx.
func (s *Store) RefundUnusedEgressCtx(ctx context.Context, payerPub string, unusedEvents, msatsPerEvent int64) {
	payerPub = strings.ToLower(strings.TrimSpace(payerPub))
	if payerPub == "" || unusedEvents <= 0 || msatsPerEvent <= 0 {
		return
	}
	refund := unusedEvents * msatsPerEvent
	now := time.Now().Unix()
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, err := s.sql.ExecContext(ctx, `
		UPDATE hub_egress_credits
		SET balance_msats = balance_msats + ?,
		    total_events_delivered = CASE WHEN total_events_delivered >= ? THEN total_events_delivered - ? ELSE 0 END,
		    updated_at = ?
		WHERE payer_pub = ?`, refund, unusedEvents, unusedEvents, now, payerPub); err != nil {
		log.Printf("hub store: RefundUnusedEgress payer=%s: %v", payerPub, err)
	}
}

// SweepExpiredFastFees transitions unmined fast-accepted fee payments older than maxAgeSec to 'lost'
// and returns them so the Hub flags unsettleable payers (STATE-9).
func (s *Store) SweepExpiredFastFees(maxAgeSec int64) ([]FeeLedgerEntry, error) {
	ctx := context.Background()
	if maxAgeSec <= 0 {
		maxAgeSec = 7200
	}
	cutoff := time.Now().Unix() - maxAgeSec
	s.mu.Lock()
	defer s.mu.Unlock()
	rows, err := s.sql.QueryContext(ctx, `
		SELECT txid, action, payer_pub, sats, created_at
		FROM hub_fee_ledger
		WHERE decision = 'fast' AND status = 'unmined' AND created_at > 0 AND created_at <= ?`, cutoff)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var stale []FeeLedgerEntry
	for rows.Next() {
		var e FeeLedgerEntry
		if sErr := rows.Scan(&e.TxID, &e.Action, &e.PayerPub, &e.Sats, &e.CreatedAt); sErr != nil {
			rows.Close()
			return nil, sErr
		}
		stale = append(stale, e)
	}
	if rErr := rows.Err(); rErr != nil {
		rows.Close()
		return nil, rErr
	}
	rows.Close()
	if len(stale) == 0 {
		return nil, nil
	}
	tx, err := s.sql.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback() }()
	for _, e := range stale {
		if _, err := tx.ExecContext(ctx, `UPDATE hub_fee_ledger SET status = 'lost' WHERE txid = ? AND status = 'unmined'`, e.TxID); err != nil {
			return nil, err
		}
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	return stale, nil
}

// FeeEarningsSummary returns aggregate Hub operator earnings and egress telemetry via O(actions) SQL GROUP BY (PERF-10).
func (s *Store) FeeEarningsSummary(sinceUnix int64) (FeeEarningsSummary, error) {
	ctx := context.Background()
	out := FeeEarningsSummary{
		ByActionSats:  make(map[string]uint64),
		ByActionCount: make(map[string]int64),
	}
	if sinceUnix <= 0 {
		sinceUnix = time.Now().Add(-24 * time.Hour).Unix()
	}
	s.mu.Lock()
	defer s.mu.Unlock()

	rows, err := s.sql.QueryContext(ctx, `
		SELECT action,
		       COALESCE(SUM(sats), 0),
		       COUNT(*),
		       COALESCE(SUM(CASE WHEN created_at >= ? THEN sats ELSE 0 END), 0),
		       COALESCE(SUM(CASE WHEN status = 'mined' THEN sats ELSE 0 END), 0),
		       COALESCE(SUM(CASE WHEN status != 'mined' AND decision = 'fast' THEN sats ELSE 0 END), 0)
		FROM hub_fee_ledger
		WHERE status NOT IN ('lost', 'held')
		GROUP BY action`, sinceUnix)
	if err != nil {
		return out, err
	}
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		var action string
		var totalSats, earned24h, minedSats, fastUnmined uint64
		var count int64
		if err := rows.Scan(&action, &totalSats, &count, &earned24h, &minedSats, &fastUnmined); err != nil {
			rows.Close()
			return out, err
		}
		out.TotalEarnedSats += totalSats
		out.TotalPayments += count
		out.Earned24hSats += earned24h
		out.MinedEarnedSats += minedSats
		out.UnminedFastSats += fastUnmined
		out.ByActionSats[action] = totalSats
		out.ByActionCount[action] = count
	}
	if rErr := rows.Err(); rErr != nil {
		rows.Close()
		return out, rErr
	}
	rows.Close()

	_ = s.sql.QueryRowContext(ctx, `SELECT COALESCE(SUM(total_events_delivered), 0), COUNT(1) FROM hub_egress_credits`).
		Scan(&out.TotalEgressDelivered, &out.ActiveCreditAccounts)
	_ = s.sql.QueryRowContext(ctx, `SELECT COUNT(1) FROM hub_flagged_payers`).Scan(&out.FlaggedPayers)
	return out, nil
}
