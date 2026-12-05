package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"
)

// WatchedRepo tracks a local git repository registered for automatic AST indexing and watching.
type WatchedRepo struct {
	RepoID        string `json:"repoId"`
	RootPath      string `json:"rootPath"`
	Shard         string `json:"shard"`
	HeadCommit    string `json:"headCommit"`
	LastIndexedAt int64  `json:"lastIndexedAt"`
	AutoWatch     bool   `json:"autoWatch"`
}

// FragmentASTPin indexes a fragment's cryptographically committed AST symbol binding for fast drift checks.
type FragmentASTPin struct {
	Shard        string `json:"shard"`
	Seq          int64  `json:"seq"`
	RepoID       string `json:"repoId"`
	RelPath      string `json:"relPath"`
	SymbolID     string `json:"symbolId"`
	Language     string `json:"language,omitempty"`
	ASTHash      string `json:"astHash"`
	CommitSHA    string `json:"commitSha"`
	Status       string `json:"status"` // "active" | "drifted" | "deleted"
	DriftedBySeq int64  `json:"driftedBySeq,omitempty"`
	UpdatedAt    int64  `json:"updatedAt"`
}

const astPinsSchema = `
CREATE TABLE IF NOT EXISTS watched_repos (
	repo_id         TEXT PRIMARY KEY,
	root_path       TEXT NOT NULL UNIQUE,
	shard           TEXT NOT NULL,
	head_commit     TEXT NOT NULL DEFAULT '',
	last_indexed_at INTEGER NOT NULL DEFAULT 0,
	auto_watch      INTEGER NOT NULL DEFAULT 1
);

CREATE TABLE IF NOT EXISTS fragment_ast_pins (
	shard          TEXT NOT NULL,
	seq            INTEGER NOT NULL,
	repo_id        TEXT NOT NULL,
	rel_path       TEXT NOT NULL,
	symbol_id      TEXT NOT NULL,
	language       TEXT NOT NULL DEFAULT '',
	ast_hash       TEXT NOT NULL,
	commit_sha     TEXT NOT NULL DEFAULT '',
	status         TEXT NOT NULL DEFAULT 'active',
	drifted_by_seq INTEGER NOT NULL DEFAULT 0,
	updated_at     INTEGER NOT NULL,
	PRIMARY KEY (shard, seq, repo_id, rel_path, symbol_id)
);
CREATE INDEX IF NOT EXISTS idx_ast_pins_repo_path ON fragment_ast_pins(repo_id, rel_path, status);
CREATE INDEX IF NOT EXISTS idx_ast_pins_shard_seq ON fragment_ast_pins(shard, seq);
`

func migrateASTPinsTx(tx *sql.Tx) error {
	_, err := tx.ExecContext(context.Background(), astPinsSchema)
	if err != nil {
		return fmt.Errorf("store: migrate ast pins: %w", err)
	}
	return nil
}

