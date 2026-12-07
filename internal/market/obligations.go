package market

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"math/big"
	"strings"
	"time"

	"github.com/bsv-blockchain/go-sdk/transaction"
	"github.com/lightwebinc/bcommon/guard"

	"github.com/kryptokrates/nektar/internal/bstack"
	"github.com/kryptokrates/nektar/internal/chain"
	"github.com/kryptokrates/nektar/internal/contracts"
	"github.com/kryptokrates/nektar/internal/store"
)

const (
	ObligationRevealOwed       = "reveal_owed"
	ObligationDeliverPurchase  = "deliver_purchase"
	ObligationCountersigOwed   = "receipt_countersig_owed"
	ObligationProofUpgradeOwed = "proof_upgrade_owed"
	ObligationRefundClaimable  = "refund_claimable"
)

// PurchaseDeliveryObligationPayload persists the buyer's broadcast BRC-29/Escrow payment envelope
// in SQLite BEFORE PurchaseRequest delivery so an OS crash / SIGKILL / Hub 502 right after broadcast
// retries BuyerDeliverPurchase idempotently on restart with zero stranded satoshis.
type PurchaseDeliveryObligationPayload struct {
	DealID         string         `json:"dealId"`
	Offer          bstack.OfferAd `json:"offer"`
	PayTxID        string         `json:"payTxid"`
	PayBEEFHex     string         `json:"payBeefHex"`
	OutputIndex    uint32         `json:"outputIndex"`
	DerivPrefix    string           `json:"derivPrefix,omitempty"`
	DerivSuffix    string           `json:"derivSuffix,omitempty"`
	SenderKey      string           `json:"senderKey,omitempty"`
	TabSpend       *TabSpendVoucher `json:"tabSpend,omitempty"`
	DeferredNoSend bool             `json:"deferredNoSend,omitempty"`
}

// ObligationID returns the deterministic idempotency key for a deal obligation.
func ObligationID(dealID, kind string) string {
	return "ob:" + dealID + ":" + kind
}

// GrothClaimObligationSpec persists NektarGrothClaim covenant parameters so EscrowGuardian /
// ReconcileSingleEscrowObligation can autonomously broadcast BuildNektarGrothClaimRefundTx after RefundAfter.
type GrothClaimObligationSpec struct {
	StatementHashHex string `json:"statementHashHex"`
	HWrappedLoHex    string `json:"hWrappedLoHex"`
	HWrappedHiHex    string `json:"hWrappedHiHex"`
	ZKRootHex        string `json:"zkRootHex"`
	BatchSize        uint64 `json:"batchSize"`
	ReceiptHashHex   string `json:"receiptHashHex"`
	JournalRootHex   string `json:"journalRootHex"`
	QueryIDHex       string `json:"queryIdHex"`
	PayeePKH         string `json:"payeePkh"`
	DepositorPKH     string `json:"depositorPkh"`
	RefundAfter      uint64 `json:"refundAfter"`
	MaxFee           uint64 `json:"maxFee"`
}

func (g GrothClaimObligationSpec) toClaimParams() (contracts.NektarGrothClaimParams, error) {
	parseBig := func(s string) (*big.Int, error) {
		b, err := hex.DecodeString(strings.TrimSpace(s))
		if err != nil {
			return nil, err
		}
		return new(big.Int).SetBytes(b), nil
	}
	stmt, err := parseBig(g.StatementHashHex)
	if err != nil {
		return contracts.NektarGrothClaimParams{}, err
	}
	hwLo, err := parseBig(g.HWrappedLoHex)
	if err != nil {
		return contracts.NektarGrothClaimParams{}, err
	}
	hwHi, err := parseBig(g.HWrappedHiHex)
	if err != nil {
		return contracts.NektarGrothClaimParams{}, err
	}
	zkRoot, err := parseBig(g.ZKRootHex)
	if err != nil {
		return contracts.NektarGrothClaimParams{}, err
	}
	rcpt, err := hex.DecodeString(g.ReceiptHashHex)
	if err != nil {
		return contracts.NektarGrothClaimParams{}, err
	}
	jRoot, err := hex.DecodeString(g.JournalRootHex)
	if err != nil {
		return contracts.NektarGrothClaimParams{}, err
	}
	qID, err := hex.DecodeString(g.QueryIDHex)
	if err != nil {
		return contracts.NektarGrothClaimParams{}, err
	}
	payee, err := hex.DecodeString(g.PayeePKH)
	if err != nil {
		return contracts.NektarGrothClaimParams{}, err
	}
	dep, err := hex.DecodeString(g.DepositorPKH)
	if err != nil {
		return contracts.NektarGrothClaimParams{}, err
	}
	p := contracts.NektarGrothClaimParams{
		StatementHash: stmt,
		HWrappedLo:    hwLo,
		HWrappedHi:    hwHi,
		ZKRoot:        zkRoot,
		BatchSize:     new(big.Int).SetUint64(g.BatchSize),
		ReceiptHash:   rcpt,
		JournalRoot:   jRoot,
		QueryID:       qID,
		PayeePKH:      payee,
		DepositorPKH:  dep,
		RefundAfter:   g.RefundAfter,
		MaxFee:        g.MaxFee,
	}
	return p, p.Validate()
}

