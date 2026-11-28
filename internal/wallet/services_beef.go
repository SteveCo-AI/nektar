package wallet

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"

	"github.com/bsv-blockchain/go-sdk/chainhash"
	"github.com/bsv-blockchain/go-sdk/transaction"
	"github.com/bsv-blockchain/go-wallet-toolbox/pkg/wdk"
	"github.com/lightwebinc/bcommon/nodeapi"
)

func computeMerkleProofRoot(mp *transaction.MerklePath, txHash *chainhash.Hash) *chainhash.Hash {
	root, err := mp.ComputeRoot(txHash)
	if err != nil {
		return nil
	}
	return root
}

func (s *bcommonServices) verifyProofCandidate(ctx context.Context, txid string, txHash *chainhash.Hash, mp *transaction.MerklePath, h uint32) (*transaction.MerklePath, uint32, bool, error) {
	if mp == nil {
		return nil, 0, false, nil
	}
	if h == 0 {
		h = mp.BlockHeight
	}
	root := computeMerkleProofRoot(mp, txHash)
	if root == nil {
		return nil, 0, false, nil
	}
	valid, vErr := s.IsValidRootForHeight(ctx, root, h)
	if vErr != nil {
		return nil, 0, false, fmt.Errorf("wallet services: verify root for %s at height %d: %w", txid, h, vErr)
	}
	if !valid {
		return nil, 0, false, nil
	}
	return mp, h, true, nil
}

// lookupProof resolves a MerklePath for txid and ALWAYS verifies ComputeRoot + IsValidRootForHeight
// against the configured witnessed ChainTracker before returning ok=true.
// Fails closed when Tracker == nil and propagates tracker/upstream outages distinctly from not-mined.
func (s *bcommonServices) lookupProof(ctx context.Context, txid string) (*transaction.MerklePath, uint32, bool, error) {
	if s.cfg.Tracker == nil {
		return nil, 0, false, ErrNoChain
	}
	txHash, hErr := chainhash.NewHashFromHex(txid)
	if hErr != nil {
		return nil, 0, false, fmt.Errorf("wallet services: invalid txid %q: %w", txid, hErr)
	}

	// 0. Check locally held verified proof FIRST (avoid unnecessary remote refetches).
	if mp, h, ok, err := s.lookupProofLocal(ctx, txid, txHash); ok || err != nil {
		return mp, h, ok, err
	}

	if s.cfg.ProofLookup != nil {
		mp, h, ok, err := s.cfg.ProofLookup(ctx, txid)
		if err != nil || !ok || mp == nil {
			return nil, 0, false, err
		}
		return s.verifyProofCandidate(ctx, txid, txHash, mp, h)
	}

	var lastErr error
	if s.cfg.Broadcaster != nil {
		mp, h, ok, bErr, trackerErr := s.lookupProofBroadcaster(ctx, txid, txHash)
		if ok || trackerErr {
			return mp, h, ok, bErr
		}
		if bErr != nil {
			lastErr = bErr
		}
	}
	if s.cfg.Chain != nil {
		mp, h, ok, cErr, clearLastErr := s.lookupProofChain(ctx, txid, txHash)
		if ok {
			return mp, h, true, nil
		}
		if clearLastErr {
			// Authoritative not-mined answer from Chain.Proof clears any prior broadcaster outage error.
			lastErr = nil
		} else if cErr != nil {
			lastErr = cErr
		}
	}
	return nil, 0, false, lastErr
}

func (s *bcommonServices) lookupProofLocal(ctx context.Context, txid string, txHash *chainhash.Hash) (*transaction.MerklePath, uint32, bool, error) {
	if cachedTx, ok := s.txCache.Get(txid); ok && cachedTx != nil && cachedTx.MerklePath != nil {
		vmp, vh, valid, vErr := s.verifyProofCandidate(ctx, txid, txHash, cachedTx.MerklePath, cachedTx.MerklePath.BlockHeight)
		if valid || vErr != nil {
			return vmp, vh, valid, vErr
		}
	}
	if s.loadTxFromDB == nil {
		return nil, 0, false, nil
	}
	dbTx := s.loadTxFromDB(ctx, txid)
	if dbTx == nil || dbTx.MerklePath == nil {
		return nil, 0, false, nil
	}
	vmp, vh, valid, vErr := s.verifyProofCandidate(ctx, txid, txHash, dbTx.MerklePath, dbTx.MerklePath.BlockHeight)
	if vErr != nil {
		return nil, 0, false, vErr
	}
	if valid {
		s.txCache.Put(txid, dbTx)
		return vmp, vh, true, nil
	}
	return nil, 0, false, nil
}

