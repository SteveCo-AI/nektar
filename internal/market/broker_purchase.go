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

	"github.com/bsv-blockchain/go-sdk/transaction"
	"github.com/lightwebinc/bcommon/guard"

	"github.com/kryptokrates/nektar/internal/bstack"
	"github.com/kryptokrates/nektar/internal/chain"
	"github.com/kryptokrates/nektar/internal/contracts"
	"github.com/kryptokrates/nektar/internal/core"
	"github.com/kryptokrates/nektar/internal/store"
	nwallet "github.com/kryptokrates/nektar/internal/wallet"
)

func purchaseOfferStripe(offerID string) uint32 {
	var h uint32 = 2166136261
	for i := range len(offerID) {
		h ^= uint32(offerID[i])
		h *= 16777619
	}
	return h % 64
}

func (b *Broker) needsColdPostageWarmup() bool {
	if b == nil || b.disc == nil || b.engine == nil {
		return false
	}
	if ct := b.disc.CarrierTree(b.engine.signer); ct != nil && ct.PostageDepth() == 0 {
		return true
	}
	depths := b.PostageDepths()
	return depths["bbox_sale"] == 0
}

// HandlePurchase validates a buyer's AtomicBEEF payment + BRC-105 replay claim and reveals the BRC-369 content key k + SPV ProofBundle.
// Called by BOTH direct HTTP POST /v1/market/purchase AND NAT bbox inbox delivery!
func (b *Broker) HandlePurchase(ctx context.Context, req PurchaseRequest) (*PurchaseResponse, error) {
	if req.OfferID == "" || (req.TabSpend == nil && len(req.PaymentBEEFRaw) == 0 && req.PaymentBEEFHex == "") {
		return nil, errors.New("market: offerId and paymentBeefHex are required")
	}
	stripe := &b.purchaseStripes[purchaseOfferStripe(req.OfferID)]
	stripe.Lock()
	defer stripe.Unlock()
	nowUnix := time.Now().Unix()
	sale, err := b.loadValidatedPendingSale(ctx, req, nowUnix)
	if err != nil {
		return nil, err
	}
	if req.TabSpend != nil {
		return b.handleTabPurchase(ctx, req, sale)
	}
	parsed, err := parsePurchasePaymentBEEF(req)
	if err != nil {
		return nil, err
	}

	if idempResp, handled, idempErr := b.checkIdempotentPurchase(ctx, sale, parsed.txid); handled || idempErr != nil {
		return idempResp, idempErr
	}

	payOut, err := b.verifyPurchasePaymentOutput(ctx, req, sale, parsed.tx, nowUnix)
	if err != nil {
		return nil, err
	}

	ctx, spv, err := b.verifyPurchasePaymentSPV(ctx, parsed.beef, parsed.tx, sale.SaleOffer.Config.Price)
	if err != nil {
		return nil, err
	}

	inputs := collectTxInputOutpoints(parsed.tx)
	if err := b.claimPaymentAtomic(parsed.txid, inputs); err != nil { //nolint:contextcheck // external non-ctx dependency
		return nil, err
	}
	releaseClaim := func() { b.releasePaymentClaim(parsed.txid) } //nolint:contextcheck // external non-ctx dependency

	if err := b.creditLivePurchasePayment(ctx, purchaseCreditInput{
		req: req, offerID: sale.OfferID, tx: parsed.tx, beefBytes: parsed.beefBytes,
		isEscrow: payOut.isEscrow, isBRC29: payOut.isBRC29, confirmed: spv.confirmed,
	}); err != nil {
		releaseClaim()
		return nil, err
	}

	var claimTxID, claimTxBEEFHex string
	if payOut.isEscrow && !spv.needsConfirm {
		var cErr error
		claimTxID, claimTxBEEFHex, cErr = b.claimImmediateEscrowPurchase(ctx, parsed.tx, parsed.txid, req.OutputIndex, payOut.escrowParams, sale.RevealKey[:], sale.VerdictTx, sale.VerdictVout)
		if cErr != nil {
			releaseClaim()
			return nil, cErr
		}
	}

	if spv.needsConfirm {
		return b.deferPurchaseAwaitingConfirm(ctx, purchaseDeferInput{
			req: req, sale: sale, txid: parsed.txid, paidSats: payOut.paidSats, beefBytes: parsed.beefBytes,
			isEscrow: payOut.isEscrow, escrowParams: payOut.escrowParams,
		})
	}

	return b.finalizeImmediatePurchase(ctx, purchaseFinalizeInput{
		req: req, sale: sale, tx: parsed.tx, txid: parsed.txid, beefBytes: parsed.beefBytes,
		paidSats: payOut.paidSats, confirmed: spv.confirmed, confirmHeight: spv.confirmHeight,
		claimTxID: claimTxID, claimTxBEEFHex: claimTxBEEFHex,
	})
}