// EscrowObligationPayload stores the full DisclosureSale (or Gear 2 NektarGrothClaim) escrow metadata
// inside a reveal_owed / refund_claimable obligation so restarts can autonomously extract a revealed
// content key from chain OR broadcast Refund() after RefundAfter without counterparty cooperation.
type EscrowObligationPayload struct {
	OfferID         string                    `json:"offerId"`
	EscrowTxID      string                    `json:"escrowTxid"`
	EscrowVout      uint32                    `json:"escrowVout"`
	EscrowBEEF      string                    `json:"escrowBeefHex"`
	SellerPKH       string                    `json:"sellerPkh"`
	DepositorPKH    string                    `json:"depositorPkh"`
	Price           uint64                    `json:"price"`
	HWrapped        string                    `json:"hWrapped"`
	RefundAfter     uint64                    `json:"refundAfter"`
	MaxFee          uint64                    `json:"maxFee"`
	VerdictOutpoint string                    `json:"verdictOutpoint,omitempty"`
	GrothClaim      *GrothClaimObligationSpec `json:"grothClaim,omitempty"`
	RefundTxID      string                    `json:"refundTxid,omitempty"`
}

func (e EscrowObligationPayload) toParams() (contracts.DisclosureSaleParams, error) {
	sellerPKH, err := hex.DecodeString(e.SellerPKH)
	if err != nil {
		return contracts.DisclosureSaleParams{}, err
	}
	depPKH, err := hex.DecodeString(e.DepositorPKH)
	if err != nil {
		return contracts.DisclosureSaleParams{}, err
	}
	hw, err := hex.DecodeString(e.HWrapped)
	if err != nil {
		return contracts.DisclosureSaleParams{}, err
	}
	var vop []byte
	if strings.TrimSpace(e.VerdictOutpoint) != "" {
		vop, err = hex.DecodeString(strings.TrimSpace(e.VerdictOutpoint))
		if err != nil {
			return contracts.DisclosureSaleParams{}, err
		}
	}
	p := contracts.DisclosureSaleParams{
		SellerPKH:       sellerPKH,
		Price:           e.Price,
		HWrapped:        hw,
		RefundAfter:     e.RefundAfter,
		MaxFee:          e.MaxFee,
		DepositorPKH:    depPKH,
		VerdictOutpoint: vop,
	}
	return p, p.Validate()
}

// RecordCountersigOwed records a seller's open expectation for the buyer's bilateral DealReceipt countersignature.
func RecordCountersigOwed(db *store.DB, dealID, buyerPub, txid string, amountSats uint64, receiptJSON []byte) error {
	if db == nil || dealID == "" {
		return nil
	}
	return db.UpsertObligation(store.ObligationRecord{
		ID:           ObligationID(dealID, ObligationCountersigOwed),
		DealID:       dealID,
		Role:         "seller",
		Kind:         ObligationCountersigOwed,
		Counterparty: buyerPub,
		AmountSats:   amountSats,
		TxID:         txid,
		DeadlineUnix: time.Now().Add(24 * time.Hour).Unix(),
		Status:       "open",
		PayloadJSON:  receiptJSON,
	})
}

