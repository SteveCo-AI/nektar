package e2e

import (
	"context"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/kryptokrates/nektar/internal/chain"
	"github.com/kryptokrates/nektar/internal/sandbox"
	"github.com/kryptokrates/nektar/internal/server"
	"github.com/kryptokrates/nektar/internal/spendpolicy"
	"github.com/kryptokrates/nektar/internal/testkit"
)

func TestZeroURLNATWasmBoxDiscoveryAndCall(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	shared := chain.NewSharedMemoryChain()
	overlay := testkit.NewLightBSVOverlay(t, shared)
	office := overlay.BboxOffice()

	// Both Seller and Buyer are behind NAT (`startHTTP = false` -> `PublicURL == ""`) with ZERO TEE hardware!
	seller := openTEETestNode(t, ctx, shared, []string{overlay.URL()}, "nat-box-seller", office, overlay.Objects(), false)
	buyer := openTEETestNode(t, ctx, shared, []string{overlay.URL()}, "nat-box-buyer", office, overlay.Objects(), false)
	seller.mem.SetTEEProvider(&unavailableTestTEEProvider{})
	buyer.mem.SetTEEProvider(&unavailableTestTEEProvider{})
	seller.broker.Start(ctx)
	buyer.broker.Start(ctx)

	_, err := spendpolicy.ApprovePolicyPreset(buyer.mem.DB(), buyer.eng.Policy(), "buyer", nil, "test")
	require.NoError(t, err)

	sellerTB := server.NewToolbox(seller.mem, seller.eng, seller.broker, seller.disc, nil, "operator")
	buyerTB := server.NewToolbox(buyer.mem, buyer.eng, buyer.broker, buyer.disc, nil, "operator")

	// 1. NAT Seller publishes a WASM Box -> automatically broadcasts signed KindBox (`BoxAd`) onto ls_nektar!
	pubEntry, err := sellerTB.ExecPublishSkill(ctx, server.PublishSkillToolInput{
		Name:      "nat-triage-box",
		Version:   "1.0.0",
		Demo:      true,
		PriceSats: 35,
	})
	require.NoError(t, err)
	require.Equal(t, sandbox.ExecutionModeHosted, pubEntry.Manifest.EffectiveExecutionMode())

	// Pre-warm Seller's reusable carrier postage trees so we isolate the net +35 sat Box earning cleanly.
	seller.broker.WarmPostageTrees(ctx)
	sellerBalBefore := seller.mem.Chain().BalanceSats()

	// 2. Buyer calls `callBox` with ZERO `SellerURL` and INVALID input -> fails locally at 0 sats!
	buyerBalBeforeBad := buyer.mem.Chain().BalanceSats()
	_, err = buyerTB.ExecCallSkill(ctx, server.CallSkillToolInput{
		Box:     "nat-triage-box",
		Input:   "not-a-json-object",
		MaxSats: 100,
	})
	require.ErrorIs(t, err, sandbox.ErrInputValidation)
	require.Equal(t, buyerBalBeforeBad, buyer.mem.Chain().BalanceSats(), "invalid input must spend 0 sats")

	// 3. Buyer calls `callBox` with ZERO `SellerURL` and VALID input -> discovers BoxAd on ls_nektar,
	// packs BRC-29 payment in `boxrec.PlainPayment` + `nektarBox` extension over `tm_bbox_<office>`,
	// Seller opens & internalizes via `bbox/reader.Open` + `Message.Internalize`, runs wazero, and returns `nektarx1.*`!
	res, err := buyerTB.ExecCallSkill(ctx, server.CallSkillToolInput{
		Box:     "nat-triage-box",
		Input:   `{"patient":"alice","priority":1}`,
		MaxSats: 100,
	})
	require.NoError(t, err)
	require.True(t, res.OK)
	require.Equal(t, "nat-triage-box", res.Skill)
	require.Equal(t, sandbox.ExecutionModeHosted, res.ExecutionMode)
	require.Equal(t, uint64(35), res.PaidSats)
	require.NotEmpty(t, res.PaymentTxID)
	require.NotEmpty(t, res.ReceiptToken)

	verRec, err := sandbox.VerifyExecutionReceipt(res.ReceiptToken)
	require.NoError(t, err)
	require.Equal(t, res.PaymentTxID, verRec.PaymentTxID)
	require.Equal(t, uint64(35), verRec.PaidSats)

	sellerBalAfter := seller.mem.Chain().BalanceSats()
	require.Greater(t, sellerBalAfter, sellerBalBefore, "NAT Seller must net positive spendable sats from Box call")
}
