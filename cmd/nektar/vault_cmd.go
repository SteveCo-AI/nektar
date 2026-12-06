package main

import (
	"context"
	"encoding/hex"
	"errors"
	"flag"
	"fmt"
	"os"
	"strings"

	"github.com/bsv-blockchain/go-sdk/script"

	"github.com/kryptokrates/nektar/internal/contracts"
	"github.com/kryptokrates/nektar/internal/core"
	"github.com/kryptokrates/nektar/internal/market"
)

func cmdVault(args []string) error {
	if len(args) == 0 || isHelpArg(args[0]) {
		fmt.Println("usage: nektar wallet vault <deploy|status|pause|resume|rotate-agent|sweep> [flags]")
		return nil
	}
	sub := strings.ToLower(strings.TrimSpace(args[0]))
	rest := args[1:]
	ctx := context.Background()

	switch sub {
	case "deploy":
		return cmdVaultDeploy(ctx, rest)
	case "status":
		return cmdVaultStatus(ctx, rest)
	case "pause", "resume":
		return cmdVaultPauseResume(ctx, sub, rest)
	case "rotate-agent":
		return cmdVaultRotateAgent(ctx, rest)
	case "sweep":
		return cmdVaultSweep(ctx, rest)
	default:
		return fmt.Errorf("unknown vault subcommand %q (use deploy|status|pause|resume|rotate-agent|sweep)", sub)
	}
}

func cmdVaultDeploy(ctx context.Context, rest []string) error {
	fs := flag.NewFlagSet("vault deploy", flag.ExitOnError)
	operatorPub := fs.String("operator-pub", envOr("NEKTAR_OPERATOR_PUBKEY", ""), "Cold operator 33-byte compressed pubkey hex or 20-byte PKH hex")
	deposit := fs.Uint64("deposit", 10000, "Initial vault deposit in satoshis")
	perTxCap := fs.Uint64("per-tx-cap", 2000, "Consensus max satoshis per single agent spend")
	windowCap := fs.Uint64("window-cap", 10000, "Consensus max satoshis per rolling block window")
	windowBlocks := fs.Uint64("window-blocks", 144, "Rolling window duration in blocks (144 ~= 24h)")
	maxFee := fs.Uint64("max-fee", 600, "Consensus max miner fee per agent spend tx")
	dataDir := fs.String("data-dir", "", "Data directory override")
	_ = fs.Parse(rest)
	if strings.TrimSpace(*operatorPub) == "" {
		return errors.New("vault deploy: -operator-pub <pubHex|pkhHex> (or NEKTAR_OPERATOR_PUBKEY) is required")
	}
	rt, err := openRuntime(ctx, "", *dataDir, DefaultLocalPort)
	if err != nil {
		return err
	}
	defer rt.closeFn()
	rec, err := market.DeployAgentVault(ctx, rt.mem.DB(), rt.mem.Chain(), *operatorPub, *deposit, *perTxCap, *windowCap, *windowBlocks, *maxFee)
	if err != nil {
		return err
	}
	return printJSON(rec)
}

func cmdVaultStatus(ctx context.Context, rest []string) error {
	fs := flag.NewFlagSet("vault status", flag.ExitOnError)
	dataDir := fs.String("data-dir", "", "Data directory override")
	_ = fs.Parse(rest)
	rt, err := openRuntime(ctx, "", *dataDir, DefaultLocalPort)
	if err != nil {
		return err
	}
	defer rt.closeFn()
	rec, _, err := market.LoadActiveVault(rt.mem.DB()) //nolint:contextcheck // market.LoadActiveVault has no context parameter
	if err != nil {
		return err
	}
	if rec == nil {
		return printJSON(map[string]any{"active": false})
	}
	return printJSON(map[string]any{
		"active":        true,
		"txid":          rec.TxID,
		"vout":          rec.Vout,
		"satoshis":      rec.Satoshis,
		"paused":        rec.State.Paused,
		"operatorPkh":   hex.EncodeToString(rec.State.OperatorPKH),
		"agentPkh":      hex.EncodeToString(rec.State.AgentPKH),
		"perTxCap":      rec.State.PerTxCap,
		"windowCap":     rec.State.WindowCap,
		"windowBlocks":  rec.State.WindowBlocks,
		"maxFee":        rec.State.MaxFee,
		"spentInWindow": rec.State.SpentInWindow,
		"windowStart":   rec.State.WindowStart,
		"updatedAt":     rec.UpdatedAt,
	})
}

