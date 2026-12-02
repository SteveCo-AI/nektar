package wallet

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"sync"
	"time"

	"github.com/bsv-blockchain/go-sdk/chainhash"

	"github.com/kryptokrates/nektar/internal/core"
)

// Monitor runs wallet lifecycle tasks (AbortAbandoned, SendWaiting, CheckForProofs, UnFail)
// alongside rate-limited WhatsOnChain scanning for external deposits to FundAddress().
type Monitor struct {
	engine   *Engine
	httpCli  *http.Client
	mu       sync.Mutex
	lastScan time.Time
	backoff  *core.KeyBackoff[string]
}

func newMonitor(e *Engine) *Monitor {
	netName := "testnet"
	if e != nil {
		if e.cfg.Mainnet {
			netName = "main"
		} else if e.cfg.InMemoryStore {
			netName = "memory"
		}
	}
	return &Monitor{
		engine:  e,
		httpCli: core.SafeHTTPClientForNetwork(netName, 15*time.Second),
		backoff: core.NewKeyBackoff[string](16384, 30*time.Second, 30*time.Minute),
	}
}

func (m *Monitor) run(ctx context.Context) {
	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		m.runMaintenanceLoop(ctx)
	}()
	go func() {
		defer wg.Done()
		m.runSendWaitingLoop(ctx)
	}()
	defer wg.Wait()

	proofTick := time.NewTicker(30 * time.Second)
	defer proofTick.Stop()

	for {
		select {
		case <-ctx.Done():
			return
		case <-proofTick.C:
			if _, err := m.CheckForProofs(ctx); err != nil && ctx.Err() == nil {
				m.engine.logf("wallet monitor: CheckForProofs warning: %v", err)
			}
			if _, err := m.UnFail(ctx); err != nil && ctx.Err() == nil {
				m.engine.logf("wallet monitor: UnFail warning: %v", err)
			}
		}
	}
}

func (m *Monitor) runMaintenanceLoop(ctx context.Context) {
	abortTick := time.NewTicker(60 * time.Second)
	fundTick := time.NewTicker(60 * time.Second)
	defer abortTick.Stop()
	defer fundTick.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-abortTick.C:
			if _, err := m.AbortAbandoned(ctx); err != nil && ctx.Err() == nil {
				m.engine.logf("wallet monitor: AbortAbandoned warning: %v", err)
			}
			if _, err := ReconcilePendingBRC29(ctx, m.engine, ""); err != nil && ctx.Err() == nil {
				m.engine.logf("wallet monitor: ReconcilePendingBRC29 warning: %v", err)
			}
			if m.engine.sqlDB != nil {
				_, _ = m.engine.sqlDB.ExecContext(ctx, `PRAGMA wal_checkpoint(PASSIVE)`)
			}
		case <-fundTick.C:
			if _, _, err := m.SyncFundAddress(ctx); err != nil && !errors.Is(err, ErrThrottled) && ctx.Err() == nil {
				m.engine.logf("wallet monitor: SyncFundAddress warning: %v", err)
			}
		}
	}
}

func (m *Monitor) runSendWaitingLoop(ctx context.Context) {
	sendTick := time.NewTicker(5 * time.Second)
	defer sendTick.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-sendTick.C:
			if _, err := m.SendWaiting(ctx); err != nil && ctx.Err() == nil {
				m.engine.logf("wallet monitor: SendWaiting warning: %v", err)
			}
		}
	}
}

