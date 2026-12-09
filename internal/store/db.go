package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	lru "github.com/hashicorp/golang-lru/v2"
	_ "modernc.org/sqlite"

	"github.com/kryptokrates/nektar/internal/core"
)

// FragmentRecord is one persisted append-only row in a memory repo / shard.
type FragmentRecord struct {
	Shard          string `json:"shard"`
	Seq            int64  `json:"seq"`
	HDP            string `json:"hdp"`
	Leaf           string `json:"leaf"`
	PrevLeaf       string `json:"prevLeaf,omitempty"`
	ChainHash      string `json:"chainHash,omitempty"`
	Data           []byte `json:"data,omitempty"`
	Ciphertext     []byte `json:"ciphertext,omitempty"`
	KeyedMeta      []byte `json:"keyedMeta,omitempty"` // BRC-369 Borg or CLKA sealed envelope metadata
	Provenance     []byte `json:"provenance"`
	Level          int    `json:"level"`
	Class          string `json:"class"`
	BorgGroup      string `json:"borgGroup,omitempty"`
	BorgEpoch      int64  `json:"borgEpoch,omitempty"`
	LatticeEpoch   uint64 `json:"latticeEpoch,omitempty"`
	Public         bool   `json:"public,omitempty"`
	BatchN         int64  `json:"batchN"`
	LeafIndex      int    `json:"leafIndex"`
	AnchorTxID     string `json:"anchorTxid,omitempty"`
	Supersedes     int64  `json:"supersedes,omitempty"`
	Forgotten      bool   `json:"forgotten,omitempty"`
	Tainted        bool   `json:"tainted,omitempty"`
	CreatedAt      int64  `json:"createdAt"`
	Path           string `json:"path,omitempty"`
	MediaType      string `json:"mediaType,omitempty"`
	ChirpURL       string `json:"chirpUrl,omitempty"`
	ContentSHA256  string `json:"contentSha256,omitempty"`
	MPERoot        string `json:"mpeRoot,omitempty"`
	CommitHash     string `json:"commitHash,omitempty"`
	TransitionHash string `json:"transitionHash,omitempty"`
	BlobHash       string `json:"blobHash,omitempty"`
	Distilled      bool   `json:"distilled,omitempty"`
	OntologyID     string `json:"ontologyId,omitempty"`
	TriplesJSON    []byte `json:"triplesJson,omitempty"`
	ZKLeaf         string `json:"zkLeaf,omitempty"`
	ZKIndex        int    `json:"zkIndex,omitempty"`
}

// BatchAnchor tracks one closed & anchored batch for a shard.
type BatchAnchor struct {
	Shard         string `json:"shard"`
	ShardID       string `json:"shardId"`
	N             int64  `json:"n"`
	Size          int    `json:"size"`
	RootHex       string `json:"R"`
	ChainedHex    string `json:"Rp"`
	StateHash     string `json:"stateHash,omitempty"`
	MmrRoot       string `json:"mmrRoot,omitempty"`
	ZKRoot        string `json:"zkRoot,omitempty"`
	BatchMetaJSON []byte `json:"batchMetaJson,omitempty"`
	TxID          string `json:"txid"`
	Beef          []byte `json:"beef,omitempty"`
	Settled       bool   `json:"settled"`
	BlockHeight   int64  `json:"blockHeight"`
	CreatedAt     int64  `json:"createdAt"`
}

// PendingAnchor tracks an in-flight shard anchor batch persisted BEFORE broadcast
// so a crash between broadcast and RecordBatchAnchor is recoverable on restart.
type PendingAnchor struct {
	Shard         string  `json:"shard"`
	N             int64   `json:"n"`
	Kind          string  `json:"kind,omitempty"` // "append" (default) | "rotate"
	Seqs          []int64 `json:"seqs"`
	RootHex       string  `json:"R"`
	ChainedHex    string  `json:"Rp"`
	StateHash     string  `json:"stateHash,omitempty"`
	MmrRoot       string  `json:"mmrRoot,omitempty"`
	ZKRoot        string  `json:"zkRoot,omitempty"`
	BatchMetaJSON []byte  `json:"batchMetaJson,omitempty"`
	TxID          string  `json:"txid,omitempty"`
	Beef          []byte  `json:"beef,omitempty"`
	CreatedAt     int64   `json:"createdAt"`
}

