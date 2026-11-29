package main

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"strings"

	"github.com/kryptokrates/nektar/internal/memory"
	"github.com/kryptokrates/nektar/internal/memrepo"
	"github.com/kryptokrates/nektar/internal/server"
)

func cmdMemories(args []string) error {
	fs := flag.NewFlagSet("memories", flag.ExitOnError)
	dataDir := fs.String("data-dir", "", "data directory override")
	netName := fs.String("network", "", "network override (testnet|main|memory)")
	jsonOut := fs.Bool("json", false, "output raw JSON")
	if _, err := parseMemoryArgs(fs, args); err != nil {
		return err
	}
	dir := resolveMemoryDataDir(*dataDir, *netName)
	active := readActiveHead(dir)

	if info, ok := detectDaemon(*dataDir, *netName); ok {
		out, err := callLiveTool(info, "memory", map[string]any{"action": "list"})
		if err != nil {
			return err
		}
		if *jsonOut {
			return printJSON(out)
		}
		return renderLiveMemoriesList(out, active)
	}

	ctx := context.Background()
	mem, cleanup, err := openMemoryNode(ctx, *netName, dir)
	if err != nil {
		return err
	}
	defer cleanup()

	items, err := mem.ListRepos(ctx)
	if err != nil {
		return err
	}
	if *jsonOut {
		return printJSON(items)
	}
	renderMemorySummaries(items, active)
	return nil
}

func renderLiveMemoriesList(raw any, active memoryHeadRef) error {
	b, _ := json.Marshal(raw)
	var wrapped struct {
		Memories []memory.RepoSummary `json:"memories"`
		Repos    []memory.RepoSummary `json:"repos"`
	}
	if json.Unmarshal(b, &wrapped) != nil {
		return printJSON(raw)
	}
	list := wrapped.Memories
	if len(list) == 0 {
		list = wrapped.Repos
	}
	renderMemorySummaries(list, active)
	return nil
}

func renderMemorySummaries(items []memory.RepoSummary, active memoryHeadRef) {
	if len(items) == 0 {
		fmt.Println("No memories yet. Run `nektar commit -m \"init\" -text \"...\"` to create one.")
		return
	}
	for _, m := range items {
		mark := " "
		if m.Repo == active.Memory {
			mark = "*"
		}
		utxo := "unanchored"
		if m.HeadAnchorTxID != "" {
			utxo = fmt.Sprintf("anchor/%d (%s:0, %d/%d settled)", m.HeadAnchorN, shortHashStr(m.HeadAnchorTxID, 12), m.SettledAnchors, m.AnchorCount)
		}
		fmt.Printf("%s %-18s branches=%v  commits=%d  files=%d  %s\n",
			mark, m.Repo, m.Branches, m.CommitCount, m.FileCount, utxo)
	}
}

func cmdLog(args []string) error {
	fs := flag.NewFlagSet("log", flag.ExitOnError)
	memFlag := fs.String("memory", "", "target memory (defaults to active HEAD memory)")
	branch := fs.String("branch", "", "filter by branch")
	limit := fs.Int("n", 25, "max commits")
	limitAlias := fs.Int("limit", 0, "alias for -n")
	dataDir := fs.String("data-dir", "", "data directory override")
	netName := fs.String("network", "", "network override")
	jsonOut := fs.Bool("json", false, "output raw JSON")
	pos, err := parseMemoryArgs(fs, args)
	if err != nil {
		return err
	}
	if *limitAlias > 0 {
		*limit = *limitAlias
	}
	dir := resolveMemoryDataDir(*dataDir, *netName)
	targetMem := *memFlag
	if targetMem == "" && len(pos) > 0 {
		targetMem = pos[0]
	}
	targetMem = resolveActiveMemory(dir, targetMem)

	if info, ok := detectDaemon(*dataDir, *netName); ok {
		return printLiveMemoryLog(info, targetMem, *branch, *limit, *jsonOut)
	}
	ctx := context.Background()
	mem, cleanup, err := openMemoryNode(ctx, *netName, dir)
	if err != nil {
		return err
	}
	defer cleanup()

	commits, err := mem.RepoLog(ctx, targetMem, *branch, *limit)
	if err != nil {
		return err
	}
	if *jsonOut {
		return printJSON(commits)
	}
	renderCommitLog(commits)
	return nil
}