func (b *Broker) handleTabPurchase(ctx context.Context, req PurchaseRequest, sale *pendingSale) (*PurchaseResponse, error) {
	voucher := *req.TabSpend
	if !strings.EqualFold(strings.TrimSpace(voucher.BuyerPub), strings.TrimSpace(req.BuyerPub)) {
		return nil, errors.New("market: tabSpend buyerPub mismatch vs purchase buyerPub")
	}
	res, err := b.VerifyAndReserveTabVoucher(voucher, "capsule", sale.OfferID, sale.SaleOffer.Config.Price)
	if err != nil {
		return nil, err
	}
	if res.AlreadyCommitted && len(res.CachedResponse) > 0 {
		var cached PurchaseResponse
		if uErr := json.Unmarshal(res.CachedResponse, &cached); uErr == nil && cached.OK {
			rem := res.RemainingAfter
			cached.TabRemainingSats = &rem
			return &cached, nil
		}
	}
	if req.TxID != "" && !strings.EqualFold(req.TxID, res.Tab.FundingTxID) {
		b.AbortTabVoucher(voucher.TabID, voucher.CallNonce)
		return nil, errors.New("market: purchase txid mismatch vs credit tab funding txid")
	}
	tabReq := req
	tabReq.TxID = res.Tab.FundingTxID
	tabReq.OutputIndex = res.Tab.FundingVout
	tabReq.DerivationPrefix = res.Tab.DerivPrefix
	tabReq.DerivationSuffix = res.Tab.DerivSuffix
	tabReq.SenderIdentityKey = res.Tab.SenderKey
	tabReq.EscrowMode = false

	resp, fErr := b.finalizeImmediatePurchase(ctx, purchaseFinalizeInput{
		req:       tabReq,
		sale:      sale,
		txid:      res.Tab.FundingTxID,
		beefBytes: res.Tab.FundingBEEF,
		paidSats:  sale.SaleOffer.Config.Price,
	})
	if fErr != nil {
		b.AbortTabVoucher(voucher.TabID, voucher.CallNonce)
		return nil, fErr
	}
	rem := res.RemainingAfter
	resp.TabRemainingSats = &rem
	rawResp, _ := json.Marshal(resp)
	if committedRem, cErr := b.CommitTabVoucher(voucher.TabID, voucher.CallNonce, rawResp); cErr == nil {
		resp.TabRemainingSats = &committedRem
	}
	return resp, nil
}

func (b *Broker) loadValidatedPendingSale(ctx context.Context, req PurchaseRequest, nowUnix int64) (*pendingSale, error) {
	b.mu.Lock()
	sale, ok := b.pendingSales[req.OfferID]
	if ok && sale.ExpiresAt > 0 && sale.ExpiresAt < nowUnix {
		delete(b.pendingSales, req.OfferID)
		ok = false
		sale = nil
	}
	b.mu.Unlock()
	if !ok {
		sale, ok = b.restorePendingSaleFromDB(ctx, req.OfferID, nowUnix)
	}
	if !ok {
		return nil, fmt.Errorf("market: unknown or expired offerId %q", req.OfferID)
	}
	if sale.BuyerPub != "" && (strings.TrimSpace(req.BuyerPub) == "" || !strings.EqualFold(sale.BuyerPub, req.BuyerPub)) {
		return nil, errors.New("market: buyerPub does not match offer recipient")
	}
	if req.AuthenticatedBuyerPub == "" || !strings.EqualFold(req.AuthenticatedBuyerPub, req.BuyerPub) {
		if strings.TrimSpace(req.BuyerPub) == "" || strings.TrimSpace(req.BuyerSig) == "" {
			return nil, errors.New("market: BRC-104 authentication or signed buyer purchase request (buyerPub + buyerSig) is required")
		}
		if req.TS < nowUnix-7200 || req.TS > nowUnix+300 {
			return nil, errors.New("market: expired or missing purchase request timestamp")
		}
		if err := bstack.VerifyArtifact(req.BuyerPub, req.BuyerSig, req.Signable()); err != nil {
			return nil, fmt.Errorf("market: invalid buyer purchase signature: %w", err)
		}
	}
	return sale, nil
}

