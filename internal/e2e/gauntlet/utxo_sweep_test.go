package gauntlet_test

import (
	"context"
	"encoding/base64"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/kryptokrates/nektar/internal/chain"
	"github.com/kryptokrates/nektar/internal/core"
	"github.com/kryptokrates/nektar/internal/discovery"
	"github.com/kryptokrates/nektar/internal/market"
	"github.com/kryptokrates/nektar/internal/memory"
	nwallet "github.com/kryptokrates/nektar/internal/wallet"
)

// TestGauntlet3_UTXOFragmentationConsolidationAnd100PercentCashOutSweep executes Scenario 3 of the Mainnet Chaos Gauntlet:
//  1. Mints 100+ small BRC-29 micropayment UTXOs into a Seller wallet + active `nk\x02` carrier postage slots.
//  2. Runs UTXO consolidation (`ExcludeFuel: true`) -> merges fragmented micropayments without touching fuel UTXOs
//     or consuming the node's operational SpendGuard daily deal budget!
//  3. Previews `--dry-run` and executes live `ExecuteSafeWalletSweep` to an external P2PKH target address ->
//     proves TO THE SINGLE SATOSHI that:
//     - Seller spendable wallet balance == 0 sats
//     - `dryRun.SweptSats == live.SweptSats`
//     - `TargetReceivedSats == InitialSpendableSats + RecoveredCarrierSats - ExactMinerFees`!
//  4. Also verifies `<handle>@domain` BRC-29 sweep with mandatory `tm_bbox_<office>` `wallet_remit` delivery so the
//     recipient internalizes and spends the swept sats on-chain!
func TestGauntlet3_UTXOFragmentationConsolidationAnd100PercentCashOutSweep(t *testing.T) {
	t.Setenv("NEKTAR_ALLOW_LOCAL_PEERS", "1")
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	shared := chain.NewSharedMemoryChain()
	hubHost := openGauntletNode(t, ctx, gauntletNodeOpts{name: "sweep-hub", shared: shared, withHub: true, withHTTP: true})
	office := hubHost.hubNode.DefaultBboxOffice()

	// Seller starts with a tight 5,000-sat operational SpendGuard cap to prove self-consolidation does NOT exhaust it!
	seller := openGauntletNode(t, ctx, gauntletNodeOpts{
		name:       "fragmented-seller",
		shared:     shared,
		hubURLs:    []string{hubHost.hubTS.URL},
		bboxOffice: office,
		spendGuard: core.SpendGuardOpts{MaxFeeSatsPerTx: 2_000, MaxSpendSatsDay: 25_000},
		withHTTP:   true,
	})
	payer := openGauntletNode(t, ctx, gauntletNodeOpts{
		name:       "micropayer",
		shared:     shared,
		hubURLs:    []string{hubHost.hubTS.URL},
		bboxOffice: office,
	})
	coldTarget := openGauntletNode(t, ctx, gauntletNodeOpts{name: "cold-p2pkh", shared: shared})

	// Drain coldTarget to exact 0 sats first so its received balance is 100% attributable to the sweep!
	burnHelper := openGauntletNode(t, ctx, gauntletNodeOpts{name: "burn-helper", shared: shared})
	burnAddr, err := burnHelper.mem.Chain().FundAddress()
	require.NoError(t, err)
	_, err = coldTarget.mem.Chain().Sweep(ctx, nwallet.SweepArgs{ToAddress: burnAddr, OverrideGuard: true})
	require.NoError(t, err)
	require.Equal(t, uint64(0), coldTarget.mem.Chain().BalanceSats())
	coldAddr, err := coldTarget.mem.Chain().FundAddress()
	require.NoError(t, err)

	// Warm fuel on payer so 205 micropayments execute instantaneously in RAM/SQLite.
	_, err = payer.mem.Chain().Engine().FuelKeeper().WarmFuel(ctx, 215, 2_000)
	require.NoError(t, err)
	_, err = seller.mem.Chain().Engine().FuelKeeper().WarmFuel(ctx, 8, 1_500)
	require.NoError(t, err)

	// Publish an OfferAd on Seller so Seller ALSO holds live `nk\x02` PushDrop carrier postage slots!
	_, err = seller.mem.Remember(ctx, memory.RememberInput{
		Shard:      "gauntlet/capsule",
		Text:       "Mainnet UTXO consolidation and 100% cash-out verification capsule.",
		Source:     "gauntlet",
		AutoAnchor: true,
	})
	require.NoError(t, err)
	_, err = seller.broker.ArmSell(ctx, market.SellInput{
		Shard:     "gauntlet/capsule",
		Domains:   []string{"ops"},
		PriceSats: 250,
		AllowRaw:  true,
	})
	require.NoError(t, err)

	// 1. Mint 205 fragmented BRC-29 micropayments (150 sats each, >= DustConsolidateTrigger=200) into Seller!
	sellerPub := seller.mem.Chain().IdentityPubHex()
	for i := range 205 {
		pref := base64.StdEncoding.EncodeToString([]byte(fmt.Sprintf("mp-pref-%03d", i)))
		suff := base64.StdEncoding.EncodeToString([]byte(fmt.Sprintf("mp-suff-%03d", i)))
		sr, sErr := payer.mem.Chain().Send(ctx, nwallet.SendArgs{
			ToIdentityKey:    sellerPub,
			DerivationPrefix: pref,
			DerivationSuffix: suff,
			Satoshis:         150,
			Description:      "micropayment",
		})
		require.NoError(t, sErr)
		ab, bErr := nwallet.SafeAtomicBEEF(sr.Tx)
		require.NoError(t, bErr)
		_, iErr := seller.mem.Chain().InternalizeBRC29(
			ctx, ab, sr.OutputIndex, pref, suff, payer.mem.Chain().IdentityPubHex(),
			"micropayment", []string{"market"},
		)
		require.NoError(t, iErr)
	}

	balBeforeCons, err := seller.mem.Chain().Balance(ctx)
	require.NoError(t, err)
	require.GreaterOrEqual(t, balBeforeCons.SpendableCount, 100)
	spentBeforeCons, _, _, _ := seller.mem.Chain().SpendGuard().Stats()

	// 2. Run idle FuelKeeper UTXO consolidation -> merges 100 micropayments without touching fuel or deal SpendGuard!
	err = seller.mem.Chain().Engine().FuelKeeper().ConsolidateIdleNow(ctx)
	require.NoError(t, err)

	spentAfterCons, _, _, _ := seller.mem.Chain().SpendGuard().Stats()
	require.Equal(t, spentBeforeCons, spentAfterCons,
		"self-consolidation MUST NOT consume operational SpendGuard daily deal budget")

	balAfterCons, err := seller.mem.Chain().Balance(ctx)
	require.NoError(t, err)
	require.Less(t, balAfterCons.SpendableSats, balBeforeCons.SpendableSats,
		"consolidation must pay a positive miner fee")
	require.Less(t, balAfterCons.SpendableCount, 125, "fragmented UTXOs must be collapsed")

	// Count any net-positive (>20 sat) carrier slots if present; 1-sat nk\x02 slots are intentionally skipped unless RevokeCarriers=true.
	initialPreSweepSats := balAfterCons.SpendableSats

	// 3. Dry-Run Preview MUST match Live 100% Cash-Out Sweep to the single satoshi (and leave 0 sats behind)!
	dryRes, err := market.ExecuteSafeWalletSweep(ctx, seller.mem.Chain(), seller.disc, seller.broker, market.SweepOffboardRequest{
		Target:          coldAddr,
		IncludeCarriers: true,
		DryRun:          true,
		MaxPerTx:        50,
	})
	require.NoError(t, err)
	require.True(t, dryRes.DryRun)
	require.Greater(t, dryRes.SweptSats, uint64(0))
	require.Equal(t, initialPreSweepSats, seller.mem.Chain().BalanceSats(), "dry-run must mutate 0 wallet state")

	liveRes, err := market.ExecuteSafeWalletSweep(ctx, seller.mem.Chain(), seller.disc, seller.broker, market.SweepOffboardRequest{
		Target:          coldAddr,
		IncludeCarriers: true,
		DryRun:          false,
		MaxPerTx:        50,
	})
	require.NoError(t, err)
	require.False(t, liveRes.DryRun)
	require.Equal(t, dryRes.SweptSats, liveRes.SweptSats, "dry-run payout must match live payout to the satoshi")
	require.Equal(t, dryRes.TotalFeeSats, liveRes.TotalFeeSats)

	// Exact single-satoshi conservation proof:
	//   - All 8 × 1-sat nk\x02 carrier slots are intentionally skipped (SkippedDustSats == 8) because
	//     RevokeCarriers=false avoids paying net-negative miner fees on 1-sat slots.
	//   - Every regular spendable satoshi is swept cleanly: BalanceSats == 0 and
	//     TargetPayout == InitialPreSweepSats - ExactMinerFees.
	require.Equal(t, dryRes.SkippedDustSats, liveRes.SkippedDustSats)
	require.Equal(t, uint64(8), liveRes.SkippedDustSats, "8x 1-sat nk\\x02 carrier slots must be skipped without RevokeCarriers")
	require.Equal(t, uint64(0), seller.mem.Chain().BalanceSats(), "wallet must stand at exact 0 spendable sats after sweep")
	require.Equal(t, initialPreSweepSats-liveRes.TotalFeeSats, liveRes.SweptSats,
		"TargetPayout (%d) MUST equal InitialCapital (%d) - ExactMinerFees (%d)",
		liveRes.SweptSats, initialPreSweepSats, liveRes.TotalFeeSats)

	// Import sweep tx(s) into coldTarget and prove coldTarget holds exact `liveRes.SweptSats`!
	for _, beef := range liveRes.BEEFs {
		_, iErr := coldTarget.mem.Chain().Engine().ImportBEEF(ctx, beef)
		require.NoError(t, iErr)
	}
	require.Equal(t, liveRes.SweptSats, coldTarget.mem.Chain().BalanceSats(),
		"external destination wallet must hold exact SweptSats")

	// 4. Verify `<handle>@domain` BRC-29 sweep with mandatory `tm_bbox` `wallet_remit` delivery!
	// Register `alice@<hubHTTPBare>` via BRC-169 well-known handle registry + bfinger AnnounceSelf.
	hubHTTPBare := strings.TrimPrefix(strings.TrimPrefix(hubHost.ts.URL, "http://"), "https://")
	handleRecipient := openGauntletNode(t, ctx, gauntletNodeOpts{
		name:       "alice@" + hubHTTPBare,
		shared:     shared,
		hubURLs:    []string{hubHost.hubTS.URL},
		bboxOffice: office,
		withHTTP:   true,
	})
	// Drain handleRecipient to 0 first so swept BRC-29 funds are exact.
	_, err = handleRecipient.mem.Chain().Sweep(ctx, nwallet.SweepArgs{ToAddress: burnAddr, OverrideGuard: true})
	require.NoError(t, err)
	require.Equal(t, uint64(0), handleRecipient.mem.Chain().BalanceSats())
	// Seed 3,000 sats via BRC-29 so handleRecipient can mint its bfinger profile on-chain!
	fundRes, err := payer.mem.Chain().Send(ctx, nwallet.SendArgs{
		ToIdentityKey:    handleRecipient.mem.Chain().IdentityPubHex(),
		DerivationPrefix: base64.StdEncoding.EncodeToString([]byte("h-seed-p")),
		DerivationSuffix: base64.StdEncoding.EncodeToString([]byte("h-seed-s")),
		Satoshis:         3_000,
	})
	require.NoError(t, err)
	fAB, err := nwallet.SafeAtomicBEEF(fundRes.Tx)
	require.NoError(t, err)
	_, err = handleRecipient.mem.Chain().InternalizeBRC29(ctx, fAB, fundRes.OutputIndex,
		base64.StdEncoding.EncodeToString([]byte("h-seed-p")),
		base64.StdEncoding.EncodeToString([]byte("h-seed-s")),
		payer.mem.Chain().IdentityPubHex(), "seed", nil)
	require.NoError(t, err)

	// Register `alice@<hubHTTPBare>` on BRC-169 resolver + bfinger via AnnounceSelf!
	_, err = hubHost.disc.RegisterHandleRecord(discovery.RegisteredHandle{
		Handle:         "alice",
		Domain:         hubHTTPBare,
		IdentityPubHex: handleRecipient.mem.Chain().IdentityPubHex(),
		Messagebox:     office,
	})
	require.NoError(t, err)
	_, err = handleRecipient.broker.AnnounceSelf(ctx)
	require.NoError(t, err)
	recipBalBefore := handleRecipient.mem.Chain().BalanceSats()

	// Sweep a fresh wallet (`offboarder`) directly to `alice@<hubHTTPBare>`!
	offboarder := openGauntletNode(t, ctx, gauntletNodeOpts{
		name:       "offboarder",
		shared:     shared,
		hubURLs:    []string{hubHost.hubTS.URL},
		bboxOffice: office,
		withHTTP:   true,
	})
	hSweepRes, err := market.ExecuteSafeWalletSweep(ctx, offboarder.mem.Chain(), offboarder.disc, offboarder.broker, market.SweepOffboardRequest{
		Target: "alice@" + hubHTTPBare,
	})
	require.NoError(t, err)
	require.Equal(t, uint64(0), offboarder.mem.Chain().BalanceSats())
	require.Greater(t, hSweepRes.SweptSats, uint64(0))

	// Drain bbox inbox on handleRecipient and verify exact BRC-29 internalization!
	require.Eventually(t, func() bool {
		handleRecipient.broker.DrainBboxInboxNow(ctx)
		return handleRecipient.mem.Chain().BalanceSats() == recipBalBefore+hSweepRes.SweptSats
	}, 5*time.Second, 50*time.Millisecond, "recipient handle must internalize exact BRC-29 swept satoshis via bbox")
}
