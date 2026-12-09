package main

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/kryptokrates/nektar/internal/reasoning"
	"github.com/kryptokrates/nektar/internal/server"
	"github.com/kryptokrates/nektar/internal/zk"
	"github.com/kryptokrates/nektar/internal/zk/ceremony"
)

// buildZKEngineFromEnv constructs the shared pure-Go gnark BN254 ZK engine backed by dataDir/zk,
// honoring optional ceremony-finalized Gear 2 Groth16 keys and pinned universal SRS env variables.
// Experimental Gear 1 (PLONK) & Gear 2 (Groth16) proving is disabled by default unless NEKTAR_ENABLE_ZK=1 or --enable-zk is set.
func buildZKEngineFromEnv(dataDir, network string) (*zk.Engine, error) {
	cfg := zk.EngineConfig{
		DataDir:  dataDir,
		Network:  network,
		Disabled: !envZKEnabled(),
		SRS: zk.SRSConfig{
			DataDir:        dataDir,
			Network:        network,
			SRSPath:        strings.TrimSpace(os.Getenv("NEKTAR_ZK_SRS_PATH")),
			DownloadURL:    strings.TrimSpace(os.Getenv("NEKTAR_ZK_SRS_URL")),
			ExpectedSHA256: strings.ToLower(strings.TrimSpace(os.Getenv("NEKTAR_ZK_SRS_SHA256"))),
			AllowSynthetic: !strings.EqualFold(network, "main") && !strings.EqualFold(network, "mainnet"),
		},
		Groth16PKPath: strings.TrimSpace(os.Getenv("NEKTAR_ZK_GROTH16_PK")),
		Groth16VKPath: strings.TrimSpace(os.Getenv("NEKTAR_ZK_GROTH16_VK")),
	}
	if cDir := strings.TrimSpace(os.Getenv("NEKTAR_ZK_GROTH16_CEREMONY_DIR")); cDir != "" {
		m, err := ceremony.LoadManifest(cDir)
		if err != nil {
			return nil, fmt.Errorf("load NEKTAR_ZK_GROTH16_CEREMONY_DIR (%s): %w", cDir, err)
		}
		if cfg.Groth16PKPath == "" {
			cfg.Groth16PKPath = filepath.Join(cDir, "onchain_verdict.pk")
		}
		if cfg.Groth16VKPath == "" {
			cfg.Groth16VKPath = filepath.Join(cDir, "onchain_verdict.vk")
		}
		cfg.Groth16IsProduction = m.IsMainnetReady()
	}
	return zk.NewEngine(cfg), nil
}

func cmdZK(args []string) error {
	if len(args) == 0 {
		printZKUsage()
		return nil
	}
	switch args[0] {
	case "status":
		return cmdZKStatus(args[1:])
	case "init":
		return cmdZKInit(args[1:])
	case "import-ptau":
		return cmdZKImportPTau(args[1:])
	case "export-vk":
		return cmdZKExportVK(args[1:])
	case "prove":
		return cmdZKProve(args[1:])
	case "verify":
		return cmdZKVerify(args[1:])
	case "ceremony":
		return cmdZKCeremony(args[1:])
	case "help", "-h", "--help":
		printZKUsage()
		return nil
	default:
		printZKUsage()
		return fmt.Errorf("unknown zk subcommand %q", args[0])
	}
}

func printZKUsage() {
	fmt.Println(`nektar zk — Pure-Go gnark BN254 + Poseidon2 Zero-Knowledge CLI [Experimental — disabled by default]

Gear 1 (BN254 PLONK) and Gear 2 (BN254 Groth16) ZK proving are experimental and disabled by default.
Opt in via --enable-zk, NEKTAR_ENABLE_ZK=1, or Dashboard Settings -> Experimental ZK.

Subcommands:
  nektar zk status      Show experimental ZK status (enabled/disabled), universal SRS provenance & Gear 2 Groth16 readiness
  nektar zk init        [Experimental] Pre-warm universal BN254 KZG SRS & cache Gear 1 PLONK circuits (requires --enable-zk)
  nektar zk import-ptau [Experimental] Import audited iden3/Hermez BN254 .ptau into canonical KZG SRS
  nektar zk prove       [Experimental] Generate a Gear 1 BN254 PLONK membership+clearance proof (requires --enable-zk)
  nektar zk verify      Verify a stored ZK proof artifact locally by commit hash (-commit <64hex>)
  nektar zk export-vk   [Experimental] Export Rúnar SP1-format Gear 2 BN254 Groth16 vk.json (-out, -ceremony-dir)
  nektar zk ceremony    [Experimental] Run Gear 2 BN254 Groth16 Phase-2 MPC ceremony (init | contribute | verify | finalize)`)
}

