package market

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"os"
	"strings"
	"time"

	"github.com/bsv-blockchain/go-sdk/script"
	"github.com/bsv-blockchain/go-sdk/transaction"
	"github.com/lightwebinc/bcommon/guard"

	"github.com/kryptokrates/nektar/internal/bstack"
	"github.com/kryptokrates/nektar/internal/chain"
	"github.com/kryptokrates/nektar/internal/contracts"
	"github.com/kryptokrates/nektar/internal/core"
	"github.com/kryptokrates/nektar/internal/store"
	nwallet "github.com/kryptokrates/nektar/internal/wallet"
)

func offerMatchesDealRecord(existing store.DealRecord, offerID string) bool {
	if offerID == "" || len(existing.ChosenOfferJSON) == 0 {
		return true
	}
	var prevOffer bstack.OfferAd
	if err := json.Unmarshal(existing.ChosenOfferJSON, &prevOffer); err != nil || prevOffer.OfferID == "" {
		return true
	}
	return prevOffer.OfferID == offerID
}

func (a *workflowActivities) BuyerBroadcastPayment(ctx context.Context, dealID string, chosen bstack.OfferAd) (buyerPayResult, error) {
	return a.eng.buyerBroadcastPayment(ctx, dealID, chosen)
}

func (a *workflowActivities) BuyerDeliverPurchase(ctx context.Context, dealID string, chosen bstack.OfferAd, payRes buyerPayResult) (buyerDeliverResult, error) {
	return a.eng.buyerDeliverPurchase(ctx, dealID, chosen, payRes)
}

func buildRevealObligationRecord(dealID, sellerPub, txid string, amountSats uint64, nowUnix int64, escrow *EscrowObligationPayload) store.ObligationRecord {
	dl := nowUnix + 7200
	if escrow != nil && escrow.RefundAfter >= 500_000_000 {
		dl = int64(escrow.RefundAfter)
	}
	var payloadJSON []byte
	if escrow != nil {
		payloadJSON, _ = json.Marshal(escrow)
	}
	return store.ObligationRecord{
		ID:           ObligationID(dealID, ObligationRevealOwed),
		DealID:       dealID,
		Role:         "buyer",
		Kind:         ObligationRevealOwed,
		Counterparty: sellerPub,
		AmountSats:   amountSats,
		TxID:         txid,
		DeadlineUnix: dl,
		Status:       "open",
		PayloadJSON:  payloadJSON,
	}
}

func (e *Engine) rollbackRejectedPreBroadcastPayment(dealID string) {
	e.clearPendingPayment(dealID)
	if e.mem != nil && e.mem.DB() != nil {
		if err := e.mem.DB().FulfillObligation(ObligationID(dealID, ObligationRevealOwed)); err != nil {
			log.Printf("market: fulfill reveal_owed on rejected pre-broadcast payment %s: %v", dealID, err)
		}
	}
}

// buyerBroadcastPayment builds, pre-journals (including EscrowObligationPayload BEFORE Broadcast per STATE-2),
// and broadcasts the buyer's on-chain payment without coupling HTTP/bbox delivery retries into payment state (RT-3).
func (e *Engine) buyerBroadcastPayment(rctx context.Context, dealID string, chosen bstack.OfferAd) (buyerPayResult, error) {
	now := time.Now().Unix()
	if e.getBroker() == nil {
		return buyerPayResult{}, errors.New("market: broker not initialized yet for purchase delivery")
	}

	if existingRes, handled, err := e.reuseExistingBuyerPayment(rctx, dealID, chosen, now); handled || err != nil {
		return existingRes, err
	}

	chosenJSON, _ := json.Marshal(chosen)
	if err := e.persistDealRecordChecked(store.DealRecord{ //nolint:contextcheck // external non-ctx dependency
		DealID:          dealID,
		Role:            "buyer",
		Status:          "payment_pending",
		ChosenOfferJSON: chosenJSON,
		CounterpartyPub: chosen.Pub,
		PriceSats:       chosen.PriceSats,
	}); err != nil {
		return buyerPayResult{}, err
	}

	useEscrow := (chosen.VerdictOutpoint != "" || (e.policy != nil && e.policy.ShouldUseEscrow(chosen.PriceSats))) && len(chosen.SaleOffer) > 0 &&
		e.mem != nil && e.mem.Chain() != nil && e.mem.Chain().WalletMode() == "embedded"
	var res buyerPayResult
	var err error
	switch {
	case useEscrow:
		res, err = e.buyerBroadcastEscrowPayment(rctx, dealID, chosen, chosenJSON, now)
	case chosen.PayIdentityKey != "":
		res, err = e.buyerBroadcastBRC29Payment(rctx, dealID, chosen, chosenJSON, now)
	default:
		return buyerPayResult{NowUnix: now, PreBroadcastErr: "seller payIdentityKey (BRC-29) is required"}, nil
	}
	if err != nil || res.PreBroadcastErr != "" {
		return res, err
	}
	res = e.finalizeBuyerPayResult(rctx, dealID, now, res)
	if res.TxID != "" && e.mem != nil && e.mem.DB() != nil {
		outboxBytes, _ := json.Marshal(PurchaseDeliveryObligationPayload{
			DealID:         dealID,
			Offer:          chosen,
			PayTxID:        res.TxID,
			PayBEEFHex:     res.PayBEEFHex,
			OutputIndex:    res.OutputIndex,
			DerivPrefix:    res.DerivPrefix,
			DerivSuffix:    res.DerivSuffix,
			SenderKey:      res.SenderKey,
			TabSpend:       res.TabSpend,
			DeferredNoSend: res.DeferredNoSend,
		})
		if upErr := e.mem.DB().UpsertObligation(store.ObligationRecord{ //nolint:contextcheck // store.DB has no ctx
			ID:           ObligationID(dealID, ObligationDeliverPurchase),
			DealID:       dealID,
			Role:         "buyer",
			Kind:         ObligationDeliverPurchase,
			Counterparty: chosen.Pub,
			AmountSats:   chosen.PriceSats,
			TxID:         res.TxID,
			DeadlineUnix: now + 7200,
			Status:       "open",
			PayloadJSON:  outboxBytes,
		}); upErr != nil {
			log.Printf("market: upsert deliver_purchase obligation %s: %v", dealID, upErr)
		}
		if os.Getenv("NEKTAR_CRASH_AFTER_BUYER_BROADCAST") == "1" {
			_ = e.mem.DB().Close()
			os.Exit(137)
		}
	}
	return res, nil
}

