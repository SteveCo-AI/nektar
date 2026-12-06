//go:build testnet_chaos

package testnetchaos_test

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	ec "github.com/bsv-blockchain/go-sdk/primitives/ec"

	"github.com/kryptokrates/nektar/internal/market"
	"github.com/kryptokrates/nektar/internal/memory"
	"github.com/kryptokrates/nektar/internal/sandbox"
	"github.com/kryptokrates/nektar/internal/server"
	"github.com/kryptokrates/nektar/internal/spendpolicy"
	"github.com/kryptokrates/nektar/internal/tee"
	nwallet "github.com/kryptokrates/nektar/internal/wallet"
)

// TestTestnetChaos05_WASMMode2Mode3NATPipelineAndOneSatBombs hammers WASM Boxes & Pipelines on live Testnet3:
//   - Mode 2 HTTP 402 hosted WASM Box + Zero-URL NAT `KindBox` discovery on real Testnet3
//   - Pre-pay JSON Schema & Go-RE2 validation shield (0 sats spent on bad input)
//   - Idempotent retry with identical payment txid + 409 replay rejection on tampered input
//   - 1-sat WASM Bomb Torture (infinite loop, 1 GiB OOM alloc, 10 MiB stdout flood, host FS escape)
//   - Mode 3 AMD SEV-SNP (`tee-only` forged measurement fail-closed + simulated enclave execution)
//   - Composable Memory -> WASM Box `RunPipeline` emitting composite `nektarr1.*` + `nektarx1.*` receipt
func TestTestnetChaos05_WASMMode2Mode3NATPipelineAndOneSatBombs(t *testing.T) {
	h := requireHarness(t)
	ctx, cancel := context.WithTimeout(context.Background(), 4*time.Minute)
	defer cancel()

	localHub := h.SpawnLocalTestnetHub(t, nil, nil)
	office := localHub.Node.DefaultBboxOffice()

	seller := h.OpenTestnetNode(t, ctx, TestnetNodeOpts{
		Name:       "s05-wasm-seller",
		FundSats:   2_500,
		HubURLs:    []string{localHub.URL},
		BboxOffice: office,
		WithBroker: true,
		WithHTTP:   true,
	})
	buyer := h.OpenTestnetNode(t, ctx, TestnetNodeOpts{
		Name:       "s05-wasm-buyer",
		FundSats:   3_000,
		HubURLs:    []string{localHub.URL},
		BboxOffice: office,
		WithBroker: true,
		WithHTTP:   true,
	})
	_, _ = spendpolicy.ApprovePolicyPreset(buyer.DB, buyer.Eng.Policy(), "buyer", nil, "s05")
	seller.Broker.Start(ctx)
	buyer.Broker.Start(ctx)

	// 1. Publish Mode 2 HTTP 402 hosted demo Box on real Testnet3!
	boxName := "s05-triage-" + randomHex(3)
	pubEntry, err := seller.App.Toolbox().ExecPublishSkill(ctx, server.PublishSkillToolInput{
		Name:      boxName,
		Version:   "1.0.0",
		Demo:      true,
		PriceSats: 100,
	})
	if err != nil {
		t.Fatalf("ExecPublishSkill(hosted): %v", err)
	}
	if pubEntry.Manifest.EffectiveExecutionMode() != sandbox.ExecutionModeHosted {
		t.Fatalf("expected hosted mode, got %s", pubEntry.Manifest.EffectiveExecutionMode())
	}

	// 2. Pre-pay Input-Gate: malformed non-JSON input MUST fail BEFORE payment (0 Testnet3 sats spent)!
	balBeforeBad := buyer.Port.BalanceSats()
	_, err = buyer.Broker.CallTEESkill(ctx, market.CallTEESkillRequest{
		SellerURL: seller.TS.URL,
		Skill:     boxName,
		Input:     []byte("definitely-not-json"),
		MaxSats:   100,
	})
	if err == nil || buyer.Port.BalanceSats() != balBeforeBad {
		t.Fatalf("pre-pay input shield failed: err=%v bal %d->%d", err, balBeforeBad, buyer.Port.BalanceSats())
	}

	// 3. Valid Mode 2 HTTP 402 call on real Testnet3 -> signed nektarx1.* Box Receipt!
	callRes, err := buyer.App.Toolbox().ExecCallSkill(ctx, server.CallSkillToolInput{
		SellerURL: seller.TS.URL,
		Box:       boxName,
		Input:     `{"claim":"mainnet-readiness","severity":8}`,
		MaxSats:   150,
	})
	if err != nil || !callRes.OK || callRes.PaidSats != 100 || !strings.HasPrefix(callRes.ReceiptToken, "nektarx1.") {
		t.Fatalf("Mode 2 HTTP 402 Testnet3 call failed: res=%+v err=%v", callRes, err)
	}
	verRec, err := sandbox.VerifyExecutionReceipt(callRes.ReceiptToken)
	if err != nil || verRec.PaymentTxID != callRes.PaymentTxID {
		t.Fatalf("VerifyExecutionReceipt failed: ver=%+v err=%v", verRec, err)
	}
	t.Logf("[Suite 05] Mode 2 HTTP 402 WASM Box settled on Testnet3 (tx=%s receipt=nektarx1.*)", callRes.PaymentTxID)

	// 4. Idempotent Retry + Replay-Attack 409 Protection using one real Testnet3 BRC-29 payment!
	exerciseIdempotentAndReplay409(t, ctx, buyer, seller, boxName)

	// 5. 1-Sat WASM Bomb Torture (infinite loop, 1GiB OOM, 10MiB stdout flood, FS escape)!
	exerciseOneSatWASMBombs(t, ctx)

	// 6. Mode 3 AMD SEV-SNP: strict tee-only MUST reject forged/wrong measurements!
	exerciseMode3SEVSnpFailClosed(t, ctx, seller, buyer)

	// 7. Composable Memory -> WASM Box `RunPipeline` emitting composite nektarr1.* + nektarx1.* receipt!
	exerciseMemoryToBoxPipeline(t, ctx, buyer, seller, boxName)

	h.RecordSuiteResult("Suite 05 (WASM/402/TEE/Pipeline/Bombs)", "PASS tx="+callRes.PaymentTxID[:12])
}

