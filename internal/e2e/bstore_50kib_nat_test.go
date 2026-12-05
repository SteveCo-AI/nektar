package e2e

import (
	"bytes"
	"context"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/kryptokrates/nektar/internal/backup"
	"github.com/kryptokrates/nektar/internal/bstack"
	"github.com/kryptokrates/nektar/internal/chain"
	"github.com/kryptokrates/nektar/internal/core"
	"github.com/kryptokrates/nektar/internal/discovery"
	"github.com/kryptokrates/nektar/internal/hub"
	"github.com/kryptokrates/nektar/internal/market"
	"github.com/kryptokrates/nektar/internal/memory"
	"github.com/kryptokrates/nektar/internal/spendpolicy"
	"github.com/kryptokrates/nektar/internal/store"
)

func TestRealBstoreProvider50KiBNATCapsuleAndBackup(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	t.Setenv("NEKTAR_BSTORE_PROVIDERS", "")

	shared := chain.NewSharedMemoryChain()

	// 1. Fail-closed verification: a Hub WITHOUT EnableBstore must NOT allow a NAT Seller (`PublicURL == ""`)
	//    to quote a >12 KiB (50 KiB) Capsule that the Buyer could never download!
	noBstoreHub, err := hub.NewNode(hub.Config{
		Network:      "memory",
		EnableBbox:   true,
		EnableBstore: false,
	})
	if err != nil {
		t.Fatalf("hub.NewNode(noBstore): %v", err)
	}
	t.Cleanup(func() { _ = noBstoreHub.Close() })
	noBstoreSrv := httptest.NewServer(noBstoreHub.Handler())
	t.Cleanup(func() {
		noBstoreSrv.CloseClientConnections()
		noBstoreSrv.Close()
	})

	mkNATAgent := func(hubURL, office string) (*store.DB, *chain.Port, *memory.Service, *market.Engine, *market.Broker) {
		dir := t.TempDir()
		db, oErr := store.Open(filepath.Join(dir, "nektar.sqlite"))
		if oErr != nil {
			t.Fatal(oErr)
		}
		t.Cleanup(func() { _ = db.Close() })
		port, pErr := chain.Open(ctx, chain.Config{
			Network:           "memory",
			DataDir:           dir,
			SharedMemoryChain: shared,
			SpendGuard:        core.SpendGuardOpts{MaxFeeSatsPerTx: 50_000, MaxSpendSatsDay: 500_000},
		})
		if pErr != nil {
			t.Fatal(pErr)
		}
		t.Cleanup(func() { _ = port.Close() })
		objs, fErr := bstack.OpenNativeBackendStore(filepath.Join(dir, "chirp"), "")
		if fErr != nil {
			t.Fatal(fErr)
		}
		mem, mErr := memory.New(db, port, bstack.NewGroupRegistry(), objs, memory.Config{})
		if mErr != nil {
			t.Fatal(mErr)
		}
		t.Cleanup(func() { _ = mem.Close() })
		disc := discovery.New(mem, []string{hubURL}, nil)
		eng := market.NewEngine(mem, market.DefaultPolicy())
		br := market.NewBroker(mem, eng, disc, market.BrokerConfig{
			PublicURL:      "", // strictly behind NAT!
			BboxOffice:     office,
			CollectTimeout: 1200 * time.Millisecond,
			GraceTimeout:   150 * time.Millisecond,
		})
		eng.SetBroker(br)
		_, _ = spendpolicy.ApprovePolicyPreset(db, eng.Policy(), "buyer", []string{"bstore-large"}, "test")
		_, _ = spendpolicy.ApprovePolicyPreset(db, eng.Policy(), "seller", []string{"bstore-large"}, "test")
		t.Cleanup(market.AttachTestWorkflows(br))
		br.Start(ctx)
		t.Cleanup(br.Stop)
		return db, port, mem, eng, br
	}

	var sb strings.Builder
	sb.WriteString("50KiB verified BSV consensus specification header:\n")
	const alphabet = "abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789 "
	x := uint64(0x9e3779b97f4a7c15)
	for sb.Len() < 52*1024 {
		x ^= x << 13
		x ^= x >> 7
		x ^= x << 17
		sb.WriteByte(alphabet[x%uint64(len(alphabet))])
		if sb.Len()%80 == 0 {
			sb.WriteByte('\n')
		}
	}
	large50KiB := sb.String()

	_, _, sellerNoBsMem, _, sellerNoBsBr := mkNATAgent(noBstoreSrv.URL, noBstoreHub.DefaultBboxOffice())
	_, _, _, _, buyerNoBsBr := mkNATAgent(noBstoreSrv.URL, noBstoreHub.DefaultBboxOffice())
	if !sellerNoBsBr.WaitConnected(ctx, 1, 5*time.Second) || !buyerNoBsBr.WaitConnected(ctx, 1, 5*time.Second) {
		t.Fatal("agents failed to connect to noBstoreHub")
	}
	if _, err := sellerNoBsMem.Remember(ctx, memory.RememberInput{
		Shard: "caps/big50k", Path: "SPEC.md", Text: large50KiB, Public: true, Distilled: true, AutoAnchor: true,
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := sellerNoBsBr.ArmSell(ctx, market.SellInput{
		Shard: "caps/big50k", Domains: []string{"bstore-large"}, PriceSats: 40, AllowRaw: true,
	}); err != nil {
		t.Fatal(err)
	}
	noBsDeal, _ := buyerNoBsBr.Want(ctx, market.WantRequest{
		Domains: []string{"bstore-large"}, Question: "50KiB verified BSV consensus specification", MaxSats: 100, CollectTimeout: 800 * time.Millisecond,
	})
	if noBsDeal != nil && noBsDeal.Status == "settled" {
		t.Fatal("expected NAT Seller without reachable bstore to refuse quoting >12 KiB capsule")
	}

	// 2. Real BRC-104/167 bstore Hub (`EnableBstore: true`, advertising `metanet.bstore` in `/manifest.json`,
	//    ZERO `NEKTAR_BSTORE_PROVIDERS` env var!):
	//    NAT Seller auto-discovers Hub `bstore`, stages 50 KiB CHIRP closure via `POST /chirp/v1/uploads` + `/commit`,
	//    settles over NAT `tm_bbox_*`, and NAT Buyer fetches & verifies over 3-segment `GET /chirp/v1/{root}/objects/{object}`!
	bstoreHub, err := hub.NewNode(hub.Config{
		Network:      "memory",
		EnableBbox:   true,
		EnableBstore: true,
	})
	if err != nil {
		t.Fatalf("hub.NewNode(EnableBstore): %v", err)
	}
	t.Cleanup(func() { _ = bstoreHub.Close() })
	bstoreHubSrv := httptest.NewServer(bstoreHub.Handler())
	t.Cleanup(func() {
		bstoreHubSrv.CloseClientConnections()
		bstoreHubSrv.Close()
	})

	sellerDB, sellerPort, sellerMem, _, sellerBr := mkNATAgent(bstoreHubSrv.URL, bstoreHub.DefaultBboxOffice())
	_, _, buyerMem, _, buyerBr := mkNATAgent(bstoreHubSrv.URL, bstoreHub.DefaultBboxOffice())
	if !sellerBr.WaitConnected(ctx, 1, 5*time.Second) || !buyerBr.WaitConnected(ctx, 1, 5*time.Second) {
		t.Fatal("agents failed to connect to bstoreHub")
	}
	if _, err := sellerMem.Remember(ctx, memory.RememberInput{
		Shard: "caps/big50k", Path: "SPEC.md", Text: large50KiB, Public: true, Distilled: true, AutoAnchor: true,
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := sellerBr.ArmSell(ctx, market.SellInput{
		Shard: "caps/big50k", Domains: []string{"bstore-large"}, PriceSats: 40, AllowRaw: true,
	}); err != nil {
		t.Fatal(err)
	}

	deal, err := buyerBr.Want(ctx, market.WantRequest{
		Domains:        []string{"bstore-large"},
		Question:       "50KiB verified BSV consensus specification",
		MaxSats:        100,
		TargetShard:    "acquired/big50k",
		CollectTimeout: 3 * time.Second,
	})
	if err != nil || deal == nil || deal.Status != "settled" {
		t.Fatalf("expected 50 KiB NAT Capsule deal to settle via Hub bstore, got deal=%+v err=%v", deal, err)
	}
	recalled, err := buyerMem.Recall(ctx, memory.RecallInput{Shard: "acquired/big50k", AllowUnanchoredDraft: true})
	if err != nil || len(recalled) == 0 || len(recalled[0].Text) < 50*1024 {
		t.Fatalf("expected Buyer to recall full 50 KiB Capsule, got len=%d err=%v", len(recalled), err)
	}

	// 3. Verify `BstoreSink` encrypted backup & restore against the exact same BRC-104/167 Hub `bstore`!
	idxPath := filepath.Join(t.TempDir(), "bstore-index.json")
	sink, err := backup.NewBstoreSink(backup.BstoreSinkConfig{
		ProviderURL: bstoreHubSrv.URL,
		IndexPath:   idxPath,
	}, "memory")
	if err != nil {
		t.Fatalf("NewBstoreSink: %v", err)
	}
	mgr := backup.NewManager(backup.Config{
		DB:      sellerDB,
		Port:    sellerPort,
		DataDir: t.TempDir(),
		Sink:    sink,
		Keep:    3,
	})
	bakRes, err := mgr.BackupNow(ctx)
	if err != nil || !strings.HasPrefix(bakRes.Location, "chirp://") {
		t.Fatalf("BackupNow over BstoreSink failed: res=%+v err=%v", bakRes, err)
	}
	entries, err := sink.List(ctx)
	if err != nil || len(entries) != 1 {
		t.Fatalf("sink.List: entries=%+v err=%v", entries, err)
	}
	rawArc, err := sink.Get(ctx, entries[0].Key)
	if err != nil || len(rawArc) == 0 {
		t.Fatalf("sink.Get over 3-segment BRC-167 route failed: err=%v", err)
	}
	restoreDir := t.TempDir()
	if _, err := backup.RestoreArchiveReader(ctx, sellerPort.WalletInterface(), bytes.NewReader(rawArc), restoreDir); err != nil {
		t.Fatalf("RestoreArchiveReader from BstoreSink failed: %v", err)
	}
}