func cmdZKStatus(args []string) error {
	fs := flag.NewFlagSet("zk status", flag.ExitOnError)
	dataDir := fs.String("data-dir", "", "Data directory override")
	netName := fs.String("network", "", "Network override (testnet|main|memory)")
	asJSON := fs.Bool("json", false, "Machine-readable JSON output")
	_ = fs.Parse(args)

	if info, ok := detectDaemon(*dataDir, *netName); ok {
		if out, err := callLiveTool(info, "proveZK", map[string]any{"mode": "status"}); err == nil {
			return printJSON(out)
		}
	}
	net := strings.TrimSpace(*netName)
	if net == "" {
		net = envOr("NEKTAR_NETWORK", "main")
	}
	dir := strings.TrimSpace(*dataDir)
	if dir == "" {
		dir = defaultDataDirForNetwork(net)
	}
	eng, err := buildZKEngineFromEnv(dir, net)
	if err != nil {
		return err
	}
	st := eng.Status()
	if *asJSON {
		return printJSON(st)
	}
	fmt.Printf("nektar zk status (%s) [Experimental]\n", st.Network)
	if st.Enabled {
		fmt.Printf("  enabled           : true (experimental opt-in active)\n")
	} else {
		fmt.Printf("  enabled           : false (experimental — disabled by default; pass --enable-zk or NEKTAR_ENABLE_ZK=1)\n")
	}
	fmt.Printf("  cacheDir          : %s\n", st.CacheDir)
	if st.SRSProvenance != "" {
		fmt.Printf("  srsProvenance     : %s (synthetic=%v)\n", st.SRSProvenance, st.SRSSynthetic)
	} else {
		fmt.Printf("  srsProvenance     : not yet warmed (run `nektar zk init --enable-zk`)\n")
	}
	fmt.Printf("  groth16Production : %v\n", st.Groth16Production)
	fmt.Printf("  compiledCircuits  : %v\n", st.CompiledCircuits)
	return nil
}

func cmdZKInit(args []string) error {
	fs := flag.NewFlagSet("zk init", flag.ExitOnError)
	circuitsCSV := fs.String("circuits", "compact,volumetric,membership,derivation", "Comma-separated circuits to warm (compact|volumetric|membership|derivation)")
	dataDir := fs.String("data-dir", "", "Data directory override")
	netName := fs.String("network", "", "Network override (testnet|main|memory)")
	enableZK := fs.Bool("enable-zk", envZKEnabled(), "Opt in to experimental Gear 1/Gear 2 ZK circuit warming")
	_ = fs.Parse(args)
	if !*enableZK {
		return zk.ErrZKExperimentalDisabled
	}
	_ = os.Setenv("NEKTAR_ENABLE_ZK", "1")

	net := strings.TrimSpace(*netName)
	if net == "" {
		net = envOr("NEKTAR_NETWORK", "main")
	}
	dir := strings.TrimSpace(*dataDir)
	if dir == "" {
		dir = defaultDataDirForNetwork(net)
	}
	if err := os.MkdirAll(dir, 0o750); err != nil {
		return err
	}
	eng, err := buildZKEngineFromEnv(dir, net)
	if err != nil {
		return err
	}
	var ids []string
	for _, tok := range splitCSV(*circuitsCSV) {
		switch strings.ToLower(tok) {
		case "compact", zk.CircuitBlindSaleCompact:
			ids = append(ids, zk.CircuitBlindSaleCompact)
		case "volumetric", zk.CircuitBlindSaleVolumetric:
			ids = append(ids, zk.CircuitBlindSaleVolumetric)
		case "membership", zk.CircuitMembershipClearance:
			ids = append(ids, zk.CircuitMembershipClearance)
		case "derivation", zk.CircuitPrivateDerivation:
			ids = append(ids, zk.CircuitPrivateDerivation)
		default:
			return fmt.Errorf("unknown circuit selector %q (use compact, volumetric, membership, derivation)", tok)
		}
	}
	if err := eng.WarmPLONK(context.Background(), ids...); err != nil {
		return err
	}
	return printJSON(map[string]any{
		"ok":     true,
		"status": eng.Status(),
	})
}

