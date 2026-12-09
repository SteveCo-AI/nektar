package store

import (
	"context"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/kryptokrates/nektar/internal/core"
)

// ZKProofRecord persists a verified or locally generated ZK proof artifact for /v1/zkproof/{commit} and offline verification.
type ZKProofRecord struct {
	CommitHex        string `json:"commitHex"`
	CircuitID        string `json:"circuitId"`
	Scheme           string `json:"scheme"`
	ProofBytes       []byte `json:"proofBytes"`
	PublicInputsJSON []byte `json:"publicInputsJson"`
	AnchorCommitTxID string `json:"anchorCommitTxid,omitempty"`
	VerdictTxID      string `json:"verdictTxid,omitempty"`
	CreatedAt        int64  `json:"createdAt"`
}

// ZKCredentialRecord persists an authority-issued BabyJubjub EdDSA clearance credential encrypted at rest.
type ZKCredentialRecord struct {
	ID           string `json:"id"`
	AuthorityPub string `json:"authorityPub"`
	ShardScope   string `json:"shardScope"`
	Level        int    `json:"level"`
	ExpiryUnix   int64  `json:"expiryUnix"`
	CredEnc      []byte `json:"credEnc"`
	CreatedAt    int64  `json:"createdAt"`
}

// BatchAnchorZKMeta records the exact preimage components hashed into ComputeBatchMetaHashV2/V3 so verifiers
// can recompute NektarAnchor.StateHash and confirm zkRoot + revocationSmtRoot are consensus-committed on BSV L1.
type BatchAnchorZKMeta struct {
	Version           int    `json:"v"` // 1 = V1, 2 = V2, 3 = ComputeBatchMetaHashV3 (+RevocationSMTRoot)
	TreeHash          string `json:"treeHash,omitempty"`
	PolicyHash        string `json:"policyHash,omitempty"`
	OntologyHash      string `json:"ontologyHash,omitempty"`
	HeadStepStateQ    string `json:"headStepStateQ,omitempty"`
	ZKRoot            string `json:"zkRoot"`
	ZKAccumulatorRoot string `json:"zkAccumulatorRoot,omitempty"` // recursive R_n = Poseidon2(DomZKAcc, R_{n-1}, ZKRoot_n)
	ZKSuperRoot       string `json:"zkSuperRoot,omitempty"`       // depth-16 shard batch accumulator Poseidon2 super-root
	RevocationSMTRoot string `json:"revocationSmtRoot,omitempty"`
	IdentityRootHex   string `json:"identityRootHex,omitempty"`
	PrevStateQ        string `json:"prevStateQ,omitempty"`
	MmrRoot           string `json:"mmrRoot,omitempty"`
	RootHex           string `json:"rootHex,omitempty"`
	RpHex             string `json:"rpHex,omitempty"`
	StateHash         string `json:"stateHash,omitempty"`
	AnchorTxID        string `json:"anchorTxid,omitempty"`
	BatchSize         int    `json:"batchSize,omitempty"`
	AuthorPubHex      string `json:"authorPubHex,omitempty"`
	AuthorSigHex      string `json:"authorSigHex,omitempty"`
	AuthorTimeUnix    int64  `json:"authorTimeUnix,omitempty"`
	BlockHeaderHex    string `json:"blockHeaderHex,omitempty"` // 80-byte (160-hex) BSV block header proving HeaderTimeUnix
	HeaderTimeUnix    int64  `json:"headerTimeUnix,omitempty"` // real BSV block header Time (bytes [68:72] LE uint32)
	MedianTimePast    int64  `json:"medianTimePast,omitempty"` // 11-block consensus MedianTimePast at blockHeight
}

func decodeMetaHex32(s string) ([]byte, bool) {
	s = strings.TrimSpace(s)
	if s == "" {
		return nil, true
	}
	b, err := hex.DecodeString(s)
	if err != nil || len(b) != 32 {
		return nil, false
	}
	return b, true
}

// RecomputeBatchMetaHash deterministically reconstructs the 32-byte BatchMetaHash committed inside
// NektarAnchor.StateHash (Q_n) from persisted BatchAnchor.BatchMetaJSON (v1, v2, or v3).
func RecomputeBatchMetaHash(rawJSON []byte) ([]byte, bool) {
	if len(rawJSON) == 0 {
		return nil, false
	}
	var m BatchAnchorZKMeta
	if err := json.Unmarshal(rawJSON, &m); err != nil {
		return nil, false
	}
	treeB, ok1 := decodeMetaHex32(m.TreeHash)
	polB, ok2 := decodeMetaHex32(m.PolicyHash)
	ontB, ok3 := decodeMetaHex32(m.OntologyHash)
	zkB, ok4 := decodeMetaHex32(m.ZKRoot)
	stepQB, ok5 := decodeMetaHex32(m.HeadStepStateQ)
	smtB, ok6 := decodeMetaHex32(m.RevocationSMTRoot)
	if !ok1 || !ok2 || !ok3 || !ok4 || !ok5 || !ok6 {
		return nil, false
	}
	switch {
	case m.Version == 1 && len(zkB) == 0 && len(smtB) == 0:
		return core.ComputeBatchMetaHash(treeB, polB, ontB), true
	case m.Version >= 3 || len(smtB) == 32:
		return core.ComputeBatchMetaHashV3(treeB, polB, ontB, zkB, stepQB, smtB), true
	default:
		return core.ComputeBatchMetaHashV2WithStepQ(treeB, polB, ontB, zkB, stepQB), true
	}
}

