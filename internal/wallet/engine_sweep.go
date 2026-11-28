package wallet

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"strings"

	"github.com/bsv-blockchain/go-sdk/chainhash"
	ec "github.com/bsv-blockchain/go-sdk/primitives/ec"
	"github.com/bsv-blockchain/go-sdk/script"
	"github.com/bsv-blockchain/go-sdk/transaction"
	"github.com/bsv-blockchain/go-sdk/transaction/template/p2pkh"
	sdkwallet "github.com/bsv-blockchain/go-sdk/wallet"
	"github.com/bsv-blockchain/go-wallet-toolbox/pkg/brc29"
	"github.com/bsv-blockchain/go-wallet-toolbox/pkg/entity"
	"github.com/bsv-blockchain/go-wallet-toolbox/pkg/wdk/primitives"
	"github.com/lightwebinc/bcommon/guard"
)

// -----------------------------------------------------------------------------
// High-Level Transfer Operators: Sweep
// -----------------------------------------------------------------------------

type sweepChunkOutcome struct {
	txid       string
	beef       []byte
	parsed     *transaction.Transaction
	sweptSats  uint64
	feeSats    uint64
	inputsUsed int
}

type sweepSession struct {
	args       SweepArgs
	recipPub   *ec.PublicKey
	staticLock *script.Script
	desc       string
	maxPerTx   int
}

// Sweep sweeps 100% of spendable funds across ALL spending baskets (default, reserve, fuel, and
// nektar funding) to a P2PKH address or BRC-100 identity public key (BRC-29) via go-wallet-toolbox.
func (e *Engine) Sweep(ctx context.Context, args SweepArgs) (*SweepResult, error) {
	if (args.ToAddress == "" && args.ToIdentityKey == "") || (args.ToAddress != "" && args.ToIdentityKey != "") {
		return nil, fmt.Errorf("%w: specify exactly one of toAddress or toIdentityKey", ErrInvalidArgs)
	}
	maxPerTx := args.MaxPerTx
	if maxPerTx <= 0 {
		maxPerTx = DefaultSweepChunkInputs
	}

	defaultCount, explicit, totalAvail, err := e.collectSweepCandidates(ctx)
	if err != nil {
		return nil, err
	}
	if defaultCount == 0 && len(explicit) == 0 {
		return nil, ErrInsufficient
	}
	if e.cfg.SpendGuardCheck != nil && !args.OverrideGuard {
		estFee := e.estimateFeeSats(ctx, defaultCount+len(explicit), 1)
		if err := e.cfg.SpendGuardCheck(estFee, totalAvail); err != nil {
			return nil, fmt.Errorf("%w: %w", ErrSpendRejected, err)
		}
	}
	if args.OverrideGuard {
		ctx = WithOverrideGuard(ctx)
	} else {
		ctx = withSweepAllExternalSpend(ctx)
	}

	recipPub, staticLock, err := e.resolveSweepDestination(args)
	if err != nil {
		return nil, err
	}
	sess := &sweepSession{
		args:       args,
		recipPub:   recipPub,
		staticLock: staticLock,
		desc:       ensureDesc(args.Description, "nektar wallet sweep"),
		maxPerTx:   maxPerTx,
	}
	out := &SweepResult{}
	if recipPub != nil {
		out.SenderIdentityKey = e.IdentityPubHex()
	}

	// Step 1: Sweep all explicit non-default outputs (fuel, reserve, nektar funding) in chunks!
	// On the final chunk, if defaultCount > 0 and chunk + defaultCount <= maxPerTx, we include
	// SweepMaxSatoshis so go-wallet-toolbox sweeps "default" into the exact same single tx!
	defaultSwept, err := e.sweepExplicitChunks(ctx, sess, explicit, defaultCount, out)
	if err != nil {
		return out, err
	}

	// Step 2: Sweep remaining "default" basket via go-wallet-toolbox's native SweepMaxSatoshis!
	if defaultCount > 0 && !defaultSwept {
		if err := e.sweepDefaultBasket(ctx, sess, out); err != nil {
			return out, err
		}
	}
	return out, nil
}