func cmdZKImportPTau(args []string) error {
	fs := flag.NewFlagSet("zk import-ptau", flag.ExitOnError)
	inPath := fs.String("in", "", "Path to audited iden3/snarkjs/Hermez BN254 .ptau file")
	expectedSHA := fs.String("sha256", "", "Optional pinned 64-hex SHA-256 of the .ptau file")
	power := fs.Uint("power", 0, "Target KZG power (2^power); required when .ptau power > 20 (e.g. 18)")
	outSRS := fs.String("out-srs", "", "Output path for canonical gnark KZG SRS (default <data-dir>/zk/bn254_kzg_universal.srs)")
	initCeremonyDir := fs.String("init-ceremony", "", "Optional directory to also initialize Gear 2 Groth16 Phase-2 ceremony from this .ptau")
	phase1Label := fs.String("phase1-label", "", "Optional Phase-1 source label (default basename of -in)")
	dataDir := fs.String("data-dir", "", "Data directory override")
	netName := fs.String("network", "", "Network override (testnet|main|memory)")
	_ = fs.Parse(args)

	ptauFile := strings.TrimSpace(*inPath)
	if ptauFile == "" {
		return errors.New("zk import-ptau: -in <path.ptau> is required")
	}
	net := strings.TrimSpace(*netName)
	if net == "" {
		net = envOr("NEKTAR_NETWORK", "main")
	}
	dir := strings.TrimSpace(*dataDir)
	if dir == "" {
		dir = defaultDataDirForNetwork(net)
	}
	srsPath := strings.TrimSpace(*outSRS)
	if srsPath == "" {
		srsPath = filepath.Join(dir, "zk", zk.DefaultUniversalSRSFile)
	}

	srs, info, err := zk.ImportPTauToKZGSRS(ptauFile, strings.TrimSpace(*expectedSHA), uint32(*power))
	if err != nil {
		return err
	}
	srsSHA, srsBytes, err := zk.WriteKZGSRSFile(srsPath, srs)
	if err != nil {
		return err
	}
	res := map[string]any{
		"ok":           true,
		"ptauPath":     ptauFile,
		"ptauSha256":   info.SHA256Hex,
		"ptauPower":    info.Power,
		"montgomery":   info.Montgomery,
		"srsPath":      srsPath,
		"srsSha256":    srsSHA,
		"srsBytes":     srsBytes,
		"srsG1Points":  len(srs.Pk.G1),
		"envHint": map[string]string{
			"NEKTAR_ZK_SRS_PATH":   srsPath,
			"NEKTAR_ZK_SRS_SHA256": srsSHA,
		},
	}
	if cDir := strings.TrimSpace(*initCeremonyDir); cDir != "" {
		m, err := ceremony.InitFromPTau(cDir, ptauFile, info.SHA256Hex, strings.TrimSpace(*phase1Label))
		if err != nil {
			return fmt.Errorf("zk import-ptau: init ceremony in %s: %w", cDir, err)
		}
		res["ceremonyDir"] = cDir
		res["ceremonyManifest"] = m
	}
	return printJSON(res)
}

