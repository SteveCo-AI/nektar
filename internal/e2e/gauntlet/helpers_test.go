// Package gauntlet_test runs the 5-scenario Mainnet Chaos, Adversarial & Lifecycle Gauntlet
// verifying Nektar's survival against Sybil drainers, disk floods, SSRF, 1-sat WASM bombs,
// UTXO fragmentation + 100% cash-out sweeps, multi-ARC blackouts + block reorgs + SQLite upgrades,
// and Dual-Hub BRC-88 GASP + EU HTTP 451 takedowns.
package gauntlet_test

import (
	"context"
	"net/http/httptest"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/kryptokrates/nektar/internal/bstack"
	"github.com/kryptokrates/nektar/internal/chain"
	"github.com/kryptokrates/nektar/internal/core"
	"github.com/kryptokrates/nektar/internal/discovery"
	"github.com/kryptokrates/nektar/internal/hub"
	"github.com/kryptokrates/nektar/internal/market"
	"github.com/kryptokrates/nektar/internal/memory"
	"github.com/kryptokrates/nektar/internal/policy"
	"github.com/kryptokrates/nektar/internal/server"
	"github.com/kryptokrates/nektar/internal/store"
)

type gauntletNode struct {
	name    string
	dataDir string
	mem     *memory.Service
	eng     *market.Engine
	disc    *discovery.Service
	broker  *market.Broker
	app     *server.App
	ts      *httptest.Server
	hubNode *hub.Node
	hubTS   *httptest.Server
}

type gauntletNodeOpts struct {
	name          string
	shared        *chain.SharedMemoryChain
	hubURLs       []string
	bboxOffice    string
	objs          bstack.ObjectStore
	withHub       bool
	gaspPeers     []string
	denyList      *policy.DenyList
	spendGuard    core.SpendGuardOpts
	apiToken      string
	operatorToken string
	withHTTP      bool
}

func openGauntletNode(t *testing.T, ctx context.Context, opts gauntletNodeOpts) *gauntletNode {
	t.Helper()
	dir := t.TempDir()
	db, err := store.Open(filepath.Join(dir, "nektar.sqlite"))
	require.NoError(t, err)
	t.Cleanup(func() { _ = db.Close() })

	sg := opts.spendGuard
	if sg.MaxFeeSatsPerTx == 0 && sg.MaxSpendSatsDay == 0 {
		sg = core.SpendGuardOpts{MaxFeeSatsPerTx: 50_000, MaxSpendSatsDay: 5_000_000}
	}
	port, err := chain.Open(ctx, chain.Config{
		Network:           "memory",
		DataDir:           dir,
		SpendGuard:        sg,
		SharedMemoryChain: opts.shared,
	})
	require.NoError(t, err)
	t.Cleanup(func() { _ = port.Close() })

	objs := opts.objs
	if objs == nil {
		objs = bstack.NewMemoryObjectStore()
	}
	mem, err := memory.New(db, port, bstack.NewGroupRegistry(), objs, memory.Config{})
	require.NoError(t, err)
	t.Cleanup(func() { _ = mem.Close() })

	var hubNode *hub.Node
	var hubTS *httptest.Server
	bboxOffice := opts.bboxOffice
	if bboxOffice == "" {
		bboxOffice = bstack.NewBboxOffice("nektar")
	}
	if opts.withHub {
		hCfg := hub.Config{
			Network:       "memory",
			DataDir:       filepath.Join(dir, "hub_host"),
			EnableFinger:  true,
			EnableBbox:    true,
			EnableBlogs:   true,
			EnableBorg:    true,
			EnableBsecret: true,
			EnableBstore:  true,
			EnableBdns:    true,
			EnableBweb:    true,
			GASPPeers:     opts.gaspPeers,
			DenyList:      opts.denyList,
		}
		if opts.shared != nil {
			hCfg.ChainTracker = opts.shared
		}
		hubNode, err = hub.NewNode(hCfg)
		require.NoError(t, err)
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

	hubURLs := append([]string(nil), opts.hubURLs...)
	if hubTS != nil && len(hubURLs) == 0 {
		hubURLs = []string{hubTS.URL}
	}

	eng := market.NewEngine(mem, market.DefaultPolicy())
	t.Cleanup(func() { _ = eng.CloseWorkflows() })

	disc := discovery.New(mem, hubURLs, nil)
	br := market.NewBroker(mem, eng, disc, market.BrokerConfig{
		Handle:         opts.name,
		IsHub:          opts.withHub,
		BboxOffice:     bboxOffice,
		CollectTimeout: 2 * time.Second,
		GraceTimeout:   50 * time.Millisecond,
	})
	t.Cleanup(market.AttachTestWorkflows(br))
	t.Cleanup(func() { br.Stop() })

	gn := &gauntletNode{
		name:    opts.name,
		dataDir: dir,
		mem:     mem,
		eng:     eng,
		disc:    disc,
		broker:  br,
		hubNode: hubNode,
		hubTS:   hubTS,
	}
	if opts.withHTTP {
		var pubURL, overlayOrigin string
		if hubTS != nil {
			overlayOrigin = hubTS.URL
		}
		app, err := server.NewApp(mem, eng, server.Config{
			DataDir:       dir,
			APIToken:      opts.apiToken,
			OperatorToken: opts.operatorToken,
			OverlayOrigin: overlayOrigin,
			Hub:           hubNode,
			Discovery:     disc,
			Broker:        br,
			DenyList:      opts.denyList,
		})
		require.NoError(t, err)
		ts := httptest.NewServer(app.Handler())
		pubURL = ts.URL
		br.SetPublicURL(pubURL)
		t.Cleanup(func() {
			ts.CloseClientConnections()
			ts.Close()
			app.Close()
		})
		gn.app = app
		gn.ts = ts
	}
	return gn
}