func (e *Engine) collectSweepCandidates(ctx context.Context) (int, []*entity.Output, uint64, error) {
	allOuts, err := e.listUnreservedSpendableOutputs(ctx)
	if err != nil {
		return 0, nil, 0, err
	}
	var defaultCount int
	var explicit []*entity.Output
	var totalAvail uint64
	for _, o := range allOuts {
		bName := ""
		if o.BasketName != nil {
			bName = *o.BasketName
		}
		if !IsSpendingBasket(bName) {
			continue
		}
		totalAvail += uint64(o.Satoshis)
		if bName == BasketDefault {
			defaultCount++
		} else {
			explicit = append(explicit, o)
		}
	}
	return defaultCount, explicit, totalAvail, nil
}

func (e *Engine) resolveSweepDestination(args SweepArgs) (*ec.PublicKey, *script.Script, error) {
	if args.ToAddress != "" {
		addr, aErr := script.NewAddressFromString(strings.TrimSpace(args.ToAddress))
		if aErr != nil {
			return nil, nil, fmt.Errorf("%w: invalid address %q: %w", ErrInvalidArgs, args.ToAddress, aErr)
		}
		staticLock, err := p2pkh.Lock(addr)
		if err != nil {
			return nil, nil, err
		}
		return nil, staticLock, nil
	}
	recipPub, err := guard.ParsePubKeyHex(strings.TrimSpace(args.ToIdentityKey))
	if err != nil {
		return nil, nil, fmt.Errorf("%w: invalid toIdentityKey: %w", ErrInvalidArgs, err)
	}
	return recipPub, nil, nil
}

func (e *Engine) makeSweepDestLock(sess *sweepSession) (*script.Script, string, string, error) {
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
	keyID := brc29.KeyID{
		DerivationPrefix: preB64,
		DerivationSuffix: sufB64,
	}
	var (
		ls  *script.Script
		err error
	)
	if !e.cfg.Mainnet {
		ls, err = brc29.LockForCounterparty(e.rootKey, keyID, sess.recipPub, brc29.WithTestNet())
	} else {
		ls, err = brc29.LockForCounterparty(e.rootKey, keyID, sess.recipPub)
	}
	return ls, preB64, sufB64, err
}

func (e *Engine) journalPendingSweep(ctx context.Context, sess *sweepSession, lockScript *script.Script, preB64, sufB64 string) (int64, error) {
	if preB64 == "" {
		return 0, nil
	}
	pendingID, err := e.SavePendingBRC29(ctx, PendingBRC29Record{
		Direction:        "sweep",
		WireURL:          sess.args.WireURL,
		CounterpartyPub:  strings.TrimSpace(sess.args.ToIdentityKey),
		DerivationPrefix: preB64,
		DerivationSuffix: sufB64,
		LockingScriptHex: hex.EncodeToString(*lockScript),
	})
	if err != nil {
		return 0, fmt.Errorf("wallet: journal pending BRC-29 sweep: %w", err)
	}
	return pendingID, nil
}

func (e *Engine) cleanupPendingSweepOnErr(ctx context.Context, pendingID int64, err error) {
	if pendingID > 0 && isDefinitePreBroadcastSweepErr(err) {
		if dErr := e.DeletePendingBRC29(ctx, pendingID); dErr != nil {
			e.logf("wallet: sweep delete pending BRC-29 %d: %v", pendingID, dErr)
		}
	}
}

func (e *Engine) sweepExplicitChunks(ctx context.Context, sess *sweepSession, explicit []*entity.Output, defaultCount int, out *SweepResult) (bool, error) {
	defaultSwept := false
	for start := 0; start < len(explicit); start += sess.maxPerTx {
		if start > 0 && !sess.args.OverrideGuard && e.fuel != nil {
			if err := e.fuel.waitSpendGuardInterval(ctx); err != nil {
				return defaultSwept, err
			}
		}
		end := min(start+sess.maxPerTx, len(explicit))
		chunk := explicit[start:end]
		includeDefault := end == len(explicit) && defaultCount > 0 && len(chunk)+defaultCount <= sess.maxPerTx

		lockScript, preB64, sufB64, err := e.makeSweepDestLock(sess)
		if err != nil {
			return defaultSwept, err
		}
		pendingID, err := e.journalPendingSweep(ctx, sess, lockScript, preB64, sufB64)
		if err != nil {
			return defaultSwept, err
		}
		res, sErr := e.sweepExplicitChunkWithRetry(ctx, chunk, includeDefault, lockScript, sess.desc)
		if sErr != nil {
			e.cleanupPendingSweepOnErr(ctx, pendingID, sErr)
			return defaultSwept, sErr
		}
		if includeDefault {
			defaultSwept = true
		}
		e.appendSweepChunkResult(out, res, lockScript, preB64, sufB64)
		e.updatePendingSweepTx(ctx, pendingID, out, res)
	}
	return defaultSwept, nil
}

