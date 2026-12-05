package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/kryptokrates/nektar/internal/core"
)

func cmdHandle(args []string) error {
	if len(args) == 0 {
		return errors.New("usage: nektar handle <export-recovery|rotate|retire|kill> [flags]")
	}
	sub := args[0]
	rest := args[1:]
	switch sub {
	case "export-recovery":
		return cmdHandleExportRecovery(rest)
	case "rotate":
		return cmdHandleRotate(rest)
	case "retire":
		return cmdHandleRetire(rest)
	case "kill":
		return cmdHandleKill(rest)
	default:
		return fmt.Errorf("unknown handle subcommand %q (expected export-recovery | rotate | retire | kill)", sub)
	}
}

func cmdHandleExportRecovery(args []string) error {
	fs := flag.NewFlagSet("handle export-recovery", flag.ExitOnError)
	outPath := fs.String("out", "", "Optional output path for 0600 handle-recovery.json")
	dataDir := fs.String("data-dir", "", "Data directory override")
	netName := fs.String("network", "", "Network override")
	_ = fs.Parse(args)

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	rt, err := openRuntime(ctx, *netName, *dataDir, DefaultLocalPort)
	if err != nil {
		return err
	}
	defer rt.closeFn()
	kit, err := rt.disc.ExportHandleRecoveryKit()
	if err != nil {
		return err
	}
	if p := strings.TrimSpace(*outPath); p != "" {
		if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
			return err
		}
		raw, err := json.MarshalIndent(kit, "", "  ")
		if err != nil {
			return err
		}
		if err := os.WriteFile(p, raw, 0o600); err != nil {
			return err
		}
		_ = core.HardenSecretFileACL(p)
		return printJSON(map[string]any{"ok": true, "path": p, "seq": kit.State.Seq, "identityPubHex": kit.IdentityPubHex})
	}
	return printJSON(kit)
}

func cmdHandleRotate(args []string) error {
	fs := flag.NewFlagSet("handle rotate", flag.ExitOnError)
	toPub := fs.String("to-pubkey", "", "New 66-hex compressed secp256k1 identity pubkey")
	publicURL := fs.String("public-url", "", "Optional updated public HTTPS URL")
	messagebox := fs.String("messagebox", "", "Optional updated bbox office")
	confirm := fs.String("confirm", os.Getenv("NEKTAR_MAINNET_CONFIRM"), "Required I_UNDERSTAND on mainnet")
	dataDir := fs.String("data-dir", "", "Data directory override")
	netName := fs.String("network", "", "Network override")
	_ = fs.Parse(args)

	if strings.TrimSpace(*toPub) == "" {
		return errors.New("usage: nektar handle rotate --to-pubkey <66-hex-pubkey> [--public-url https://...] [--confirm I_UNDERSTAND]")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 45*time.Second)
	defer cancel()
	rt, err := openRuntime(ctx, *netName, *dataDir, DefaultLocalPort)
	if err != nil {
		return err
	}
	defer rt.closeFn()
	if rt.mem.Chain().Mainnet() && *confirm != "I_UNDERSTAND" {
		return errors.New("mainnet handle rotation requires --confirm I_UNDERSTAND")
	}
	fields := map[string]string{}
	if strings.TrimSpace(*publicURL) != "" {
		fields["publicUrl"] = strings.TrimSpace(*publicURL)
	}
	if strings.TrimSpace(*messagebox) != "" {
		fields["messagebox"] = strings.TrimSpace(*messagebox)
	}
	res, err := rt.disc.RotateHandleIdentityCtx(ctx, strings.TrimSpace(*toPub), fields)
	if err != nil {
		return err
	}
	return printJSON(map[string]any{
		"ok":            true,
		"seq":           res.Seq,
		"kind":          "rotate",
		"successorPub":  strings.ToLower(strings.TrimSpace(*toPub)),
		"carrierTxid":   res.CarrierTxID,
		"tokenTxid":     res.TokenTxID,
		"commitmentHex": res.CommitmentHex,
	})
}

func cmdHandleRetire(args []string) error {
	fs := flag.NewFlagSet("handle retire", flag.ExitOnError)
	reason := fs.String("reason", "operator retired handle", "Retirement reason")
	confirm := fs.String("confirm", os.Getenv("NEKTAR_MAINNET_CONFIRM"), "Required I_UNDERSTAND on mainnet")
	dataDir := fs.String("data-dir", "", "Data directory override")
	netName := fs.String("network", "", "Network override")
	_ = fs.Parse(args)

	ctx, cancel := context.WithTimeout(context.Background(), 45*time.Second)
	defer cancel()
	rt, err := openRuntime(ctx, *netName, *dataDir, DefaultLocalPort)
	if err != nil {
		return err
	}
	defer rt.closeFn()
	if rt.mem.Chain().Mainnet() && *confirm != "I_UNDERSTAND" {
		return errors.New("mainnet handle retirement requires --confirm I_UNDERSTAND")
	}
	res, err := rt.disc.RetireHandleCtx(ctx, *reason)
	if err != nil {
		return err
	}
	return printJSON(map[string]any{
		"ok":            true,
		"seq":           res.Seq,
		"kind":          "retire",
		"carrierTxid":   res.CarrierTxID,
		"tokenTxid":     res.TokenTxID,
		"commitmentHex": res.CommitmentHex,
	})
}

func cmdHandleKill(args []string) error {
	fs := flag.NewFlagSet("handle kill", flag.ExitOnError)
	confirm := fs.String("confirm", os.Getenv("NEKTAR_MAINNET_CONFIRM"), "Required I_UNDERSTAND on mainnet")
	dataDir := fs.String("data-dir", "", "Data directory override")
	netName := fs.String("network", "", "Network override")
	_ = fs.Parse(args)

	ctx, cancel := context.WithTimeout(context.Background(), 45*time.Second)
	defer cancel()
	rt, err := openRuntime(ctx, *netName, *dataDir, DefaultLocalPort)
	if err != nil {
		return err
	}
	defer rt.closeFn()
	if rt.mem.Chain().Mainnet() && *confirm != "I_UNDERSTAND" {
		return errors.New("mainnet handle kill-switch requires --confirm I_UNDERSTAND")
	}
	res, err := rt.disc.KillHandleCarriersCtx(ctx)
	if err != nil {
		return err
	}
	return printJSON(map[string]any{
		"ok":          true,
		"txids":       res.TxIDs,
		"inputsSwept": res.InputsSwept,
		"sweptSats":   res.SweptSats,
		"feeSats":     res.TotalFeeSats,
	})
}
