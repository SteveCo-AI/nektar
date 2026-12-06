package main

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"os"
	"strings"

	"github.com/kryptokrates/nektar/internal/memory"
	"github.com/kryptokrates/nektar/internal/sandbox"
	"github.com/kryptokrates/nektar/internal/server"
)

func cmdSkill(args []string) error {
	if len(args) == 0 || isHelpArg(args[0]) {
		fmt.Println("usage: nektar box <list|publish|call|run|pack|pipeline> [flags]")
		fmt.Println("  list      List locally published/installed WASM Boxes")
		fmt.Println("  publish   Seal and publish a pay-per-call WASM Box (--wasm <file> | --demo)")
		fmt.Println("  call      Call a remote or local pay-per-call WASM Box (<box> --input '{...}')")
		fmt.Println("  run       Run a local WASM Box inside the wazero sandbox")
		fmt.Println("  pack      Package a local WASM Box into a shareable .nkt Capsule")
		fmt.Println("  pipeline  Run composable Memory -> WASM Box -> composite nektarr1.* Receipt pipelines")
		return nil
	}
	sub := strings.ToLower(strings.TrimSpace(args[0]))
	rest := args[1:]
	switch sub {
	case "publish":
		return cmdSkillPublish(rest)
	case "call":
		return cmdSkillCall(rest)
	case "pack":
		return cmdSkillPack(rest)
	case "list":
		return cmdSkillList(rest)
	case "run":
		return cmdSkillRun(rest)
	case "pipeline":
		return cmdPipeline(rest)
	default:
		return fmt.Errorf("unknown box subcommand %q (expected list|publish|call|run|pack|pipeline)", sub)
	}
}

func cmdSkillPublish(args []string) error {
	fs := flag.NewFlagSet("box publish", flag.ContinueOnError)
	wasmPath := fs.String("wasm", "", "path to compiled Tier-0 .wasm binary")
	demo := fs.Bool("demo", false, "publish built-in deterministic Tier-0 decision-box demo WASM")
	name := fs.String("name", "", "box name (defaults to decision-box with --demo)")
	version := fs.String("version", "1.0.0", "box version")
	desc := fs.String("desc", "", "box description")
	memFlag := fs.String("memory", "", "target Memory name (default: skills)")
	shard := fs.String("shard", "", "legacy alias for --memory")
	price := fs.Uint64("price", 10, "Pay-Per-Call price in satoshis")
	zeroConfMax := fs.Uint64("zero-conf-max", 0, "optional 0-conf ceiling in sats before mined confirmation")
	textMode := fs.Bool("text", false, "use printable UTF-8 text schema instead of strict JSON object default")
	inRegex := fs.String("input-regex", "", "optional anchored Go-RE2 input pattern")
	outRegex := fs.String("output-regex", "", "optional anchored Go-RE2 output pattern")
	inSchemaFlag := fs.String("input-schema", "", "path to JSON Schema file for box input")
	outSchemaFlag := fs.String("output-schema", "", "path to JSON Schema file for box output")
	maxIn := fs.Uint("max-input-bytes", 0, "max input bytes (default 65536, max 262144)")
	maxOut := fs.Uint("max-output-bytes", 0, "max output bytes (default 65536, max 1048576)")
	mode := fs.String("mode", "", "execution mode: hosted (HTTP 402, zero TEE hardware), tee-only (AMD SEV-SNP), or both")
	allowMeas := fs.String("allow-measurement", "", "comma-separated 96-hex SHA-384 AMD SEV-SNP launch measurements (required for tee-only/both)")
	domains := fs.String("domains", "skills", "comma-separated discovery domains")
	netFlag := fs.String("network", "", "network override")
	dataDirFlag := fs.String("data-dir", "", "data directory override")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if !*demo && strings.TrimSpace(*wasmPath) == "" {
		return errors.New("usage: nektar box publish (--wasm <file.wasm> --name <box> | --demo) --price <sats> [--input-schema <file.json>] [--mode hosted|tee-only|both]")
	}
	var wasmB64 string
	var wasmBytes []byte
	if !*demo {
		raw, err := os.ReadFile(*wasmPath)
		if err != nil {
			return err
		}
		wasmBytes = raw
		wasmB64 = base64.StdEncoding.EncodeToString(raw)
	}
	var measList []string
	if strings.TrimSpace(*allowMeas) != "" {
		measList = strings.Split(*allowMeas, ",")
	}
	var domList []string
	if strings.TrimSpace(*domains) != "" {
		domList = strings.Split(*domains, ",")
	}
	inSchema, err := loadSchemaFile(*inSchemaFlag)
	if err != nil {
		return fmt.Errorf("--input-schema: %w", err)
	}
	outSchema, err := loadSchemaFile(*outSchemaFlag)
	if err != nil {
		return fmt.Errorf("--output-schema: %w", err)
	}

	targetMem := resolveMemoryFlag(*memFlag, *shard, "skills")

	if info, ok := detectDaemon(*dataDirFlag, *netFlag); ok {
		out, err := callLiveTool(info, "publishBox", server.PublishSkillToolInput{
			Memory:                 targetMem,
			Shard:                  targetMem,
			Name:                   *name,
			Version:                *version,
			Description:            *desc,
			WasmBase64:             wasmB64,
			Demo:                   *demo,
			PriceSats:              *price,
			ZeroConfMaxSats:        *zeroConfMax,
			TextMode:               *textMode,
			InputRegex:             *inRegex,
			OutputRegex:            *outRegex,
			InputSchema:            inSchema,
			OutputSchema:           outSchema,
			MaxInputBytes:          uint32(*maxIn),
			MaxOutputBytes:         uint32(*maxOut),
			ExecutionMode:          *mode,
			AllowedMeasurementsHex: measList,
			Domains:                domList,
		})
		if err != nil {
			return err
		}
		return printJSON(out)
	}

	rt, err := openRuntime(context.Background(), *netFlag, *dataDirFlag, "")
	if err != nil {
		return err
	}
	defer rt.closeFn()
	if *demo {
		wasmBytes = sandbox.DemoDecisionSkillWasm()
		if strings.TrimSpace(*name) == "" {
			*name = sandbox.DemoSkillDefaultName
		}
		if strings.TrimSpace(*desc) == "" {
			*desc = sandbox.DemoSkillDefaultDescription
		}
	}
	ioFmt := ""
	if *textMode {
		ioFmt = sandbox.IOFormatUTF8Text
	}
	entry, err := rt.mem.PublishTEESkill(context.Background(), memory.PublishTEESkillInput{
		Shard:                  targetMem,
		Name:                   *name,
		Version:                *version,
		Description:            *desc,
		WasmBytes:              wasmBytes,
		IOFormat:               ioFmt,
		MaxInputBytes:          uint32(*maxIn),
		MaxOutputBytes:         uint32(*maxOut),
		InputRegex:             *inRegex,
		OutputRegex:            *outRegex,
		InputSchema:            inSchema,
		OutputSchema:           outSchema,
		CallPriceSats:          *price,
		ZeroConfMaxSats:        *zeroConfMax,
		ExecutionMode:          *mode,
		AllowedMeasurementsHex: measList,
		Domains:                domList,
	})
	if err != nil {
		return err
	}
	return printJSON(entry)
}