func (e *Engine) finalizeBuyerPayResult(rctx context.Context, dealID string, now int64, res buyerPayResult) buyerPayResult {
	if res.TxID != "" {
		if _, err := e.EmitTxEventLocal(rctx, res.TxID, TxEventInput{
			Kind:       "broadcast",
			Detail:     "buyer-deal:" + dealID,
			ObservedAt: now,
		}); err != nil {
			log.Printf("market: EmitTxEventLocal broadcast %s: %v", res.TxID, err)
		}
	}
	res.PayBEEFHex = hex.EncodeToString(res.PayBEEFRaw)
	if res.EscrowPayload != nil {
		res.EscrowTxID = res.EscrowPayload.EscrowTxID
		res.EscrowRefundAfter = res.EscrowPayload.RefundAfter
	}
	return res
}

func (e *Engine) reuseExistingBuyerPayment(rctx context.Context, dealID string, chosen bstack.OfferAd, now int64) (buyerPayResult, bool, error) {
	db := e.mem.DB()
	existing, gErr := db.GetDeal(dealID) //nolint:contextcheck // external non-ctx dependency
	if gErr != nil || existing.PaymentTxID == "" ||
		!strings.EqualFold(existing.CounterpartyPub, chosen.Pub) ||
		!offerMatchesDealRecord(existing, chosen.OfferID) {
		return buyerPayResult{}, false, nil //nolint:nilerr // no matching prior deal record means proceed to fresh payment
	}
	var escrowPayload *EscrowObligationPayload
	if ob, obErr := db.GetObligation(ObligationID(dealID, ObligationRevealOwed)); obErr == nil && len(ob.PayloadJSON) > 0 { //nolint:contextcheck // external non-ctx dependency
		var ep EscrowObligationPayload
		if json.Unmarshal(ob.PayloadJSON, &ep) == nil && ep.EscrowTxID != "" {
			escrowPayload = &ep
		}
	}
	if preErr, err := e.ensureExistingPaymentBroadcast(rctx, dealID, existing.PaymentTxID, existing.PaymentBEEF, chosen.PriceSats); err != nil {
		return buyerPayResult{}, true, err
	} else if preErr != "" {
		return buyerPayResult{NowUnix: now, PreBroadcastErr: preErr}, true, nil
	}
	res := buyerPayResult{
		NowUnix:       now,
		TxID:          existing.PaymentTxID,
		PayBEEFRaw:    existing.PaymentBEEF,
		OutputIndex:   existing.PaymentOutputIndex,
		DerivPrefix:   existing.PaymentDerivPrefix,
		DerivSuffix:   existing.PaymentDerivSuffix,
		SenderKey:     existing.PaymentSenderKey,
		EscrowPayload: escrowPayload,
	}
	return e.finalizeBuyerPayResult(rctx, dealID, now, res), true, nil
}

func (e *Engine) ensureExistingPaymentBroadcast(rctx context.Context, dealID, payTxID string, payBEEF []byte, priceSats uint64) (string, error) {
	mined, wStatus, _, _, _ := e.mem.Chain().TxBroadcastStatus(rctx, payTxID)
	if mined || len(payBEEF) == 0 {
		return "", nil
	}
	_, parsedTx, _, pErr := guard.ParseBEEF(payBEEF, guard.DefaultBound)
	if pErr != nil {
		parsedTx = nil
	}
	if parsedTx == nil {
		return "", nil
	}
	switch wStatus {
	case "nosend":
		if _, bErr := e.mem.Chain().Broadcast(rctx, parsedTx, 0, priceSats); bErr != nil {
			if errors.Is(bErr, nwallet.ErrSpendRejected) {
				e.clearPendingPayment(dealID) //nolint:contextcheck // external non-ctx dependency
				return bErr.Error(), nil
			}
			return "", bErr
		}
	case "submission_unknown", "sending", "unproven":
		if rErr := e.mem.Chain().RelayExternalTx(rctx, parsedTx); rErr != nil {
			log.Printf("market: relay external buyer payment tx %s: %v", payTxID, rErr)
		}
	}
	return "", nil
}

type buyerEscrowBuildSpec struct {
	saleOffer   contracts.KeyedSaleOffer
	sellerPKH   []byte
	depPKH          []byte
	refundAfter     uint64
	maxFee          uint64
	verdictOutpoint []byte
	escrowLock      *script.Script
	escrowSats      uint64
}

func (e *Engine) buildBuyerEscrowSpec(rctx context.Context, chosen bstack.OfferAd, now int64) (buyerEscrowBuildSpec, string) {
	var so contracts.KeyedSaleOffer
	if uErr := json.Unmarshal(chosen.SaleOffer, &so); uErr != nil {
		return buyerEscrowBuildSpec{}, "decode saleOffer for escrow: " + uErr.Error()
	}
	hWrapped, hwErr := hex.DecodeString(so.Config.HWrapped)
	if hwErr != nil || len(hWrapped) != 32 {
		return buyerEscrowBuildSpec{}, "saleOffer missing valid 32-byte hWrapped"
	}
	var sellerPKH []byte
	if chosen.PayAddress != "" {
		if addr, aErr := script.NewAddressFromString(strings.TrimSpace(chosen.PayAddress)); aErr == nil && len(addr.PublicKeyHash) == 20 {
			sellerPKH = append([]byte(nil), addr.PublicKeyHash...)
		}
	}
	if len(sellerPKH) != 20 {
		sellerPKH, _ = hex.DecodeString(so.Config.SellerPKH)
	}
	if len(sellerPKH) != 20 {
		return buyerEscrowBuildSpec{}, "saleOffer missing valid 20-byte sellerPKH for escrow"
	}
	depPKH, fErr := e.mem.Chain().FundPKH(rctx)
	if fErr != nil || len(depPKH) != 20 {
		return buyerEscrowBuildSpec{}, fmt.Sprintf("derive depositor PKH: %v", fErr)
	}
	maxFee := min(max(so.Config.MaxFee, 100), 300)
	if so.Config.MaxFee < 100 {
		maxFee = 150
	}
	refundAfter := so.Config.RefundAfter
	if refundAfter == 0 || (refundAfter >= 500_000_000 && int64(refundAfter) <= now+120) {
		refundAfter = uint64(now + 3600)
	}
	var verdictOutpointBytes []byte
	if chosen.VerdictOutpoint != "" {
		if so.VerdictOutpoint != "" && !strings.EqualFold(so.VerdictOutpoint, chosen.VerdictOutpoint) {
			return buyerEscrowBuildSpec{}, "offer verdictOutpoint mismatches signed V3 saleOffer verdictOutpoint"
		}
		vop, vErr := parseVerdictOutpoint(chosen.VerdictOutpoint, chosen.VerdictBEEF, sellerPKH)
		if vErr != nil {
			return buyerEscrowBuildSpec{}, "invalid Gear 2 ClaimVerdict outpoint: " + vErr.Error()
		}
		verdictOutpointBytes = vop
	}
	escrowParams := contracts.DisclosureSaleParams{
		SellerPKH:       sellerPKH,
		Price:           chosen.PriceSats,
		HWrapped:        hWrapped,
		RefundAfter:     refundAfter,
		MaxFee:          maxFee,
		DepositorPKH:    depPKH,
		VerdictOutpoint: verdictOutpointBytes,
	}
	escrowLock, lErr := contracts.EncodeDisclosureSaleLockingScript(escrowParams)
	if lErr != nil {
		return buyerEscrowBuildSpec{}, "encode DisclosureSale escrow: " + lErr.Error()
	}
	return buyerEscrowBuildSpec{
		saleOffer:       so,
		sellerPKH:       sellerPKH,
		depPKH:          depPKH,
		refundAfter:     refundAfter,
		maxFee:          maxFee,
		verdictOutpoint: verdictOutpointBytes,
		escrowLock:      escrowLock,
		escrowSats:      escrowParams.RequiredEscrowSatoshis() + 50,
	}, ""
}

