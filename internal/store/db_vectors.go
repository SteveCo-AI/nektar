package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
)

// FragmentVectorRecord stores one fragment's semantic embedding in nektar.sqlite.
// For CLKA private fragments (Encrypted == true), VecBlob is a JSON-encoded lattice.SealedEnvelope;
// for public fragments (Encrypted == false), VecBlob is packed little-endian float32 bytes.
type FragmentVectorRecord struct {
	Shard        string `json:"shard"`
	Seq          int64  `json:"seq"`
	ModelID      string `json:"modelId"`
	Dim          int    `json:"dim"`
	Encrypted    bool   `json:"encrypted"`
	LatticeEpoch uint64 `json:"latticeEpoch"`
	Level        int    `json:"level"`
	Class        string `json:"class"`
	VecBlob      []byte `json:"vecBlob"`
	UpdatedAt    int64  `json:"updatedAt"`
}

func (d *DB) migrateVectors() error {
	const schema = `
CREATE TABLE IF NOT EXISTS fragment_vectors (
	shard         TEXT NOT NULL,
	seq           INTEGER NOT NULL,
	model_id      TEXT NOT NULL,
	dim           INTEGER NOT NULL,
	encrypted     INTEGER NOT NULL DEFAULT 0,
	lattice_epoch INTEGER NOT NULL DEFAULT 0,
	level         INTEGER NOT NULL DEFAULT 0,
	class         TEXT NOT NULL DEFAULT 'general',
	vec_blob      BLOB NOT NULL,
	updated_at    INTEGER NOT NULL,
	PRIMARY KEY (shard, seq)
);
CREATE INDEX IF NOT EXISTS idx_fragment_vectors_model ON fragment_vectors(model_id);
`
	if _, err := d.sql.ExecContext(context.Background(), schema); err != nil {
		return fmt.Errorf("store: migrate fragment_vectors: %w", err)
	}
	// Crash-recovery orphan cleanup: shred any vector row whose fragment was forgotten or removed.
	if _, err := d.sql.ExecContext(context.Background(), `
		DELETE FROM fragment_vectors
		WHERE NOT EXISTS (
			SELECT 1 FROM fragments f
			WHERE f.shard = fragment_vectors.shard AND f.seq = fragment_vectors.seq AND f.forgotten = 0
		)`); err != nil {
		return fmt.Errorf("store: clean orphaned fragment_vectors: %w", err)
	}
	return nil
}

// UpsertFragmentVector persists a vector for (rec.Shard, rec.Seq) ONLY if the fragment still exists
// and has forgotten = 0, preventing a racing background indexer from resurrecting a shredded fragment's vector.
// Returns (true, nil) when persisted, or (false, nil) when skipped because the fragment was forgotten.
func (d *DB) UpsertFragmentVector(rec FragmentVectorRecord) (bool, error) {
	if err := d.CheckOpen(); err != nil {
		return false, err
	}
	if rec.Shard == "" || rec.Seq <= 0 || rec.ModelID == "" || rec.Dim <= 0 || len(rec.VecBlob) == 0 {
		return false, errors.New("store: invalid fragment vector record")
	}
	d.mu.Lock()
	defer d.mu.Unlock()

	var forgotten int
	err := d.sql.QueryRowContext(context.Background(),
		`SELECT forgotten FROM fragments WHERE shard = ? AND seq = ?`,
		rec.Shard, rec.Seq,
	).Scan(&forgotten)
	if errors.Is(err, sql.ErrNoRows) || (err == nil && forgotten != 0) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("store: check fragment before vector upsert: %w", err)
	}

	_, err = d.sql.ExecContext(context.Background(), `
		INSERT INTO fragment_vectors (
			shard, seq, model_id, dim, encrypted, lattice_epoch, level, class, vec_blob, updated_at
		) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT(shard, seq) DO UPDATE SET
			model_id = excluded.model_id,
			dim = excluded.dim,
			encrypted = excluded.encrypted,
			lattice_epoch = excluded.lattice_epoch,
			level = excluded.level,
			class = excluded.class,
			vec_blob = excluded.vec_blob,
			updated_at = excluded.updated_at`,
		rec.Shard, rec.Seq, rec.ModelID, rec.Dim, boolToInt(rec.Encrypted),
		rec.LatticeEpoch, rec.Level, rec.Class, rec.VecBlob, rec.UpdatedAt,
	)
	if err != nil {
		return false, fmt.Errorf("store: upsert fragment_vectors: %w", err)
	}
	return true, nil
}

// GetFragmentVector returns the stored vector row for (shard, seq), or (nil, sql.ErrNoRows) if absent.
func (d *DB) GetFragmentVector(shard string, seq int64) (*FragmentVectorRecord, error) {
	if err := d.CheckOpen(); err != nil {
		return nil, err
	}
	rdb, release := d.rdb()
	defer release()

	var rec FragmentVectorRecord
	var encInt int
	err := rdb.QueryRowContext(context.Background(), `
		SELECT shard, seq, model_id, dim, encrypted, lattice_epoch, level, class, vec_blob, updated_at
		FROM fragment_vectors
		WHERE shard = ? AND seq = ?`, shard, seq).Scan(
		&rec.Shard, &rec.Seq, &rec.ModelID, &rec.Dim, &encInt,
		&rec.LatticeEpoch, &rec.Level, &rec.Class, &rec.VecBlob, &rec.UpdatedAt,
	)
	if err != nil {
		return nil, err
	}
	rec.Encrypted = encInt != 0
	return &rec, nil
}