//nolint:revive // internal helper separating tracker errors from broadcaster errors
func (s *bcommonServices) lookupProofBroadcaster(ctx context.Context, txid string, txHash *chainhash.Hash) (*transaction.MerklePath, uint32, bool, error, bool) {
	mp, h, found, err := s.cfg.Broadcaster.Proof(ctx, txid)
	if err != nil {
		if errors.Is(err, nodeapi.ErrNotMined) {
			return nil, 0, false, nil, false
		}
		return nil, 0, false, err, false
	}
	if !found || mp == nil {
		return nil, 0, false, nil, false
	}
	vmp, vh, ok, vErr := s.verifyProofCandidate(ctx, txid, txHash, mp, h)
	if vErr != nil {
		return nil, 0, false, vErr, true
	}
	return vmp, vh, ok, nil, false
}

//nolint:revive // internal helper separating authoritative not-mined from transport errors
func (s *bcommonServices) lookupProofChain(ctx context.Context, txid string, txHash *chainhash.Hash) (*transaction.MerklePath, uint32, bool, error, bool) {
	mp, h, err := s.cfg.Chain.Proof(ctx, txid)
	switch {
	case err == nil && mp != nil:
		vmp, vh, ok, vErr := s.verifyProofCandidate(ctx, txid, txHash, mp, h)
		if vErr != nil {
			return nil, 0, false, vErr, false
		}
		return vmp, vh, ok, nil, false
	case err == nil || errors.Is(err, nodeapi.ErrNotMined):
		return nil, 0, false, nil, true
	default:
		return nil, 0, false, err, false
	}
}

func (s *bcommonServices) MerklePath(ctx context.Context, txid string) (*wdk.MerklePathResult, error) {
	if s.cfg.Tracker == nil {
		return nil, ErrNoChain
	}
	mp, h, ok, err := s.lookupProof(ctx, txid)
	if err != nil {
		return nil, err
	}
	if !ok || mp == nil {
		return &wdk.MerklePathResult{Name: "bcommon"}, nil
	}
	if h == 0 {
		h = mp.BlockHeight
	}
	txHash, hErr := chainhash.NewHashFromHex(txid)
	if hErr != nil {
		return nil, fmt.Errorf("wallet services: invalid txid %q: %w", txid, hErr)
	}
	root, rErr := mp.ComputeRoot(txHash)
	if rErr != nil || root == nil {
		return nil, fmt.Errorf("wallet services: compute merkle root for %s: %w", txid, rErr)
	}
	rootHex := root.String()
	hdr, hdrErr := s.ChainHeaderByHeight(ctx, h)
	if hdrErr != nil && !s.cfg.InMemoryStore {
		return nil, hdrErr
	}
	var blockHash string
	switch {
	case hdr != nil && len(hdr.Hash) == 64:
		// Prevent reorg drift between BUMP root and the fetched header at height h.
		if !s.cfg.InMemoryStore && !strings.EqualFold(hdr.MerkleRoot, rootHex) {
			return nil, fmt.Errorf("wallet services: header merkle root %s disagrees with BUMP root %s at height %d", hdr.MerkleRoot, rootHex, h)
		}
		blockHash = hdr.Hash
	case s.cfg.InMemoryStore:
		blockHash = syntheticHashHex("block", h)
	default:
		return nil, fmt.Errorf("wallet services: missing verified block hash at height %d", h)
	}
	return &wdk.MerklePathResult{
		Name:       "bcommon",
		MerklePath: mp,
		BlockHeader: &wdk.MerklePathBlockHeader{
			Height:     h,
			MerkleRoot: rootHex,
			Hash:       blockHash,
		},
	}, nil
}

