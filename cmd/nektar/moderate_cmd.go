package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/kryptokrates/nektar/internal/chain"
	"github.com/kryptokrates/nektar/internal/core"
	"github.com/kryptokrates/nektar/internal/discovery"
	"github.com/kryptokrates/nektar/internal/policy"
)

func cmdModerate(args []string) error {
	if len(args) == 0 || isHelpArg(args[0]) {
		fmt.Println("usage: nektar hub moderate <block|tombstone|unblock|list> [flags]")
		return nil
	}
	sub := args[0]
	subArgs := args[1:]
	switch sub {
	case "block", "tombstone":
		return cmdModerateBlockOrTombstone(sub == "tombstone", subArgs)
	case "unblock":
		return cmdModerateUnblock(subArgs)
	case "list":
		return cmdModerateList(subArgs)
	default:
		return fmt.Errorf("unknown moderate subcommand %q (expected block, tombstone, unblock, or list)", sub)
	}
}

func resolveModerateDenyPath(explicitDeny, dataDir, netName string) string {
	if p := strings.TrimSpace(explicitDeny); p != "" {
		return p
	}
	if p := strings.TrimSpace(os.Getenv("NEKTAR_DENY_FILE")); p != "" {
		return p
	}
	dir := strings.TrimSpace(dataDir)
	if dir == "" {
		net := strings.TrimSpace(netName)
		if net == "" {
			net = envOr("NEKTAR_NETWORK", "testnet")
		}
		dir = defaultDataDirForNetwork(net)
	}
	return filepath.Join(dir, "deny.txt")
}

func cmdModerateBlockOrTombstone(tombstone bool, args []string) error {
	fs := flag.NewFlagSet("moderate", flag.ContinueOnError)
	denyFile := fs.String("deny-file", "", "Path to deny.txt (default <data-dir>/deny.txt)")
	dataDir := fs.String("data-dir", "", "Data directory")
	netName := fs.String("network", "", "Network (testnet|main)")
	reason := fs.String("reason", "unavailable for legal or operator policy reasons", "Takedown reason")
	blind := fs.Bool("blind", false, "Store blinded h:<sha256> entry instead of plaintext identifier")
	hubAdminURL := fs.String("hub-url", "http://127.0.0.1:18421", "Hub URL for live tombstone purge (loopback or BRC-104 remote Hub)")
	asJSON := fs.Bool("json", false, "Emit JSON output")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if fs.NArg() < 1 {
		return errors.New("usage: nektar moderate block|tombstone <kind:value> [-reason ...] [-blind]")
	}
	entry := strings.TrimSpace(fs.Arg(0))
	path := resolveModerateDenyPath(*denyFile, *dataDir, *netName)
	dl := policy.NewDenyList(path, "", "")
	stored, err := dl.AddRule(entry, *reason, *blind)
	if err != nil {
		return err
	}

	purgedLive := false
	if tombstone && strings.TrimSpace(*hubAdminURL) != "" {
		payload, _ := json.Marshal(map[string]any{
			"entry":  entry,
			"reason": *reason,
			"blind":  *blind,
		})
		targetURL := strings.TrimRight(strings.TrimSpace(*hubAdminURL), "/") + "/admin/tombstone"
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		if core.IsLoopbackEndpointURL(*hubAdminURL) {
			req, rErr := http.NewRequestWithContext(ctx, http.MethodPost, targetURL, bytes.NewReader(payload))
			if rErr == nil {
				req.Header.Set("Content-Type", "application/json")
				if resp, dErr := (&http.Client{Timeout: 5 * time.Second}).Do(req); dErr == nil {
					_, _ = io.Copy(io.Discard, resp.Body)
					_ = resp.Body.Close()
					purgedLive = resp.StatusCode == http.StatusOK
				}
			}
		} else {
			effNet := strings.TrimSpace(*netName)
			if effNet == "" {
				effNet = envOr("NEKTAR_NETWORK", "testnet")
			}
			effDir := strings.TrimSpace(*dataDir)
			if effDir == "" {
				effDir = defaultDataDirForNetwork(effNet)
			}
			if port, pErr := chain.Open(ctx, chain.Config{Network: effNet, DataDir: effDir}); pErr == nil {
				hc := core.SafeHTTPClientForNetwork(port.Network(), 8*time.Second)
				if resp, _, dErr := discovery.FetchWithBRC104And105Detailed(
					ctx,
					port,
					hc,
					nil,
					nil,
					"hub_admin_tombstone",
					http.MethodPost,
					targetURL,
					map[string]string{"Content-Type": "application/json"},
					payload,
				); dErr == nil && resp != nil {
					_, _ = io.Copy(io.Discard, resp.Body)
					_ = resp.Body.Close()
					purgedLive = resp.StatusCode == http.StatusOK
				}
				_ = port.Close()
			}
		}
		cancel()
	}
	if *asJSON {
		return printJSON(map[string]any{
			"ok":         true,
			"entry":      stored,
			"denyFile":   path,
			"tombstone":  tombstone,
			"purgedLive": purgedLive,
		})
	}
	fmt.Printf("✓ recorded takedown rule %s in %s (liveHubPurged=%v)\n", stored, path, purgedLive)
	return nil
}

func cmdModerateUnblock(args []string) error {
	fs := flag.NewFlagSet("moderate unblock", flag.ContinueOnError)
	denyFile := fs.String("deny-file", "", "Path to deny.txt")
	dataDir := fs.String("data-dir", "", "Data directory")
	netName := fs.String("network", "", "Network")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if fs.NArg() < 1 {
		return errors.New("usage: nektar moderate unblock <kind:value>")
	}
	path := resolveModerateDenyPath(*denyFile, *dataDir, *netName)
	dl := policy.NewDenyList(path, "", "")
	if err := dl.RemoveRule(fs.Arg(0)); err != nil {
		return err
	}
	fmt.Printf("✓ removed %s from %s\n", fs.Arg(0), path)
	return nil
}

func cmdModerateList(args []string) error {
	fs := flag.NewFlagSet("moderate list", flag.ContinueOnError)
	denyFile := fs.String("deny-file", "", "Path to deny.txt")
	dataDir := fs.String("data-dir", "", "Data directory")
	netName := fs.String("network", "", "Network")
	asJSON := fs.Bool("json", false, "Emit JSON output")
	if err := fs.Parse(args); err != nil {
		return err
	}
	path := resolveModerateDenyPath(*denyFile, *dataDir, *netName)
	dl := policy.NewDenyList(path, "", "")
	rules := dl.Rules()
	if *asJSON {
		return printJSON(map[string]any{"denyFile": path, "rules": rules})
	}
	if len(rules) == 0 {
		fmt.Printf("No active takedown rules in %s\n", path)
		return nil
	}
	for _, r := range rules {
		fmt.Printf("%s\t%s\n", r.Entry, r.Reason)
	}
	return nil
}