// RecomputeBatchMetaHashMust reconstructs the 32-byte BatchMetaHash from an already-decoded *BatchAnchorZKMeta.
func RecomputeBatchMetaHashMust(m *BatchAnchorZKMeta) ([]byte, bool) {
	if m == nil {
		return nil, false
	}
	raw, err := json.Marshal(*m)
	if err != nil {
		return nil, false
	}
	return RecomputeBatchMetaHash(raw)
}

func migrateZKTx(tx *sql.Tx) error {
	const zkSchema = `
CREATE TABLE IF NOT EXISTS zk_proofs (
	commit_hex         TEXT PRIMARY KEY,
	circuit_id         TEXT NOT NULL,
	scheme             TEXT NOT NULL,
	proof_bytes        BLOB NOT NULL,
	public_inputs_json BLOB NOT NULL,
	anchor_commit_txid TEXT NOT NULL DEFAULT '',
	verdict_txid       TEXT NOT NULL DEFAULT '',
	created_at         INTEGER NOT NULL
);
CREATE INDEX IF NOT EXISTS idx_zk_proofs_created ON zk_proofs(created_at);

CREATE TABLE IF NOT EXISTS zk_nullifiers (
	nullifier_hex TEXT PRIMARY KEY,
	query_id      TEXT NOT NULL,
	consumed_at   INTEGER NOT NULL
);
CREATE INDEX IF NOT EXISTS idx_zk_nullifiers_query ON zk_nullifiers(query_id);

CREATE TABLE IF NOT EXISTS zk_credentials (
	id            TEXT PRIMARY KEY,
	authority_pub TEXT NOT NULL,
	shard_scope   TEXT NOT NULL DEFAULT '*',
	level         INTEGER NOT NULL DEFAULT 0,
	expiry_unix   INTEGER NOT NULL DEFAULT 0,
	cred_enc      BLOB NOT NULL,
	created_at    INTEGER NOT NULL
);
CREATE INDEX IF NOT EXISTS idx_zk_credentials_scope ON zk_credentials(shard_scope, level);
`
	if _, err := tx.ExecContext(context.Background(), zkSchema); err != nil {
		return fmt.Errorf("store: migrate zk tables: %w", err)
	}
	cols := []struct{ table, col, def string }{
		{"fragments", "zk_leaf", "TEXT NOT NULL DEFAULT ''"},
		{"fragments", "zk_index", "INTEGER NOT NULL DEFAULT -1"},
		{"anchors", "zk_root", "TEXT NOT NULL DEFAULT ''"},
		{"anchors", "batch_meta_json", "BLOB"},
		{"pending_anchors", "zk_root", "TEXT NOT NULL DEFAULT ''"},
		{"pending_anchors", "batch_meta_json", "BLOB"},
	}
	for _, c := range cols {
		if err := ensureColumnTx(tx, c.table, c.col, c.def); err != nil {
			return fmt.Errorf("store: ensure zk col %s.%s: %w", c.table, c.col, err)
		}
	}
	return nil
}