func makeEscrowObligationPayload(chosen bstack.OfferAd, spec buyerEscrowBuildSpec, payTxID string, outIdx uint32, payBEEF []byte) *EscrowObligationPayload {
	return &EscrowObligationPayload{
		OfferID:         chosen.OfferID,
		EscrowTxID:      payTxID,
		EscrowVout:      outIdx,
		EscrowBEEF:      hex.EncodeToString(payBEEF),
		SellerPKH:       hex.EncodeToString(spec.sellerPKH),
		DepositorPKH:    hex.EncodeToString(spec.depPKH),
		Price:           chosen.PriceSats,
		HWrapped:        spec.saleOffer.Config.HWrapped,
		RefundAfter:     spec.refundAfter,
		MaxFee:          spec.maxFee,
		VerdictOutpoint: hex.EncodeToString(spec.verdictOutpoint),
	}
}

func loadActiveVaultForEscrow(db *store.DB) (*LiveVaultRecord, string) {
	vRec, _, vErr := LoadActiveVault(db)
	if vErr != nil {
		return nil, "load active vault: " + vErr.Error()
	}
	return vRec, ""
}

type buyerEscrowDealCtx struct {
	dealID     string
	chosen     bstack.OfferAd
	chosenJSON []byte
	spec       buyerEscrowBuildSpec
	now        int64
}

func (e *Engine) buyerBroadcastEscrowPayment(rctx context.Context, dealID string, chosen bstack.OfferAd, chosenJSON []byte, now int64) (buyerPayResult, error) {
	db := e.mem.DB()
	if len(chosenJSON) == 0 {
		chosenJSON, _ = json.Marshal(chosen)
	}
	spec, preErr := e.buildBuyerEscrowSpec(rctx, chosen, now)
	if preErr != "" {
		return buyerPayResult{NowUnix: now, PreBroadcastErr: preErr}, nil
	}
	vRec, vaultErr := loadActiveVaultForEscrow(db) //nolint:contextcheck // external non-ctx dependency
	if vaultErr != "" {
		return buyerPayResult{NowUnix: now, PreBroadcastErr: vaultErr}, nil
	}
	dctx := buyerEscrowDealCtx{
		dealID: dealID, chosen: chosen, chosenJSON: chosenJSON, spec: spec, now: now,
	}

	var payTxID string
	var payBEEF []byte
	var outIdx uint32
	var escrowPayload *EscrowObligationPayload

	if vRec != nil && !vRec.State.Paused {
		vTx, vBEEF, vOutIdx, _, _, svErr := SpendActiveVault(rctx, db, e.mem.Chain(), spec.escrowLock, spec.escrowSats)
		if svErr != nil {
			return e.handleFailedVaultEscrowSpend(dctx, vTx, vBEEF, vOutIdx, svErr) //nolint:contextcheck // external non-ctx dependency
		}
		if vTx == nil {
			return buyerPayResult{NowUnix: now, PreBroadcastErr: "active vault spend returned nil transaction"}, nil
		}
		payTxID, payBEEF, outIdx = vTx.TxID().String(), vBEEF, vOutIdx
		escrowPayload = makeEscrowObligationPayload(chosen, spec, payTxID, outIdx, payBEEF)
	} else {
		var fRes buyerPayResult
		var fErr error
		fRes, fErr = e.fundEscrowFromWallet(rctx, dctx)
		if fErr != nil || fRes.PreBroadcastErr != "" {
			return fRes, fErr
		}
		payTxID, payBEEF, outIdx, escrowPayload = fRes.TxID, fRes.PayBEEFRaw, fRes.OutputIndex, fRes.EscrowPayload
	}

	if err := db.SaveDealWithObligations(mergeDealOrNew(db, store.DealRecord{ //nolint:contextcheck // external non-ctx dependency
		DealID:             dealID,
		Role:               "buyer",
		Status:             "paid_awaiting_reveal",
		ChosenOfferJSON:    chosenJSON,
		CounterpartyPub:    chosen.Pub,
		PriceSats:          chosen.PriceSats,
		PaymentTxID:        payTxID,
		PaymentBEEF:        payBEEF,
		PaymentOutputIndex: outIdx,
	}), buildRevealObligationRecord(dealID, chosen.Pub, payTxID, chosen.PriceSats, now, escrowPayload)); err != nil {
		return buyerPayResult{}, err
	}
	e.publishDealEvent(dealID, "paid_awaiting_reveal")
	return buyerPayResult{
		NowUnix:       now,
		TxID:          payTxID,
		PayBEEFRaw:    payBEEF,
		OutputIndex:   outIdx,
		EscrowPayload: escrowPayload,
	}, nil
}

