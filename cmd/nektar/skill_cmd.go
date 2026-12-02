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
	if len(args) == 0 {
		return errors.New("usage: nektar skill <publish|call|pack|list|run> [flags]")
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
	default:
		return fmt.Errorf("unknown skill subcommand %q (expected publish|call|pack|list|run)", sub)
	}
}

func cmdSkillPublish(args []string) error {
	fs := flag.NewFlagSet("skill publish", flag.ContinueOnError)
	wasmPath := fs.String("wasm", "", "path to compiled Tier-0 .wasm binary")
	demo := fs.Bool("demo", false, "publish built-in deterministic Tier-0 decision-box demo WASM")
	name := fs.String("name", "", "skill name (defaults to decision-box with --demo)")
	version := fs.String("version", "1.0.0", "skill version")
	desc := fs.String("desc", "", "skill description")
	shard := fs.String("shard", "skills", "target Memory Repo shard")
	price := fs.Uint64("price", 10, "Pay-Per-Call price in satoshis")
	zeroConfMax := fs.Uint64("zero-conf-max", 0, "optional 0-conf ceiling in sats before mined confirmation")
	textMode := fs.Bool("text", false, "use printable UTF-8 text schema instead of strict JSON object default")
	inRegex := fs.String("input-regex", "", "optional anchored Go-RE2 input pattern")
	outRegex := fs.String("output-regex", "", "optional anchored Go-RE2 output pattern")
	inSchemaFlag := fs.String("input-schema", "", "optional JSON Schema for input (inline JSON or @file.json)")
	outSchemaFlag := fs.String("output-schema", "", "optional JSON Schema for output (inline JSON or @file.json)")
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
		return errors.New("usage: nektar skill publish (--wasm <file.wasm> --name <skill> | --demo) --price <sats> [--mode hosted|tee-only|both] [--allow-measurement <96-hex>]")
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
	inSchema, err := loadInlineOrFileJSON(*inSchemaFlag)
	if err != nil {
		return fmt.Errorf("--input-schema: %w", err)
	}
	outSchema, err := loadInlineOrFileJSON(*outSchemaFlag)
	if err != nil {
		return fmt.Errorf("--output-schema: %w", err)
	}

	if info, ok := detectDaemon(*dataDirFlag, *netFlag); ok {
		out, err := callLiveTool(info, "publishSkill", server.PublishSkillToolInput{
			Shard:                  *shard,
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
		Shard:                  *shard,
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
	fs := flag.NewFlagSet("skill call", flag.ContinueOnError)
	sellerURL := fs.String("url", "", "seller or hub catalog base URL")
	skillName := fs.String("skill", "", "skill name")
	version := fs.String("version", "", "optional pinned skill version")
	commitHash := fs.String("commit", "", "optional pinned Git-DAG commitHash")
	input := fs.String("input", "{}", "JSON object (or UTF-8 text) stdin payload")
	maxSats := fs.Uint64("max-sats", 100, "maximum satoshis to pay for this call")
	hubURL := fs.String("hub", "", "optional explicit Overlay Hub URL for tm_bbox remittance")
	netFlag := fs.String("network", "", "network override")
	dataDirFlag := fs.String("data-dir", "", "data directory override")
	// Support positional `nektar skill call <skill-name> [flags]` ergonomics!
	var posSkill string
	if len(args) > 0 && !strings.HasPrefix(args[0], "-") {
		posSkill = args[0]
		args = args[1:]
	}
	if err := fs.Parse(args); err != nil {
		return err
	}
	if *skillName == "" && posSkill != "" {
		*skillName = posSkill
	}
	if strings.TrimSpace(*skillName) == "" {
		return errors.New("usage: nektar skill call <skill> [--url https://seller] --input '{...}' [--max-sats 20]")
	}
	var hubs []string
	if strings.TrimSpace(*hubURL) != "" {
		hubs = []string{strings.TrimSpace(*hubURL)}
	}
	info, ok := detectDaemon(*dataDirFlag, *netFlag)
	if !ok {
		return errors.New("nektar daemon is not running; start 'nektar up' inside your AMD SEV-SNP enclave first")
	}
	out, err := callLiveTool(info, "callSkill", server.CallSkillToolInput{
		SellerURL:  *sellerURL,
		Skill:      *skillName,
		Version:    *version,
		CommitHash: *commitHash,
		Input:      *input,
		MaxSats:    *maxSats,
		HubHosts:   hubs,
	})
	if err != nil {
		return err
	}
	return printJSON(out)
}

func cmdSkillPack(args []string) error {
	fs := flag.NewFlagSet("skill pack", flag.ContinueOnError)
	wasmPath := fs.String("wasm", "", "path to compiled .wasm binary")
	name := fs.String("name", "", "skill name")
	version := fs.String("version", "1.0.0", "skill version")
	shard := fs.String("shard", "skills", "target Memory Repo shard")
	tier := fs.Int("tier", 0, "capability tier (0=pure deterministic, 1=Cedar hostcalls)")
	exportPath := fs.String("export", "", "optional .nkt output path")
	publicFlag := fs.Bool("public", true, "store plaintext blobs for portable Active .nkt capsules")
	netFlag := fs.String("network", "", "network override")
	dataDirFlag := fs.String("data-dir", "", "data directory override")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if strings.TrimSpace(*wasmPath) == "" || strings.TrimSpace(*name) == "" {
		return errors.New("usage: nektar skill pack --wasm <file.wasm> --name <skill> [--shard skills] [--export out.nkt]")
	}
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
		Shard:     *shard,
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
		if _, err := rt.mem.ExportCapsuleStream(context.Background(), &buf, *shard, "main", "", nil); err != nil {
			return fmt.Errorf("export active capsule: %w", err)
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
	fs := flag.NewFlagSet("skill list", flag.ContinueOnError)
	shard := fs.String("shard", "", "optional shard filter")
	netFlag := fs.String("network", "", "network override")
	dataDirFlag := fs.String("data-dir", "", "data directory override")
	if err := fs.Parse(args); err != nil {
		return err
	}
	rt, err := openRuntime(context.Background(), *netFlag, *dataDirFlag, "")
	if err != nil {
		return err
	}
	defer rt.closeFn()

	skills, err := rt.mem.ListSkills(context.Background(), *shard)
	if err != nil {
		return err
	}
	enc := json.NewEncoder(os.Stdout)
	enc.SetIndent("", "  ")
	return enc.Encode(skills)
}

func cmdSkillRun(args []string) error {
	fs := flag.NewFlagSet("skill run", flag.ContinueOnError)
	shard := fs.String("shard", "skills", "shard containing skill")
	name := fs.String("name", "", "skill name")
	capsulePath := fs.String("capsule", "", "optional .nkt Active capsule file path")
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
		Shard:      *shard,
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

func loadInlineOrFileJSON(spec string) (json.RawMessage, error) {
	spec = strings.TrimSpace(spec)
	if spec == "" {
		return nil, nil
	}
	var raw []byte
	if path, isFile := strings.CutPrefix(spec, "@"); isFile {
		b, err := os.ReadFile(strings.TrimSpace(path))
		if err != nil {
			return nil, err
		}
		raw = b
	} else {
		raw = []byte(spec)
	}
	raw = bytes.TrimSpace(raw)
	if !json.Valid(raw) {
		return nil, errors.New("must be valid JSON")
	}
	return json.RawMessage(raw), nil
}
