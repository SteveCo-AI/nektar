package wallet

import (
	"context"
	"fmt"
	"sort"

	"github.com/bsv-blockchain/go-sdk/chainhash"
	"github.com/bsv-blockchain/go-sdk/transaction"
	sdkwallet "github.com/bsv-blockchain/go-sdk/wallet"
	"github.com/bsv-blockchain/go-wallet-toolbox/pkg/entity"
	"github.com/lightwebinc/bcommon/guard"
)

// -----------------------------------------------------------------------------
// Pool Reclaim & UTXO Consolidation
// -----------------------------------------------------------------------------

// reclaimPoolToDefault moves just enough spendable UTXOs from "reserve" (first) and "fuel" (second)
// into "default" so a single large action whose target exceeds both "fuel" and "default" individually
// (while still <= total wallet balance) succeeds cleanly.
func (e *Engine) reclaimPoolToDefault(ctx context.Context, neededTotal uint64) (int, error) {
	if !e.svc.hasBroadcaster() {
		return 0, nil
	}
	e.absorbMu.Lock()
	defer e.absorbMu.Unlock()

	bal, err := e.Balance(ctx)
	if err != nil {
		return 0, err
	}
	if bal.ReserveSats+bal.FuelSats == 0 {
		return 0, nil
	}
	var shortfall uint64
	if neededTotal > bal.DefaultSats {
		shortfall = neededTotal - bal.DefaultSats
	}
	if shortfall == 0 {
		shortfall = 1000
	}
	if bal.ReserveSats+bal.FuelSats < shortfall {
		return 0, nil
	}

	outs, err := e.listUnreservedSpendableOutputs(ctx)
	if err != nil {
		return 0, err
	}

	var reserveOuts, fuelOuts []*entity.Output
	for _, o := range outs {
		if o.BasketName == nil {
			continue
		}
		switch *o.BasketName {
		case BasketReserve:
			reserveOuts = append(reserveOuts, o)
		case BasketFuel:
			fuelOuts = append(fuelOuts, o)
		}
	}

	// Prefer reclaiming larger reserve chunks first, then fuel UTXOs only for the remaining shortfall.
	sort.Slice(reserveOuts, func(i, j int) bool { return reserveOuts[i].Satoshis > reserveOuts[j].Satoshis })
	sort.Slice(fuelOuts, func(i, j int) bool { return fuelOuts[i].Satoshis > fuelOuts[j].Satoshis })
	candidates := make([]*entity.Output, 0, len(reserveOuts)+len(fuelOuts))
	candidates = append(candidates, reserveOuts...)
	candidates = append(candidates, fuelOuts...)

	var picked []*entity.Output
	var pickedSum uint64
	target := shortfall + e.estimateFeeSats(ctx, 8, 2) + 500
	for _, o := range candidates {
		picked = append(picked, o)
		pickedSum += uint64(o.Satoshis)
		if pickedSum >= target || len(picked) >= 100 {
			break
		}
	}
	if len(picked) == 0 {
		return 0, nil
	}

	inputBeefBytes, inputs, _, err := e.buildExplicitOutputsBEEF(ctx, picked, "reclaim throughput pool UTXO to default", "reclaim")
	if err != nil {
		return 0, err
	}
	if _, err = e.moveOutputsToDefault(ctx, "reclaim throughput pool UTXOs into default basket", []string{"nektar", "reclaim"}, inputBeefBytes, inputs, picked); err != nil {
		return 0, err
	}
	return len(picked), nil
}

func (e *Engine) buildExplicitOutputsBEEF(
	ctx context.Context,
	outputs []*entity.Output,
	inputDesc string,
	errPrefix string,
) ([]byte, []sdkwallet.CreateActionInput, uint64, error) {
	combinedBeef := transaction.NewBeef()
	inputs := make([]sdkwallet.CreateActionInput, 0, len(outputs))
	seenTx := make(map[string]bool)
	var totalIn uint64
	for _, o := range outputs {
		id := *o.TxID
		if !seenTx[id] {
			if mErr := e.mergeTxIntoBeef(ctx, combinedBeef, id); mErr != nil {
				return nil, nil, 0, mErr
			}
			seenTx[id] = true
		}
		h, hErr := chainhash.NewHashFromHex(id)
		if hErr != nil {
			return nil, nil, 0, fmt.Errorf("wallet: %s invalid parent txid %q: %w", errPrefix, id, hErr)
		}
		totalIn += uint64(o.Satoshis)
		seqFinal := uint32(0xffffffff)
		inputs = append(inputs, sdkwallet.CreateActionInput{
			Outpoint:              transaction.Outpoint{Txid: *h, Index: o.Vout},
			InputDescription:      inputDesc,
			UnlockingScriptLength: 107,
			SequenceNumber:        &seqFinal,
		})
	}
	inputBeefBytes, err := combinedBeef.Bytes()
	if err != nil {
		return nil, nil, 0, err
	}
	return inputBeefBytes, inputs, totalIn, nil
}

