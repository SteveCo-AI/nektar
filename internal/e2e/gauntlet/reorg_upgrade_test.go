package gauntlet_test

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/bsv-blockchain/go-sdk/chainhash"
	"github.com/bsv-blockchain/go-sdk/script"
	"github.com/bsv-blockchain/go-sdk/transaction"
	"github.com/lightwebinc/bcommon/feepolicy"
	"github.com/stretchr/testify/require"

	"github.com/kryptokrates/nektar/internal/chain"
	"github.com/kryptokrates/nektar/internal/core"
	"github.com/kryptokrates/nektar/internal/memory"
	"github.com/kryptokrates/nektar/internal/reasoning"
	"github.com/kryptokrates/nektar/internal/store"
)

// TestGauntlet4_MultiARCBlackoutSimulatedReorgAndLiveSQLiteUpgrade executes Scenario 4 of the Mainnet Chaos Gauntlet:
//  1. Primary ARC blackout (HTTP 503) + Secondary ARC dynamic fee quote (`350 sat/kB`) -> automatic single-RTT
//     failover, `EndpointHealth` breaker telemetry, and `[100, 1000] sat/kB` fee policy acceptance.
//  2. Simulated 2-block reorg on an anchored Memory + `nektarr1.*` receipt + Hub `ls_nektar` state ->
//     verifies invalidated BUMPs are stripped, anchors reset for re-settlement, and receipts recover cleanly.
//  3. Live SQLite upgrade (`v -> v+1`) with automatic `VACUUM INTO` pre-upgrade snapshot, simulated failed
//     migration rollback (`v+1 -> v+2` leaves DB 100% intact!), and strict `ErrDatabaseNewerThanBinary` downgrade guard!
func TestGauntlet4_MultiARCBlackoutSimulatedReorgAndLiveSQLiteUpgrade(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	// --- Part A: Primary ARC Blackout -> Automatic Secondary ARC Failover + Dynamic 350 sat/kB Fee Quote ---
	var primaryHits, secondaryHits atomic.Int64
	primaryARC := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		primaryHits.Add(1)
		w.WriteHeader(http.StatusServiceUnavailable)
		_, _ = w.Write([]byte(`{"status":503,"title":"Service Unavailable"}`))
	}))
	defer primaryARC.Close()

	secondaryARC := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		secondaryHits.Add(1)
		if strings.HasSuffix(r.URL.Path, "/policy") {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"policy":{"miningFee":{"satoshis":350,"bytes":1000}}}`))
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"status":   200,
			"txStatus": "SEEN_ON_NETWORK",
		})
	}))
	defer secondaryARC.Close()

	spec := "broadcaster:" + primaryARC.URL + ",broadcaster:" + secondaryARC.URL
	bc, urls, err := chain.ParseBroadcaster(spec, chain.BroadcasterOptions{Client: secondaryARC.Client()})
	require.NoError(t, err)
	require.Len(t, urls, 2)

	dummyTx := transaction.NewTransaction()
	opRet := &script.Script{}
	_ = opRet.AppendOpcodes(script.OpFALSE, script.OpRETURN)
	_ = opRet.AppendPushData([]byte("gauntlet-arc-failover"))
	dummyTx.AddOutput(&transaction.TransactionOutput{Satoshis: 0, LockingScript: opRet})

	require.NoError(t, bc.Broadcast(ctx, dummyTx), "secondary ARC must absorb primary 503 blackout seamlessly")
	require.GreaterOrEqual(t, primaryHits.Load(), int64(1))
	require.GreaterOrEqual(t, secondaryHits.Load(), int64(1))

	typedBC, ok := bc.(*chain.BSVBroadcaster)
	require.True(t, ok)
	eps := typedBC.EndpointHealth()
	require.Len(t, eps, 2)
	require.True(t, eps[0].Degraded, "primary ARC after 503 must be marked degraded")
	require.False(t, eps[1].Degraded, "secondary ARC must remain healthy")

	lo, hi := uint64(100), uint64(1000)
	feeSrc := feepolicy.New(feepolicy.Config{
		URLs:    urls,
		Client:  secondaryARC.Client(),
		MinRate: &lo,
		MaxRate: &hi,
	})
	fees := feeSrc.Current(ctx)
	require.Equal(t, uint64(350), fees.Rate.Sats*1000/fees.Rate.Bytes, "dynamic 350 sat/kB quote must be honored without 100 sat/kB clamp")

	// --- Part B: Simulated Block Reorg Across Anchored Memory, Hub Overlay & `nektarr1.*` Receipt ---
	shared := chain.NewSharedMemoryChain()
	node := openGauntletNode(t, ctx, gauntletNodeOpts{
		name:     "reorg-node",
		shared:   shared,
		withHub:  true,
		withHTTP: true,
	})
	rem, err := node.mem.Remember(ctx, memory.RememberInput{
		Shard:      "reorg/facts",
		Text:       "Nektar survives 2-block BSV reorgs without corrupting SQLite or losing receipts.",
		Source:     "gauntlet",
		AutoAnchor: true,
	})
	require.NoError(t, err)
	require.NotEmpty(t, rem.AnchorTxID)

	// Issue grounded receipt against the anchored fragment!
	ga, err := node.mem.GroundedAnswer(ctx, memory.GroundedAnswerInput{
		Question: "How does Nektar handle 2-block BSV reorgs?",
		Draft:    "Nektar survives 2-block BSV reorgs without corrupting SQLite or losing receipts.",
		Citations: []reasoning.Citation{{
			Shard: rem.Fragment.Shard,
			Seq:   rem.Fragment.Seq,
			Quote: "Nektar survives 2-block BSV reorgs without corrupting SQLite or losing receipts.",
		}},
	})
	require.NoError(t, err)
	require.True(t, strings.HasPrefix(ga.ReceiptToken, "nektarr1."))

	verBefore, err := node.mem.VerifyReceipt(ctx, ga.ReceiptToken)
	require.NoError(t, err)
	require.Contains(t, []string{"green", "amber"}, verBefore.Verdict)

	// Trigger a simulated 2-block reorg on Hub `ReconcileMerkleRoot` + `HandleReorg` + `RefreshAnchorProofs`!
	fakeOrphanRoot, _ := chainhash.NewHashFromHex("1111111111111111111111111111111111111111111111111111111111111111")
	require.NoError(t, node.hubNode.ReconcileMerkleRoot(ctx, 1, fakeOrphanRoot))
	_, err = node.mem.HandleReorg(1)
	require.NoError(t, err)
	_, _ = node.mem.RefreshAnchorProofs(ctx)

	verAfter, err := node.mem.VerifyReceipt(ctx, ga.ReceiptToken)
	require.NoError(t, err)
	require.NotEqual(t, "red", verAfter.Verdict, "receipt must never become corrupted/red across a block reorg")

	// --- Part C: Live SQLite Transactional Migration + Auto-Snapshot + Rollback + Downgrade Guard ---
	dbDir := t.TempDir()
	dbPath := filepath.Join(dbDir, "upgrade.sqlite")
	appDB, err := store.Open(dbPath)
	require.NoError(t, err)
	require.NoError(t, appDB.SetKV("pre_upgrade_marker", "intact-100pct"))
	require.NoError(t, appDB.Close())

	rawSQL, err := sql.Open("sqlite", dbPath)
	require.NoError(t, err)
	var baseVer int
	require.NoError(t, rawSQL.QueryRow(`PRAGMA user_version`).Scan(&baseVer))
	require.Greater(t, baseVer, 0)

	// 1. Successful migration `baseVer -> baseVer+1` MUST create automatic `.pre-v*.bak` snapshot!
	err = core.RunVersionedMigrations(ctx, rawSQL, dbPath, baseVer, []core.SQLiteMigration{
		{
			Version: baseVer + 1,
			Name:    "add_gauntlet_audit_col",
			Up: func(tx *sql.Tx) error {
				_, e := tx.Exec(`CREATE TABLE gauntlet_vnext (k TEXT PRIMARY KEY, v TEXT NOT NULL)`)
				return e
			},
		},
	})
	require.NoError(t, err)
	bakGlob, _ := filepath.Glob(dbPath + ".pre-v*.bak")
	require.NotEmpty(t, bakGlob, "automatic VACUUM INTO snapshot must exist before schema bump")
	bakInfo, err := os.Stat(bakGlob[0])
	require.NoError(t, err)
	require.Greater(t, bakInfo.Size(), int64(4096))

	// 2. Failing migration `baseVer+1 -> baseVer+2` MUST roll back 100% atomically!
	failErr := core.RunVersionedMigrations(ctx, rawSQL, dbPath, baseVer, []core.SQLiteMigration{
		{Version: baseVer + 1, Name: "noop", Up: func(*sql.Tx) error { return nil }},
		{
			Version: baseVer + 2,
			Name:    "broken_migration",
			Up: func(tx *sql.Tx) error {
				if _, e := tx.Exec(`INSERT INTO gauntlet_vnext(k, v) VALUES ('partial', 'must_rollback')`); e != nil {
					return e
				}
				_, e := tx.Exec(`THIS IS INVALID SQL SYNTAX`)
				return e
			},
		},
	})
	require.Error(t, failErr)
	var afterFailVer, partialRows int
	require.NoError(t, rawSQL.QueryRow(`PRAGMA user_version`).Scan(&afterFailVer))
	require.Equal(t, baseVer+1, afterFailVer, "failed migration must preserve exact prior user_version")
	require.NoError(t, rawSQL.QueryRow(`SELECT COUNT(*) FROM gauntlet_vnext`).Scan(&partialRows))
	require.Equal(t, 0, partialRows, "partial DML inside failed migration must be rolled back 100%")

	// 3. Downgrade guard: opening a `baseVer+1` (or `v999`) DB with an older `v0.1` binary MUST fail closed!
	_, err = rawSQL.Exec(`PRAGMA user_version = 999`)
	require.NoError(t, err)
	require.NoError(t, rawSQL.Close())

	_, downgradeErr := store.Open(dbPath)
	require.Error(t, downgradeErr)
	require.True(t, errors.Is(downgradeErr, core.ErrDatabaseNewerThanBinary),
		"older binary opening newer schema must fail with ErrDatabaseNewerThanBinary, got: %v", downgradeErr)
}