func (s *bcommonServices) RawTx(ctx context.Context, txID string) (wdk.RawTxResult, error) {
	if tx, ok := s.txCache.Get(txID); ok && tx != nil {
		return wdk.RawTxResult{TxID: txID, Name: "cache", RawTx: tx.Bytes()}, nil
	}
	if s.loadTxFromDB != nil {
		if tx := s.loadTxFromDB(ctx, txID); tx != nil {
			s.txCache.Put(txID, tx)
			return wdk.RawTxResult{TxID: txID, Name: "sqlite", RawTx: tx.Bytes()}, nil
		}
	}
	if s.cfg.Chain != nil {
		return s.fetchRawTxFromChain(ctx, txID)
	}
	return wdk.RawTxResult{TxID: txID, Name: "bcommon"}, nil
}

func (s *bcommonServices) fetchRawTxFromChain(ctx context.Context, txID string) (wdk.RawTxResult, error) {
	raw, err := s.cfg.Chain.TxRaw(ctx, txID)
	if err != nil {
		return wdk.RawTxResult{TxID: txID, Name: "bcommon-chain"}, err
	}
	if len(raw) == 0 {
		return wdk.RawTxResult{TxID: txID, Name: "bcommon"}, nil
	}
	parsed, pErr := transaction.NewTransactionFromBytes(raw)
	if pErr != nil {
		return wdk.RawTxResult{TxID: txID, Name: "bcommon-chain"}, fmt.Errorf("wallet services: parse fetched raw tx %s: %w", txID, pErr)
	}
	// Always verify sha256d(raw) == txID before trusting or caching bytes from an indexer.
	if parsed.TxID().String() != txID {
		return wdk.RawTxResult{TxID: txID, Name: "bcommon-chain"}, fmt.Errorf("wallet services: fetched txid mismatch: got %s want %s", parsed.TxID().String(), txID)
	}
	s.txCache.Put(txID, parsed)
	return wdk.RawTxResult{TxID: txID, Name: "bcommon-chain", RawTx: raw}, nil
}

func (s *bcommonServices) GetBEEF(ctx context.Context, txID string, _ []string) (*transaction.Beef, error) {
	// 1. Check local SQLite storage BEEF first to avoid unnecessary remote refetches.
	if s.loadBeefFromDB != nil {
		if b, err := s.loadBeefFromDB(ctx, txID); err == nil && b != nil {
			if tx := b.FindTransaction(txID); tx != nil {
				hydrateInputs(tx, b, s.txCache, s.dbLoader(ctx), 0, s.maxDepth())
				return b, nil
			}
		}
	}

	tx, err := s.fetchHydratedTx(ctx, txID, make(map[string]bool), 0)
	if err != nil {
		return nil, err
	}
	beef, err := transaction.NewBeefFromTransaction(tx)
	if err != nil {
		return nil, fmt.Errorf("wallet services: assemble complete BEEF for %s: %w", txID, err)
	}
	return beef, nil
}

// fetchHydratedTx loads txID from cache, SQLite, or Chain.TxRaw (verifying sha256d == txID)
// and recursively fetches/attaches unmined ancestor transactions up to MaxUnprovenDepth back to
// header-verified mined BUMPs so 0-conf deposits assemble complete, verifiable AtomicBEEFs.
func (s *bcommonServices) fetchHydratedTx(
	ctx context.Context,
	txID string,
	visiting map[string]bool,
	depth int,
) (*transaction.Transaction, error) {
	if visiting[txID] {
		return nil, fmt.Errorf("wallet services: cycle in tx ancestry at %s", txID)
	}
	if depth > s.maxDepth() {
		return nil, fmt.Errorf("%w: ancestor depth exceeds %d at %s", ErrDepthExceeded, s.maxDepth(), txID)
	}
	visiting[txID] = true
	defer delete(visiting, txID)

	tx, err := s.loadOrFetchTx(ctx, txID)
	if err != nil {
		return nil, err
	}
	if tx.MerklePath == nil && s.cfg.Tracker != nil {
		mp, _, found, lErr := s.lookupProof(ctx, txID)
		if lErr != nil {
			return nil, fmt.Errorf("wallet services: lookup proof %s: %w", txID, lErr)
		}
		if found && mp != nil {
			tx.MerklePath = mp
		}
	}
	if tx.MerklePath != nil {
		s.txCache.Put(txID, tx)
		return tx, nil
	}

	// Unmined transaction: hydrate every input recursively back to a mined BUMP (or known ancestor).
	for i, in := range tx.Inputs {
		if in == nil || in.SourceTXID == nil {
			return nil, fmt.Errorf("wallet services: tx %s input %d missing source txid", txID, i)
		}
		if in.SourceTransaction != nil && in.SourceTransaction.MerklePath != nil {
			continue
		}
		pid := in.SourceTXID.String()
		ptx, pErr := s.fetchHydratedTx(ctx, pid, visiting, depth+1)
		if pErr != nil {
			return nil, fmt.Errorf("wallet services: hydrate parent %s of %s: %w", pid, txID, pErr)
		}
		in.SourceTransaction = ptx
	}
	s.txCache.Put(txID, tx)
	return tx, nil
}

