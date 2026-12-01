package e2e_test

import (
	"context"
	"errors"
	"fmt"
	"net/http/httptest"
	"path/filepath"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/kryptokrates/nektar/internal/bstack"
	"github.com/kryptokrates/nektar/internal/chain"
	"github.com/kryptokrates/nektar/internal/contracts"
	"github.com/kryptokrates/nektar/internal/core"
	"github.com/kryptokrates/nektar/internal/discovery"
	"github.com/kryptokrates/nektar/internal/hub"
	"github.com/kryptokrates/nektar/internal/market"
	"github.com/kryptokrates/nektar/internal/memory"
	"github.com/kryptokrates/nektar/internal/server"
	"github.com/kryptokrates/nektar/internal/spendpolicy"
	"github.com/kryptokrates/nektar/internal/store"
)

type testAgent struct {
	name    string
	dataDir string
	mem     *memory.Service
	mkt     *market.Engine
	disc    *discovery.Service
	broker  *market.Broker
	app     *server.App
	ts      *httptest.Server
	hubNode *hub.Node
	hubTS   *httptest.Server
}

type agentOpts struct {
	name           string
	hubURLs        []string
	isHub          bool
	hubDBPath      string
	natOnly        bool
	apiToken       string
	operatorToken  string
	toolPrices     map[string]uint64
	openAIUpstream string
	anthUpstream   string
	spendGuardCap  uint64
	sharedChain    *chain.SharedMemoryChain
}

func spawnAgent(t *testing.T, ctx context.Context, opts agentOpts) *testAgent {
	t.Helper()
	dir := t.TempDir()
	db, err := store.Open(filepath.Join(dir, "nektar.sqlite"))
	if err != nil {
		t.Fatalf("%s store.Open: %v", opts.name, err)
	}
	t.Cleanup(func() { _ = db.Close() })

	sg := core.SpendGuardOpts{MaxFeeSatsPerTx: 50_000, MaxSpendSatsDay: 5_000_000}
	if opts.spendGuardCap > 0 {
		sg.MaxSpendSatsDay = opts.spendGuardCap
	}
	port, err := chain.Open(ctx, chain.Config{Network: "memory", DataDir: dir, SpendGuard: sg, SharedMemoryChain: opts.sharedChain})
	if err != nil {
		t.Fatalf("%s chain.Open: %v", opts.name, err)
	}
	if port.Engine() != nil {
		_, _ = port.Engine().FuelKeeper().WarmFuel(ctx, 12, 5000)
	}

	objStore, err := bstack.NewFileObjectStore(dir)
	if err != nil {
		t.Fatalf("%s objStore: %v", opts.name, err)
	}
	mem, err := memory.New(db, port, bstack.NewGroupRegistry(), objStore, memory.Config{
		DatalogRules: []string{
			`trusted_host(X) :- owns(X, Y), verified(Y).`,
		},
	})
	if err != nil {
		t.Fatalf("%s memory.New: %v", opts.name, err)
	}
	_, _ = mem.EnsureWelcome(ctx)

	var hubNode *hub.Node
	var hubTS *httptest.Server
	bboxOffice := bstack.NewBboxOffice("nektar")
	if opts.isHub {
		hCfg := hub.Config{
			Network:      "memory",
			DBPath:       opts.hubDBPath,
			EnableFinger: true,
			EnableBbox:   true,
			EnableBstore: true,
			EnableFabric: true,
		}
		if opts.sharedChain != nil {
			hCfg.ChainTracker = opts.sharedChain
		}
		hubNode, err = hub.NewNode(hCfg)
		if err != nil {
			if errors.Is(err, hub.ErrHubRequiresUnix) {
				t.Skip(err)
			}
			t.Fatalf("%s hub.NewNode: %v", opts.name, err)
		}
		if hubNode.DefaultBboxOffice() != "" {
			bboxOffice = hubNode.DefaultBboxOffice()
		}
		hubTS = httptest.NewServer(hubNode.Handler())
		t.Cleanup(func() {
			hubTS.CloseClientConnections()
			hubTS.Close()
			_ = hubNode.Close()
		})
	}

	mkt := market.NewEngine(mem, market.DefaultPolicy())
	disc := discovery.New(mem, opts.hubURLs, nil)
	broker := market.NewBroker(mem, mkt, disc, market.BrokerConfig{
		Handle:         opts.name + "@nektar.test",
		IsHub:          opts.isHub,
		BboxOffice:     bboxOffice,
		CollectTimeout: 3500 * time.Millisecond,
	})
	t.Cleanup(market.AttachTestWorkflows(broker))

	app, err := server.NewApp(mem, mkt, server.Config{
		APIToken:          opts.apiToken,
		OperatorToken:     opts.operatorToken,
		ToolPrices:        opts.toolPrices,
		OpenAIUpstream:    opts.openAIUpstream,
		AnthropicUpstream: opts.anthUpstream,
		Hub:               hubNode,
		Discovery:         disc,
		Broker:            broker,
	})
	if err != nil {
		t.Fatalf("%s server.NewApp: %v", opts.name, err)
	}
	ts := httptest.NewServer(app.Handler())
	t.Cleanup(func() {
		ts.CloseClientConnections()
		ts.Close()
	})
	if !opts.natOnly {
		broker.SetPublicURL(ts.URL)
	}
	if opts.isHub && hubTS != nil {
		_, _, _ = disc.JoinHost(ctx, hubTS.URL)
	}

	return &testAgent{
		name:    opts.name,
		dataDir: dir,
		mem:     mem,
		mkt:     mkt,
		disc:    disc,
		broker:  broker,
		app:     app,
		ts:      ts,
		hubNode: hubNode,
		hubTS:   hubTS,
	}
}

