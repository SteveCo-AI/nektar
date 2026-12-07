package main

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/kryptokrates/nektar/internal/memory"
	"github.com/kryptokrates/nektar/internal/server"
)

func TestVerifyMissingJSONFailsClosed(t *testing.T) {
	missing := filepath.Join(t.TempDir(), "does-not-exist.json")
	err := cmdVerify([]string{missing})
	if err == nil {
		t.Fatalf("expected cmdVerify(%q) to fail closed on missing .json file, got nil", missing)
	}
	if !strings.Contains(strings.ToLower(err.Error()), "file not found") {
		t.Fatalf("expected 'file not found' error, got: %v", err)
	}

	missingNkt := filepath.Join(t.TempDir(), "missing.nkt")
	if err := cmdVerify([]string{missingNkt}); err == nil {
		t.Fatalf("expected cmdVerify(%q) to fail closed on missing .nkt file, got nil", missingNkt)
	}
}

func TestResolveEffectiveNetworkForDirIsolatesCustomDataDir(t *testing.T) {
	t.Setenv("NEKTAR_NETWORK", "")
	t.Setenv("NEKTAR_MAINNET_CONFIRM", "")
	customDir := t.TempDir()
	t.Setenv("NEKTAR_DATA_DIR", customDir)

	if got := resolveEffectiveNetworkForDir("", customDir); got != "testnet" {
		t.Fatalf("expected fresh isolated NEKTAR_DATA_DIR to default to testnet, got %q", got)
	}

	// If the isolated data dir has its own NETWORK=main sentinel, respect it —
	// but NEVER inherit MainnetConfirm from global ~/.nektar/active-profile.json!
	if err := os.WriteFile(filepath.Join(customDir, "NETWORK"), []byte("main\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if got := resolveEffectiveNetworkForDir("", customDir); got != "main" {
		t.Fatalf("expected isolated data dir sentinel 'main' to be respected, got %q", got)
	}
	cfg := buildChainConfigForRuntime("main", customDir)
	if cfg.MainnetConfirm != "" {
		t.Fatalf("expected isolated data dir to require explicit MainnetConfirm, got %q", cfg.MainnetConfirm)
	}
}

func TestVerifyAuditBundleNetworkFieldAndCrossNetworkRejection(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("NEKTAR_DATA_DIR", dir)
	t.Setenv("NEKTAR_ISOLATED_DAEMON", "1")

	if err := cmdRemember([]string{"-network", "memory", "-data-dir", dir, "Customer #4821 approved for $500 refund"}); err != nil {
		t.Fatalf("remember: %v", err)
	}
	outPath := filepath.Join(dir, "receipt.json")
	if err := cmdProve([]string{"-network", "memory", "-data-dir", dir, "-o", outPath, "Customer #4821"}); err != nil {
		t.Fatalf("prove: %v", err)
	}

	raw, err := os.ReadFile(outPath)
	if err != nil {
		t.Fatal(err)
	}
	var bundle memory.AuditBundle
	if err := json.Unmarshal(raw, &bundle); err != nil {
		t.Fatal(err)
	}

	// 1. Valid memory verification must populate Network == "memory" in JSON output.
	verOK, err := memory.VerifyAuditBundle(context.Background(), &bundle, memory.AuditVerifyOptions{
		OfflineStructural: true,
		AllowUnanchored:   true,
	})
	if err != nil {
		t.Fatalf("VerifyAuditBundle: %v", err)
	}
	if !verOK.OK || verOK.Network != "memory" {
		t.Fatalf("expected ok=true network=memory, got ok=%v network=%q reason=%q", verOK.OK, verOK.Network, verOK.Reason)
	}

	// 2. Cross-network verification (memory bundle against testnet verifier) must fail with clear network mismatch (not BEEFInvalid).
	verCross, err := memory.VerifyAuditBundle(context.Background(), &bundle, memory.AuditVerifyOptions{
		ExpectedNetwork: "testnet",
	})
	if err != nil {
		t.Fatalf("VerifyAuditBundle cross-network: %v", err)
	}
	if verCross.OK {
		t.Fatalf("expected cross-network memory->testnet verification to fail closed")
	}
	if !strings.Contains(verCross.Reason, "does not match verifier network") {
		t.Fatalf("expected clear network mismatch reason, got: %q", verCross.Reason)
	}
	if verCross.RevocationsVerified != 0 {
		t.Fatalf("expected revocationsVerified=0 on early network mismatch rejection, got %d", verCross.RevocationsVerified)
	}
}

func TestProveDraftVerifyHintAndAmbiguityOutputPath(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("NEKTAR_DATA_DIR", dir)
	t.Setenv("NEKTAR_ISOLATED_DAEMON", "1")
	t.Setenv("NEKTAR_SPONSOR_URL", "off")

	if err := cmdRemember([]string{"-network", "memory", "-data-dir", dir, "Refund note alpha for Customer #9001"}); err != nil {
		t.Fatalf("remember 1: %v", err)
	}
	if err := cmdRemember([]string{"-network", "memory", "-data-dir", dir, "Refund note beta for Customer #9001"}); err != nil {
		t.Fatalf("remember 2: %v", err)
	}

	// 1. Ambiguity hint must echo custom -o path and NOT duplicate "prove: " prefix.
	customOut := filepath.Join(dir, "custom-audit.json")
	ambErr := cmdProve([]string{"-network", "memory", "-data-dir", dir, "-o", customOut, "Customer #9001"})
	if ambErr == nil {
		t.Fatal("expected ambiguity error when 2 fragments match")
	}
	if strings.HasPrefix(ambErr.Error(), "prove: ") {
		t.Fatalf("expected no duplicate 'prove: ' prefix, got: %v", ambErr)
	}
	if !strings.Contains(ambErr.Error(), "-o "+customOut) {
		t.Fatalf("expected ambiguity hint to echo custom -o %s, got: %v", customOut, ambErr)
	}

	// 2. Unanchored draft prove (0-sat testnet with faucet disabled) must print `nektar verify --offline-structural <path>`.
	draftDir := t.TempDir()
	t.Setenv("NEKTAR_DATA_DIR", draftDir)
	if err := cmdRemember([]string{"-network", "testnet", "-data-dir", draftDir, "Offline compliance draft note #9002"}); err != nil {
		t.Fatalf("remember testnet draft: %v", err)
	}
	draftOut := filepath.Join(draftDir, "draft-audit.json")
	origStdout := os.Stdout
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	os.Stdout = w
	proveErr := cmdProve([]string{"-network", "testnet", "-data-dir", draftDir, "--allow-unanchored", "-o", draftOut, "Offline compliance draft"})
	_ = w.Close()
	os.Stdout = origStdout
	outBytes, _ := io.ReadAll(r)
	if proveErr != nil {
		t.Fatalf("prove draft: %v", proveErr)
	}
	if !strings.Contains(string(outBytes), "nektar verify --offline-structural "+draftOut) {
		t.Fatalf("expected draft prove to print --offline-structural verify hint, got:\n%s", string(outBytes))
	}
}

func TestBuyToolTimeoutAndRecoverySummary(t *testing.T) {
	if got := defaultToolTimeout("buyCapsule"); got != 5*time.Minute {
		t.Fatalf("expected defaultToolTimeout(buyCapsule)=5m, got %v", got)
	}
	if got := defaultToolTimeout("want"); got != 5*time.Minute {
		t.Fatalf("expected defaultToolTimeout(want)=5m, got %v", got)
	}
	if got := defaultToolTimeout("status"); got != 20*time.Second {
		t.Fatalf("expected defaultToolTimeout(status)=20s, got %v", got)
	}

	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/v1/health":
			_, _ = w.Write([]byte(`{"ok":true,"network":"testnet"}`))
		case "/v1/tools/buyCapsule":
			time.Sleep(250 * time.Millisecond)
			_, _ = w.Write([]byte(`{"ok":true,"mode":"instant_fill","dealId":"deal-42","status":"settled"}`))
		case "/v1/tools/deals":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"deals": []map[string]any{
					{
						"dealId":      "deal-42",
						"role":        "buyer",
						"status":      "settled",
						"paymentTxId": "b74ccf14abc",
						"updatedAt":   time.Now().Unix(),
					},
				},
			})
		default:
			http.NotFound(w, r)
		}
	}))
	defer ts.Close()

	dir := t.TempDir()
	t.Setenv("NEKTAR_DATA_DIR", dir)
	t.Setenv("NEKTAR_ISOLATED_DAEMON", "1")
	if err := server.WriteDaemonInfo(dir, server.DaemonInfo{
		URL:     ts.URL,
		Network: "testnet",
		DataDir: dir,
		PID:     os.Getpid(),
	}); err != nil {
		t.Fatalf("WriteDaemonInfo: %v", err)
	}

	// 1. Short -timeout must report DeadlineExceeded AND surface server-side deal recovery details.
	err := cmdBuy([]string{"-data-dir", dir, "-timeout", "50ms", "ARC 409 retry fix"})
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("expected context.DeadlineExceeded, got: %v", err)
	}
	if !strings.Contains(err.Error(), "deal-42") || !strings.Contains(err.Error(), "settled") || !strings.Contains(err.Error(), "b74ccf14abc") {
		t.Fatalf("expected timeout error to surface server-side deal summary, got: %v", err)
	}

	// 2. Sufficient -timeout must complete cleanly without false timeout.
	if err := cmdBuy([]string{"-data-dir", dir, "-timeout", "2s", "ARC 409 retry fix"}); err != nil {
		t.Fatalf("expected cmdBuy with 2s timeout to succeed, got: %v", err)
	}
}
