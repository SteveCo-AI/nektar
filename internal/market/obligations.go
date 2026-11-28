package market

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"strings"
	"time"

	"github.com/lightwebinc/bcommon/guard"

	"github.com/kryptokrates/nektar/internal/chain"
	"github.com/kryptokrates/nektar/internal/contracts"
	"github.com/kryptokrates/nektar/internal/store"
)

const (
	ObligationRevealOwed       = "reveal_owed"
	ObligationCountersigOwed   = "receipt_countersig_owed"
	ObligationProofUpgradeOwed = "proof_upgrade_owed"
	ObligationRefundClaimable  = "refund_claimable"
)

// ObligationID returns the deterministic idempotency key for a deal obligation.
func ObligationID(dealID, kind string) string {
	return "ob:" + dealID + ":" + kind
}

// EscrowObligationPayload stores the full DisclosureSale escrow metadata inside a buyer's
// reveal_owed / refund_claimable obligation so restarts can autonomously extract a revealed
// content key from chain OR broadcast Refund() after RefundAfter without seller cooperation.
type EscrowObligationPayload struct {
	OfferID      string `json:"offerId"`
	EscrowTxID   string `json:"escrowTxid"`
	EscrowVout   uint32 `json:"escrowVout"`
	EscrowBEEF   string `json:"escrowBeefHex"`
	SellerPKH    string `json:"sellerPkh"`
	DepositorPKH string `json:"depositorPkh"`
	Price        uint64 `json:"price"`
	HWrapped     string `json:"hWrapped"`
	RefundAfter  uint64 `json:"refundAfter"`
	MaxFee       uint64 `json:"maxFee"`
	RefundTxID   string `json:"refundTxid,omitempty"`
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
	p := contracts.DisclosureSaleParams{
		SellerPKH:    sellerPKH,
		Price:        e.Price,
		HWrapped:     hw,
		RefundAfter:  e.RefundAfter,
		MaxFee:       e.MaxFee,
		DepositorPKH: depPKH,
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
	openList, err := db.ListObligations("open", 500)
	if err != nil {
		return rep, err
	}
	var errs []error
	for _, ob := range openList {
		rep.Checked++
		deal, dealErr := db.GetDeal(ob.DealID)

		switch ob.Kind {
		case ObligationRevealOwed:
			if dealErr == nil && deal.Status == "settled" {
				if fErr := db.FulfillObligation(ob.ID); fErr != nil {
					log.Printf("market: fulfill reveal_owed %s: %v", ob.ID, fErr)
					errs = append(errs, fErr)
				} else {
					rep.Fulfilled++
				}
				continue
			}
			if ob.DeadlineUnix > 0 && nowUnix >= ob.DeadlineUnix {
				if uErr := db.UpdateObligationStatus(ob.ID, "overdue", fmt.Sprintf("seller reveal deadline %d elapsed without key delivery", ob.DeadlineUnix), true); uErr != nil {
					log.Printf("market: mark reveal_owed overdue %s: %v", ob.ID, uErr)
					errs = append(errs, uErr)
				} else {
					rep.MarkedOverdue++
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
				continue
			}
			rep.StillOpen++

		case ObligationCountersigOwed:
			if dealErr == nil && len(deal.DealReceiptJSON) > 0 {
				var rcp DealReceipt
				if json.Unmarshal(deal.DealReceiptJSON, &rcp) == nil && VerifyDealReceipt(rcp, true).Bilateral {
					if fErr := db.FulfillObligation(ob.ID); fErr != nil {
						log.Printf("market: fulfill countersig_owed %s: %v", ob.ID, fErr)
						errs = append(errs, fErr)
					} else {
						rep.Fulfilled++
					}
					continue
				}
			}
			if ob.DeadlineUnix > 0 && nowUnix >= ob.DeadlineUnix {
				if uErr := db.UpdateObligationStatus(ob.ID, "overdue", "buyer bilateral receipt countersignature deadline elapsed", true); uErr != nil {
					log.Printf("market: mark countersig_owed overdue %s: %v", ob.ID, uErr)
					errs = append(errs, uErr)
				} else {
					rep.MarkedOverdue++
				}
				continue
			}
			rep.StillOpen++

		case ObligationProofUpgradeOwed:
			settled := false
			if isTxSettled != nil {
				// Live/wired path: require verified BUMP at SettleDepth via isTxSettled; never trust bare ConfirmHeight.
				if ob.TxID != "" && isTxSettled(ob.TxID) {
					settled = true
				}
			} else {
				// Offline/unit-test fallback when no chain verifier callback is supplied.
				if dealErr == nil && deal.ConfirmHeight > 0 {
					settled = true
				}
				if !settled && ob.TxID != "" {
					if ok, _ := db.IsAnchorSettled(ob.TxID); ok {
						settled = true
					}
				}
			}
			if settled {
				if fErr := db.FulfillObligation(ob.ID); fErr != nil {
					log.Printf("market: fulfill proof_upgrade_owed %s: %v", ob.ID, fErr)
					errs = append(errs, fErr)
				} else {
					rep.Fulfilled++
				}
				continue
			}
			if ob.DeadlineUnix > 0 && nowUnix >= ob.DeadlineUnix {
				if uErr := db.UpdateObligationStatus(ob.ID, "overdue", "mined BUMP proof upgrade overdue", true); uErr != nil {
					log.Printf("market: mark proof_upgrade_owed overdue %s: %v", ob.ID, uErr)
					errs = append(errs, uErr)
				} else {
					rep.MarkedOverdue++
				}
				continue
			}
			rep.StillOpen++

		default:
			if ob.DeadlineUnix > 0 && nowUnix >= ob.DeadlineUnix && ob.Kind != ObligationRefundClaimable {
				if uErr := db.UpdateObligationStatus(ob.ID, "overdue", "obligation deadline elapsed", true); uErr != nil {
					log.Printf("market: mark obligation overdue %s: %v", ob.ID, uErr)
					errs = append(errs, uErr)
				} else {
					rep.MarkedOverdue++
				}
			} else {
				rep.StillOpen++
			}
		}
	}
	return rep, errors.Join(errs...)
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
	openList, err := db.ListObligations("open", 500)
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
		if rErr := reconcileOneEscrow(ctx, db, port, ob, esc, curHeight, nowUnix, &rep); rErr != nil {
			errs = append(errs, rErr)
		}
	}
	return rep, errors.Join(errs...)
}

func reconcileOneEscrow(ctx context.Context, db *store.DB, port *chain.Port, ob store.ObligationRecord, esc EscrowObligationPayload, curHeight uint32, nowUnix int64, rep *ObligationReconcileReport) error {
	rep.Checked++

	// 1. Check if Seller already spent the escrow on-chain via DisclosureSale.Buy(k)!
	// Fail closed on spender-lookup transport errors: never treat an outage as unspent or race a Refund().
	spendTx, vin, found, fErr := port.FindSpendingTx(ctx, esc.EscrowTxID, esc.EscrowVout)
	if fErr != nil {
		if uErr := db.UpdateObligationStatus(ob.ID, "open", "spender lookup unavailable: "+fErr.Error(), true); uErr != nil {
			log.Printf("market: update obligation %s spender-lookup error: %v", ob.ID, uErr)
			return uErr
		}
		rep.StillOpen++
		return nil
	}
	if found && spendTx != nil {
		if revealedK, kErr := contracts.ExtractRevealedKeyFromBuyTx(spendTx, vin, esc.HWrapped); kErr == nil {
			keyHex := hex.EncodeToString(revealedK)
			if deal, dErr := db.GetDeal(ob.DealID); dErr == nil {
				deal.ClaimKeyHex = keyHex
				if deal.Status == "paid_awaiting_reveal" || deal.Status == "expired" || deal.Status == "failed" || deal.Status == "refund_broadcast" {
					deal.Status = "key_extracted_onchain"
					deal.Error = ""
				}
				if ok, casErr := db.UpdateDealCAS(deal); casErr != nil {
					log.Printf("market: UpdateDealCAS key_extracted %s: %v", ob.DealID, casErr)
					return casErr
				} else if !ok {
					log.Printf("market: UpdateDealCAS key_extracted %s conflict (will retry)", ob.DealID)
					rep.StillOpen++
					return nil
				}
			}
			if err := fulfillDealEscrowObligations(db, ob.ID, ob.DealID); err != nil {
				log.Printf("market: %v", err)
				return err
			}
			rep.Fulfilled++
			rep.KeysExtractedOnChain++
			if rep.ExtractedKeyHex == "" {
				rep.ExtractedKeyHex = keyHex
				rep.ExtractedClaimTxID = spendTx.TxID().String()
			}
			return nil
		}
	}

	// 1b. If a Refund() tx was already broadcast on a live network, wait until it mines to SettleDepth
	// before fulfilling the obligation and marking the deal refunded.
	if esc.RefundTxID != "" {
		refundSettled := port.Network() == "memory"
		if !refundSettled {
			mp, bh, ok, pErr := port.ProofChecked(ctx, esc.RefundTxID)
			if pErr == nil && ok && mp != nil {
				depth := port.SettleDepth()
				if depth <= 0 {
					depth = 1
				}
				if tip, tErr := port.Height(ctx); tErr == nil && tip >= bh && int(tip-bh)+1 >= depth {
					refundSettled = true
				}
			}
		}
		if refundSettled {
			if deal, dErr := db.GetDeal(ob.DealID); dErr == nil && deal.Status != "settled" {
				deal.Status = "refunded"
				deal.Error = "refund_txid=" + esc.RefundTxID
				if _, casErr := db.UpdateDealCAS(deal); casErr != nil {
					log.Printf("market: UpdateDealCAS refunded %s: %v", ob.DealID, casErr)
					return casErr
				}
			}
			if err := fulfillDealEscrowObligations(db, ob.ID, ob.DealID); err != nil {
				log.Printf("market: %v", err)
				return err
			}
			rep.Fulfilled++
			rep.RefundsSettled++
			rep.RefundTxIDs = append(rep.RefundTxIDs, esc.RefundTxID)
			return nil
		}
		rep.RefundPendingTxID = esc.RefundTxID
		rep.StillOpen++
		return nil
	}

	// 2. Check if RefundAfter has elapsed in its matching F-02 locktime domain.
	var lockTime uint32
	readyForRefund := false
	if esc.RefundAfter < 500_000_000 {
		if uint64(curHeight) >= esc.RefundAfter {
			lockTime = curHeight
			readyForRefund = true
		}
	} else {
		if uint64(nowUnix) >= esc.RefundAfter {
			lockTime = uint32(nowUnix)
			readyForRefund = true
		}
	}
	if !readyForRefund {
		rep.StillOpen++
		return nil
	}

	params, pErr := esc.toParams()
	if pErr != nil {
		if uErr := db.UpdateObligationStatus(ob.ID, "open", "invalid escrow params: "+pErr.Error(), true); uErr != nil {
			log.Printf("market: update obligation %s invalid params: %v", ob.ID, uErr)
			return uErr
		}
		rep.StillOpen++
		return nil
	}
	rawBEEF, dErr := hex.DecodeString(esc.EscrowBEEF)
	if dErr != nil {
		if uErr := db.UpdateObligationStatus(ob.ID, "open", "corrupt escrow BEEF hex", true); uErr != nil {
			log.Printf("market: update obligation %s corrupt BEEF hex: %v", ob.ID, uErr)
			return uErr
		}
		rep.StillOpen++
		return nil
	}
	_, escrowTx, _, bErr := guard.ParseBEEF(rawBEEF, guard.DefaultBound)
	if bErr != nil || escrowTx == nil {
		if uErr := db.UpdateObligationStatus(ob.ID, "open", "parse escrow BEEF failed", true); uErr != nil {
			log.Printf("market: update obligation %s parse BEEF failed: %v", ob.ID, uErr)
			return uErr
		}
		rep.StillOpen++
		return nil
	}

	refundTx, rErr := contracts.BuildDisclosureSaleRefundTx(
		ctx, escrowTx, esc.EscrowVout, params, lockTime, 0, port.SignCovenantSighash,
	)
	if rErr != nil {
		if uErr := db.UpdateObligationStatus(ob.ID, "open", "build Refund tx: "+rErr.Error(), true); uErr != nil {
			log.Printf("market: update obligation %s build Refund error: %v", ob.ID, uErr)
			return uErr
		}
		rep.StillOpen++
		return nil
	}
	refundTxID, sErr := port.SubmitCovenantTx(ctx, refundTx)
	if sErr != nil {
		if uErr := db.UpdateObligationStatus(ob.ID, "open", "broadcast Refund tx: "+sErr.Error(), true); uErr != nil {
			log.Printf("market: update obligation %s broadcast Refund error: %v", ob.ID, uErr)
			return uErr
		}
		rep.StillOpen++
		return nil
	}
	if _, aErr := port.AdoptReceived(ctx, refundTx); aErr != nil {
		log.Printf("market: AdoptReceived refund tx %s warning: %v", refundTxID, aErr)
	}
	if port.Network() == "memory" {
		if deal, dErr := db.GetDeal(ob.DealID); dErr == nil && deal.Status != "settled" {
			deal.Status = "refunded"
			deal.Error = "refund_txid=" + refundTxID
			if _, casErr := db.UpdateDealCAS(deal); casErr != nil {
				log.Printf("market: UpdateDealCAS memory refund %s: %v", ob.DealID, casErr)
				return casErr
			}
		}
		if err := fulfillDealEscrowObligations(db, ob.ID, ob.DealID); err != nil {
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
	if uErr := db.UpsertObligation(ob); uErr != nil {
		log.Printf("market: CRITICAL persist RefundTxID %s on obligation %s: %v", refundTxID, ob.ID, uErr)
		return uErr
	}
	if deal, dErr := db.GetDeal(ob.DealID); dErr == nil && deal.Status != "settled" {
		deal.Status = "refund_broadcast"
		deal.Error = "refund_txid=" + refundTxID
		if _, casErr := db.UpdateDealCAS(deal); casErr != nil {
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
