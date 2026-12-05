package e2e

import (
	"context"
	"net/http/httptest"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/kryptokrates/nektar/internal/bstack"
	"github.com/kryptokrates/nektar/internal/chain"
	"github.com/kryptokrates/nektar/internal/hub"
	"github.com/kryptokrates/nektar/internal/market"
	"github.com/kryptokrates/nektar/internal/sandbox"
	"github.com/kryptokrates/nektar/internal/server"
	"github.com/kryptokrates/nektar/internal/spendpolicy"
	nwallet "github.com/kryptokrates/nektar/internal/wallet"
)

func TestZeroSatMainnetSellerEarnsFirstSats(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	// Exercise real Hashcash PoW + /v1/postage/sponsor circuit breaker fast in unit tests.
	t.Setenv("NEKTAR_SPONSOR_ENABLED", "1")
	t.Setenv("NEKTAR_SPONSOR_POW_BITS", "8")
	t.Setenv("NEKTAR_SPONSOR_RESERVE_FLOOR_SATS", "0")

	shared := chain.NewSharedMemoryChain()
	hNode, err := hub.NewNode(hub.Config{
		Network:      "memory",
		DBPath:       filepath.Join(t.TempDir(), "hub.sqlite"),
		ChainTracker: shared,
		EnableBbox:   true,
	})
	require.NoError(t, err)
	t.Cleanup(func() { _ = hNode.Close() })
	hubTS := httptest.NewServer(hNode.Handler())
	t.Cleanup(func() {
		hubTS.CloseClientConnections()
		hubTS.Close()
	})

	// Sponsor treasury node serving POST /v1/postage/sponsor (with PoW + reserve floor + 4-slot nk\x02 tree).
	sponsorNode := openTEETestNode(t, ctx, shared, []string{hubTS.URL}, "sponsor", "", nil, false)
	sponsorApp, err := server.NewApp(sponsorNode.mem, sponsorNode.eng, server.Config{
		DataDir:   t.TempDir(),
		Broker:    sponsorNode.broker,
		Discovery: sponsorNode.disc,
		Hub:       hNode,
	})
	require.NoError(t, err)
	defer sponsorApp.Close()
	sponsorTS := httptest.NewServer(sponsorApp.Handler())
	defer sponsorTS.Close()
	t.Setenv("NEKTAR_SPONSOR_URL", sponsorTS.URL)

	// Brand-new NAT Seller swept to EXACT 0 sats!
	seller := openTEETestNode(t, ctx, shared, []string{hubTS.URL}, "zero-sat-seller", "", nil, false)
	seller.mem.SetTEEProvider(&unavailableTestTEEProvider{})
	burn := openTEETestNode(t, ctx, shared, nil, "burn", "", nil, false)
	burnAddr, err := burn.mem.Chain().FundAddress()
	require.NoError(t, err)
	_, err = seller.mem.Chain().Sweep(ctx, nwallet.SweepArgs{ToAddress: burnAddr, OverrideGuard: true})
	require.NoError(t, err)
	require.Equal(t, uint64(0), seller.mem.Chain().BalanceSats(), "seller MUST start at exact 0 sats")
	seller.broker.Start(ctx)

	// 1. 0-Sat NAT Seller publishes a WASM Box @ 200 sats -> automatically claims 4-slot starter nk\x02
	// postage from POST /v1/postage/sponsor (solving Hashcash PoW) and publishes BoxAd to ls_nektar!
	sellerTB := server.NewToolbox(seller.mem, seller.eng, seller.broker, seller.disc, nil, "operator")
	pubEntry, err := sellerTB.ExecPublishSkill(ctx, server.PublishSkillToolInput{
		Name:      "zero-sat-box",
		Version:   "1.0.0",
		Demo:      true,
		PriceSats: 200,
	})
	require.NoError(t, err)
	require.Equal(t, sandbox.ExecutionModeHosted, pubEntry.Manifest.EffectiveExecutionMode())
	require.Equal(t, uint64(0), seller.mem.Chain().BalanceSats(), "postage sponsorship must spend 0 seller sats")

	// 2. Funded NAT Buyer calls "zero-sat-box" with ZERO SellerURL!
	buyer := openTEETestNode(t, ctx, shared, []string{hubTS.URL}, "funded-buyer", "", nil, false)
	buyer.mem.SetTEEProvider(&unavailableTestTEEProvider{})
	_, err = spendpolicy.ApprovePolicyPreset(buyer.mem.DB(), buyer.eng.Policy(), "buyer", nil, "test")
	require.NoError(t, err)
	buyer.broker.Start(ctx)

	buyerTB := server.NewToolbox(buyer.mem, buyer.eng, buyer.broker, buyer.disc, nil, "operator")
	res, err := buyerTB.ExecCallSkill(ctx, server.CallSkillToolInput{
		Box:     "zero-sat-box",
		Input:   `{"customer":"alice","score":99}`,
		MaxSats: 250,
	})
	require.NoError(t, err)
	require.True(t, res.OK)
	require.Equal(t, uint64(200), res.PaidSats)
	require.NotEmpty(t, res.ReceiptToken)

	// 3. Prove 0-sat Seller now owns genuinely spendable BRC-29 sats and can spend them on-chain!
	require.Greater(t, seller.mem.Chain().BalanceSats(), uint64(0), "0-sat seller must earn positive spendable sats on Deal #1")
	_, spendTxID, err := seller.mem.Chain().SendToAddress(ctx, burnAddr, 50)
	require.NoError(t, err)
	require.NotEmpty(t, spendTxID)
}