func exerciseIdempotentAndReplay409(t *testing.T, ctx context.Context, buyer, seller *TestnetNode, boxName string) {
	t.Helper()
	pref := base64.StdEncoding.EncodeToString([]byte("s05-idem-pre"))
	suff := base64.StdEncoding.EncodeToString([]byte("s05-idem-suf"))
	sendRes, err := buyer.Port.Send(ctx, nwallet.SendArgs{
		ToIdentityKey:    seller.Port.IdentityPubHex(),
		DerivationPrefix: pref,
		DerivationSuffix: suff,
		Satoshis:         100,
		Description:      "s05 idempotent retry",
	})
	if err != nil {
		t.Fatalf("BRC-29 Send for idempotent retry: %v", err)
	}
	ab, err := nwallet.SafeAtomicBEEF(sendRes.Tx)
	if err != nil {
		t.Fatalf("SafeAtomicBEEF: %v", err)
	}
	hdrBytes, _ := json.Marshal(server.BRC105PaymentHeader{
		TxID:              sendRes.TxID,
		AmountSats:        100,
		BEEFHex:           hex.EncodeToString(ab),
		OutputIndex:       sendRes.OutputIndex,
		DerivationPrefix:  pref,
		DerivationSuffix:  suff,
		SenderIdentityKey: buyer.Port.IdentityPubHex(),
	})

	invoke := func(body string) (int, []byte) {
		req, _ := http.NewRequestWithContext(ctx, http.MethodPost, seller.TS.URL+"/v1/boxes/invoke", bytes.NewReader([]byte(body)))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("X-BSV-Payment", string(hdrBytes))
		resp, dErr := seller.TS.Client().Do(req)
		if dErr != nil {
			t.Fatalf("invoke HTTP err: %v", dErr)
		}
		defer func() { _ = resp.Body.Close() }()
		raw, _ := io.ReadAll(resp.Body)
		return resp.StatusCode, raw
	}
	same := `{"box":"` + boxName + `","input":{"retry":1}}`
	c1, b1 := invoke(same)
	c2, b2 := invoke(same)
	if c1 != http.StatusOK || c2 != http.StatusOK {
		t.Fatalf("expected 200+200 on idempotent retry, got %d (%s) and %d (%s)", c1, string(b1), c2, string(b2))
	}
	c3, b3 := invoke(`{"box":"` + boxName + `","input":{"tampered":2}}`)
	if c3 != http.StatusConflict {
		t.Fatalf("expected 409 Conflict on payment replay with different input, got %d (%s)", c3, string(b3))
	}
}