// ReceiptRecord indexes one committed nektarr1.* receipt by hash.
type ReceiptRecord struct {
	ReceiptHash string `json:"receiptHash"`
	ShardSeq    int64  `json:"shardSeq"`
	BodyJSON    []byte `json:"bodyJson"`
	AnchorTxID  string `json:"anchorTxid,omitempty"`
	CreatedAt   int64  `json:"createdAt"`
}

// CitationEdge links a source (shard, seq) to a committed receipt hash for AGT-006 correction loops.
type CitationEdge struct {
	Shard       string `json:"shard"`
	Seq         int64  `json:"seq"`
	ReceiptHash string `json:"receiptHash"`
}

// DB wraps pure-Go SQLite (modernc.org/sqlite, zero CGO) for all Nektar v0.1 local state.
type DB struct {
	mu          sync.Mutex
	sql         *sql.DB
	readSQL     *sql.DB
	path        string
	policyEpoch atomic.Uint64
	trustEpoch  atomic.Uint64
	busyErrors  atomic.Uint64
	repReadHook atomic.Pointer[func()]
	trustCache  *lru.Cache[string, cachedTrustItem]
	closed      atomic.Bool
}

// SetReputationReadHook registers (or clears when fn == nil) a lazy pre-read flush callback
// invoked before reading computed `reputation_6d` rows so debounced EigenTrust batching remains
// 100% linearizable to direct DB readers.
func (d *DB) SetReputationReadHook(fn func()) {
	if d == nil {
		return
	}
	if fn == nil {
		d.repReadHook.Store(nil)
		return
	}
	d.repReadHook.Store(&fn)
}

func (d *DB) invokeReputationReadHook() {
	if d == nil {
		return
	}
	if fnPtr := d.repReadHook.Load(); fnPtr != nil && *fnPtr != nil {
		(*fnPtr)()
	}
}

// BusyErrorCount returns the number of SQLITE_BUSY / lock-timeout errors that escaped busy_timeout.
func (d *DB) BusyErrorCount() uint64 {
	if d == nil {
		return 0
	}
	return d.busyErrors.Load()
}

// PolicyEpoch returns a monotonically increasing epoch bumped whenever operator_policies,
// market_kill_switch, or daily market spend mutates in SQLite (enabling 0-SQLite-read Policy.Refresh fast paths).
func (d *DB) PolicyEpoch() uint64 {
	if d == nil {
		return 0
	}
	return d.policyEpoch.Load()
}

// BumpPolicyEpoch increments the policy epoch counter.
func (d *DB) BumpPolicyEpoch() {
	if d != nil {
		d.policyEpoch.Add(1)
	}
}

// CheckOpen fails closed if the underlying SQLite handle has been closed.
func (d *DB) CheckOpen() error {
	if d == nil || d.sql == nil || d.closed.Load() {
		return errors.New("store: database is closed")
	}
	return nil
}

