package market

import (
	"bytes"
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"strings"

	"github.com/bsv-blockchain/go-sdk/transaction"
	"github.com/lightwebinc/bcommon/bwallet"
	"github.com/lightwebinc/bcommon/guard"

	"github.com/kryptokrates/nektar/internal/contracts"
)

// refreshPendingSaleProof reuses an already-mined ProofBundle (cleared on HandleReorg)
// and only calls Prove() when unmined or absent.
func (b *Broker) refreshPendingSaleProof(ctx context.Context, s *pendingSale) *contracts.ProofBundle {
	if s == nil {
		return nil
	}
	if s.ProofBundle != nil && len(s.ProofBundle.AnchorBEEF) > 0 {
		if _, pTx, _, pErr := guard.ParseBEEF(s.ProofBundle.AnchorBEEF, guard.DefaultBound); pErr == nil && pTx != nil && pTx.MerklePath != nil {
			return s.ProofBundle
		}
	}
	if s.Shard != "" && s.Seq > 0 {
		if freshPB, vr, pErr := b.mem.Prove(ctx, s.Shard, s.Seq); pErr == nil && freshPB != nil && (vr.OK || vr.AncestryVerified) {
			s.ProofBundle = freshPB
		}
	}
	return s.ProofBundle
}

type purchaseOutputVerifyResult struct {
	isEscrow     bool
	isBRC29      bool
	paidSats     uint64
	escrowParams contracts.DisclosureSaleParams
}

// verifyPurchasePaymentOutput verifies that tx pays >= Offer.Price via DisclosureSale on-chain escrow
// OR BRC-29 derived key (strictly required on live networks to prevent replay of historical static deposits).
func (b *Broker) verifyPurchasePaymentOutput(
	ctx context.Context,
	req PurchaseRequest,
	sale *pendingSale,
	tx *transaction.Transaction,
	nowUnix int64,
) (purchaseOutputVerifyResult, error) {
	isEscrow := req.EscrowMode
	isBRC29 := !isEscrow && req.DerivationPrefix != "" && req.DerivationSuffix != "" && req.SenderIdentityKey != ""
	if !isEscrow && !isBRC29 {
		return purchaseOutputVerifyResult{}, errors.New("market: DisclosureSale escrow or BRC-29 payment remittance is required")
	}
	var out purchaseOutputVerifyResult
	out.isEscrow = isEscrow
	out.isBRC29 = isBRC29
	var err error
	if isEscrow {
		out.escrowParams, out.paidSats, err = b.verifyEscrowPurchaseOutput(ctx, req, sale, tx, nowUnix)
		if err != nil {
			return purchaseOutputVerifyResult{}, err
		}
	} else {
		out.paidSats, err = b.verifyBRC29PurchaseOutput(ctx, req, sale, tx)
		if err != nil {
			return purchaseOutputVerifyResult{}, err
		}
	}
	if out.paidSats < sale.SaleOffer.Config.Price {
		return out, fmt.Errorf("market: insufficient payment (%d < %d sats)", out.paidSats, sale.SaleOffer.Config.Price)
	}
	return out, nil
}

func (b *Broker) verifyEscrowPurchaseOutput(
	ctx context.Context,
	req PurchaseRequest,
	sale *pendingSale,
	tx *transaction.Transaction,
	nowUnix int64,
) (contracts.DisclosureSaleParams, uint64, error) {
	var escrowParams contracts.DisclosureSaleParams
	if uint64(req.OutputIndex) >= uint64(len(tx.Outputs)) {
		return escrowParams, 0, fmt.Errorf("market: escrow outputIndex %d out of range", req.OutputIndex)
	}
	depPKH, dErr := hex.DecodeString(strings.TrimSpace(req.DepositorPKH))
	if dErr != nil || len(depPKH) != 20 {
		return escrowParams, 0, errors.New("market: escrow requires 20-byte hex depositorPkh")
	}
	sellerPKH, sErr := hex.DecodeString(strings.TrimSpace(req.EscrowSellerPKH))
	if sErr != nil || len(sellerPKH) != 20 {
		return escrowParams, 0, errors.New("market: escrow requires 20-byte hex escrowSellerPkh")
	}
	if !b.matchesSellerEscrowPKH(ctx, sale.SaleOffer.Config.SellerPKH, sellerPKH) {
		return escrowParams, 0, errors.New("market: escrowSellerPkh does not belong to this seller")
	}
	hWrappedBytes, hwErr := hex.DecodeString(sale.SaleOffer.Config.HWrapped)
	if hwErr != nil || len(hWrappedBytes) != 32 {
		return escrowParams, 0, errors.New("market: seller offer has invalid hWrapped")
	}
	maxFee := req.EscrowMaxFee
	if maxFee < 100 || maxFee > 5000 {
		return escrowParams, 0, fmt.Errorf("market: escrow maxFee %d outside safe range [100, 5000]", maxFee)
	}
	refundAfter := req.EscrowRefundAfter
	if refundAfter == 0 {
		refundAfter = sale.SaleOffer.Config.RefundAfter
	}
	if err := b.checkEscrowRefundHeadroom(ctx, refundAfter, nowUnix); err != nil {
		return escrowParams, 0, err
	}
	escrowParams = contracts.DisclosureSaleParams{
		SellerPKH:    sellerPKH,
		Price:        sale.SaleOffer.Config.Price,
		HWrapped:     hWrappedBytes,
		RefundAfter:  refundAfter,
		MaxFee:       maxFee,
		DepositorPKH: depPKH,
	}
	if sale.VerdictTx != nil {
		escrowParams.VerdictOutpoint = contracts.EncodeOutpointBytes(sale.VerdictTx.TxID(), sale.VerdictVout)
	}
	expectedEscrowLock, eErr := contracts.EncodeDisclosureSaleLockingScript(escrowParams)
	if eErr != nil {
		return escrowParams, 0, fmt.Errorf("market: encode DisclosureSale escrow: %w", eErr)
	}
	out := tx.Outputs[req.OutputIndex]
	if out == nil || out.LockingScript == nil || !bytes.Equal(*out.LockingScript, *expectedEscrowLock) {
		return escrowParams, 0, errors.New("market: escrow output locking script does not match committed DisclosureSale covenant")
	}
	if out.Satoshis < escrowParams.RequiredEscrowSatoshis() {
		return escrowParams, 0, fmt.Errorf("market: escrow balance %d < required %d (price + maxFee + 1)",
			out.Satoshis, escrowParams.RequiredEscrowSatoshis())
	}
	return escrowParams, sale.SaleOffer.Config.Price, nil
}

