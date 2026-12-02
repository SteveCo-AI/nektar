package wallet

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"strings"

	"github.com/bsv-blockchain/go-sdk/script"
	"github.com/bsv-blockchain/go-sdk/transaction"
	"github.com/bsv-blockchain/go-sdk/transaction/template/p2pkh"
	"github.com/lightwebinc/bcommon/guard"
)

type mintTxAlias = transaction.Transaction
type mintInputUnlockerAlias = transaction.UnlockingScriptTemplate

type sweepSession struct {
	args       SweepArgs
	recipHex   string
	staticLock *script.Script
	desc       string
	maxPerTx   int
}

// Sweep sweeps 100% of spendable funds across ALL spending baskets (default, reserve, fuel, and
// nektar funding) to a P2PKH address or BRC-100 identity public key (BRC-29 via bcommon/bwallet.Signer).
func (e *Engine) Sweep(ctx context.Context, args SweepArgs) (*SweepResult, error) {
	if (args.ToAddress == "" && args.ToIdentityKey == "") || (args.ToAddress != "" && args.ToIdentityKey != "") {
		return nil, fmt.Errorf("%w: specify exactly one of toAddress or toIdentityKey", ErrInvalidArgs)
	}
	maxPerTx := args.MaxPerTx
	if maxPerTx <= 0 {
		maxPerTx = DefaultSweepChunkInputs
	}

	recipHex, staticLock, err := e.resolveSweepDestination(args)
	if err != nil {
		return nil, err
	}

	bal, err := e.Balance(ctx)
	if err != nil {
		return nil, err
	}
	if !args.IncludeCarriers && !args.RevokeCarriers && (bal.SpendableCount == 0 || bal.SpendableSats == 0) {
		return nil, ErrInsufficient
	}
	if e.cfg.SpendGuardCheck != nil && !args.OverrideGuard {
		estFee := e.estimateFeeSats(ctx, bal.SpendableCount, 1)
		if err := e.cfg.SpendGuardCheck(estFee, bal.SpendableSats); err != nil {
			return nil, fmt.Errorf("%w: %w", ErrSpendRejected, err)
		}
	}
	if args.OverrideGuard {
		ctx = WithOverrideGuard(ctx)
	} else {
		ctx = withSweepAllExternalSpend(ctx)
	}

	desc := strings.TrimSpace(args.Description)
	if desc == "" {
		desc = "nektar wallet sweep"
	}
	sess := &sweepSession{
		args:       args,
		recipHex:   recipHex,
		staticLock: staticLock,
		desc:       desc,
		maxPerTx:   maxPerTx,
	}

	out := &SweepResult{}
	if recipHex != "" {
		out.SenderIdentityKey = e.IdentityPubHex()
	}

	allSpending := []string{BasketFuel, BasketReserve, BasketDefault, BasketFunding}
	if args.IncludeCarriers || args.RevokeCarriers {
		allSpending = append(allSpending, BasketCarriers)
	}
	minCarrierSats := uint64(21) // Skip net-negative 1-sat carrier slots unless RevokeCarriers kill-switch is explicit
	if args.RevokeCarriers {
		minCarrierSats = 1
	}
	for {
		batch, _, bErr := e.reserveBasketBatchFiltered(ctx, basketReserveReq{
			ref:            "sweep-" + randomActionRef()[4:],
			desc:           sess.desc,
			labels:         []string{"nektar", "sweep"},
			baskets:        allSpending,
			minCarrierSats: minCarrierSats,
			maxIn:          sess.maxPerTx,
		})
		if bErr != nil {
			return out, bErr
		}
		if len(batch) == 0 {
			break
		}
		if err := e.executeSweepChunk(ctx, sess, batch, out); err != nil {
			return out, err
		}
	}
	if len(out.TxIDs) == 0 {
		return nil, ErrInsufficient
	}
	return out, nil
}

func (e *Engine) resolveSweepDestination(args SweepArgs) (string, *script.Script, error) {
	if args.ToAddress != "" {
		addr, aErr := script.NewAddressFromString(strings.TrimSpace(args.ToAddress))
		if aErr != nil {
			return "", nil, fmt.Errorf("%w: invalid address %q: %w", ErrInvalidArgs, args.ToAddress, aErr)
		}
		staticLock, err := p2pkh.Lock(addr)
		if err != nil {
			return "", nil, err
		}
		return "", staticLock, nil
	}
	recipHex := strings.TrimSpace(args.ToIdentityKey)
	if _, err := guard.ParsePubKeyHex(recipHex); err != nil {
		return "", nil, fmt.Errorf("%w: invalid toIdentityKey: %w", ErrInvalidArgs, err)
	}
	return recipHex, nil, nil
}