// Open initializes (or opens in-memory if path == ":memory:") the Nektar SQLite store
// with a single serialized WAL writer connection plus a 4-connection read-only WAL reader pool.
func Open(path string) (*DB, error) {
	if path == "" {
		path = ":memory:"
	}
	if path != ":memory:" {
		if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
			return nil, fmt.Errorf("store: mkdir: %w", err)
		}
	}
	lowMem := strings.TrimSpace(os.Getenv("NEKTAR_LOW_MEM")) == "1"
	writerCacheKB := -16000
	readerCacheKB := -4000
	mmapBytes := 67108864
	if lowMem {
		writerCacheKB = -8000
		readerCacheKB = -2000
		mmapBytes = 0
	}
	dsn := ":memory:?_pragma=foreign_keys(ON)&_pragma=busy_timeout(5000)&_pragma=temp_store(MEMORY)&_pragma=cache_size(-8000)"
	if path != ":memory:" {
		dsn = fmt.Sprintf(
			"file:%s?_pragma=journal_mode(WAL)&_pragma=busy_timeout(5000)&_pragma=synchronous(NORMAL)&_pragma=foreign_keys(ON)&_pragma=cache_size(%d)&_pragma=temp_store(MEMORY)&_pragma=mmap_size(%d)&_pragma=wal_autocheckpoint(4000)&_pragma=journal_size_limit(67108864)",
			filepath.ToSlash(path),
			writerCacheKB,
			mmapBytes,
		)
	}
	tc, _ := lru.New[string, cachedTrustItem](64)
	d := &DB{path: path, trustCache: tc}
	db := openTrackedSQLite(dsn, &d.busyErrors)
	db.SetMaxOpenConns(1)
	db.SetMaxIdleConns(1)
	_, _ = db.ExecContext(context.Background(), `PRAGMA busy_timeout = 5000`)
	d.sql = db
	if err := d.migrate(); err != nil {
		_ = db.Close()
		return nil, err
	}
	if err := d.ensureCreditTabsSchema(); err != nil {
		_ = db.Close()
		return nil, err
	}
	if err := d.ensureSellListingPreviewColumn(); err != nil {
		_ = db.Close()
		return nil, err
	}
	// Ensure hot-path covering index exists on pre-existing DBs without forcing a user_version bump.
	_, _ = db.ExecContext(context.Background(), `CREATE INDEX IF NOT EXISTS idx_rep_att_compute ON reputation_attestations(net, subject_role, ontology_id, created_at DESC, attest_hash)`)
	if path != ":memory:" {
		_ = core.HardenSecretFileACL(path)
		_ = core.HardenSecretFileACL(path + "-wal")
		_ = core.HardenSecretFileACL(path + "-shm")
		roDSN := fmt.Sprintf(
			"file:%s?mode=ro&_pragma=query_only(ON)&_pragma=busy_timeout(5000)&_pragma=temp_store(MEMORY)&_pragma=cache_size(%d)&_pragma=mmap_size(%d)",
			filepath.ToSlash(path),
			readerCacheKB,
			mmapBytes,
		)
		rdb := openTrackedSQLite(roDSN, &d.busyErrors)
		rdb.SetMaxOpenConns(4)
		rdb.SetMaxIdleConns(2)
		rdb.SetConnMaxIdleTime(2 * time.Minute)
		if rdb.PingContext(context.Background()) == nil {
			d.readSQL = rdb
		} else {
			_ = rdb.Close()
		}
	}
	return d, nil
}

// WALSizeBytes returns the current on-disk size of nektar.sqlite-wal (0 for :memory: or absent WAL).
func (d *DB) WALSizeBytes() int64 {
	if d == nil || d.path == "" || d.path == ":memory:" {
		return 0
	}
	fi, err := os.Stat(d.path + "-wal")
	if err != nil {
		return 0
	}
	return fi.Size()
}

// CheckpointWAL runs a non-blocking PASSIVE WAL checkpoint and escalates to RESTART only
// if nektar.sqlite-wal exceeds 64 MiB (preventing unbounded WAL growth on small VPS disks).
func (d *DB) CheckpointWAL(ctx context.Context) (int64, error) { //nolint:contextcheck // accepts nil ctx for best-effort WAL checkpoint
	if d == nil || d.path == "" || d.path == ":memory:" || d.closed.Load() {
		return 0, nil
	}
	if ctx == nil {
		ctx = context.Background()
	}
	_, err := d.sql.ExecContext(ctx, `PRAGMA wal_checkpoint(PASSIVE)`)
	walBytes := d.WALSizeBytes()
	if err == nil && walBytes > 64<<20 {
		_, err = d.sql.ExecContext(ctx, `PRAGMA wal_checkpoint(RESTART)`)
		walBytes = d.WALSizeBytes()
	}
	return walBytes, err
}

func (d *DB) Close() error {
	d.closed.Store(true)
	if d.readSQL != nil && d.readSQL != d.sql {
		_ = d.readSQL.Close()
	}
	if d.path != ":memory:" && d.sql != nil {
		_, _ = d.sql.ExecContext(context.Background(), `PRAGMA wal_checkpoint(TRUNCATE)`)
	}
	return d.sql.Close()
}

// rdb returns a lock-free WAL reader pool handle on disk DBs, or falls back to d.sql under d.mu for :memory:.
func (d *DB) rdb() (*sql.DB, func()) {
	if d.readSQL != nil {
		return d.readSQL, func() {}
	}
	d.mu.Lock()
	return d.sql, d.mu.Unlock
}

// Conn returns the underlying *sql.DB handle (for diagnostics and tamper-detection tests).
func (d *DB) Conn() *sql.DB { return d.sql }

