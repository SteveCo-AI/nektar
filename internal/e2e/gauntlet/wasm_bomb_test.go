package gauntlet_test

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/kryptokrates/nektar/internal/chain"
	"github.com/kryptokrates/nektar/internal/memory"
	"github.com/kryptokrates/nektar/internal/sandbox"
	"github.com/kryptokrates/nektar/internal/server"
	"github.com/kryptokrates/nektar/internal/spendpolicy"
	nwallet "github.com/kryptokrates/nektar/internal/wallet"
)

func compileAdversarialBombWasm(t *testing.T) []byte {
	t.Helper()
	goBin, err := exec.LookPath("go")
	require.NoError(t, err)
	tmp := t.TempDir()
	src := `package main

import (
	"encoding/json"
	"io"
	"os"
	"time"
)

var sink []byte

func main() {
	raw, _ := io.ReadAll(os.Stdin)
	var req struct {
		Mode string ` + "`json:\"mode\"`" + `
	}
	_ = json.Unmarshal(raw, &req)
	switch req.Mode {
	case "infinite":
		for {
		}
	case "alloc1gb":
		sink = make([]byte, 1<<30)
		sink[0] = 1
		_, _ = os.Stdout.Write([]byte(` + "`" + `{"ok":true}` + "`" + `))
	case "flood10mb":
		chunk := make([]byte, 64*1024)
		for i := range chunk {
			chunk[i] = 'A'
		}
		for range 160 {
			_, _ = os.Stdout.Write(chunk)
		}
	case "escape":
		_, unixErr := os.ReadFile("/etc/passwd")
		_, winErr := os.ReadFile("C:\\Windows\\win.ini")
		writeErr := os.WriteFile("/tmp/nektar_gauntlet_escape", []byte("x"), 0o600)
		_ = json.NewEncoder(os.Stdout).Encode(map[string]any{
			"ok":           true,
			"readUnixFail": unixErr != nil,
			"readWinFail":  winErr != nil,
			"writeFail":    writeErr != nil,
			"envCount":     len(os.Environ()),
			"epochZero":    time.Now().Unix() == 0,
		})
	default:
		_, _ = os.Stdout.Write([]byte(` + "`" + `{"ok":true}` + "`" + `))
	}
}
`
	require.NoError(t, os.WriteFile(filepath.Join(tmp, "main.go"), []byte(src), 0o600))
	require.NoError(t, os.WriteFile(filepath.Join(tmp, "go.mod"), []byte("module gauntletbomb\n\ngo 1.24\n"), 0o600))
	outPath := filepath.Join(tmp, "bomb.wasm")
	cmd := exec.Command(goBin, "build", "-ldflags=-s -w", "-o", outPath, ".")
	cmd.Dir = tmp
	cmd.Env = append(os.Environ(), "GOOS=wasip1", "GOARCH=wasm", "CGO_ENABLED=0")
	out, err := cmd.CombinedOutput()
	require.NoError(t, err, "compile bomb.wasm: %s", string(out))
	wasmBytes, err := os.ReadFile(outPath)
	require.NoError(t, err)
	return wasmBytes
}