func (s *bcommonServices) loadOrFetchTx(ctx context.Context, txID string) (*transaction.Transaction, error) {
	if tx, ok := s.txCache.Get(txID); ok && tx != nil {
		return tx, nil
	}
	if s.loadTxFromDB != nil {
		if tx := s.loadTxFromDB(ctx, txID); tx != nil {
			return tx, nil
		}
	}
	if s.cfg.Chain == nil {
		return nil, fmt.Errorf("wallet services: tx %s not found locally and no chain client configured", txID)
	}
	raw, err := s.cfg.Chain.TxRaw(ctx, txID)
	if err != nil || len(raw) == 0 {
		return nil, fmt.Errorf("wallet services: fetch tx %s: %w", txID, err)
	}
	parsed, err := transaction.NewTransactionFromBytes(raw)
	if err != nil {
		return nil, fmt.Errorf("wallet services: parse tx %s: %w", txID, err)
	}
	if parsed.TxID().String() != txID {
		return nil, fmt.Errorf("wallet services: fetched txid mismatch: got %s want %s", parsed.TxID().String(), txID)
	}
	return parsed, nil
}

type txStatusSlot struct {
	detail wdk.TxStatusDetail
	hasDet bool
	err    error
}

func (s *bcommonServices) GetStatusForTxIDs(ctx context.Context, txIDs []string) (*wdk.GetStatusForTxIDsResult, error) {
	if s.cfg.Tracker == nil {
		return nil, ErrNoChain
	}
	tip, err := s.CurrentHeight(ctx)
	if err != nil {
		return nil, fmt.Errorf("wallet services: current height for status check: %w", err)
	}
	if s.cfg.Chain == nil && s.cfg.ProofLookup == nil && !s.cfg.InMemoryStore {
		return nil, fmt.Errorf("%w: no chain source configured for tx status", ErrNoChain)
	}

	slots := make([]txStatusSlot, len(txIDs))
	workers := min(16, max(1, len(txIDs)))
	sem := make(chan struct{}, workers)
	var wg sync.WaitGroup
	for idx, id := range txIDs {
		if ctx.Err() != nil {
			slots[idx] = txStatusSlot{err: ctx.Err()}
			break
		}
		wg.Add(1)
		go func(i int, txID string) {
			defer wg.Done()
			select {
			case sem <- struct{}{}:
				defer func() { <-sem }()
			case <-ctx.Done():
				slots[i] = txStatusSlot{err: ctx.Err()}
				return
			}
			slots[i] = s.statusForSingleTxID(ctx, tip, txID)
		}(idx, id)
	}
	wg.Wait()

	results := make([]wdk.TxStatusDetail, 0, len(txIDs))
	var firstErr error
	for _, sl := range slots {
		if sl.hasDet {
			results = append(results, sl.detail)
		} else if sl.err != nil && firstErr == nil {
			firstErr = sl.err
		}
	}
	if len(results) == 0 && firstErr != nil {
		return nil, firstErr
	}
	return &wdk.GetStatusForTxIDsResult{
		Name:    "bcommon",
		Status:  wdk.GetStatusSuccess,
		Results: results,
	}, nil
}

