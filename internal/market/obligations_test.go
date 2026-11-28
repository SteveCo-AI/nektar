package market

import (
	"context"
	"time"

	"github.com/kryptokrates/nektar/internal/chain"
	"github.com/kryptokrates/nektar/internal/store"
)

// Test-only obligation helpers relocated from obligations.go so production code exposes only
// the canonical buildRevealObligationRecord + ReconcileSingleEscrowObligation path.

func RecordRevealOwed(db *store.DB, dealID, sellerPub, txid string, amountSats uint64, deadlineUnix int64) error {
	return RecordRevealOwedWithEscrow(db, dealID, sellerPub, txid, amountSats, deadlineUnix, nil)
}

func RecordRevealOwedWithEscrow(db *store.DB, dealID, sellerPub, txid string, amountSats uint64, deadlineUnix int64, escrow *EscrowObligationPayload) error {
	if db == nil || dealID == "" {
		return nil
	}
	nowUnix := time.Now().Unix()
	rec := buildRevealObligationRecord(dealID, sellerPub, txid, amountSats, nowUnix, escrow)
	if deadlineUnix > 0 {
		rec.DeadlineUnix = deadlineUnix
	}
	return db.UpsertObligation(rec)
}

func ReconcileEscrowObligations(ctx context.Context, db *store.DB, port *chain.Port, nowUnix int64) (ObligationReconcileReport, error) {
	return reconcileEscrowObligationsFiltered(ctx, db, port, "", "", nowUnix)
}