func cmdSkillCall(args []string) error {
	fs := flag.NewFlagSet("box call", flag.ContinueOnError)
	sellerURL := fs.String("url", "", "seller or hub catalog base URL")
	boxName := fs.String("box", "", "box name")
	legacySkillName := fs.String("skill", "", "legacy alias for --box")
	version := fs.String("version", "", "optional pinned box version")
	commitHash := fs.String("commit", "", "optional pinned Git-DAG commitHash")
	input := fs.String("input", "{}", "JSON object (or UTF-8 text) stdin payload")
	maxSats := fs.Uint64("max-sats", 100, "maximum satoshis to pay for this call")
	hubURL := fs.String("hub", "", "optional explicit Hub URL for offline delivery inbox")
	netFlag := fs.String("network", "", "network override")
	dataDirFlag := fs.String("data-dir", "", "data directory override")
	posArgs, err := parseInterspersedFlags(fs, args)
	if err != nil {
		return err
	}
	target := strings.TrimSpace(*boxName)
	if target == "" {
		target = strings.TrimSpace(*legacySkillName)
	}
	if target == "" && len(posArgs) > 0 {
		target = strings.TrimSpace(posArgs[0])
	}
	if target == "" {
		return errors.New("usage: nektar box call <box> [--url https://seller] --input '{...}' [--max-sats 100]")
	}
	var hubs []string
	if strings.TrimSpace(*hubURL) != "" {
		hubs = []string{strings.TrimSpace(*hubURL)}
	}
	info, ok := detectDaemon(*dataDirFlag, *netFlag)
	if !ok {
		return errors.New("nektar daemon is not running; start 'nektar up' first")
	}
	out, err := callLiveTool(info, "callBox", server.CallSkillToolInput{
		SellerURL:  *sellerURL,
		Box:        target,
		Version:    *version,
		CommitHash: *commitHash,
		Input:      server.FlexJSONInput(*input),
		MaxSats:    *maxSats,
		HubHosts:   hubs,
	})
	if err != nil {
		return err
	}
	return printJSON(out)
}