// RecordProofUpgradeOwed tracks a 0-conf settled deal/anchor awaiting mined BUMP confirmation.
func RecordProofUpgradeOwed(db *store.DB, dealID, role, counterparty, txid string, amountSats uint64) error {
	if db == nil || dealID == "" || txid == "" {
		return nil
	}
	return db.UpsertObligation(store.ObligationRecord{
		ID:           ObligationID(dealID, ObligationProofUpgradeOwed),
		DealID:       dealID,
		Role:         role,
		Kind:         ObligationProofUpgradeOwed,
		Counterparty: counterparty,
		AmountSats:   amountSats,
		TxID:         txid,
		DeadlineUnix: time.Now().Add(6 * time.Hour).Unix(),
		Status:       "open",
	})
}

// ObligationReconcileReport summarizes one durable obligations reconciliation sweep.
type ObligationReconcileReport struct {
	Checked              int      `json:"checked"`
	Fulfilled            int      `json:"fulfilled"`
	MarkedOverdue        int      `json:"markedOverdue"`
	RefundClaimable      int      `json:"refundClaimable"`
	StillOpen            int      `json:"stillOpen"`
	KeysExtractedOnChain int      `json:"keysExtractedOnChain,omitempty"`
	ExtractedKeyHex      string   `json:"extractedKeyHex,omitempty"`
	ExtractedClaimTxID   string   `json:"extractedClaimTxid,omitempty"`
	RefundsBroadcast     int      `json:"refundsBroadcast,omitempty"`
	RefundsSettled       int      `json:"refundsSettled,omitempty"`
	RefundPendingTxID    string   `json:"refundPendingTxid,omitempty"`
	RefundTxIDs          []string `json:"refundTxids,omitempty"`
}

func fulfillDealEscrowObligations(db *store.DB, obID, dealID string) error {
	for _, id := range []string{obID, ObligationID(dealID, ObligationRevealOwed), ObligationID(dealID, ObligationRefundClaimable)} {
		if err := db.FulfillObligation(id); err != nil {
			return fmt.Errorf("market: fulfill obligation %s: %w", id, err)
		}
	}
	return nil
}

// ReconcileObligations sweeps open obligations across restarts/upgrades:
//   - fulfills reveal_owed if the corresponding deal is settled,
//   - transitions expired reveal_owed into overdue + creates a durable refund_claimable obligation,
//   - fulfills receipt_countersig_owed if the deal already holds a verified bilateral DealReceipt,
//   - fulfills proof_upgrade_owed when isTxSettled(txid) confirms a verified BUMP at SettleDepth.
func ReconcileObligations(_ context.Context, db *store.DB, isTxSettled func(txid string) bool, nowUnix int64) (ObligationReconcileReport, error) {
	var rep ObligationReconcileReport
	if db == nil {
		return rep, nil
	}
	if nowUnix <= 0 {
		nowUnix = time.Now().Unix()
	}
	openList, err := db.ListObligations("open", 500) //nolint:contextcheck // external non-ctx dependency
	if err != nil {
		return rep, err
	}
	var errs []error
	for _, ob := range openList {
		rep.Checked++
		if obErr := reconcileOneOpenObligation(db, ob, isTxSettled, nowUnix, &rep); obErr != nil { //nolint:contextcheck // external non-ctx dependency
			errs = append(errs, obErr)
		}
	}
	return rep, errors.Join(errs...)
}

func reconcileOneOpenObligation(db *store.DB, ob store.ObligationRecord, isTxSettled func(txid string) bool, nowUnix int64, rep *ObligationReconcileReport) error {
	deal, dealErr := db.GetDeal(ob.DealID)
	switch ob.Kind {
	case ObligationRevealOwed:
		return reconcileRevealOwedObligation(db, ob, deal, dealErr, nowUnix, rep)
	case ObligationCountersigOwed:
		return reconcileCountersigOwedObligation(db, ob, deal, dealErr, nowUnix, rep)
	case ObligationProofUpgradeOwed:
		return reconcileProofUpgradeOwedObligation(db, ob, isTxSettled, nowUnix, rep)
	default:
		if ob.DeadlineUnix > 0 && nowUnix >= ob.DeadlineUnix && ob.Kind != ObligationRefundClaimable {
			return markObligationOverdue(db, ob.ID, "obligation deadline elapsed", rep)
		}
		rep.StillOpen++
		return nil
	}
}

func fulfillTrackedObligation(db *store.DB, obID, kind string, rep *ObligationReconcileReport) error {
	if fErr := db.FulfillObligation(obID); fErr != nil {
		log.Printf("market: fulfill %s %s: %v", kind, obID, fErr)
		return fErr
	}
	rep.Fulfilled++
	return nil
}

