package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/kryptokrates/nektar/internal/memory"
	"github.com/kryptokrates/nektar/internal/memrepo"
	"github.com/kryptokrates/nektar/internal/server"
)

func resolveMemAndRequiredArg(dir, explicitMem string, pos []string, usage string) (memName, arg string, err error) {
	if explicitMem != "" {
		if len(pos) == 0 {
			return "", "", errors.New(usage)
		}
		return explicitMem, pos[0], nil
	}
	switch len(pos) {
	case 0:
		return "", "", errors.New(usage)
	case 1:
		return resolveActiveMemory(dir, ""), pos[0], nil
	default:
		return pos[0], pos[1], nil
	}
}

func cmdBlame(args []string) error {
	fs := flag.NewFlagSet("blame", flag.ExitOnError)
	memFlag := fs.String("memory", "", "target memory (defaults to active HEAD memory)")
	branch := fs.String("branch", "", "branch name")
	atRef := fs.String("at", "", "commit/tag ref (e.g. anchor/0)")
	dataDir := fs.String("data-dir", "", "data directory override")
	netName := fs.String("network", "", "network override")
	jsonOut := fs.Bool("json", false, "output raw JSON")
	pos, err := parseMemoryArgs(fs, args)
	if err != nil {
		return err
	}
	dir := resolveMemoryDataDir(*dataDir, *netName)
	targetMem, relPath, err := resolveMemAndRequiredArg(dir, *memFlag, pos, "usage: nektar blame [memory] <path> [-at ref]")
	if err != nil {
		return err
	}

	if info, ok := detectDaemon(*dataDir, *netName); ok {
		out, err := callLiveTool(info, "memory", map[string]any{
			"action": "blame", "memory": targetMem, "branch": *branch, "commit": *atRef, "path": relPath,
		})
		if err != nil {
			return err
		}
		if *jsonOut {
			return printJSON(out)
		}
		return renderLiveBlame(out)
	}
	ctx := context.Background()
	mem, cleanup, err := openMemoryNode(ctx, *netName, dir)
	if err != nil {
		return err
	}
	defer cleanup()

	lines, err := mem.RepoBlame(ctx, targetMem, *branch, *atRef, relPath)
	if err != nil {
		return err
	}
	if *jsonOut {
		return printJSON(lines)
	}
	renderBlameLines(lines)
	return nil
}

func renderLiveBlame(out any) error {
	b, _ := json.Marshal(out)
	var wrapped struct {
		Lines []memrepo.BlameLine `json:"lines"`
	}
	if json.Unmarshal(b, &wrapped) != nil {
		return printJSON(out)
	}
	renderBlameLines(wrapped.Lines)
	return nil
}

func renderBlameLines(lines []memrepo.BlameLine) {
	for _, ln := range lines {
		anc := "local"
		if ln.AnchorTxID != "" {
			anc = fmt.Sprintf("anchor/%d", ln.AnchorN)
		}
		model := ln.ModelID
		if model == "" {
			model = "agent"
		}
		fmt.Printf("%s (%-14s %-9s) %4d | %s\n", shortHashStr(ln.CommitHash, 10), model, anc, ln.LineNo, ln.Text)
	}
}

func cmdTree(args []string) error {
	fs := flag.NewFlagSet("tree", flag.ExitOnError)
	memFlag := fs.String("memory", "", "target memory (defaults to active HEAD memory)")
	branch := fs.String("branch", "", "branch name")
	atRef := fs.String("at", "", "commit/tag ref (e.g. anchor/0)")
	commitAlias := fs.String("commit", "", "alias for -at")
	dataDir := fs.String("data-dir", "", "data directory override")
	netName := fs.String("network", "", "network override")
	jsonOut := fs.Bool("json", false, "output raw JSON")
	pos, err := parseMemoryArgs(fs, args)
	if err != nil {
		return err
	}
	if *atRef == "" {
		*atRef = *commitAlias
	}
	dir := resolveMemoryDataDir(*dataDir, *netName)
	targetMem := *memFlag
	if targetMem == "" && len(pos) > 0 {
		targetMem = pos[0]
	}
	targetMem = resolveActiveMemory(dir, targetMem)
	br := resolveActiveBranch(dir, *branch)

	if info, ok := detectDaemon(*dataDir, *netName); ok {
		return printLiveMemoryTree(info, targetMem, br, *atRef, *jsonOut)
	}
	ctx := context.Background()
	mem, cleanup, err := openMemoryNode(ctx, *netName, dir)
	if err != nil {
		return err
	}
	defer cleanup()

	c, tr, _, err := mem.RepoTree(ctx, targetMem, br, *atRef)
	if err != nil {
		return err
	}
	if *jsonOut {
		return printJSON(map[string]any{"memory": targetMem, "commit": c, "tree": tr})
	}
	renderTreeEntries(tr)
	return nil
}

