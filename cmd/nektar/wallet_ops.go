package main

import (
	"context"
	"encoding/hex"
	"errors"
	"flag"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"

	"github.com/kryptokrates/nektar/internal/core"
	"github.com/kryptokrates/nektar/internal/market"
	nwallet "github.com/kryptokrates/nektar/internal/wallet"
)

func walletFund(args []string) error {
	fs := flag.NewFlagSet("wallet fund", flag.ExitOnError)
	fromDesktop := fs.Bool("from-desktop", false, "Request 1-click BRC-29 payment from local BSV Desktop")
	sats := fs.Uint64("sats", 10_000, "Amount in satoshis to request from BSV Desktop")
	wireURL := fs.String("wire-url", envOr("NEKTAR_WALLET_WIRE_URL", nwallet.DefaultDesktopWireURL), "Local BRC-100 wallet wire URL")
	dataDir := fs.String("data-dir", "", "Data directory override")
	netName := fs.String("network", "", "Network override")
	_ = fs.Parse(args)

	if !*fromDesktop {
		var addrArgs []string
		if *dataDir != "" {
			addrArgs = append(addrArgs, "-data-dir", *dataDir)
		}
		if *netName != "" {
			addrArgs = append(addrArgs, "-network", *netName)
		}
		return walletAddress(addrArgs)
	}
	if info, ok := detectDaemon(*dataDir, *netName); ok {
		out, err := callLiveWallet(info, http.MethodPost, "/v1/wallet/fund-desktop", map[string]any{
			"sats":    *sats,
			"wireUrl": *wireURL,
		})
		if err != nil {
			return err
		}
		return printJSON(out)
	}
	ctx := context.Background()
	rt, err := openRuntime(ctx, *netName, *dataDir, DefaultLocalPort)
	if err != nil {
		return err
	}
	defer rt.closeFn()
	res, err := rt.mem.Chain().FundFromDesktop(ctx, *wireURL, *sats)
	if err != nil {
		return err
	}
	return printJSON(res)
}

func walletImport(args []string) error {
	fs := flag.NewFlagSet("wallet import", flag.ExitOnError)
	beefFlag := fs.String("beef", "", "BEEF/AtomicBEEF hex string, or @path/to/file")
	txidFlag := fs.String("txid", "", "Mined BSV transaction ID to fetch and verify")
	dataDir := fs.String("data-dir", "", "Data directory override")
	netName := fs.String("network", "", "Network override")
	_ = fs.Parse(args)

	beefHex := strings.TrimSpace(*beefFlag)
	if after, ok := strings.CutPrefix(beefHex, "@"); ok {
		raw, err := os.ReadFile(after)
		if err != nil {
			return err
		}
		// Accept either raw binary BEEF file or hex text file.
		trimmed := strings.TrimSpace(string(raw))
		if _, hErr := hex.DecodeString(trimmed); hErr == nil && len(trimmed)%2 == 0 {
			beefHex = trimmed
		} else {
			beefHex = hex.EncodeToString(raw)
		}
	}
	txid := strings.TrimSpace(*txidFlag)
	if beefHex == "" && txid == "" {
		return errors.New("usage: nektar wallet import --beef <hex|@file> | --txid <txid>")
	}

	if info, ok := detectDaemon(*dataDir, *netName); ok {
		out, err := callLiveWallet(info, http.MethodPost, "/v1/wallet/import", map[string]any{
			"beefHex": beefHex,
			"txid":    txid,
		})
		if err != nil {
			return err
		}
		return printJSON(out)
	}
	ctx := context.Background()
	rt, err := openRuntime(ctx, *netName, *dataDir, DefaultLocalPort)
	if err != nil {
		return err
	}
	defer rt.closeFn()
	if beefHex != "" {
		raw, err := hex.DecodeString(beefHex)
		if err != nil {
			return fmt.Errorf("invalid beef hex: %w", err)
		}
		res, err := rt.mem.Chain().ImportBEEF(ctx, raw)
		if err != nil {
			return err
		}
		return printJSON(res)
	}
	res, err := rt.mem.Chain().ImportTxID(ctx, txid)
	if err != nil {
		return err
	}
	return printJSON(res)
}