func (e *Engine) handleFailedVaultEscrowSpend(dctx buyerEscrowDealCtx, vTx *transaction.Transaction, vBEEF []byte, vOutIdx uint32, svErr error) (buyerPayResult, error) {
	db := e.mem.DB()
	if vTx != nil {
		payTxID := vTx.TxID().String()
		ep := makeEscrowObligationPayload(dctx.chosen, dctx.spec, payTxID, vOutIdx, vBEEF)
		if sErr := db.SaveDealWithObligations(mergeDealOrNew(db, store.DealRecord{
			DealID:             dctx.dealID,
			Role:               "buyer",
			Status:             "payment_pending",
			ChosenOfferJSON:    dctx.chosenJSON,
			CounterpartyPub:    dctx.chosen.Pub,
			PriceSats:          dctx.chosen.PriceSats,
			PaymentTxID:        payTxID,
			PaymentBEEF:        vBEEF,
			PaymentOutputIndex: vOutIdx,
		}), buildRevealObligationRecord(dctx.dealID, dctx.chosen.Pub, payTxID, dctx.chosen.PriceSats, dctx.now, ep)); sErr != nil {
			return buyerPayResult{}, fmt.Errorf("market: vault error (%w) and persist obligation failed: %w", svErr, sErr)
		}
		return buyerPayResult{}, svErr
	}
	if errors.Is(svErr, nwallet.ErrBroadcastUnknown) {
		return buyerPayResult{}, svErr
	}
	return buyerPayResult{NowUnix: dctx.now, PreBroadcastErr: "active vault spend refused: " + svErr.Error()}, nil
}

func (e *Engine) fundEscrowFromWallet(rctx context.Context, dctx buyerEscrowDealCtx) (buyerPayResult, error) {
	db := e.mem.DB()
	dealID, chosen, chosenJSON, spec, now := dctx.dealID, dctx.chosen, dctx.chosenJSON, dctx.spec, dctx.now
	meta := nwallet.ActionLockEscrow(chosen.OfferID, spec.escrowSats)
	escrowSpec := &nwallet.OutputTagSpec{
		Basket:             nwallet.BasketEscrows,
		Tags:               []string{"escrow", "deal:" + dealID, "offer:" + chosen.OfferID},
		CustomInstructions: fmt.Sprintf(`{"v":1,"kind":"escrow","dealId":%q,"offerId":%q,"price":%d,"refundAfter":%d}`, dealID, chosen.OfferID, chosen.PriceSats, spec.refundAfter),
	}
	builtTx, builtBEEF, fee, spend, bErr := e.mem.Chain().BuildFundedTxWithBasket(rctx, []*transaction.TransactionOutput{{
		Satoshis:      spec.escrowSats,
		LockingScript: spec.escrowLock,
	}}, meta.Description, meta.Labels, escrowSpec)
	if bErr != nil {
		if errors.Is(bErr, nwallet.ErrBroadcastUnknown) {
			return buyerPayResult{}, bErr
		}
		return buyerPayResult{NowUnix: now, PreBroadcastErr: bErr.Error()}, nil
	}
	payTxID := builtTx.TxID().String()
	payBEEF := builtBEEF
	if len(payBEEF) == 0 {
		if b2, sErr := chain.SafeAtomicBEEF(builtTx); sErr == nil && len(b2) > 0 {
			payBEEF = b2
		}
	}
	escrowPayload := makeEscrowObligationPayload(chosen, spec, payTxID, 0, payBEEF)
	// STATE-2 + RCA-2: Atomically commit BOTH deal PaymentTxID AND EscrowObligationPayload BEFORE Broadcast!
	if err := db.SaveDealWithObligations(mergeDealOrNew(db, store.DealRecord{ //nolint:contextcheck // external non-ctx dependency
		DealID:             dealID,
		Role:               "buyer",
		Status:             "payment_pending",
		ChosenOfferJSON:    chosenJSON,
		CounterpartyPub:    chosen.Pub,
		PriceSats:          chosen.PriceSats,
		PaymentTxID:        payTxID,
		PaymentBEEF:        payBEEF,
		PaymentOutputIndex: 0,
	}), buildRevealObligationRecord(dealID, chosen.Pub, payTxID, chosen.PriceSats, now, escrowPayload)); err != nil {
		return buyerPayResult{}, err
	}
	if _, brErr := e.mem.Chain().Broadcast(rctx, builtTx, fee, spend); brErr != nil {
		if errors.Is(brErr, nwallet.ErrSpendRejected) {
			e.rollbackRejectedPreBroadcastPayment(dealID) //nolint:contextcheck // external non-ctx dependency
			return buyerPayResult{NowUnix: now, PreBroadcastErr: brErr.Error()}, nil
		}
		return buyerPayResult{}, brErr
	}
	if freshBEEF, fErr := chain.SafeAtomicBEEF(builtTx); fErr == nil && len(freshBEEF) > 0 {
		payBEEF = freshBEEF
		escrowPayload.EscrowBEEF = hex.EncodeToString(payBEEF)
	}
	return buyerPayResult{
		NowUnix:       now,
		TxID:          payTxID,
		PayBEEFRaw:    payBEEF,
		OutputIndex:   0,
		EscrowPayload: escrowPayload,
	}, nil
}

func (e *Engine) buyerBroadcastBRC29Payment(rctx context.Context, dealID string, chosen bstack.OfferAd, chosenJSON []byte, now int64) (buyerPayResult, error) {
	if strings.TrimSpace(chosen.SellerURL) == "" {
		if br := e.getBroker(); br != nil {
			if pfErr := br.PreflightNATDelivery(nil); pfErr != nil {
				return buyerPayResult{NowUnix: now, PreBroadcastErr: pfErr.Error()}, nil //nolint:nilerr // structured pre-broadcast error returned in result
			}
		}
	}
	buyMeta := nwallet.ActionBuyKnowledge(chosen.OfferID, chosen.PriceSats)
	if len(chosen.RoyaltySplits) > 0 && e.mem.Chain().Engine() != nil {
		return e.buyerBroadcastMultiPayeeBRC29(rctx, dealID, chosen, chosenJSON, buyMeta.Description, now)
	}
	if tabRes, usedTab, tabErr := e.tryBuyerTabBRC29Payment(rctx, dealID, chosen, chosenJSON, now); usedTab || tabErr != nil {
		return tabRes, tabErr
	}
	return e.buyerBroadcastOneOffBRC29Payment(rctx, dealID, chosen, chosenJSON, buyMeta.Description, now)
}

