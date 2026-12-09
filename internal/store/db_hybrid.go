package store

import (
	"context"
	"database/sql"
	"fmt"
	"sort"
	"strings"
	"time"
	"unicode"
)

// FragmentEmbeddingRow stores one int8-quantized vector embedding for a non-encrypted fragment.
type FragmentEmbeddingRow struct {
	Shard     string
	Seq       int64
	ModelID   string
	Dims      int
	VecBlob   []byte
	UpdatedAt int64
}

// MemoryEdgeRow represents one lightweight entity/shard graph edge anchored to (Shard, Seq).
type MemoryEdgeRow struct {
	Shard     string  `json:"shard"`
	Seq       int64   `json:"seq"`
	Subject   string  `json:"subject"`
	Predicate string  `json:"predicate"`
	Object    string  `json:"object"`
	Source    string  `json:"source"` // auto | jevgraph | refines | wikilink
	Weight    float64 `json:"weight"`
	CreatedAt int64   `json:"createdAt"`
}

// GraphHit is one fragment surfaced via 1-hop or 2-hop memory_edges traversal.
type GraphHit struct {
	Shard    string
	Seq      int64
	Hop      int
	Score    float64
	Entities []string
}

// FragmentCoord identifies a fragment coordinate (Shard, Seq).
type FragmentCoord struct {
	Shard string
	Seq   int64
}

const hybridRecallSchema = `
CREATE TABLE IF NOT EXISTS fragment_embeddings (
	shard      TEXT NOT NULL,
	seq        INTEGER NOT NULL,
	model_id   TEXT NOT NULL,
	dims       INTEGER NOT NULL,
	vec_blob   BLOB NOT NULL,
	updated_at INTEGER NOT NULL,
	PRIMARY KEY (shard, seq, model_id)
);
CREATE INDEX IF NOT EXISTS idx_fragment_embeddings_model ON fragment_embeddings(model_id, shard);

CREATE TABLE IF NOT EXISTS memory_edges (
	shard      TEXT NOT NULL,
	seq        INTEGER NOT NULL,
	subject    TEXT NOT NULL,
	predicate  TEXT NOT NULL,
	object     TEXT NOT NULL,
	source     TEXT NOT NULL DEFAULT 'auto',
	weight     REAL NOT NULL DEFAULT 1.0,
	created_at INTEGER NOT NULL,
	PRIMARY KEY (shard, seq, subject, predicate, object)
);
CREATE INDEX IF NOT EXISTS idx_memory_edges_subject ON memory_edges(subject, shard);
CREATE INDEX IF NOT EXISTS idx_memory_edges_object ON memory_edges(object, shard);
CREATE INDEX IF NOT EXISTS idx_memory_edges_shard_seq ON memory_edges(shard, seq);
CREATE INDEX IF NOT EXISTS idx_knowledge_edges_object ON knowledge_edges(object, status);
`

func migrateHybridRecallTx(tx *sql.Tx) error {
	ctx := context.Background()
	if _, err := tx.ExecContext(ctx, hybridRecallSchema); err != nil {
		return fmt.Errorf("store: migrate hybrid recall tables: %w", err)
	}
	if err := ensureFTS5TitleTagsTx(tx); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `
		DELETE FROM fragment_embeddings
		WHERE EXISTS (
			SELECT 1 FROM fragments f
			WHERE f.shard = fragment_embeddings.shard AND f.seq = fragment_embeddings.seq AND f.forgotten = 1
		)`); err != nil {
		return fmt.Errorf("store: clean forgotten fragment_embeddings: %w", err)
	}
	if _, err := tx.ExecContext(ctx, `
		DELETE FROM memory_edges
		WHERE EXISTS (
			SELECT 1 FROM fragments f
			WHERE f.shard = memory_edges.shard AND f.seq = memory_edges.seq AND f.forgotten = 1
		)`); err != nil {
		return fmt.Errorf("store: clean forgotten memory_edges: %w", err)
	}
	// Backfill accepted jevgraph edges into memory_edges idempotently.
	if _, err := tx.ExecContext(ctx, `
		INSERT OR IGNORE INTO memory_edges (shard, seq, subject, predicate, object, source, weight, created_at)
		SELECT ke.shard, ke.seq, LOWER(TRIM(ke.subject)), LOWER(TRIM(ke.predicate)), LOWER(TRIM(ke.object)),
		       'jevgraph',
		       CASE WHEN ke.confidence_bp > 0 THEN MIN(1.0, ke.confidence_bp / 10000.0) ELSE 0.9 END,
		       ke.created_at
		FROM knowledge_edges ke
		JOIN fragments f ON f.shard = ke.shard AND f.seq = ke.seq
		WHERE ke.status = 'accepted' AND f.forgotten = 0 AND f.public_flag = 1 AND COALESCE(f.level, 0) = 0 AND f.borg_group = '' AND COALESCE(f.lattice_epoch, 0) = 0
		  AND TRIM(ke.subject) != '' AND TRIM(ke.object) != ''`); err != nil {
		return fmt.Errorf("store: backfill memory_edges from knowledge_edges: %w", err)
	}
	return nil
}