func printLiveMemoryLog(info *server.DaemonInfo, memName, branch string, limit int, jsonOut bool) error {
	out, err := callLiveTool(info, "memory", map[string]any{
		"action": "log",
		"memory": memName,
		"branch": branch,
		"limit":  limit,
	})
	if err != nil {
		return err
	}
	if jsonOut {
		return printJSON(out)
	}
	b, _ := json.Marshal(out)
	var wrapped struct {
		Commits []memrepo.CommitObject `json:"commits"`
	}
	if json.Unmarshal(b, &wrapped) != nil {
		return printJSON(out)
	}
	renderCommitLog(wrapped.Commits)
	return nil
}

func renderCommitLog(commits []memrepo.CommitObject) {
	for _, c := range commits {
		anchor := "unanchored"
		if c.AnchorTxID != "" {
			anchor = fmt.Sprintf("anchor/%d (%s:0)", c.AnchorN, shortHashStr(c.AnchorTxID, 12))
		}
		fmt.Printf("commit %s (%s) [%s]\n  MPE: %s  Parents: %d\n  %s\n\n",
			shortHashStr(c.CommitHash, 16), c.Branch, anchor, shortHashStr(c.MPERoot, 16), len(c.Parents), c.Message)
	}
}

func cmdShow(args []string) error {
	fs := flag.NewFlagSet("show", flag.ExitOnError)
	memFlag := fs.String("memory", "", "target memory (defaults to active HEAD memory)")
	dataDir := fs.String("data-dir", "", "data directory override")
	netName := fs.String("network", "", "network override")
	jsonOut := fs.Bool("json", false, "output raw JSON")
	pos, err := parseMemoryArgs(fs, args)
	if err != nil {
		return err
	}
	dir := resolveMemoryDataDir(*dataDir, *netName)
	activeMem := resolveActiveMemory(dir, *memFlag)
	defaultBr := resolveActiveBranch(dir, "")

	if info, ok := detectDaemon(*dataDir, *netName); ok {
		targetMem, ref := resolveMemAndRefFromPos(*memFlag, activeMem, defaultBr, pos, nil)
		out, cErr := callLiveTool(info, "memory", map[string]any{"action": "show", "memory": targetMem, "commit": ref})
		if cErr != nil {
			return cErr
		}
		return printJSON(out)
	}
	ctx := context.Background()
	mem, cleanup, err := openMemoryNode(ctx, *netName, dir)
	if err != nil {
		return err
	}
	defer cleanup()

	targetMem, ref := resolveMemAndRefFromPos(*memFlag, activeMem, defaultBr, pos, func(candidateRef string) bool {
		_, rErr := mem.ResolveCommitRef(ctx, activeMem, candidateRef)
		return rErr == nil
	})
	c, err := mem.ResolveCommitRef(ctx, targetMem, ref)
	if err != nil {
		return err
	}
	patch, err := mem.RepoDiffPatch(ctx, targetMem, "", c.CommitHash)
	if err != nil {
		return err
	}
	if *jsonOut {
		return printJSON(map[string]any{"memory": targetMem, "commit": c, "patch": patch})
	}
	renderCommitLog([]memrepo.CommitObject{c})
	renderUnifiedPatch(patch)
	return nil
}

func resolveMemAndRefFromPos(explicitMem, activeMem, defaultRef string, pos []string, isRefInActive func(string) bool) (memName, ref string) {
	if explicitMem != "" {
		if len(pos) > 0 {
			return explicitMem, pos[0]
		}
		return explicitMem, defaultRef
	}
	switch len(pos) {
	case 0:
		return activeMem, defaultRef
	case 1:
		arg := pos[0]
		if strings.Contains(arg, "..") || strings.HasPrefix(arg, "anchor/") || arg == "HEAD" || (isRefInActive != nil && isRefInActive(arg)) {
			return activeMem, arg
		}
		return arg, defaultRef
	default:
		return pos[0], pos[1]
	}
}