func (b *Broker) restorePendingSaleFromDB(ctx context.Context, offerID string, nowUnix int64) (*pendingSale, bool) {
	rec, dErr := b.mem.DB().GetPendingSale(offerID) //nolint:contextcheck // external non-ctx dependency
	if dErr != nil {
		return nil, false
	}
	restored := b.pendingSaleFromRecord(ctx, rec)
	if restored == nil || (restored.ExpiresAt > 0 && restored.ExpiresAt < nowUnix) {
		return nil, false
	}
	if !restored.Settled {
		b.mu.Lock()
		b.pendingSales[offerID] = restored
		b.mu.Unlock()
	}
	return restored, true
}

type parsedPurchaseBEEF struct {
	beefBytes []byte
	beef      *transaction.Beef
	tx        *transaction.Transaction
	txid      string
}

func parsePurchasePaymentBEEF(req PurchaseRequest) (parsedPurchaseBEEF, error) {
	beefBytes := req.PaymentBEEFRaw
	var err error
	if len(beefBytes) == 0 {
		beefBytes, err = hex.DecodeString(strings.TrimSpace(req.PaymentBEEFHex))
		if err != nil {
			return parsedPurchaseBEEF{}, fmt.Errorf("market: decode paymentBeefHex: %w", err)
		}
	}
	parsedBeef, tx, txHash, err := guard.ParseBEEF(beefBytes, guard.DefaultBound)
	if err != nil || tx == nil || txHash == nil {
		if err == nil {
			err = errors.New("empty payment transaction")
		}
		return parsedPurchaseBEEF{}, fmt.Errorf("market: parse payment AtomicBEEF: %w", err)
	}
	txid := txHash.String()
	if req.TxID != "" && req.TxID != txid {
		return parsedPurchaseBEEF{}, errors.New("market: payment txid mismatch vs AtomicBEEF")
	}
	return parsedPurchaseBEEF{beefBytes: beefBytes, beef: parsedBeef, tx: tx, txid: txid}, nil
}

func (b *Broker) checkIdempotentPurchase(ctx context.Context, sale *pendingSale, txid string) (*PurchaseResponse, bool, error) {
	existing, gErr := b.mem.DB().GetDeal("sell-" + sale.OfferID) //nolint:contextcheck // external non-ctx dependency
	if gErr != nil {
		return nil, false, nil //nolint:nilerr // no prior deal record means fresh purchase
	}
	if existing.Status == "settled" {
		if existing.PaymentTxID != txid {
			return nil, true, errors.New("market: offer already settled with a different payment txid")
		}
		keyHex := hex.EncodeToString(sale.RevealKey[:])
		if unwrapped := b.openKeyAtRest(ctx, existing.ClaimKeyHex); unwrapped != "" {
			keyHex = unwrapped
		}
		pb := b.refreshPendingSaleProof(ctx, sale)
		var dr *DealReceipt
		if len(existing.DealReceiptJSON) > 0 {
			var parsedDR DealReceipt
			if json.Unmarshal(existing.DealReceiptJSON, &parsedDR) == nil {
				dr = &parsedDR
			}
		}
		return &PurchaseResponse{
			OK:            true,
			Status:        "settled",
			OfferID:       sale.OfferID,
			SellerPub:     b.PubHex(),
			ContentKeyHex: keyHex,
			CiphertextHex: sale.SaleOffer.CiphertextHex,
			ChirpURL:      sale.ChirpURL,
			ProofBundle:   pb,
			DealReceipt:   dr,
		}, true, nil
	}
	if existing.Status == "payment_pending" && existing.PaymentTxID == txid {
		return &PurchaseResponse{
			OK:            true,
			Status:        "awaiting_confirmation",
			RequiredDepth: b.mem.Chain().SettleDepth(),
			OfferID:       sale.OfferID,
			SellerPub:     b.PubHex(),
			ChirpURL:      sale.ChirpURL,
		}, true, nil
	}
	return nil, false, nil
}