func (e *Engine) sweepExplicitChunkWithRetry(ctx context.Context, chunk []*entity.Output, includeDefault bool, lockScript *script.Script, desc string) (*sweepChunkOutcome, error) {
	res, err := e.sweepExplicitChunk(ctx, chunk, includeDefault, lockScript, desc)
	if err == nil || len(chunk) <= 1 {
		return res, err
	}
	if healthy, pruned := e.filterVerifiedUnspentOutputs(ctx, chunk); pruned > 0 && len(healthy) > 0 {
		return e.sweepExplicitChunk(ctx, healthy, includeDefault, lockScript, desc)
	}
	return res, err
}

func (e *Engine) sweepDefaultBasket(ctx context.Context, sess *sweepSession, out *SweepResult) error {
	if len(out.TxIDs) > 0 && !sess.args.OverrideGuard && e.fuel != nil {
		if err := e.fuel.waitSpendGuardInterval(ctx); err != nil {
			return err
		}
	}
	lockScript, preB64, sufB64, err := e.makeSweepDestLock(sess)
	if err != nil {
		return err
	}
	pendingID, err := e.journalPendingSweep(ctx, sess, lockScript, preB64, sufB64)
	if err != nil {
		return err
	}
	acceptDelayed := false
	randomize := false
	caRes, cErr := e.callTBCreateAction(ctx, sdkwallet.CreateActionArgs{
		Description: sess.desc,
		Labels:      []string{"nektar", "sweep"},
		Outputs: []sdkwallet.CreateActionOutput{{
			LockingScript:     *lockScript,
			Satoshis:          primitives.SweepMaxSatoshis,
			OutputDescription: sess.desc,
		}},
		Options: &sdkwallet.CreateActionOptions{
			AcceptDelayedBroadcast: &acceptDelayed,
			RandomizeOutputs:       &randomize,
		},
	}, e.cfg.Originator)
	if cErr != nil {
		e.cleanupPendingSweepOnErr(ctx, pendingID, cErr)
		return fmt.Errorf("wallet: sweep default basket: %w", cErr)
	}
	res := e.summarizeSweepOutcome(ctx, caRes.Txid.String(), caRes.Tx, lockScript)
	e.appendSweepChunkResult(out, res, lockScript, preB64, sufB64)
	e.updatePendingSweepTx(ctx, pendingID, out, res)
	return nil
}

func (e *Engine) updatePendingSweepTx(ctx context.Context, pendingID int64, out *SweepResult, res *sweepChunkOutcome) {
	if pendingID <= 0 {
		return
	}
	outIdx := out.OutputIndices[len(out.OutputIndices)-1]
	if uErr := e.UpdatePendingBRC29Tx(ctx, pendingID, res.txid, outIdx, res.beef, res.sweptSats); uErr != nil {
		e.logf("wallet: sweep update pending BRC-29 %d (%s): %v", pendingID, res.txid, uErr)
	}
}

func (e *Engine) summarizeSweepOutcome(ctx context.Context, txid string, beef []byte, destLock *script.Script) *sweepChunkOutcome {
	var parsed *transaction.Transaction
	if len(beef) > 0 {
		_, parsed, _, _ = guard.ParseBEEF(beef, guard.DefaultBound)
	}
	if parsed == nil {
		parsed, _ = e.LoadParsedTx(ctx, txid)
	}
	out := &sweepChunkOutcome{
		txid:   txid,
		beef:   beef,
		parsed: parsed,
	}
	if parsed != nil {
		out.inputsUsed = len(parsed.Inputs)
		out.feeSats = ComputeTxFee(parsed)
		for _, o := range parsed.Outputs {
			if o.LockingScript != nil && string(*o.LockingScript) == string(*destLock) {
				out.sweptSats += o.Satoshis
			}
		}
		e.txCache.Put(txid, parsed)
	}
	return out
}