func printLiveMemoryTree(info *server.DaemonInfo, memName, branch, commit string, jsonOut bool) error {
	out, err := callLiveTool(info, "memory", map[string]any{
		"action": "tree", "memory": memName, "branch": branch, "commit": commit,
	})
	if err != nil {
		return err
	}
	if jsonOut {
		return printJSON(out)
	}
	b, _ := json.Marshal(out)
	var wrapped struct {
		Tree *memrepo.TreeObject `json:"tree"`
	}
	if json.Unmarshal(b, &wrapped) != nil || wrapped.Tree == nil {
		return printJSON(out)
	}
	renderTreeEntries(wrapped.Tree)
	return nil
}

func renderTreeEntries(tr *memrepo.TreeObject) {
	if tr == nil || len(tr.Entries) == 0 {
		fmt.Println("(empty tree)")
		return
	}
	for _, e := range tr.Entries {
		enc := "public"
		if e.Encrypted {
			enc = "encrypted"
		}
		ref := ""
		if e.ChirpURL != "" {
			ref = "  " + e.ChirpURL
		}
		fmt.Printf("%s %-9s %-36s %-20s %7dB%s\n", e.Mode, enc, e.Path, e.MediaType, e.Size, ref)
	}
}

func cmdRm(args []string) error {
	fs := flag.NewFlagSet("rm", flag.ExitOnError)
	memFlag := fs.String("memory", "", "target memory (defaults to active HEAD memory)")
	branch := fs.String("branch", "", "branch name")
	msg := fs.String("m", "", "commit message")
	anchor := fs.Bool("anchor", false, "anchor immediately on BSV")
	dataDir := fs.String("data-dir", "", "data directory override")
	netName := fs.String("network", "", "network override")
	pos, err := parseMemoryArgs(fs, args)
	if err != nil {
		return err
	}
	dir := resolveMemoryDataDir(*dataDir, *netName)
	targetMem, relPath, err := resolveMemAndRequiredArg(dir, *memFlag, pos, "usage: nektar rm [memory] <path> [-m msg] [-branch main]")
	if err != nil {
		return err
	}
	br := resolveActiveBranch(dir, *branch)

	if info, ok := detectDaemon(*dataDir, *netName); ok {
		out, err := callLiveTool(info, "memory", map[string]any{
			"action": "rm", "memory": targetMem, "branch": br, "path": relPath, "message": *msg, "autoAnchor": *anchor,
		})
		if err != nil {
			return err
		}
		return printJSON(out)
	}
	ctx := context.Background()
	mem, cleanup, err := openMemoryNode(ctx, *netName, dir)
	if err != nil {
		return err
	}
	defer cleanup()
	c, err := mem.DeleteFile(ctx, targetMem, br, relPath, *msg, *anchor, nil)
	if err != nil {
		return err
	}
	return printJSON(c)
}