func (b *Broker) matchesSellerEscrowPKH(ctx context.Context, offerPKHHex string, sellerPKH []byte) bool {
	if myFundPKH, fErr := b.mem.Chain().FundPKH(ctx); fErr == nil && bytes.Equal(myFundPKH, sellerPKH) {
		return true
	}
	offerPKH, oErr := hex.DecodeString(offerPKHHex)
	return oErr == nil && bytes.Equal(offerPKH, sellerPKH)
}

func (b *Broker) checkEscrowRefundHeadroom(ctx context.Context, refundAfter uint64, nowUnix int64) error {
	if refundAfter < 500_000_000 {
		if curH, hErr := b.mem.Chain().Height(ctx); hErr == nil && refundAfter <= uint64(curH)+1 {
			return fmt.Errorf("market: escrow refundAfter height %d too close to tip %d", refundAfter, curH)
		}
		return nil
	}
	if int64(refundAfter) <= nowUnix+60 {
		return fmt.Errorf("market: escrow refundAfter timestamp %d too close to now %d", refundAfter, nowUnix)
	}
	return nil
}

func (b *Broker) verifyBRC29PurchaseOutput(ctx context.Context, req PurchaseRequest, sale *pendingSale, tx *transaction.Transaction) (uint64, error) {
	if uint64(req.OutputIndex) >= uint64(len(tx.Outputs)) {
		return 0, fmt.Errorf("market: BRC-29 outputIndex %d out of range", req.OutputIndex)
	}
	out := tx.Outputs[req.OutputIndex]
	if out == nil || out.LockingScript == nil {
		return 0, errors.New("market: BRC-29 payment output missing locking script")
	}
	if fl := b.mem.Chain().FastLane(); fl != nil {
		expectedBytes, fErr := fl.DeriveBRC29ReceiveScriptFast(req.SenderIdentityKey, req.DerivationPrefix, req.DerivationSuffix)
		if fErr != nil {
			return 0, fmt.Errorf("market: verify BRC-29 payment script: %w", fErr)
		}
		if !bytes.Equal(*out.LockingScript, expectedBytes) {
			return 0, errors.New("market: BRC-29 payment output locking script does not match derived seller key")
		}
		if out.Satoshis < sale.SaleOffer.Config.Price {
			return 0, fmt.Errorf("market: BRC-29 payment %d sats < required %d sats", out.Satoshis, sale.SaleOffer.Config.Price)
		}
		return out.Satoshis, nil
	}
	d := &bwallet.Derivation{
		SecurityLevel:   int(bwallet.PaymentProtocol.SecurityLevel),
		Protocol:        bwallet.PaymentProtocol.Protocol,
		KeyID:           bwallet.PaymentKeyID(req.DerivationPrefix, req.DerivationSuffix),
		CounterpartyHex: req.SenderIdentityKey,
		OwnerHex:        b.mem.Chain().IdentityPubHex(),
	}
	wantScript, dErr := b.mem.Chain().Signer().DerivedScript(ctx, d)
	if dErr != nil {
		return 0, fmt.Errorf("market: derive BRC-29 script: %w", dErr)
	}
	if !bytes.Equal(*out.LockingScript, *wantScript) {
		return 0, errors.New("market: payment output does not match BRC-29 derivation")
	}
	return out.Satoshis, nil
}