// SyncAll executes a complete synchronous reconciliation pass.
func (m *Monitor) SyncAll(ctx context.Context) (SyncReport, error) {
	var rep SyncReport
	var firstErr error

	if n, err := m.AbortAbandoned(ctx); err != nil && firstErr == nil {
		firstErr = err
	} else {
		rep.AbortedStale = n
	}

	if n, err := m.SendWaiting(ctx); err != nil && firstErr == nil {
		firstErr = err
	} else {
		rep.SentWaiting = n
	}

	if n, err := m.CheckForProofs(ctx); err != nil && firstErr == nil {
		firstErr = err
	} else {
		rep.ProvedTxs = n
	}

	if n, err := m.UnFail(ctx); err == nil {
		rep.ProvedTxs += n
	} else if firstErr == nil {
		firstErr = err
	}

	if _, err := ReconcilePendingBRC29(ctx, m.engine, ""); err != nil && firstErr == nil {
		firstErr = err
	}

	added, pruned, err := m.SyncFundAddress(ctx)
	rep.AddedOutputs = added
	rep.PrunedSpent = pruned
	if err != nil && !errors.Is(err, ErrThrottled) && firstErr == nil {
		firstErr = err
	}

	if absorbed, aErr := m.engine.AbsorbFundingBasket(ctx); aErr == nil && absorbed > 0 {
		m.engine.fuel.Wake()
	}

	return rep, firstErr
}

// AbortAbandoned reclaims stale unsigned/unprocessed transactions past ReservationTTL and releases their reserved UTXOs.
func (m *Monitor) AbortAbandoned(ctx context.Context) (int, error) {
	if m.engine == nil || m.engine.sqlDB == nil {
		return 0, nil
	}
	cutoff := time.Now().Add(-m.engine.cfg.ReservationTTL).Unix()
	rows, err := m.engine.readDB.QueryContext(ctx,
		`SELECT id, txid FROM wallet_txs WHERE status IN ('unsigned','unprocessed') AND updated_at <= ? LIMIT 200`,
		cutoff,
	)
	if err != nil {
		return 0, err
	}
	defer func() { _ = rows.Close() }()
	type staleRow struct {
		id   int64
		txid string
	}
	var stale []staleRow
	for rows.Next() {
		var r staleRow
		if rows.Scan(&r.id, &r.txid) == nil {
			stale = append(stale, r)
		}
	}
	if rErr := rows.Err(); rErr != nil {
		return 0, rErr
	}
	_ = rows.Close()

	aborted := 0
	if len(stale) > 0 {
		m.engine.utxoMu.Lock()
		dbTx, bErr := m.engine.sqlDB.BeginTx(ctx, nil)
		if bErr == nil {
			now := time.Now().Unix()
			for _, r := range stale {
				_, _ = dbTx.ExecContext(ctx, `UPDATE wallet_outputs SET reserved_by_tx_id = 0 WHERE reserved_by_tx_id = ?`, r.id)
				_, _ = dbTx.ExecContext(ctx, `DELETE FROM wallet_outputs WHERE tx_row_id = ?`, r.id)
				if res, uErr := dbTx.ExecContext(ctx, `UPDATE wallet_txs SET status = 'aborted', pending_json = '', updated_at = ? WHERE id = ? AND status IN ('unsigned','unprocessed')`, now, r.id); uErr == nil {
					if n, _ := res.RowsAffected(); n > 0 {
						aborted++
					}
				}
				if r.txid != "" {
					m.engine.txCache.Delete(r.txid)
				}
			}
			if cErr := dbTx.Commit(); cErr != nil {
				m.engine.utxoMu.Unlock()
				return aborted, fmt.Errorf("wallet: commit stale reservation cleanup: %w", cErr)
			}
			m.engine.invalidatePoolLocked()
		}
		m.engine.utxoMu.Unlock()
	}

	if ns, err := m.engine.ReconcileOrphanedNoSend(ctx); err == nil && ns > 0 {
		aborted += ns
	}
	return aborted, nil
}