func ensureFTS5TitleTagsTx(tx *sql.Tx) error {
	ctx := context.Background()
	hasTitle, err := tableHasColumnTx(tx, "fragments_fts", "title")
	if err != nil {
		return fmt.Errorf("store: inspect fragments_fts columns: %w", err)
	}
	if hasTitle {
		return nil
	}
	if _, err := tx.ExecContext(ctx, `DROP TABLE IF EXISTS fragments_fts`); err != nil {
		return fmt.Errorf("store: drop legacy fragments_fts: %w", err)
	}
	if _, err := tx.ExecContext(ctx, `
		CREATE VIRTUAL TABLE fragments_fts USING fts5(
			shard UNINDEXED,
			seq UNINDEXED,
			title,
			tags,
			text,
			tokenize = 'porter unicode61'
		)`); err != nil {
		return fmt.Errorf("store: recreate fragments_fts v2: %w", err)
	}
	rows, err := tx.QueryContext(ctx, `
		SELECT shard, seq, COALESCE(path, ''), COALESCE(class, ''), COALESCE(ontology_id, ''), data, COALESCE(blob_hash, '')
		FROM fragments
		WHERE forgotten = 0 AND public_flag = 1 AND COALESCE(level, 0) = 0 AND borg_group = '' AND COALESCE(lattice_epoch, 0) = 0`)
	if err != nil {
		return fmt.Errorf("store: backfill fragments_fts select: %w", err)
	}
	defer func() { _ = rows.Close() }()
	type ftsSeed struct {
		shard, path, class, ontID, blobHash string
		seq                                 int64
		data                                []byte
	}
	var seeds []ftsSeed
	for rows.Next() {
		var s ftsSeed
		if err := rows.Scan(&s.shard, &s.seq, &s.path, &s.class, &s.ontID, &s.data, &s.blobHash); err != nil {
			return err
		}
		seeds = append(seeds, s)
	}
	if err := rows.Err(); err != nil {
		return err
	}
	if err := rows.Close(); err != nil {
		return err
	}
	for _, s := range seeds {
		data := s.data
		if len(data) == 0 && s.blobHash != "" {
			var raw []byte
			if qErr := tx.QueryRowContext(ctx, `SELECT body_json FROM mem_objects WHERE hash = ? AND kind = 'blob'`, s.blobHash).Scan(&raw); qErr == nil {
				if bp, ok := decodeBlobPayloadLite(raw); ok && !bp.Forgotten && !bp.Redacted {
					data = bp.Inline
				}
			}
		}
		if len(data) == 0 {
			continue
		}
		tags := ExtractIndexTags(s.class, s.ontID, data)
		if _, err := tx.ExecContext(ctx,
			`INSERT INTO fragments_fts (shard, seq, title, tags, text) VALUES (?, ?, ?, ?, ?)`,
			s.shard, s.seq, s.path, tags, string(data),
		); err != nil {
			return fmt.Errorf("store: backfill fragments_fts %s#%d: %w", s.shard, s.seq, err)
		}
	}
	return nil
}