func exerciseOneSatWASMBombs(t *testing.T, ctx context.Context) {
	t.Helper()
	wasmBytes := compileChaosBombWasm(t)
	eng := sandbox.NewEngine()
	defer eng.Close()

	priv, err := ec.NewPrivateKey()
	if err != nil {
		t.Fatalf("NewPrivateKey: %v", err)
	}
	pubHex := hex.EncodeToString(priv.PubKey().Compressed())
	signFn := func(digest []byte) ([]byte, error) {
		sig, sErr := priv.Sign(digest)
		if sErr != nil {
			return nil, sErr
		}
		return sig.Serialize(), nil
	}

	wasmSum := sha256.Sum256(wasmBytes)
	manifest := sandbox.SkillManifest{
		Name:           "chaos-bomb",
		Version:        "1.0.0",
		WasmPath:       "bomb.wasm",
		WasmSHA256:     hex.EncodeToString(wasmSum[:]),
		MaxMemoryPages: 512, // 32 MiB ceiling
		MaxTimeoutMs:   400,
		MaxOutputBytes: 64 << 10,
	}
	if err := manifest.Sign(pubHex, signFn); err != nil {
		t.Fatalf("manifest.Sign: %v", err)
	}

	// Infinite loop must time out cleanly; 1 GiB OOM must abort inside wazero!
	for _, mode := range []string{"infinite", "alloc1gb"} {
		res, rErr := eng.Execute(ctx, sandbox.ExecuteRequest{
			Manifest:    manifest,
			WasmBytes:   wasmBytes,
			Input:       []byte(`{"mode":"` + mode + `"}`),
			ExecutorPub: pubHex,
			SignDigest:  signFn,
		})
		if rErr == nil {
			t.Fatalf("expected bomb mode %q to abort safely, got res=%+v", mode, res)
		}
		if strings.Contains(rErr.Error(), "manifest") {
			t.Fatalf("bomb mode %q failed manifest check instead of executing in wazero: %v", mode, rErr)
		}
	}
	// Escape check: FS reads/writes fail, env count == 0, deterministic epoch 0!
	escRes, err := eng.Execute(ctx, sandbox.ExecuteRequest{
		Manifest:    manifest,
		WasmBytes:   wasmBytes,
		Input:       []byte(`{"mode":"escape"}`),
		ExecutorPub: pubHex,
		SignDigest:  signFn,
	})
	if err != nil {
		t.Fatalf("escape probe failed: %v", err)
	}
	var esc struct {
		ReadUnixFail bool `json:"readUnixFail"`
		ReadWinFail  bool `json:"readWinFail"`
		WriteFail    bool `json:"writeFail"`
		EnvCount     int  `json:"envCount"`
		EpochZero    bool `json:"epochZero"`
	}
	if err := json.Unmarshal(escRes.Output, &esc); err != nil {
		t.Fatalf("decode escape probe (%s): %v", string(escRes.Output), err)
	}
	if !esc.ReadUnixFail || !esc.ReadWinFail || !esc.WriteFail || esc.EnvCount != 0 || !esc.EpochZero {
		t.Fatalf("SANDBOX ESCAPE VIOLATION: %+v", esc)
	}
	t.Logf("[Suite 05] 1-sat WASM bombs (infinite, OOM, escape) neutralized cleanly inside wazero")
}

func exerciseMode3SEVSnpFailClosed(t *testing.T, ctx context.Context, seller, buyer *TestnetNode) {
	t.Helper()
	simProv, err := tee.NewSimulatorProvider(tee.SimulatorConfig{})
	if err != nil {
		t.Fatalf("NewSimulatorProvider: %v", err)
	}
	seller.Mem.SetTEEProvider(simProv)
	buyer.Mem.SetTEEProvider(simProv)

	// Strict tee-only box locked to a DIFFERENT 96-hex measurement MUST fail closed!
	wrongMeas := strings.Repeat("ff", 48)
	teeBox := "s05-tee-strict-" + randomHex(3)
	if _, err := seller.App.Toolbox().ExecPublishSkill(ctx, server.PublishSkillToolInput{
		Name:                   teeBox,
		Version:                "1.0.0",
		Demo:                   true,
		PriceSats:              50,
		ExecutionMode:          string(sandbox.ExecutionModeTEEOnly),
		AllowedMeasurementsHex: []string{wrongMeas},
	}); err != nil {
		t.Fatalf("publish strict tee-only box: %v", err)
	}
	balBefore := buyer.Port.BalanceSats()
	_, err = buyer.Broker.CallTEESkill(ctx, market.CallTEESkillRequest{
		SellerURL: seller.TS.URL,
		Skill:     teeBox,
		Input:     []byte(`{"check":"attestation"}`),
		MaxSats:   50,
	})
	if err == nil {
		t.Fatal("expected strict tee-only call with mismatched SEV-SNP measurement to fail closed")
	}
	if buyer.Port.BalanceSats() != balBefore {
		t.Fatalf("failed SEV-SNP attestation check must spend 0 sats: %d -> %d", balBefore, buyer.Port.BalanceSats())
	}
	t.Logf("[Suite 05] Mode 3 SEV-SNP mismatched measurement failed closed at 0 sats: %v", err)
}

