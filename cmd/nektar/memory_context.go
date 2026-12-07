package main

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/kryptokrates/nektar/internal/memory"
	"github.com/kryptokrates/nektar/internal/memrepo"
)

type memoryHeadRef struct {
	Memory string `json:"memory"`
	Branch string `json:"branch"`
}

func resolveMemoryDataDir(dataDirFlag, netFlag string) string {
	if d := strings.TrimSpace(dataDirFlag); d != "" {
		return d
	}
	if d := strings.TrimSpace(os.Getenv("NEKTAR_DATA_DIR")); d != "" {
		return d
	}
	return defaultDataDirForNetwork(resolveEffectiveNetworkForDir(netFlag, dataDirFlag))
}

// resolveRepoDataDir is preserved for onboarding ratchet tests verifying network-scoped data dir resolution.
func resolveRepoDataDir(dataDirFlag, netFlag string) string {
	return resolveMemoryDataDir(dataDirFlag, netFlag)
}

func headFilePath(dataDir string) string {
	return filepath.Join(dataDir, "HEAD")
}

func readActiveHead(dataDir string) memoryHeadRef {
	ref := memoryHeadRef{Memory: "default", Branch: memrepo.DefaultBranch}
	raw, err := os.ReadFile(headFilePath(dataDir))
	if err != nil {
		return ref
	}
	var parsed memoryHeadRef
	if json.Unmarshal(raw, &parsed) == nil {
		if m := strings.TrimSpace(parsed.Memory); m != "" {
			ref.Memory = m
		}
		if b := strings.TrimSpace(parsed.Branch); b != "" {
			ref.Branch = b
		}
	}
	return ref
}

func writeActiveHead(dataDir, memName, branch string) error {
	if strings.TrimSpace(memName) == "" {
		memName = "default"
	}
	if strings.TrimSpace(branch) == "" {
		branch = memrepo.DefaultBranch
	}
	if err := os.MkdirAll(dataDir, 0o750); err != nil {
		return err
	}
	raw, err := json.MarshalIndent(memoryHeadRef{Memory: memName, Branch: branch}, "", "  ")
	if err != nil {
		return err
	}
	return os.WriteFile(headFilePath(dataDir), append(raw, '\n'), 0o600)
}

func resolveActiveMemory(dataDir, explicitMem string) string {
	if m := strings.TrimSpace(explicitMem); m != "" {
		return m
	}
	if m := strings.TrimSpace(os.Getenv("NEKTAR_MEMORY")); m != "" {
		return m
	}
	return readActiveHead(dataDir).Memory
}

func resolveActiveBranch(dataDir, explicitBranch string) string {
	if b := strings.TrimSpace(explicitBranch); b != "" {
		return b
	}
	if b := strings.TrimSpace(os.Getenv("NEKTAR_BRANCH")); b != "" {
		return b
	}
	return readActiveHead(dataDir).Branch
}

// parseMemoryArgs reorders flags before positional arguments so callers can pass flags anywhere, just like git.
func parseMemoryArgs(fs *flag.FlagSet, args []string) ([]string, error) {
	var flagArgs, posArgs []string
	for i := 0; i < len(args); i++ {
		a := args[i]
		if a == "--" {
			posArgs = append(posArgs, args[i+1:]...)
			break
		}
		if strings.HasPrefix(a, "-") && len(a) > 1 {
			flagArgs = append(flagArgs, a)
			if flagTakesValue(fs, a) && i+1 < len(args) {
				i++
				flagArgs = append(flagArgs, args[i])
			}
			continue
		}
		posArgs = append(posArgs, a)
	}
	if err := fs.Parse(flagArgs); err != nil {
		return nil, err
	}
	posArgs = append(posArgs, fs.Args()...)
	return posArgs, nil
}

func flagTakesValue(fs *flag.FlagSet, arg string) bool {
	raw := strings.TrimLeft(arg, "-")
	if raw == "h" || raw == "help" || strings.ContainsRune(raw, '=') {
		return false
	}
	f := fs.Lookup(raw)
	if f == nil {
		return true
	}
	if bf, ok := f.Value.(interface{ IsBoolFlag() bool }); ok && bf.IsBoolFlag() {
		return false
	}
	return true
}

func openMemoryNode(ctx context.Context, netName, dataDir string) (*memory.Service, func(), error) {
	rt, err := openRuntime(ctx, netName, dataDir, DefaultLocalPort)
	if err != nil {
		return nil, nil, err
	}
	return rt.mem, rt.closeFn, nil
}

func shortHashStr(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n] + "…"
}

// cmdSwitch implements `nektar switch <memory> [branch] [-c] [-from ref]` or `nektar switch -c <branch>` (Git-like HEAD context switcher).
func cmdSwitch(args []string) error {
	fs := flag.NewFlagSet("switch", flag.ExitOnError)
	createBr := fs.Bool("c", false, "create the target branch if it does not exist")
	fromRef := fs.String("from", "", "base ref when creating a branch with -c (defaults to active branch head)")
	dataDir := fs.String("data-dir", "", "data directory override")
	netName := fs.String("network", "", "network override (testnet|main|memory)")
	jsonOut := fs.Bool("json", false, "output JSON")
	pos, err := parseMemoryArgs(fs, args)
	if err != nil {
		return err
	}
	dir := resolveMemoryDataDir(*dataDir, *netName)
	cur := readActiveHead(dir)
	if len(pos) == 0 {
		if *jsonOut {
			return printJSON(cur)
		}
		fmt.Printf("On memory %q (branch %s)\n", cur.Memory, cur.Branch)
		return nil
	}

	var memName, branch string
	if *createBr && len(pos) == 1 {
		// Standard `git switch -c <branch>` ergonomics: create & switch to branch on the active HEAD memory.
		memName = cur.Memory
		normBr, bErr := memrepo.NormalizeBranch(pos[0])
		if bErr != nil {
			return bErr
		}
		branch = normBr
	} else {
		memName = strings.TrimSpace(pos[0])
		if err := memory.ValidateShardName(memName, false); err != nil {
			return err
		}
		branch = memrepo.DefaultBranch
		if len(pos) >= 2 && strings.TrimSpace(pos[1]) != "" {
			normBr, bErr := memrepo.NormalizeBranch(pos[1])
			if bErr != nil {
				return bErr
			}
			branch = normBr
		}
	}

	if *createBr && branch != memrepo.DefaultBranch {
		baseRef := strings.TrimSpace(*fromRef)
		if baseRef == "" && memName == cur.Memory && cur.Branch != "" && cur.Branch != memrepo.DefaultBranch {
			baseRef = cur.Branch
		}
		if err := createSwitchBranch(dir, *dataDir, *netName, memName, branch, baseRef); err != nil {
			return err
		}
	}
	if err := writeActiveHead(dir, memName, branch); err != nil {
		return err
	}
	if *jsonOut {
		return printJSON(memoryHeadRef{Memory: memName, Branch: branch})
	}
	fmt.Printf("Switched to memory %q (branch %s)\n", memName, branch)
	return nil
}

func createSwitchBranch(dir, rawDataDir, netName, memName, branch, fromRef string) error {
	if info, ok := detectDaemon(rawDataDir, netName); ok {
		_, err := callLiveTool(info, "memory", map[string]any{
			"action": "branch",
			"memory": memName,
			"branch": branch,
			"from":   fromRef,
		})
		return err
	}
	ctx := context.Background()
	mem, cleanup, err := openMemoryNode(ctx, netName, dir)
	if err != nil {
		return err
	}
	defer cleanup()
	_, err = mem.CreateBranch(ctx, memName, branch, fromRef)
	return err
}