func (e *Engine) makeSweepDestLock(ctx context.Context, sess *sweepSession) (*script.Script, string, string, error) {
	if sess.staticLock != nil {
		return sess.staticLock, "", "", nil
	}
	var preRaw, sufRaw [16]byte
	if _, err := rand.Read(preRaw[:]); err != nil {
		return nil, "", "", fmt.Errorf("wallet: crypto/rand failed: %w", err)
	}
	if _, err := rand.Read(sufRaw[:]); err != nil {
		return nil, "", "", fmt.Errorf("wallet: crypto/rand failed: %w", err)
	}
	preB64 := base64.StdEncoding.EncodeToString(preRaw[:])
	sufB64 := base64.StdEncoding.EncodeToString(sufRaw[:])
	ls, err := e.signer.PaymentDestination(ctx, sess.recipHex, preB64, sufB64)
	return ls, preB64, sufB64, err
}

func (e *Engine) executeSweepChunk(ctx context.Context, sess *sweepSession, batch []reservedBatchItem, out *SweepResult) error {
	txRowID := batch[0].reservedTxRowID
	rollback := func() { e.releaseTxReservation(ctx, txRowID) }

	rawIns := toReservedSlice(batch)
	if err := e.attachReservedParents(ctx, rawIns); err != nil {
		rollback()
		return err
	}

	destLock, preB64, sufB64, err := e.makeSweepDestLock(ctx, sess)
	if err != nil {
		rollback()
		return err
	}

	var pendingID int64
	if preB64 != "" {
		pendingID, err = e.SavePendingBRC29(ctx, PendingBRC29Record{
			Direction:        "sweep",
			WireURL:          sess.args.WireURL,
			CounterpartyPub:  sess.recipHex,
			DerivationPrefix: preB64,
			DerivationSuffix: sufB64,
			LockingScriptHex: hex.EncodeToString(*destLock),
		})
		if err != nil {
			rollback()
			return fmt.Errorf("wallet: journal pending BRC-29 sweep: %w", err)
		}
	}

	fees := e.activeFees(ctx)
	tx, finalOuts, feeSats, err := e.buildExactSingleOutputSweep(rawIns, destLock, "", KeyKindCustom, fees)
	if err != nil {
		if pendingID > 0 {
			if delErr := e.DeletePendingBRC29(ctx, pendingID); delErr != nil {
				e.logf("wallet: delete pending BRC29 %d: %v", pendingID, delErr)
			}
		}
		rollback()
		return err
	}
	if err := chronicleVerifyAllInputs(tx); err != nil {
		if pendingID > 0 {
			if delErr := e.DeletePendingBRC29(ctx, pendingID); delErr != nil {
				e.logf("wallet: delete pending BRC29 %d: %v", pendingID, delErr)
			}
		}
		rollback()
		return err
	}

	sweptSats := finalOuts[0].Satoshis
	txid := tx.TxID().String()
	beef, bErr := SafeAtomicBEEF(tx)
	if bErr != nil {
		if pendingID > 0 {
			if delErr := e.DeletePendingBRC29(ctx, pendingID); delErr != nil {
				e.logf("wallet: delete pending BRC29 %d: %v", pendingID, delErr)
			}
		}
		rollback()
		return bErr
	}

	if pendingID > 0 {
		_ = e.UpdatePendingBRC29Tx(ctx, pendingID, txid, 0, beef, sweptSats)
	}

	mp, height, sendErr := e.broadcastGuarded(ctx, tx, feeSats, sweptSats)
	if sendErr != nil {
		if errors.Is(sendErr, ErrSpendRejected) {
			if pendingID > 0 {
				if delErr := e.DeletePendingBRC29(ctx, pendingID); delErr != nil {
					e.logf("wallet: delete pending BRC29 %d: %v", pendingID, delErr)
				}
			}
			rollback()
			return sendErr
		}
		_ = e.commitActionTx(ctx, txRowID, tx, beef, rawIns, finalOuts, StatusSubmissionUnknown, feeSats, sweptSats, nil, 0)
		e.txCache.Put(txid, tx)
		return sendErr
	}

	st := StatusUnproven
	if mp != nil {
		st = StatusCompleted
		tx.MerklePath = mp
		beef, _ = SafeAtomicBEEF(tx)
	}
	if err := e.commitActionTx(ctx, txRowID, tx, beef, rawIns, finalOuts, st, feeSats, sweptSats, mp, height); err != nil {
		return err
	}
	e.txCache.Put(txid, tx)

	out.TxIDs = append(out.TxIDs, txid)
	out.SweptSats += sweptSats
	out.TotalFeeSats += feeSats
	out.InputsSwept += len(rawIns)
	out.BEEFs = append(out.BEEFs, beef)
	out.Txs = append(out.Txs, tx)
	out.OutputIndices = append(out.OutputIndices, 0)
	if preB64 != "" {
		if out.DerivationPrefix == "" {
			out.DerivationPrefix = preB64
			out.DerivationSuffix = sufB64
		}
		out.Remittances = append(out.Remittances, PaymentRemittance{
			TxID:              txid,
			OutputIndex:       0,
			DerivationPrefix:  preB64,
			DerivationSuffix:  sufB64,
			SenderIdentityKey: e.IdentityPubHex(),
		})
	}
	return nil
}