const coreDBSchema = `
CREATE TABLE IF NOT EXISTS fragments (
	shard          TEXT NOT NULL,
	seq            INTEGER NOT NULL,
	hdp            TEXT NOT NULL,
	leaf           TEXT NOT NULL,
	prev_leaf      TEXT NOT NULL DEFAULT '',
	chain_hash     TEXT NOT NULL DEFAULT '',
	data           BLOB,
	ciphertext     BLOB,
	keyed_meta     BLOB,
	provenance     BLOB NOT NULL,
	level          INTEGER NOT NULL DEFAULT 0,
	class          TEXT NOT NULL DEFAULT 'general',
	borg_group     TEXT NOT NULL DEFAULT '',
	borg_epoch     INTEGER NOT NULL DEFAULT 0,
	batch_n        INTEGER NOT NULL DEFAULT -1,
	leaf_index     INTEGER NOT NULL DEFAULT -1,
	anchor_txid    TEXT NOT NULL DEFAULT '',
	supersedes     INTEGER NOT NULL DEFAULT 0,
	forgotten      INTEGER NOT NULL DEFAULT 0,
	tainted        INTEGER NOT NULL DEFAULT 0,
	path           TEXT NOT NULL DEFAULT '',
	media_type     TEXT NOT NULL DEFAULT '',
	chirp_url      TEXT NOT NULL DEFAULT '',
	content_sha256 TEXT NOT NULL DEFAULT '',
	mpe_root       TEXT NOT NULL DEFAULT '',
	commit_hash    TEXT NOT NULL DEFAULT '',
	blob_hash      TEXT NOT NULL DEFAULT '',
	created_at     INTEGER NOT NULL,
	PRIMARY KEY (shard, seq),
	UNIQUE (shard, hdp)
);
CREATE INDEX IF NOT EXISTS idx_fragments_batch ON fragments(shard, batch_n);
CREATE INDEX IF NOT EXISTS idx_fragments_supersedes ON fragments(shard, supersedes);

CREATE VIRTUAL TABLE IF NOT EXISTS fragments_fts USING fts5(
	shard UNINDEXED,
	seq UNINDEXED,
	title,
	tags,
	text,
	tokenize = 'porter unicode61'
);

CREATE TABLE IF NOT EXISTS anchors (
	shard        TEXT NOT NULL,
	shard_id     TEXT NOT NULL,
	n            INTEGER NOT NULL,
	size         INTEGER NOT NULL,
	root_hex     TEXT NOT NULL,
	chained_hex  TEXT NOT NULL,
	txid         TEXT NOT NULL,
	beef         BLOB,
	settled      INTEGER NOT NULL DEFAULT 0,
	block_height INTEGER NOT NULL DEFAULT 0,
	created_at   INTEGER NOT NULL,
	PRIMARY KEY (shard, n)
);

CREATE TABLE IF NOT EXISTS pending_anchors (
	shard       TEXT NOT NULL,
	n           INTEGER NOT NULL,
	kind        TEXT NOT NULL DEFAULT 'append',
	seqs_json   BLOB NOT NULL,
	root_hex    TEXT NOT NULL,
	chained_hex TEXT NOT NULL,
	txid        TEXT NOT NULL DEFAULT '',
	beef        BLOB,
	created_at  INTEGER NOT NULL,
	PRIMARY KEY (shard, n)
);

CREATE TABLE IF NOT EXISTS receipts (
	receipt_hash TEXT PRIMARY KEY,
	shard_seq    INTEGER NOT NULL,
	body_json    BLOB NOT NULL,
	anchor_txid  TEXT NOT NULL DEFAULT '',
	created_at   INTEGER NOT NULL
);

CREATE TABLE IF NOT EXISTS citations (
	shard        TEXT NOT NULL,
	seq          INTEGER NOT NULL,
	receipt_hash TEXT NOT NULL,
	PRIMARY KEY (shard, seq, receipt_hash)
);

CREATE TABLE IF NOT EXISTS kv (
	key   TEXT PRIMARY KEY,
	value BLOB NOT NULL
);
`

const latestStoreUserVersion = 15

