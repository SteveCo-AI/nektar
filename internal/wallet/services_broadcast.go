package wallet

import (
	"context"
	"errors"
	"fmt"
	"net"
	"strings"
	"time"

	"github.com/bsv-blockchain/go-sdk/transaction"
	"github.com/bsv-blockchain/go-wallet-toolbox/pkg/wdk"
)

var (
	incomingRelaySem     = make(chan struct{}, 64)
	outgoingBroadcastSem = make(chan struct{}, 128)
)

func (s *bcommonServices) PostFromBEEF(ctx context.Context, beef *transaction.Beef, txids []string) (wdk.PostFromBeefResult, error) {
	if !s.hasBroadcaster() {
		return nil, ErrNoSettler
	}
	name := "bsv-broadcaster"
	if s.cfg.Broadcaster != nil {
		name = s.cfg.Broadcaster.Name()
	} else if s.cfg.Broadcast != nil {
		name = "testchain"
	}

	posted := &wdk.PostedBEEF{
		TxIDResults: make([]wdk.PostedTxID, 0, len(txids)),
	}
	var firstErr error
	loader := s.dbLoader(ctx)
	for _, id := range txids {
		item, abortErr, itemErr := s.postOneTxFromBEEF(ctx, beef, loader, id, len(posted.TxIDResults) > 0)
		if abortErr != nil {
			return nil, abortErr
		}
		if itemErr != nil && firstErr == nil {
			firstErr = itemErr
		}
		posted.TxIDResults = append(posted.TxIDResults, item)
	}

	return wdk.PostFromBeefResult{
		{
			Name:             name,
			PostedBEEFResult: posted,
			Error:            firstErr,
		},
	}, nil
}

func (s *bcommonServices) postOneTxFromBEEF(
	ctx context.Context,
	beef *transaction.Beef,
	loader func(string) *transaction.Transaction,
	id string,
	hasPrior bool,
) (wdk.PostedTxID, error, error) {
	tx := findAndHydrateTx(beef, id, s.txCache, loader, s.maxDepth())
	if tx == nil {
		err := fmt.Errorf("wallet services: tx %s missing from BEEF", id)
		return wdk.PostedTxID{TxID: id, Result: wdk.PostedTxIDResultError, Error: err}, nil, err
	}

	// Exempt verified incoming non-outgoing transactions from the receiver's SpendGuard so
	// go-wallet-toolbox BackgroundBroadcast never charges the buyer's change against the seller.
	incoming := isIncomingInternalize(ctx) || (s.isIncomingTx != nil && s.isIncomingTx(id))
	if err := s.enforceOutgoingSpendGuard(ctx, id, tx, incoming); err != nil {
		if hasPrior {
			return wdk.PostedTxID{TxID: id, Result: wdk.PostedTxIDResultError, Error: err}, nil, err
		}
		return wdk.PostedTxID{}, err, nil
	}

	// When internalizing an already-SPV-verified incoming BRC-29 payment on a live network,
	// relay asynchronously in the background so Seller's HTTP HandlePurchase response returns
	// the BRC-369 content key in <20ms instead of blocking on an extra 200ms ARC HTTP RTT!
	if incoming && s.cfg.Broadcast == nil && s.cfg.Broadcaster != nil {
		s.relayIncomingAsync(ctx, id, tx)
		return wdk.PostedTxID{TxID: id, Result: wdk.PostedTxIDResultSuccess}, nil, nil
	}

	// Zero-conf P2P fast path: SpendGuard has ALREADY enforced and recorded the spend synchronously
	// above, and the caller persisted the signed AtomicBEEF + obligations before Broadcast.
	if !incoming && isAsyncBroadcast(ctx) && s.cfg.Broadcast == nil && s.cfg.Broadcaster != nil {
		s.broadcastOutgoingAsync(ctx, id, tx)
		return wdk.PostedTxID{TxID: id, Result: wdk.PostedTxIDResultSuccess}, nil, nil
	}

	return s.broadcastSyncFromBEEF(ctx, id, tx, hasPrior)
}

