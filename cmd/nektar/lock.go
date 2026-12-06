package main

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"time"

	"github.com/kryptokrates/nektar/internal/server"
)

var (
	heldLocksMu sync.Mutex
	heldLocks   = make(map[string]int)
)

func cleanLockKey(dataDir string) string {
	if abs, err := filepath.Abs(dataDir); err == nil {
		return filepath.Clean(abs)
	}
	return filepath.Clean(dataDir)
}

type lockFileRecord struct {
	PID       int    `json:"pid"`
	StartedAt int64  `json:"startedAt"`
	Listen    string `json:"listen,omitempty"`
}

// acquireInstanceLockIfUnheld acquires the OS advisory lock for dataDir unless the current
// process already holds it (e.g., nektar serve / mcp / hub / hook calling openRuntime after locking).
func acquireInstanceLockIfUnheld(dataDir, listenAddr string) (func(), error) {
	if dataDir == "" || dataDir == ":memory:" {
		return func() {}, nil
	}
	key := cleanLockKey(dataDir)
	heldLocksMu.Lock()
	if heldLocks[key] > 0 {
		heldLocksMu.Unlock()
		return func() {}, nil
	}
	heldLocksMu.Unlock()
	return acquireInstanceLock(dataDir, listenAddr)
}

// acquireInstanceLock acquires a kernel-managed non-blocking OS advisory lock (flock / LockFileEx)
// on <dataDir>/instance.lock so concurrent processes cannot race on SQLite/wallet/workflows data,
// and the OS automatically releases the lock on SIGKILL/crash with zero stale-file TOCTOU race.
func acquireInstanceLock(dataDir, listenAddr string) (func(), error) {
	if dataDir == "" || dataDir == ":memory:" {
		return func() {}, nil
	}
	if err := os.MkdirAll(dataDir, 0o750); err != nil {
		return nil, fmt.Errorf("instance.lock mkdir: %w", err)
	}
	lockPath := filepath.Join(dataDir, "instance.lock")
	f, err := os.OpenFile(lockPath, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, fmt.Errorf("nektar: open %s: %w", lockPath, err)
	}
	if err := lockFileExclusive(f); err != nil {
		_ = f.Close()
		return nil, describeLockConflict(lockPath, dataDir, err)
	}

	key := cleanLockKey(dataDir)
	heldLocksMu.Lock()
	heldLocks[key]++
	heldLocksMu.Unlock()

	rec := lockFileRecord{
		PID:       os.Getpid(),
		StartedAt: time.Now().Unix(),
		Listen:    listenAddr,
	}
	b, _ := json.MarshalIndent(rec, "", "  ")
	_ = f.Truncate(0)
	_, _ = f.Seek(0, 0)
	_, _ = f.Write(b)
	_ = f.Sync()

	var releaseOnce sync.Once
	return func() {
		releaseOnce.Do(func() {
			heldLocksMu.Lock()
			if heldLocks[key] <= 1 {
				delete(heldLocks, key)
			} else {
				heldLocks[key]--
			}
			heldLocksMu.Unlock()
			_ = unlockFileExclusive(f)
			_ = f.Close()
		})
	}, nil
}

func describeLockConflict(lockPath, dataDir string, lockErr error) error {
	var prev lockFileRecord
	if raw, rErr := os.ReadFile(lockPath); rErr == nil {
		_ = json.Unmarshal(raw, &prev)
	}
	if prev.PID <= 0 {
		prev = readDaemonLockFallback(dataDir)
	}
	if prev.PID > 0 {
		return fmt.Errorf("nektar: another daemon (pid=%d, listen=%s) is already running for %s — connect with `nektar mcp` or `nektar up --open`, or stop it with `nektar down` (pid %d)",
			prev.PID, prev.Listen, dataDir, prev.PID)
	}
	return fmt.Errorf("nektar: another instance already holds %s — connect with `nektar mcp` or `nektar up --open`, or stop it with `nektar down` (%w)", lockPath, lockErr)
}

func readDaemonLockFallback(dataDir string) lockFileRecord {
	raw, err := os.ReadFile(server.DaemonInfoPath(dataDir))
	if err != nil {
		return lockFileRecord{}
	}
	var dInfo server.DaemonInfo
	if json.Unmarshal(raw, &dInfo) != nil || dInfo.PID <= 0 {
		return lockFileRecord{}
	}
	return lockFileRecord{PID: dInfo.PID, Listen: dInfo.URL}
}