func markObligationOverdue(db *store.DB, obID, reason string, rep *ObligationReconcileReport) error {
	if uErr := db.UpdateObligationStatus(obID, "overdue", reason, true); uErr != nil {
		log.Printf("market: mark obligation overdue %s: %v", obID, uErr)
		return uErr
	}
	rep.MarkedOverdue++
	return nil
}

func reconcileRevealOwedObligation(db *store.DB, ob store.ObligationRecord, deal store.DealRecord, dealErr error, nowUnix int64, rep *ObligationReconcileReport) error {
	if dealErr == nil && deal.Status == "settled" {
		return fulfillTrackedObligation(db, ob.ID, "reveal_owed", rep)
	}
	if ob.DeadlineUnix <= 0 || nowUnix < ob.DeadlineUnix {
		rep.StillOpen++
		return nil
	}
	var errs []error
	if err := markObligationOverdue(db, ob.ID, fmt.Sprintf("seller reveal deadline %d elapsed without key delivery", ob.DeadlineUnix), rep); err != nil {
		errs = append(errs, err)
	}
	if uErr := db.UpsertObligation(store.ObligationRecord{
		ID:           ObligationID(ob.DealID, ObligationRefundClaimable),
		DealID:       ob.DealID,
		Role:         "buyer",
		Kind:         ObligationRefundClaimable,
		Counterparty: ob.Counterparty,
		AmountSats:   ob.AmountSats,
		TxID:         ob.TxID,
		DeadlineUnix: ob.DeadlineUnix,
		Status:       "open",
		LastError:    "reveal deadline passed; eligible for escrow refund / dispute evidence",
		PayloadJSON:  ob.PayloadJSON,
	}); uErr != nil {
		log.Printf("market: upsert refund_claimable %s: %v", ob.DealID, uErr)
		errs = append(errs, uErr)
	} else {
		rep.RefundClaimable++
	}
	return errors.Join(errs...)
}

func reconcileCountersigOwedObligation(db *store.DB, ob store.ObligationRecord, deal store.DealRecord, dealErr error, nowUnix int64, rep *ObligationReconcileReport) error {
	if dealErr == nil && len(deal.DealReceiptJSON) > 0 {
		var rcp DealReceipt
		if json.Unmarshal(deal.DealReceiptJSON, &rcp) == nil && VerifyDealReceipt(rcp, true).Bilateral {
			return fulfillTrackedObligation(db, ob.ID, "countersig_owed", rep)
		}
	}
	if ob.DeadlineUnix > 0 && nowUnix >= ob.DeadlineUnix {
		return markObligationOverdue(db, ob.ID, "buyer bilateral receipt countersignature deadline elapsed", rep)
	}
	rep.StillOpen++
	return nil
}

func reconcileProofUpgradeOwedObligation(db *store.DB, ob store.ObligationRecord, isTxSettled func(txid string) bool, nowUnix int64, rep *ObligationReconcileReport) error {
	if isProofUpgradeSettled(db, ob, isTxSettled) {
		return fulfillTrackedObligation(db, ob.ID, "proof_upgrade_owed", rep)
	}
	if ob.DeadlineUnix > 0 && nowUnix >= ob.DeadlineUnix {
		return markObligationOverdue(db, ob.ID, "mined BUMP proof upgrade overdue", rep)
	}
	rep.StillOpen++
	return nil
}

func isProofUpgradeSettled(db *store.DB, ob store.ObligationRecord, isTxSettled func(txid string) bool) bool {
	if isTxSettled != nil {
		return ob.TxID != "" && isTxSettled(ob.TxID)
	}
	if deal, dealErr := db.GetDeal(ob.DealID); dealErr == nil && deal.ConfirmHeight > 0 {
		return true
	}
	if ob.TxID == "" {
		return false
	}
	ok, _ := db.IsAnchorSettled(ob.TxID)
	return ok
}

// ReconcileSingleEscrowObligation performs autonomous on-chain DisclosureSale recovery strictly for one
// escrowTxID (and optional dealID), preventing concurrent EscrowGuardian workflows from observing or
// claiming another escrow's refund or key extraction.
func ReconcileSingleEscrowObligation(ctx context.Context, db *store.DB, port *chain.Port, dealID, escrowTxID string, nowUnix int64) (ObligationReconcileReport, error) {
	return reconcileEscrowObligationsFiltered(ctx, db, port, strings.TrimSpace(dealID), strings.TrimSpace(escrowTxID), nowUnix)
}

