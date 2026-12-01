package chaos_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/lightwebinc/bcommon/wirewallet"

	"github.com/kryptokrates/nektar/internal/bstack"
	"github.com/kryptokrates/nektar/internal/chain"
	"github.com/kryptokrates/nektar/internal/core"
	"github.com/kryptokrates/nektar/internal/memory"
	"github.com/kryptokrates/nektar/internal/memrepo"
	"github.com/kryptokrates/nektar/internal/store"
	nwallet "github.com/kryptokrates/nektar/internal/wallet"
)

func openDiskNode(t *testing.T, ctx context.Context, dir string, shared *chain.SharedMemoryChain) (*store.DB, *chain.Port, *bstack.FileObjectStore, *memory.Service) {
	t.Helper()
	db, err := store.Open(filepath.Join(dir, "nektar.sqlite"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	port, err := chain.Open(ctx, chain.Config{
		Network:           "memory",
		DataDir:           dir,
		SharedMemoryChain: shared,
		SpendGuard: core.SpendGuardOpts{
			MaxFeeSatsPerTx: 250_000,
			MaxSpendSatsDay: 5_000_000,
			StatePath:       filepath.Join(dir, "spend-guard.json"),
		},
	})
	if err != nil {
		_ = db.Close()
		t.Fatalf("chain.Open: %v", err)
	}
	obj, err := bstack.NewFileObjectStore(dir)
	if err != nil {
		_ = port.Close()
		_ = db.Close()
		t.Fatalf("NewFileObjectStore: %v", err)
	}
	mem, err := memory.New(db, port, bstack.NewGroupRegistry(), obj, memory.Config{})
	if err != nil {
		_ = port.Close()
		_ = db.Close()
		t.Fatalf("memory.New: %v", err)
	}
	return db, port, obj, mem
}

func TestConcurrentCapsuleMergeQuarantineAnchorCrashAndWireWalletE2E(t *testing.T) {
	ctx := context.Background()
	shared := chain.NewSharedMemoryChain()

	t.Run("ConcurrentImportCapsuleDiff3QuarantineAndTamperedStreamReject", func(t *testing.T) {
		sellerDir := t.TempDir()
		sDB, sPort, _, sellerMem := openDiskNode(t, ctx, sellerDir, shared)
		defer func() {
			_ = sellerMem.Close()
			_ = sPort.Close()
			_ = sDB.Close()
		}()

		if _, err := sellerMem.Remember(ctx, memory.RememberInput{
			Shard:  "kb",
			Path:   "shared.md",
			Text:   "seller-rule: enforce dual-witness PoW headers on mainnet",
			Public: true,
		}); err != nil {
			t.Fatalf("seller Remember shared.md: %v", err)
		}
		if _, err := sellerMem.Remember(ctx, memory.RememberInput{
			Shard:  "kb",
			Path:   "runbook/spv.md",
			Text:   "verify BUMP Merkle root before releasing BRC-29 payment",
			Public: true,
		}); err != nil {
			t.Fatalf("seller Remember spv.md: %v", err)
		}
		if _, err := sellerMem.AnchorShard(ctx, "kb"); err != nil {
			t.Fatalf("seller AnchorShard: %v", err)
		}
		_, _, capRaw, err := sellerMem.ExportCapsule(ctx, "kb", "main", "")
		if err != nil {
			t.Fatalf("seller ExportCapsule: %v", err)
		}

		// Serve clean, truncated, and byte-tampered .nkt streams over HTTP.
		capSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case "/clean.nkt":
				_, _ = w.Write(capRaw)
			case "/truncated.nkt":
				_, _ = w.Write(capRaw[:len(capRaw)/2])
			case "/tampered.nkt":
				bad := append([]byte(nil), capRaw...)
				bad[len(bad)-12] ^= 0xff
				_, _ = w.Write(bad)
			default:
				http.NotFound(w, r)
			}
		}))
		defer capSrv.Close()

		buyerDir := t.TempDir()
		bDB, bPort, bObj, buyerMem := openDiskNode(t, ctx, buyerDir, shared)
		defer func() {
			_ = buyerMem.Close()
			_ = bPort.Close()
			_ = bDB.Close()
		}()

		// Buyer has a local conflicting edit on shared.md on main.
		if _, err := buyerMem.Remember(ctx, memory.RememberInput{
			Shard:  "kb",
			Path:   "shared.md",
			Text:   "buyer-local-rule: keep strict zero-conf floor disabled",
			Public: true,
		}); err != nil {
			t.Fatalf("buyer Remember shared.md: %v", err)
		}

		// Negative checks: truncated and tampered HTTP .nkt streams MUST fail closed!
		for _, badPath := range []string{"/truncated.nkt", "/tampered.nkt"} {
			resp, gErr := capSrv.Client().Get(capSrv.URL + badPath)
			if gErr != nil {
				t.Fatalf("GET %s: %v", badPath, gErr)
			}
			badBytes, _ := io.ReadAll(resp.Body)
			resp.Body.Close()
			if _, impErr := buyerMem.ImportCapsule(ctx, badBytes, "", "kb", "main", true); impErr == nil {
				t.Fatalf("SECURITY FAILURE: %s was accepted by ImportCapsule!", badPath)
			}
		}

		// Run 8 concurrent goroutines performing ImportCapsule + Remember + Recall under -race!
		var wg sync.WaitGroup
		var quarantineCount atomic.Int32
		errCh := make(chan error, 16)
		for i := range 8 {
			wg.Add(1)
			go func(worker int) {
				defer wg.Done()
				if worker%2 == 0 {
					imp, iErr := buyerMem.ImportCapsule(ctx, capRaw, "", "kb", "main", true)
					if iErr != nil {
						errCh <- fmt.Errorf("worker %d ImportCapsule: %w", worker, iErr)
						return
					}
					if strings.HasPrefix(imp.QuarantineBranch, "fork/") {
						quarantineCount.Add(1)
					}
				} else {
					if _, rErr := buyerMem.Remember(ctx, memory.RememberInput{
						Shard:  "kb",
						Path:   fmt.Sprintf("local/worker-%d.md", worker),
						Text:   fmt.Sprintf("concurrent local note from worker %d", worker),
						Public: true,
					}); rErr != nil {
						errCh <- fmt.Errorf("worker %d Remember: %w", worker, rErr)
						return
					}
				}
				_, _ = buyerMem.Recall(ctx, memory.RecallInput{Shard: "kb"})
			}(i)
		}
		wg.Wait()
		close(errCh)
		for e := range errCh {
			t.Fatalf("concurrent race failure: %v", e)
		}
		if quarantineCount.Load() == 0 {
			t.Fatal("expected conflicting capsule imports to quarantine onto fork/*")
		}

		// Verify buyer's main branch NEVER had shared.md clobbered!
		_, mainTree, mainBlobs, err := buyerMem.RepoTree(ctx, "kb", "main", "")
		if err != nil {
			t.Fatalf("RepoTree main: %v", err)
		}
		foundShared := false
		for _, ent := range mainTree.Entries {
			if ent.Path == "shared.md" {
				foundShared = true
				got := string(memrepo.ResolveBlobBytes(mainBlobs[ent.BlobHash], bObj))
				if got != "buyer-local-rule: keep strict zero-conf floor disabled" {
					t.Fatalf("buyer main shared.md was clobbered under concurrency! got %q", got)
				}
			}
		}
		if !foundShared {
			t.Fatal("shared.md missing from buyer main branch")
		}
	})

	t.Run("PendingAnchorCrashRecoveryRestoresZKLeavesAndGitTag", func(t *testing.T) {
		nodeDir := t.TempDir()
		db1, port1, _, mem1 := openDiskNode(t, ctx, nodeDir, shared)

		frag, err := mem1.Remember(ctx, memory.RememberInput{
			Shard:     "crash-ops",
			Text:      "Anchor crash recovery must restore ZK leaves and anchor/0 tag.",
			Public:    true,
			Distilled: true,
		})
		if err != nil {
			t.Fatalf("Remember: %v", err)
		}
		// Snapshot pre-anchor SQLite state (where `anchors`, `zk_leaf`, and `anchor/0` do NOT yet exist!).
		preAnchorPath := filepath.Join(t.TempDir(), "pre-anchor.sqlite")
		if err := db1.VacuumInto(ctx, preAnchorPath); err != nil {
			t.Fatalf("VacuumInto pre-anchor snapshot: %v", err)
		}
		// Broadcast a real NektarAnchor UTXO on SharedMemoryChain!
		anc, err := mem1.AnchorShard(ctx, "crash-ops")
		if err != nil {
			t.Fatalf("AnchorShard: %v", err)
		}
		savedPending := store.PendingAnchor{
			Shard:         "crash-ops",
			N:             anc.N,
			Seqs:          []int64{frag.Seq},
			RootHex:       anc.RootHex,
			ChainedHex:    anc.ChainedHex,
			StateHash:     anc.StateHash,
			MmrRoot:       anc.MmrRoot,
			ZKRoot:        anc.ZKRoot,
			BatchMetaJSON: anc.BatchMetaJSON,
			TxID:          anc.TxID,
			Beef:          anc.Beef,
			CreatedAt:     anc.CreatedAt,
		}
		_ = mem1.Close()
		_ = port1.Close()
		_ = db1.Close()

		// Restore pre-anchor SQLite snapshot and write ONLY `pending_anchors`, reproducing a power loss
		// right after broadcast BEFORE `RecordBatchAnchor` / `UpdateBatchZKLeaves` / `recordAnchorTag`!
		preBytes, err := os.ReadFile(preAnchorPath)
		if err != nil {
			t.Fatal(err)
		}
		_ = os.Remove(filepath.Join(nodeDir, "nektar.sqlite-wal"))
		_ = os.Remove(filepath.Join(nodeDir, "nektar.sqlite-shm"))
		if err := os.WriteFile(filepath.Join(nodeDir, "nektar.sqlite"), preBytes, 0o600); err != nil {
			t.Fatal(err)
		}
		dbSim, err := store.Open(filepath.Join(nodeDir, "nektar.sqlite"))
		if err != nil {
			t.Fatalf("reopen store: %v", err)
		}
		if err := dbSim.SavePendingAnchor(savedPending); err != nil {
			t.Fatalf("SavePendingAnchor: %v", err)
		}
		_ = dbSim.Close()

		// Reboot full node from disk and run ReconcilePendingAnchors!
		db2, port2, _, mem2 := openDiskNode(t, ctx, nodeDir, shared)
		defer func() {
			_ = mem2.Close()
			_ = port2.Close()
			_ = db2.Close()
		}()
		if _, err := mem2.ReconcilePendingAnchors(ctx); err != nil {
			t.Fatalf("ReconcilePendingAnchors: %v", err)
		}
		zkLeaves, err := db2.ListBatchZKLeaves("crash-ops", 0)
		if err != nil || len(zkLeaves) != 1 || zkLeaves[0] == "" {
			t.Fatalf("Regression [F-1.1]: expected non-empty ZK leaves after crash recovery, got leaves=%v err=%v", zkLeaves, err)
		}
		if _, err := db2.GetMemTag("crash-ops", "anchor/0"); err != nil {
			t.Fatalf("Regression [F-1.1]: expected signed anchor/0 Git tag after crash recovery: %v", err)
		}
	})

	t.Run("WireWalletClientModePreBroadcastBRC29JournalAndUncertainTimeout", func(t *testing.T) {
		desktopEng, err := nwallet.Open(nwallet.Config{
			Dir:           t.TempDir(),
			InMemoryStore: true,
			Mainnet:       false,
		})
		if err != nil {
			t.Fatalf("nwallet.Open desktop: %v", err)
		}
		defer desktopEng.Close()

		wireHandler := wirewallet.Serve(desktopEng)
		var failCreateAction atomic.Bool
		proxySrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if failCreateAction.Load() && strings.Contains(strings.ToLower(r.URL.Path), "createaction") {
				w.WriteHeader(http.StatusServiceUnavailable)
				_, _ = w.Write([]byte("simulated BSV Desktop timeout after signing"))
				return
			}
			wireHandler.ServeHTTP(w, r)
		}))
		defer proxySrv.Close()

		clientDir := t.TempDir()
		cPort, err := chain.Open(ctx, chain.Config{
			Network:       "testnet",
			DataDir:       clientDir,
			WalletMode:    "client",
			WalletWireURL: proxySrv.URL,
			SpendGuard: core.SpendGuardOpts{
				MaxFeeSatsPerTx: 5000,
				MaxSpendSatsDay: 1000,
				ReservationTTL:  200 * time.Millisecond,
			},
		})
		if err != nil {
			t.Fatalf("chain.Open client mode: %v", err)
		}
		defer cPort.Close()

		if cPort.WalletMode() != "client" {
			t.Fatalf("expected sticky client wallet mode, got %q", cPort.WalletMode())
		}

		// Force uncertain HTTP 503 during BRC-29 Send: verify pre-broadcast journal file is preserved
		// on disk (`[F-9.1]`) and SpendGuard reservation recovers cleanly after ReservationTTL!
		failCreateAction.Store(true)
		_, sendErr := cPort.Send(ctx, nwallet.SendArgs{
			ToIdentityKey: desktopEng.IdentityPubHex(),
			Satoshis:      600,
			Description:   "brc29-client-timeout-test",
		})
		if !errors.Is(sendErr, nwallet.ErrBroadcastUnknown) {
			t.Fatalf("expected ErrBroadcastUnknown on 503 wirewallet CreateAction, got %v", sendErr)
		}

		entries, rErr := os.ReadDir(filepath.Join(clientDir, "client-txs"))
		if rErr != nil {
			t.Fatalf("read client-txs dir: %v", rErr)
		}
		foundJournal := false
		for _, e := range entries {
			if strings.HasPrefix(e.Name(), "pending-brc29-") && strings.HasSuffix(e.Name(), ".json") {
				raw, _ := os.ReadFile(filepath.Join(clientDir, "client-txs", e.Name()))
				var rec map[string]any
				if json.Unmarshal(raw, &rec) == nil && rec["derivationPrefix"] != "" && rec["derivationSuffix"] != "" {
					foundJournal = true
				}
			}
		}
		if !foundJournal {
			t.Fatal("Regression [F-9.1]: expected pending-brc29-*.json nonce journal persisted before uncertain client broadcast")
		}

		// Immediate second 600-sat attempt must be blocked while reservation is active (< 200ms TTL).
		if _, err := cPort.SpendGuard().Reserve(10, 600); !errors.Is(err, core.ErrDailyCapExceeded) {
			t.Fatalf("expected active uncertain reservation to hold SpendGuard budget, got %v", err)
		}
		// After ReservationTTL (250ms), orphaned reservation releases instead of permanently locking the node!
		time.Sleep(250 * time.Millisecond)
		resID, err := cPort.SpendGuard().Reserve(10, 600)
		if err != nil {
			t.Fatalf("expected SpendGuard reservation to expire after ReservationTTL, got %v", err)
		}
		cPort.SpendGuard().CancelReservation(resID)
		_ = bytes.Buffer{}
	})
}