func tableHasColumnTx(tx *sql.Tx, table, column string) (bool, error) {
	rows, err := tx.QueryContext(context.Background(), `PRAGMA table_info(`+table+`)`)
	if err != nil {
		return false, err
	}
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		var cid, notNull, pk int
		var name, typ string
		var dflt sql.NullString
		if err := rows.Scan(&cid, &name, &typ, &notNull, &dflt, &pk); err != nil {
			return false, err
		}
		if strings.EqualFold(name, column) {
			return true, nil
		}
	}
	return false, rows.Err()
}

// ExtractIndexTags builds a space-delimited FTS5 tags string from class, ontology ID, and inline #hashtags.
func ExtractIndexTags(class, ontologyID string, data []byte) string {
	seen := make(map[string]struct{}, 8)
	var tags []string
	add := func(raw string) {
		t := strings.ToLower(strings.TrimSpace(raw))
		if t == "" || t == "general" {
			return
		}
		if _, dup := seen[t]; dup {
			return
		}
		seen[t] = struct{}{}
		tags = append(tags, t)
	}
	add(class)
	add(ontologyID)
	text := string(data)
	for i := 0; i < len(text); i++ {
		if text[i] != '#' {
			continue
		}
		if i > 0 {
			prev := rune(text[i-1])
			if unicode.IsLetter(prev) || unicode.IsDigit(prev) {
				continue
			}
		}
		j := i + 1
		for j < len(text) {
			c := text[j]
			if (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') || c == '_' || c == '-' {
				j++
			} else {
				break
			}
		}
		if j-i-1 >= 2 && j-i-1 <= 48 {
			add(text[i+1 : j])
			if len(tags) >= 24 {
				break
			}
		}
		i = j
	}
	return strings.Join(tags, " ")
}

