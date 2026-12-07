package main

import (
	"context"
	"encoding/json"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/kryptokrates/nektar/internal/memory"
	"github.com/kryptokrates/nektar/internal/server"
)

func runProveCLIMatrix(t *testing.T, authorDir string) {
	t.Helper()
	baseFlags := []string{"-data-dir", authorDir, "-network", "memory"}

	// 0. 0 matches -> MUST fail closed with non-zero error.
	if _, err := captureCLIStdout(t, func() error {
		return cmdProve(append([]string{"nonexistent-claim-xyz"}, baseFlags...))
	}); err == nil {
		t.Fatal("expected 0-match `nektar prove` to fail closed")
	}

	// 1. 3-line killer demo: `remember` (unanchored) -> `prove -o receipt.json` (auto-anchors!) -> third-party `verify receipt.json`.
	if _, err := captureCLIStdout(t, func() error {
		return cmdRemember(append([]string{"Customer #4821 approved for $500 refund under policy v2.3"}, baseFlags...))
	}); err != nil {
		t.Fatalf("cmdRemember(1): %v", err)
	}

	thirdPartyDir := t.TempDir()
	receipt1 := filepath.Join(thirdPartyDir, "receipt-4821.json")
	proveOut, err := captureCLIStdout(t, func() error {
		return cmdProve(append([]string{"-o", receipt1, "Customer #4821"}, baseFlags...))
	})
	if err != nil {
		t.Fatalf("cmdProve(single match): %v\nout=%s", err, proveOut)
	}
	if !strings.Contains(proveOut, "Wrote standalone receipt") || !strings.Contains(proveOut, "default#1") {
		t.Fatalf("unexpected cmdProve human output:\n%s", proveOut)
	}

	// Verify standalone from a blocked data-dir (proves zero SQLite / zero daemon required!).
	blockedDir := filepath.Join(thirdPartyDir, "blocked-db")
	_ = os.WriteFile(blockedDir, []byte("x"), 0o600)
	verOut, err := captureCLIStdout(t, func() error {
		return cmdVerify([]string{"-data-dir", blockedDir, receipt1})
	})
	if err != nil || !strings.Contains(verOut, "VERIFIED") {
		t.Fatalf("standalone verify of proved receipt failed: err=%v\nout=%s", err, verOut)
	}

	// 2. Prove directly from an existing `nektarr1.*` receipt token!
	rawBundle, err := os.ReadFile(receipt1)
	if err != nil {
		t.Fatal(err)
	}
	var b1 memory.AuditBundle
	if err := json.Unmarshal(rawBundle, &b1); err != nil || !strings.HasPrefix(b1.ReceiptToken, "nektarr1.") {
		t.Fatalf("decode receipt1: err=%v tok=%q", err, b1.ReceiptToken)
	}
	receiptFromTok := filepath.Join(thirdPartyDir, "from-token.receipt.json")
	if _, err := captureCLIStdout(t, func() error {
		return cmdProve(append([]string{"-o", receiptFromTok, b1.ReceiptToken}, baseFlags...))
	}); err != nil {
		t.Fatalf("cmdProve(nektarr1.* token): %v", err)
	}
	if _, err := captureCLIStdout(t, func() error {
		return cmdVerify([]string{"-data-dir", blockedDir, receiptFromTok})
	}); err != nil {
		t.Fatalf("verify(from-token.receipt.json): %v", err)
	}

	// 3. Fail-closed ambiguity rule: add a second matching fragment in another memory ("billing")
	// and verify `nektar prove "refund"` lists BOTH candidates and returns an error instead of guessing!
	if _, err := captureCLIStdout(t, func() error {
		return cmdRemember(append([]string{"-memory", "billing", "Customer #9910 approved for $150 refund under policy v2.3"}, baseFlags...))
	}); err != nil {
		t.Fatalf("cmdRemember(billing): %v", err)
	}

	ambigPath := filepath.Join(thirdPartyDir, "should-not-exist.json")
	_, ambigErr := captureCLIStdout(t, func() error {
		return cmdProve(append([]string{"-o", ambigPath, "refund under policy v2.3"}, baseFlags...))
	})
	if ambigErr == nil {
		t.Fatal("expected ambiguous `nektar prove` matching 2 memories to fail closed!")
	}
	errText := ambigErr.Error()
	if !strings.Contains(errText, "default#1") || !strings.Contains(errText, "billing#1") || !strings.Contains(errText, "-memory") {
		t.Fatalf("expected ambiguity error to list both default#1 and billing#1 with disambiguation hint, got:\n%s", errText)
	}
	if _, statErr := os.Stat(ambigPath); statErr == nil {
		t.Fatal("ambiguous `nektar prove` must not write output file")
	}

	// 4. Disambiguating with `-memory billing -seq 1` succeeds and verifies cleanly!
	disambigPath := filepath.Join(thirdPartyDir, "billing-9910.receipt.json")
	if _, err := captureCLIStdout(t, func() error {
		return cmdProve(append([]string{"-memory", "billing", "-seq", "1", "-o", disambigPath, "refund under policy v2.3"}, baseFlags...))
	}); err != nil {
		t.Fatalf("disambiguated cmdProve failed: %v", err)
	}
	verDisambig, err := captureCLIStdout(t, func() error {
		return cmdVerify([]string{"-data-dir", blockedDir, disambigPath})
	})
	if err != nil || !strings.Contains(verDisambig, "Customer #9910") {
		t.Fatalf("verify disambiguated receipt failed: err=%v\nout=%s", err, verDisambig)
	}
}

func TestProveCLIOfflineAndViaLiveMemoryModeDaemon(t *testing.T) {
	t.Setenv("NEKTAR_ISOLATED_DAEMON", "1")

	// Mode A: Offline CLI (no daemon running).
	t.Run("offline", func(t *testing.T) {
		runProveCLIMatrix(t, t.TempDir())
	})

	// Mode B: Live Memory-mode daemon (`ToolProfile: "memory"`, `MarketDisabled: true`) holding the runtime!
	t.Run("live_memory_daemon", func(t *testing.T) {
		dir := t.TempDir()
		ctx := context.Background()
		rt, err := openRuntime(ctx, "memory", dir, "0")
		if err != nil {
			t.Fatalf("openRuntime: %v", err)
		}
		defer rt.closeFn()

		const apiTok = "test-api-tok-prove"
		app, err := server.NewApp(rt.mem, rt.mkt, server.Config{
			DataDir:        dir,
			APIToken:       apiTok,
			ToolProfile:    "memory",
			MarketDisabled: true,
			Discovery:      rt.disc,
		})
		if err != nil {
			t.Fatalf("server.NewApp: %v", err)
		}
		defer app.Close()
		ts := httptest.NewServer(app.Handler())
		defer ts.Close()

		if err := server.WriteDaemonInfo(dir, server.DaemonInfo{
			URL:       ts.URL,
			DataDir:   dir,
			Network:   "memory",
			PID:       os.Getpid(),
			AuthToken: apiTok,
			Token:     apiTok,
		}); err != nil {
			t.Fatalf("WriteDaemonInfo: %v", err)
		}
		runProveCLIMatrix(t, dir)
	})
}