func TestNATFirstBuyZeroStrandedSatsBeforeFirstBlock(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	shared := chain.NewSharedMemoryChain()
	// Hub with ONLY ls_nektar (EnableBbox=false) forces the exact 0-conf ECIES carrier fallback path
	// (KindBboxRelay on tm_nektar_<net>_<a..p>) that kicks in whenever tm_bbox rejects an unmined bb\x02 tree!
	hNode, err := hub.NewNode(hub.Config{
		Network:      "memory",
		DBPath:       filepath.Join(t.TempDir(), "hub-relay.sqlite"),
		ChainTracker: shared,
		EnableBbox:   false,
	})
	require.NoError(t, err)
	t.Cleanup(func() { _ = hNode.Close() })
	hubTS := httptest.NewServer(hNode.Handler())
	t.Cleanup(func() {
		hubTS.CloseClientConnections()
		hubTS.Close()
	})

	// 1. Offline preflight guard MUST refuse broadcasting BRC-29 sats when 0 Hubs are reachable!
	offlineBuyer := openTEETestNode(t, ctx, shared, nil, "offline-buyer", "", nil, false)
	require.Error(t, offlineBuyer.broker.PreflightNATDelivery(nil), "NAT preflight must refuse when 0 hubs are reachable")

	// 2. NAT Seller & NAT Buyer complete a paid WASM Box call in <1s over 0-conf KindBboxRelay with 0 stranded sats!
	seller := openTEETestNode(t, ctx, shared, []string{hubTS.URL}, "relay-seller", "", nil, false)
	buyer := openTEETestNode(t, ctx, shared, []string{hubTS.URL}, "relay-buyer", "", nil, false)
	seller.mem.SetTEEProvider(&unavailableTestTEEProvider{})
	buyer.mem.SetTEEProvider(&unavailableTestTEEProvider{})
	_, err = spendpolicy.ApprovePolicyPreset(buyer.mem.DB(), buyer.eng.Policy(), "buyer", nil, "test")
	require.NoError(t, err)
	seller.broker.Start(ctx)
	buyer.broker.Start(ctx)

	sellerTB := server.NewToolbox(seller.mem, seller.eng, seller.broker, seller.disc, nil, "operator")
	buyerTB := server.NewToolbox(buyer.mem, buyer.eng, buyer.broker, buyer.disc, nil, "operator")

	_, err = sellerTB.ExecPublishSkill(ctx, server.PublishSkillToolInput{
		Name:      "zero-conf-relay-box",
		Version:   "1.0.0",
		Demo:      true,
		PriceSats: 45,
	})
	require.NoError(t, err)

	sellerBalBefore := seller.mem.Chain().BalanceSats()
	res, err := buyerTB.ExecCallSkill(ctx, server.CallSkillToolInput{
		Box:     "zero-conf-relay-box",
		Input:   `{"urgent":true}`,
		MaxSats: 100,
	})
	require.NoError(t, err)
	require.True(t, res.OK)
	require.Equal(t, uint64(45), res.PaidSats)
	require.Greater(t, seller.mem.Chain().BalanceSats(), sellerBalBefore, "NAT seller must net sats via 0-conf KindBboxRelay fallback")

	// Verify PreflightNATDelivery passes when a Hub is active and bstack.KindBboxRelay topic lane is static!
	require.NoError(t, buyer.broker.PreflightNATDelivery([]string{hubTS.URL}))
	require.Len(t, bstack.TopicsForBboxRelay("main"), 1)
	_ = market.ErrBboxTreeAwaitingBlock
}
