package hub

import (
	"bytes"
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/bsv-blockchain/go-sdk/chainhash"
	"github.com/bsv-blockchain/go-sdk/transaction"
	"github.com/lightwebinc/bcommon/chaintoken"
	"github.com/lightwebinc/bcommon/guard"
	"github.com/lightwebinc/bcommon/heldpay"
	"github.com/lightwebinc/bcommon/payee"
	"github.com/lightwebinc/bcommon/termsroute"

	"github.com/kryptokrates/nektar/internal/chain"
)

// ValidateStrictDER checks that sig is a strict low-S DER signature via stock bcommon/chaintoken.CheckDER.
func ValidateStrictDER(sig []byte) error {
	return chaintoken.CheckDER(sig)
}

// IsMinimalMerklePath reports whether mp is a minimal BRC-74 Merkle path for txid via stock bcommon/chaintoken.MinimalPath.
func IsMinimalMerklePath(mp *transaction.MerklePath, txid chainhash.Hash) bool {
	return chaintoken.MinimalPath(mp, txid)
}

type feeCollectOutcome struct {
	HTTPStatus int
	Code       string
	Error      string
	TxID       string
	PayerPub   string
	PaidSats   uint64
	Decision   string
}

type parsedFeePayment struct {
	pay      BRC105PaymentHeader
	rawBeef  []byte
	tx       *transaction.Transaction
	txid     string
	paidSats uint64
	inKeys   []string
	payerPub string
}

func (n *Node) parseAndVerifyFeePaymentHeader(ctx context.Context, action string, priceSats uint64, payHeader string) (*parsedFeePayment, *feeCollectOutcome) {
	payHeader = strings.TrimSpace(payHeader)
	if payHeader == "" {
		return nil, &feeCollectOutcome{
			HTTPStatus: http.StatusPaymentRequired,
			Code:       "ERR_PAYMENT_REQUIRED",
			Error:      fmt.Sprintf("payment of %d sats required for %s", priceSats, action),
		}
	}
	var pay BRC105PaymentHeader
	if err := json.Unmarshal([]byte(payHeader), &pay); err != nil {
		return nil, &feeCollectOutcome{
			HTTPStatus: http.StatusPaymentRequired,
			Code:       "ERR_PAYMENT_MALFORMED",
			Error:      "invalid X-BSV-Payment JSON header",
		}
	}
	if pay.BEEFHex == "" || pay.DerivationPrefix == "" || pay.DerivationSuffix == "" || pay.SenderIdentityKey == "" {
		return nil, &feeCollectOutcome{
			HTTPStatus: http.StatusPaymentRequired,
			Code:       "ERR_PAYMENT_INCOMPLETE",
			Error:      "X-BSV-Payment requires beefHex, derivationPrefix, derivationSuffix, and senderIdentityKey",
		}
	}
	if err := n.VerifyPrefix(pay.DerivationPrefix, action, priceSats, time.Now()); err != nil {
		return nil, &feeCollectOutcome{
			HTTPStatus: http.StatusPaymentRequired,
			Code:       "ERR_PAYMENT_PREFIX",
			Error:      err.Error(),
		}
	}
	rawBeef, err := hex.DecodeString(strings.TrimSpace(pay.BEEFHex))
	if err != nil || len(rawBeef) == 0 {
		return nil, &feeCollectOutcome{
			HTTPStatus: http.StatusPaymentRequired,
			Code:       "ERR_PAYMENT_MALFORMED",
			Error:      "invalid X-BSV-Payment beefHex",
		}
	}
	_, tx, txHash, err := guard.ParseBEEF(rawBeef, guard.DefaultBound)
	if err != nil || tx == nil || txHash == nil {
		return nil, &feeCollectOutcome{
			HTTPStatus: http.StatusPaymentRequired,
			Code:       "ERR_PAYMENT_MALFORMED",
			Error:      "unparseable X-BSV-Payment AtomicBEEF",
		}
	}
	txid := txHash.String()
	if pay.TxID != "" && !strings.EqualFold(strings.TrimSpace(pay.TxID), txid) {
		return nil, &feeCollectOutcome{
			HTTPStatus: http.StatusPaymentRequired,
			Code:       "ERR_PAYMENT_MALFORMED",
			Error:      "X-BSV-Payment txid does not match AtomicBEEF",
		}
	}
	if uint64(pay.OutputIndex) >= uint64(len(tx.Outputs)) {
		return nil, &feeCollectOutcome{
			HTTPStatus: http.StatusPaymentRequired,
			Code:       "ERR_PAYMENT_WRONG_SCRIPT",
			Error:      "X-BSV-Payment outputIndex out of range",
		}
	}
	wantScript, dErr := n.feeCollector.DeriveBRC29Script(ctx, pay.SenderIdentityKey, pay.DerivationPrefix, pay.DerivationSuffix)
	if dErr != nil || wantScript == nil {
		return nil, &feeCollectOutcome{
			HTTPStatus: http.StatusPaymentRequired,
			Code:       "ERR_PAYMENT_WRONG_SCRIPT",
			Error:      fmt.Sprintf("BRC-29 script derivation failed: %v", dErr),
		}
	}
	out := tx.Outputs[pay.OutputIndex]
	if out == nil || out.LockingScript == nil || !bytes.Equal(*out.LockingScript, *wantScript) {
		return nil, &feeCollectOutcome{
			HTTPStatus: http.StatusPaymentRequired,
			Code:       "ERR_PAYMENT_WRONG_SCRIPT",
			Error:      "payment output does not match derived BRC-29 locking script",
		}
	}
	if out.Satoshis < priceSats {
		return nil, &feeCollectOutcome{
			HTTPStatus: http.StatusPaymentRequired,
			Code:       "ERR_PAYMENT_INSUFFICIENT",
			Error:      fmt.Sprintf("insufficient payment (%d < %d sats)", out.Satoshis, priceSats),
		}
	}
	inKeys := termsroute.SpentOutpoints(tx)
	return &parsedFeePayment{
		pay:      pay,
		rawBeef:  rawBeef,
		tx:       tx,
		txid:     txid,
		paidSats: out.Satoshis,
		inKeys:   inKeys,
		payerPub: strings.ToLower(strings.TrimSpace(pay.SenderIdentityKey)),
	}, nil
}