func (e *Engine) tryBuyerTabBRC29Payment(
	rctx context.Context,
	dealID string,
	chosen bstack.OfferAd,
	chosenJSON []byte,
	now int64,
) (buyerPayResult, bool, error) {
	br := e.getBroker()
	if br == nil || strings.TrimSpace(chosen.SellerURL) == "" || len(chosen.RoyaltySplits) > 0 {
		return buyerPayResult{}, false, nil
	}
	voucher, tabRec, err := br.AcquireBuyerTabVoucher(
		rctx, chosen.Pub, chosen.PayIdentityKey, chosen.SellerURL,
		"capsule", chosen.OfferID, chosen.PriceSats, chosen.Domains,
	)
	if err != nil {
		if errors.Is(err, store.ErrSpendCapExceeded) || errors.Is(err, nwallet.ErrSpendRejected) {
			e.rollbackRejectedPreBroadcastPayment(dealID)
			return buyerPayResult{NowUnix: now, PreBroadcastErr: err.Error()}, true, nil
		}
		return buyerPayResult{}, false, nil
	}
	if voucher == nil || tabRec == nil {
		return buyerPayResult{}, false, nil
	}
	db := e.mem.DB()
	rec := store.DealRecord{
		DealID:             dealID,
		Role:               "buyer",
		Status:             "paid_awaiting_reveal",
		ChosenOfferJSON:    chosenJSON,
		CounterpartyPub:    chosen.Pub,
		PriceSats:          chosen.PriceSats,
		PaymentTxID:        tabRec.FundingTxID,
		PaymentBEEF:        tabRec.FundingBEEF,
		PaymentOutputIndex: tabRec.FundingVout,
		PaymentDerivPrefix: tabRec.DerivPrefix,
		PaymentDerivSuffix: tabRec.DerivSuffix,
		PaymentSenderKey:   tabRec.SenderKey,
		UpdatedAt:          now,
	}
	if sErr := db.SaveDealWithObligations(mergeDealOrNew(db, rec), buildRevealObligationRecord(dealID, chosen.Pub, tabRec.FundingTxID, chosen.PriceSats, now, nil)); sErr != nil {
		_ = db.FinishBuyerCreditTabDraw(voucher.TabID, chosen.PriceSats, false, nil)
		return buyerPayResult{}, true, sErr
	}
	return buyerPayResult{
		NowUnix:     now,
		TxID:        tabRec.FundingTxID,
		PayBEEFRaw:  tabRec.FundingBEEF,
		OutputIndex: tabRec.FundingVout,
		DerivPrefix: tabRec.DerivPrefix,
		DerivSuffix: tabRec.DerivSuffix,
		SenderKey:   tabRec.SenderKey,
		TabSpend:    voucher,
	}, true, nil
}

func (e *Engine) buyerBroadcastOneOffBRC29Payment(
	rctx context.Context,
	dealID string,
	chosen bstack.OfferAd,
	chosenJSON []byte,
	buyDesc string,
	now int64,
) (buyerPayResult, error) {
	db := e.mem.DB()
	builtTx, fee, spend, sendRes, alreadyBroadcast, bErr := e.mem.Chain().BuildBRC29Tx(rctx, chosen.PayIdentityKey, chosen.PriceSats, buyDesc)
	if bErr != nil {
		if errors.Is(bErr, nwallet.ErrBroadcastUnknown) {
			return buyerPayResult{}, bErr
		}
		return buyerPayResult{NowUnix: now, PreBroadcastErr: bErr.Error()}, nil
	}
	payTxID := sendRes.TxID
	payBEEF := sendRes.BEEF
	outIdx := sendRes.OutputIndex
	preRec := store.DealRecord{
		DealID:             dealID,
		Role:               "buyer",
		Status:             "payment_pending",
		ChosenOfferJSON:    chosenJSON,
		CounterpartyPub:    chosen.Pub,
		PriceSats:          chosen.PriceSats,
		PaymentTxID:        payTxID,
		PaymentBEEF:        payBEEF,
		PaymentOutputIndex: outIdx,
		PaymentDerivPrefix: sendRes.DerivationPrefix,
		PaymentDerivSuffix: sendRes.DerivationSuffix,
		PaymentSenderKey:   sendRes.SenderIdentityKey,
		UpdatedAt:          now,
	}
	if err := db.SaveDealWithObligations(mergeDealOrNew(db, preRec), buildRevealObligationRecord(dealID, chosen.Pub, payTxID, chosen.PriceSats, now, nil)); err != nil { //nolint:contextcheck // external non-ctx dependency
		return buyerPayResult{}, err
	}
	deferredNoSend := false
	if !alreadyBroadcast {
		netName := e.mem.Chain().Network()
		canPayeeBroadcast := strings.TrimSpace(chosen.SellerURL) != "" &&
			e.mem.Chain().WalletMode() == "embedded" &&
			netName != "memory" && netName != "regtest" &&
			chosen.PriceSats <= e.mem.Chain().ZeroConfMaxSats()
		if canPayeeBroadcast {
			// Paper 011 §10 (Payee-Broadcasts-Once): enforce SpendGuard upfront and defer
			// broadcast to Seller's HandlePurchase -> RelayExternalTx (eliminates double-broadcast
			// and lets Buyer abort UTXO reservation cleanly on deterministic HTTP 4xx refusal).
			if sgErr := e.mem.Chain().CheckAndRecordSpendGuard(payTxID, fee, spend); sgErr != nil {
				if aErr := e.mem.Chain().AbortNoSend(rctx, payTxID); aErr != nil {
					log.Printf("market: abort spend-rejected nosend tx %s: %v", payTxID, aErr)
				}
				e.rollbackRejectedPreBroadcastPayment(dealID) //nolint:contextcheck // external non-ctx dependency
				return buyerPayResult{NowUnix: now, PreBroadcastErr: sgErr.Error()}, nil
			}
			deferredNoSend = true
		} else {
			bcastCtx := rctx
			if netName != "memory" && netName != "regtest" &&
				chosen.PriceSats <= e.mem.Chain().ZeroConfMaxSats() {
				bcastCtx = nwallet.WithAsyncBroadcast(rctx)
			}
			if _, brErr := e.mem.Chain().Broadcast(bcastCtx, builtTx, fee, spend); brErr != nil {
				if errors.Is(brErr, nwallet.ErrSpendRejected) {
					e.rollbackRejectedPreBroadcastPayment(dealID) //nolint:contextcheck // external non-ctx dependency
					return buyerPayResult{NowUnix: now, PreBroadcastErr: brErr.Error()}, nil
				}
				return buyerPayResult{}, brErr
			}
		}
	}
	if freshBEEF, fErr := chain.SafeAtomicBEEF(builtTx); fErr == nil && len(freshBEEF) > 0 {
		payBEEF = freshBEEF
	}
	if err := e.persistDealRecordChecked(store.DealRecord{ //nolint:contextcheck // external non-ctx dependency
		DealID:             dealID,
		Role:               "buyer",
		Status:             "paid_awaiting_reveal",
		ChosenOfferJSON:    chosenJSON,
		CounterpartyPub:    chosen.Pub,
		PriceSats:          chosen.PriceSats,
		PaymentTxID:        payTxID,
		PaymentBEEF:        payBEEF,
		PaymentOutputIndex: outIdx,
		PaymentDerivPrefix: sendRes.DerivationPrefix,
		PaymentDerivSuffix: sendRes.DerivationSuffix,
		PaymentSenderKey:   sendRes.SenderIdentityKey,
	}); err != nil {
		return buyerPayResult{}, err
	}
	return buyerPayResult{
		NowUnix:        now,
		TxID:           payTxID,
		PayBEEFRaw:     payBEEF,
		OutputIndex:    outIdx,
		DerivPrefix:    sendRes.DerivationPrefix,
		DerivSuffix:    sendRes.DerivationSuffix,
		SenderKey:      sendRes.SenderIdentityKey,
		DeferredNoSend: deferredNoSend,
	}, nil
}