func cmdBranch(args []string) error {
	fs := flag.NewFlagSet("branch", flag.ExitOnError)
	memFlag := fs.String("memory", "", "target memory (defaults to active HEAD memory)")
	from := fs.String("from", "", "source branch or commit (defaults to active branch head)")
	dataDir := fs.String("data-dir", "", "data directory override")
	netName := fs.String("network", "", "network override")
	jsonOut := fs.Bool("json", false, "output raw JSON")
	pos, err := parseMemoryArgs(fs, args)
	if err != nil {
		return err
	}
	dir := resolveMemoryDataDir(*dataDir, *netName)
	active := readActiveHead(dir)

	// `nektar branch` (0 args) -> list branches of active memory; `nektar branch <new-branch>` or `nektar branch <memory> <new-branch>` -> create.
	var targetMem, newBr string
	switch {
	case *memFlag != "":
		targetMem = *memFlag
		if len(pos) > 0 {
			newBr = pos[0]
		}
	case len(pos) == 0:
		targetMem = active.Memory
	case len(pos) == 1:
		targetMem = active.Memory
		newBr = pos[0]
	default:
		targetMem, newBr = pos[0], pos[1]
	}

	if newBr == "" {
		return listMemoryBranches(dir, *dataDir, *netName, targetMem, active.Branch, *jsonOut)
	}
	baseRef := strings.TrimSpace(*from)
	if baseRef == "" && targetMem == active.Memory && active.Branch != "" && active.Branch != memrepo.DefaultBranch {
		baseRef = active.Branch
	}
	if info, ok := detectDaemon(*dataDir, *netName); ok {
		out, err := callLiveTool(info, "memory", map[string]any{
			"action": "branch", "memory": targetMem, "branch": newBr, "from": baseRef,
		})
		if err != nil {
			return err
		}
		return printJSON(out)
	}
	ctx := context.Background()
	mem, cleanup, err := openMemoryNode(ctx, *netName, dir)
	if err != nil {
		return err
	}
	defer cleanup()
	br, err := mem.CreateBranch(ctx, targetMem, newBr, baseRef)
	if err != nil {
		return err
	}
	return printJSON(br)
}

func listMemoryBranches(dir, rawDataDir, netName, targetMem, activeBr string, jsonOut bool) error {
	ctx := context.Background()
	if info, ok := detectDaemon(rawDataDir, netName); ok {
		out, err := callLiveAPI(info, http.MethodGet, "/v1/memories/"+url.PathEscape(targetMem), nil)
		if err != nil {
			return err
		}
		if jsonOut {
			return printJSON(out)
		}
		b, _ := json.Marshal(out)
		var wrapped struct {
			Summary memory.RepoSummary `json:"summary"`
		}
		if json.Unmarshal(b, &wrapped) == nil {
			for _, br := range wrapped.Summary.Branches {
				mark := " "
				if br == activeBr {
					mark = "*"
				}
				fmt.Printf("%s %s\n", mark, br)
			}
			return nil
		}
		return printJSON(out)
	}
	mem, cleanup, err := openMemoryNode(ctx, netName, dir)
	if err != nil {
		return err
	}
	defer cleanup()
	sum, err := mem.GetRepoSummary(ctx, targetMem)
	if err != nil {
		return err
	}
	if jsonOut {
		return printJSON(sum.Branches)
	}
	for _, br := range sum.Branches {
		mark := " "
		if br == activeBr {
			mark = "*"
		}
		fmt.Printf("%s %s\n", mark, br)
	}
	return nil
}

func cmdMerge(args []string) error {
	fs := flag.NewFlagSet("merge", flag.ExitOnError)
	memFlag := fs.String("memory", "", "target memory (defaults to active HEAD memory)")
	into := fs.String("into", "", "target branch (defaults to active HEAD branch)")
	strategy := fs.String("strategy", "", "conflict strategy: ours | theirs")
	msg := fs.String("m", "", "merge commit message")
	anchor := fs.Bool("anchor", false, "anchor merge commit immediately on BSV")
	dataDir := fs.String("data-dir", "", "data directory override")
	netName := fs.String("network", "", "network override")
	pos, err := parseMemoryArgs(fs, args)
	if err != nil {
		return err
	}
	dir := resolveMemoryDataDir(*dataDir, *netName)
	targetMem, srcBr, err := resolveMemAndRequiredArg(dir, *memFlag, pos, "usage: nektar merge [memory] <source-branch> [-into main] [-strategy ours|theirs] [-m msg]")
	if err != nil {
		return err
	}
	dstBr := resolveActiveBranch(dir, *into)

	if info, ok := detectDaemon(*dataDir, *netName); ok {
		out, err := callLiveTool(info, "memory", map[string]any{
			"action": "merge", "memory": targetMem, "sourceBranch": srcBr,
			"targetBranch": dstBr, "strategy": *strategy, "message": *msg, "autoAnchor": *anchor,
		})
		if err != nil {
			return err
		}
		_ = printJSON(out)
		if m, ok := out.(map[string]any); ok {
			if conflict, _ := m["conflict"].(bool); conflict {
				errMsg, _ := m["error"].(string)
				if errMsg == "" {
					errMsg = memory.ErrMergeConflict.Error()
				}
				return errors.New(errMsg)
			}
		}
		return nil
	}
	ctx := context.Background()
	mem, cleanup, err := openMemoryNode(ctx, *netName, dir)
	if err != nil {
		return err
	}
	defer cleanup()
	res, err := mem.MergeBranchWithOptions(ctx, memory.MergeBranchInput{
		Repo:         targetMem,
		SourceBranch: srcBr,
		TargetBranch: dstBr,
		Strategy:     *strategy,
		Message:      *msg,
		AutoAnchor:   *anchor,
	})
	if err != nil {
		if errors.Is(err, memory.ErrMergeConflict) && res != nil {
			_ = printJSON(map[string]any{
				"ok":             false,
				"conflict":       true,
				"error":          err.Error(),
				"baseCommitHash": res.BaseCommitHash,
				"conflicts":      res.Conflicts,
			})
		}
		return err
	}
	return printJSON(res)
}