type purchaseSPVResult struct {
	confirmed     bool
	needsConfirm  bool
	confirmHeight uint32
}

func (b *Broker) verifyPurchasePaymentSPV(ctx context.Context, parsedBeef *transaction.Beef, tx *transaction.Transaction, expectedPrice uint64) (context.Context, purchaseSPVResult, error) {
	zeroConfMax, zeroConfAggMax, maxAncestors := b.engine.Policy().ZeroConfLimits()
	settleDepth := b.mem.Chain().SettleDepth()
	if b.mem.Chain().Network() != "memory" {
		ver, vErr := chain.VerifyCounterpartyPaymentParsed(ctx, parsedBeef, tx, b.mem.Chain().Tracker(), chain.PaymentVerifyOpts{
			ExpectedAmountSats:       expectedPrice,
			MaxUnconfirmedAncestors:  maxAncestors,
			ZeroConfMaxSats:          zeroConfMax,
			ZeroConfMaxAggregateSats: zeroConfAggMax,
			SettleDepth:              settleDepth,
			AllowZeroConf:            zeroConfMax > 0,
			Exposure:                 b.mem.Chain().AcceptanceExposure(),
			ClaimInputsFn:            b.mem.Chain().ClaimZeroConfInputs,
			TrackOnZeroConf:          true,
		})
		if vErr != nil {
			if errors.Is(vErr, context.DeadlineExceeded) || errors.Is(vErr, context.Canceled) {
				b.Telemetry().IncSPVVerification("timeout")
			} else {
				b.Telemetry().IncSPVVerification("invalid")
			}
			return ctx, purchaseSPVResult{}, fmt.Errorf("market: payment SPV verification failed: %w", vErr)
		}
		b.Telemetry().IncSPVVerification("valid")
		return nwallet.WithPreverifiedTx(ctx, ver.Tx), purchaseSPVResult{
			confirmed:     ver.SettledAtDepth,
			needsConfirm:  ver.NeedsConfirmation,
			confirmHeight: ver.BlockHeight,
		}, nil
	}
	if tx.MerklePath != nil {
		b.Telemetry().IncSPVVerification("valid")
		return nwallet.WithPreverifiedTx(ctx, tx), purchaseSPVResult{
			confirmed:     true,
			confirmHeight: tx.MerklePath.BlockHeight,
		}, nil
	}
	needsConfirm := zeroConfMax == 0 || expectedPrice > zeroConfMax
	return nwallet.WithPreverifiedTx(ctx, tx), purchaseSPVResult{needsConfirm: needsConfirm}, nil
}

func collectTxInputOutpoints(tx *transaction.Transaction) []string {
	inputs := make([]string, 0, len(tx.Inputs))
	for _, in := range tx.Inputs {
		if in.SourceTXID != nil {
			inputs = append(inputs, fmt.Sprintf("%s:%d", in.SourceTXID.String(), in.SourceTxOutIndex))
		}
	}
	return inputs
}

func (b *Broker) claimPaymentAtomic(txid string, inputs []string) error {
	if err := b.mem.DB().ClaimPaymentAtomic(txid, inputs); err != nil {
		return fmt.Errorf("market: payment claim rejected (%w)", err)
	}
	return nil
}

func (b *Broker) releasePaymentClaim(txid string) {
	if err := b.mem.DB().ReleasePaymentClaim(txid); err != nil {
		log.Printf("market: release payment claim %s: %v", txid, err)
	}
}

type purchaseCreditInput struct {
	req       PurchaseRequest
	offerID   string
	tx        *transaction.Transaction
	beefBytes []byte
	isEscrow  bool
	isBRC29   bool
	confirmed bool
}