func (d *DB) migrate() error {
	ctx := context.Background()
	userVer, _, err := core.GuardAndSnapshotSQLite(ctx, d.sql, d.path, "nektar.sqlite", latestStoreUserVersion)
	if err != nil {
		return err
	}
	if userVer == latestStoreUserVersion {
		return nil
	}
	return core.RunAtomicMigrationTx(ctx, d.sql, "nektar.sqlite", latestStoreUserVersion, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, coreDBSchema); err != nil {
			return err
		}
		if err := ensureCoreColumnsTx(tx); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `CREATE INDEX IF NOT EXISTS idx_fragments_blob_hash ON fragments(blob_hash)`); err != nil {
			return fmt.Errorf("store: ensure idx_fragments_blob_hash: %w", err)
		}
		if _, err := tx.ExecContext(ctx, `
			DELETE FROM fragments_fts
			WHERE EXISTS (
				SELECT 1 FROM fragments f
				WHERE f.shard = fragments_fts.shard AND f.seq = fragments_fts.seq AND f.forgotten = 1
			)`); err != nil {
			return fmt.Errorf("store: clean forgotten fts: %w", err)
		}
		if err := migrateEpistemicTx(tx); err != nil {
			return err
		}
		if err := migrateGraphTx(tx); err != nil {
			return err
		}
		if err := migrateMemRepoTx(tx); err != nil {
			return err
		}
		if err := migrateZKTx(tx); err != nil {
			return err
		}
		if err := migrateHybridRecallTx(tx); err != nil {
			return err
		}
		if err := migrateASTPinsTx(tx); err != nil {
			return err
		}
		if err := migrateAORGTx(tx); err != nil {
			return err
		}
		return migrateMarketTx(tx, userVer)
	})
}

// ensureCoreColumnsTx idempotently backfills every evolved column on the core tables
// (fragments, anchors, pending_anchors, receipts) inside the outer atomic migration transaction.
func ensureCoreColumnsTx(tx *sql.Tx) error {
	cols := []struct{ table, col, def string }{
		{"fragments", "prev_leaf", "TEXT NOT NULL DEFAULT ''"},
		{"fragments", "chain_hash", "TEXT NOT NULL DEFAULT ''"},
		{"fragments", "borg_group", "TEXT NOT NULL DEFAULT ''"},
		{"fragments", "borg_epoch", "INTEGER NOT NULL DEFAULT 0"},
		{"fragments", "batch_n", "INTEGER NOT NULL DEFAULT -1"},
		{"fragments", "leaf_index", "INTEGER NOT NULL DEFAULT -1"},
		{"fragments", "anchor_txid", "TEXT NOT NULL DEFAULT ''"},
		{"fragments", "supersedes", "INTEGER NOT NULL DEFAULT 0"},
		{"fragments", "forgotten", "INTEGER NOT NULL DEFAULT 0"},
		{"fragments", "tainted", "INTEGER NOT NULL DEFAULT 0"},
		{"fragments", "path", "TEXT NOT NULL DEFAULT ''"},
		{"fragments", "media_type", "TEXT NOT NULL DEFAULT ''"},
		{"fragments", "chirp_url", "TEXT NOT NULL DEFAULT ''"},
		{"fragments", "content_sha256", "TEXT NOT NULL DEFAULT ''"},
		{"fragments", "mpe_root", "TEXT NOT NULL DEFAULT ''"},
		{"fragments", "commit_hash", "TEXT NOT NULL DEFAULT ''"},
		{"fragments", "blob_hash", "TEXT NOT NULL DEFAULT ''"},
		{"anchors", "beef", "BLOB"},
		{"anchors", "settled", "INTEGER NOT NULL DEFAULT 0"},
		{"anchors", "block_height", "INTEGER NOT NULL DEFAULT 0"},
		{"pending_anchors", "kind", "TEXT NOT NULL DEFAULT 'append'"},
		{"pending_anchors", "txid", "TEXT NOT NULL DEFAULT ''"},
		{"pending_anchors", "beef", "BLOB"},
		{"receipts", "anchor_txid", "TEXT NOT NULL DEFAULT ''"},
	}
	for _, c := range cols {
		if err := ensureColumnTx(tx, c.table, c.col, c.def); err != nil {
			return fmt.Errorf("store: ensure %s.%s: %w", c.table, c.col, err)
		}
	}
	return nil
}

// ensureColumnTx inspects PRAGMA table_info(table) inside tx and adds column only if absent,
// failing closed on any real SQLite error instead of swallowing ALTER TABLE failures.
func ensureColumnTx(tx *sql.Tx, table, column, colDef string) error {
	rows, err := tx.QueryContext(context.Background(), `PRAGMA table_info(`+table+`)`)
	if err != nil {
		return err
	}
	defer func() { _ = rows.Close() }()
	found := false
	for rows.Next() {
		var cid int
		var name, typ string
		var notNull int
		var dflt sql.NullString
		var pk int
		if err := rows.Scan(&cid, &name, &typ, &notNull, &dflt, &pk); err != nil {
			_ = rows.Close()
			return err
		}
		if strings.EqualFold(name, column) {
			found = true
		}
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return err
	}
	if err := rows.Close(); err != nil {
		return err
	}
	if found {
		return nil
	}
	_, err = tx.ExecContext(context.Background(), `ALTER TABLE `+table+` ADD COLUMN `+column+` `+colDef)
	return err
}