// UpsertWatchedRepo registers or updates a local git repository for AST indexing/watching.
func (d *DB) UpsertWatchedRepo(r WatchedRepo) error {
	if err := d.CheckOpen(); err != nil {
		return err
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	if r.LastIndexedAt == 0 {
		r.LastIndexedAt = time.Now().Unix()
	}
	_, err := d.sql.ExecContext(context.Background(), `
		INSERT INTO watched_repos (repo_id, root_path, shard, head_commit, last_indexed_at, auto_watch)
		VALUES (?, ?, ?, ?, ?, ?)
		ON CONFLICT(repo_id) DO UPDATE SET
			root_path = excluded.root_path,
			shard = excluded.shard,
			head_commit = excluded.head_commit,
			last_indexed_at = excluded.last_indexed_at,
			auto_watch = excluded.auto_watch
	`, r.RepoID, r.RootPath, r.Shard, r.HeadCommit, r.LastIndexedAt, boolToInt(r.AutoWatch))
	return err
}

// GetWatchedRepo returns a watched repo by repoID.
func (d *DB) GetWatchedRepo(repoID string) (WatchedRepo, bool, error) {
	if err := d.CheckOpen(); err != nil {
		return WatchedRepo{}, false, err
	}
	rdb, release := d.rdb()
	defer release()
	var r WatchedRepo
	var aw int
	err := rdb.QueryRowContext(context.Background(), `
		SELECT repo_id, root_path, shard, head_commit, last_indexed_at, auto_watch
		FROM watched_repos WHERE repo_id = ?
	`, repoID).Scan(&r.RepoID, &r.RootPath, &r.Shard, &r.HeadCommit, &r.LastIndexedAt, &aw)
	if errors.Is(err, sql.ErrNoRows) {
		return WatchedRepo{}, false, nil
	}
	if err != nil {
		return WatchedRepo{}, false, err
	}
	r.AutoWatch = aw != 0
	return r, true, nil
}

// ListWatchedRepos returns all registered watched repositories.
func (d *DB) ListWatchedRepos() ([]WatchedRepo, error) {
	if err := d.CheckOpen(); err != nil {
		return nil, err
	}
	rdb, release := d.rdb()
	defer release()
	rows, err := rdb.QueryContext(context.Background(), `
		SELECT repo_id, root_path, shard, head_commit, last_indexed_at, auto_watch
		FROM watched_repos ORDER BY root_path ASC
	`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []WatchedRepo
	for rows.Next() {
		var r WatchedRepo
		var aw int
		if err := rows.Scan(&r.RepoID, &r.RootPath, &r.Shard, &r.HeadCommit, &r.LastIndexedAt, &aw); err != nil {
			return nil, err
		}
		r.AutoWatch = aw != 0
		out = append(out, r)
	}
	return out, rows.Err()
}

// DeleteWatchedRepo removes a watched repository registration by root path or repoID.
func (d *DB) DeleteWatchedRepo(repoIDOrRoot string) error {
	if err := d.CheckOpen(); err != nil {
		return err
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	_, err := d.sql.ExecContext(context.Background(), `
		DELETE FROM watched_repos WHERE repo_id = ? OR root_path = ?
	`, repoIDOrRoot, repoIDOrRoot)
	return err
}

// UpsertFragmentASTPins records or updates AST symbol pins for a committed fragment.
func (d *DB) UpsertFragmentASTPins(pins []FragmentASTPin) error {
	if len(pins) == 0 {
		return nil
	}
	if err := d.CheckOpen(); err != nil {
		return err
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	tx, err := d.sql.BeginTx(context.Background(), nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	now := time.Now().Unix()
	for _, p := range pins {
		if p.Status == "" {
			p.Status = "active"
		}
		if p.UpdatedAt == 0 {
			p.UpdatedAt = now
		}
		_, err := tx.ExecContext(context.Background(), `
			INSERT INTO fragment_ast_pins (shard, seq, repo_id, rel_path, symbol_id, language, ast_hash, commit_sha, status, drifted_by_seq, updated_at)
			VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
			ON CONFLICT(shard, seq, repo_id, rel_path, symbol_id) DO UPDATE SET
				language = excluded.language,
				ast_hash = excluded.ast_hash,
				commit_sha = excluded.commit_sha,
				status = excluded.status,
				drifted_by_seq = excluded.drifted_by_seq,
				updated_at = excluded.updated_at
		`, p.Shard, p.Seq, p.RepoID, p.RelPath, p.SymbolID, p.Language, p.ASTHash, p.CommitSHA, p.Status, p.DriftedBySeq, p.UpdatedAt)
		if err != nil {
			return err
		}
	}
	return tx.Commit()
}

// MarkASTPinDrifted marks a pin row as drifted/deleted after a commit-boundary supersession fragment is written.
func (d *DB) MarkASTPinDrifted(shard string, seq int64, repoID, relPath, symbolID, status string, driftedBySeq int64) error {
	if err := d.CheckOpen(); err != nil {
		return err
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	_, err := d.sql.ExecContext(context.Background(), `
		UPDATE fragment_ast_pins
		SET status = ?, drifted_by_seq = ?, updated_at = ?
		WHERE shard = ? AND seq = ? AND repo_id = ? AND rel_path = ? AND symbol_id = ?
	`, status, driftedBySeq, time.Now().Unix(), shard, seq, repoID, relPath, symbolID)
	return err
}

// ListActiveASTPinsForRepo returns all active AST pins for repoID (optionally filtered by relPath).
func (d *DB) ListActiveASTPinsForRepo(repoID, relPath string) ([]FragmentASTPin, error) {
	if err := d.CheckOpen(); err != nil {
		return nil, err
	}
	rdb, release := d.rdb()
	defer release()
	var (
		rows *sql.Rows
		err  error
	)
	if relPath != "" {
		rows, err = rdb.QueryContext(context.Background(), `
			SELECT shard, seq, repo_id, rel_path, symbol_id, language, ast_hash, commit_sha, status, drifted_by_seq, updated_at
			FROM fragment_ast_pins
			WHERE repo_id = ? AND rel_path = ? AND status = 'active'
			ORDER BY shard, seq
		`, repoID, relPath)
	} else {
		rows, err = rdb.QueryContext(context.Background(), `
			SELECT shard, seq, repo_id, rel_path, symbol_id, language, ast_hash, commit_sha, status, drifted_by_seq, updated_at
			FROM fragment_ast_pins
			WHERE repo_id = ? AND status = 'active'
			ORDER BY rel_path, shard, seq
		`, repoID)
	}
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	return scanASTPins(rows)
}

// ListASTPinsForFragment returns all AST pins attached to (shard, seq).
func (d *DB) ListASTPinsForFragment(shard string, seq int64) ([]FragmentASTPin, error) {
	if err := d.CheckOpen(); err != nil {
		return nil, err
	}
	rdb, release := d.rdb()
	defer release()
	rows, err := rdb.QueryContext(context.Background(), `
		SELECT shard, seq, repo_id, rel_path, symbol_id, language, ast_hash, commit_sha, status, drifted_by_seq, updated_at
		FROM fragment_ast_pins
		WHERE shard = ? AND seq = ?
		ORDER BY rel_path, symbol_id
	`, shard, seq)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	return scanASTPins(rows)
}

func scanASTPins(rows *sql.Rows) ([]FragmentASTPin, error) {
	var out []FragmentASTPin
	for rows.Next() {
		var p FragmentASTPin
		if err := rows.Scan(
			&p.Shard, &p.Seq, &p.RepoID, &p.RelPath, &p.SymbolID, &p.Language,
			&p.ASTHash, &p.CommitSHA, &p.Status, &p.DriftedBySeq, &p.UpdatedAt,
		); err != nil {
			return nil, err
		}
		out = append(out, p)
	}
	return out, rows.Err()
}