func reconcileEscrowObligationsFiltered(ctx context.Context, db *store.DB, port *chain.Port, filterDealID, filterEscrowTxID string, nowUnix int64) (ObligationReconcileReport, error) {
	var rep ObligationReconcileReport
	if db == nil || port == nil {
		return rep, nil
	}
	if nowUnix <= 0 {
		nowUnix = time.Now().Unix()
	}
	openList, err := db.ListObligations("open", 500) //nolint:contextcheck // external non-ctx dependency
	if err != nil {
		return rep, err
	}
	curHeight, _ := port.Height(ctx)
	var errs []error
	for _, ob := range openList {
		if (ob.Kind != ObligationRevealOwed && ob.Kind != ObligationRefundClaimable) || len(ob.PayloadJSON) == 0 {
			continue
		}
		var esc EscrowObligationPayload
		if json.Unmarshal(ob.PayloadJSON, &esc) != nil || esc.EscrowTxID == "" || esc.EscrowBEEF == "" {
			continue
		}
		if filterEscrowTxID != "" && !strings.EqualFold(esc.EscrowTxID, filterEscrowTxID) {
			continue
		}
		if filterDealID != "" && filterEscrowTxID == "" && ob.DealID != filterDealID {
			continue
		}
		if rErr := reconcileOneEscrow(ctx, escrowReconcileArgs{
			db: db, port: port, ob: ob, esc: esc, curHeight: curHeight, nowUnix: nowUnix, rep: &rep,
		}); rErr != nil {
			errs = append(errs, rErr)
		}
	}
	return rep, errors.Join(errs...)
}

type escrowReconcileArgs struct {
	db        *store.DB
	port      *chain.Port
	ob        store.ObligationRecord
	esc       EscrowObligationPayload
	curHeight uint32
	nowUnix   int64
	rep       *ObligationReconcileReport
}

func reconcileOneEscrow(ctx context.Context, a escrowReconcileArgs) error {
	db, port, ob, esc, curHeight, nowUnix, rep := a.db, a.port, a.ob, a.esc, a.curHeight, a.nowUnix, a.rep
	rep.Checked++

	// 1. Check if Seller already spent the escrow on-chain via DisclosureSale.Buy(k)!
	// Fail closed on spender-lookup transport errors: never treat an outage as unspent or race a Refund().
	spendTx, vin, found, fErr := port.FindSpendingTx(ctx, esc.EscrowTxID, esc.EscrowVout)
	if fErr != nil {
		return recordEscrowObligationNote(db, ob.ID, "spender lookup unavailable: "+fErr.Error(), rep) //nolint:contextcheck // external non-ctx dependency
	}
	if found && spendTx != nil {
		if handled, err := handleSpentEscrowKeyExtraction(db, ob, esc, spendTx, vin, rep); handled || err != nil { //nolint:contextcheck // external non-ctx dependency
			return err
		}
	}

	// 1b. If a Refund() tx was already broadcast on a live network, wait until it mines to SettleDepth
	// before fulfilling the obligation and marking the deal refunded.
	if esc.RefundTxID != "" {
		return reconcileBroadcastEscrowRefund(ctx, db, port, ob, esc, rep)
	}

	// 2. Check if RefundAfter has elapsed in its matching F-02 locktime domain.
	lockTime, readyForRefund := escrowRefundLockTime(esc.RefundAfter, curHeight, nowUnix)
	if !readyForRefund {
		rep.StillOpen++
		return nil
	}
	return broadcastEscrowRefundTx(ctx, db, port, escrowRefundTarget{ob: ob, esc: esc, lockTime: lockTime}, rep)
}

type escrowRefundTarget struct {
	ob       store.ObligationRecord
	esc      EscrowObligationPayload
	lockTime uint32
}

func recordEscrowObligationNote(db *store.DB, obID, note string, rep *ObligationReconcileReport) error {
	if uErr := db.UpdateObligationStatus(obID, "open", note, true); uErr != nil {
		log.Printf("market: update obligation %s (%s): %v", obID, note, uErr)
		return uErr
	}
	rep.StillOpen++
	return nil
}