func walletSend(args []string) error {
	fs := flag.NewFlagSet("wallet send", flag.ExitOnError)
	to := fs.String("to", "", "Destination P2PKH address, <handle>@domain, or 66-hex BRC-100 identity pubkey")
	sats := fs.Uint64("sats", 0, "Amount in satoshis to send")
	desc := fs.String("desc", "nektar wallet send", "Action description")
	confirm := fs.String("confirm", os.Getenv("NEKTAR_MAINNET_CONFIRM"), "Required I_UNDERSTAND on mainnet")
	dataDir := fs.String("data-dir", "", "Data directory override")
	netName := fs.String("network", "", "Network override")
	_ = fs.Parse(args)

	if strings.TrimSpace(*to) == "" || *sats == 0 {
		return errors.New("usage: nektar wallet send --to <address|handle@domain|identityPub> --sats <n>")
	}
	if info, ok := detectDaemon(*dataDir, *netName); ok {
		out, err := callLiveWallet(info, http.MethodPost, "/v1/wallet/send", map[string]any{
			"to":          *to,
			"sats":        *sats,
			"description": *desc,
			"confirm":     *confirm,
		})
		if err != nil {
			return err
		}
		return printJSON(out)
	}
	ctx := context.Background()
	rt, err := openRuntime(ctx, *netName, *dataDir, DefaultLocalPort)
	if err != nil {
		return err
	}
	defer rt.closeFn()
	if rt.mem.Chain().WalletMode() == "client" {
		return errors.New("direct wallet sends are disabled in BSV Desktop client mode — send funds directly from BSV Desktop (Nektar holds zero signing keys)")
	}
	if rt.mem.Chain().Mainnet() && *confirm != "I_UNDERSTAND" {
		return errors.New("mainnet send requires --confirm I_UNDERSTAND")
	}
	sa := nwallet.SendArgs{Satoshis: *sats, Description: *desc}
	t := strings.TrimSpace(*to)
	if strings.Contains(t, "@") && rt.disc != nil {
		peer, rErr := rt.disc.ResolveAgentCtx(ctx, t)
		if rErr != nil {
			return fmt.Errorf("resolve handle %q: %w", t, rErr)
		}
		sa.ToIdentityKey = peer.Pub
	} else if len(t) == 66 && (strings.HasPrefix(t, "02") || strings.HasPrefix(t, "03")) {
		sa.ToIdentityKey = t
	} else {
		sa.ToAddress = t
	}
	res, err := rt.mem.Chain().Send(ctx, sa)
	if err != nil {
		return err
	}
	return printJSON(res)
}