// SendWaiting broadcasts any queued delayed ('sending') transactions.
func (m *Monitor) SendWaiting(ctx context.Context) (int, error) {
	if !m.engine.svc.hasBroadcaster() || m.engine.readDB == nil {
		return 0, nil
	}
	rows, err := m.engine.readDB.QueryContext(ctx, `SELECT txid FROM wallet_txs WHERE status = 'sending' ORDER BY id ASC LIMIT 100`)
	if err != nil {
		return 0, err
	}
	defer func() { _ = rows.Close() }()
	var txids []string
	for rows.Next() {
		var id string
		if rows.Scan(&id) == nil && id != "" {
			txids = append(txids, id)
		}
	}
	if rErr := rows.Err(); rErr != nil {
		return 0, rErr
	}
	_ = rows.Close()

	sent := 0
	var firstErr error
	for _, txid := range txids {
		if err := m.engine.SendNoSendTx(ctx, txid); err != nil {
			if firstErr == nil {
				firstErr = err
			}
			continue
		}
		sent++
	}
	return sent, firstErr
}

// CheckForProofs polls Broadcaster/Chain for MerklePaths on unproven transactions, verifies roots
// against Tracker, promotes completed rows, notifies OnTxMined listeners, and wakes FuelKeeper.
func (m *Monitor) CheckForProofs(ctx context.Context) (int, error) {
	if m.engine == nil || m.engine.readDB == nil || m.engine.cfg.Tracker == nil {
		return 0, nil
	}
	rows, err := m.engine.readDB.QueryContext(ctx,
		`SELECT id, txid FROM wallet_txs WHERE status = 'unproven' AND txid != '' ORDER BY id ASC LIMIT 250`,
	)
	if err != nil {
		return 0, err
	}
	defer func() { _ = rows.Close() }()
	type unprovRow struct {
		id   int64
		txid string
	}
	var cands []unprovRow
	for rows.Next() {
		var r unprovRow
		if rows.Scan(&r.id, &r.txid) == nil {
			cands = append(cands, r)
		}
	}
	if rErr := rows.Err(); rErr != nil {
		return 0, rErr
	}
	_ = rows.Close()

	proved := 0
	var firstErr error
	for _, c := range cands {
		mp, h, ok, pErr := m.engine.svc.lookupProof(ctx, c.txid)
		if pErr != nil {
			if firstErr == nil {
				firstErr = pErr
			}
			continue
		}
		if !ok || mp == nil {
			continue
		}
		if h == 0 {
			h = mp.BlockHeight
		}
		txHash, hErr := chainhash.NewHashFromHex(c.txid)
		if hErr != nil {
			continue
		}
		root, rErr := mp.ComputeRoot(txHash)
		if rErr != nil || root == nil {
			continue
		}
		rootHex := root.String()
		hdr, hdrErr := m.engine.svc.ChainHeaderByHeight(ctx, h)
		if hdrErr != nil && !m.engine.cfg.InMemoryStore {
			if firstErr == nil {
				firstErr = hdrErr
			}
			continue
		}
		if !rootsAgree(hdr, rootHex, m.engine.cfg.InMemoryStore) {
			continue
		}
		blockHash, bErr := normalizeHeaderBlockHash(hdr, h, m.engine.cfg.InMemoryStore)
		if bErr != nil {
			continue
		}

		m.engine.txCache.Delete(c.txid)
		txObj, _ := m.engine.LoadParsedTx(ctx, c.txid)
		if txObj != nil {
			txObj.MerklePath = mp
		}
		if err := m.engine.promoteTxStatusAtomic(ctx, promoteTxRequest{
			dbTxRowID:  c.id,
			txid:       c.txid,
			newStatus:  StatusCompleted,
			txObj:      txObj,
			mp:         mp,
			height:     h,
			blockHash:  blockHash,
			merkleRoot: rootHex,
		}); err != nil {
			if firstErr == nil {
				firstErr = err
			}
			continue
		}
		if txObj != nil {
			m.engine.txCache.Put(c.txid, txObj)
		}
		proved++
		if m.engine.cfg.OnTxMined != nil {
			m.engine.cfg.OnTxMined(c.txid, h, mp)
		}
	}
	if proved > 0 {
		m.engine.fuel.Wake()
	}
	return proved, firstErr
}
