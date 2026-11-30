package hub

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"log"
	"strings"
	"time"

	"github.com/bsv-blockchain/go-sdk/chainhash"

	"github.com/kryptokrates/nektar/internal/bstack"
)

// StoredEvent is one durably persisted admitted market output on the Hub.
type StoredEvent struct {
	Seq         int64                `json:"seq"`
	Outpoint    string               `json:"outpoint"`
	Topic       string               `json:"topic"`
	TxID        string               `json:"txid"`
	Vout        uint32               `json:"vout"`
	Kind        bstack.ArtifactKind  `json:"kind"`
	Pub         string               `json:"pub"`
	Domains     []string             `json:"domains"`
	Payload     bstack.MarketPayload `json:"payload"`
	BEEF        []byte               `json:"beef,omitempty"`
	BlockHeight int64                `json:"blockHeight,omitempty"`
	Exp         int64                `json:"exp"`
	AdmittedAt  int64                `json:"admittedAt"`
}

// DomainDensity summarizes live Hub market activity per domain (for Prometheus & Dashboard).
type DomainDensity struct {
	Domain string `json:"domain"`
	Wants  int64  `json:"wants"`
	Offers int64  `json:"offers"`
}

// AppendEvent durably stores an admitted output and returns its monotonic seq and whether it was new.
func (s *Store) AppendEvent(ev StoredEvent) (int64, bool, error) {
	return s.AppendEventWithCarrierClaimCtx(context.Background(), ev, "")
}

// AppendEventCtx durably stores an admitted output with ctx.
func (s *Store) AppendEventCtx(ctx context.Context, ev StoredEvent) (int64, bool, error) {
	return s.AppendEventWithCarrierClaimCtx(ctx, ev, "")
}

// AppendEventWithCarrierClaim atomically claims fundingOutpoint (when non-empty) AND appends/upgrades
// the admitted event inside ONE transaction (or Pebble WAL group-commit batch when fastStore is enabled).
func (s *Store) AppendEventWithCarrierClaim(ev StoredEvent, fundingOutpoint string) (int64, bool, error) {
	return s.AppendEventWithCarrierClaimCtx(context.Background(), ev, fundingOutpoint)
}

