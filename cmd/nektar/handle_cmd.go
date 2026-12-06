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
	"github.com/kryptokrates/nektar/internal/discovery"
)

func cmdHandle(args []string) error {
	if len(args) == 0 || isHelpArg(args[0]) {
		fmt.Println("usage: nektar handle <claim|show|resolve|export-recovery|rotate|retire|kill|domain-docs> [flags]")
		return nil
	}
	sub := strings.ToLower(strings.TrimSpace(args[0]))
	rest := args[1:]
	switch sub {
	case "claim", "register":
		return cmdHandleClaim(rest)
	case "show", "status", "whoami":
		return cmdHandleShow(rest)
	case "resolve", "lookup":
		return cmdHandleResolve(rest)
	case "export-recovery":
		return cmdHandleExportRecovery(rest)
	case "rotate":
		return cmdHandleRotate(rest)
	case "retire":
		return cmdHandleRetire(rest)
	case "kill":
		return cmdHandleKill(rest)
	case "domain-docs":
		return cmdDomainDocs(rest)
	default:
		return fmt.Errorf("unknown handle subcommand %q (expected claim | show | resolve | export-recovery | rotate | retire | kill | domain-docs)", sub)
	}
}

func cmdHandleClaim(args []string) error {
	fs := flag.NewFlagSet("handle claim", flag.ExitOnError)
	domain := fs.String("domain", "nektar.run", "Handle domain (default nektar.run)")
	registerURL := fs.String("register-url", "", "Optional explicit registry origin (defaults to https://<domain>)")
	messagebox := fs.String("messagebox", "", "Optional bbox office override")
	publicURL := fs.String("public-url", "", "Optional public URL to publish in bfinger profile")
	skipRegister := fs.Bool("skip-register", false, "Publish bfinger profile locally without HTTP registration")
	dataDir := fs.String("data-dir", "", "Data directory override")
	netName := fs.String("network", "", "Network override")
	var positional []string
	var flagArgs []string
	for i := 0; i < len(args); i++ {
		if strings.HasPrefix(args[i], "-") {
			flagArgs = append(flagArgs, args[i])
			if !strings.Contains(args[i], "=") && i+1 < len(args) && args[i] != "-skip-register" && args[i] != "--skip-register" {
				flagArgs = append(flagArgs, args[i+1])
				i++
			}
		} else {
			positional = append(positional, args[i])
		}
	}
	_ = fs.Parse(flagArgs)
	if len(positional) == 0 {
		return errors.New("usage: nektar handle claim <name> [--domain nektar.run] [--register-url ...]")
	}
	rawHandle := strings.TrimSpace(positional[0])

	if info, ok := detectDaemon(*dataDir, *netName); ok {
		out, err := callLiveTool(info, "handle", map[string]any{
			"action":       "claim",
			"handle":       rawHandle,
			"domain":       *domain,
			"registerUrl":  *registerURL,
			"messagebox":   *messagebox,
			"publicUrl":    *publicURL,
			"skipRegister": *skipRegister,
		})
		if err != nil {
			return err
		}
		return printJSON(out)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 45*time.Second)
	defer cancel()
	rt, err := openRuntime(ctx, *netName, *dataDir, DefaultLocalPort)
	if err != nil {
		return err
	}
	defer rt.closeFn()
	res, err := rt.disc.ClaimHandleCtx(ctx, rawHandle, discovery.ClaimHandleOptions{
		Domain:       *domain,
		RegisterURL:  *registerURL,
		Messagebox:   *messagebox,
		PublicURL:    *publicURL,
		SkipRegister: *skipRegister,
	})
	if err != nil {
		return err
	}
	return printJSON(res)
}

func cmdHandleShow(args []string) error {
	fs := flag.NewFlagSet("handle show", flag.ExitOnError)
	dataDir := fs.String("data-dir", "", "Data directory override")
	netName := fs.String("network", "", "Network override")
	_ = fs.Parse(args)

	if info, ok := detectDaemon(*dataDir, *netName); ok {
		out, err := callLiveTool(info, "handle", map[string]any{"action": "show"})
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
	rec, ok := rt.disc.LocalClaimedHandle()
	return printJSON(map[string]any{
		"ok":          true,
		"claimed":     ok,
		"handle":      rec.Handle,
		"domain":      rec.Domain,
		"acct":        rec.Acct,
		"identityKey": rt.mem.Chain().IdentityPubHex(),
		"messagebox":  rec.Messagebox,
		"fingerTxId":  rec.FingerTxID,
	})
}

func cmdHandleResolve(args []string) error {
	fs := flag.NewFlagSet("handle resolve", flag.ExitOnError)
	dataDir := fs.String("data-dir", "", "Data directory override")
	netName := fs.String("network", "", "Network override")
	var positional []string
	var flagArgs []string
	for i := 0; i < len(args); i++ {
		if strings.HasPrefix(args[i], "-") {
			flagArgs = append(flagArgs, args[i])
			if !strings.Contains(args[i], "=") && i+1 < len(args) {
				flagArgs = append(flagArgs, args[i+1])
				i++
			}
		} else {
			positional = append(positional, args[i])
		}
	}
	_ = fs.Parse(flagArgs)
	if len(positional) == 0 {
		return errors.New("usage: nektar handle resolve <handle@domain>")
	}
	target := strings.TrimSpace(positional[0])
	if !strings.Contains(target, "@") {
		target += "@nektar.run"
	}

	if info, ok := detectDaemon(*dataDir, *netName); ok {
		out, err := callLiveTool(info, "handle", map[string]any{
			"action": "resolve",
			"handle": target,
		})
		if err != nil {
			return err
		}
		return printJSON(out)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	rt, err := openRuntime(ctx, *netName, *dataDir, DefaultLocalPort)
	if err != nil {
		return err
	}
	defer rt.closeFn()
	peer, err := rt.disc.ResolveAgentCtx(ctx, target)
	if err != nil {
		return err
	}
	return printJSON(map[string]any{
		"ok":          true,
		"acct":        target,
		"identityKey": peer.Pub,
		"messagebox":  peer.BboxOffice,
		"publicUrl":   peer.PublicURL,
		"hosts":       peer.Hosts,
	})
}

// maybeClaimHandleOnUp claims `--handle <name>` best-effort after `nektar up` boots the daemon.
func maybeClaimHandleOnUp(handleFlag, dataDir, netName string) {
	h := strings.TrimSpace(handleFlag)
	if h == "" {
		return
	}
	if info, ok := detectDaemon(dataDir, netName); ok {
		if _, err := callLiveTool(info, "handle", map[string]any{
			"action": "claim",
			"handle": h,
		}); err != nil {
			fmt.Fprintf(os.Stderr, "nektar up: handle claim %q warning: %v\n", h, err)
		}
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