func (b *Broker) creditLivePurchasePayment(ctx context.Context, in purchaseCreditInput) error {
	if b.mem.Chain().Network() == "memory" {
		if in.isBRC29 && len(in.beefBytes) > 0 && in.req.DerivationPrefix != "" && in.req.SenderIdentityKey != "" {
			// Best-effort BRC-29 internalization on shared memory chains so 0-sat seller E2E tests
			// earn genuinely spendable sats (non-shared unit test chains ignore SPV mismatch gracefully).
			_, _ = b.mem.Chain().InternalizeBRC29(
				nwallet.WithAlreadyRelayed(ctx), in.beefBytes, in.req.OutputIndex,
				in.req.DerivationPrefix, in.req.DerivationSuffix, in.req.SenderIdentityKey,
				"market sale "+in.offerID, []string{"market", "sale"},
			)
		}
		return nil
	}
	intCtx := ctx
	if !in.confirmed {
		// Paper 011 §10 (Payee-Broadcasts-Once): broadcast unconfirmed buyer payment once
		// synchronously on Seller before releasing goods (catches 0-conf double-spends and
		// supports NoSend direct HTTP buyers), then suppress duplicate async relay in InternalizeAction.
		if rErr := b.mem.Chain().RelayExternalTx(ctx, in.tx); rErr != nil {
			return fmt.Errorf("market: broadcast buyer payment failed: %w", rErr)
		}
		intCtx = nwallet.WithAlreadyRelayed(ctx)
	}
	if in.isBRC29 {
		if _, iErr := b.mem.Chain().InternalizeBRC29(
			intCtx, in.beefBytes, in.req.OutputIndex,
			in.req.DerivationPrefix, in.req.DerivationSuffix, in.req.SenderIdentityKey,
			"market sale "+in.offerID, []string{"market", "sale"},
		); iErr != nil {
			return fmt.Errorf("market: internalize BRC-29 payment: %w", iErr)
		}
	}
	return nil
}

//nolint:revive // internal escrow settlement helper with explicit UTXO params
func (b *Broker) claimImmediateEscrowPurchase(
	ctx context.Context,
	tx *transaction.Transaction,
	txid string,
	vout uint32,
	escrowParams contracts.DisclosureSaleParams,
	revealKey []byte,
	verdictTx *transaction.Transaction,
	verdictVout uint32,
) (string, string, error) {
	buyFee := min(escrowParams.MaxFee, uint64(150))
	var buyTx *transaction.Transaction
	var bErr error
	if len(escrowParams.VerdictOutpoint) == 36 && verdictTx != nil {
		buyTx, bErr = contracts.BuildDisclosureSaleBuyGatedTx(tx, vout, escrowParams, verdictTx, verdictVout, revealKey, buyFee) //nolint:contextcheck // external non-ctx dependency
	} else {
		buyTx, bErr = contracts.BuildDisclosureSaleBuyTx(tx, vout, escrowParams, revealKey, buyFee) //nolint:contextcheck // external non-ctx dependency
	}
	if bErr != nil {
		return "", "", fmt.Errorf("market: build DisclosureSale.Buy tx: %w", bErr)
	}
	var claimTxID string
	shouldSubmit := b.mem.Chain().Network() != "memory" || b.mem.Chain().Tx(txid) != nil //nolint:contextcheck // external non-ctx dependency
	if shouldSubmit {
		cTxID, sErr := b.mem.Chain().SubmitCovenantTx(ctx, buyTx)
		if sErr != nil {
			return "", "", fmt.Errorf("market: broadcast DisclosureSale.Buy tx: %w", sErr)
		}
		claimTxID = cTxID
		if _, aErr := b.mem.Chain().AdoptReceived(ctx, buyTx); aErr != nil {
			log.Printf("market: adopt received escrow buy tx %s: %v", claimTxID, aErr)
		}
	} else {
		claimTxID = buyTx.TxID().String()
	}
	var claimTxBEEFHex string
	if buyBEEF, bErr := chain.SafeAtomicBEEF(buyTx); bErr == nil && len(buyBEEF) > 0 {
		claimTxBEEFHex = hex.EncodeToString(buyBEEF)
	}
	return claimTxID, claimTxBEEFHex, nil
}

type purchaseDeferInput struct {
	req          PurchaseRequest
	sale         *pendingSale
	txid         string
	paidSats     uint64
	beefBytes    []byte
	isEscrow     bool
	escrowParams contracts.DisclosureSaleParams
}

