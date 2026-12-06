package main

import (
	"bytes"
	"errors"
	"flag"
	"io"
	"os"
	"strings"
	"testing"
)

func captureOutput(t *testing.T, fn func()) string {
	t.Helper()
	origOut := os.Stdout
	origErr := os.Stderr
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatalf("os.Pipe: %v", err)
	}
	os.Stdout = w
	os.Stderr = w
	defer func() {
		os.Stdout = origOut
		os.Stderr = origErr
	}()

	done := make(chan string, 1)
	go func() {
		var buf bytes.Buffer
		_, _ = io.Copy(&buf, r)
		done <- buf.String()
	}()

	fn()
	_ = w.Close()
	out := <-done
	_ = r.Close()
	return out
}

func TestCLIHelpCoversAllCommandsAndSubcommands(t *testing.T) {
	// 1. Canonical surface MUST be exactly the 13 MECE top-level commands.
	wantCanonical := []string{
		"up", "down", "status", "doctor",
		"mem", "market", "box", "verify",
		"hub", "wallet", "handle", "dock", "ops",
	}
	if len(canonicalCLICommands) != len(wantCanonical) {
		t.Fatalf("expected exactly %d canonical CLI commands, got %d", len(wantCanonical), len(canonicalCLICommands))
	}

	usage := captureOutput(t, printUsage)
	if strings.Contains(usage, "template") {
		t.Fatalf("phantom 'hub template' command must not appear in printUsage:\n%s", usage)
	}
	for _, cmd := range wantCanonical {
		if _, ok := canonicalCLICommands[cmd]; !ok {
			t.Fatalf("missing canonical CLI command %q", cmd)
		}
		if !strings.Contains(usage, "\n  "+cmd+" ") {
			t.Fatalf("canonical command %q missing from printUsage():\n%s", cmd, usage)
		}
	}

	// 2. Every canonical command and grouped subcommand MUST accept --help cleanly (nil or flag.ErrHelp, never unknown subcommand).
	helpInvocations := [][]string{
		{"up", "--help"},
		{"down", "--help"},
		{"status", "--help"},
		{"doctor", "--help"},
		{"mem", "--help"},
		{"mem", "embed", "--help"},
		{"mem", "ontology", "--help"},
		{"market", "--help"},
		{"market", "standing", "--help"},
		{"market", "policy", "--help"},
		{"market", "search", "--help"},
		{"box", "--help"},
		{"box", "pipeline", "--help"},
		{"hub", "--help"},
		{"hub", "moderate", "--help"},
		{"hub", "bstore-provider", "--help"},
		{"hub", "payee", "--help"},
		{"verify", "--help"},
		{"wallet", "--help"},
		{"wallet", "vault", "--help"},
		{"wallet", "bond", "--help"},
		{"handle", "--help"},
		{"dock", "--help"},
		{"dock", "hook", "--help"},
		{"ops", "--help"},
		{"ops", "bweb", "--help"},
		{"ops", "backup", "--help"},
		{"ops", "service", "--help"},
		{"ops", "zk", "--help"},
	}

	for _, argv := range helpInvocations {
		cmdName := argv[0]
		fn, ok := resolveCLICommand(cmdName)
		if !ok {
			t.Fatalf("resolveCLICommand(%q) failed", cmdName)
		}
		var runErr error
		out := captureOutput(t, func() {
			runErr = fn(argv[1:])
		})
		if runErr != nil && !errors.Is(runErr, flag.ErrHelp) {
			t.Errorf("`nektar %s` failed with unexpected error: %v (output=%q)", strings.Join(argv, " "), runErr, out)
		}
		if strings.Contains(strings.ToLower(out), "unknown ") {
			t.Errorf("`nektar %s` printed unknown subcommand error: %q", strings.Join(argv, " "), out)
		}
	}

	// 3. Machine-invoked runtime entrypoints remain resolvable; deleted legacy interactive aliases must NOT resolve.
	for _, rtCmd := range []string{"mcp", "hook", "serve", "service", "version"} {
		if _, ok := resolveCLICommand(rtCmd); !ok {
			t.Errorf("expected runtime entrypoint %q to resolve", rtCmd)
		}
	}
	for _, removed := range []string{"init", "stop", "open", "recall", "buy", "sell", "switch-network", "peers", "check-mainnet"} {
		if _, ok := resolveCLICommand(removed); ok {
			t.Errorf("expected deleted legacy alias %q to not resolve", removed)
		}
	}
}