func cmdZKExportVK(args []string) error {
	fs := flag.NewFlagSet("zk export-vk", flag.ExitOnError)
	outPath := fs.String("out", "", "Optional output file path for Rúnar SP1-format vk.json (stdout if omitted)")
	ceremonyDir := fs.String("ceremony-dir", os.Getenv("NEKTAR_ZK_GROTH16_CEREMONY_DIR"), "Optional finalized ceremony directory")
	dataDir := fs.String("data-dir", "", "Data directory override")
	netName := fs.String("network", "", "Network override (testnet|main|memory)")
	_ = fs.Parse(args)

	net := strings.TrimSpace(*netName)
	if net == "" {
		net = envOr("NEKTAR_NETWORK", "main")
	}
	dir := strings.TrimSpace(*dataDir)
	if dir == "" {
		dir = defaultDataDirForNetwork(net)
	}
	var ceremonyDigest string
	if cDir := strings.TrimSpace(*ceremonyDir); cDir != "" {
		_ = os.Setenv("NEKTAR_ZK_GROTH16_CEREMONY_DIR", cDir)
		if m, mErr := ceremony.LoadManifest(cDir); mErr == nil {
			ceremonyDigest = m.VKSHA256
		}
	}
	eng, err := buildZKEngineFromEnv(dir, net)
	if err != nil {
		return err
	}
	raw, vkDoc, err := eng.ExportOnChainVerdictVKJSON(ceremonyDigest)
	if err != nil {
		return err
	}
	if p := strings.TrimSpace(*outPath); p != "" {
		if err := os.MkdirAll(filepath.Dir(p), 0o750); err != nil {
			return err
		}
		if err := os.WriteFile(p, raw, 0o644); err != nil {
			return err
		}
		return printJSON(map[string]any{
			"ok":              true,
			"path":            p,
			"numPubInputs":    vkDoc.NumPubInputs,
			"productionReady": vkDoc.ProductionReady,
			"ceremonyDigest":  vkDoc.CeremonyDigest,
		})
	}
	_, err = os.Stdout.Write(append(raw, '\n'))
	return err
}

func cmdZKProve(args []string) error {
	fs := flag.NewFlagSet("zk prove", flag.ExitOnError)
	shard := fs.String("shard", "default", "Target shard name")
	seq := fs.Int64("seq", 0, "Anchored fragment sequence number (> 0)")
	level := fs.Uint("level", 1, "Minimum required clearance level (1..255)")
	queryID := fs.String("query", "", "Optional unique verifier query ID")
	dataDir := fs.String("data-dir", "", "Data directory override")
	enableZK := fs.Bool("enable-zk", envZKEnabled(), "Opt in to experimental Gear 1 PLONK proving")
	_ = fs.Parse(args)
	if !*enableZK {
		return zk.ErrZKExperimentalDisabled
	}
	_ = os.Setenv("NEKTAR_ENABLE_ZK", "1")

	if *seq <= 0 {
		return errors.New("zk prove: -seq <n> (> 0) is required")
	}
	if *level > 255 {
		return errors.New("zk prove: -level must be in 0..255")
	}
	if info, ok := detectDaemon(*dataDir, ""); ok {
		out, err := callLiveTool(info, "proveZK", map[string]any{
			"mode":          "membership_clearance",
			"shard":         *shard,
			"seq":           *seq,
			"requiredLevel": uint8(*level),
			"queryId":       strings.TrimSpace(*queryID),
		})
		if err != nil {
			return err
		}
		return printJSON(out)
	}
	ctx := context.Background()
	rt, err := openRuntime(ctx, "", *dataDir, DefaultLocalPort)
	if err != nil {
		return err
	}
	defer rt.closeFn()
	tb := server.NewToolbox(rt.mem, rt.mkt, nil, rt.disc, nil, "operator")
	out, err := tb.ExecProveZK(ctx, server.ProveZKInput{
		Mode:          "membership_clearance",
		Shard:         *shard,
		Seq:           *seq,
		RequiredLevel: uint8(*level),
		QueryID:       strings.TrimSpace(*queryID),
	})
	if err != nil {
		return err
	}
	return printJSON(out)
}