func handleSpentEscrowKeyExtraction(db *store.DB, ob store.ObligationRecord, esc EscrowObligationPayload, spendTx *transaction.Transaction, vin int, rep *ObligationReconcileReport) (bool, error) {
	revealedK, kErr := contracts.ExtractRevealedKeyFromBuyTx(spendTx, vin, esc.HWrapped)
	if kErr != nil {
		revealedK = nil
	}
	if len(revealedK) == 0 {
		return false, nil
	}
	keyHex := hex.EncodeToString(revealedK)
	if deal, dErr := db.GetDeal(ob.DealID); dErr == nil {
		deal.ClaimKeyHex = keyHex
		if deal.Status == "paid_awaiting_reveal" || deal.Status == "expired" || deal.Status == "failed" || deal.Status == "refund_broadcast" {
			deal.Status = "key_extracted_onchain"
			deal.Error = ""
		}
		if ok, casErr := db.UpdateDealCAS(deal); casErr != nil {
			log.Printf("market: UpdateDealCAS key_extracted %s: %v", ob.DealID, casErr)
			return true, casErr
		} else if !ok {
			log.Printf("market: UpdateDealCAS key_extracted %s conflict (will retry)", ob.DealID)
			rep.StillOpen++
			return true, nil
		}
	}
	if err := fulfillDealEscrowObligations(db, ob.ID, ob.DealID); err != nil {
		log.Printf("market: %v", err)
		return true, err
	}
	rep.Fulfilled++
	rep.KeysExtractedOnChain++
	if rep.ExtractedKeyHex == "" {
		rep.ExtractedKeyHex = keyHex
		rep.ExtractedClaimTxID = spendTx.TxID().String()
	}
	return true, nil
}

func reconcileBroadcastEscrowRefund(ctx context.Context, db *store.DB, port *chain.Port, ob store.ObligationRecord, esc EscrowObligationPayload, rep *ObligationReconcileReport) error {
	refundSettled := isEscrowRefundSettled(ctx, port, esc.RefundTxID)
	if !refundSettled {
		rep.RefundPendingTxID = esc.RefundTxID
		rep.StillOpen++
		return nil
	}
	if err := markDealRefundedCAS(db, ob.DealID, esc.RefundTxID); err != nil { //nolint:contextcheck // external non-ctx dependency
		return err
	}
	if err := fulfillDealEscrowObligations(db, ob.ID, ob.DealID); err != nil { //nolint:contextcheck // external non-ctx dependency
		log.Printf("market: %v", err)
		return err
	}
	rep.Fulfilled++
	rep.RefundsSettled++
	rep.RefundTxIDs = append(rep.RefundTxIDs, esc.RefundTxID)
	return nil
}

func isEscrowRefundSettled(ctx context.Context, port *chain.Port, refundTxID string) bool {
	if port.Network() == "memory" {
		return true
	}
	mp, bh, ok, pErr := port.ProofChecked(ctx, refundTxID)
	if pErr != nil || !ok || mp == nil {
		return false
	}
	depth := max(port.SettleDepth(), 1)
	tip, tErr := port.Height(ctx)
	return tErr == nil && tip >= bh && int(tip-bh)+1 >= depth
}

func markDealRefundedCAS(db *store.DB, dealID, refundTxID string) error {
	deal, dErr := db.GetDeal(dealID)
	if dErr != nil {
		deal = store.DealRecord{Status: "settled"}
	}
	if deal.Status == "settled" {
		return nil
	}
	deal.Status = "refunded"
	deal.Error = "refund_txid=" + refundTxID
	if _, casErr := db.UpdateDealCAS(deal); casErr != nil {
		log.Printf("market: UpdateDealCAS refunded %s: %v", dealID, casErr)
		return casErr
	}
	return nil
}

func escrowRefundLockTime(refundAfter uint64, curHeight uint32, nowUnix int64) (uint32, bool) {
	if refundAfter < 500_000_000 {
		if uint64(curHeight) >= refundAfter {
			return curHeight, true
		}
		return 0, false
	}
	if uint64(nowUnix) >= refundAfter {
		return uint32(nowUnix), true
	}
	return 0, false
}

