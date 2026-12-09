// Command cluster spawns a lightweight local E2E multi-node Nektar cluster
// (1 production hub.Node + 2 isolated seller/buyer server.App nodes sharing a
// SharedMemoryChain) for multi-browser Playwright integration testing.
package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"syscall"
	"time"

	"github.com/kryptokrates/nektar/internal/bstack"
	"github.com/kryptokrates/nektar/internal/chain"
	"github.com/kryptokrates/nektar/internal/core"
	"github.com/kryptokrates/nektar/internal/discovery"
	"github.com/kryptokrates/nektar/internal/hub"
	"github.com/kryptokrates/nektar/internal/market"
	"github.com/kryptokrates/nektar/internal/memory"
	"github.com/kryptokrates/nektar/internal/server"
	"github.com/kryptokrates/nektar/internal/spendpolicy"
	"github.com/kryptokrates/nektar/internal/store"
)

type clusterNode struct {
	url   string
	close func()
}

func main() {
	hubListen := flag.String("hub-listen", "127.0.0.1:19543", "Hub HTTP listen address")
	sellerListen := flag.String("seller-listen", "127.0.0.1:19541", "Seller HTTP listen address")
	buyerListen := flag.String("buyer-listen", "127.0.0.1:19542", "Buyer HTTP listen address")
	flag.Parse()

	_ = os.Setenv("NEKTAR_ISOLATED_DAEMON", "1")
	_ = os.Setenv("NEKTAR_NO_AUTO_WATCH", "1")

	rootDir, err := os.MkdirTemp("", "nektar-e2e-cluster-*")
	if err != nil {
		log.Fatalf("cluster: mkdir temp: %v", err)
	}
	defer func() { _ = os.RemoveAll(rootDir) }()

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	// Exit cleanly if parent closes stdin (reliable Windows teardown alongside signals).
	go func() {
		_, _ = io.Copy(io.Discard, os.Stdin)
		stop()
	}()

	shared := chain.NewSharedMemoryChain()

	hubDir := filepath.Join(rootDir, "hub")
	hubNode, err := hub.NewNode(hub.Config{
		Network:      "memory",
		DataDir:      hubDir,
		EnableFinger: true,
		EnableBbox:   true,
		EnableBstore: true,
		ChainTracker: shared,
	})
	if err != nil {
		log.Fatalf("cluster: hub.NewNode: %v", err)
	}
	defer func() { _ = hubNode.Close() }()

	hubLn, err := net.Listen("tcp", *hubListen)
	if err != nil {
		log.Fatalf("cluster: listen hub %s: %v", *hubListen, err)
	}
	hubSrv := &http.Server{
		Handler:           hubNode.Handler(),
		ReadHeaderTimeout: 15 * time.Second,
		ReadTimeout:       60 * time.Second,
		IdleTimeout:       90 * time.Second,
	}
	go func() {
		if sErr := hubSrv.Serve(hubLn); sErr != nil && !errors.Is(sErr, http.ErrServerClosed) {
			log.Printf("cluster: hub serve: %v", sErr)
		}
	}()
	defer func() {
		shutCtx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		hubNode.CloseSSE()
		_ = hubSrv.Shutdown(shutCtx)
		cancel()
	}()
	hubURL := "http://" + hubLn.Addr().String()

	seller, err := startClusterNode(ctx, filepath.Join(rootDir, "seller"), "seller", *sellerListen, shared, hubNode.DefaultBboxOffice(), true)
	if err != nil {
		log.Fatalf("cluster: start seller: %v", err)
	}
	defer seller.close()

	buyer, err := startClusterNode(ctx, filepath.Join(rootDir, "buyer"), "buyer", *buyerListen, shared, hubNode.DefaultBboxOffice(), false)
	if err != nil {
		log.Fatalf("cluster: start buyer: %v", err)
	}
	defer buyer.close()

	readyPayload, _ := json.Marshal(map[string]any{
		"ready":     true,
		"hubUrl":    hubURL,
		"sellerUrl": seller.url,
		"buyerUrl":  buyer.url,
	})
	fmt.Println(string(readyPayload))

	<-ctx.Done()
}