func cmdZKVerify(args []string) error {
	fs := flag.NewFlagSet("zk verify", flag.ExitOnError)
	commit := fs.String("commit", "", "64-hex SHA-256 ZK proof commit hash")
	dataDir := fs.String("data-dir", "", "Data directory override")
	_ = fs.Parse(args)

	commitHex := strings.ToLower(strings.TrimSpace(*commit))
	if commitHex == "" && fs.NArg() > 0 {
		commitHex = strings.ToLower(strings.TrimSpace(fs.Arg(0)))
	}
	if b, err := hex.DecodeString(commitHex); err != nil || len(b) != 32 {
		return errors.New("zk verify: provide a valid 64-hex -commit hash")
	}

	ctx := context.Background()
	rt, err := openRuntime(ctx, "", *dataDir, DefaultLocalPort)
	if err != nil {
		return err
	}
	defer rt.closeFn()

	rec, err := rt.mem.DB().GetZKProof(commitHex)
	if err != nil {
		return fmt.Errorf("zk verify: proof %s not found: %w", commitHex, err)
	}
	var pubHex []string
	if err := json.Unmarshal(rec.PublicInputsJSON, &pubHex); err != nil {
		return fmt.Errorf("zk verify: decode public inputs: %w", err)
	}
	env := &zk.ProofEnvelope{
		CircuitID:       rec.CircuitID,
		Scheme:          rec.Scheme,
		ProofBytes:      rec.ProofBytes,
		PublicInputsHex: pubHex,
		CommitHex:       rec.CommitHex,
	}
	if err := rt.mem.ZKEngine().VerifyEnvelope(ctx, env); err != nil {
		return fmt.Errorf("zk verify FAILED: %w", err)
	}
	return printJSON(map[string]any{
		"ok":               true,
		"commitHex":        rec.CommitHex,
		"circuitId":        rec.CircuitID,
		"scheme":           rec.Scheme,
		"publicInputs":     len(pubHex),
		"publicInputsHash": zk.ComputePublicInputsHash(pubHex),
		"anchorCommitTxid": rec.AnchorCommitTxID,
		"verdictTxid":      rec.VerdictTxID,
		"truthNote":        reasoning.TruthNote,
	})
}

func cmdZKCeremony(args []string) error {
	if len(args) == 0 {
		return errors.New("usage: nektar zk ceremony <init|contribute|verify|finalize> -dir <path> [...]")
	}
	switch args[0] {
	case "init":
		return cmdZKCeremonyInit(args[1:])
	case "contribute":
		return cmdZKCeremonyContribute(args[1:])
	case "verify":
		return cmdZKCeremonyVerify(args[1:])
	case "finalize":
		return cmdZKCeremonyFinalize(args[1:])
	default:
		return fmt.Errorf("unknown zk ceremony subcommand %q (use init, contribute, verify, or finalize)", args[0])
	}
}

func cmdZKCeremonyInit(rest []string) error {
	fs := flag.NewFlagSet("zk ceremony init", flag.ExitOnError)
	dir := fs.String("dir", "", "Ceremony workspace directory")
	ptauPath := fs.String("ptau", "", "Audited iden3/Hermez BN254 .ptau file (required for mainnet-ready Phase 1)")
	ptauSHA := fs.String("ptau-sha256", "", "Optional pinned 64-hex SHA-256 for -ptau")
	phase1Label := fs.String("phase1-label", "", "Optional Phase-1 label recorded in manifest (e.g. hermez-28)")
	beacon := fs.String("beacon", "nektar:zk:phase1:bn254:v1", "Dev-only Phase-1 beacon string (ignored when -ptau is set)")
	_ = fs.Parse(rest)
	if strings.TrimSpace(*dir) == "" {
		return errors.New("zk ceremony init: -dir is required")
	}
	if p := strings.TrimSpace(*ptauPath); p != "" {
		m, err := ceremony.InitFromPTau(strings.TrimSpace(*dir), p, strings.TrimSpace(*ptauSHA), strings.TrimSpace(*phase1Label))
		if err != nil {
			return err
		}
		return printJSON(map[string]any{"ok": true, "manifest": m, "mainnetReady": m.IsMainnetReady()})
	}
	m, err := ceremony.Init(strings.TrimSpace(*dir), []byte(*beacon))
	if err != nil {
		return err
	}
	return printJSON(map[string]any{
		"ok":           true,
		"manifest":     m,
		"mainnetReady": m.IsMainnetReady(),
		"warning":      "dev-single Phase-1 is NOT mainnet-ready; pass -ptau <audited.ptau> for mainnet ceremonies",
	})
}

