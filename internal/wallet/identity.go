package wallet

import (
	"container/list"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"

	ec "github.com/bsv-blockchain/go-sdk/primitives/ec"
	"github.com/bsv-blockchain/go-sdk/transaction"
	_ "modernc.org/sqlite"
)

// identityFile mirrors bcommon/bwallet's identity.json schema ({"wif":"..."}) so existing
// Nektar wallets preserve their exact root key, identity pubkey, and BRC-43 funding address.
type identityFile struct {
	WIF         string `json:"wif,omitempty"`
	IdentityPub string `json:"identityPub,omitempty"`
}

// LoadOrCreateIdentity loads or atomically creates identity.json under dir.
// When dir is empty, an ephemeral in-memory root key is returned.
func LoadOrCreateIdentity(dir string) (*ec.PrivateKey, error) {
	if dir == "" {
		return ec.NewPrivateKey()
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, fmt.Errorf("wallet: mkdir %s: %w", dir, err)
	}
	idPath := filepath.Join(dir, "identity.json")
	if priv, err := loadIdentityFile(idPath); err == nil {
		return priv, nil
	} else if !errors.Is(err, os.ErrNotExist) {
		return nil, err
	}

	priv, err := ec.NewPrivateKey()
	if err != nil {
		return nil, fmt.Errorf("wallet: generate root key: %w", err)
	}
	f := identityFile{
		WIF: priv.Wif(),
	}
	b, err := json.MarshalIndent(f, "", "  ")
	if err != nil {
		return nil, err
	}
	defer clear(b)
	// Atomic O_CREATE|O_EXCL prevents concurrent first-boot processes from overwriting a live root key.
	fd, err := os.OpenFile(idPath, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err != nil {
		if os.IsExist(err) {
			zeroECKey(priv)
			return loadIdentityFile(idPath)
		}
		return nil, fmt.Errorf("wallet: create %s: %w", idPath, err)
	}
	_, wErr := fd.Write(b)
	sErr := fd.Sync()
	cErr := fd.Close()
	if wErr != nil || sErr != nil || cErr != nil {
		_ = os.Remove(idPath)
		if wErr != nil {
			return nil, fmt.Errorf("wallet: write %s: %w", idPath, wErr)
		}
		if sErr != nil {
			return nil, fmt.Errorf("wallet: sync %s: %w", idPath, sErr)
		}
		return nil, fmt.Errorf("wallet: close %s: %w", idPath, cErr)
	}
	if err := hardenFileACL(idPath); err != nil {
		return nil, fmt.Errorf("wallet: harden ACL on %s: %w", idPath, err)
	}
	return priv, nil
}

func loadIdentityFile(idPath string) (*ec.PrivateKey, error) {
	raw, err := os.ReadFile(idPath)
	if err != nil {
		return nil, fmt.Errorf("wallet: read %s: %w", idPath, err)
	}
	defer clear(raw)
	if err := hardenFileACL(idPath); err != nil {
		return nil, fmt.Errorf("wallet: harden ACL on %s: %w", idPath, err)
	}
	var f identityFile
	if err := json.Unmarshal(raw, &f); err != nil {
		return nil, fmt.Errorf("wallet: parse %s: %w", idPath, err)
	}
	if f.WIF != "" {
		priv, wErr := ec.PrivateKeyFromWif(f.WIF)
		if wErr != nil {
			return nil, fmt.Errorf("wallet: decode wif in %s: %w", idPath, wErr)
		}
		return priv, nil
	}
	return nil, fmt.Errorf("wallet: %s missing wif", idPath)
}

func zeroECKey(k *ec.PrivateKey) {
	if k != nil && k.D != nil {
		k.D.SetInt64(0)
	}
}

// openPureGoSQLite opens a pure-Go modernc.org/sqlite writer connection (MaxOpenConns=1 for
// contention-free atomic SQLite writes) plus a dedicated read-only WAL reader pool (MaxOpenConns=16)
// for lock-free concurrent Balance / ListUTXOs / ListRecentActions queries under heavy write load.
func openPureGoSQLite(ctx context.Context, dbPath string, inMemory bool) (*sql.DB, *sql.DB, error) {
	var dsn string
	isMem := inMemory || dbPath == "" || dbPath == ":memory:"
	if isMem {
		dsn = ":memory:?_pragma=foreign_keys(ON)&_pragma=busy_timeout(5000)"
	} else {
		if err := os.MkdirAll(filepath.Dir(dbPath), 0o700); err != nil {
			return nil, nil, fmt.Errorf("wallet: mkdir db dir: %w", err)
		}
		dsn = fmt.Sprintf(
			"file:%s?_pragma=journal_mode(WAL)&_pragma=busy_timeout(5000)&_pragma=foreign_keys(ON)&_pragma=synchronous(NORMAL)&_pragma=cache_size(-64000)&_pragma=temp_store(MEMORY)&_pragma=mmap_size(134217728)&_pragma=wal_autocheckpoint(4000)&_pragma=journal_size_limit(67108864)",
			filepath.ToSlash(dbPath),
		)
	}

	sqlDB, err := sql.Open("sqlite", dsn)
	if err != nil {
		return nil, nil, fmt.Errorf("wallet: open modernc sqlite: %w", err)
	}
	sqlDB.SetMaxOpenConns(1)
	sqlDB.SetMaxIdleConns(1)

	if err := sqlDB.PingContext(ctx); err != nil {
		_ = sqlDB.Close()
		return nil, nil, fmt.Errorf("wallet: ping modernc sqlite: %w", err)
	}
	if !isMem {
		if err := hardenFileACL(dbPath); err != nil {
			_ = sqlDB.Close()
			return nil, nil, fmt.Errorf("wallet: harden ACL on %s: %w", dbPath, err)
		}
	}
	if _, err := sqlDB.ExecContext(ctx, walletSchemaSQL); err != nil {
		_ = sqlDB.Close()
		return nil, nil, fmt.Errorf("wallet: apply schema: %w", err)
	}
	if err := migrateWalletSchema(ctx, sqlDB); err != nil {
		_ = sqlDB.Close()
		return nil, nil, err
	}

	readDB := sqlDB
	if !isMem {
		roDSN := fmt.Sprintf(
			"file:%s?mode=ro&_pragma=query_only(ON)&_pragma=busy_timeout(5000)&_pragma=temp_store(MEMORY)&_pragma=cache_size(-32000)&_pragma=mmap_size(134217728)",
			filepath.ToSlash(dbPath),
		)
		if rdb, rErr := sql.Open("sqlite", roDSN); rErr == nil {
			rdb.SetMaxOpenConns(16)
			rdb.SetMaxIdleConns(16)
			if rdb.PingContext(ctx) == nil {
				readDB = rdb
			} else {
				_ = rdb.Close()
			}
		}
	}
	return sqlDB, readDB, nil
}

const latestWalletSchemaVersion = 2

func migrateWalletSchema(ctx context.Context, sqlDB *sql.DB) error {
	var ver int
	if err := sqlDB.QueryRowContext(ctx, `PRAGMA user_version`).Scan(&ver); err != nil {
		return fmt.Errorf("wallet: read user_version: %w", err)
	}
	if ver >= latestWalletSchemaVersion {
		return nil
	}
	if ver < 2 {
		// Idempotently add last_checked_tip to existing wallet.sqlite databases (fresh DBs already have it).
		if _, err := sqlDB.ExecContext(ctx, `ALTER TABLE wallet_txs ADD COLUMN last_checked_tip INTEGER NOT NULL DEFAULT 0`); err != nil &&
			!strings.Contains(strings.ToLower(err.Error()), "duplicate column") {
			return fmt.Errorf("wallet: migrate last_checked_tip: %w", err)
		}
	}
	if _, err := sqlDB.ExecContext(ctx, fmt.Sprintf(`PRAGMA user_version = %d`, latestWalletSchemaVersion)); err != nil {
		return fmt.Errorf("wallet: set user_version: %w", err)
	}
	return nil
}

const numTxLRUShards = 64

type txLRUShard struct {
	mu    sync.Mutex
	cap   int
	ll    *list.List
	items map[string]*list.Element
}

// txLRU is a 64-shard thread-safe bounded LRU cache for parsed transactions.
type txLRU struct {
	shards [numTxLRUShards]txLRUShard
}

type txLRUEntry struct {
	key string
	tx  *transaction.Transaction
}

func txShardIdx(txid string) uint64 {
	var h uint64 = 14695981039346656037
	for i := 0; i < len(txid); i++ {
		h ^= uint64(txid[i])
		h *= 1099511628211
	}
	return h & (numTxLRUShards - 1)
}

func newTxLRU(capacity int) *txLRU {
	if capacity <= 0 {
		capacity = DefaultTxCacheSize
	}
	shardCap := max((capacity+numTxLRUShards-1)/numTxLRUShards, 1)
	c := &txLRU{}
	for i := range c.shards {
		c.shards[i] = txLRUShard{
			cap:   shardCap,
			ll:    list.New(),
			items: make(map[string]*list.Element, min(shardCap, 256)),
		}
	}
	return c
}

func (c *txLRU) Get(txid string) (*transaction.Transaction, bool) {
	sh := &c.shards[txShardIdx(txid)]
	sh.mu.Lock()
	defer sh.mu.Unlock()
	if el, ok := sh.items[txid]; ok {
		sh.ll.MoveToFront(el)
		return el.Value.(*txLRUEntry).tx, true
	}
	return nil, false
}

func (c *txLRU) Put(txid string, tx *transaction.Transaction) {
	if tx == nil || txid == "" {
		return
	}
	sh := &c.shards[txShardIdx(txid)]
	sh.mu.Lock()
	defer sh.mu.Unlock()
	if el, ok := sh.items[txid]; ok {
		el.Value.(*txLRUEntry).tx = tx
		sh.ll.MoveToFront(el)
		return
	}
	el := sh.ll.PushFront(&txLRUEntry{key: txid, tx: tx})
	sh.items[txid] = el
	for sh.ll.Len() > sh.cap {
		back := sh.ll.Back()
		if back == nil {
			break
		}
		sh.ll.Remove(back)
		delete(sh.items, back.Value.(*txLRUEntry).key)
	}
}

func (c *txLRU) Delete(txid string) {
	sh := &c.shards[txShardIdx(txid)]
	sh.mu.Lock()
	defer sh.mu.Unlock()
	if el, ok := sh.items[txid]; ok {
		sh.ll.Remove(el)
		delete(sh.items, txid)
	}
}

// EvictFromHeight removes any cached transactions claiming a MerklePath at or above forkHeight
// so reorged proofs are never served stale from memory.
func (c *txLRU) EvictFromHeight(forkHeight uint32) int {
	evicted := 0
	for i := range c.shards {
		sh := &c.shards[i]
		sh.mu.Lock()
		for txid, el := range sh.items {
			entry := el.Value.(*txLRUEntry)
			if entry != nil && entry.tx != nil && entry.tx.MerklePath != nil && entry.tx.MerklePath.BlockHeight >= forkHeight {
				sh.ll.Remove(el)
				delete(sh.items, txid)
				evicted++
			}
		}
		sh.mu.Unlock()
	}
	return evicted
}