func cmdTag(args []string) error {
	fs := flag.NewFlagSet("tag", flag.ExitOnError)
	memFlag := fs.String("memory", "", "target memory (defaults to active HEAD memory)")
	atRef := fs.String("at", "", "commit/branch ref (defaults to active branch head)")
	msg := fs.String("m", "", "tag annotation message")
	dataDir := fs.String("data-dir", "", "data directory override")
	netName := fs.String("network", "", "network override")
	jsonOut := fs.Bool("json", false, "output raw JSON")
	pos, err := parseMemoryArgs(fs, args)
	if err != nil {
		return err
	}
	dir := resolveMemoryDataDir(*dataDir, *netName)
	var targetMem, tagName string
	switch {
	case *memFlag != "":
		targetMem = *memFlag
		if len(pos) > 0 {
			tagName = pos[0]
		}
	case len(pos) == 0:
		targetMem = resolveActiveMemory(dir, "")
	case len(pos) == 1:
		targetMem = resolveActiveMemory(dir, "")
		tagName = pos[0]
	default:
		targetMem, tagName = pos[0], pos[1]
	}

	active := readActiveHead(dir)
	refTarget := strings.TrimSpace(*atRef)
	if refTarget == "" && tagName != "" {
		if targetMem == active.Memory {
			refTarget = resolveActiveBranch(dir, "")
		} else {
			refTarget = memrepo.DefaultBranch
		}
	}

	if info, ok := detectDaemon(*dataDir, *netName); ok {
		out, err := callLiveTool(info, "memory", map[string]any{
			"action": "tag", "memory": targetMem, "tag": tagName, "commit": refTarget, "message": *msg,
		})
		if err != nil {
			return err
		}
		if tagName == "" && !*jsonOut {
			b, _ := json.Marshal(out)
			var wrapped struct {
				Tags []memrepo.TagRef `json:"tags"`
			}
			if json.Unmarshal(b, &wrapped) == nil {
				for _, tg := range wrapped.Tags {
					fmt.Printf("%-18s -> %s  %s\n", tg.Tag, shortHashStr(tg.CommitHash, 12), tg.Message)
				}
				return nil
			}
		}
		return printJSON(out)
	}
	ctx := context.Background()
	mem, cleanup, err := openMemoryNode(ctx, *netName, dir)
	if err != nil {
		return err
	}
	defer cleanup()

	if tagName == "" {
		tags, tErr := mem.ListTags(targetMem)
		if tErr != nil {
			return tErr
		}
		if *jsonOut {
			return printJSON(tags)
		}
		for _, tg := range tags {
			fmt.Printf("%-18s -> %s  %s\n", tg.Tag, shortHashStr(tg.CommitHash, 12), tg.Message)
		}
		return nil
	}
	ref, err := mem.CreateTag(ctx, targetMem, tagName, refTarget, *msg)
	if err != nil {
		return err
	}
	return printJSON(ref)
}