func startClusterNode(
	ctx context.Context,
	nodeDir, role, listenAddr string,
	shared *chain.SharedMemoryChain,
	bboxOffice string,
	seedSellerPolicy bool,
) (*clusterNode, error) {
	if err := os.MkdirAll(nodeDir, 0o700); err != nil {
		return nil, err
	}
	db, err := store.Open(filepath.Join(nodeDir, "nektar.sqlite"))
	if err != nil {
		return nil, err
	}
	cleanupDB := true
	defer func() {
		if cleanupDB {
			_ = db.Close()
		}
	}()

	port, err := chain.Open(ctx, chain.Config{
		Network:           "memory",
		DataDir:           nodeDir,
		SharedMemoryChain: shared,
		SpendGuard: core.SpendGuardOpts{
			MaxFeeSatsPerTx: 50_000,
			MaxSpendSatsDay: 5_000_000,
		},
	})
	if err != nil {
		return nil, err
	}
	if port.Engine() != nil {
		_, _ = port.Engine().FuelKeeper().WarmFuel(ctx, 20, 10_000)
	}

	objStore, err := bstack.NewFileObjectStore(nodeDir)
	if err != nil {
		_ = port.Close()
		return nil, err
	}
	mem, err := memory.New(db, port, bstack.NewGroupRegistry(), objStore, memory.Config{
		DatalogRules: []string{
			`trusted_host(X) :- owns(X, Y), verified(Y).`,
		},
	})
	if err != nil {
		_ = port.Close()
		return nil, err
	}

	mkt := market.NewEngine(mem, market.DefaultPolicy())
	if seedSellerPolicy {
		if _, pErr := spendpolicy.ApprovePolicyPreset(db, mkt.Policy(), "both", nil, "e2e-seller"); pErr != nil {
			_ = mem.Close()
			_ = port.Close()
			return nil, pErr
		}
	}
	wfClient, err := mkt.StartWorkflows(ctx, nodeDir)
	if err != nil {
		_ = mem.Close()
		_ = port.Close()
		return nil, err
	}

	disc := discovery.New(mem, nil, nil)
	broker := market.NewBroker(mem, mkt, disc, market.BrokerConfig{
		Handle:         role + "@nektar.local",
		BboxOffice:     bboxOffice,
		CollectTimeout: 4 * time.Second,
	})
	broker.SetWorkflowClient(wfClient)

	ln, err := net.Listen("tcp", listenAddr)
	if err != nil {
		disc.Close(ctx)
		_ = mem.Close()
		_ = port.Close()
		return nil, err
	}
	baseURL := "http://" + ln.Addr().String()
	broker.SetPublicURL(baseURL)

	app, err := server.NewApp(mem, mkt, server.Config{
		ListenAddr:     ln.Addr().String(),
		PublicURL:      baseURL,
		DataDir:        nodeDir,
		ToolProfile:    "agent",
		Discovery:      disc,
		Broker:         broker,
		WorkflowClient: wfClient,
	})
	if err != nil {
		_ = ln.Close()
		disc.Close(ctx)
		_ = mem.Close()
		_ = port.Close()
		return nil, err
	}

	broker.Start(ctx)

	srv := &http.Server{
		Handler:           app.Handler(),
		ReadHeaderTimeout: 15 * time.Second,
		ReadTimeout:       60 * time.Second,
		IdleTimeout:       90 * time.Second,
	}
	go func() {
		if sErr := srv.Serve(ln); sErr != nil && !errors.Is(sErr, http.ErrServerClosed) {
			log.Printf("cluster: %s serve: %v", role, sErr)
		}
	}()

	cleanupDB = false
	return &clusterNode{
		url: baseURL,
		close: func() {
			shutCtx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
			_ = srv.Shutdown(shutCtx)
			cancel()
			app.Close()
			broker.Stop()
			drainCtx, drainCancel := context.WithTimeout(context.Background(), 2*time.Second)
			disc.Close(drainCtx)
			drainCancel()
			_ = mem.Close()
			_ = port.Close()
			_ = db.Close()
		},
	}, nil
}