func (b *Broker) deferPurchaseAwaitingConfirm(ctx context.Context, in purchaseDeferInput) (*PurchaseResponse, error) {
	req, sale, txid := in.req, in.sale, in.txid
	settleDepth := b.mem.Chain().SettleDepth()
	confirmWantID := strings.TrimSpace(req.WantID)
	if confirmWantID == "" {
		confirmWantID = sale.WantID
	}
	entry := &pendingConfirmEntry{
		OfferID:           sale.OfferID,
		WantID:            confirmWantID,
		BuyerPub:          req.BuyerPub,
		TxID:              txid,
		AmountSats:        in.paidSats,
		RequiredDepth:     settleDepth,
		BboxOffice:        b.cfg.BboxOffice,
		CreatedAt:         time.Now().Unix(),
		EscrowVout:        req.OutputIndex,
		EscrowBEEFHex:     strings.TrimSpace(req.PaymentBEEFHex),
		DerivationPrefix:  strings.TrimSpace(req.DerivationPrefix),
		DerivationSuffix:  strings.TrimSpace(req.DerivationSuffix),
		SenderIdentityKey: strings.TrimSpace(req.SenderIdentityKey),
	}
	if entry.EscrowBEEFHex == "" && len(in.beefBytes) > 0 {
		entry.EscrowBEEFHex = hex.EncodeToString(in.beefBytes)
	}
	if in.isEscrow {
		entry.IsEscrow = true
		entry.EscrowSellerPKH = hex.EncodeToString(in.escrowParams.SellerPKH)
		entry.DepositorPKH = hex.EncodeToString(in.escrowParams.DepositorPKH)
		entry.EscrowRefundAfter = in.escrowParams.RefundAfter
		entry.EscrowMaxFee = in.escrowParams.MaxFee
	}
	b.mu.Lock()
	b.pendingConfirmations[txid] = entry
	b.mu.Unlock()
	if err := b.mem.DB().SetJSON("pending_confirm:"+txid, entry); err != nil { //nolint:contextcheck // external non-ctx dependency
		return nil, fmt.Errorf("market: persist pending confirmation %s: %w", txid, err)
	}
	sealedPendingKey, sealErr := b.sealKeyAtRest(ctx, hex.EncodeToString(sale.RevealKey[:]))
	if sealErr != nil {
		return nil, sealErr
	}
	if err := b.engine.persistDealRecordChecked(store.DealRecord{ //nolint:contextcheck // external non-ctx dependency
		DealID:          "sell-" + sale.OfferID,
		Role:            "seller",
		Status:          "payment_pending",
		Shard:           sale.Shard,
		PaymentTxID:     txid,
		PaymentBEEF:     in.beefBytes,
		ClaimKeyHex:     sealedPendingKey,
		ChirpURL:        sale.ChirpURL,
		CounterpartyPub: req.BuyerPub,
		PriceSats:       sale.SaleOffer.Config.Price,
		IsHubSeller:     b.cfg.IsHub,
	}); err != nil {
		return nil, err
	}
	if rc := b.WorkflowClient(); rc != nil {
		oid, tid, sh := sale.OfferID, txid, sale.Shard
		b.spawnTracked(10*time.Second, func(sCtx context.Context) { //nolint:contextcheck // external non-ctx dependency
			if _, err := rc.EmitTxEvent(sCtx, tid, TxEventInput{Kind: "broadcast", Shard: sh, Detail: "seller-sale-pending:" + oid}); err != nil {
				log.Printf("market: EmitTxEvent pending %s: %v", tid, err)
			}
		})
	}
	return &PurchaseResponse{
		OK:            true,
		Status:        "awaiting_confirmation",
		RequiredDepth: settleDepth,
		OfferID:       sale.OfferID,
		SellerPub:     b.PubHex(),
		ChirpURL:      sale.ChirpURL,
	}, nil
}

type purchaseFinalizeInput struct {
	req            PurchaseRequest
	sale           *pendingSale
	tx             *transaction.Transaction
	txid           string
	beefBytes      []byte
	paidSats       uint64
	confirmed      bool
	confirmHeight  uint32
	claimTxID      string
	claimTxBEEFHex string
}