func cmdVaultPauseResume(ctx context.Context, sub string, rest []string) error {
	fs := flag.NewFlagSet("vault "+sub, flag.ExitOnError)
	opWIF := fs.String("operator-wif", os.Getenv("NEKTAR_OPERATOR_WIF"), "Cold operator WIF private key (never stored by hot agent)")
	opHex := fs.String("operator-key-hex", os.Getenv("NEKTAR_OPERATOR_KEY_HEX"), "Cold operator 32-byte private key hex")
	dataDir := fs.String("data-dir", "", "Data directory override")
	_ = fs.Parse(rest)
	signer, err := contracts.NewOperatorKeySigner(*opWIF, *opHex)
	if err != nil {
		return err
	}
	rt, err := openRuntime(ctx, "", *dataDir, DefaultLocalPort)
	if err != nil {
		return err
	}
	defer rt.closeFn()
	paused := sub == "pause"
	rec, err := market.ApplyOperatorVaultControl(ctx, rt.mem.DB(), rt.mem.Chain(), contracts.OperatorControlUpdate{
		NewPaused: &paused,
	}, signer)
	if err != nil {
		return err
	}
	return printJSON(rec)
}

func cmdVaultRotateAgent(ctx context.Context, rest []string) error {
	fs := flag.NewFlagSet("vault rotate-agent", flag.ExitOnError)
	newAgent := fs.String("new-agent", "", "New hot agent 33-byte compressed pubkey hex or 20-byte PKH hex")
	opWIF := fs.String("operator-wif", os.Getenv("NEKTAR_OPERATOR_WIF"), "Cold operator WIF private key")
	opHex := fs.String("operator-key-hex", os.Getenv("NEKTAR_OPERATOR_KEY_HEX"), "Cold operator 32-byte private key hex")
	dataDir := fs.String("data-dir", "", "Data directory override")
	_ = fs.Parse(rest)
	if strings.TrimSpace(*newAgent) == "" {
		return errors.New("vault rotate-agent: -new-agent <pubHex|pkhHex> is required")
	}
	newPKH, err := market.ParsePubKeyOrPKH(*newAgent)
	if err != nil {
		return err
	}
	signer, err := contracts.NewOperatorKeySigner(*opWIF, *opHex)
	if err != nil {
		return err
	}
	rt, err := openRuntime(ctx, "", *dataDir, DefaultLocalPort)
	if err != nil {
		return err
	}
	defer rt.closeFn()
	rec, err := market.ApplyOperatorVaultControl(ctx, rt.mem.DB(), rt.mem.Chain(), contracts.OperatorControlUpdate{
		NewAgentPKH: newPKH,
	}, signer)
	if err != nil {
		return err
	}
	return printJSON(rec)
}

func cmdVaultSweep(ctx context.Context, rest []string) error {
	fs := flag.NewFlagSet("vault sweep", flag.ExitOnError)
	to := fs.String("to", "", "Destination BSV P2PKH address or 20-byte PKH hex")
	opWIF := fs.String("operator-wif", os.Getenv("NEKTAR_OPERATOR_WIF"), "Cold operator WIF private key")
	opHex := fs.String("operator-key-hex", os.Getenv("NEKTAR_OPERATOR_KEY_HEX"), "Cold operator 32-byte private key hex")
	dataDir := fs.String("data-dir", "", "Data directory override")
	getNet := registerNetworkFlags(fs, "")
	_ = fs.Parse(rest)
	if strings.TrimSpace(*to) == "" {
		return errors.New("vault sweep: -to <address|pkhHex> is required")
	}
	signer, err := contracts.NewOperatorKeySigner(*opWIF, *opHex)
	if err != nil {
		return err
	}
	rt, err := openRuntime(ctx, getNet(), *dataDir, DefaultLocalPort)
	if err != nil {
		return err
	}
	defer rt.closeFn()
	destPKH, err := parseDestAddressOrPKH(*to, rt.mem.Chain().Mainnet())
	if err != nil {
		return err
	}
	txid, sweptSats, err := market.SweepActiveVault(ctx, rt.mem.DB(), rt.mem.Chain(), destPKH, signer)
	if err != nil {
		return err
	}
	return printJSON(map[string]any{"txid": txid, "sweptSats": sweptSats, "to": *to})
}

func parseDestAddressOrPKH(to string, wantMainnet bool) ([]byte, error) {
	s := strings.TrimSpace(to)
	if len(strings.TrimPrefix(s, "0x")) == 40 {
		if raw, err := hex.DecodeString(strings.TrimPrefix(s, "0x")); err == nil && len(raw) == 20 {
			return raw, nil
		}
	}
	if err := core.ValidateAddressForNetwork(s, wantMainnet); err != nil {
		return nil, fmt.Errorf("vault: %w", err)
	}
	addr, err := script.NewAddressFromString(s)
	if err != nil {
		return nil, fmt.Errorf("vault: invalid destination address/PKH %q: %w", to, err)
	}
	return append([]byte(nil), addr.PublicKeyHash...), nil
}
