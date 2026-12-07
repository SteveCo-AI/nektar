package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log"
	"strings"
	"time"
)

var (
	// ErrCreditTabNotFound indicates no matching credit tab exists.
	ErrCreditTabNotFound = errors.New("store: credit tab not found")
	// ErrCreditTabExpired indicates the credit tab is past expires_at or no longer active.
	ErrCreditTabExpired = errors.New("store: credit tab expired")
	// ErrCreditTabInsufficient indicates remaining_sats - reserved_sats < requested amount.
	ErrCreditTabInsufficient = errors.New("store: credit tab insufficient remaining balance")
	// ErrCreditTabCallInFlight indicates the same (tab_id, call_nonce) is currently executing.
	ErrCreditTabCallInFlight = errors.New("store: credit tab call nonce already in flight")
	// ErrCreditTabCallConflict indicates a (tab_id, call_nonce) replay changed target or amount.
	ErrCreditTabCallConflict = errors.New("store: credit tab call nonce conflict")
)

// CreditTabInsufficientError reports the exact available satoshis left on a tab when a draw exceeds balance.
type CreditTabInsufficientError struct {
	TabID         string
	RequestedSats uint64
	AvailableSats uint64
}

func (e *CreditTabInsufficientError) Error() string {
	return fmt.Sprintf("%s: tab %s needs %d sats, available %d sats", ErrCreditTabInsufficient, e.TabID, e.RequestedSats, e.AvailableSats)
}

func (e *CreditTabInsufficientError) Unwrap() error { return ErrCreditTabInsufficient }

// CreditTabRecord persists one bounded BRC-104/BRC-29 prepaid HFT credit tab on Seller or Buyer.
type CreditTabRecord struct {
	TabID         string `json:"tabId"`
	Role          string `json:"role"` // "seller" | "buyer"
	Net           string `json:"net"`
	BuyerPub      string `json:"buyerPub"`
	SellerPub     string `json:"sellerPub"`
	SellerURL     string `json:"sellerUrl,omitempty"`
	FundingTxID   string `json:"fundingTxid"`
	FundingVout   uint32 `json:"fundingVout"`
	FundingBEEF   []byte `json:"fundingBeef,omitempty"`
	DerivPrefix   string `json:"derivPrefix,omitempty"`
	DerivSuffix   string `json:"derivSuffix,omitempty"`
	SenderKey     string `json:"senderKey,omitempty"`
	FundedSats    uint64 `json:"fundedSats"`
	RemainingSats uint64 `json:"remainingSats"`
	ReservedSats  uint64 `json:"reservedSats"`
	CallSeq       uint64 `json:"callSeq"`
	Status        string `json:"status"` // "active" | "exhausted" | "expired"
	ExpiresAt     int64  `json:"expiresAt"`
	CreatedAt     int64  `json:"createdAt"`
	UpdatedAt     int64  `json:"updatedAt"`
}

// SellerTabReserveInput specifies one atomic Seller-side tab deduction reservation.
type SellerTabReserveInput struct {
	TabID      string
	Net        string
	BuyerPub   string
	CallNonce  string
	Kind       string // "box" | "capsule"
	TargetRef  string
	AmountSats uint64
	NowUnix    int64
}

// SellerTabReserveResult returns either a newly reserved deduction or a previously committed idempotent response.
type SellerTabReserveResult struct {
	Tab              CreditTabRecord
	AlreadyCommitted bool
	CachedResponse   []byte
	RemainingAfter   uint64
}