// SetJSON stores arbitrary JSON state under key.
func (d *DB) SetJSON(key string, v any) error {
	d.mu.Lock()
	defer d.mu.Unlock()
	b, err := json.Marshal(v)
	if err != nil {
		return err
	}
	_, err = d.sql.ExecContext(context.Background(), `INSERT OR REPLACE INTO kv (key, value) VALUES (?, ?)`, key, b)
	if err == nil && (key == "market_kill_switch" || strings.HasPrefix(key, "market_daily_spend:") || strings.HasPrefix(key, "hub_fee_daily_spend:")) {
		d.policyEpoch.Add(1)
	}
	return err
}

// GetJSON loads JSON state stored under key.
func (d *DB) GetJSON(key string, out any) (bool, error) {
	rdb, release := d.rdb()
	defer release()
	var raw []byte
	err := rdb.QueryRowContext(context.Background(), `SELECT value FROM kv WHERE key = ?`, key).Scan(&raw)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return true, json.Unmarshal(raw, out)
}

// SetKV stores a raw UTF-8/hex string value under key in the kv table.
func (d *DB) SetKV(key, val string) error {
	d.mu.Lock()
	defer d.mu.Unlock()
	_, err := d.sql.ExecContext(context.Background(), `INSERT OR REPLACE INTO kv (key, value) VALUES (?, ?)`, key, []byte(val))
	return err
}

// GetKV loads a raw string value stored under key in the kv table.
func (d *DB) GetKV(key string) (string, bool, error) {
	rdb, release := d.rdb()
	defer release()
	var raw []byte
	err := rdb.QueryRowContext(context.Background(), `SELECT value FROM kv WHERE key = ?`, key).Scan(&raw)
	if errors.Is(err, sql.ErrNoRows) {
		return "", false, nil
	}
	if err != nil {
		return "", false, err
	}
	return string(raw), true, nil
}

// DeleteKV removes a key from the kv table.
func (d *DB) DeleteKV(key string) error {
	d.mu.Lock()
	defer d.mu.Unlock()
	_, err := d.sql.ExecContext(context.Background(), `DELETE FROM kv WHERE key = ?`, key)
	if err == nil && (key == "market_kill_switch" || strings.HasPrefix(key, "market_daily_spend:") || strings.HasPrefix(key, "hub_fee_daily_spend:")) {
		d.policyEpoch.Add(1)
	}
	return err
}

// HasKV reports whether key exists in the kv table.
func (d *DB) HasKV(key string) (bool, error) {
	rdb, release := d.rdb()
	defer release()
	var one int
	err := rdb.QueryRowContext(context.Background(), `SELECT 1 FROM kv WHERE key = ? LIMIT 1`, key).Scan(&one)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return true, nil
}

// ListKVPrefixRaw returns raw JSON/blob values whose key starts with prefix (ordered by key, up to limit if > 0).
func (d *DB) ListKVPrefixRaw(prefix string, limit int) ([][]byte, error) {
	rdb, release := d.rdb()
	defer release()
	hi := prefix + "\xff"
	var (
		rows *sql.Rows
		err  error
	)
	if limit > 0 {
		rows, err = rdb.QueryContext(context.Background(), `SELECT value FROM kv WHERE key >= ? AND key < ? ORDER BY key ASC LIMIT ?`, prefix, hi, limit)
	} else {
		rows, err = rdb.QueryContext(context.Background(), `SELECT value FROM kv WHERE key >= ? AND key < ? ORDER BY key ASC`, prefix, hi)
	}
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out [][]byte
	for rows.Next() {
		var raw []byte
		if sErr := rows.Scan(&raw); sErr != nil {
			return nil, sErr
		}
		out = append(out, append([]byte(nil), raw...))
	}
	return out, rows.Err()
}

type scanner interface{ Scan(dest ...any) error }

func boolToInt(b bool) int {
	if b {
		return 1
	}
	return 0
}