func (n *Node) appendTermsRouteLedger(p *parsedFeePayment, class, decision, reason string) {
	if n == nil || n.payeeLedgerPath == "" || p == nil {
		return
	}
	line, err := termsroute.LedgerLine(&termsroute.Received{
		Txid:              p.txid,
		Beef:              p.rawBeef,
		OutputIndex:       p.pay.OutputIndex,
		Satoshis:          p.paidSats,
		DerivationPrefix:  p.pay.DerivationPrefix,
		DerivationSuffix:  p.pay.DerivationSuffix,
		SenderIdentityKey: p.pay.SenderIdentityKey,
		Class:             class,
		Inputs:            p.inKeys,
		Decision:          decision,
		Reason:            reason,
	}, time.Now().Unix(), termsroute.LayoutPayee)
	if err != nil {
		log.Printf("hub: termsroute.LedgerLine txid=%s: %v", p.txid, err)
		return
	}
	if err := os.MkdirAll(filepath.Dir(n.payeeLedgerPath), 0o700); err != nil {
		log.Printf("hub: mkdir ledger dir: %v", err)
		return
	}
	f, err := os.OpenFile(n.payeeLedgerPath, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		log.Printf("hub: open payee ledger %s: %v", n.payeeLedgerPath, err)
		return
	}
	_, _ = f.Write(line)
	_ = f.Close()
}