func (s *bcommonServices) enforceOutgoingSpendGuard(ctx context.Context, id string, tx *transaction.Transaction, incoming bool) error {
	if incoming || s.cfg.SpendGuard == nil || isOverrideGuard(ctx) {
		return nil
	}
	feeSats := ComputeTxFee(tx)
	var outSum uint64
	for _, o := range tx.Outputs {
		outSum += o.Satoshis
	}
	externalOut := s.resolveExternalSpendSats(ctx, id, outSum)
	if gErr := s.cfg.SpendGuard(id, feeSats, externalOut+feeSats, false); gErr != nil {
		rejErr := fmt.Errorf("%w: %w", ErrSpendRejected, gErr)
		s.setLastErr(id, rejErr)
		postErrSinkFromCtx(ctx).recordPreBroadcast(id, rejErr)
		return rejErr
	}
	return nil
}

func (s *bcommonServices) resolveExternalSpendSats(ctx context.Context, id string, outSum uint64) uint64 {
	hint := externalSpendFromCtx(ctx)
	switch {
	case hint.set && hint.sweepAll:
		return outSum
	case hint.set:
		return hint.sats
	}
	if s.ownedOutputSum != nil {
		if ownedSum, ok := s.ownedOutputSum(id); ok {
			if outSum > ownedSum {
				return outSum - ownedSum
			}
			return 0
		}
	}
	if planned, ok := s.lookupPlannedSpend(id); ok {
		return planned
	}
	// Fail-closed: unknown direct broadcast path counts full output sum.
	return outSum
}

func (s *bcommonServices) relayIncomingAsync(ctx context.Context, id string, tx *transaction.Transaction) {
	txCopy := tx
	txIDCopy := id
	parentCtx := context.WithoutCancel(ctx)
	s.txCache.Put(id, tx)
	go func(pCtx context.Context) {
		select {
		case incomingRelaySem <- struct{}{}:
			defer func() { <-incomingRelaySem }()
		case <-time.After(2 * time.Second):
			return
		}
		rCtx, cancel := context.WithTimeout(pCtx, 10*time.Second)
		defer cancel()
		if bErr := s.cfg.Broadcaster.Broadcast(rCtx, txCopy); bErr != nil && !IsAlreadyKnownBroadcastError(bErr) {
			if s.logf != nil {
				s.logf("wallet: async incoming relay %s warning: %v", txIDCopy, bErr)
			}
		}
	}(parentCtx)
}

func (s *bcommonServices) broadcastOutgoingAsync(ctx context.Context, id string, tx *transaction.Transaction) {
	txCopy := tx
	txIDCopy := id
	parentCtx := context.WithoutCancel(ctx)
	s.txCache.Put(id, tx)
	go func(pCtx context.Context) {
		outgoingBroadcastSem <- struct{}{}
		defer func() { <-outgoingBroadcastSem }()
		bCtx, cancel := context.WithTimeout(pCtx, 15*time.Second)
		defer cancel()
		if bErr := s.cfg.Broadcaster.Broadcast(bCtx, txCopy); bErr != nil && !IsAlreadyKnownBroadcastError(bErr) {
			s.setLastErr(txIDCopy, bErr)
			if s.onAsyncBroadcastFailure != nil {
				s.onAsyncBroadcastFailure(txIDCopy)
			}
		}
	}(parentCtx)
}

func (s *bcommonServices) broadcastSyncFromBEEF(ctx context.Context, id string, tx *transaction.Transaction, hasPrior bool) (wdk.PostedTxID, error, error) {
	var bErr error
	if s.cfg.Broadcast != nil {
		bErr = s.cfg.Broadcast(ctx, tx)
	} else {
		bErr = s.cfg.Broadcaster.Broadcast(ctx, tx)
	}
	if bErr != nil {
		return s.classifyBroadcastSyncErr(ctx, id, tx, bErr, hasPrior)
	}

	// Broadcast succeeded; cache hydrated tx. Only run instant post-broadcast proof lookup on
	// ephemeral testchain (where Broadcast auto-mines synchronously); skip wasted live roundtrips.
	item := wdk.PostedTxID{
		TxID:   id,
		Result: wdk.PostedTxIDResultSuccess,
	}
	if s.cfg.ProofLookup != nil {
		if mp, h, ok, _ := s.lookupProof(ctx, id); ok && mp != nil {
			tx.MerklePath = mp
			item.MerklePath = mp
			item.BlockHeight = h
			if hdr, hErr := s.ChainHeaderByHeight(ctx, h); hErr == nil && hdr != nil {
				item.BlockHash = hdr.Hash
			}
		}
	}
	s.txCache.Put(id, tx)
	return item, nil, nil
}