func cmdSkillPack(args []string) error {
	fs := flag.NewFlagSet("box pack", flag.ContinueOnError)
	wasmPath := fs.String("wasm", "", "path to compiled .wasm binary")
	name := fs.String("name", "", "box name")
	version := fs.String("version", "1.0.0", "box version")
	memFlag := fs.String("memory", "", "target Memory name (default: skills)")
	shard := fs.String("shard", "", "legacy alias for --memory")
	tier := fs.Int("tier", 0, "capability tier (0=pure deterministic, 1=Cedar hostcalls)")
	exportPath := fs.String("export", "", "optional .nkt Capsule output path")
	publicFlag := fs.Bool("public", true, "store plaintext blobs for portable .nkt Capsules")
	netFlag := fs.String("network", "", "network override")
	dataDirFlag := fs.String("data-dir", "", "data directory override")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if strings.TrimSpace(*wasmPath) == "" || strings.TrimSpace(*name) == "" {
		return errors.New("usage: nektar box pack --wasm <file.wasm> --name <box> [--memory boxes] [--export out.nkt]")
	}
	targetMem := resolveMemoryFlag(*memFlag, *shard, "skills")
	wasmBytes, err := os.ReadFile(*wasmPath)
	if err != nil {
		return err
	}
	rt, err := openRuntime(context.Background(), *netFlag, *dataDirFlag, "")
	if err != nil {
		return err
	}
	defer rt.closeFn()

	res, err := rt.mem.PackSkill(context.Background(), memory.PackSkillInput{
		Shard:     targetMem,
		Name:      *name,
		Version:   *version,
		Tier:      *tier,
		WasmBytes: wasmBytes,
		Public:    *publicFlag,
	})
	if err != nil {
		return err
	}
	if strings.TrimSpace(*exportPath) != "" {
		var buf bytes.Buffer
		if _, err := rt.mem.ExportCapsuleStream(context.Background(), &buf, targetMem, "main", "", nil); err != nil {
			return fmt.Errorf("export capsule: %w", err)
		}
		if err := os.WriteFile(*exportPath, buf.Bytes(), 0o600); err != nil {
			return err
		}
	}
	enc := json.NewEncoder(os.Stdout)
	enc.SetIndent("", "  ")
	return enc.Encode(res)
}

func cmdSkillList(args []string) error {
	fs := flag.NewFlagSet("box list", flag.ContinueOnError)
	memFlag := fs.String("memory", "", "optional Memory filter")
	shard := fs.String("shard", "", "legacy alias for --memory")
	netFlag := fs.String("network", "", "network override")
	dataDirFlag := fs.String("data-dir", "", "data directory override")
	if _, err := parseInterspersedFlags(fs, args); err != nil {
		return err
	}
	targetMem := resolveMemoryFlag(*memFlag, *shard, "")
	if info, ok := detectDaemon(*dataDirFlag, *netFlag); ok {
		out, err := callLiveTool(info, "listBoxes", map[string]any{
			"memory": targetMem,
			"shard":  targetMem,
		})
		if err != nil {
			return err
		}
		return printJSON(out)
	}
	rt, err := openRuntime(context.Background(), *netFlag, *dataDirFlag, "")
	if err != nil {
		return err
	}
	defer rt.closeFn()

	skills, err := rt.mem.ListSkills(context.Background(), resolveMemoryFlag(*memFlag, *shard, ""))
	if err != nil {
		return err
	}
	enc := json.NewEncoder(os.Stdout)
	enc.SetIndent("", "  ")
	return enc.Encode(skills)
}

func cmdSkillRun(args []string) error {
	fs := flag.NewFlagSet("box run", flag.ContinueOnError)
	memFlag := fs.String("memory", "", "Memory containing box (default: skills)")
	shard := fs.String("shard", "", "legacy alias for --memory")
	name := fs.String("name", "", "box name")
	capsulePath := fs.String("capsule", "", "optional .nkt Capsule file path")
	input := fs.String("input", "", "stdin payload string/JSON")
	repoRoot := fs.String("repo-root", ".", "jailed repo root for Tier-1 cap_fs_read")
	netFlag := fs.String("network", "", "network override")
	dataDirFlag := fs.String("data-dir", "", "data directory override")
	if err := fs.Parse(args); err != nil {
		return err
	}
	var capRaw []byte
	if strings.TrimSpace(*capsulePath) != "" {
		b, err := os.ReadFile(*capsulePath)
		if err != nil {
			return err
		}
		capRaw = b
	}
	rt, err := openRuntime(context.Background(), *netFlag, *dataDirFlag, "")
	if err != nil {
		return err
	}
	defer rt.closeFn()

	res, err := rt.mem.RunSkill(context.Background(), memory.RunSkillInput{
		Shard:      resolveMemoryFlag(*memFlag, *shard, "skills"),
		SkillName:  *name,
		CapsuleRaw: capRaw,
		Input:      []byte(*input),
		RepoRoot:   *repoRoot,
	})
	if err != nil {
		return err
	}
	enc := json.NewEncoder(os.Stdout)
	enc.SetIndent("", "  ")
	return enc.Encode(map[string]any{
		"output":       string(res.Output),
		"elapsedMs":    res.ElapsedMs,
		"receiptToken": res.ReceiptToken,
		"decisions":    len(res.DecisionReceipts),
	})
}

func resolveMemoryFlag(mem, shard, fallback string) string {
	if s := strings.TrimSpace(mem); s != "" {
		return s
	}
	if s := strings.TrimSpace(shard); s != "" {
		return s
	}
	return fallback
}

func loadSchemaFile(path string) (json.RawMessage, error) {
	path = strings.TrimSpace(path)
	if path == "" {
		return nil, nil
	}
	path = strings.TrimPrefix(path, "@")
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	raw = bytes.TrimSpace(raw)
	if err := sandbox.ValidateJSONSchemaDefinition(json.RawMessage(raw)); err != nil {
		return nil, err
	}
	return json.RawMessage(raw), nil
}
