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
	// 1. Default `nektar --help` surface MUST be the 10 core Provable Agent Memory commands,
	// and MUST NOT expose experimental market/box/hub commands unless `nektar help --all` is requested.
	wantDefault := []string{
		"serve", "up", "down", "dock",
		"remember", "recall", "prove", "verify",
		"status", "wallet",
	}
	wantExtended := []string{
		"mem", "doctor", "market", "box", "hub", "handle", "ops",
	}
	if len(defaultCLICommands) != len(wantDefault) {
		t.Fatalf("expected %d default CLI commands, got %d", len(wantDefault), len(defaultCLICommands))
	}
	if len(canonicalCLICommands) != len(wantDefault)+len(wantExtended) {
		t.Fatalf("expected %d total canonical CLI commands, got %d", len(wantDefault)+len(wantExtended), len(canonicalCLICommands))
	}

	usage := captureOutput(t, printUsage)
	if strings.Contains(usage, "template") {
		t.Fatalf("phantom 'hub template' command must not appear in printUsage:\n%s", usage)
	}
	for _, cmd := range wantDefault {
		if _, ok := canonicalCLICommands[cmd]; !ok {
			t.Fatalf("missing default CLI command %q in canonicalCLICommands", cmd)
		}
		if !strings.Contains(usage, "\n  "+cmd+" ") {
			t.Fatalf("default command %q missing from printUsage():\n%s", cmd, usage)
		}
	}
	for _, ext := range []string{"market", "box", "hub", "handle"} {
		if strings.Contains(usage, "\n  "+ext+" ") {
			t.Fatalf("experimental command %q must be hidden from default printUsage():\n%s", ext, usage)
		}
	}

	usageAll := captureOutput(t, printUsageAll)
	for _, cmd := range append(append([]string(nil), wantDefault...), wantExtended...) {
		if _, ok := canonicalCLICommands[cmd]; !ok {
			t.Fatalf("missing canonical CLI command %q", cmd)
		}
		if !strings.Contains(usageAll, "\n  "+cmd+" ") {
			t.Fatalf("command %q missing from printUsageAll():\n%s", cmd, usageAll)
		}
	}

	// 2. Every canonical command and grouped subcommand MUST accept --help cleanly (nil or flag.ErrHelp, never unknown subcommand).
	helpInvocations := [][]string{
		{"serve", "--help"},
		{"up", "--help"},
		{"down", "--help"},
		{"remember", "--help"},
		{"recall", "--help"},
		{"prove", "--help"},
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
	for _, removed := range []string{"init", "stop", "open", "buy", "sell", "switch-network", "peers", "check-mainnet"} {
		if _, ok := resolveCLICommand(removed); ok {
			t.Errorf("expected deleted legacy alias %q to not resolve", removed)
		}
	}
}