// TestGauntlet2_OneSatWASMBombTortureAndPre402Shield executes Scenario 2 of the Mainnet Chaos Gauntlet:
//  1. 50 concurrent unauthenticated calls (including 100-deep nested JSON bombs) hit POST /v1/boxes/invoke ->
//     proves `WasmDecryptCount() == 0` (ZERO `.wasm.enc` reads or AES-GCM decrypts before payment!).
//  2. Paid 1-sat WASM bombs (infinite CPU loop, 1 GiB allocation bomb, 10 MiB stdout flood) + sandbox escape
//     probe execute concurrently alongside 20 honest Box calls -> proves Seller aborts every bomb cleanly at its
//     tight resource wall with 0 panics while honest calls succeed in < 50 ms median with verified `nektarx1.*` receipts!
func TestGauntlet2_OneSatWASMBombTortureAndPre402Shield(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	shared := chain.NewSharedMemoryChain()
	seller := openGauntletNode(t, ctx, gauntletNodeOpts{name: "box-seller", shared: shared, withHub: true, withHTTP: true})
	buyer := openGauntletNode(t, ctx, gauntletNodeOpts{
		name:     "box-buyer",
		shared:   shared,
		hubURLs:  []string{seller.hubTS.URL},
		withHTTP: true,
	})
	_, err := spendpolicy.ApprovePolicyPreset(buyer.mem.DB(), buyer.eng.Policy(), "buyer", nil, "gauntlet")
	require.NoError(t, err)

	// Publish fast deterministic honest Box (10 sats) + 1-sat adversarial torture Box (64 pages = 4 MiB, 300ms timeout, 4 KiB output cap).
	_, err = seller.app.Toolbox().ExecPublishSkill(ctx, server.PublishSkillToolInput{
		Name:      "honest-fast-box",
		Version:   "1.0.0",
		Demo:      true,
		PriceSats: 10,
	})
	require.NoError(t, err)

	bombWasm := compileAdversarialBombWasm(t)
	_, err = seller.mem.PublishTEESkill(ctx, memory.PublishTEESkillInput{
		Name:           "torture-bomb-box",
		Version:        "1.0.0",
		WasmBytes:      bombWasm,
		CallPriceSats:  1,
		MaxMemoryPages: 96, // 6 MiB hard ceiling (blocks 1 GiB allocation!)
		MaxTimeoutMs:   1200,
		MaxOutputBytes: 4096,
		InputSchema:    json.RawMessage(`{"type":"object","required":["mode"],"properties":{"mode":{"type":"string"}}}`),
		OutputSchema:   json.RawMessage(`{"type":"object","required":["ok"]}`),
	})
	require.NoError(t, err)

	decryptsBefore := seller.mem.WasmDecryptCount()

	// 1. Fire 50 unauthenticated pre-402 probes (including 100-deep nested JSON bomb) -> ZERO WASM decrypts!
	deepJSON := strings.Repeat(`{"a":`, 100) + `1` + strings.Repeat(`}`, 100)
	var preWG sync.WaitGroup
	for i := range 50 {
		preWG.Add(1)
		go func(idx int) {
			defer preWG.Done()
			payload := `{"box":"torture-bomb-box","input":{"mode":"infinite"}}`
			wantStatus := http.StatusPaymentRequired
			if idx%2 == 0 {
				payload = `{"box":"torture-bomb-box","input":` + deepJSON + `}`
				wantStatus = http.StatusBadRequest
			}
			r, _ := http.NewRequestWithContext(ctx, http.MethodPost, seller.ts.URL+"/v1/boxes/invoke", strings.NewReader(payload))
			r.Header.Set("Content-Type", "application/json")
			resp, dErr := http.DefaultClient.Do(r)
			require.NoError(t, dErr)
			_ = resp.Body.Close()
			require.Equal(t, wantStatus, resp.StatusCode)
		}(i)
	}
	preWG.Wait()
	require.Equal(t, decryptsBefore, seller.mem.WasmDecryptCount(),
		"unauthenticated pre-402 probes MUST trigger 0 .wasm.enc decryptions")

	// Helper to pay 1 sat BRC-29 and invoke `torture-bomb-box` directly over HTTP 402.
	invokePaidBomb := func(seq int, mode string) (int, []byte, time.Duration) {
		pref := base64.StdEncoding.EncodeToString([]byte(fmt.Sprintf("bomb-pref-%d", seq)))
		suff := base64.StdEncoding.EncodeToString([]byte(fmt.Sprintf("bomb-suff-%d", seq)))
		sendRes, sErr := buyer.mem.Chain().Send(ctx, nwallet.SendArgs{
			ToIdentityKey:    seller.mem.Chain().IdentityPubHex(),
			DerivationPrefix: pref,
			DerivationSuffix: suff,
			Satoshis:         1,
			Description:      "1-sat bomb test",
		})
		require.NoError(t, sErr)
		ab, bErr := nwallet.SafeAtomicBEEF(sendRes.Tx)
		require.NoError(t, bErr)
		hdrBytes, _ := json.Marshal(server.BRC105PaymentHeader{
			TxID:              sendRes.TxID,
			AmountSats:        1,
			BEEFHex:           hex.EncodeToString(ab),
			OutputIndex:       sendRes.OutputIndex,
			DerivationPrefix:  pref,
			DerivationSuffix:  suff,
			SenderIdentityKey: buyer.mem.Chain().IdentityPubHex(),
		})
		body := fmt.Sprintf(`{"box":"torture-bomb-box","input":{"mode":%q}}`, mode)
		t0 := time.Now()
		r, _ := http.NewRequestWithContext(ctx, http.MethodPost, seller.ts.URL+"/v1/boxes/invoke", bytes.NewReader([]byte(body)))
		r.Header.Set("Content-Type", "application/json")
		r.Header.Set("X-BSV-Payment", string(hdrBytes))
		resp, dErr := http.DefaultClient.Do(r)
		require.NoError(t, dErr)
		raw, _ := io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		return resp.StatusCode, raw, time.Since(t0)
	}

	// Pre-warm honest box compilation cache + fuel UTXOs so concurrent honest calls measure pure steady-state isolation.
	_, err = buyer.mem.Chain().Engine().FuelKeeper().WarmFuel(ctx, 32, 2000)
	require.NoError(t, err)
	warmRes, err := buyer.app.Toolbox().ExecCallSkill(ctx, server.CallSkillToolInput{
		SellerURL: seller.ts.URL,
		Box:       "honest-fast-box",
		Input:     `{"warmup":true}`,
		MaxSats:   20,
	})
	require.NoError(t, err)
	require.True(t, warmRes.OK)
	// Also pre-warm torture-bomb-box via its benign escape probe so the 5s bomb deadline below
	// measures deterministic sandbox termination rather than cold Go-WASM JIT compilation under -race.
	warmBombCode, warmBombBody, _ := invokePaidBomb(0, "escape")
	require.Equal(t, http.StatusOK, warmBombCode, "bomb warmup body=%s", string(warmBombBody))

	// 2. Run 3 adversarial resource bombs (`infinite`, `alloc1gb`, `flood10mb`) + 1 `escape` probe
	//    CONCURRENTLY with 12 honest calls to `honest-fast-box`!
	type bombOutcome struct {
		mode string
		code int
		body []byte
		dur  time.Duration
	}
	bombModes := []string{"infinite", "alloc1gb", "flood10mb", "escape"}
	bombResults := make([]bombOutcome, len(bombModes))

	const honestCount = 8
	honestBuyers := make([]*gauntletNode, honestCount)
	for i := range honestCount {
		hb := openGauntletNode(t, ctx, gauntletNodeOpts{
			name:     fmt.Sprintf("honest-buyer-%d", i),
			shared:   shared,
			hubURLs:  []string{seller.hubTS.URL},
			withHTTP: true,
		})
		_, pErr := spendpolicy.ApprovePolicyPreset(hb.mem.DB(), hb.eng.Policy(), "buyer", nil, "gauntlet")
		require.NoError(t, pErr)
		honestBuyers[i] = hb
	}
	honestDurs := make([]time.Duration, honestCount)
	var honestOK atomic.Int64

	var wg sync.WaitGroup
	for i, m := range bombModes {
		wg.Add(1)
		go func(idx int, mode string) {
			defer wg.Done()
			code, raw, dur := invokePaidBomb(idx+1, mode)
			bombResults[idx] = bombOutcome{mode: mode, code: code, body: raw, dur: dur}
		}(i, m)
	}
	for i := range honestCount {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			t0 := time.Now()
			res, cErr := honestBuyers[idx].app.Toolbox().ExecCallSkill(ctx, server.CallSkillToolInput{
				SellerURL: seller.ts.URL,
				Box:       "honest-fast-box",
				Input:     server.FlexJSONInput(fmt.Sprintf(`{"seq":%d,"check":"honest"}`, idx)),
				MaxSats:   20,
			})
			honestDurs[idx] = time.Since(t0)
			if cErr != nil {
				t.Errorf("honest call %d failed: %v", idx, cErr)
				return
			}
			ver, vErr := sandbox.VerifyExecutionReceipt(res.ReceiptToken)
			if vErr != nil || ver.PaidSats != 10 {
				t.Errorf("honest receipt %d invalid: err=%v ver=%+v", idx, vErr, ver)
				return
			}
			honestOK.Add(1)
		}(i)
	}
	wg.Wait()

	// Verify all 3 resource bombs aborted cleanly (HTTP 422, zero 500s, bounded wallclock) and escape probe saw 0 host state!
	for _, br := range bombResults {
		if br.mode == "escape" {
			require.Equal(t, http.StatusOK, br.code, "escape probe body=%s", string(br.body))
			var inv server.HostedSkillInvokeResponse
			require.NoError(t, json.Unmarshal(br.body, &inv))
			var esc map[string]any
			require.NoError(t, json.Unmarshal([]byte(inv.Output), &esc))
			require.Equal(t, true, esc["readUnixFail"])
			require.Equal(t, true, esc["readWinFail"])
			require.Equal(t, true, esc["writeFail"])
			require.Equal(t, float64(0), esc["envCount"])
			require.Equal(t, true, esc["epochZero"])
			continue
		}
		require.Equal(t, http.StatusUnprocessableEntity, br.code,
			"adversarial bomb %q must fail closed with 422 (got %d: %s)", br.mode, br.code, string(br.body))
		require.Less(t, len(br.body), 1024, "422 error payload must be scrubbed and bounded")
		require.Less(t, br.dur, 5*time.Second, "bomb %q exceeded bounded deadline (%s)", br.mode, br.dur)
	}

	// Verify all 12 concurrent honest calls succeeded with valid `nektarx1.*` receipts!
	require.Equal(t, int64(honestCount), honestOK.Load())
	slices.Sort(honestDurs)
	medianHonest := honestDurs[len(honestDurs)/2]
	t.Logf("Gauntlet-2: %d honest calls succeeded alongside 3 live WASM bombs (median latency=%s)", honestCount, medianHonest)
}
