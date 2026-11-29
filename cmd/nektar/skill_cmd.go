package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"os"
	"strings"

	"github.com/kryptokrates/nektar/internal/memory"
)

func cmdSkill(args []string) error {
	if len(args) == 0 {
		return errors.New("usage: nektar skill <pack|list|run> [flags]")
	}
	sub := strings.ToLower(strings.TrimSpace(args[0]))
	rest := args[1:]
	switch sub {
	case "pack":
		return cmdSkillPack(rest)
	case "list":
		return cmdSkillList(rest)
	case "run":
		return cmdSkillRun(rest)
	default:
		return fmt.Errorf("unknown skill subcommand %q (expected pack|list|run)", sub)
	}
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