const creditTabsDDL = `
CREATE TABLE IF NOT EXISTS credit_tabs (
	tab_id         TEXT PRIMARY KEY,
	role           TEXT NOT NULL,
	net            TEXT NOT NULL,
	buyer_pub      TEXT NOT NULL,
	seller_pub     TEXT NOT NULL,
	seller_url     TEXT NOT NULL DEFAULT '',
	funding_txid   TEXT NOT NULL,
	funding_vout   INTEGER NOT NULL DEFAULT 0,
	funding_beef   BLOB,
	deriv_prefix   TEXT NOT NULL DEFAULT '',
	deriv_suffix   TEXT NOT NULL DEFAULT '',
	sender_key     TEXT NOT NULL DEFAULT '',
	funded_sats    INTEGER NOT NULL CHECK (funded_sats > 0),
	remaining_sats INTEGER NOT NULL CHECK (remaining_sats >= 0 AND remaining_sats <= funded_sats),
	reserved_sats  INTEGER NOT NULL DEFAULT 0 CHECK (reserved_sats >= 0 AND reserved_sats <= remaining_sats),
	call_seq       INTEGER NOT NULL DEFAULT 0,
	status         TEXT NOT NULL DEFAULT 'active',
	expires_at     INTEGER NOT NULL,
	created_at     INTEGER NOT NULL,
	updated_at     INTEGER NOT NULL
);
CREATE INDEX IF NOT EXISTS idx_credit_tabs_peer
	ON credit_tabs(role, net, seller_pub, buyer_pub, status, expires_at DESC);
CREATE UNIQUE INDEX IF NOT EXISTS idx_credit_tabs_funding
	ON credit_tabs(role, funding_txid, funding_vout);

CREATE TABLE IF NOT EXISTS credit_tab_deductions (
	tab_id          TEXT NOT NULL,
	call_nonce      TEXT NOT NULL,
	kind            TEXT NOT NULL,
	target_ref      TEXT NOT NULL,
	amount_sats     INTEGER NOT NULL,
	remaining_after INTEGER NOT NULL DEFAULT 0,
	status          TEXT NOT NULL,
	response_json   BLOB,
	created_at      INTEGER NOT NULL,
	PRIMARY KEY (tab_id, call_nonce)
);
`

func (d *DB) ensureCreditTabsSchema() error {
	ctx := context.Background()
	if _, err := d.sql.ExecContext(ctx, creditTabsDDL); err != nil {
		return fmt.Errorf("store: ensure credit_tabs schema: %w", err)
	}
	// Crash recovery: release any transient in-flight reservations orphaned by SIGKILL before commit
	// so every uncommitted satoshi is immediately restored to the buyer's open remaining balance.
	if _, err := d.sql.ExecContext(ctx, `DELETE FROM credit_tab_deductions WHERE status = 'reserved'`); err != nil {
		return fmt.Errorf("store: recover reserved credit_tab_deductions: %w", err)
	}
	if _, err := d.sql.ExecContext(ctx, `UPDATE credit_tabs SET reserved_sats = 0 WHERE reserved_sats != 0`); err != nil {
		return fmt.Errorf("store: reset orphaned credit_tabs reserved_sats: %w", err)
	}
	return nil
}

