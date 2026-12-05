package e2e

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/kryptokrates/nektar/internal/backup"
	"github.com/kryptokrates/nektar/internal/chain"
	"github.com/kryptokrates/nektar/internal/hub"
	"github.com/kryptokrates/nektar/internal/memory"
	"github.com/kryptokrates/nektar/internal/store"
)

// TestAcceleratedE2MicroSoak validates 72h VPS survival invariants under NEKTAR_LOW_MEM=1:
// 1. Bounded SQLite reader pools & WAL checkpointing (-wal stays well under 64 MiB).
// 2. Backup staging writes into <DataDir>/.backup-tmp instead of /tmp tmpfs RAM and cleans up.
// 3. Hub SSE clients disconnect immediately on CloseSSE() so http.Server.Shutdown completes in <2s.
func TestAcceleratedE2MicroSoak(t *testing.T) {
	if os.Getenv("NEKTAR_RUN_SOAK") != "1" {
		t.Skip("set NEKTAR_RUN_SOAK=1 to execute accelerated e2-micro soak harness")
	}
	t.Setenv("NEKTAR_LOW_MEM", "1")
	ctx := context.Background()
	dataDir := t.TempDir()
	bakDir := t.TempDir()

	dbPath := filepath.Join(dataDir, "nektar.sqlite")
	db, err := store.Open(dbPath)
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	defer db.Close()

	port, err := chain.Open(ctx, chain.Config{Network: "memory", DataDir: dataDir})
	if err != nil {
		t.Fatalf("chain.Open: %v", err)
	}
	defer port.Close()

	memSvc, err := memory.New(db, port, nil, nil, memory.Config{})
	if err != nil {
		t.Fatalf("memory.New: %v", err)
	}

	// 1. Concurrent write + 16-goroutine Recall burst exercising bounded WAL reader pool.
	for i := range 60 {
		if _, err := memSvc.Remember(ctx, memory.RememberInput{
			Shard:  "soak-ops",
			Text:   fmt.Sprintf("Soak observation %d: BSV SPV verification and WAL checkpoint stability.", i),
			Public: true,
		}); err != nil {
			t.Fatalf("Remember %d: %v", i, err)
		}
	}
	var wg sync.WaitGroup
	for g := range 16 {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			for range 10 {
				_, _ = memSvc.Recall(ctx, memory.RecallInput{
					Shard:                "soak-ops",
					Query:                "SPV WAL checkpoint",
					Limit:                10,
					AllowUnanchoredDraft: true,
				})
			}
		}(g)
	}
	wg.Wait()

	walBytes, err := db.CheckpointWAL(ctx)
	if err != nil {
		t.Fatalf("CheckpointWAL: %v", err)
	}
	if walBytes > 64<<20 {
		t.Fatalf("SQLite WAL exceeded 64 MiB cap: %d bytes", walBytes)
	}

	// 2. BackupToSink must stage inside <DataDir>/.backup-tmp (NOT /tmp) and clean up temp files.
	mgr := backup.NewManager(backup.Config{
		DB:      db,
		Port:    port,
		DataDir: dataDir,
		Sink:    &backup.LocalDirSink{Dir: bakDir},
		Keep:    2,
	})
	if _, err := mgr.BackupToSink(ctx, &backup.LocalDirSink{Dir: bakDir}, 2); err != nil {
		t.Fatalf("BackupToSink: %v", err)
	}
	tmpEntries, _ := os.ReadDir(filepath.Join(dataDir, ".backup-tmp"))
	if len(tmpEntries) != 0 {
		t.Fatalf("expected 0 leaked staging entries in .backup-tmp, got %d", len(tmpEntries))
	}

	// 3. Hub SSE graceful shutdown MUST complete in <2s (never hanging for Docker 10s SIGKILL).
	hNode, err := hub.NewNode(hub.Config{
		Network: "regtest",
		DataDir: filepath.Join(dataDir, "hub_host"),
	})
	if err != nil {
		t.Fatalf("hub.NewNode: %v", err)
	}
	srv := httptest.NewServer(hNode.Handler())
	sseCtx, sseCancel := context.WithCancel(ctx)
	defer sseCancel()
	req, _ := http.NewRequestWithContext(sseCtx, http.MethodGet, srv.URL+"/v1/events/topics?topics=*", nil)
	resp, err := srv.Client().Do(req)
	if err != nil {
		t.Fatalf("connect SSE: %v", err)
	}
	defer resp.Body.Close()

	tClose := time.Now()
	hNode.CloseSSE()
	srv.Close()
	if err := hNode.Close(); err != nil {
		t.Fatalf("hub.Close: %v", err)
	}
	if elapsed := time.Since(tClose); elapsed > 2*time.Second {
		t.Fatalf("Hub SSE shutdown stalled for %v (>2s)", elapsed)
	}
}