func cmdZKCeremonyContribute(rest []string) error {
	fs := flag.NewFlagSet("zk ceremony contribute", flag.ExitOnError)
	dir := fs.String("dir", "", "Ceremony workspace directory")
	participant := fs.String("participant", "", "Participant identifier (name/handle/pubkey)")
	_ = fs.Parse(rest)
	if strings.TrimSpace(*dir) == "" || strings.TrimSpace(*participant) == "" {
		return errors.New("zk ceremony contribute: -dir and -participant are required")
	}
	rec, err := ceremony.Contribute(strings.TrimSpace(*dir), strings.TrimSpace(*participant))
	if err != nil {
		return err
	}
	m, _ := ceremony.LoadManifest(strings.TrimSpace(*dir))
	return printJSON(map[string]any{
		"ok":           true,
		"contribution": rec,
		"total":        len(m.Contributions) - 1,
		"minMainnet":   ceremony.MinMainnetContributors,
	})
}

func cmdZKCeremonyVerify(rest []string) error {
	fs := flag.NewFlagSet("zk ceremony verify", flag.ExitOnError)
	dir := fs.String("dir", "", "Ceremony workspace directory")
	_ = fs.Parse(rest)
	if strings.TrimSpace(*dir) == "" {
		return errors.New("zk ceremony verify: -dir is required")
	}
	m, err := ceremony.VerifyTranscript(strings.TrimSpace(*dir))
	if err != nil {
		return err
	}
	return printJSON(map[string]any{
		"ok":           true,
		"contributors": len(m.Contributions) - 1,
		"finalized":    m.Finalized,
		"mainnetReady": m.IsMainnetReady(),
		"manifest":     m,
	})
}

func cmdZKCeremonyFinalize(rest []string) error {
	fs := flag.NewFlagSet("zk ceremony finalize", flag.ExitOnError)
	dir := fs.String("dir", "", "Ceremony workspace directory")
	beacon := fs.String("beacon", "", "Public random beacon (e.g. BSV block hash / League of Entropy pulse)")
	outVKJSON := fs.String("out-vk-json", "", "Optional path to write Rúnar SP1-format vk.json")
	_ = fs.Parse(rest)
	if strings.TrimSpace(*dir) == "" || strings.TrimSpace(*beacon) == "" {
		return errors.New("zk ceremony finalize: -dir and -beacon are required")
	}
	bBytes := []byte(strings.TrimSpace(*beacon))
	if decoded, dErr := hex.DecodeString(strings.TrimSpace(*beacon)); dErr == nil && len(decoded) > 0 {
		bBytes = decoded
	}
	cDir := strings.TrimSpace(*dir)
	m, err := ceremony.Finalize(cDir, bBytes)
	if err != nil {
		return err
	}
	res := map[string]any{"ok": true, "mainnetReady": m.IsMainnetReady(), "manifest": m}
	if p := strings.TrimSpace(*outVKJSON); p != "" {
		if err := exportFinalizedCeremonyVK(cDir, p, m, res); err != nil {
			return err
		}
	}
	return printJSON(res)
}

func exportFinalizedCeremonyVK(cDir, outPath string, m *ceremony.Manifest, res map[string]any) error {
	eng := zk.NewEngine(zk.EngineConfig{
		Network:             "main",
		Groth16PKPath:       filepath.Join(cDir, "onchain_verdict.pk"),
		Groth16VKPath:       filepath.Join(cDir, "onchain_verdict.vk"),
		Groth16IsProduction: m.IsMainnetReady(),
	})
	raw, _, err := eng.ExportOnChainVerdictVKJSON(m.VKSHA256)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(outPath), 0o750); err != nil {
		return err
	}
	if err := os.WriteFile(outPath, raw, 0o644); err != nil {
		return err
	}
	sum := sha256.Sum256(raw)
	res["vkJsonPath"] = outPath
	res["vkJsonSha256"] = hex.EncodeToString(sum[:])
	return nil
}
