package wallet

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/bsv-blockchain/go-sdk/chainhash"
	"github.com/bsv-blockchain/go-sdk/transaction"
	"github.com/bsv-blockchain/go-wallet-toolbox/pkg/entity"
)

type unfailCandidate struct {
	id     int64
	txid   string
	status string
}

// UnFail reconciles bounded recent failed/aborted and submission_unknown transactions against the chain:
//   - Fails closed when Tracker == nil.
//   - Requires raw tx bytes (verified sha256d == txid) + header-verified BUMP (with block_hash and
//     merkle_root persisted in known_txes) before reviving to "completed".
//   - When promoting submission_unknown -> unproven (from verified raw tx bytes on chain), atomically
//     restores outputs.spendable=1, upserts user_utxos, and updates known_txes so UTXOs are never stranded.
func (m *Monitor) UnFail(ctx context.Context) (int, error) {
	if m.engine == nil || m.engine.sqlDB == nil {
		return 0, nil
	}
	if m.engine.cfg.Tracker == nil {
		return 0, ErrNoChain
	}
	cands, err := m.listUnfailCandidates(ctx)
	if err != nil || len(cands) == 0 {
		return 0, err
	}

	revived := 0
	now := time.Now()
	for _, c := range cands {
		if !m.shouldAttemptUnfail(c.txid, now) {
			continue
		}
		if m.reconcileUnfailCandidate(ctx, c, now) {
			revived++
		}
	}
	return revived, nil
}