// AppendEventWithCarrierClaimCtx atomically claims fundingOutpoint and appends/upgrades the event with ctx.
func (s *Store) AppendEventWithCarrierClaimCtx(ctx context.Context, ev StoredEvent, fundingOutpoint string) (int64, bool, error) {
	if fs := s.fastStore(); fs != nil {
		return fs.AppendEventWithCarrierClaim(ev, fundingOutpoint)
	}
	// Write content-addressed BEEF blob OUTSIDE s.mu so disk temp+rename never blocks SQLite readers/writers!
	blobs := s.BlobStore()
	inlineBEEF, err := persistEventBEEFBlob(ctx, blobs, ev.TxID, ev.BEEF)
	if err != nil {
		return 0, false, err
	}
	doms, _ := json.Marshal(ev.Domains)
	pJSON, err := json.Marshal(ev.Payload)
	if err != nil {
		return 0, false, err
	}
	if ev.AdmittedAt == 0 {
		ev.AdmittedAt = time.Now().UnixMilli()
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	tx, err := s.sql.BeginTx(ctx, nil)
	if err != nil {
		return 0, false, err
	}
	defer func() { _ = tx.Rollback() }()

	if err := claimCarrierOutpointTx(ctx, tx, ev, fundingOutpoint); err != nil {
		return 0, false, err
	}

	var existingSeq int64
	var existingHeight int64
	var existingBEEF []byte
	err = tx.QueryRowContext(ctx, `SELECT seq, COALESCE(block_height, 0), beef FROM hub_events WHERE outpoint = ?`, ev.Outpoint).Scan(&existingSeq, &existingHeight, &existingBEEF)
	if err == nil {
		if len(ev.BEEF) > 0 && (ev.BlockHeight > existingHeight || (ev.BlockHeight > 0 && len(inlineBEEF) > 0 && !bytes.Equal(existingBEEF, inlineBEEF)) || (ev.BlockHeight > 0 && blobs != nil)) {
			if _, uErr := tx.ExecContext(ctx, `UPDATE hub_events SET beef = ?, block_height = ? WHERE outpoint = ?`, inlineBEEF, ev.BlockHeight, ev.Outpoint); uErr != nil {
				return existingSeq, false, uErr
			}
		}
		if err := tx.Commit(); err != nil {
			return existingSeq, false, err
		}
		return existingSeq, false, nil
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return 0, false, err
	}
	res, err := tx.ExecContext(ctx, `
		INSERT INTO hub_events (outpoint, topic, txid, vout, kind, pub, domains_json, payload_json, beef, exp, admitted_at, spent, block_height)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, 0, ?)`,
		ev.Outpoint, ev.Topic, ev.TxID, ev.Vout, string(ev.Kind), ev.Pub, string(doms), pJSON, inlineBEEF, ev.Exp, ev.AdmittedAt, ev.BlockHeight)
	if err != nil {
		return 0, false, err
	}
	seq, err := res.LastInsertId()
	if err != nil {
		return 0, false, err
	}
	if err := tx.Commit(); err != nil {
		return 0, false, err
	}
	return seq, true, nil
}

func persistEventBEEFBlob(ctx context.Context, blobs BlobStore, txid string, rawBEEF []byte) ([]byte, error) {
	if len(rawBEEF) == 0 {
		return nil, nil
	}
	if blobs == nil || txid == "" {
		return rawBEEF, nil
	}
	txHash, _ := chainhash.NewHashFromHex(txid)
	if txHash == nil {
		return rawBEEF, nil
	}
	if pErr := blobs.Put(ctx, *txHash, rawBEEF); pErr != nil {
		return nil, pErr
	}
	return nil, nil
}

func claimCarrierOutpointTx(ctx context.Context, tx *sql.Tx, ev StoredEvent, fundingOutpoint string) error {
	if fundingOutpoint == "" || ev.TxID == "" {
		return nil
	}
	var existingCarrierTx, sweptBy string
	cErr := tx.QueryRowContext(
		ctx,
		`SELECT carrier_txid, swept_by_txid FROM hub_carrier_outpoints WHERE funding_outpoint = ?`,
		fundingOutpoint,
	).Scan(&existingCarrierTx, &sweptBy)
	switch {
	case cErr == nil:
		if sweptBy != "" {
			return ErrCarrierRetracted
		}
		if existingCarrierTx != ev.TxID {
			return ErrCarrierFundingReused
		}
		return nil
	case errors.Is(cErr, sql.ErrNoRows):
		_, iErr := tx.ExecContext(ctx, `
			INSERT INTO hub_carrier_outpoints (funding_outpoint, carrier_txid, carrier_outpoint, topic, swept_by_txid, admitted_at)
			VALUES (?, ?, ?, ?, '', ?)`,
			fundingOutpoint, ev.TxID, ev.Outpoint, ev.Topic, time.Now().UnixMilli())
		return iErr
	default:
		return cErr
	}
}

func hydrateEventBEEF(ctx context.Context, blobs BlobStore, e *StoredEvent) {
	if len(e.BEEF) > 0 || blobs == nil || e.TxID == "" {
		return
	}
	if txHash, err := chainhash.NewHashFromHex(e.TxID); err == nil && txHash != nil {
		if raw, gErr := blobs.Get(ctx, *txHash); gErr == nil && len(raw) > 0 {
			e.BEEF = raw
		}
	}
}

func (s *Store) hydrateEventBEEFLocked(ctx context.Context, e *StoredEvent) {
	hydrateEventBEEF(ctx, s.blobs, e)
}

// LoadEventBEEFByOutpointCtx loads the raw AtomicBEEF for a previously admitted outpoint on demand
// from Pebble fastStore, file-backed BlobStore, or hub_events SQLite without pinning BEEF in RAM.
func (s *Store) LoadEventBEEFByOutpointCtx(ctx context.Context, outpoint, txid string) ([]byte, error) {
	if s == nil {
		return nil, nil
	}
	if fs := s.fastStore(); fs != nil && txid != "" {
		return fs.LoadBEEFByTxID(txid)
	}
	if blobs := s.BlobStore(); blobs != nil && txid != "" {
		if txHash, err := chainhash.NewHashFromHex(txid); err == nil && txHash != nil {
			if raw, gErr := blobs.Get(ctx, *txHash); gErr == nil && len(raw) > 0 {
				return raw, nil
			}
		}
	}
	rdb, release := s.rdb()
	defer release()
	var raw []byte
	err := rdb.QueryRowContext(ctx, `SELECT beef FROM hub_events WHERE outpoint = ?`, outpoint).Scan(&raw)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	return raw, err
}

// FindEventTopicByOutpoint reports whether an outpoint was previously admitted and whether it is spent.
func (s *Store) FindEventTopicByOutpoint(outpoint string) (topic string, spent bool, found bool, err error) {
	return s.FindEventTopicByOutpointCtx(context.Background(), outpoint)
}

// FindEventTopicByOutpointCtx reports whether an outpoint was previously admitted with ctx.
func (s *Store) FindEventTopicByOutpointCtx(ctx context.Context, outpoint string) (topic string, spent bool, found bool, err error) {
	if fs := s.fastStore(); fs != nil {
		return fs.FindEventTopicByOutpoint(outpoint)
	}
	rdb, release := s.rdb()
	defer release()
	var sp int
	err = rdb.QueryRowContext(ctx, `SELECT topic, spent FROM hub_events WHERE outpoint = ?`, outpoint).Scan(&topic, &sp)
	if errors.Is(err, sql.ErrNoRows) {
		return "", false, false, nil
	}
	if err != nil {
		return "", false, false, err
	}
	return topic, sp != 0, true, nil
}

// MarkOutpointSpent marks a previously admitted Hub event outpoint as spent so it is excluded from active scans.
func (s *Store) MarkOutpointSpent(outpoint string) (string, bool, error) {
	return s.MarkOutpointSpentCtx(context.Background(), outpoint)
}

// MarkOutpointSpentCtx marks a previously admitted Hub event outpoint as spent with ctx.
func (s *Store) MarkOutpointSpentCtx(ctx context.Context, outpoint string) (string, bool, error) {
	if fs := s.fastStore(); fs != nil {
		return fs.MarkOutpointSpent(outpoint)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	var topic string
	var sp int
	err := s.sql.QueryRowContext(ctx, `SELECT topic, spent FROM hub_events WHERE outpoint = ?`, outpoint).Scan(&topic, &sp)
	if errors.Is(err, sql.ErrNoRows) {
		return "", false, nil
	}
	if err != nil {
		return "", false, err
	}
	if sp == 0 {
		if _, err := s.sql.ExecContext(ctx, `UPDATE hub_events SET spent = 1 WHERE outpoint = ?`, outpoint); err != nil {
			return "", false, err
		}
	}
	return topic, true, nil
}

// EvictEventsFromHeight removes all persisted Hub events anchored at block_height >= forkHeight
// (triggered on verified chain reorgs) and returns the evicted events so lookup services can evict them too.
func (s *Store) EvictEventsFromHeight(forkHeight uint32) ([]StoredEvent, error) {
	return s.EvictEventsFromHeightCtx(context.Background(), forkHeight)
}

// EvictEventsFromHeightCtx removes persisted Hub events at block_height >= forkHeight with ctx.
func (s *Store) EvictEventsFromHeightCtx(ctx context.Context, forkHeight uint32) ([]StoredEvent, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	rows, err := s.sql.QueryContext(ctx, `
		SELECT seq, outpoint, topic, txid, vout, kind, pub, domains_json, payload_json, beef, block_height, exp, admitted_at
		FROM hub_events WHERE block_height >= ? AND block_height > 0`, forkHeight)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var evicted []StoredEvent
	for rows.Next() {
		var e StoredEvent
		var kindStr, domJSON string
		var pJSON []byte
		if err := rows.Scan(&e.Seq, &e.Outpoint, &e.Topic, &e.TxID, &e.Vout, &kindStr, &e.Pub, &domJSON, &pJSON, &e.BEEF, &e.BlockHeight, &e.Exp, &e.AdmittedAt); err != nil {
			rows.Close()
			return nil, err
		}
		e.Kind = bstack.ArtifactKind(kindStr)
		_ = json.Unmarshal([]byte(domJSON), &e.Domains)
		_ = json.Unmarshal(pJSON, &e.Payload)
		s.hydrateEventBEEFLocked(ctx, &e)
		evicted = append(evicted, e)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return nil, err
	}
	rows.Close()
	if len(evicted) > 0 {
		if _, err := s.sql.ExecContext(ctx, `DELETE FROM hub_events WHERE block_height >= ? AND block_height > 0`, forkHeight); err != nil {
			return nil, err
		}
	}
	return evicted, nil
}

// LatestSeq returns the highest monotonic sequence number persisted in hub_events (0 if empty).
func (s *Store) LatestSeq() int64 {
	return s.LatestSeqCtx(context.Background())
}

// LatestSeqCtx returns the highest monotonic sequence number persisted in hub_events with ctx.
func (s *Store) LatestSeqCtx(ctx context.Context) int64 {
	if fs := s.fastStore(); fs != nil {
		return fs.LatestSeq()
	}
	rdb, release := s.rdb()
	defer release()
	var latest int64
	_ = rdb.QueryRowContext(ctx, `SELECT COALESCE(MAX(seq), 0) FROM hub_events`).Scan(&latest)
	return latest
}

// EventsSince loads unexpired events with seq > cursor ordered ascending (for SSE resume & poll floor).
func (s *Store) EventsSince(cursor int64, domainFilter []string, limit int) ([]StoredEvent, error) {
	ev, _, _, err := s.EventsSinceScannedCtx(context.Background(), cursor, domainFilter, limit)
	return ev, err
}

// EventsSinceCtx loads unexpired events with seq > cursor with ctx.
func (s *Store) EventsSinceCtx(ctx context.Context, cursor int64, domainFilter []string, limit int) ([]StoredEvent, error) {
	ev, _, _, err := s.EventsSinceScannedCtx(ctx, cursor, domainFilter, limit)
	return ev, err
}

// EventsSinceScanned loads up to `limit` raw rows with seq > cursor, applies optional domainFilter,
// and returns the matched events PLUS the highest raw SQLite seq scanned and raw row count so
// callers can paginate past non-matching domain windows without truncating backlog replay.
func (s *Store) EventsSinceScanned(cursor int64, domainFilter []string, limit int) (events []StoredEvent, nextCursor int64, rawCount int, err error) {
	return s.EventsSinceScannedCtx(context.Background(), cursor, domainFilter, limit)
}

// EventsSinceScannedCtx loads up to `limit` raw rows with seq > cursor with ctx.
func (s *Store) EventsSinceScannedCtx(ctx context.Context, cursor int64, domainFilter []string, limit int) (events []StoredEvent, nextCursor int64, rawCount int, err error) {
	if fs := s.fastStore(); fs != nil {
		evs, fErr := fs.ListEventsSince(cursor, domainFilter, limit)
		if fErr != nil {
			return nil, cursor, 0, fErr
		}
		out := make([]StoredEvent, 0, len(evs))
		next := cursor
		for _, m := range evs {
			if m.Seq > next {
				next = m.Seq
			}
			out = append(out, StoredEvent{
				Seq:        m.Seq,
				Topic:      m.Topic,
				TxID:       m.TxID,
				Vout:       m.Vout,
				Kind:       m.Payload.Kind,
				Payload:    m.Payload,
				BEEF:       m.BEEF,
				AdmittedAt: m.AdmittedAt,
			})
		}
		return out, next, len(out), nil
	}
	blobs := s.BlobStore()
	rdb, release := s.rdb()
	defer release()
	if limit <= 0 || limit > 1000 {
		limit = 200
	}
	nowMs := time.Now().UnixMilli()
	rows, err := rdb.QueryContext(ctx, `
		SELECT seq, outpoint, topic, txid, vout, kind, pub, domains_json, payload_json, beef, COALESCE(block_height, 0), exp, admitted_at
		FROM hub_events
		WHERE seq > ? AND spent = 0 AND (exp = 0 OR exp > ?)
		ORDER BY seq ASC LIMIT ?`, cursor, nowMs, limit)
	if err != nil {
		return nil, cursor, 0, err
	}
	defer rows.Close()
	wantDom := make(map[string]bool, len(domainFilter))
	for _, d := range domainFilter {
		if d = strings.ToLower(strings.TrimSpace(d)); d != "" {
			wantDom[d] = true
		}
	}
	nextCursor = cursor
	var out []StoredEvent
	for rows.Next() {
		var e StoredEvent
		var kindStr, domJSON string
		var pJSON []byte
		if err := rows.Scan(&e.Seq, &e.Outpoint, &e.Topic, &e.TxID, &e.Vout, &kindStr, &e.Pub, &domJSON, &pJSON, &e.BEEF, &e.BlockHeight, &e.Exp, &e.AdmittedAt); err != nil {
			return nil, nextCursor, rawCount, err
		}
		rawCount++
		if e.Seq > nextCursor {
			nextCursor = e.Seq
		}
		e.Kind = bstack.ArtifactKind(kindStr)
		if e.Kind == "module" {
			continue
		}
		_ = json.Unmarshal([]byte(domJSON), &e.Domains)
		_ = json.Unmarshal(pJSON, &e.Payload)
		if len(wantDom) > 0 && !matchesAnyDomain(e.Domains, wantDom) {
			continue
		}
		hydrateEventBEEF(ctx, blobs, &e)
		out = append(out, e)
	}
	return out, nextCursor, rawCount, rows.Err()
}

func storedEventMatchesTopicFilter(e StoredEvent, wantTopic map[string]bool) string {
	if len(wantTopic) == 0 {
		return e.Topic
	}
	if wantTopic[e.Topic] {
		return e.Topic
	}
	if strings.HasPrefix(e.Topic, "tm_nektar_") && e.Payload.Kind != "" {
		// Derive network prefix from stored topic ("tm_nektar_<net>_...") so dynamic dom_/ont_
		// subscribers match co-submitted market events without duplicate SQLite rows.
		rest := strings.TrimPrefix(e.Topic, "tm_nektar_")
		netName, _, ok := strings.Cut(rest, "_")
		if ok && netName != "" {
			for wt := range wantTopic {
				if strings.HasPrefix(wt, "tm_nektar_"+netName+"_") && bstack.TopicMatchesPayload(netName, wt, e.Payload) {
					return wt
				}
			}
		}
	}
	return ""
}

func matchesAnyDomain(doms []string, want map[string]bool) bool {
	for _, d := range doms {
		if want[strings.ToLower(strings.TrimSpace(d))] {
			return true
		}
	}
	return false
}

// PruneExpired deletes expired ads from hub_events and garbage-collects unreferenced fileblobs.
func (s *Store) PruneExpired(nowMs int64) (int64, error) {
	ctx := context.Background()
	blobs := s.BlobStore()
	s.mu.Lock()
	var expiredTxIDs []string
	if blobs != nil {
		expiredTxIDs = s.listExpiredTxIDsLocked(ctx, nowMs)
	}
	res, err := s.sql.ExecContext(ctx, `DELETE FROM hub_events WHERE exp > 0 AND exp < ?`, nowMs)
	if err != nil {
		s.mu.Unlock()
		return 0, err
	}
	n, _ := res.RowsAffected()
	var deleteHashes []chainhash.Hash
	if blobs != nil && len(expiredTxIDs) > 0 {
		for _, tid := range expiredTxIDs {
			var rem int
			if s.sql.QueryRowContext(ctx, `SELECT 1 FROM hub_events WHERE txid = ? LIMIT 1`, tid).Scan(&rem) == sql.ErrNoRows {
				if h, hErr := chainhash.NewHashFromHex(tid); hErr == nil && h != nil {
					deleteHashes = append(deleteHashes, *h)
				}
			}
		}
	}
	s.mu.Unlock()

	for _, h := range deleteHashes {
		if dErr := blobs.Delete(ctx, h); dErr != nil {
			log.Printf("hub store: delete expired blob %s: %v", h.String(), dErr)
		}
	}
	return n, nil
}

func (s *Store) listExpiredTxIDsLocked(ctx context.Context, nowMs int64) []string {
	rows, qErr := s.sql.QueryContext(ctx, `SELECT DISTINCT txid FROM hub_events WHERE exp > 0 AND exp < ? AND txid != '' LIMIT 5000`, nowMs)
	if qErr != nil {
		return nil
	}
	defer func() { _ = rows.Close() }()
	var expiredTxIDs []string
	for rows.Next() {
		var tid string
		if rows.Scan(&tid) == nil && tid != "" {
			expiredTxIDs = append(expiredTxIDs, tid)
		}
	}
	if rErr := rows.Err(); rErr != nil {
		log.Printf("hub store: iter expired txids: %v", rErr)
	}
	return expiredTxIDs
}

// Carrier journal errors enforcing 1BSV Paper 011 §6 (one funding output admits at most one carrier,
// and a mined kill-switch sweep permanently retracts the carrier across restarts).
var (
	ErrCarrierFundingReused = errors.New("hub: carrier funding outpoint already consumed by another carrier")
	ErrCarrierRetracted     = errors.New("hub: carrier funding outpoint was retracted by kill-switch sweep")
)

// ClaimCarrierFundingOutpoint atomically binds fundingOutpoint to carrierTxID on topic.
// Returns nil on first claim or idempotent replay of the exact same carrierTxID.
// Returns ErrCarrierRetracted if a kill-switch sweep already spent fundingOutpoint, or
// ErrCarrierFundingReused if a different carrierTxID previously claimed fundingOutpoint.
func (s *Store) ClaimCarrierFundingOutpoint(fundingOutpoint, carrierTxID, carrierOutpoint, topic string) error {
	ctx := context.Background()
	if fundingOutpoint == "" || carrierTxID == "" {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	var existingTx, sweptBy string
	err := s.sql.QueryRowContext(
		ctx,
		`SELECT carrier_txid, swept_by_txid FROM hub_carrier_outpoints WHERE funding_outpoint = ?`,
		fundingOutpoint,
	).Scan(&existingTx, &sweptBy)
	if err == nil {
		if sweptBy != "" {
			return ErrCarrierRetracted
		}
		if existingTx != carrierTxID {
			return ErrCarrierFundingReused
		}
		return nil
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	_, err = s.sql.ExecContext(ctx, `
		INSERT INTO hub_carrier_outpoints (funding_outpoint, carrier_txid, carrier_outpoint, topic, swept_by_txid, admitted_at)
		VALUES (?, ?, ?, ?, '', ?)`,
		fundingOutpoint, carrierTxID, carrierOutpoint, topic, time.Now().UnixMilli())
	return err
}

// MarkCarrierFundingSwept records a verified mineable kill-switch sweep spending fundingOutpoint,
// marks any previously admitted carrier in hub_events as spent=1 so it is dropped from active
// lookups/sync, and returns the retracted carrier outpoint & topic if one was present.
// Even if no carrier was seen yet, a tombstone row is persisted so a late carrier is refused.
func (s *Store) MarkCarrierFundingSwept(fundingOutpoint, sweepTxID string) (carrierOutpoint, topic string, hadCarrier bool, err error) {
	return s.MarkCarrierFundingSweptCtx(context.Background(), fundingOutpoint, sweepTxID)
}

// MarkCarrierFundingSweptCtx records a verified mineable kill-switch sweep with ctx.
func (s *Store) MarkCarrierFundingSweptCtx(ctx context.Context, fundingOutpoint, sweepTxID string) (carrierOutpoint, topic string, hadCarrier bool, err error) {
	if fundingOutpoint == "" || sweepTxID == "" {
		return "", "", false, nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	var existingTx string
	err = s.sql.QueryRowContext(
		ctx,
		`SELECT carrier_txid, carrier_outpoint, topic FROM hub_carrier_outpoints WHERE funding_outpoint = ?`,
		fundingOutpoint,
	).Scan(&existingTx, &carrierOutpoint, &topic)
	if errors.Is(err, sql.ErrNoRows) {
		_, err = s.sql.ExecContext(ctx, `
			INSERT INTO hub_carrier_outpoints (funding_outpoint, carrier_txid, carrier_outpoint, topic, swept_by_txid, admitted_at)
			VALUES (?, '', '', '', ?, ?)`,
			fundingOutpoint, sweepTxID, time.Now().UnixMilli())
		return "", "", false, err
	}
	if err != nil {
		return "", "", false, err
	}
	if _, err := s.sql.ExecContext(
		ctx,
		`UPDATE hub_carrier_outpoints SET swept_by_txid = ? WHERE funding_outpoint = ?`,
		sweepTxID, fundingOutpoint,
	); err != nil {
		return "", "", false, err
	}
	if carrierOutpoint != "" {
		if _, err := s.sql.ExecContext(ctx, `UPDATE hub_events SET spent = 1 WHERE outpoint = ?`, carrierOutpoint); err != nil {
			return "", "", false, err
		}
		return carrierOutpoint, topic, true, nil
	}
	return "", "", false, nil
}

// EventsInRange loads unexpired active events with seq >= fromSeq AND seq <= toSeq (ordered ascending)
// for BRC-149 Application-Layer Object Plane NACK repair.
func (s *Store) EventsInRange(fromSeq, toSeq int64, topics []string, limit int) ([]StoredEvent, error) {
	ev, _, _, err := s.EventsInRangeScannedCtx(context.Background(), fromSeq, toSeq, topics, limit)
	return ev, err
}

// EventsInRangeCtx loads unexpired active events in [fromSeq, toSeq] with ctx.
func (s *Store) EventsInRangeCtx(ctx context.Context, fromSeq, toSeq int64, topics []string, limit int) ([]StoredEvent, error) {
	ev, _, _, err := s.EventsInRangeScannedCtx(ctx, fromSeq, toSeq, topics, limit)
	return ev, err
}

// EventsInRangeScanned loads up to `limit` raw rows with seq in [fromSeq, toSeq], applies optional
// topic filtering, and returns the matched events PLUS the highest raw SQLite seq scanned and raw row count
// so BRC-149 plane backfill can paginate past 500 frames and non-matching topics without truncation.
func (s *Store) EventsInRangeScanned(fromSeq, toSeq int64, topics []string, limit int) (events []StoredEvent, nextSeq int64, rawCount int, err error) {
	return s.EventsInRangeScannedCtx(context.Background(), fromSeq, toSeq, topics, limit)
}

// EventsInRangeScannedCtx loads up to `limit` raw rows with seq in [fromSeq, toSeq] with ctx.
func (s *Store) EventsInRangeScannedCtx(ctx context.Context, fromSeq, toSeq int64, topics []string, limit int) (events []StoredEvent, nextSeq int64, rawCount int, err error) {
	if fs := s.fastStore(); fs != nil {
		return fs.EventsInRangeScanned(fromSeq, toSeq, topics, limit)
	}
	blobs := s.BlobStore()
	rdb, release := s.rdb()
	defer release()
	if fromSeq < 1 {
		fromSeq = 1
	}
	if toSeq < fromSeq {
		return nil, fromSeq - 1, 0, nil
	}
	if limit <= 0 || limit > 1000 {
		limit = 200
	}
	nowMs := time.Now().UnixMilli()
	rows, err := rdb.QueryContext(ctx, `
		SELECT seq, outpoint, topic, txid, vout, kind, pub, domains_json, payload_json, beef, COALESCE(block_height, 0), exp, admitted_at
		FROM hub_events
		WHERE seq >= ? AND seq <= ? AND spent = 0 AND (exp = 0 OR exp > ?)
		ORDER BY seq ASC LIMIT ?`, fromSeq, toSeq, nowMs, limit)
	if err != nil {
		return nil, fromSeq - 1, 0, err
	}
	defer rows.Close()
	wantTopic := make(map[string]bool, len(topics))
	for _, t := range topics {
		if t = strings.TrimSpace(t); t != "" {
			wantTopic[t] = true
		}
	}
	nextSeq = fromSeq - 1
	var out []StoredEvent
	for rows.Next() {
		var e StoredEvent
		var kindStr, domJSON string
		var pJSON []byte
		if err := rows.Scan(&e.Seq, &e.Outpoint, &e.Topic, &e.TxID, &e.Vout, &kindStr, &e.Pub, &domJSON, &pJSON, &e.BEEF, &e.BlockHeight, &e.Exp, &e.AdmittedAt); err != nil {
			return nil, nextSeq, rawCount, err
		}
		rawCount++
		if e.Seq > nextSeq {
			nextSeq = e.Seq
		}
		e.Kind = bstack.ArtifactKind(kindStr)
		_ = json.Unmarshal([]byte(domJSON), &e.Domains)
		_ = json.Unmarshal(pJSON, &e.Payload)
		matchedTopic := storedEventMatchesTopicFilter(e, wantTopic)
		if len(wantTopic) > 0 && matchedTopic == "" {
			continue
		}
		if matchedTopic != "" {
			e.Topic = matchedTopic
		}
		hydrateEventBEEF(ctx, blobs, &e)
		out = append(out, e)
	}
	return out, nextSeq, rawCount, rows.Err()
}

// DomainDensityStats counts unexpired wants and offers per domain on this Hub.
func (s *Store) DomainDensityStats() ([]DomainDensity, error) {
	rdb, release := s.rdb()
	defer release()
	nowMs := time.Now().UnixMilli()
	rows, err := rdb.QueryContext(context.Background(), `SELECT kind, domains_json FROM hub_events WHERE spent = 0 AND (exp = 0 OR exp > ?) AND kind IN ('want', 'offer')`, nowMs)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	counts := make(map[string]*DomainDensity)
	for rows.Next() {
		var kind, domJSON string
		if err := rows.Scan(&kind, &domJSON); err != nil {
			return nil, err
		}
		var doms []string
		_ = json.Unmarshal([]byte(domJSON), &doms)
		for _, d := range doms {
			d = strings.ToLower(strings.TrimSpace(d))
			if d == "" {
				continue
			}
			c, ok := counts[d]
			if !ok {
				c = &DomainDensity{Domain: d}
				counts[d] = c
			}
			switch kind {
			case "want":
				c.Wants++
			case "offer":
				c.Offers++
			}
		}
	}
	out := make([]DomainDensity, 0, len(counts))
	for _, c := range counts {
		out = append(out, *c)
	}
	return out, rows.Err()
}