func resolveMemAndOptionalRef(dir, explicitMem string, pos []string) (memName, ref string) {
	if explicitMem != "" {
		if len(pos) > 0 {
			ref = pos[0]
		}
		return explicitMem, ref
	}
	switch len(pos) {
	case 0:
		return resolveActiveMemory(dir, ""), ""
	case 1:
		if strings.Contains(pos[0], "..") || strings.HasPrefix(pos[0], "anchor/") || pos[0] == "HEAD" {
			return resolveActiveMemory(dir, ""), pos[0]
		}
		return pos[0], ""
	default:
		return pos[0], pos[1]
	}
}

func splitDiffRange(spec string) (fromRef, toRef string, ok bool) {
	before, after, ok := strings.Cut(spec, "..")
	if !ok {
		return "", "", false
	}
	left := strings.TrimSpace(before)
	right := strings.TrimPrefix(strings.TrimSpace(after), ".")
	return left, right, true
}

func cmdDiff(args []string) error {
	fs := flag.NewFlagSet("diff", flag.ExitOnError)
	memFlag := fs.String("memory", "", "target memory (defaults to active HEAD memory)")
	fromC := fs.String("from", "", "base commit/branch/tag")
	toC := fs.String("to", "", "target commit/branch/tag")
	dataDir := fs.String("data-dir", "", "data directory override")
	netName := fs.String("network", "", "network override")
	jsonOut := fs.Bool("json", false, "output raw JSON")
	pos, err := parseMemoryArgs(fs, args)
	if err != nil {
		return err
	}
	dir := resolveMemoryDataDir(*dataDir, *netName)
	targetMem, rangeOrRef := resolveMemAndOptionalRef(dir, *memFlag, pos)
	if l, r, ok := splitDiffRange(rangeOrRef); ok {
		if *fromC == "" {
			*fromC = l
		}
		if *toC == "" {
			*toC = r
		}
	} else if rangeOrRef != "" && *toC == "" {
		*toC = rangeOrRef
	}

	if info, ok := detectDaemon(*dataDir, *netName); ok {
		out, err := callLiveTool(info, "memory", map[string]any{
			"action": "diff", "memory": targetMem, "from": *fromC, "to": *toC,
		})
		if err != nil {
			return err
		}
		if *jsonOut {
			return printJSON(out)
		}
		return renderLiveDiffPatch(out)
	}

	ctx := context.Background()
	mem, cleanup, err := openMemoryNode(ctx, *netName, dir)
	if err != nil {
		return err
	}
	defer cleanup()

	if *jsonOut {
		changes, cErr := mem.RepoDiff(ctx, targetMem, *fromC, *toC)
		if cErr != nil {
			return cErr
		}
		patch, _ := mem.RepoDiffPatch(ctx, targetMem, *fromC, *toC)
		return printJSON(map[string]any{"memory": targetMem, "from": *fromC, "to": *toC, "changes": changes, "patch": patch})
	}
	patch, err := mem.RepoDiffPatch(ctx, targetMem, *fromC, *toC)
	if err != nil {
		return err
	}
	renderUnifiedPatch(patch)
	return nil
}

func renderLiveDiffPatch(out any) error {
	b, _ := json.Marshal(out)
	var wrapped struct {
		Patch []memrepo.UnifiedFileDiff `json:"patch"`
	}
	if json.Unmarshal(b, &wrapped) != nil {
		return printJSON(out)
	}
	renderUnifiedPatch(wrapped.Patch)
	return nil
}

func renderUnifiedPatch(patch []memrepo.UnifiedFileDiff) {
	if len(patch) == 0 {
		fmt.Println("(no changes)")
		return
	}
	for _, fd := range patch {
		fmt.Printf("--- a/%s\n+++ b/%s  (%s: +%d -%d)\n", fd.Path, fd.Path, fd.Status, fd.Additions, fd.Deletions)
		for _, ln := range fd.Lines {
			fmt.Printf("%s%s\n", ln.Op, ln.Text)
		}
		fmt.Println()
	}
}