func walletSweep(args []string) error {
	fs := flag.NewFlagSet("wallet sweep", flag.ExitOnError)
	to := fs.String("to", "", "Destination P2PKH address, <handle>@domain, Paymail, or 66-hex BRC-100 pubkey")
	toDesktop := fs.Bool("to-desktop", false, "Sweep 100% of funds directly into local BSV Desktop via BRC-29")
	wireURL := fs.String("wire-url", envOr("NEKTAR_WALLET_WIRE_URL", nwallet.DefaultDesktopWireURL), "Local BRC-100 wallet wire URL")
	dryRun := fs.Bool("dry-run", false, "Preview exact chunk count, miner fees, net payout, and locked covenants without broadcasting")
	includeCarriers := fs.Bool("include-carriers", false, "Also sweep net-positive (>20 sat) carrier funding slots")
	revokeCarriers := fs.Bool("revoke-carriers", false, "Emergency kill-switch: also spend 1-sat PushDrop carrier funding slots")
	maxPerTx := fs.Int("max-per-tx", nwallet.DefaultSweepChunkInputs, "Maximum inputs per sweep transaction chunk")
	paymail := fs.Bool("paymail", false, "Force BSValias Paymail resolution for <alias>@<domain>")
	confirm := fs.String("confirm", os.Getenv("NEKTAR_MAINNET_CONFIRM"), "Required I_UNDERSTAND on mainnet")
	dataDir := fs.String("data-dir", "", "Data directory override")
	netName := fs.String("network", "", "Network override")
	_ = fs.Parse(args)

	if !*toDesktop && strings.TrimSpace(*to) == "" {
		return errors.New("usage: nektar wallet sweep --to <address|handle@domain|paymail> [--dry-run] [--revoke-carriers] | --to-desktop")
	}
	if info, ok := detectDaemon(*dataDir, *netName); ok {
		out, err := callLiveWallet(info, http.MethodPost, "/v1/wallet/sweep", map[string]any{
			"to":              *to,
			"toDesktop":       *toDesktop,
			"wireUrl":         *wireURL,
			"dryRun":          *dryRun,
			"includeCarriers": *includeCarriers,
			"revokeCarriers":  *revokeCarriers,
			"maxPerTx":        *maxPerTx,
			"paymail":         *paymail,
			"confirm":         *confirm,
		})
		if err != nil {
			return err
		}
		return printJSON(out)
	}
	ctx := context.Background()
	rt, err := openRuntime(ctx, *netName, *dataDir, DefaultLocalPort)
	if err != nil {
		return err
	}
	defer rt.closeFn()
	if rt.mem.Chain().WalletMode() == "client" {
		return errors.New("direct wallet sends are disabled in BSV Desktop client mode — send funds directly from BSV Desktop (Nektar holds zero signing keys)")
	}
	if rt.mem.Chain().Mainnet() && !*dryRun && *confirm != "I_UNDERSTAND" {
		return errors.New("mainnet sweep requires --confirm I_UNDERSTAND (or pass --dry-run)")
	}
	if *toDesktop {
		res, err := rt.mem.Chain().SweepToDesktop(ctx, *wireURL, true)
		if err != nil {
			return err
		}
		return printJSON(res)
	}
	brk := market.NewBroker(rt.mem, rt.mkt, rt.disc, market.BrokerConfig{})
	res, err := market.ExecuteSafeWalletSweep(ctx, rt.mem.Chain(), rt.disc, brk, market.SweepOffboardRequest{
		Target:          strings.TrimSpace(*to),
		IncludeCarriers: *includeCarriers,
		RevokeCarriers:  *revokeCarriers,
		DryRun:          *dryRun,
		MaxPerTx:        *maxPerTx,
		ForcePaymail:    *paymail,
	})
	if err != nil {
		return err
	}
	return printJSON(res)
}

func walletConsolidate(args []string) error {
	fs := flag.NewFlagSet("wallet consolidate", flag.ExitOnError)
	below := fs.Uint64("below", 10_000, "Merge spendable UTXOs smaller than this satoshi amount")
	maxIn := fs.Int("max", 100, "Maximum inputs per consolidation tx")
	dataDir := fs.String("data-dir", "", "Data directory override")
	netName := fs.String("network", "", "Network override")
	_ = fs.Parse(args)

	if info, ok := detectDaemon(*dataDir, *netName); ok {
		out, err := callLiveWallet(info, http.MethodPost, "/v1/wallet/consolidate", map[string]any{
			"belowSats": *below,
			"maxInputs": *maxIn,
		})
		if err != nil {
			return err
		}
		return printJSON(out)
	}
	ctx := context.Background()
	rt, err := openRuntime(ctx, *netName, *dataDir, DefaultLocalPort)
	if err != nil {
		return err
	}
	defer rt.closeFn()
	res, err := rt.mem.Chain().Consolidate(ctx, nwallet.ConsolidateArgs{
		BelowSats: *below,
		MaxInputs: *maxIn,
	})
	if err != nil {
		return err
	}
	return printJSON(res)
}