func cmdRevert(args []string) error {
	fs := flag.NewFlagSet("revert", flag.ExitOnError)
	memFlag := fs.String("memory", "", "target memory (defaults to active HEAD memory)")
	branch := fs.String("branch", "", "target branch")
	anchor := fs.Bool("anchor", false, "anchor immediately on BSV")
	dataDir := fs.String("data-dir", "", "data directory override")
	netName := fs.String("network", "", "network override")
	pos, err := parseMemoryArgs(fs, args)
	if err != nil {
		return err
	}
	dir := resolveMemoryDataDir(*dataDir, *netName)
	targetMem, commitRef, err := resolveMemAndRequiredArg(dir, *memFlag, pos, "usage: nektar revert [memory] <commit-or-tag>")
	if err != nil {
		return err
	}
	br := resolveActiveBranch(dir, *branch)

	if info, ok := detectDaemon(*dataDir, *netName); ok {
		out, err := callLiveTool(info, "memory", map[string]any{
			"action": "revert", "memory": targetMem, "branch": br, "commit": commitRef, "autoAnchor": *anchor,
		})
		if err != nil {
			return err
		}
		return printJSON(out)
	}
	ctx := context.Background()
	mem, cleanup, err := openMemoryNode(ctx, *netName, dir)
	if err != nil {
		return err
	}
	defer cleanup()
	c, err := mem.RevertCommit(ctx, targetMem, br, commitRef, *anchor, nil)
	if err != nil {
		return err
	}
	return printJSON(c)
}

func cmdCherryPick(args []string) error {
	fs := flag.NewFlagSet("cherry-pick", flag.ExitOnError)
	memFlag := fs.String("memory", "", "target memory (defaults to active HEAD memory)")
	into := fs.String("into", "", "target branch (defaults to active HEAD branch)")
	anchor := fs.Bool("anchor", false, "anchor immediately on BSV")
	dataDir := fs.String("data-dir", "", "data directory override")
	netName := fs.String("network", "", "network override")
	pos, err := parseMemoryArgs(fs, args)
	if err != nil {
		return err
	}
	dir := resolveMemoryDataDir(*dataDir, *netName)
	targetMem, commitRef, err := resolveMemAndRequiredArg(dir, *memFlag, pos, "usage: nektar cherry-pick [memory] <commit-or-tag> [-into branch]")
	if err != nil {
		return err
	}
	dstBr := resolveActiveBranch(dir, *into)

	if info, ok := detectDaemon(*dataDir, *netName); ok {
		out, err := callLiveTool(info, "memory", map[string]any{
			"action": "cherryPick", "memory": targetMem, "targetBranch": dstBr, "commit": commitRef, "autoAnchor": *anchor,
		})
		if err != nil {
			return err
		}
		return printJSON(out)
	}
	ctx := context.Background()
	mem, cleanup, err := openMemoryNode(ctx, *netName, dir)
	if err != nil {
		return err
	}
	defer cleanup()
	res, err := mem.CherryPickCommit(ctx, targetMem, dstBr, commitRef, *anchor, nil)
	if err != nil {
		return err
	}
	return printJSON(res)
}

func cmdBisect(args []string) error {
	fs := flag.NewFlagSet("bisect", flag.ExitOnError)
	memFlag := fs.String("memory", "", "target memory (defaults to active HEAD memory)")
	goodRef := fs.String("good", "", "optional known-good commit/tag (e.g. anchor/0)")
	badRef := fs.String("bad", "", "bad commit/branch/tag (defaults to active branch)")
	query := fs.String("query", "", "claim/substring to pinpoint in commit history")
	dataDir := fs.String("data-dir", "", "data directory override")
	netName := fs.String("network", "", "network override")
	pos, err := parseMemoryArgs(fs, args)
	if err != nil {
		return err
	}
	if strings.TrimSpace(*query) == "" {
		return errors.New("usage: nektar bisect [memory] -query \"...\" [-good anchor/0] [-bad main]")
	}
	dir := resolveMemoryDataDir(*dataDir, *netName)
	targetMem := *memFlag
	if targetMem == "" && len(pos) > 0 {
		targetMem = pos[0]
	}
	targetMem = resolveActiveMemory(dir, targetMem)
	bad := resolveActiveBranch(dir, *badRef)

	if info, ok := detectDaemon(*dataDir, *netName); ok {
		out, err := callLiveTool(info, "memory", map[string]any{
			"action": "bisect", "memory": targetMem, "goodRef": *goodRef, "badRef": bad, "query": *query,
		})
		if err != nil {
			return err
		}
		return printJSON(out)
	}
	ctx := context.Background()
	mem, cleanup, err := openMemoryNode(ctx, *netName, dir)
	if err != nil {
		return err
	}
	defer cleanup()
	res, err := mem.RepoBisect(ctx, memory.RepoBisectInput{
		Repo:    targetMem,
		GoodRef: strings.TrimSpace(*goodRef),
		BadRef:  bad,
		Query:   strings.TrimSpace(*query),
	})
	if err != nil {
		return err
	}
	return printJSON(res)
}

