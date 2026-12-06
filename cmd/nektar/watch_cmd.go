package main

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

func cmdWatch(args []string) error {
	fs := flag.NewFlagSet("watch", flag.ContinueOnError)
	jsonOut := fs.Bool("json", false, "output JSON")
	listOnly := fs.Bool("list", false, "list currently watched repositories")
	dataDir := fs.String("data-dir", "", "data directory override")
	if err := fs.Parse(args); err != nil {
		return err
	}

	ctx := context.Background()
	rt, err := openRuntime(ctx, "", *dataDir, DefaultLocalPort)
	if err != nil {
		return err
	}
	defer rt.closeFn()

	if *listOnly {
		repos, err := rt.mem.ListWatchedRepos()
		if err != nil {
			return err
		}
		if *jsonOut {
			enc := json.NewEncoder(os.Stdout)
			enc.SetIndent("", "  ")
			return enc.Encode(repos)
		}
		if len(repos) == 0 {
			fmt.Println("No watched repositories yet. Run `nektar mem watch .` inside a git repo.")
			return nil
		}
		for _, r := range repos {
			head := r.HeadCommit
			if len(head) > 12 {
				head = head[:12]
			}
			fmt.Printf("- %s -> memory=%s head=%s (%s)\n", r.RootPath, r.Shard, head, r.RepoID[:8])
		}
		return nil
	}

	target := "."
	if fs.NArg() > 0 && strings.TrimSpace(fs.Arg(0)) != "" {
		target = fs.Arg(0)
	}
	abs, err := filepath.Abs(target)
	if err != nil {
		return err
	}
	stats, err := rt.mem.WatchWorkspace(context.Background(), abs)
	if err != nil {
		return err
	}
	if *jsonOut {
		enc := json.NewEncoder(os.Stdout)
		enc.SetIndent("", "  ")
		return enc.Encode(stats)
	}
	fmt.Printf("Indexed & watching %s -> private memory %s (%d files, %d symbols, %d commits, %d secrets blocked, %dms)\n",
		stats.RootPath, stats.Shard, stats.FilesIndexed, stats.SymbolsIndexed, stats.CommitsIndexed, stats.SecretsBlocked, stats.ElapsedMs)
	return nil
}

func cmdUnwatch(args []string) error {
	fs := flag.NewFlagSet("unwatch", flag.ContinueOnError)
	dataDir := fs.String("data-dir", "", "data directory override")
	if err := fs.Parse(args); err != nil {
		return err
	}
	target := "."
	if fs.NArg() > 0 && strings.TrimSpace(fs.Arg(0)) != "" {
		target = fs.Arg(0)
	}
	ctx := context.Background()
	rt, err := openRuntime(ctx, "", *dataDir, DefaultLocalPort)
	if err != nil {
		return err
	}
	defer rt.closeFn()
	if err := rt.mem.UnwatchWorkspace(target); err != nil {
		return err
	}
	fmt.Printf("Unwatched %s\n", target)
	return nil
}