// DeleteFragmentVector removes a single vector row (also called atomically inside ForgetFragment / ForgetFragmentRow).
func (d *DB) DeleteFragmentVector(shard string, seq int64) error {
	if err := d.CheckOpen(); err != nil {
		return err
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	_, err := d.sql.ExecContext(context.Background(), `DELETE FROM fragment_vectors WHERE shard = ? AND seq = ?`, shard, seq)
	return err
}

// ListFragmentVectorsByModel loads all non-forgotten vector rows matching modelID for startup RAM hydration.
func (d *DB) ListFragmentVectorsByModel(modelID string) ([]FragmentVectorRecord, error) {
	if err := d.CheckOpen(); err != nil {
		return nil, err
	}
	rdb, release := d.rdb()
	defer release()

	rows, err := rdb.QueryContext(context.Background(), `
		SELECT v.shard, v.seq, v.model_id, v.dim, v.encrypted, v.lattice_epoch, v.level, v.class, v.vec_blob, v.updated_at
		FROM fragment_vectors v
		JOIN fragments f ON f.shard = v.shard AND f.seq = v.seq
		WHERE v.model_id = ? AND f.forgotten = 0
		ORDER BY v.shard ASC, v.seq ASC`, modelID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var out []FragmentVectorRecord
	for rows.Next() {
		var rec FragmentVectorRecord
		var encInt int
		if err := rows.Scan(
			&rec.Shard, &rec.Seq, &rec.ModelID, &rec.Dim, &encInt,
			&rec.LatticeEpoch, &rec.Level, &rec.Class, &rec.VecBlob, &rec.UpdatedAt,
		); err != nil {
			return nil, err
		}
		rec.Encrypted = encInt != 0
		rec.VecBlob = append([]byte(nil), rec.VecBlob...)
		out = append(out, rec)
	}
	return out, rows.Err()
}

type fragmentSeqKey struct {
	shard string
	seq   int64
}

func (d *DB) listUnindexedKeys(modelID string, includePrivate bool, limit int) ([]fragmentSeqKey, error) {
	rdb, release := d.rdb()
	defer release()

	privClause := ""
	if !includePrivate {
		privClause = " AND f.lattice_epoch = 0"
	}
	rows, err := rdb.QueryContext(context.Background(), `
		SELECT f.shard, f.seq
		FROM fragments f
		LEFT JOIN fragment_vectors v
			ON v.shard = f.shard AND v.seq = f.seq AND v.model_id = ?
		WHERE f.forgotten = 0
			AND f.borg_group = ''
			AND f.shard NOT IN ('__receipts__', '__deals__', '__policies__', '__ontology__')`+privClause+`
			AND v.shard IS NULL
		ORDER BY f.created_at DESC, f.seq DESC
		LIMIT ?`, modelID, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var keys []fragmentSeqKey
	for rows.Next() {
		var k fragmentSeqKey
		if err := rows.Scan(&k.shard, &k.seq); err != nil {
			return nil, err
		}
		keys = append(keys, k)
	}
	return keys, rows.Err()
}

// ListUnindexedFragments returns up to limit active, non-system, non-Borg fragments that do not yet
// have a vector stored under modelID. When includePrivate is false, CLKA private shards are excluded.
func (d *DB) ListUnindexedFragments(modelID string, includePrivate bool, limit int) ([]FragmentRecord, error) {
	if err := d.CheckOpen(); err != nil {
		return nil, err
	}
	if limit <= 0 {
		limit = 64
	}
	keys, err := d.listUnindexedKeys(modelID, includePrivate, limit)
	if err != nil {
		return nil, err
	}
	out := make([]FragmentRecord, 0, len(keys))
	for _, k := range keys {
		rec, gErr := d.GetFragment(k.shard, k.seq)
		if gErr != nil || rec.Forgotten {
			continue
		}
		out = append(out, rec)
	}
	return out, nil
}

// CountVectorStats returns (indexedForModel, totalEligible, err) for diagnostics (nektar doctor / models status).
func (d *DB) CountVectorStats(modelID string, includePrivate bool) (int, int, error) {
	if err := d.CheckOpen(); err != nil {
		return 0, 0, err
	}
	rdb, release := d.rdb()
	defer release()

	privClause := ""
	if !includePrivate {
		privClause = " AND f.lattice_epoch = 0"
	}
	var total int
	if err := rdb.QueryRowContext(context.Background(), `
		SELECT COUNT(*)
		FROM fragments f
		WHERE f.forgotten = 0
			AND f.borg_group = ''
			AND f.shard NOT IN ('__receipts__', '__deals__', '__policies__', '__ontology__')`+privClause,
	).Scan(&total); err != nil {
		return 0, 0, err
	}
	var indexed int
	if modelID != "" {
		if err := rdb.QueryRowContext(context.Background(), `
			SELECT COUNT(*)
			FROM fragment_vectors v
			JOIN fragments f ON f.shard = v.shard AND f.seq = v.seq
			WHERE v.model_id = ?
				AND f.forgotten = 0
				AND f.borg_group = ''
				AND f.shard NOT IN ('__receipts__', '__deals__', '__policies__', '__ontology__')`+privClause,
			modelID,
		).Scan(&indexed); err != nil {
			return 0, 0, err
		}
	}
	return indexed, total, nil
}