// SaveFragmentEmbedding persists or updates an int8-quantized embedding for a non-encrypted fragment.
func (d *DB) SaveFragmentEmbedding(row FragmentEmbeddingRow) error {
	if row.Shard == "" || row.Seq <= 0 || row.ModelID == "" || row.Dims <= 0 || len(row.VecBlob) == 0 {
		return nil
	}
	if row.UpdatedAt == 0 {
		row.UpdatedAt = time.Now().Unix()
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	_, err := d.sql.ExecContext(context.Background(), `
		INSERT INTO fragment_embeddings (shard, seq, model_id, dims, vec_blob, updated_at)
		VALUES (?, ?, ?, ?, ?, ?)
		ON CONFLICT(shard, seq, model_id) DO UPDATE SET
			dims = excluded.dims,
			vec_blob = excluded.vec_blob,
			updated_at = excluded.updated_at`,
		row.Shard, row.Seq, row.ModelID, row.Dims, row.VecBlob, row.UpdatedAt,
	)
	return err
}

// ListFragmentEmbeddings returns all active persisted embeddings for modelID (and optional shard).
func (d *DB) ListFragmentEmbeddings(modelID, shard string) ([]FragmentEmbeddingRow, error) {
	if strings.TrimSpace(modelID) == "" {
		return nil, nil
	}
	rdb, release := d.rdb()
	defer release()
	var (
		rows *sql.Rows
		err  error
	)
	if shard != "" {
		rows, err = rdb.QueryContext(context.Background(), `
			SELECT e.shard, e.seq, e.model_id, e.dims, e.vec_blob, e.updated_at
			FROM fragment_embeddings e
			JOIN fragments f ON f.shard = e.shard AND f.seq = e.seq
			WHERE e.model_id = ? AND e.shard = ? AND f.forgotten = 0
			ORDER BY e.seq ASC`, modelID, shard)
	} else {
		rows, err = rdb.QueryContext(context.Background(), `
			SELECT e.shard, e.seq, e.model_id, e.dims, e.vec_blob, e.updated_at
			FROM fragment_embeddings e
			JOIN fragments f ON f.shard = e.shard AND f.seq = e.seq
			WHERE e.model_id = ? AND f.forgotten = 0
			ORDER BY e.shard ASC, e.seq ASC`, modelID)
	}
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var out []FragmentEmbeddingRow
	for rows.Next() {
		var r FragmentEmbeddingRow
		if err := rows.Scan(&r.Shard, &r.Seq, &r.ModelID, &r.Dims, &r.VecBlob, &r.UpdatedAt); err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

// DeleteFragmentEmbeddings removes all model embeddings for (shard, seq).
func (d *DB) DeleteFragmentEmbeddings(shard string, seq int64) error {
	d.mu.Lock()
	defer d.mu.Unlock()
	_, err := d.sql.ExecContext(context.Background(), `DELETE FROM fragment_embeddings WHERE shard = ? AND seq = ?`, shard, seq)
	return err
}

// ListUnembeddedFragments returns active non-forgotten, non-system fragments that do not yet have
// an embedding row for modelID (excluding private fragments unless includePrivate is true).
func (d *DB) ListUnembeddedFragments(modelID string, includePrivate bool, limit int) ([]FragmentRecord, error) {
	if strings.TrimSpace(modelID) == "" {
		return nil, nil
	}
	if limit <= 0 || limit > 500 {
		limit = 64
	}
	rdb, release := d.rdb()
	defer release()

	privFilter := ""
	if !includePrivate {
		privFilter = " AND borg_group = '' AND COALESCE(lattice_epoch, 0) = 0"
	}
	q := `SELECT ` + fragmentSelectCols + `
		FROM fragments
		WHERE forgotten = 0
		  AND substr(shard, 1, 2) != '__'
		  AND substr(shard, 1, 4) != 'sys/'` + privFilter + `
		  AND NOT EXISTS (
		      SELECT 1 FROM fragment_embeddings e
		      WHERE e.shard = fragments.shard AND e.seq = fragments.seq AND e.model_id = ?
		  )
		ORDER BY created_at DESC, seq DESC
		LIMIT ?`
	rows, err := rdb.QueryContext(context.Background(), q, modelID, limit)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var out []FragmentRecord
	for rows.Next() {
		r, err := scanFragment(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	for i := range out {
		hydrateFragment(rdb, &out[i])
	}
	return out, nil
}

// EmbeddingCoverageStats reports how many eligible fragments have persisted embeddings for modelID.
func (d *DB) EmbeddingCoverageStats(modelID string, includePrivate bool) (embedded, totalEligible, totalPrivate int, err error) {
	rdb, release := d.rdb()
	defer release()

	ctx := context.Background()
	if err = rdb.QueryRowContext(ctx, `
		SELECT
			COALESCE(SUM(CASE WHEN (borg_group = '' AND COALESCE(lattice_epoch, 0) = 0) OR ? = 1 THEN 1 ELSE 0 END), 0),
			COALESCE(SUM(CASE WHEN borg_group != '' OR COALESCE(lattice_epoch, 0) > 0 THEN 1 ELSE 0 END), 0)
		FROM fragments
		WHERE forgotten = 0 AND substr(shard, 1, 2) != '__' AND substr(shard, 1, 4) != 'sys/'`,
		boolToInt(includePrivate),
	).Scan(&totalEligible, &totalPrivate); err != nil {
		return 0, 0, 0, err
	}
	if strings.TrimSpace(modelID) == "" {
		return 0, totalEligible, totalPrivate, nil
	}
	if err = rdb.QueryRowContext(ctx, `
		SELECT COUNT(*)
		FROM fragment_embeddings e
		JOIN fragments f ON f.shard = e.shard AND f.seq = e.seq
		WHERE e.model_id = ?
		  AND f.forgotten = 0
		  AND substr(f.shard, 1, 2) != '__' AND substr(f.shard, 1, 4) != 'sys/'
		  AND ((f.borg_group = '' AND COALESCE(f.lattice_epoch, 0) = 0) OR ? = 1)`,
		modelID, boolToInt(includePrivate),
	).Scan(&embedded); err != nil {
		return 0, totalEligible, totalPrivate, err
	}
	return embedded, totalEligible, totalPrivate, nil
}

// PruneOtherModelEmbeddings deletes stored embeddings belonging to models other than keepModelID.
func (d *DB) PruneOtherModelEmbeddings(keepModelID string) (int64, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	res, err := d.sql.ExecContext(context.Background(), `DELETE FROM fragment_embeddings WHERE model_id != ?`, strings.TrimSpace(keepModelID))
	if err != nil {
		return 0, err
	}
	return res.RowsAffected()
}

// ListEmbeddingModels returns the distinct model IDs currently stored in fragment_embeddings.
func (d *DB) ListEmbeddingModels() ([]string, error) {
	rdb, release := d.rdb()
	defer release()
	rows, err := rdb.QueryContext(context.Background(), `SELECT DISTINCT model_id FROM fragment_embeddings ORDER BY model_id ASC`)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var out []string
	for rows.Next() {
		var m string
		if err := rows.Scan(&m); err != nil {
			return nil, err
		}
		out = append(out, m)
	}
	return out, rows.Err()
}

func saveMemoryEdgesTx(tx *sql.Tx, edges []MemoryEdgeRow) error {
	now := time.Now().Unix()
	for _, e := range edges {
		sub := strings.ToLower(strings.TrimSpace(e.Subject))
		pred := strings.ToLower(strings.TrimSpace(e.Predicate))
		obj := strings.ToLower(strings.TrimSpace(e.Object))
		if e.Shard == "" || e.Seq <= 0 || sub == "" || pred == "" || obj == "" {
			continue
		}
		src := strings.TrimSpace(e.Source)
		if src == "" {
			src = "auto"
		}
		w := e.Weight
		if w <= 0 {
			w = 1.0
		}
		ts := e.CreatedAt
		if ts == 0 {
			ts = now
		}
		if _, err := tx.ExecContext(context.Background(), `
			INSERT OR REPLACE INTO memory_edges (shard, seq, subject, predicate, object, source, weight, created_at)
			VALUES (?, ?, ?, ?, ?, ?, ?, ?)`,
			e.Shard, e.Seq, sub, pred, obj, src, w, ts,
		); err != nil {
			return fmt.Errorf("store: save memory_edge %s#%d: %w", e.Shard, e.Seq, err)
		}
	}
	return nil
}

// SaveMemoryEdges persists lightweight recall graph edges inside an active RepoTx atomically.
func (rt *RepoTx) SaveMemoryEdges(edges []MemoryEdgeRow) error {
	return saveMemoryEdgesTx(rt.tx, edges)
}

// SaveMemoryEdges persists lightweight recall graph edges in a standalone SQLite transaction.
func (d *DB) SaveMemoryEdges(edges []MemoryEdgeRow) error {
	if len(edges) == 0 {
		return nil
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	tx, err := d.sql.BeginTx(context.Background(), nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	if err := saveMemoryEdgesTx(tx, edges); err != nil {
		return err
	}
	return tx.Commit()
}

// ListMemoryEdges returns edges anchored to (shard, seq), or all edges in shard when seq <= 0.
func (d *DB) ListMemoryEdges(shard string, seq int64, limit int) ([]MemoryEdgeRow, error) {
	rdb, release := d.rdb()
	defer release()
	if limit <= 0 || limit > 2000 {
		limit = 200
	}
	var (
		rows *sql.Rows
		err  error
	)
	if seq > 0 {
		rows, err = rdb.QueryContext(context.Background(), `
			SELECT shard, seq, subject, predicate, object, source, weight, created_at
			FROM memory_edges WHERE shard = ? AND seq = ? LIMIT ?`, shard, seq, limit)
	} else {
		rows, err = rdb.QueryContext(context.Background(), `
			SELECT shard, seq, subject, predicate, object, source, weight, created_at
			FROM memory_edges WHERE shard = ? ORDER BY seq ASC LIMIT ?`, shard, limit)
	}
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var out []MemoryEdgeRow
	for rows.Next() {
		var r MemoryEdgeRow
		if err := rows.Scan(&r.Shard, &r.Seq, &r.Subject, &r.Predicate, &r.Object, &r.Source, &r.Weight, &r.CreatedAt); err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

// EntitiesForFragments collects distinct subject/object entities attached to the provided fragment coordinates.
func (d *DB) EntitiesForFragments(refs []FragmentCoord, maxEntities int) ([]string, error) {
	if len(refs) == 0 {
		return nil, nil
	}
	if maxEntities <= 0 {
		maxEntities = 32
	}
	rdb, release := d.rdb()
	defer release()

	seen := make(map[string]struct{}, maxEntities)
	out := make([]string, 0, maxEntities)
	for _, ref := range refs {
		if qErr := func() error {
			rows, err := rdb.QueryContext(context.Background(),
				`SELECT subject, object FROM memory_edges WHERE shard = ? AND seq = ? LIMIT 32`, ref.Shard, ref.Seq)
			if err != nil {
				return err
			}
			defer func() { _ = rows.Close() }()
			for rows.Next() {
				var sub, obj string
				if sErr := rows.Scan(&sub, &obj); sErr != nil {
					return sErr
				}
				for _, ent := range []string{sub, obj} {
					if ent == "" {
						continue
					}
					if _, dup := seen[ent]; !dup {
						seen[ent] = struct{}{}
						out = append(out, ent)
					}
				}
			}
			return rows.Err()
		}(); qErr != nil {
			return nil, qErr
		}
		if len(out) >= maxEntities {
			return out[:maxEntities], nil
		}
	}
	return out, nil
}

// TraverseMemoryEdges performs bounded 1-hop and 2-hop undirected entity graph traversal
// over memory_edges, returning active (non-forgotten, non-superseded) fragments ranked by graph proximity.
// When shard is empty, traverses across all non-system shards.
func (d *DB) TraverseMemoryEdges(shard string, seedEntities []string, maxHops int, limit int) ([]GraphHit, error) {
	return d.TraverseMemoryEdgesWithMaxLevel(shard, seedEntities, maxHops, limit, -1)
}

// TraverseMemoryEdgesWithMaxLevel performs bounded 1-hop and 2-hop undirected entity graph traversal
// strictly restricted to fragments with level <= maxLevel when maxLevel >= 0 (§7 / §9 level isolation).
func (d *DB) TraverseMemoryEdgesWithMaxLevel(shard string, seedEntities []string, maxHops int, limit int, maxLevel int) ([]GraphHit, error) {
	seeds := normalizeGraphSeeds(seedEntities, 24)
	if len(seeds) == 0 {
		return nil, nil
	}
	if maxHops < 1 {
		maxHops = 1
	} else if maxHops > 2 {
		maxHops = 2
	}
	if limit <= 0 {
		limit = 50
	}

	rdb, release := d.rdb()
	defer release()

	type aggHit struct {
		shard    string
		seq      int64
		minHop   int
		score    float64
		entities map[string]struct{}
	}
	hits := make(map[FragmentCoord]*aggHit)
	visitedEnts := make(map[string]bool, len(seeds))
	for _, s := range seeds {
		visitedEnts[s] = true
	}

	addHit := func(sh string, seq int64, hop int, weight float64, ent string) {
		k := FragmentCoord{Shard: sh, Seq: seq}
		a, ok := hits[k]
		if !ok {
			a = &aggHit{shard: sh, seq: seq, minHop: hop, entities: make(map[string]struct{})}
			hits[k] = a
		}
		if hop < a.minHop {
			a.minHop = hop
		}
		decay := 1.0
		if hop == 2 {
			decay = 0.5
		}
		a.score += weight * decay
		if ent != "" {
			a.entities[ent] = struct{}{}
		}
	}

	frontier := seeds
	for hop := 1; hop <= maxHops && len(frontier) > 0; hop++ {
		edges, err := queryEdgesByEntities(rdb, shard, frontier, 256, maxLevel)
		if err != nil {
			return nil, err
		}
		nextCounts := make(map[string]int)
		for _, e := range edges {
			matchedEnt := e.Subject
			otherEnt := e.Object
			if !visitedEnts[e.Subject] && visitedEnts[e.Object] {
				matchedEnt = e.Object
				otherEnt = e.Subject
			}
			addHit(e.Shard, e.Seq, hop, e.Weight, matchedEnt)
			if hop < maxHops && otherEnt != "" && !visitedEnts[otherEnt] {
				nextCounts[otherEnt]++
			}
		}
		if hop < maxHops {
			nextFrontier := make([]string, 0, min(len(nextCounts), 24))
			for ent, deg := range nextCounts {
				// Skip super-hub entities (> 64 edges in slice) to prevent hairball drift.
				if deg <= 64 {
					visitedEnts[ent] = true
					nextFrontier = append(nextFrontier, ent)
				}
			}
			sort.Strings(nextFrontier)
			if len(nextFrontier) > 24 {
				nextFrontier = nextFrontier[:24]
			}
			frontier = nextFrontier
		}
	}

	out := make([]GraphHit, 0, len(hits))
	for _, a := range hits {
		ents := make([]string, 0, len(a.entities))
		for e := range a.entities {
			ents = append(ents, e)
		}
		sort.Strings(ents)
		out = append(out, GraphHit{
			Shard:    a.shard,
			Seq:      a.seq,
			Hop:      a.minHop,
			Score:    a.score,
			Entities: ents,
		})
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Score != out[j].Score {
			return out[i].Score > out[j].Score
		}
		if out[i].Hop != out[j].Hop {
			return out[i].Hop < out[j].Hop
		}
		if out[i].Shard != out[j].Shard {
			return out[i].Shard < out[j].Shard
		}
		return out[i].Seq > out[j].Seq
	})
	if len(out) > limit {
		out = out[:limit]
	}
	return out, nil
}

func queryEdgesByEntities(rdb *sql.DB, shard string, entities []string, limit int, maxLevel int) ([]MemoryEdgeRow, error) {
	if len(entities) == 0 {
		return nil, nil
	}
	placeholders := strings.TrimRight(strings.Repeat("?,", len(entities)), ",")
	args := make([]any, 0, len(entities)*2+3)
	for _, e := range entities {
		args = append(args, e)
	}
	for _, e := range entities {
		args = append(args, e)
	}
	shardFilter := `me.shard NOT IN ('__receipts__', '__deals__', '__policies__', '__ontology__', '__identity__', '__access__', '__decisions__', '__revocations__')`
	if shard != "" {
		shardFilter = `me.shard = ?`
		args = append(args, shard)
	}
	levelFilter := "1 = 1"
	if maxLevel >= 0 {
		levelFilter = "COALESCE(f.level, 0) <= ?"
		args = append(args, maxLevel)
	}
	args = append(args, limit)
	q := fmt.Sprintf(`
		SELECT me.shard, me.seq, me.subject, me.predicate, me.object, me.source, me.weight, me.created_at
		FROM memory_edges me
		JOIN fragments f ON f.shard = me.shard AND f.seq = me.seq
		WHERE (me.subject IN (%s) OR me.object IN (%s))
		  AND %s
		  AND %s
		  AND f.forgotten = 0
		  AND NOT EXISTS (
		      SELECT 1 FROM fragments fs
		      WHERE fs.shard = me.shard AND fs.supersedes = me.seq AND fs.forgotten = 0
		  )
		ORDER BY me.weight DESC, me.seq DESC
		LIMIT ?`, placeholders, placeholders, shardFilter, levelFilter)

	rows, err := rdb.QueryContext(context.Background(), q, args...)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var out []MemoryEdgeRow
	for rows.Next() {
		var r MemoryEdgeRow
		if err := rows.Scan(&r.Shard, &r.Seq, &r.Subject, &r.Predicate, &r.Object, &r.Source, &r.Weight, &r.CreatedAt); err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

func normalizeGraphSeeds(seeds []string, capN int) []string {
	seen := make(map[string]struct{}, len(seeds))
	out := make([]string, 0, min(len(seeds), capN))
	for _, raw := range seeds {
		s := strings.ToLower(strings.TrimSpace(raw))
		if len(s) < 2 {
			continue
		}
		if _, dup := seen[s]; dup {
			continue
		}
		seen[s] = struct{}{}
		out = append(out, s)
		if len(out) >= capN {
			break
		}
	}
	return out
}
