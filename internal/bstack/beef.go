package bstack

import (
	"errors"
	"fmt"

	"github.com/bsv-blockchain/go-sdk/transaction"
	"github.com/lightwebinc/bcommon/guard"
)

// ParseCarrierBEEF parses a standard BEEF via bcommon/guard, optionally permitting
// bounded (<=64 KiB) inputless OP_FALSE OP_RETURN carrier transactions on non-live/offchain-ads paths.
func ParseCarrierBEEF(rawBEEF []byte, allowInputless bool) (*transaction.Beef, *transaction.Transaction, error) {
	beef, parsedTx, _, err := guard.ParseBEEF(rawBEEF, guard.DefaultBound)
	if err == nil && parsedTx != nil {
		return beef, parsedTx, nil
	}
	if allowInputless && errors.Is(err, guard.ErrBEEF) && len(rawBEEF) <= 64<<10 {
		if t0, ok := parseInputlessCarrierBEEF(rawBEEF); ok {
			return nil, t0, nil
		}
	}
	if err == nil {
		err = errors.New("bstack: empty BEEF transaction")
	}
	return nil, nil, fmt.Errorf("bstack: parse carrier BEEF: %w", err)
}

func parseInputlessCarrierBEEF(rawBEEF []byte) (*transaction.Transaction, bool) {
	t0, tErr := transaction.NewTransactionFromBEEF(rawBEEF)
	if tErr != nil || t0 == nil || len(t0.Inputs) != 0 || len(t0.Outputs) == 0 || len(t0.Outputs) > 16 {
		return nil, false
	}
	// Verify exact round-trip byte length so malformed trailing bytes cannot sneak past NewTransactionFromBEEF.
	if reencoded, aErr := t0.AtomicBEEF(false); aErr == nil && len(reencoded) == len(rawBEEF) {
		return t0, true
	}
	if reencoded, bErr := t0.BEEF(); bErr == nil && len(reencoded) == len(rawBEEF) {
		return t0, true
	}
	return nil, false
}