func (n *Node) recordHeldFeePayment(ctx context.Context, p *parsedFeePayment, action, kind, reason string) feeCollectOutcome {
	if cErr := n.store.ClaimFeePaymentAtomicCtx(ctx, p.txid, p.inKeys, action, p.payerPub, p.paidSats, "held"); cErr != nil {
		return mapClaimErr(cErr, p.txid)
	}
	if lErr := n.store.RecordFeeLedgerCtx(ctx, FeeLedgerEntry{
		TxID:     p.txid,
		Action:   action,
		Kind:     kind,
		PayerPub: p.payerPub,
		Sats:     p.paidSats,
		Decision: "hold",
		Status:   "held",
	}); lErr != nil {
		log.Printf("hub: RecordFeeLedger (held) failed txid=%s: %v", p.txid, lErr)
		return feeCollectOutcome{
			HTTPStatus: http.StatusInternalServerError,
			Code:       "ERR_FEE_LEDGER_PERSIST",
			Error:      fmt.Sprintf("record held fee ledger failed: %v", lErr),
			TxID:       p.txid,
		}
	}
	n.appendTermsRouteLedger(p, kind, "hold", reason)
	return feeCollectOutcome{
		HTTPStatus: http.StatusAccepted,
		Code:       heldpay.Code,
		Error:      reason,
		TxID:       p.txid,
		PayerPub:   p.payerPub,
		PaidSats:   p.paidSats,
		Decision:   "hold",
	}
}

func (n *Node) evaluateFeeHoldReason(ctx context.Context, payerPub string, paidSats uint64) (string, *feeCollectOutcome) {
	if n.feeExposure != nil {
		if why, ok := n.feeExposure.Flagged(payerPub); ok {
			return "payer flagged for prior unsettleable payment: " + why, nil
		}
	}
	flagged, flagReason, flagErr := n.store.IsPayerFlaggedCtx(ctx, payerPub)
	if flagErr != nil {
		return "", &feeCollectOutcome{
			HTTPStatus: http.StatusServiceUnavailable,
			Code:       "ERR_HUB_STORE_UNAVAILABLE",
			Error:      fmt.Sprintf("payer risk lookup failed: %v", flagErr),
		}
	}
	payerExp, totalExp, expErr := n.store.UnminedFastExposureCtx(ctx, payerPub, int64(n.fees.AcceptWindow.Seconds()))
	if expErr != nil {
		return "", &feeCollectOutcome{
			HTTPStatus: http.StatusServiceUnavailable,
			Code:       "ERR_HUB_STORE_UNAVAILABLE",
			Error:      fmt.Sprintf("unmined exposure lookup failed: %v", expErr),
		}
	}
	if n.feeExposure != nil {
		memPayer, memTotal := n.feeExposure.Unmined(payerPub, n.fees.AcceptWindow)
		if memPayer > payerExp {
			payerExp = memPayer
		}
		if memTotal > totalExp {
			totalExp = memTotal
		}
	}
	switch {
	case flagged:
		return "payer flagged for prior unsettleable payment: " + flagReason, nil
	case paidSats > n.fees.AcceptThresholdSats:
		return fmt.Sprintf("payment %d sats exceeds fast accept threshold %d sats", paidSats, n.fees.AcceptThresholdSats), nil
	case payerExp+paidSats > n.fees.AcceptPayerLimitSats:
		return fmt.Sprintf("payer unmined exposure %d+%d exceeds limit %d sats", payerExp, paidSats, n.fees.AcceptPayerLimitSats), nil
	case totalExp+paidSats > n.fees.AcceptTotalLimitSats:
		return fmt.Sprintf("hub total unmined exposure %d+%d exceeds limit %d sats", totalExp, paidSats, n.fees.AcceptTotalLimitSats), nil
	default:
		return "", nil
	}
}