func (b *Broker) finalizeImmediatePurchase(ctx context.Context, in purchaseFinalizeInput) (*PurchaseResponse, error) {
	req, sale, txid := in.req, in.sale, in.txid
	freshPB := b.refreshPendingSaleProof(ctx, sale)
	b.mu.Lock()
	revealKeyHex := hex.EncodeToString(sale.RevealKey[:])
	sale.Settled = true
	delete(b.pendingSales, sale.OfferID)
	b.mu.Unlock()

	sellerReceipt, sellerReceiptJSON := b.buildSignedPurchaseReceipt(ctx, req, sale, txid, in.beefBytes, freshPB)
	if err := b.persistSellerSettledStandard(ctx, in, revealKeyHex, sellerReceipt, sellerReceiptJSON); err != nil {
		return nil, err
	}
	// If this was a 0-sat cold-start seller's first earned sale, immediately auto-anchor the shard
	// and warm nk\x02 + bb\x02 postage trees using the freshly internalized BRC-29 sats!
	needAnchor := freshPB == nil && sale.Shard != ""
	if b.mem != nil && b.mem.Chain() != nil && (needAnchor || b.needsColdPostageWarmup()) && b.mem.Chain().BalanceSats() >= 250 {
		shardToAnchor := sale.Shard
		b.spawnTracked(20*time.Second, func(aCtx context.Context) {
			if needAnchor {
				if _, aErr := b.mem.AnchorShard(aCtx, shardToAnchor); aErr != nil {
					log.Printf("market: post-sale auto-anchor shard %s: %v", shardToAnchor, aErr)
				}
			}
			b.WarmPostageTrees(aCtx)
		})
	}
	return &PurchaseResponse{
		OK:             true,
		Status:         "settled",
		OfferID:        sale.OfferID,
		SellerPub:      b.PubHex(),
		ContentKeyHex:  revealKeyHex,
		ClaimTxID:      in.claimTxID,
		ClaimTxBEEFHex: in.claimTxBEEFHex,
		CiphertextHex:  sale.SaleOffer.CiphertextHex,
		ChirpURL:       sale.ChirpURL,
		ProofBundle:    freshPB,
		DealReceipt:    sellerReceipt,
	}, nil
}

func (b *Broker) persistSellerSettledStandard(
	ctx context.Context,
	in purchaseFinalizeInput,
	revealKeyHex string,
	sellerReceipt *DealReceipt,
	sellerReceiptJSON []byte,
) error {
	sealedClaimKey, sealErr := b.sealKeyAtRest(ctx, revealKeyHex)
	if sealErr != nil {
		return sealErr
	}
	if err := b.persistAndNotifySellerSettled(ctx, sellerSettleInput{
		Sale:              in.sale,
		BuyerPub:          in.req.BuyerPub,
		TxID:              in.txid,
		PaymentBEEF:       in.beefBytes,
		SealedClaimKey:    sealedClaimKey,
		ConfirmHeight:     in.confirmHeight,
		Confirmed:         in.confirmed,
		SellerReceipt:     sellerReceipt,
		SellerReceiptJSON: sellerReceiptJSON,
	}); err != nil {
		return err
	}
	if rc := b.WorkflowClient(); rc != nil {
		oid, tid, sh := in.sale.OfferID, in.txid, in.sale.Shard
		b.spawnTracked(10*time.Second, func(sCtx context.Context) { //nolint:contextcheck // external non-ctx dependency
			if _, err := rc.EmitTxEvent(sCtx, tid, TxEventInput{Kind: "broadcast", Shard: sh, Detail: "seller-sale:" + oid}); err != nil {
				log.Printf("market: EmitTxEvent broadcast %s: %v", tid, err)
			}
		})
	}
	return nil
}