// SaveCreditTab persists a newly funded (or updated) credit tab record.
func (d *DB) SaveCreditTab(rec CreditTabRecord) error {
	if err := d.CheckOpen(); err != nil {
		return err
	}
	if strings.TrimSpace(rec.TabID) == "" || rec.FundedSats == 0 {
		return errors.New("store: credit tab requires tabId and positive fundedSats")
	}
	now := time.Now().Unix()
	if rec.CreatedAt == 0 {
		rec.CreatedAt = now
	}
	if rec.UpdatedAt == 0 {
		rec.UpdatedAt = now
	}
	if rec.Status == "" {
		rec.Status = "active"
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	_, err := d.sql.ExecContext(context.Background(), `
		INSERT INTO credit_tabs (
			tab_id, role, net, buyer_pub, seller_pub, seller_url,
			funding_txid, funding_vout, funding_beef, deriv_prefix, deriv_suffix, sender_key,
			funded_sats, remaining_sats, reserved_sats, call_seq, status, expires_at, created_at, updated_at
		) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT(tab_id) DO UPDATE SET
			seller_url     = CASE WHEN excluded.seller_url != '' THEN excluded.seller_url ELSE credit_tabs.seller_url END,
			remaining_sats = excluded.remaining_sats,
			reserved_sats  = excluded.reserved_sats,
			call_seq       = excluded.call_seq,
			status         = excluded.status,
			expires_at     = excluded.expires_at,
			updated_at     = excluded.updated_at`,
		strings.TrimSpace(rec.TabID),
		strings.ToLower(strings.TrimSpace(rec.Role)),
		strings.ToLower(strings.TrimSpace(rec.Net)),
		strings.ToLower(strings.TrimSpace(rec.BuyerPub)),
		strings.ToLower(strings.TrimSpace(rec.SellerPub)),
		strings.TrimRight(strings.TrimSpace(rec.SellerURL), "/"),
		strings.ToLower(strings.TrimSpace(rec.FundingTxID)),
		rec.FundingVout,
		rec.FundingBEEF,
		rec.DerivPrefix,
		rec.DerivSuffix,
		strings.ToLower(strings.TrimSpace(rec.SenderKey)),
		rec.FundedSats,
		rec.RemainingSats,
		rec.ReservedSats,
		rec.CallSeq,
		rec.Status,
		rec.ExpiresAt,
		rec.CreatedAt,
		rec.UpdatedAt,
	)
	return err
}

func scanCreditTabRow(s scanner) (CreditTabRecord, error) {
	var r CreditTabRecord
	err := s.Scan(
		&r.TabID, &r.Role, &r.Net, &r.BuyerPub, &r.SellerPub, &r.SellerURL,
		&r.FundingTxID, &r.FundingVout, &r.FundingBEEF, &r.DerivPrefix, &r.DerivSuffix, &r.SenderKey,
		&r.FundedSats, &r.RemainingSats, &r.ReservedSats, &r.CallSeq, &r.Status,
		&r.ExpiresAt, &r.CreatedAt, &r.UpdatedAt,
	)
	return r, err
}

const creditTabSelectCols = `
	tab_id, role, net, buyer_pub, seller_pub, seller_url,
	funding_txid, funding_vout, funding_beef, deriv_prefix, deriv_suffix, sender_key,
	funded_sats, remaining_sats, reserved_sats, call_seq, status, expires_at, created_at, updated_at`

// GetCreditTab loads a single CreditTabRecord by tab_id.
func (d *DB) GetCreditTab(tabID string) (CreditTabRecord, error) {
	if err := d.CheckOpen(); err != nil {
		return CreditTabRecord{}, err
	}
	rdb, release := d.rdb()
	defer release()
	rec, err := scanCreditTabRow(rdb.QueryRowContext(
		context.Background(),
		`SELECT `+creditTabSelectCols+` FROM credit_tabs WHERE tab_id = ?`,
		strings.TrimSpace(tabID),
	))
	if errors.Is(err, sql.ErrNoRows) {
		return CreditTabRecord{}, ErrCreditTabNotFound
	}
	return rec, err
}

// ListCreditTabs returns all credit_tabs rows matching role ("seller" | "buyer", or "" for all) ordered newest first.
func (d *DB) ListCreditTabs(role string) ([]CreditTabRecord, error) {
	if err := d.CheckOpen(); err != nil {
		return nil, err
	}
	rdb, release := d.rdb()
	defer release()
	var (
		rows *sql.Rows
		err  error
	)
	if normRole := strings.ToLower(strings.TrimSpace(role)); normRole != "" {
		rows, err = rdb.QueryContext(context.Background(),
			`SELECT `+creditTabSelectCols+` FROM credit_tabs WHERE role = ? ORDER BY created_at DESC`, normRole)
	} else {
		rows, err = rdb.QueryContext(context.Background(),
			`SELECT `+creditTabSelectCols+` FROM credit_tabs ORDER BY created_at DESC`)
	}
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []CreditTabRecord
	for rows.Next() {
		rec, sErr := scanCreditTabRow(rows)
		if sErr != nil {
			return nil, sErr
		}
		out = append(out, rec)
	}
	return out, rows.Err()
}

// UpdateCreditTabSellerURL updates seller_url on a persisted buyer credit tab when a peer rotates endpoint origin.
func (d *DB) UpdateCreditTabSellerURL(tabID, sellerURL string) error {
	if err := d.CheckOpen(); err != nil {
		return err
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	_, err := d.sql.ExecContext(context.Background(),
		`UPDATE credit_tabs SET seller_url = ?, updated_at = ? WHERE tab_id = ?`,
		strings.TrimRight(strings.TrimSpace(sellerURL), "/"), time.Now().Unix(), strings.TrimSpace(tabID),
	)
	return err
}

// ReserveBuyerCreditTabDraw atomically reserves amountSats on an active buyer-role credit tab for
// (net, sellerPub/sellerURL) so concurrent buyer goroutines never over-allocate a local tab.
func (d *DB) ReserveBuyerCreditTabDraw(net, sellerPub, sellerURL string, amountSats uint64, nowUnix int64) (CreditTabRecord, bool, error) {
	if err := d.CheckOpen(); err != nil {
		return CreditTabRecord{}, false, err
	}
	if amountSats == 0 {
		return CreditTabRecord{}, false, nil
	}
	normNet := strings.ToLower(strings.TrimSpace(net))
	normSeller := strings.ToLower(strings.TrimSpace(sellerPub))
	normURL := strings.TrimRight(strings.TrimSpace(sellerURL), "/")

	d.mu.Lock()
	defer d.mu.Unlock()

	ctx := context.Background()
	var rec CreditTabRecord
	var qErr error
	if normSeller != "" {
		rec, qErr = scanCreditTabRow(d.sql.QueryRowContext(ctx,
			`SELECT `+creditTabSelectCols+` FROM credit_tabs
			 WHERE role = 'buyer' AND net = ? AND seller_pub = ? AND status = 'active'
			   AND expires_at > ? AND (remaining_sats - reserved_sats) >= ?
			 ORDER BY remaining_sats ASC, created_at ASC LIMIT 1`,
			normNet, normSeller, nowUnix, amountSats,
		))
	} else if normURL != "" {
		rec, qErr = scanCreditTabRow(d.sql.QueryRowContext(ctx,
			`SELECT `+creditTabSelectCols+` FROM credit_tabs
			 WHERE role = 'buyer' AND net = ? AND seller_url = ? AND status = 'active'
			   AND expires_at > ? AND (remaining_sats - reserved_sats) >= ?
			 ORDER BY remaining_sats ASC, created_at ASC LIMIT 1`,
			normNet, normURL, nowUnix, amountSats,
		))
	} else {
		return CreditTabRecord{}, false, nil
	}
	if errors.Is(qErr, sql.ErrNoRows) {
		return CreditTabRecord{}, false, nil
	}
	if qErr != nil {
		return CreditTabRecord{}, false, qErr
	}
	res, uErr := d.sql.ExecContext(ctx,
		`UPDATE credit_tabs
		 SET reserved_sats = reserved_sats + ?, call_seq = call_seq + 1, updated_at = ?
		 WHERE tab_id = ? AND role = 'buyer' AND (remaining_sats - reserved_sats) >= ?`,
		amountSats, nowUnix, rec.TabID, amountSats,
	)
	if uErr != nil {
		return CreditTabRecord{}, false, uErr
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return CreditTabRecord{}, false, nil
	}
	rec.ReservedSats += amountSats
	rec.CallSeq++
	return rec, true, nil
}

// FinishBuyerCreditTabDraw commits or aborts a local buyer tab reservation and optionally clamps
// remaining_sats downward to match Seller's authoritative X-Nektar-Tab-Remaining balance.
func (d *DB) FinishBuyerCreditTabDraw(tabID string, amountSats uint64, commit bool, sellerRemaining *uint64) error {
	if err := d.CheckOpen(); err != nil {
		return err
	}
	d.mu.Lock()
	defer d.mu.Unlock()

	ctx := context.Background()
	rec, err := scanCreditTabRow(d.sql.QueryRowContext(ctx,
		`SELECT `+creditTabSelectCols+` FROM credit_tabs WHERE tab_id = ? AND role = 'buyer'`,
		strings.TrimSpace(tabID),
	))
	if err != nil {
		return err
	}
	newRes := uint64(0)
	if rec.ReservedSats > amountSats {
		newRes = rec.ReservedSats - amountSats
	}
	newRem := rec.RemainingSats
	if commit {
		if newRem >= amountSats {
			newRem -= amountSats
		} else {
			newRem = 0
		}
	}
	if sellerRemaining != nil && *sellerRemaining < newRem {
		newRem = *sellerRemaining
	}
	if newRes > newRem {
		newRes = newRem
	}
	newStatus := rec.Status
	if newRem == 0 {
		newStatus = "exhausted"
	}
	_, err = d.sql.ExecContext(ctx,
		`UPDATE credit_tabs SET remaining_sats = ?, reserved_sats = ?, status = ?, updated_at = ? WHERE tab_id = ? AND role = 'buyer'`,
		newRem, newRes, newStatus, time.Now().Unix(), rec.TabID,
	)
	return err
}

// BuyerPeerAvailableTabSats returns total unreserved active prepaid satoshis available on buyer tabs for (net, sellerPub).
func (d *DB) BuyerPeerAvailableTabSats(net, sellerPub string, nowUnix int64) uint64 {
	if d == nil || d.CheckOpen() != nil {
		return 0
	}
	rdb, release := d.rdb()
	defer release()
	var sum int64
	_ = rdb.QueryRowContext(context.Background(),
		`SELECT COALESCE(SUM(remaining_sats - reserved_sats), 0)
		 FROM credit_tabs
		 WHERE role = 'buyer' AND net = ? AND seller_pub = ? AND status = 'active' AND expires_at > ?`,
		strings.ToLower(strings.TrimSpace(net)),
		strings.ToLower(strings.TrimSpace(sellerPub)),
		nowUnix,
	).Scan(&sum)
	if sum <= 0 {
		return 0
	}
	return uint64(sum)
}

// TotalBuyerRemainingTabSats returns total remaining prepaid satoshis across all active buyer tabs
// on net so tab sizing never exceeds remaining Policy.MaxPerDay budget.
func (d *DB) TotalBuyerRemainingTabSats(net string, nowUnix int64) uint64 {
	if d == nil || d.CheckOpen() != nil {
		return 0
	}
	rdb, release := d.rdb()
	defer release()
	var sum int64
	_ = rdb.QueryRowContext(context.Background(),
		`SELECT COALESCE(SUM(remaining_sats), 0)
		 FROM credit_tabs
		 WHERE role = 'buyer' AND net = ? AND status = 'active' AND expires_at > ?`,
		strings.ToLower(strings.TrimSpace(net)),
		nowUnix,
	).Scan(&sum)
	if sum <= 0 {
		return 0
	}
	return uint64(sum)
}

// ReserveSellerCreditTabDeduction atomically enforces idempotency + non-negative balance reservation
// on Seller for one incoming (tab_id, call_nonce) draw. Concurrent parallel requests against the same
// tab serialize under d.mu + SQLite transaction and can NEVER overdraw remaining_sats.
func (d *DB) ReserveSellerCreditTabDeduction(in SellerTabReserveInput) (SellerTabReserveResult, error) {
	if err := d.CheckOpen(); err != nil {
		return SellerTabReserveResult{}, err
	}
	tabID := strings.TrimSpace(in.TabID)
	nonce := strings.TrimSpace(in.CallNonce)
	buyerLower := strings.ToLower(strings.TrimSpace(in.BuyerPub))
	if tabID == "" || nonce == "" || buyerLower == "" || in.AmountSats == 0 {
		return SellerTabReserveResult{}, errors.New("store: tabId, buyerPub, callNonce, and positive amountSats are required")
	}

	d.mu.Lock()
	defer d.mu.Unlock()

	ctx := context.Background()
	tx, err := d.sql.BeginTx(ctx, nil)
	if err != nil {
		return SellerTabReserveResult{}, err
	}
	defer func() { _ = tx.Rollback() }()

	rec, qErr := scanCreditTabRow(tx.QueryRowContext(ctx,
		`SELECT `+creditTabSelectCols+` FROM credit_tabs WHERE tab_id = ? AND role = 'seller'`,
		tabID,
	))
	if errors.Is(qErr, sql.ErrNoRows) {
		return SellerTabReserveResult{}, ErrCreditTabNotFound
	}
	if qErr != nil {
		return SellerTabReserveResult{}, qErr
	}
	if in.Net != "" && !strings.EqualFold(rec.Net, in.Net) {
		return SellerTabReserveResult{}, ErrCreditTabNotFound
	}
	if !strings.EqualFold(rec.BuyerPub, buyerLower) {
		return SellerTabReserveResult{}, errors.New("store: credit tab buyerPub mismatch")
	}

	if prevRes, handled, pErr := checkExistingSellerTabDeductionTx(ctx, tx, rec, in); handled || pErr != nil {
		return prevRes, pErr
	}

	if rec.ExpiresAt <= in.NowUnix || rec.Status == "expired" {
		return SellerTabReserveResult{}, ErrCreditTabExpired
	}
	avail := uint64(0)
	if rec.RemainingSats > rec.ReservedSats {
		avail = rec.RemainingSats - rec.ReservedSats
	}
	if avail < in.AmountSats {
		return SellerTabReserveResult{}, &CreditTabInsufficientError{
			TabID:         tabID,
			RequestedSats: in.AmountSats,
			AvailableSats: avail,
		}
	}

	if _, err := tx.ExecContext(ctx,
		`UPDATE credit_tabs SET reserved_sats = reserved_sats + ?, updated_at = ?
		 WHERE tab_id = ? AND role = 'seller' AND (remaining_sats - reserved_sats) >= ?`,
		in.AmountSats, in.NowUnix, tabID, in.AmountSats,
	); err != nil {
		return SellerTabReserveResult{}, err
	}
	if _, err := tx.ExecContext(ctx,
		`INSERT INTO credit_tab_deductions (tab_id, call_nonce, kind, target_ref, amount_sats, remaining_after, status, created_at)
		 VALUES (?, ?, ?, ?, ?, 0, 'reserved', ?)`,
		tabID, nonce, in.Kind, in.TargetRef, in.AmountSats, in.NowUnix,
	); err != nil {
		return SellerTabReserveResult{}, err
	}
	if err := tx.Commit(); err != nil {
		return SellerTabReserveResult{}, err
	}
	rec.ReservedSats += in.AmountSats
	return SellerTabReserveResult{
		Tab:            rec,
		RemainingAfter: avail - in.AmountSats,
	}, nil
}

func checkExistingSellerTabDeductionTx(
	ctx context.Context,
	tx *sql.Tx,
	rec CreditTabRecord,
	in SellerTabReserveInput,
) (SellerTabReserveResult, bool, error) {
	var prevKind, prevTarget, prevStatus string
	var prevAmt, prevRemAfter uint64
	var prevResp []byte
	err := tx.QueryRowContext(ctx,
		`SELECT kind, target_ref, amount_sats, remaining_after, status, response_json
		 FROM credit_tab_deductions WHERE tab_id = ? AND call_nonce = ?`,
		rec.TabID, strings.TrimSpace(in.CallNonce),
	).Scan(&prevKind, &prevTarget, &prevAmt, &prevRemAfter, &prevStatus, &prevResp)
	if errors.Is(err, sql.ErrNoRows) {
		return SellerTabReserveResult{}, false, nil
	}
	if err != nil {
		return SellerTabReserveResult{}, true, err
	}
	if prevKind != in.Kind || prevTarget != in.TargetRef || prevAmt != in.AmountSats {
		return SellerTabReserveResult{}, true, ErrCreditTabCallConflict
	}
	if prevStatus == "reserved" {
		return SellerTabReserveResult{}, true, ErrCreditTabCallInFlight
	}
	curAvail := uint64(0)
	if rec.RemainingSats > rec.ReservedSats {
		curAvail = rec.RemainingSats - rec.ReservedSats
	}
	_ = prevRemAfter
	return SellerTabReserveResult{
		Tab:              rec,
		AlreadyCommitted: true,
		CachedResponse:   prevResp,
		RemainingAfter:   curAvail,
	}, true, nil
}

// CommitSellerCreditTabDeduction finalizes a reserved tab draw after successful Box execution or
// Capsule disclosure, deducting amount_sats from remaining_sats and caching responseJSON for retries.
func (d *DB) CommitSellerCreditTabDeduction(tabID, callNonce string, responseJSON []byte) (uint64, error) {
	if err := d.CheckOpen(); err != nil {
		return 0, err
	}
	d.mu.Lock()
	defer d.mu.Unlock()

	ctx := context.Background()
	tx, err := d.sql.BeginTx(ctx, nil)
	if err != nil {
		return 0, err
	}
	defer func() { _ = tx.Rollback() }()

	var amt uint64
	var st string
	if err := tx.QueryRowContext(ctx,
		`SELECT amount_sats, status FROM credit_tab_deductions WHERE tab_id = ? AND call_nonce = ?`,
		strings.TrimSpace(tabID), strings.TrimSpace(callNonce),
	).Scan(&amt, &st); err != nil {
		return 0, err
	}
	if st == "committed" {
		var remAfter uint64
		_ = tx.QueryRowContext(ctx, `SELECT remaining_sats FROM credit_tabs WHERE tab_id = ?`, strings.TrimSpace(tabID)).Scan(&remAfter)
		return remAfter, nil
	}

	var curRem, curRes uint64
	if err := tx.QueryRowContext(ctx,
		`SELECT remaining_sats, reserved_sats FROM credit_tabs WHERE tab_id = ? AND role = 'seller'`,
		strings.TrimSpace(tabID),
	).Scan(&curRem, &curRes); err != nil {
		return 0, err
	}
	if curRem < amt {
		return 0, ErrCreditTabInsufficient
	}
	newRem := curRem - amt
	newRes := uint64(0)
	if curRes > amt {
		newRes = curRes - amt
	}
	newStatus := "active"
	if newRem == 0 {
		newStatus = "exhausted"
	}
	now := time.Now().Unix()
	if _, err := tx.ExecContext(ctx,
		`UPDATE credit_tabs
		 SET remaining_sats = ?, reserved_sats = ?, call_seq = call_seq + 1, status = ?, updated_at = ?
		 WHERE tab_id = ? AND role = 'seller'`,
		newRem, newRes, newStatus, now, strings.TrimSpace(tabID),
	); err != nil {
		return 0, err
	}
	if _, err := tx.ExecContext(ctx,
		`UPDATE credit_tab_deductions
		 SET status = 'committed', remaining_after = ?, response_json = ?
		 WHERE tab_id = ? AND call_nonce = ?`,
		newRem, responseJSON, strings.TrimSpace(tabID), strings.TrimSpace(callNonce),
	); err != nil {
		return 0, err
	}
	if err := tx.Commit(); err != nil {
		return 0, err
	}
	return newRem, nil
}

// AbortSellerCreditTabDeduction releases a transient reservation when WASM execution or reveal fails,
// ensuring failed Seller executions charge the Buyer 0 satoshis.
func (d *DB) AbortSellerCreditTabDeduction(tabID, callNonce string) {
	if d == nil || d.CheckOpen() != nil {
		return
	}
	d.mu.Lock()
	defer d.mu.Unlock()

	ctx := context.Background()
	tx, err := d.sql.BeginTx(ctx, nil)
	if err != nil {
		return
	}
	defer func() { _ = tx.Rollback() }()

	var amt uint64
	var st string
	if err := tx.QueryRowContext(ctx,
		`SELECT amount_sats, status FROM credit_tab_deductions WHERE tab_id = ? AND call_nonce = ?`,
		strings.TrimSpace(tabID), strings.TrimSpace(callNonce),
	).Scan(&amt, &st); err != nil || st != "reserved" {
		return
	}
	_, _ = tx.ExecContext(ctx,
		`DELETE FROM credit_tab_deductions WHERE tab_id = ? AND call_nonce = ? AND status = 'reserved'`,
		strings.TrimSpace(tabID), strings.TrimSpace(callNonce),
	)
	_, _ = tx.ExecContext(ctx,
		`UPDATE credit_tabs
		 SET reserved_sats = CASE WHEN reserved_sats >= ? THEN reserved_sats - ? ELSE 0 END, updated_at = ?
		 WHERE tab_id = ? AND role = 'seller'`,
		amt, amt, time.Now().Unix(), strings.TrimSpace(tabID),
	)
	if cErr := tx.Commit(); cErr != nil {
		log.Printf("store: commit credit tab reservation release %s/%s: %v", tabID, callNonce, cErr)
	}
}