func (n *Node) verifyFeePaymentSPV(ctx context.Context, p *parsedFeePayment, action, kind string, priceSats uint64, holdReason string) (settled bool, blockHeight uint32, early *feeCollectOutcome) {
	if n.feeCollector.Network() == "memory" {
		if p.tx.MerklePath != nil {
			return true, p.tx.MerklePath.BlockHeight, nil
		}
		if holdReason != "" {
			out := n.recordHeldFeePayment(ctx, p, action, kind, holdReason)
			return false, 0, &out
		}
		return false, 0, nil
	}
	allowZeroConf := holdReason == ""
	ver, vErr := n.feeCollector.VerifyPaymentBEEF(ctx, p.rawBeef, chain.PaymentVerifyOpts{
		ExpectedAmountSats:       priceSats,
		ZeroConfMaxSats:          n.fees.AcceptThresholdSats,
		ZeroConfMaxAggregateSats: n.fees.AcceptTotalLimitSats,
		SettleDepth:              n.feeCollector.SettleDepth(),
		AllowZeroConf:            allowZeroConf,
		ConflictWatch:            n.feeCollector.ZeroConfWatch(),
		TrackOnZeroConf:          allowZeroConf,
	})
	if vErr != nil {
		return false, 0, n.mapFeeSPVError(ctx, p, vErr)
	}
	if ver.NeedsConfirmation {
		reason := holdReason
		if reason == "" {
			reason = ver.EscalationReason
		}
		out := n.recordHeldFeePayment(ctx, p, action, kind, reason)
		return false, 0, &out
	}
	return ver.SettledAtDepth, ver.BlockHeight, nil
}

func (n *Node) mapFeeSPVError(ctx context.Context, p *parsedFeePayment, vErr error) *feeCollectOutcome {
	if errors.Is(vErr, chain.ErrTrackerUnavailable) {
		return &feeCollectOutcome{
			HTTPStatus: http.StatusServiceUnavailable,
			Code:       "ERR_TRACKER_UNAVAILABLE",
			Error:      vErr.Error(),
		}
	}
	if errors.Is(vErr, chain.ErrConflictDetected) {
		if n.feeExposure != nil {
			n.feeExposure.Flag(p.payerPub, vErr.Error())
		}
		if fErr := n.store.FlagPayerCtx(ctx, p.payerPub, p.txid, vErr.Error()); fErr != nil {
			log.Printf("hub: FlagPayer failed payer=%s txid=%s: %v", p.payerPub, p.txid, fErr)
		}
		return &feeCollectOutcome{
			HTTPStatus: http.StatusConflict,
			Code:       "ERR_PAYMENT_CONFLICT",
			Error:      vErr.Error(),
			TxID:       p.txid,
		}
	}
	return &feeCollectOutcome{
		HTTPStatus: http.StatusPaymentRequired,
		Code:       "ERR_PAYMENT_SPV_FAILED",
		Error:      vErr.Error(),
	}
}