func (m *Monitor) listUnfailCandidates(ctx context.Context) ([]unfailCandidate, error) {
	// Bound scan to submission_unknown plus recent (<=24h) failed/aborted txs (max 250 per pass).
	cutoff := time.Now().Add(-24 * time.Hour)
	q := fmt.Sprintf(`
		SELECT id, tx_id, status
		FROM "%s"
		WHERE user_id = ?
		  AND deleted_at IS NULL
		  AND tx_id IS NOT NULL
		  AND tx_id != ''
		  AND (status = 'submission_unknown' OR (status IN ('failed','aborted') AND updated_at >= ?))
		ORDER BY updated_at DESC
		LIMIT 250`, m.engine.tables.transactions)
	rows, err := m.engine.readDB.QueryContext(ctx, q, m.engine.userID, cutoff)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var cands []unfailCandidate
	for rows.Next() {
		var c unfailCandidate
		if rows.Scan(&c.id, &c.txid, &c.status) == nil {
			cands = append(cands, c)
		}
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return cands, nil
}

func (m *Monitor) reconcileUnfailCandidate(ctx context.Context, c unfailCandidate, now time.Time) bool {
	// Single verified proof lookup (validates ComputeRoot + IsValidRootForHeight internally).
	mp, h, ok, pErr := m.engine.svc.lookupProof(ctx, c.txid)
	if pErr != nil {
		m.recordUnfailBackoff(c.txid, now)
		return false
	}
	if ok && mp != nil {
		return m.reviveMinedCandidate(ctx, c, mp, h, now)
	}
	if m.reconcileUnminedSubmissionUnknown(ctx, c) {
		m.clearUnfailBackoff(c.txid)
		return false
	}
	m.recordUnfailBackoff(c.txid, now)
	return false
}

func (m *Monitor) reviveMinedCandidate(ctx context.Context, c unfailCandidate, mp *transaction.MerklePath, h uint32, now time.Time) bool {
	if h == 0 {
		h = mp.BlockHeight
	}
	txHash, hErr := chainhash.NewHashFromHex(c.txid)
	if hErr != nil {
		return false
	}
	root, rErr := mp.ComputeRoot(txHash)
	if rErr != nil || root == nil {
		return false
	}
	rootHex := root.String()
	hdr, hdrErr := m.engine.svc.ChainHeaderByHeight(ctx, h)
	if hdrErr != nil || hdr == nil || len(hdr.Hash) != 64 {
		m.recordUnfailBackoff(c.txid, now)
		return false
	}
	if !m.engine.cfg.InMemoryStore && !strings.EqualFold(hdr.MerkleRoot, rootHex) {
		m.recordUnfailBackoff(c.txid, now)
		return false
	}
	txObj := m.loadOrFetchVerifiedTx(ctx, c.txid)
	if txObj == nil {
		m.recordUnfailBackoff(c.txid, now)
		return false
	}
	txObj.MerklePath = mp
	if err := m.engine.promoteTxStatusAtomic(ctx, promoteTxRequest{
		dbTxRowID:  c.id,
		txid:       c.txid,
		newStatus:  StatusCompleted,
		txObj:      txObj,
		mp:         mp,
		height:     h,
		blockHash:  hdr.Hash,
		merkleRoot: rootHex,
	}); err != nil {
		m.recordUnfailBackoff(c.txid, now)
		return false
	}
	m.engine.txCache.Put(c.txid, txObj)
	m.clearUnfailBackoff(c.txid)
	if m.engine.cfg.OnTxMined != nil {
		m.engine.cfg.OnTxMined(c.txid, h, mp)
	}
	return true
}

func (m *Monitor) loadOrFetchVerifiedTx(ctx context.Context, txid string) *transaction.Transaction {
	txObj, _ := m.engine.LoadParsedTx(ctx, txid)
	if txObj != nil || m.engine.cfg.Chain == nil {
		return txObj
	}
	raw, rErr := m.engine.cfg.Chain.TxRaw(ctx, txid)
	if rErr != nil || len(raw) == 0 {
		return nil
	}
	parsed, parseErr := transaction.NewTransactionFromBytes(raw)
	if parseErr != nil || parsed.TxID().String() != txid {
		return nil
	}
	return parsed
}

// Not mined yet: for submission_unknown, verify actual raw tx bytes on chain (never bare WoC JSON)
// without re-calling lookupProof. If not on chain, check whether any input was consensus-proven
// spent by a DIFFERENT mined transaction (double-spend conflict) to transition cleanly to 'failed'
// and release non-conflicting reserved inputs instead of stranding forever (STATE-6).
func (m *Monitor) reconcileUnminedSubmissionUnknown(ctx context.Context, c unfailCandidate) bool {
	if c.status != StatusSubmissionUnknown || m.engine.cfg.Chain == nil {
		return false
	}
	raw, rErr := m.engine.cfg.Chain.TxRaw(ctx, c.txid)
	if rErr == nil && len(raw) > 0 {
		if parsed, parseErr := transaction.NewTransactionFromBytes(raw); parseErr == nil && parsed.TxID().String() == c.txid {
			if err := m.engine.promoteTxStatusAtomic(ctx, promoteTxRequest{
				dbTxRowID: c.id,
				txid:      c.txid,
				newStatus: StatusUnproven,
				txObj:     parsed,
			}); err == nil {
				return true
			}
		}
	}
	return m.failConflictingSubmissionUnknown(ctx, c.id, c.txid)
}

type conflictInput struct {
	txid string
	vout uint32
}

// failConflictingSubmissionUnknown checks whether an input of a submission_unknown transaction has
// been mined in a competing header-verified transaction (spenderTxID != txid). Only when a competing
// mined BUMP proves the tx can never confirm does it mark the tx failed and release non-conflicting inputs.
func (m *Monitor) failConflictingSubmissionUnknown(ctx context.Context, dbTxID int64, txid string) bool {
	if m.engine == nil || m.engine.cfg.Chain == nil || m.engine.svc == nil || m.engine.cfg.Tracker == nil {
		return false
	}
	txObj, err := m.engine.LoadParsedTx(ctx, txid)
	if err != nil || txObj == nil || len(txObj.Inputs) == 0 {
		return false
	}
	conflicted := m.findMinedConflictingInputs(ctx, txid, txObj.Inputs)
	if len(conflicted) == 0 {
		return false
	}
	if aErr := m.engine.AbortNoSendByTxID(ctx, txid); aErr != nil {
		m.engine.logf("wallet monitor: abort double-spent nosend %s: %v", txid, aErr)
	}
	if m.engine.sqlDB != nil {
		if _, uErr := m.engine.sqlDB.ExecContext(ctx,
			fmt.Sprintf(`UPDATE "%s" SET status = 'failed', updated_at = CURRENT_TIMESTAMP WHERE id = ? AND user_id = ? AND status != 'completed'`, m.engine.tables.transactions),
			dbTxID, m.engine.userID,
		); uErr != nil {
			m.engine.logf("wallet monitor: mark double-spent tx %s failed: %v", txid, uErr)
		}
		for _, ci := range conflicted {
			if _, oErr := m.engine.sqlDB.ExecContext(ctx,
				fmt.Sprintf(`UPDATE "%s" SET spendable = 0 WHERE user_id = ? AND vout = ? AND transaction_id IN (SELECT id FROM "%s" WHERE user_id = ? AND tx_id = ?)`,
					m.engine.tables.outputs, m.engine.tables.transactions),
				m.engine.userID, ci.vout, m.engine.userID, ci.txid,
			); oErr != nil {
				m.engine.logf("wallet monitor: mark conflicted output %s:%d unspendable: %v", ci.txid, ci.vout, oErr)
			}
		}
	}
	return true
}

func (m *Monitor) findMinedConflictingInputs(ctx context.Context, txid string, inputs []*transaction.TransactionInput) []conflictInput {
	var conflicted []conflictInput
	for _, in := range inputs {
		if in == nil || in.SourceTXID == nil {
			continue
		}
		srcID := in.SourceTXID.String()
		if m.isInputSpentByCompetingMinedTx(ctx, txid, srcID, in.SourceTxOutIndex) {
			conflicted = append(conflicted, conflictInput{txid: srcID, vout: in.SourceTxOutIndex})
		}
	}
	return conflicted
}

func (m *Monitor) isInputSpentByCompetingMinedTx(ctx context.Context, txid, srcID string, vout uint32) bool {
	spenderID, sErr := m.engine.cfg.Chain.Spender(ctx, srcID, vout)
	if sErr != nil || spenderID == "" || strings.EqualFold(spenderID, txid) {
		return false
	}
	raw, rErr := m.engine.cfg.Chain.TxRaw(ctx, spenderID)
	if rErr != nil || len(raw) == 0 {
		return false
	}
	spendTx, pErr := transaction.NewTransactionFromBytes(raw)
	if pErr != nil || !strings.EqualFold(spendTx.TxID().String(), spenderID) {
		return false
	}
	if !txSpendsOutpoint(spendTx, srcID, vout) {
		return false
	}
	mp, _, ok, pErr := m.engine.svc.lookupProof(ctx, spenderID)
	return pErr == nil && ok && mp != nil
}

func txSpendsOutpoint(tx *transaction.Transaction, srcID string, vout uint32) bool {
	for _, sin := range tx.Inputs {
		if sin != nil && sin.SourceTXID != nil && strings.EqualFold(sin.SourceTXID.String(), srcID) && sin.SourceTxOutIndex == vout {
			return true
		}
	}
	return false
}

func (m *Monitor) shouldAttemptUnfail(txid string, now time.Time) bool {
	if m.backoff == nil {
		return true
	}
	return m.backoff.ShouldAttempt(txid, now)
}

func (m *Monitor) recordUnfailBackoff(txid string, now time.Time) {
	if m.backoff != nil {
		m.backoff.RecordFailure(txid, now)
	}
}

func (m *Monitor) clearUnfailBackoff(txid string) {
	if m.backoff != nil {
		m.backoff.Clear(txid)
	}
}

type wocUnspentResp struct {
	Result []struct {
		TxHash string `json:"tx_hash"`
		TxPos  uint32 `json:"tx_pos"`
		Value  uint64 `json:"value"`
		Height uint32 `json:"height"`
	} `json:"result"`
}

// SyncFundAddress performs a rate-limited scan (honoring cfg.WoC Base/Key/Client and cfg.Chain)
// for external P2PKH deposits sent to Nektar's static FundAddress().
// Indexers are used strictly for discovery: outputs are NEVER pruned from WoC omission or bare
// Spender JSON — only verified spending transaction bytes (recomputed txid + matching input +
// verified unlocking script or mined BUMP) may mark a BasketFunding output spent.
func (m *Monitor) SyncFundAddress(ctx context.Context) (added int, pruned int, err error) {
	if m.engine.cfg.WoC == nil && m.engine.cfg.Chain == nil {
		return 0, 0, nil
	}

	m.mu.Lock()
	if time.Since(m.lastScan) < 5*time.Second {
		m.mu.Unlock()
		return 0, 0, ErrThrottled
	}
	m.lastScan = time.Now()
	m.mu.Unlock()

	var liveOutpoints map[string]bool
	var haveLiveSet bool
	if m.engine.cfg.WoC != nil {
		var sErr error
		added, liveOutpoints, haveLiveSet, sErr = m.scanWoCFundAddress(ctx)
		if sErr != nil {
			return 0, 0, sErr
		}
	}

	// Absorb newly discovered deposits into native BRC-29 "default" and wake FuelKeeper immediately.
	if added > 0 {
		if _, aErr := m.engine.AbsorbFundingBasket(ctx); aErr != nil {
			m.engine.logf("wallet sync: post-deposit absorb warning: %v", aErr)
		} else {
			m.engine.fuel.Wake()
		}
	}

	// Prune externally spent BasketFunding outputs ONLY when verified spending tx bytes prove the spend!
	// Never prune from WoC omission or bare Chain.Spender JSON alone.
	pruned = m.pruneExternallySpentFunding(ctx, liveOutpoints, haveLiveSet)
	return added, pruned, nil
}

func (m *Monitor) scanWoCFundAddress(ctx context.Context) (int, map[string]bool, bool, error) {
	netSeg := "test"
	if m.engine.cfg.Mainnet {
		netSeg = "main"
	}
	if m.engine.cfg.WoC.Network != "" {
		netSeg = m.engine.cfg.WoC.Network
	}
	base := strings.TrimRight(m.engine.cfg.WoC.Base, "/")
	if base == "" {
		base = fmt.Sprintf("https://api.whatsonchain.com/v1/bsv/%s", netSeg)
	}
	urlStr := fmt.Sprintf("%s/address/%s/unspent/all", base, m.engine.FundAddress())
	req, rErr := http.NewRequestWithContext(ctx, http.MethodGet, urlStr, nil)
	if rErr != nil {
		return 0, nil, false, rErr
	}
	if m.engine.cfg.WoC.Key != "" {
		req.Header.Set("Authorization", m.engine.cfg.WoC.Key)
	}
	cli := m.httpCli
	if m.engine.cfg.WoC.Client != nil {
		cli = m.engine.cfg.WoC.Client
	}
	resp, dErr := cli.Do(req)
	if dErr != nil {
		return 0, nil, false, dErr
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
		return 0, nil, false, fmt.Errorf("wallet sync: WoC HTTP %d: %s", resp.StatusCode, string(body))
	}
	var parsed wocUnspentResp
	if jErr := json.NewDecoder(io.LimitReader(resp.Body, 4<<20)).Decode(&parsed); jErr != nil {
		return 0, nil, false, fmt.Errorf("wallet sync: decode WoC unspent: %w", jErr)
	}
	liveOutpoints := make(map[string]bool, len(parsed.Result))
	seenTx := make(map[string]bool)
	added := 0
	for _, u := range parsed.Result {
		if u.TxHash == "" || u.Value == 0 {
			continue
		}
		liveOutpoints[fmt.Sprintf("%s:%d", u.TxHash, u.TxPos)] = true
		if m.engine.HasOutput(ctx, u.TxHash, u.TxPos) || seenTx[u.TxHash] {
			continue
		}
		seenTx[u.TxHash] = true
		res, iErr := m.engine.ImportTxID(ctx, u.TxHash)
		if iErr != nil {
			m.engine.logf("wallet sync: import %s skipped: %v", u.TxHash, iErr)
			continue
		}
		added += res.Outputs
	}
	return added, liveOutpoints, true, nil
}

func (m *Monitor) pruneExternallySpentFunding(ctx context.Context, liveOutpoints map[string]bool, haveLiveSet bool) int {
	if m.engine.cfg.Chain == nil {
		return 0
	}
	outs, oErr := m.engine.provider.OutputsEntity().Read().
		UserID().Equals(m.engine.userID).
		BasketName().Equals(BasketFunding).
		Spendable().Equals(true).
		Find(ctx)
	if oErr != nil {
		return 0
	}
	f := false
	pruned := 0
	for _, o := range outs {
		if o.TxID == nil || *o.TxID == "" || o.SpentBy != nil {
			continue
		}
		if haveLiveSet && liveOutpoints[fmt.Sprintf("%s:%d", *o.TxID, o.Vout)] {
			continue
		}
		spentVerified, vErr := m.engine.verifyOutpointSpent(ctx, *o.TxID, o.Vout, uint64(o.Satoshis), o.LockingScript)
		if vErr != nil || !spentVerified {
			continue
		}
		if uErr := m.engine.provider.OutputsEntity().Update(ctx, &entity.OutputUpdateSpecification{
			ID:        o.ID,
			Spendable: &f,
		}); uErr == nil {
			pruned++
		}
	}
	return pruned
}