func (s *bcommonServices) statusForSingleTxID(ctx context.Context, tip uint32, txID string) txStatusSlot {
	mp, h, ok, pErr := s.lookupProof(ctx, txID)
	if pErr != nil {
		return txStatusSlot{err: pErr}
	}
	if ok && mp != nil {
		if h == 0 {
			h = mp.BlockHeight
		}
		if tip < h {
			return txStatusSlot{err: fmt.Errorf("wallet services: witnessed tip %d trails proof height %d for %s", tip, h, txID)}
		}
		depth := int(tip-h) + 1
		return txStatusSlot{
			hasDet: true,
			detail: wdk.TxStatusDetail{
				TxID:   txID,
				Depth:  &depth,
				Status: wdk.ResultStatusForTxIDMined.String(),
			},
		}
	}
	// Never trust local RAM txCache or byte-less indexer Known JSON: fetch raw tx bytes and
	// verify sha256d(raw) == id before declaring ResultStatusForTxIDKnown.
	if s.cfg.Chain == nil {
		if s.cfg.InMemoryStore {
			return txStatusSlot{
				hasDet: true,
				detail: wdk.TxStatusDetail{TxID: txID, Status: wdk.ResultStatusForTxIDNotFound.String()},
			}
		}
		return txStatusSlot{err: fmt.Errorf("%w: cannot check mempool presence for %s without chain client", ErrNoChain, txID)}
	}
	raw, rErr := s.cfg.Chain.TxRaw(ctx, txID)
	if rErr == nil && len(raw) > 0 {
		parsed, parseErr := transaction.NewTransactionFromBytes(raw)
		if parseErr != nil || parsed.TxID().String() != txID {
			return txStatusSlot{err: fmt.Errorf("wallet services: raw tx hash mismatch for %s", txID)}
		}
		zero := 0
		return txStatusSlot{
			hasDet: true,
			detail: wdk.TxStatusDetail{
				TxID:   txID,
				Depth:  &zero,
				Status: wdk.ResultStatusForTxIDKnown.String(),
			},
		}
	}
	// Never treat single-host silence, 404, or empty raw bytes as proof of non-existence on live networks.
	if s.cfg.InMemoryStore {
		return txStatusSlot{
			hasDet: true,
			detail: wdk.TxStatusDetail{TxID: txID, Status: wdk.ResultStatusForTxIDNotFound.String()},
		}
	}
	if rErr != nil {
		return txStatusSlot{err: fmt.Errorf("wallet services: status lookup %s unconfirmed by single host: %w", txID, rErr)}
	}
	return txStatusSlot{err: fmt.Errorf("wallet services: status lookup %s returned empty raw tx", txID)}
}

// findAndHydrateTx locates txid in beef (or cache/SQLite) and hydrates input SourceTransaction pointers
// so Settler.Submit / testchain.Send receives a fully self-contained signed transaction.
func findAndHydrateTx(beef *transaction.Beef, txid string, cache *txLRU, loader func(string) *transaction.Transaction, maxDepth int) *transaction.Transaction {
	var tx *transaction.Transaction
	if beef != nil {
		tx = beef.FindTransaction(txid)
	}
	if tx == nil && cache != nil {
		tx, _ = cache.Get(txid)
	}
	if tx == nil && loader != nil {
		tx = loader(txid)
	}
	if tx == nil {
		return nil
	}
	hydrateInputs(tx, beef, cache, loader, 0, maxDepth)
	return tx
}

func hydrateInputs(tx *transaction.Transaction, beef *transaction.Beef, cache *txLRU, loader func(string) *transaction.Transaction, depth, maxDepth int) {
	if maxDepth <= 0 {
		maxDepth = DefaultMaxUnprovenDepth
	}
	if tx == nil || depth > maxDepth {
		return
	}
	for _, in := range tx.Inputs {
		if in == nil || in.SourceTXID == nil || in.SourceTransaction != nil {
			continue
		}
		pid := in.SourceTXID.String()
		var ptx *transaction.Transaction
		if beef != nil {
			ptx = beef.FindTransaction(pid)
		}
		if ptx == nil && cache != nil {
			ptx, _ = cache.Get(pid)
		}
		if ptx == nil && loader != nil {
			ptx = loader(pid)
		}
		if ptx != nil {
			in.SourceTransaction = ptx
			if ptx.MerklePath == nil {
				hydrateInputs(ptx, beef, cache, loader, depth+1, maxDepth)
			}
		}
	}
}
