package main

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/kryptokrates/nektar/internal/chain"
	"github.com/kryptokrates/nektar/internal/memory"
	"github.com/kryptokrates/nektar/internal/reasoning"
)

func TestCmdCheckMainnetEnforcesNonCircularHeaderIndependence(t *testing.T) {
	t.Setenv("NEKTAR_MAINNET_CONFIRM", "I_UNDERSTAND")
	t.Setenv("NEKTAR_SETTLE_SPEC", chain.DefaultSettleSpec("main"))

	// 1. Single circular woc:main MUST fail (#1, #2).
	t.Setenv("NEKTAR_HEADERS_SOURCE", "woc:main")
	t.Setenv("NEKTAR_CHAIN_SPEC", "woc:main")
	if err := cmdCheckMainnet(nil); err == nil {
		t.Fatal("expected cmdCheckMainnet to reject single circular woc:main header source")
	}

	// 2. Native zero-PoW header source MUST fail (#1).
	t.Setenv("NEKTAR_HEADERS_SOURCE", "native:http://127.0.0.1:8080,woc:main")
	if err := cmdCheckMainnet(nil); err == nil {
		t.Fatal("expected cmdCheckMainnet to reject Native header source on mainnet")
	}

	// 3. Independent >=2 PoW witnesses MUST pass (#1, #2).
	t.Setenv("NEKTAR_HEADERS_SOURCE", chain.DefaultHeaderSources("main"))
	if err := cmdCheckMainnet([]string{"-timeout", "5s"}); err != nil {
		t.Fatalf("expected cmdCheckMainnet to accept independent witnesses: %v", err)
	}

	// 4. Unknown flag MUST fail closed.
	if err := cmdCheckMainnet([]string{"-not-a-flag"}); err == nil {
		t.Fatal("expected cmdCheckMainnet to reject unknown flags")
	}
}

func TestHookVerifyReceiptFailsClosedOnVerificationError(t *testing.T) {
	// Feed a nektarr1.* token with an unwritable/nonexistent data-dir and --codex so errors must fail closed (#38).
	tmpDir := t.TempDir()
	// Make data-dir point to a regular file so openRuntime fails deterministically!
	blockingFile := tmpDir + "/not-a-dir"
	if err := os.WriteFile(blockingFile, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	fakeTok := "nektarr1." + strings.Repeat("a", 40)
	err := cmdHook([]string{"verify-receipt", "--codex", "-data-dir", blockingFile, fakeTok})
	if err == nil {
		t.Fatal("expected nektar hook verify-receipt to fail closed when runtime/verification fails (not exit 0)")
	}
}

func TestStandaloneVerifyReceiptJSONAndPositionalRemember(t *testing.T) {
	t.Setenv("NEKTAR_ISOLATED_DAEMON", "1")
	authorDir := t.TempDir()

	// 1. Positional `nektar remember "..."` stores a private memory and prints a human summary.
	remOut, err := captureCLIStdout(t, func() error {
		return cmdRemember([]string{
			"-data-dir", authorDir, "-network", "memory", "-anchor",
			"Customer #4821 approved for $500 refund under policy v2.3",
		})
	})
	if err != nil {
		t.Fatalf("positional cmdRemember failed: %v\nout=%s", err, remOut)
	}
	if !strings.Contains(remOut, "Remembered default#1") {
		t.Fatalf("expected human confirmation from positional cmdRemember, got: %s", remOut)
	}

	// 2. Mint a grounded nektarr1.* receipt and export a standalone receipt.json file.
	ctx := context.Background()
	rt, err := openRuntime(ctx, "memory", authorDir, DefaultLocalPort)
	if err != nil {
		t.Fatalf("openRuntime: %v", err)
	}
	ga, err := rt.mem.GroundedAnswer(ctx, memory.GroundedAnswerInput{
		Claims: []reasoning.Claim{{
			Text:  "Customer #4821 approved for $500 refund under policy v2.3",
			Cites: []reasoning.FragmentRef{{Shard: "default", Seq: 1}},
			Quotes: []reasoning.QuoteCite{{
				Quote: "Customer #4821 approved for $500 refund under policy v2.3",
				Shard: "default",
				Seq:   1,
			}},
		}},
	})
	if err != nil || ga == nil || ga.ReceiptToken == "" {
		rt.closeFn()
		t.Fatalf("GroundedAnswer: ga=%+v err=%v", ga, err)
	}
	bundle, err := rt.mem.ExportAuditBundle(ctx, ga.ReceiptToken, "", true)
	rt.closeFn()
	if err != nil {
		t.Fatalf("ExportAuditBundle: %v", err)
	}

	thirdPartyDir := t.TempDir()
	receiptPath := filepath.Join(thirdPartyDir, "customer-4821.receipt.json")
	rawBundle, err := json.MarshalIndent(bundle, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(receiptPath, rawBundle, 0o600); err != nil {
		t.Fatal(err)
	}

	// 3. Third party verifies `nektar verify customer-4821.receipt.json` with ZERO SQLite DB (blocking data-dir file proves zero openRuntime!).
	blockingDataDir := filepath.Join(thirdPartyDir, "no-sqlite-here")
	if err := os.WriteFile(blockingDataDir, []byte("block"), 0o600); err != nil {
		t.Fatal(err)
	}
	verOut, err := captureCLIStdout(t, func() error {
		return cmdVerify([]string{"-data-dir", blockingDataDir, receiptPath})
	})
	if err != nil {
		t.Fatalf("standalone `nektar verify receipt.json` failed: %v\nout=%s", err, verOut)
	}
	if !strings.Contains(verOut, "VERIFIED") || !strings.Contains(verOut, "Customer #4821 approved for $500 refund") {
		t.Fatalf("unexpected human verify output:\n%s", verOut)
	}

	// 4. `--json` flag returns structured AuditBundleVerification JSON.
	jsonOut, err := captureCLIStdout(t, func() error {
		return cmdVerify([]string{"-data-dir", blockingDataDir, "--json", receiptPath})
	})
	if err != nil {
		t.Fatalf("standalone `nektar verify --json receipt.json` failed: %v", err)
	}
	var parsedVer memory.AuditBundleVerification
	if err := json.Unmarshal([]byte(jsonOut), &parsedVer); err != nil || !parsedVer.OK || parsedVer.CitationsVerified != 1 {
		t.Fatalf("unexpected --json verdict: err=%v ver=%+v raw=%s", err, parsedVer, jsonOut)
	}

	// 5. Tampering with the answer inside receipt.json MUST fail closed!
	tampered := *bundle
	tampered.Receipt.Answer = "Customer #4821 approved for $50,000 refund"
	tamperedPath := filepath.Join(thirdPartyDir, "tampered.receipt.json")
	badRaw, _ := json.MarshalIndent(tampered, "", "  ")
	_ = os.WriteFile(tamperedPath, badRaw, 0o600)
	if _, err := captureCLIStdout(t, func() error {
		return cmdVerify([]string{"-data-dir", blockingDataDir, tamperedPath})
	}); err == nil {
		t.Fatal("expected tampered receipt.json to fail closed with non-zero error")
	}
}