func walletFuel(args []string) error {
	fs := flag.NewFlagSet("wallet fuel", flag.ExitOnError)
	target := fs.Int("target", 24, "Target number of spendable fuel UTXOs")
	sats := fs.Uint64("sats", 2000, "Satoshis per fuel UTXO")
	warmPostage := fs.Bool("warm-postage", true, "Also pre-mint nk/bb carrier postage trees when daemon is active")
	dataDir := fs.String("data-dir", "", "Data directory override")
	netName := fs.String("network", "", "Network override")
	_ = fs.Parse(args)

	if info, ok := detectDaemon(*dataDir, *netName); ok {
		out, err := callLiveWallet(info, http.MethodPost, "/v1/wallet/fuel", map[string]any{
			"target":      *target,
			"sats":        *sats,
			"warmPostage": *warmPostage,
		})
		if err != nil {
			return err
		}
		return printJSON(out)
	}
	ctx := context.Background()
	rt, err := openRuntime(ctx, *netName, *dataDir, DefaultLocalPort)
	if err != nil {
		return err
	}
	defer rt.closeFn()
	eng := rt.mem.Chain().Engine()
	if eng == nil {
		return errors.New("fuel fan-out requires embedded wallet mode")
	}
	minted, err := eng.FuelKeeper().WarmFuel(ctx, *target, *sats)
	if err != nil {
		return err
	}
	bal, _ := eng.Balance(ctx)
	return printJSON(map[string]any{
		"ok":        true,
		"minted":    minted,
		"fuelCount": bal.FuelCount,
		"utxos":     bal.SpendableCount,
	})
}

func walletRecovery(args []string) error {
	if len(args) == 0 {
		return errors.New("usage: nektar wallet recovery <split|combine> [flags]")
	}
	sub := strings.ToLower(strings.TrimSpace(args[0]))
	rest := args[1:]
	switch sub {
	case "split":
		fs := flag.NewFlagSet("wallet recovery split", flag.ContinueOnError)
		threshold := fs.Int("threshold", 2, "Minimum shares required to reconstruct (k)")
		sharesN := fs.Int("shares", 3, "Total shares to generate (n)")
		dataDir := fs.String("data-dir", "", "Data directory override")
		getNet := registerNetworkFlags(fs, "")
		if err := fs.Parse(rest); err != nil {
			return err
		}
		effNet := core.ResolveEffectiveNetwork(getNet(), "")
		dir := strings.TrimSpace(*dataDir)
		if dir == "" {
			dir = defaultDataDirForNetwork(effNet)
		}
		pubHex, shares, err := nwallet.SplitIdentityFile(filepath.Join(dir, "wallet"), effNet, *threshold, *sharesN)
		if err != nil {
			return err
		}
		return printJSON(map[string]any{
			"ok":          true,
			"network":     effNet,
			"identityPub": pubHex,
			"threshold":   *threshold,
			"total":       *sharesN,
			"shares":      shares,
		})
	case "combine":
		fs := flag.NewFlagSet("wallet recovery combine", flag.ContinueOnError)
		overwrite := fs.Bool("overwrite", false, "Overwrite an existing different identity.json")
		dataDir := fs.String("data-dir", "", "Target data directory override")
		getNet := registerNetworkFlags(fs, "")
		if err := fs.Parse(rest); err != nil {
			return err
		}
		if fs.NArg() < 2 {
			return errors.New("usage: nektar wallet recovery combine [--network testnet|main] [--data-dir <dir>] <share1> <share2> [...]")
		}
		effNet := core.ResolveEffectiveNetwork(getNet(), "")
		dir := strings.TrimSpace(*dataDir)
		if dir == "" {
			dir = defaultDataDirForNetwork(effNet)
		}
		if err := core.VerifyOrInitDataDirSentinel(dir, effNet); err != nil {
			return err
		}
		pubHex, err := nwallet.RestoreIdentityFromShares(filepath.Join(dir, "wallet"), effNet, fs.Args(), *overwrite)
		if err != nil {
			return err
		}
		return printJSON(map[string]any{
			"ok":          true,
			"network":     effNet,
			"dataDir":     dir,
			"identityPub": pubHex,
		})
	default:
		return fmt.Errorf("unknown wallet recovery subcommand %q (use split|combine)", sub)
	}
}
