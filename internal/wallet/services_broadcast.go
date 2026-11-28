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
		tx := findAndHydrateTx(beef, id, s.txCache, loader, s.maxDepth())
		if tx == nil {
			err := fmt.Errorf("wallet services: tx %s missing from BEEF", id)
			if firstErr == nil {
				firstErr = err
			}
			posted.TxIDResults = append(posted.TxIDResults, wdk.PostedTxID{
				TxID:   id,
				Result: wdk.PostedTxIDResultError,
				Error:  err,
			})
			continue
		}

		// Exempt verified incoming non-outgoing transactions from the receiver's SpendGuard so
		// go-wallet-toolbox BackgroundBroadcast never charges the buyer's change against the seller.
		incoming := isIncomingInternalize(ctx) || (s.isIncomingTx != nil && s.isIncomingTx(id))

		// Single post-signing SpendGuard chokepoint for outgoing spends.
		if !incoming && s.cfg.SpendGuard != nil && !isOverrideGuard(ctx) {
			feeSats := ComputeTxFee(tx)
			var outSum uint64
			for _, o := range tx.Outputs {
				outSum += o.Satoshis
			}
			var externalOut uint64
			hint := externalSpendFromCtx(ctx)
			switch {
			case hint.set && hint.sweepAll:
				externalOut = outSum
			case hint.set:
				externalOut = hint.sats
			default:
				if ownedSum, ok := func() (uint64, bool) {
					if s.ownedOutputSum != nil {
						return s.ownedOutputSum(id)
					}
					return 0, false
				}(); ok {
					if outSum > ownedSum {
						externalOut = outSum - ownedSum
					}
				} else if planned, ok := s.lookupPlannedSpend(id); ok {
					externalOut = planned
				} else {
					// Fail-closed: unknown direct broadcast path counts full output sum.
					externalOut = outSum
				}
			}
			spendSats := externalOut + feeSats
			if gErr := s.cfg.SpendGuard(id, feeSats, spendSats, false); gErr != nil {
				rejErr := fmt.Errorf("%w: %w", ErrSpendRejected, gErr)
				s.setLastErr(id, rejErr)
				postErrSinkFromCtx(ctx).recordPreBroadcast(id, rejErr)
				if len(posted.TxIDResults) > 0 {
					if firstErr == nil {
						firstErr = rejErr
					}
					posted.TxIDResults = append(posted.TxIDResults, wdk.PostedTxID{
						TxID:   id,
						Result: wdk.PostedTxIDResultError,
						Error:  rejErr,
					})
					continue
				}
				return nil, rejErr
			}
		}

		// When internalizing an already-SPV-verified incoming BRC-29 payment on a live network,
		// relay asynchronously in the background so Seller's HTTP HandlePurchase response returns
		// the BRC-369 content key in <20ms instead of blocking on an extra 200ms ARC HTTP RTT!
		if incoming && s.cfg.Broadcast == nil && s.cfg.Broadcaster != nil {
			txCopy := tx
			txIDCopy := id
			s.txCache.Put(id, tx)
			go func() {
				select {
				case incomingRelaySem <- struct{}{}:
					defer func() { <-incomingRelaySem }()
				case <-time.After(2 * time.Second):
					return
				}
				rCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
				defer cancel()
				if bErr := s.cfg.Broadcaster.Broadcast(rCtx, txCopy); bErr != nil && !IsAlreadyKnownBroadcastError(bErr) {
					if s.logf != nil {
						s.logf("wallet: async incoming relay %s warning: %v", txIDCopy, bErr)
					}
				}
			}()
			posted.TxIDResults = append(posted.TxIDResults, wdk.PostedTxID{
				TxID:   id,
				Result: wdk.PostedTxIDResultSuccess,
			})
			continue
		}

		// Zero-conf P2P fast path: SpendGuard has ALREADY enforced and recorded the spend synchronously
		// above, and the caller persisted the signed AtomicBEEF + obligations before Broadcast. Dispatch
		// live ARC HTTP submission asynchronously so Buyer delivers AtomicBEEF to Seller immediately;
		// if background ARC fails, mark submission_unknown so Monitor.UnFail reconciles it cleanly.
		if !incoming && isAsyncBroadcast(ctx) && s.cfg.Broadcast == nil && s.cfg.Broadcaster != nil {
			txCopy := tx
			txIDCopy := id
			s.txCache.Put(id, tx)
			go func() {
				outgoingBroadcastSem <- struct{}{}
				defer func() { <-outgoingBroadcastSem }()
				bCtx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
				defer cancel()
				if bErr := s.cfg.Broadcaster.Broadcast(bCtx, txCopy); bErr != nil && !IsAlreadyKnownBroadcastError(bErr) {
					s.setLastErr(txIDCopy, bErr)
					if s.onAsyncBroadcastFailure != nil {
						s.onAsyncBroadcastFailure(txIDCopy)
					}
				}
			}()
			posted.TxIDResults = append(posted.TxIDResults, wdk.PostedTxID{
				TxID:   id,
				Result: wdk.PostedTxIDResultSuccess,
			})
			continue
		}

		var bErr error
		if s.cfg.Broadcast != nil {
			bErr = s.cfg.Broadcast(ctx, tx)
		} else {
			bErr = s.cfg.Broadcaster.Broadcast(ctx, tx)
		}

		if bErr != nil {
			switch {
			case IsAlreadyKnownBroadcastError(bErr):
				s.txCache.Put(id, tx)
				posted.TxIDResults = append(posted.TxIDResults, wdk.PostedTxID{
					TxID:         id,
					Result:       wdk.PostedTxIDResultAlreadyKnown,
					AlreadyKnown: true,
				})
			case IsUncertainBroadcastError(bErr):
				// Transport/timeout/5xx/TCP/Arcade-RECEIVED-timeout: outcome is UNKNOWN.
				// Never refund SpendGuard or release UTXO reservations.
				unkErr := fmt.Errorf("%w: %w", ErrBroadcastUnknown, bErr)
				s.setLastErr(id, unkErr)
				postErrSinkFromCtx(ctx).record(id, unkErr)
				if len(posted.TxIDResults) > 0 {
					if firstErr == nil {
						firstErr = unkErr
					}
					posted.TxIDResults = append(posted.TxIDResults, wdk.PostedTxID{
						TxID:   id,
						Result: wdk.PostedTxIDResultError,
						Error:  unkErr,
					})
					continue
				}
				return nil, unkErr
			default:
				// Treat broadcaster error strings (including "utxo_spent"/"double_spend"/"400")
				// strictly as observational hints: NEVER mark terminal PostedTxIDResultDoubleSpend
				// or refund SpendGuard post-submit without a verified competing BUMP.
				s.setLastErr(id, bErr)
				postErrSinkFromCtx(ctx).record(id, bErr)
				if firstErr == nil {
					firstErr = bErr
				}
				posted.TxIDResults = append(posted.TxIDResults, wdk.PostedTxID{
					TxID:   id,
					Result: wdk.PostedTxIDResultError,
					Error:  bErr,
				})
			}
			continue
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
	var ne net.Error
	if errors.As(err, &ne) {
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