// buyerDeliverPurchase delivers the signed PurchaseRequest to Seller (direct HTTP or NAT bbox fallback)
// in its own retried activity (RT-3) and explicitly handles Status == "awaiting_confirmation" (STATE-1).
func (e *Engine) buyerDeliverPurchase(rctx context.Context, dealID string, chosen bstack.OfferAd, payRes buyerPayResult) (buyerDeliverResult, error) {
	if dealID != "" {
		unlock := e.lockPurchaseDelivery(dealID)
		defer unlock()
	}
	now := time.Now().Unix()
	if dealID != "" && e.mem != nil && e.mem.DB() != nil {
		if existing, gErr := e.mem.DB().GetDeal(dealID); gErr == nil && existing.Status == "settled" { //nolint:contextcheck // store.DB has no ctx
			if fErr := e.mem.DB().FulfillObligation(ObligationID(dealID, ObligationDeliverPurchase)); fErr != nil { //nolint:contextcheck // store.DB has no ctx
				log.Printf("market: fulfill deliver obligation for settled deal %s: %v", dealID, fErr)
			}
			return buyerDeliverResult{NowUnix: now}, nil
		}
	}
	br := e.getBroker()
	if br == nil {
		return buyerDeliverResult{}, errors.New("market: broker not initialized yet for purchase delivery")
	}
	pReq := PurchaseRequest{
		OfferID:           chosen.OfferID,
		WantID:            dealID,
		BuyerPub:          br.PubHex(),
		TxID:              payRes.TxID,
		PaymentBEEFHex:    payRes.PayBEEFHex,
		PaymentBEEFRaw:    payRes.PayBEEFRaw,
		OutputIndex:       payRes.OutputIndex,
		DerivationPrefix:  payRes.DerivPrefix,
		DerivationSuffix:  payRes.DerivSuffix,
		SenderIdentityKey: payRes.SenderKey,
		TabSpend:          payRes.TabSpend,
	}
	if payRes.EscrowPayload != nil {
		pReq.EscrowMode = true
		pReq.DepositorPKH = payRes.EscrowPayload.DepositorPKH
		pReq.EscrowSellerPKH = payRes.EscrowPayload.SellerPKH
		pReq.EscrowRefundAfter = payRes.EscrowPayload.RefundAfter
		pReq.EscrowMaxFee = payRes.EscrowPayload.MaxFee
	}
	br.signPurchaseRequest(&pReq)

	pResp, dErr := br.DeliverPurchaseAsync(rctx, chosen, dealID, pReq)
	if payRes.TabSpend != nil {
		pResp, payRes, dErr = e.reconcileTabPurchaseDelivery(rctx, br, dealID, chosen, payRes, pResp, dErr, now)
	}
	if payRes.DeferredNoSend && payRes.TxID != "" {
		e.reconcileDeferredNoSendDelivery(rctx, dealID, payRes.TxID, pResp, dErr)
	}
	if dErr != nil {
		var stErr directPurchaseStatusError
		if payRes.DeferredNoSend && errors.As(dErr, &stErr) && stErr.statusCode >= 400 && stErr.statusCode < 500 {
			if e.mem != nil && e.mem.DB() != nil {
				if fErr := e.mem.DB().FulfillObligation(ObligationID(dealID, ObligationDeliverPurchase)); fErr != nil { //nolint:contextcheck // store.DB has no ctx
					log.Printf("market: fulfill refused deliver_purchase %s: %v", dealID, fErr)
				}
			}
		} else if e.mem != nil && e.mem.DB() != nil {
			if uErr := e.mem.DB().UpdateObligationStatus(ObligationID(dealID, ObligationDeliverPurchase), "open", dErr.Error(), true); uErr != nil { //nolint:contextcheck // store.DB has no ctx
				log.Printf("market: update deliver_purchase %s: %v", dealID, uErr)
			}
		}
		// Propagate error so outbox recovery retries transient HTTP/hub delivery hiccups cleanly (RT-3)!
		return buyerDeliverResult{NowUnix: now, DeliveryErr: dErr.Error()}, dErr
	}
	if e.mem != nil && e.mem.DB() != nil {
		if fErr := e.mem.DB().FulfillObligation(ObligationID(dealID, ObligationDeliverPurchase)); fErr != nil { //nolint:contextcheck // store.DB has no ctx
			log.Printf("market: fulfill deliver_purchase %s: %v", dealID, fErr)
		}
	}
	out := buyerDeliverResult{NowUnix: now}
	if pResp == nil {
		// NAT bbox async path: BuyerDeal suspends on SignalChannel("claim").
		return out, nil
	}
	// STATE-1 fix: when Seller accepts over-cap / unmined payment into payment_pending, it returns
	// Status == "awaiting_confirmation" with NO ContentKeyHex yet — suspend on SignalChannel("claim")!
	if pResp.Status == "awaiting_confirmation" {
		out.AwaitingConfirmation = true
		out.RequiredDepth = pResp.RequiredDepth
		return out, nil
	}
	if pResp.OK && (strings.TrimSpace(pResp.ContentKeyHex) != "" || strings.TrimSpace(pResp.ClaimTxBEEFHex) != "") {
		claimTID := payRes.TxID
		if pResp.ClaimTxID != "" {
			claimTID = pResp.ClaimTxID
		}
		out.ImmediateClaim = &ClaimSignal{
			ClaimTxID:      claimTID,
			ClaimTxBEEFHex: pResp.ClaimTxBEEFHex,
			ContentKeyHex:  pResp.ContentKeyHex,
			CiphertextHex:  pResp.CiphertextHex,
			ChirpURL:       pResp.ChirpURL,
			ProofBundle:    pResp.ProofBundle,
			DealReceipt:    pResp.DealReceipt,
		}
	}
	return out, nil
}