func isDefinitePreBroadcastSweepErr(err error) bool {
	return errors.Is(err, ErrSpendRejected) || errors.Is(err, ErrInsufficient) || errors.Is(err, ErrInvalidArgs) || errors.Is(err, ErrDepthExceeded)
}

func (e *Engine) sweepExplicitChunk(ctx context.Context, chunk []*entity.Output, includeDefault bool, destLock *script.Script, desc string) (*sweepChunkOutcome, error) {
	combinedBeef := transaction.NewBeef()
	inputs := make([]sdkwallet.CreateActionInput, 0, len(chunk))
	seenTx := make(map[string]bool)
	var chunkSum uint64

	for _, o := range chunk {
		id := *o.TxID
		if !seenTx[id] {
			if mErr := e.mergeTxIntoBeef(ctx, combinedBeef, id); mErr != nil {
				return nil, fmt.Errorf("wallet: sweep load parent %s: %w", id, mErr)
			}
			seenTx[id] = true
		}
		h, hErr := chainhash.NewHashFromHex(id)
		if hErr != nil {
			return nil, hErr
		}
		chunkSum += uint64(o.Satoshis)
		seqFinal := uint32(0xffffffff)
		inputs = append(inputs, sdkwallet.CreateActionInput{
			Outpoint:              transaction.Outpoint{Txid: *h, Index: o.Vout},
			InputDescription:      "nektar sweep input",
			UnlockingScriptLength: 107,
			SequenceNumber:        &seqFinal,
		})
	}
	inputBeefBytes, err := combinedBeef.Bytes()
	if err != nil {
		return nil, err
	}

	outSats := uint64(primitives.SweepMaxSatoshis)
	if !includeDefault {
		// Compute exact fee for this pure explicit-input chunk so zero funds are drawn from "default".
		estFee := e.estimateFeeSats(ctx, len(inputs), 1)
		if chunkSum <= estFee {
			return nil, ErrInsufficient
		}
		outSats = chunkSum - estFee
	}

	signAndProc := false
	acceptDelayed := false
	randomize := false
	signed, err := e.runExplicitSignAction(ctx, sdkwallet.CreateActionArgs{
		Description: desc,
		Labels:      []string{"nektar", "sweep"},
		InputBEEF:   inputBeefBytes,
		Inputs:      inputs,
		Outputs: []sdkwallet.CreateActionOutput{{
			LockingScript:     *destLock,
			Satoshis:          outSats,
			OutputDescription: desc,
		}},
		Options: &sdkwallet.CreateActionOptions{
			SignAndProcess:         &signAndProc,
			AcceptDelayedBroadcast: &acceptDelayed,
			RandomizeOutputs:       &randomize,
		},
	}, false, func(tx *transaction.Transaction) (map[uint32]sdkwallet.SignActionSpend, error) {
		return e.signEntityOutputs(tx, chunk)
	}, acceptDelayed, true)
	if err != nil {
		return nil, fmt.Errorf("wallet: sweep explicit chunk: %w", err)
	}
	return e.summarizeSweepOutcome(ctx, signed.Txid.String(), signed.Tx, destLock), nil
}

func (e *Engine) appendSweepChunkResult(out *SweepResult, res *sweepChunkOutcome, destLock *script.Script, preB64, sufB64 string) {
	outIdx := uint32(0)
	if res.parsed != nil {
		for i, o := range res.parsed.Outputs {
			if o.LockingScript != nil && string(*o.LockingScript) == string(*destLock) {
				outIdx = uint32(i)
				break
			}
		}
	}
	out.TxIDs = append(out.TxIDs, res.txid)
	out.SweptSats += res.sweptSats
	out.TotalFeeSats += res.feeSats
	out.InputsSwept += res.inputsUsed
	out.BEEFs = append(out.BEEFs, res.beef)
	out.Txs = append(out.Txs, res.parsed)
	out.OutputIndices = append(out.OutputIndices, outIdx)
	if preB64 != "" {
		if out.DerivationPrefix == "" {
			out.DerivationPrefix = preB64
			out.DerivationSuffix = sufB64
		}
		out.Remittances = append(out.Remittances, PaymentRemittance{
			TxID:              res.txid,
			OutputIndex:       outIdx,
			DerivationPrefix:  preB64,
			DerivationSuffix:  sufB64,
			SenderIdentityKey: e.IdentityPubHex(),
		})
	}
}