func (e *Engine) moveOutputsToDefault(
	ctx context.Context,
	desc string,
	labels []string,
	inputBeefBytes []byte,
	inputs []sdkwallet.CreateActionInput,
	outputs []*entity.Output,
) (*sdkwallet.SignActionResult, error) {
	signAndProc := false
	acceptDelayed := false
	// Internal self-move into default basket: external spend is 0 (fee-only).
	return e.runExplicitSignAction(ctx, sdkwallet.CreateActionArgs{
		Description: desc,
		Labels:      labels,
		InputBEEF:   inputBeefBytes,
		Inputs:      inputs,
		Outputs:     nil,
		Options: &sdkwallet.CreateActionOptions{
			SignAndProcess:         &signAndProc,
			AcceptDelayedBroadcast: &acceptDelayed,
		},
	}, true, func(tx *transaction.Transaction) (map[uint32]sdkwallet.SignActionSpend, error) {
		return e.signEntityOutputs(tx, outputs)
	}, acceptDelayed, false)
}

func (e *Engine) signEntityOutputs(tx *transaction.Transaction, outputs []*entity.Output) (map[uint32]sdkwallet.SignActionSpend, error) {
	spends := make(map[uint32]sdkwallet.SignActionSpend, len(outputs))
	for idx, o := range outputs {
		vin := uint32(idx)
		unlocker, uErr := e.unlockerForEntity(o)
		if uErr != nil {
			return nil, uErr
		}
		us, sErr := unlocker.Sign(tx, vin)
		if sErr != nil {
			return nil, sErr
		}
		seqFinal := uint32(0xffffffff)
		spends[vin] = sdkwallet.SignActionSpend{UnlockingScript: *us, SequenceNumber: &seqFinal}
	}
	return spends, nil
}

// Consolidate merges fragmented small UTXOs (below args.BelowSats) into one clean output in targetBasket.
func (e *Engine) Consolidate(ctx context.Context, args ConsolidateArgs) (*ConsolidateResult, error) {
	_, _ = e.AbsorbFundingBasket(ctx)
	below, maxIn, targetBasket := normalizeConsolidateArgs(args)

	small, err := e.selectSmallConsolidationOutputs(ctx, below, maxIn)
	if err != nil {
		return nil, err
	}
	if len(small) < 2 {
		return &ConsolidateResult{TargetBasket: targetBasket}, nil
	}

	inputBeefBytes, inputs, totalIn, err := e.buildExplicitOutputsBEEF(ctx, small, "nektar consolidate small UTXO", "consolidate")
	if err != nil {
		return nil, err
	}
	estFee := e.estimateFeeSats(ctx, len(inputs), 1)
	if totalIn <= estFee+100 {
		return &ConsolidateResult{TargetBasket: targetBasket}, nil
	}

	// Consolidate cleanly into native BRC-29 "default" change basket (or shaped reserve via FanOutFuel).
	signed, err := e.moveOutputsToDefault(ctx, "nektar UTXO consolidation", []string{"nektar", "consolidate"}, inputBeefBytes, inputs, small)
	if err != nil {
		return nil, fmt.Errorf("wallet: consolidate: %w", err)
	}
	txid := signed.Txid.String()
	var feeSats, outSats uint64
	if len(signed.Tx) > 0 {
		if _, parsed, _, pErr := guard.ParseBEEF(signed.Tx, guard.DefaultBound); pErr == nil && parsed != nil {
			feeSats = ComputeTxFee(parsed)
			for _, o := range parsed.Outputs {
				outSats += o.Satoshis
			}
			e.txCache.Put(txid, parsed)
		}
	}
	return &ConsolidateResult{
		TxID:         txid,
		MergedCount:  len(small),
		OutputSats:   outSats,
		FeeSats:      feeSats,
		TargetBasket: BasketDefault,
	}, nil
}

func normalizeConsolidateArgs(args ConsolidateArgs) (uint64, int, string) {
	below := args.BelowSats
	if below == 0 {
		below = 10_000
	}
	maxIn := args.MaxInputs
	if maxIn <= 0 {
		maxIn = 100
	}
	targetBasket := args.TargetBasket
	if targetBasket == "" {
		targetBasket = BasketReserve
	}
	return below, maxIn, targetBasket
}

func (e *Engine) selectSmallConsolidationOutputs(ctx context.Context, below uint64, maxIn int) ([]*entity.Output, error) {
	outs, err := e.listUnreservedSpendableOutputs(ctx)
	if err != nil {
		return nil, err
	}
	var small []*entity.Output
	for _, o := range outs {
		bName := ""
		if o.BasketName != nil {
			bName = *o.BasketName
		}
		if bName != BasketDefault && bName != BasketFuel {
			continue
		}
		if uint64(o.Satoshis) <= below {
			small = append(small, o)
		}
	}
	if len(small) > maxIn {
		small = small[:maxIn]
	}
	return small, nil
}