func (e *Engine) reconcileDeferredNoSendDelivery(ctx context.Context, dealID, txid string, pResp *PurchaseResponse, dErr error) {
	if dErr == nil && pResp != nil && pResp.OK {
		if mErr := e.mem.Chain().MarkNoSendSubmitted(ctx, txid); mErr != nil {
			log.Printf("market: mark payee-broadcast buyer deal tx %s submitted: %v", txid, mErr)
		}
		return
	}
	if dErr == nil && pResp == nil {
		// Direct HTTP failed over to NAT tm_bbox: broadcast asynchronously on buyer too so
		// the payment tx is live on the network even if the NAT seller is temporarily offline.
		if eng := e.mem.Chain().Engine(); eng != nil {
			if sErr := eng.SendNoSendTx(nwallet.WithAsyncBroadcast(ctx), txid); sErr != nil {
				log.Printf("market: async broadcast bbox-fallback buyer deal tx %s: %v", txid, sErr)
			}
		}
		return
	}
	var stErr directPurchaseStatusError
	if errors.As(dErr, &stErr) && stErr.statusCode >= 400 && stErr.statusCode < 500 {
		if !e.canAbortRejectedDeferredNoSend(ctx, dealID, txid) {
			return
		}
		if aErr := e.mem.Chain().AbortNoSend(ctx, txid); aErr != nil {
			log.Printf("market: abort rejected nosend buyer deal tx %s: %v", txid, aErr)
		}
		if rErr := e.mem.Chain().RefundSpendGuard(txid); rErr != nil {
			log.Printf("market: refund spendguard for rejected buyer deal tx %s: %v", txid, rErr)
		}
		return
	}
	if eng := e.mem.Chain().Engine(); eng != nil {
		if uErr := eng.MarkSubmissionUnknown(ctx, txid); uErr != nil {
			log.Printf("market: mark uncertain nosend buyer deal tx %s: %v", txid, uErr)
		}
	}
}

func (e *Engine) canAbortRejectedDeferredNoSend(ctx context.Context, dealID, txid string) bool {
	if dealID != "" && e.mem != nil && e.mem.DB() != nil {
		if existing, gErr := e.mem.DB().GetDeal(dealID); gErr == nil && existing.Status == "settled" { //nolint:contextcheck // store.DB has no ctx
			return false
		}
	}
	if eng := e.mem.Chain().Engine(); eng != nil {
		if wStatus, ok := eng.TxStatus(ctx, txid); !ok || wStatus != "nosend" {
			return false
		}
	}
	return true
}

func (e *Engine) reconcileTabPurchaseDelivery(
	rctx context.Context,
	br *Broker,
	dealID string,
	chosen bstack.OfferAd,
	payRes buyerPayResult,
	pResp *PurchaseResponse,
	dErr error,
	now int64,
) (*PurchaseResponse, buyerPayResult, error) {
	db := e.mem.DB()
	voucher := payRes.TabSpend
	if voucher == nil || db == nil {
		return pResp, payRes, dErr
	}
	if dErr == nil && pResp != nil && pResp.OK {
		_ = db.FinishBuyerCreditTabDraw(voucher.TabID, chosen.PriceSats, true, pResp.TabRemainingSats)
		return pResp, payRes, nil
	}
	errMsg := ""
	if dErr != nil {
		errMsg = strings.ToLower(dErr.Error())
	} else if pResp != nil {
		errMsg = strings.ToLower(pResp.Error)
	}
	var stErr directPurchaseStatusError
	isClientReject := errors.As(dErr, &stErr) && stErr.statusCode >= 400 && stErr.statusCode < 500
	if !isClientReject && !strings.Contains(errMsg, "credit tab") && !strings.Contains(errMsg, "tabspend") {
		return pResp, payRes, dErr
	}
	var clamp *uint64
	if strings.Contains(errMsg, "credit tab not found") || strings.Contains(errMsg, "credit tab expired") || strings.Contains(errMsg, "insufficient remaining") {
		zero := uint64(0)
		clamp = &zero
	}
	_ = db.FinishBuyerCreditTabDraw(voucher.TabID, chosen.PriceSats, false, clamp)
	if !strings.Contains(errMsg, "credit tab") && !strings.Contains(errMsg, "tabspend") {
		return pResp, payRes, dErr
	}
	chosenJSON, _ := json.Marshal(chosen)
	buyMeta := nwallet.ActionBuyKnowledge(chosen.OfferID, chosen.PriceSats)
	fbPay, fbErr := e.buyerBroadcastOneOffBRC29Payment(rctx, dealID, chosen, chosenJSON, buyMeta.Description, now)
	if fbErr != nil || fbPay.PreBroadcastErr != "" {
		if fbErr != nil {
			return nil, payRes, fbErr
		}
		return nil, payRes, errors.New(fbPay.PreBroadcastErr)
	}
	fbPay = e.finalizeBuyerPayResult(rctx, dealID, now, fbPay)
	fbReq := PurchaseRequest{
		OfferID:           chosen.OfferID,
		WantID:            dealID,
		BuyerPub:          br.PubHex(),
		TxID:              fbPay.TxID,
		PaymentBEEFHex:    fbPay.PayBEEFHex,
		PaymentBEEFRaw:    fbPay.PayBEEFRaw,
		OutputIndex:       fbPay.OutputIndex,
		DerivationPrefix:  fbPay.DerivPrefix,
		DerivationSuffix:  fbPay.DerivSuffix,
		SenderIdentityKey: fbPay.SenderKey,
	}
	br.signPurchaseRequest(&fbReq)
	fbResp, fbDelivErr := br.DeliverPurchaseAsync(rctx, chosen, dealID, fbReq)
	return fbResp, fbPay, fbDelivErr
}

func mergeDealOrNew(db *store.DB, rec store.DealRecord) store.DealRecord {
	if db == nil {
		return rec
	}
	if existing, err := db.GetDeal(rec.DealID); err == nil {
		return mergeExistingDealFields(rec, existing)
	}
	return rec
}