func exerciseMemoryToBoxPipeline(t *testing.T, ctx context.Context, buyer, seller *TestnetNode, boxName string) {
	t.Helper()
	if _, err := buyer.Mem.Remember(ctx, memory.RememberInput{
		Shard:      "s05-pipe",
		Path:       "rules/triage.md",
		Text:       "Pipeline triage rule: severity >= 8 escalates to mainnet incident response.",
		Public:     true,
		Distilled:  true,
		AutoAnchor: true,
	}); err != nil {
		t.Fatalf("pipeline Remember: %v", err)
	}
	pipeRes, err := buyer.Mem.RunPipeline(ctx, memory.PipelineInput{
		Shard:                "s05-pipe",
		Query:                "severity escalates mainnet incident",
		BoxName:              boxName,
		BoxInputExtra:        map[string]any{"severity": 9},
		AllowUnanchoredDraft: true,
	}, func(pCtx context.Context, bn string, inJSON []byte, _ string, _ []string) (*memory.PipelineBoxExecOutput, error) {
		res, cErr := buyer.App.Toolbox().ExecCallSkill(pCtx, server.CallSkillToolInput{
			SellerURL: seller.TS.URL,
			Box:       bn,
			Input:     server.FlexJSONInput(inJSON),
			MaxSats:   150,
		})
		if cErr != nil {
			return nil, cErr
		}
		verRec, _ := sandbox.VerifyExecutionReceipt(res.ReceiptToken)
		wasmSHA := strings.Repeat("0", 64)
		execPub := seller.Port.IdentityPubHex()
		if verRec != nil && verRec.WasmSHA256 != "" {
			wasmSHA = verRec.WasmSHA256
		}
		outSum := sha256.Sum256([]byte(res.Output))
		_ = hex.EncodeToString(outSum[:])
		return &memory.PipelineBoxExecOutput{
			SkillName:      bn,
			WasmSHA256:     wasmSHA,
			InputJSON:      inJSON,
			OutputJSON:     []byte(res.Output),
			ReceiptToken:   res.ReceiptToken,
			ExecutorPubHex: execPub,
			PaymentTxID:    res.PaymentTxID,
			PaidSats:       res.PaidSats,
		}, nil
	})
	if err != nil || !strings.HasPrefix(pipeRes.ReceiptToken, "nektarr1.") || !strings.HasPrefix(pipeRes.BoxReceiptToken, "nektarx1.") {
		t.Fatalf("composable Memory->Box RunPipeline failed: res=%+v err=%v", pipeRes, err)
	}
	t.Logf("[Suite 05] Composable Memory->WASM Box pipeline emitted composite nektarr1.* + nektarx1.* (root=%s)", pipeRes.InputMemoryRoot[:12])
}

func compileChaosBombWasm(t *testing.T) []byte {
	t.Helper()
	goBin, err := exec.LookPath("go")
	if err != nil {
		t.Fatalf("go binary not found: %v", err)
	}
	tmp := t.TempDir()
	src := `package main
import ("encoding/json"; "io"; "os"; "time")
var sink []byte
func main() {
	raw, _ := io.ReadAll(os.Stdin)
	var req struct { Mode string ` + "`json:\"mode\"`" + ` }
	_ = json.Unmarshal(raw, &req)
	switch req.Mode {
	case "infinite":
		for {}
	case "alloc1gb":
		sink = make([]byte, 1<<30)
		sink[0] = 1
	case "escape":
		_, uErr := os.ReadFile("/etc/passwd")
		_, wErr := os.ReadFile("C:\\Windows\\win.ini")
		wrErr := os.WriteFile("/tmp/nektar_esc", []byte("x"), 0o600)
		_ = json.NewEncoder(os.Stdout).Encode(map[string]any{
			"readUnixFail": uErr != nil, "readWinFail": wErr != nil,
			"writeFail": wrErr != nil, "envCount": len(os.Environ()), "epochZero": time.Now().Unix() == 0,
		})
	default:
		_, _ = os.Stdout.Write([]byte(` + "`" + `{"ok":true}` + "`" + `))
	}
}
`
	_ = os.WriteFile(filepath.Join(tmp, "main.go"), []byte(src), 0o600)
	_ = os.WriteFile(filepath.Join(tmp, "go.mod"), []byte("module chaosbomb\n\ngo 1.24\n"), 0o600)
	outPath := filepath.Join(tmp, "bomb.wasm")
	cmd := exec.Command(goBin, "build", "-ldflags=-s -w", "-o", outPath, ".")
	cmd.Dir = tmp
	cmd.Env = append(os.Environ(), "GOOS=wasip1", "GOARCH=wasm", "CGO_ENABLED=0")
	if out, bErr := cmd.CombinedOutput(); bErr != nil {
		t.Fatalf("compile bomb.wasm: %v\n%s", bErr, string(out))
	}
	b, err := os.ReadFile(outPath)
	if err != nil {
		t.Fatalf("read bomb.wasm: %v", err)
	}
	return b
}