func (b *Broker) buildSignedPurchaseReceipt(ctx context.Context, req PurchaseRequest, sale *pendingSale, txid string, beefBytes []byte, freshPB *contracts.ProofBundle) (*DealReceipt, []byte) {
	sellerSignPub := b.engine.salePubHex()
	if sellerSignPub == "" {
		return nil, nil
	}
	offerDigestHex := hex.EncodeToString(core.DSHA256(core.Concat(
		[]byte("nektar:offer-digest:v1"),
		core.Field([]byte(sale.OfferID)),
		core.Field([]byte(sale.SaleOffer.KeyCommitment)),
		core.Field([]byte(sale.SaleOffer.OfferSig)),
		core.U64LE(sale.SaleOffer.Config.Price),
	)))
	receiptDealID := strings.TrimSpace(req.WantID)
	if receiptDealID == "" {
		receiptDealID = sale.WantID
	}
	dr := DealReceipt{
		Version:            DealReceiptVersion,
		Net:                activeMarketNet(b.mem.Chain()),
		DealID:             receiptDealID,
		OfferID:            sale.OfferID,
		BuyerPub:           req.BuyerPub,
		SellerPub:          sellerSignPub,
		PriceSats:          sale.SaleOffer.Config.Price,
		OfferDigestHash:    offerDigestHex,
		PaymentTxID:        txid,
		PaymentOutputIndex: req.OutputIndex,
		PaymentBEEF:        beefBytes,
		KeyCommitment:      sale.SaleOffer.KeyCommitment,
		NMU:                sale.OfferNMU,
		SettledAt:          time.Now().Unix(),
	}
	if freshPB != nil {
		dr.FragmentLeaf = freshPB.Leaf
	}
	if sErr := SignDealReceiptSeller(ctx, sellerSignPub, b.engine.signSaleDigest, &dr); sErr != nil {
		return nil, nil
	}
	// Populate derived BRC-29 (or Rúnar DisclosureSale escrow) PayeePub + PayeeSig proof-of-control so
	// third-party reputation verifiers can cryptographically bind Outputs[PaymentOutputIndex] to this seller.
	b.attachReceiptPayeeProof(ctx, receiptPayeeProofInput{
		sellerSignPub:   sellerSignPub,
		buyerPub:        req.BuyerPub,
		derivPrefix:     req.DerivationPrefix,
		derivSuffix:     req.DerivationSuffix,
		senderKey:       req.SenderIdentityKey,
		isEscrow:        req.EscrowMode,
		escrowSellerPKH: req.EscrowSellerPKH,
	}, &dr)
	raw, _ := json.Marshal(dr)
	return &dr, raw
}

type receiptPayeeProofInput struct {
	sellerSignPub   string
	buyerPub        string
	derivPrefix     string
	derivSuffix     string
	senderKey       string
	isEscrow        bool
	escrowSellerPKH string
}

func (b *Broker) attachReceiptPayeeProof(ctx context.Context, in receiptPayeeProofInput, dr *DealReceipt) {
	if b == nil || b.mem == nil || b.mem.Chain() == nil || dr == nil {
		return
	}
	if in.isEscrow {
		if strings.TrimSpace(in.escrowSellerPKH) != "" {
			b.attachEscrowPayeeProof(ctx, in.sellerSignPub, in.escrowSellerPKH, dr)
		}
		return
	}
	if strings.TrimSpace(in.derivPrefix) == "" || strings.TrimSpace(in.derivSuffix) == "" {
		return
	}
	sender := strings.TrimSpace(in.senderKey)
	if sender == "" {
		sender = strings.TrimSpace(in.buyerPub)
	}
	if sender == "" {
		return
	}
	digest, dErr := DealReceiptDigest(*dr)
	if dErr != nil {
		return
	}
	if pPub, pSig, pErr := b.mem.Chain().SignBRC29PayeeDigest(ctx, sender, in.derivPrefix, in.derivSuffix, digest); pErr == nil {
		dr.PayeePub = pPub
		dr.PayeeSig = pSig
	}
}

func (b *Broker) attachEscrowPayeeProof(ctx context.Context, sellerSignPub, escrowSellerPKH string, dr *DealReceipt) {
	if b == nil || b.mem == nil || b.mem.Chain() == nil || dr == nil {
		return
	}
	wantPKH := strings.ToLower(strings.TrimSpace(escrowSellerPKH))
	if len(wantPKH) != 40 {
		return
	}
	digest, err := DealReceiptDigest(*dr)
	if err != nil {
		return
	}
	matchesPKH := func(pubHex string) bool {
		_, pubBytes, pErr := core.ParseStrictCompressedPubKey(pubHex)
		if pErr != nil {
			return false
		}
		return strings.EqualFold(hex.EncodeToString(core.Hash160(pubBytes)), wantPKH)
	}
	if matchesPKH(sellerSignPub) {
		if sig, sErr := b.engine.signSaleDigest(ctx, digest); sErr == nil && len(sig) > 0 {
			dr.PayeePub = strings.ToLower(strings.TrimSpace(sellerSignPub))
			dr.PayeeSig = hex.EncodeToString(sig)
			return
		}
	}
	if sp, spErr := b.mem.Chain().SigningPubKey(ctx); spErr == nil && sp != nil {
		spHex := strings.ToLower(hex.EncodeToString(sp.Compressed()))
		if matchesPKH(spHex) {
			if sig, sErr := b.mem.Chain().SignDigest(ctx, digest); sErr == nil && len(sig) > 0 {
				dr.PayeePub = spHex
				dr.PayeeSig = hex.EncodeToString(sig)
			}
		}
	}
}