func (e *Engine) buyerBroadcastMultiPayeeBRC29(rctx context.Context, dealID string, chosen bstack.OfferAd, chosenJSON []byte, desc string, now int64) (buyerPayResult, error) {
	resolved, err := core.ComputePayeeOutputs(chosen.PriceSats, chosen.PayIdentityKey, chosen.RoyaltySplits)
	if err != nil {
		return buyerPayResult{NowUnix: now, PreBroadcastErr: err.Error()}, nil //nolint:nilerr // structured pre-broadcast error returned in result
	}
	prefixB64, suffixB64, nErr := randomBRC29PairB64()
	if nErr != nil {
		return buyerPayResult{}, nErr
	}
	recipients := make([]nwallet.SendArgs, len(resolved))
	for i, ro := range resolved {
		sfx := suffixB64
		if ro.Rank > 0 {
			sfx = core.RankDerivationSuffixB64(suffixB64, ro.Rank)
		}
		recipients[i] = nwallet.SendArgs{
			ToIdentityKey:    ro.RecipientPubHex,
			DerivationPrefix: prefixB64,
			DerivationSuffix: sfx,
			Satoshis:         ro.Satoshis,
			Description:      desc,
		}
	}
	manyRes, sErr := e.mem.Chain().SendMany(rctx, recipients, desc, []string{"market", "multi-payee", "deal:" + dealID}, false)
	if sErr != nil {
		if errors.Is(sErr, nwallet.ErrBroadcastUnknown) {
			return buyerPayResult{}, sErr
		}
		return buyerPayResult{NowUnix: now, PreBroadcastErr: sErr.Error()}, nil
	}
	senderPub := e.mem.Chain().IdentityPubHex()
	outIdx := uint32(0)
	if len(manyRes.Outputs) > 0 {
		outIdx = manyRes.Outputs[0].OutputIndex
	}
	db := e.mem.DB()
	if err := db.SaveDealWithObligations(mergeDealOrNew(db, store.DealRecord{ //nolint:contextcheck // store.DB has no ctx
		DealID:             dealID,
		Role:               "buyer",
		Status:             "paid_awaiting_reveal",
		ChosenOfferJSON:    chosenJSON,
		CounterpartyPub:    chosen.Pub,
		PriceSats:          chosen.PriceSats,
		PaymentTxID:        manyRes.TxID,
		PaymentBEEF:        manyRes.BEEF,
		PaymentOutputIndex: outIdx,
		PaymentDerivPrefix: prefixB64,
		PaymentDerivSuffix: suffixB64,
		PaymentSenderKey:   senderPub,
		UpdatedAt:          now,
	}), buildRevealObligationRecord(dealID, chosen.Pub, manyRes.TxID, chosen.PriceSats, now, nil)); err != nil {
		return buyerPayResult{}, err
	}
	return buyerPayResult{
		NowUnix:     now,
		TxID:        manyRes.TxID,
		PayBEEFRaw:  manyRes.BEEF,
		OutputIndex: outIdx,
		DerivPrefix: prefixB64,
		DerivSuffix: suffixB64,
		SenderKey:   senderPub,
	}, nil
}

// RetryPendingPurchaseDeliveries drains open `deliver_purchase` outbox obligations persisted after
// BuyerBroadcastPayment so crashes, restarts, or transient Hub 502s complete settlement with zero lost sats.
func (e *Engine) RetryPendingPurchaseDeliveries(ctx context.Context) int {
	if e == nil || e.mem == nil || e.mem.DB() == nil || e.getBroker() == nil {
		return 0
	}
	db := e.mem.DB()
	openObs, err := db.ListOpenObligations()
	if err != nil || len(openObs) == 0 {
		return 0
	}
	recovered := 0
	acts := &workflowActivities{eng: e}
	for _, ob := range openObs {
		if ctx.Err() != nil {
			break
		}
		if ob.Kind != ObligationDeliverPurchase || len(ob.PayloadJSON) == 0 {
			continue
		}
		if e.isPurchaseDeliveryInFlight(ob.DealID) {
			continue
		}
		if existing, gErr := db.GetDeal(ob.DealID); gErr == nil && existing.Status == "settled" {
			if fErr := db.FulfillObligation(ob.ID); fErr != nil {
				log.Printf("market: fulfill settled obligation %s: %v", ob.ID, fErr)
			}
			continue
		}
		var p PurchaseDeliveryObligationPayload
		if json.Unmarshal(ob.PayloadJSON, &p) != nil || p.PayTxID == "" {
			continue
		}
		rawBEEF, _ := hex.DecodeString(p.PayBEEFHex)
		if len(rawBEEF) == 0 {
			if existing, gErr := db.GetDeal(ob.DealID); gErr == nil {
				rawBEEF = existing.PaymentBEEF
				if p.PayBEEFHex == "" && len(rawBEEF) > 0 {
					p.PayBEEFHex = hex.EncodeToString(rawBEEF)
				}
			}
		}
		var ep *EscrowObligationPayload
		if escOb, eErr := db.GetObligation(ObligationID(ob.DealID, ObligationRevealOwed)); eErr == nil && len(escOb.PayloadJSON) > 0 {
			var parsedEP EscrowObligationPayload
			if json.Unmarshal(escOb.PayloadJSON, &parsedEP) == nil && parsedEP.EscrowTxID != "" {
				ep = &parsedEP
			}
		}
		delivRes, dErr := e.buyerDeliverPurchase(ctx, ob.DealID, p.Offer, buyerPayResult{
			NowUnix:        time.Now().Unix(),
			TxID:           p.PayTxID,
			PayBEEFHex:     p.PayBEEFHex,
			PayBEEFRaw:     rawBEEF,
			OutputIndex:    p.OutputIndex,
			DerivPrefix:    p.DerivPrefix,
			DerivSuffix:    p.DerivSuffix,
			SenderKey:      p.SenderKey,
			EscrowPayload:  ep,
			TabSpend:       p.TabSpend,
			DeferredNoSend: p.DeferredNoSend,
		})
		if dErr != nil {
			continue
		}
		recovered++
		if delivRes.ImmediateClaim != nil {
			var want bstack.WantAd
			var targetShard string
			if dealRec, gErr := db.GetDeal(ob.DealID); gErr == nil {
				targetShard = dealRec.Shard
				if len(dealRec.WantJSON) > 0 {
					_ = json.Unmarshal(dealRec.WantJSON, &want)
				}
			}
			_, _ = acts.BuyerVerifyAndCommit(ctx, buyerVerifyInput{
				DealID:      ob.DealID,
				Want:        want,
				TargetShard: targetShard,
				Chosen:      p.Offer,
				PaymentTxID: p.PayTxID,
				Sig:         *delivRes.ImmediateClaim,
			})
		}
	}
	return recovered
}