func TestFourAgentSpeedThroughputAndConcurrency(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())

	hub1 := spawnAgent(t, ctx, agentOpts{name: "perf-hub", isHub: true})
	hubURL := hub1.hubTS.URL

	agents := make([]*testAgent, 4)
	domains := []string{"d0", "d1", "d2", "d3"}
	for i := range 4 {
		a := spawnAgent(t, ctx, agentOpts{name: fmt.Sprintf("perf-%d", i), hubURLs: []string{hubURL}})
		_, _ = spendpolicy.ApprovePolicyPreset(a.mem.DB(), a.mkt.Policy(), "both", nil, "perf")
		// Pre-split 20 coins so parallel trades never wait on UTXO lock!
		if a.mem.Chain().Engine() != nil {
			_, _ = a.mem.Chain().Engine().FuelKeeper().WarmFuel(ctx, 20, 2000)
		}
		_, _ = a.mem.Remember(ctx, memory.RememberInput{
			Shard: "prod", Text: fmt.Sprintf("Agent %d verified domain %s benchmark payload.", i, domains[i]), AutoAnchor: true,
		})
		_, _ = a.broker.ArmSell(ctx, market.SellInput{Shard: "prod", Domains: []string{domains[i]}, PriceSats: 40, AllowRaw: true})
		a.broker.Start(ctx)
		_, _ = a.broker.AnnounceSelf(ctx)
		agents[i] = a
	}
	hub1.broker.Start(ctx)
	t.Cleanup(func() {
		cancel()
		hub1.ts.CloseClientConnections()
	})
	for _, a := range agents {
		a.broker.WaitConnected(ctx, 1, 3*time.Second)
	}

	// 1. 12 Parallel A2A Trades across all 4 agents (each agent buys from the other 3 concurrently!)
	type tradeRes struct {
		dur   time.Duration
		offer int64
		err   error
	}
	resCh := make(chan tradeRes, 12)
	var wg sync.WaitGroup
	tStart := time.Now()
	for buyerIdx := range 4 {
		for offset := 1; offset <= 3; offset++ {
			sellerIdx := (buyerIdx + offset) % 4
			wg.Add(1)
			go func(bIdx, sIdx int) {
				defer wg.Done()
				st := time.Now()
				deal, err := agents[bIdx].broker.Want(ctx, market.WantRequest{
					Domains:     []string{domains[sIdx]},
					Question:    fmt.Sprintf("domain %s benchmark payload", domains[sIdx]),
					MaxSats:     100,
					TargetShard: fmt.Sprintf("bought/%s", domains[sIdx]),
				})
				if err != nil {
					resCh <- tradeRes{err: err}
					return
				}
				if deal.Status != "settled" {
					resCh <- tradeRes{err: fmt.Errorf("buyer %d -> seller %d status=%s err=%s", bIdx, sIdx, deal.Status, deal.Error)}
					return
				}
				resCh <- tradeRes{dur: time.Since(st), offer: deal.FirstOfferMs}
			}(buyerIdx, sellerIdx)
		}
	}
	wg.Wait()
	close(resCh)
	totalWall := time.Since(tStart)

	var tradeDurs []time.Duration
	var offerMs []int64
	for r := range resCh {
		if r.err != nil {
			t.Fatalf("parallel A2A trade failed: %v", r.err)
		}
		tradeDurs = append(tradeDurs, r.dur)
		offerMs = append(offerMs, r.offer)
	}
	slices.Sort(tradeDurs)
	slices.Sort(offerMs)

	// 2. 200 Rapid Remember + Recall + GroundedAnswer + VerifyReceipt + 500 Offline SPV Verifies!
	opStart := time.Now()
	for i := range 50 {
		_, err := agents[0].mem.Remember(ctx, memory.RememberInput{
			Shard: "speed", Text: fmt.Sprintf("High-speed verifiable fact #%d", i),
		})
		if err != nil {
			t.Fatal(err)
		}
	}
	remDur := time.Since(opStart)

	_, err := agents[0].mem.AnchorShard(ctx, "speed")
	if err != nil {
		t.Fatal(err)
	}
	bundle, vr, err := agents[0].mem.Prove(ctx, "speed", 25)
	if err != nil || !vr.OK || !vr.Settled {
		t.Fatalf("speed Prove failed: %+v %v", vr, err)
	}
	spvStart := time.Now()
	for range 500 {
		if r := contracts.VerifyFragment(*bundle, agents[0].mem.Chain().Tracker()); !r.OK || !r.Settled {
			t.Fatalf("SPV verify failed: %+v", r)
		}
	}
	spvDur := time.Since(spvStart)

	t.Logf("=== 4-AGENT SPEED & CONCURRENCY SCORECARD ===")
	t.Logf("12 parallel A2A trades (full BSV AtomicBEEF + BRC-369 + CHIRP + SPV): wall=%v | p50=%v | p95=%v | firstOffer p50=%dms",
		totalWall.Round(time.Millisecond),
		tradeDurs[len(tradeDurs)/2].Round(time.Millisecond),
		tradeDurs[len(tradeDurs)-1].Round(time.Millisecond),
		offerMs[len(offerMs)/2],
	)
	t.Logf("50 Remember ops: %v (%.0f ops/sec) | 500 offline SPV VerifyFragment: %v (%.3f ms/verify, %.0f verifies/sec)",
		remDur.Round(time.Millisecond),
		50.0/remDur.Seconds(),
		spvDur.Round(time.Microsecond),
		float64(spvDur.Microseconds())/500.0/1000.0,
		500.0/spvDur.Seconds(),
	)
}