func (s *bcommonServices) classifyBroadcastSyncErr(ctx context.Context, id string, tx *transaction.Transaction, bErr error, hasPrior bool) (wdk.PostedTxID, error, error) {
	switch {
	case IsAlreadyKnownBroadcastError(bErr):
		s.txCache.Put(id, tx)
		return wdk.PostedTxID{
			TxID:         id,
			Result:       wdk.PostedTxIDResultAlreadyKnown,
			AlreadyKnown: true,
		}, nil, nil
	case IsUncertainBroadcastError(bErr):
		// Transport/timeout/5xx/TCP/Arcade-RECEIVED-timeout: outcome is UNKNOWN.
		// Never refund SpendGuard or release UTXO reservations.
		unkErr := fmt.Errorf("%w: %w", ErrBroadcastUnknown, bErr)
		s.setLastErr(id, unkErr)
		postErrSinkFromCtx(ctx).record(id, unkErr)
		if hasPrior {
			return wdk.PostedTxID{TxID: id, Result: wdk.PostedTxIDResultError, Error: unkErr}, nil, unkErr
		}
		return wdk.PostedTxID{}, unkErr, nil
	default:
		// Treat broadcaster error strings (including "utxo_spent"/"double_spend"/"400")
		// strictly as observational hints: NEVER mark terminal PostedTxIDResultDoubleSpend
		// or refund SpendGuard post-submit without a verified competing BUMP.
		s.setLastErr(id, bErr)
		postErrSinkFromCtx(ctx).record(id, bErr)
		return wdk.PostedTxID{TxID: id, Result: wdk.PostedTxIDResultError, Error: bErr}, nil, bErr
	}
}

// isNotEnoughFunds reports whether err indicates insufficient wallet funds.
func isNotEnoughFunds(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, ErrInsufficient) || errors.Is(err, wdk.ErrNotEnoughFunds) {
		return true
	}
	low := strings.ToLower(err.Error())
	return strings.Contains(low, "not enough funds") || strings.Contains(low, "insufficient")
}

// IsAlreadyKnownBroadcastError reports whether err indicates the transaction is already accepted
// in the network mempool. This is the single canonical classifier shared by wallet and chain.
func IsAlreadyKnownBroadcastError(err error) bool {
	if err == nil {
		return false
	}
	low := strings.ToLower(err.Error())
	return strings.Contains(low, "already in mempool") ||
		strings.Contains(low, "already known") ||
		strings.Contains(low, "txn-already-known")
}

// IsUncertainBroadcastError reports whether err is a timeout, canceled context, network transport
// failure, rate-limit (429), or 5xx response where the transaction MAY have been accepted by the
// network. This is the single canonical classifier shared by wallet and chain.
func IsUncertainBroadcastError(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, ErrBroadcastUnknown) || errors.Is(err, context.DeadlineExceeded) || errors.Is(err, context.Canceled) {
		return true
	}
	if _, ok := errors.AsType[net.Error](err); ok {
		return true
	}
	low := strings.ToLower(err.Error())
	for _, tok := range []string{
		"timeout", "deadline exceeded", "eof", "connection reset", "connection refused",
		"broken pipe", "http 5", "status 5", "http 429", "status 429",
		"too many requests", "service unavailable", "bad gateway", "gateway timeout",
		"temporary failure", "context canceled",
	} {
		if strings.Contains(low, tok) {
			return true
		}
	}
	return false
}