// verifyAndCollectFee enforces BRC-105 payment verification, Lightweb acceptance limits,
// replay/conflict protection, and wallet internalization for any priced Hub action.
func (n *Node) verifyAndCollectFee(ctx context.Context, action, kind string, priceSats uint64, payHeader string) feeCollectOutcome {
	if priceSats == 0 {
		return feeCollectOutcome{HTTPStatus: http.StatusOK}
	}
	if n.feeCollector == nil {
		return feeCollectOutcome{
			HTTPStatus: http.StatusServiceUnavailable,
			Code:       "ERR_HUB_FEE_UNCONFIGURED",
			Error:      "hub priced action requires a configured FeeCollector wallet",
		}
	}
	p, early := n.parseAndVerifyFeePaymentHeader(ctx, action, priceSats, payHeader)
	if early != nil {
		return *early
	}

	// Serialize exposure check + claim + ledger recording so concurrent 0-conf payments cannot bypass AcceptPayerLimitSats / AcceptTotalLimitSats.
	n.feeCollectMu.Lock()
	defer n.feeCollectMu.Unlock()

	holdReason, early := n.evaluateFeeHoldReason(ctx, p.payerPub, p.paidSats)
	if early != nil {
		return *early
	}

	settled, blockHeight, early := n.verifyFeePaymentSPV(ctx, p, action, kind, priceSats, holdReason)
	if early != nil {
		return *early
	}

	// Fast in-memory replay/conflict gate via stock bcommon/payee.Claims before hitting SQLite.
	if n.feeClaims != nil {
		switch n.feeClaims.Refusal(p.txid, p.inKeys) {
		case payee.Replayed:
			return mapClaimErr(ErrFeePaymentReplayed, p.txid)
		case payee.Conflict:
			return mapClaimErr(ErrFeePaymentConflict, p.txid)
		}
	}

	// Atomic anti-replay & anti-conflict claim BEFORE internalizing or admitting.
	if cErr := n.store.ClaimFeePaymentAtomicCtx(ctx, p.txid, p.inKeys, action, p.payerPub, p.paidSats, "claimed"); cErr != nil {
		return mapClaimErr(cErr, p.txid)
	}

	// Internalize directly into the Hub's wallet (exempt from Hub outgoing SpendGuard!).
	if _, iErr := n.feeCollector.InternalizeBRC29(ctx, p.rawBeef, p.pay.OutputIndex, p.pay.DerivationPrefix, p.pay.DerivationSuffix, p.pay.SenderIdentityKey, "hub fee "+action, []string{"nektar", "hub-fee", action}); iErr != nil {
		if rErr := n.store.ReleaseFeeClaimCtx(ctx, p.txid); rErr != nil {
			log.Printf("hub: ReleaseFeeClaim failed txid=%s: %v", p.txid, rErr)
		}
		return feeCollectOutcome{
			HTTPStatus: http.StatusPaymentRequired,
			Code:       "ERR_PAYMENT_INTERNALIZE",
			Error:      fmt.Sprintf("internalize hub fee failed: %v", iErr),
		}
	}
	if n.feeClaims != nil {
		n.feeClaims.Take(p.txid, p.inKeys)
	}
	if !settled && n.feeExposure != nil {
		n.feeExposure.Charge(p.payerPub, p.txid, p.paidSats, time.Now())
	}

	decision := "fast"
	status := "unmined"
	if settled {
		decision = "mined"
		status = "mined"
	}
	if lErr := n.store.RecordFeeLedgerCtx(ctx, FeeLedgerEntry{
		TxID:        p.txid,
		Action:      action,
		Kind:        kind,
		PayerPub:    p.payerPub,
		Sats:        p.paidSats,
		Decision:    decision,
		Status:      status,
		BlockHeight: blockHeight,
	}); lErr != nil {
		log.Printf("hub: CRITICAL RecordFeeLedger failed after InternalizeBRC29 txid=%s: %v", p.txid, lErr)
	}
	n.payeeBook.AddSettled(p.txid)
	n.appendTermsRouteLedger(p, kind, decision, "")
	return feeCollectOutcome{
		HTTPStatus: http.StatusOK,
		TxID:       p.txid,
		PayerPub:   p.payerPub,
		PaidSats:   p.paidSats,
		Decision:   decision,
	}
}

func mapClaimErr(err error, txid string) feeCollectOutcome {
	if errors.Is(err, ErrFeePaymentConflict) {
		return feeCollectOutcome{
			HTTPStatus: http.StatusConflict,
			Code:       "ERR_PAYMENT_CONFLICT",
			Error:      err.Error(),
			TxID:       txid,
		}
	}
	if errors.Is(err, ErrFeePaymentReplayed) {
		return feeCollectOutcome{
			HTTPStatus: http.StatusConflict,
			Code:       "ERR_PAYMENT_REPLAYED",
			Error:      err.Error(),
			TxID:       txid,
		}
	}
	return feeCollectOutcome{
		HTTPStatus: http.StatusServiceUnavailable,
		Code:       "ERR_HUB_STORE_UNAVAILABLE",
		Error:      err.Error(),
		TxID:       txid,
	}
}