func cmdCheckout(args []string) error {
	fs := flag.NewFlagSet("checkout", flag.ExitOnError)
	memFlag := fs.String("memory", "", "target memory (defaults to active HEAD memory)")
	branch := fs.String("branch", "", "branch name")
	dirFlag := fs.String("dir", "", "destination directory (default <dataDir>/workspaces/<memory>)")
	dataDir := fs.String("data-dir", "", "data directory override")
	netName := fs.String("network", "", "network override")
	pos, err := parseMemoryArgs(fs, args)
	if err != nil {
		return err
	}
	resolvedDataDir := resolveMemoryDataDir(*dataDir, *netName)
	targetMem := *memFlag
	if targetMem == "" && len(pos) > 0 {
		targetMem = pos[0]
	}
	targetMem = resolveActiveMemory(resolvedDataDir, targetMem)
	br := resolveActiveBranch(resolvedDataDir, *branch)

	customDir := strings.TrimSpace(*dirFlag)
	dest := customDir
	if dest == "" {
		dest = filepath.Join(resolvedDataDir, "workspaces", strings.ReplaceAll(targetMem, "/", "_"))
	}
	if info, ok := detectDaemon(*dataDir, *netName); ok {
		return checkoutLiveMemory(info, targetMem, br, customDir, dest)
	}
	ctx := context.Background()
	mem, cleanup, err := openMemoryNode(ctx, *netName, resolvedDataDir)
	if err != nil {
		return err
	}
	defer cleanup()
	res, err := mem.CheckoutGitWorkspace(ctx, targetMem, br, dest)
	if err != nil {
		return err
	}
	return printJSON(res)
}

func checkoutLiveMemory(info *server.DaemonInfo, memName, branch, customDir, dest string) error {
	out, err := callLiveAPI(info, http.MethodPost, "/v1/memories/"+url.PathEscape(memName)+"/checkout", map[string]any{
		"branch": branch,
	})
	if err == nil {
		if customDir == "" {
			return printJSON(out)
		}
		// Copy the daemon-decrypted local `.git` checkout (preserving CLKA decryption & CHIRP blobs) into customDir.
		if m, ok := out.(map[string]any); ok {
			if srcDir, _ := m["dir"].(string); srcDir != "" {
				if st, sErr := os.Stat(srcDir); sErr == nil && st.IsDir() {
					if cpErr := mirrorDirTree(srcDir, dest); cpErr != nil {
						return cpErr
					}
					m["dir"] = dest
					return printJSON(m)
				}
			}
		}
	}
	if customDir == "" {
		return err
	}
	raw, dlErr := downloadLiveMemoryCapsule(info, memName, branch, "")
	if dlErr != nil {
		return dlErr
	}
	capObj, dErr := memrepo.DecodeCapsule(raw)
	if dErr != nil {
		return dErr
	}
	res, eErr := memrepo.ExportGitWorkspace(dest, capObj, nil)
	if eErr != nil {
		return eErr
	}
	return printJSON(res)
}

func mirrorDirTree(srcDir, dstDir string) error {
	cleanSrc := filepath.Clean(srcDir)
	cleanDst := filepath.Clean(dstDir)
	if cleanSrc == cleanDst {
		return nil
	}
	if err := os.RemoveAll(cleanDst); err != nil {
		return err
	}
	return filepath.WalkDir(cleanSrc, func(p string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		rel, err := filepath.Rel(cleanSrc, p)
		if err != nil {
			return err
		}
		target := filepath.Join(cleanDst, rel)
		if d.IsDir() {
			return os.MkdirAll(target, 0o750)
		}
		raw, err := os.ReadFile(p)
		if err != nil {
			return err
		}
		if err := os.MkdirAll(filepath.Dir(target), 0o750); err != nil {
			return err
		}
		return os.WriteFile(target, raw, 0o640)
	})
}