// SaveZKProof stores or updates a ZK proof artifact keyed by its 32-byte SHA-256 commit hex.
func (d *DB) SaveZKProof(rec ZKProofRecord) error {
	if err := d.CheckOpen(); err != nil {
		return err
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	_, err := d.sql.ExecContext(context.Background(), `
		INSERT OR REPLACE INTO zk_proofs (commit_hex, circuit_id, scheme, proof_bytes, public_inputs_json, anchor_commit_txid, verdict_txid, created_at)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?)`,
		strings.ToLower(strings.TrimSpace(rec.CommitHex)), rec.CircuitID, rec.Scheme,
		rec.ProofBytes, rec.PublicInputsJSON, rec.AnchorCommitTxID, rec.VerdictTxID, rec.CreatedAt,
	)
	return err
}

// GetZKProof fetches a persisted ZK proof artifact by commit hex.
func (d *DB) GetZKProof(commitHex string) (*ZKProofRecord, error) {
	if err := d.CheckOpen(); err != nil {
		return nil, err
	}
	rdb, release := d.rdb()
	defer release()
	var rec ZKProofRecord
	err := rdb.QueryRowContext(context.Background(), `
		SELECT commit_hex, circuit_id, scheme, proof_bytes, public_inputs_json, anchor_commit_txid, verdict_txid, created_at
		FROM zk_proofs WHERE commit_hex = ?`,
		strings.ToLower(strings.TrimSpace(commitHex)),
	).Scan(&rec.CommitHex, &rec.CircuitID, &rec.Scheme, &rec.ProofBytes, &rec.PublicInputsJSON, &rec.AnchorCommitTxID, &rec.VerdictTxID, &rec.CreatedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &rec, nil
}

// ConsumeZKNullifier atomically records a single-use ZK nullifier, returning (false, nil) if already spent.
func (d *DB) ConsumeZKNullifier(nullifierHex, queryID string, nowUnix int64) (bool, error) {
	if err := d.CheckOpen(); err != nil {
		return false, err
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	res, err := d.sql.ExecContext(context.Background(), `
		INSERT OR IGNORE INTO zk_nullifiers (nullifier_hex, query_id, consumed_at)
		VALUES (?, ?, ?)`,
		strings.ToLower(strings.TrimSpace(nullifierHex)), strings.TrimSpace(queryID), nowUnix,
	)
	if err != nil {
		return false, err
	}
	n, _ := res.RowsAffected()
	return n > 0, nil
}

// IsZKNullifierConsumed checks whether nullifierHex has already been redeemed.
func (d *DB) IsZKNullifierConsumed(nullifierHex string) (bool, error) {
	if err := d.CheckOpen(); err != nil {
		return false, err
	}
	rdb, release := d.rdb()
	defer release()
	var one int
	err := rdb.QueryRowContext(context.Background(), `SELECT 1 FROM zk_nullifiers WHERE nullifier_hex = ? LIMIT 1`,
		strings.ToLower(strings.TrimSpace(nullifierHex)),
	).Scan(&one)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	return err == nil, err
}

// SaveZKCredential persists an encrypted BabyJubjub EdDSA clearance credential.
func (d *DB) SaveZKCredential(rec ZKCredentialRecord) error {
	if err := d.CheckOpen(); err != nil {
		return err
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	_, err := d.sql.ExecContext(context.Background(), `
		INSERT OR REPLACE INTO zk_credentials (id, authority_pub, shard_scope, level, expiry_unix, cred_enc, created_at)
		VALUES (?, ?, ?, ?, ?, ?, ?)`,
		rec.ID, rec.AuthorityPub, rec.ShardScope, rec.Level, rec.ExpiryUnix, rec.CredEnc, rec.CreatedAt,
	)
	return err
}

// ListZKCredentials returns persisted clearance credentials matching shardScope (or "*" wildcard) ordered by level DESC.
func (d *DB) ListZKCredentials(shardScope string) ([]ZKCredentialRecord, error) {
	if err := d.CheckOpen(); err != nil {
		return nil, err
	}
	rdb, release := d.rdb()
	defer release()
	rows, err := rdb.QueryContext(context.Background(), `
		SELECT id, authority_pub, shard_scope, level, expiry_unix, cred_enc, created_at
		FROM zk_credentials
		WHERE shard_scope = '*' OR shard_scope = ?
		ORDER BY level DESC, created_at DESC`, strings.TrimSpace(shardScope))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []ZKCredentialRecord
	for rows.Next() {
		var r ZKCredentialRecord
		if sErr := rows.Scan(&r.ID, &r.AuthorityPub, &r.ShardScope, &r.Level, &r.ExpiryUnix, &r.CredEnc, &r.CreatedAt); sErr != nil {
			return nil, sErr
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

// UpdateBatchZKLeaves persists the deterministic BN254 Poseidon2 zk_leaf and zk_index for every fragment in an anchored batch.
func (d *DB) UpdateBatchZKLeaves(shard string, batchN int64, zkRoot string, batchMetaJSON []byte, seqs []int64, zkLeaves []string) error {
	if err := d.CheckOpen(); err != nil {
		return err
	}
	if len(seqs) != len(zkLeaves) {
		return fmt.Errorf("store: UpdateBatchZKLeaves len mismatch (%d != %d)", len(seqs), len(zkLeaves))
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	tx, err := d.sql.BeginTx(context.Background(), nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	if _, err := tx.ExecContext(context.Background(), `UPDATE anchors SET zk_root = ?, batch_meta_json = ? WHERE shard = ? AND n = ?`,
		zkRoot, batchMetaJSON, shard, batchN,
	); err != nil {
		return err
	}
	for i, seq := range seqs {
		if _, err := tx.ExecContext(context.Background(), `UPDATE fragments SET zk_leaf = ?, zk_index = ? WHERE shard = ? AND seq = ?`,
			zkLeaves[i], i, shard, seq,
		); err != nil {
			return err
		}
	}
	return tx.Commit()
}

// ListBatchZKLeaves returns all ZKLeaf hex values in exact leaf_index ASC order for an anchored batch.
func (d *DB) ListBatchZKLeaves(shard string, batchN int64) ([]string, error) {
	if err := d.CheckOpen(); err != nil {
		return nil, err
	}
	rdb, release := d.rdb()
	defer release()
	rows, err := rdb.QueryContext(context.Background(), `
		SELECT COALESCE(zk_leaf, '') FROM fragments
		WHERE shard = ? AND batch_n = ?
		ORDER BY leaf_index ASC, seq ASC`, shard, batchN)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var leaf string
		if sErr := rows.Scan(&leaf); sErr != nil {
			return nil, sErr
		}
		out = append(out, leaf)
	}
	return out, rows.Err()
}