func broadcastEscrowRefundTx(ctx context.Context, db *store.DB, port *chain.Port, target escrowRefundTarget, rep *ObligationReconcileReport) error {
	ob, esc, lockTime := target.ob, target.esc, target.lockTime
	rawBEEF, dErr := hex.DecodeString(esc.EscrowBEEF)
	if dErr != nil {
		return recordEscrowObligationNote(db, ob.ID, "corrupt escrow BEEF hex", rep) //nolint:contextcheck // external non-ctx dependency
	}
	_, escrowTx, _, bErr := guard.ParseBEEF(rawBEEF, guard.DefaultBound)
	if bErr != nil || escrowTx == nil {
		return recordEscrowObligationNote(db, ob.ID, "parse escrow BEEF failed", rep) //nolint:contextcheck // external non-ctx dependency
	}
	var (
		refundTx *transaction.Transaction
		rErr     error
	)
	if esc.GrothClaim != nil {
		cParams, cErr := esc.GrothClaim.toClaimParams()
		if cErr != nil {
			return recordEscrowObligationNote(db, ob.ID, "invalid GrothClaim params: "+cErr.Error(), rep) //nolint:contextcheck // external non-ctx dependency
		}
		refundTx, rErr = contracts.BuildNektarGrothClaimRefundTxForNetwork(
			ctx, port.Network(), escrowTx, esc.EscrowVout, cParams, lockTime, 0, port.SignCovenantSighash,
		)
	} else {
		params, pErr := esc.toParams()
		if pErr != nil {
			return recordEscrowObligationNote(db, ob.ID, "invalid escrow params: "+pErr.Error(), rep) //nolint:contextcheck // external non-ctx dependency
		}
		refundTx, rErr = contracts.BuildDisclosureSaleRefundTx(
			ctx, escrowTx, esc.EscrowVout, params, lockTime, 0, port.SignCovenantSighash,
		)
	}
	if rErr != nil {
		return recordEscrowObligationNote(db, ob.ID, "build Refund tx: "+rErr.Error(), rep) //nolint:contextcheck // external non-ctx dependency
	}
	refundTxID, sErr := port.SubmitCovenantTx(ctx, refundTx)
	if sErr != nil {
		return recordEscrowObligationNote(db, ob.ID, "broadcast Refund tx: "+sErr.Error(), rep) //nolint:contextcheck // external non-ctx dependency
	}
	if _, aErr := port.AdoptReceived(ctx, refundTx); aErr != nil {
		log.Printf("market: AdoptReceived refund tx %s warning: %v", refundTxID, aErr)
	}
	if port.Network() == "memory" {
		if err := markDealRefundedCAS(db, ob.DealID, refundTxID); err != nil { //nolint:contextcheck // external non-ctx dependency
			return err
		}
		if err := fulfillDealEscrowObligations(db, ob.ID, ob.DealID); err != nil { //nolint:contextcheck // external non-ctx dependency
			log.Printf("market: %v", err)
			return err
		}
		rep.Fulfilled++
		rep.RefundsBroadcast++
		rep.RefundsSettled++
		rep.RefundTxIDs = append(rep.RefundTxIDs, refundTxID)
		return nil
	}
	// On live networks, persist refundTxID and keep obligations open until mined to SettleDepth.
	esc.RefundTxID = refundTxID
	updatedPayload, mErr := json.Marshal(esc)
	if mErr != nil {
		log.Printf("market: marshal updated escrow refund payload %s: %v", ob.DealID, mErr)
		return mErr
	}
	ob.PayloadJSON = updatedPayload
	ob.LastError = "refund broadcast; awaiting mined BUMP confirmation"
	if uErr := db.UpsertObligation(ob); uErr != nil { //nolint:contextcheck // external non-ctx dependency
		log.Printf("market: CRITICAL persist RefundTxID %s on obligation %s: %v", refundTxID, ob.ID, uErr)
		return uErr
	}
	if deal, dErr := db.GetDeal(ob.DealID); dErr == nil && deal.Status != "settled" { //nolint:contextcheck // external non-ctx dependency
		deal.Status = "refund_broadcast"
		deal.Error = "refund_txid=" + refundTxID
		if _, casErr := db.UpdateDealCAS(deal); casErr != nil { //nolint:contextcheck // external non-ctx dependency
			log.Printf("market: UpdateDealCAS refund_broadcast %s: %v", ob.DealID, casErr)
			return casErr
		}
	}
	rep.RefundsBroadcast++
	rep.RefundPendingTxID = refundTxID
	rep.RefundTxIDs = append(rep.RefundTxIDs, refundTxID)
	rep.StillOpen++
	return nil
}