func cmdExport(args []string) error {
	fs := flag.NewFlagSet("export", flag.ExitOnError)
	memFlag := fs.String("memory", "", "target memory (defaults to active HEAD memory)")
	branch := fs.String("branch", "", "branch name")
	since := fs.String("since", "", "export incremental delta after commit/tag (e.g. anchor/0)")
	outFile := fs.String("out", "", "optional .nkt file path")
	outShort := fs.String("o", "", "alias for -out")
	dataDir := fs.String("data-dir", "", "data directory override")
	netName := fs.String("network", "", "network override")
	pos, err := parseMemoryArgs(fs, args)
	if err != nil {
		return err
	}
	targetOut := strings.TrimSpace(*outFile)
	shortOut := strings.TrimSpace(*outShort)
	if targetOut != "" && shortOut != "" && targetOut != shortOut {
		return errors.New("export: -out and -o cannot both be set to different paths")
	}
	if targetOut == "" {
		targetOut = shortOut
	}
	dir := resolveMemoryDataDir(*dataDir, *netName)
	targetMem := *memFlag
	if targetMem == "" && len(pos) > 0 {
		targetMem = pos[0]
	}
	targetMem = resolveActiveMemory(dir, targetMem)
	br := resolveActiveBranch(dir, *branch)

	if info, ok := detectDaemon(*dataDir, *netName); ok {
		return exportLiveMemoryCapsule(info, targetMem, br, *since, targetOut)
	}
	ctx := context.Background()
	mem, cleanup, err := openMemoryNode(ctx, *netName, dir)
	if err != nil {
		return err
	}
	defer cleanup()

	res, _, raw, err := mem.ExportCapsule(ctx, targetMem, br, *since)
	if err != nil {
		return err
	}
	if targetOut != "" {
		if err := os.WriteFile(targetOut, raw, 0o600); err != nil { //nolint:gosec // G703: explicit CLI -o/-out output path chosen by the user
			return err
		}
	}
	return printJSON(res)
}

func exportLiveMemoryCapsule(info *server.DaemonInfo, memName, branch, since, outFile string) error {
	if strings.TrimSpace(outFile) != "" {
		raw, err := downloadLiveMemoryCapsule(info, memName, branch, since)
		if err != nil {
			return err
		}
		if err := os.WriteFile(outFile, raw, 0o640); err != nil {
			return err
		}
		return printJSON(map[string]any{"ok": true, "memory": memName, "branch": branch, "out": outFile, "bytes": len(raw)})
	}
	out, err := callLiveTool(info, "memory", map[string]any{
		"action": "export", "memory": memName, "branch": branch, "since": since,
	})
	if err != nil {
		return err
	}
	return printJSON(out)
}

func downloadLiveMemoryCapsule(info *server.DaemonInfo, memName, branch, since string) ([]byte, error) {
	q := url.Values{}
	if branch != "" {
		q.Set("branch", branch)
	}
	if since != "" {
		q.Set("since", since)
	}
	q.Set("download", "1")
	ep := strings.TrimRight(info.URL, "/") + "/v1/memories/" + url.PathEscape(memName) + "/capsule?" + q.Encode()
	req, err := http.NewRequestWithContext(context.Background(), http.MethodGet, ep, nil)
	if err != nil {
		return nil, err
	}
	tok := info.AuthToken
	if tok == "" {
		tok = info.Token
	}
	if opTok := strings.TrimSpace(os.Getenv("NEKTAR_OPERATOR_TOKEN")); opTok != "" {
		tok = opTok
	} else if rawOp, rErr := os.ReadFile(filepath.Join(info.DataDir, "operator-token")); rErr == nil {
		if s := strings.TrimSpace(string(rawOp)); s != "" {
			tok = s
		}
	}
	if tok != "" {
		req.Header.Set("Authorization", "Bearer "+tok)
	}
	resp, err := (&http.Client{Timeout: 30 * time.Second}).Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, 32<<20))
	if resp.StatusCode >= 300 {
		return nil, fmt.Errorf("daemon HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(raw)))
	}
	return raw, nil
}
