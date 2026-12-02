package sandbox

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	ec "github.com/bsv-blockchain/go-sdk/primitives/ec"
)

// minimalWasmStartModule builds a minimal valid WASM 1.0 binary exporting
// memory (1 page) and _start () -> () with the provided function body bytecode
// (excluding the leading local-count byte and trailing 0x0b end opcode).
func minimalWasmStartModule(bodyOps []byte) []byte {
	var out []byte
	out = append(out, 0x00, 0x61, 0x73, 0x6d, 0x01, 0x00, 0x00, 0x00) // magic + v1

	// Type section (1): 1 func type () -> ()
	out = append(out, 0x01, 0x04, 0x01, 0x60, 0x00, 0x00)
	// Function section (3): 1 func of type 0
	out = append(out, 0x03, 0x02, 0x01, 0x00)
	// Memory section (5): 1 memory, min=1 page
	out = append(out, 0x05, 0x03, 0x01, 0x00, 0x01)
	// Export section (7): "memory" (mem 0), "_start" (func 0)
	expPayload := []byte{
		0x02,
		0x06, 'm', 'e', 'm', 'o', 'r', 'y', 0x02, 0x00,
		0x06, '_', 's', 't', 'a', 'r', 't', 0x00, 0x00,
	}
	out = append(out, 0x07, byte(len(expPayload)))
	out = append(out, expPayload...)

	// Code section (10): 1 body = [0x00 locals, bodyOps..., 0x0b end]
	body := make([]byte, 0, len(bodyOps)+2)
	body = append(body, 0x00) // 0 locals
	body = append(body, bodyOps...)
	body = append(body, 0x0b) // end
	codePayload := append([]byte{0x01, byte(len(body))}, body...)
	out = append(out, 0x0a, byte(len(codePayload)))
	out = append(out, codePayload...)
	return out
}

func makeBattleManifest(t *testing.T, name string, wasm []byte, maxMemPages uint32, maxTimeoutMs int64, maxOut uint32) (SkillManifest, func([]byte) ([]byte, error), string) {
	t.Helper()
	priv, err := ec.NewPrivateKey()
	if err != nil {
		t.Fatalf("NewPrivateKey: %v", err)
	}
	pubHex, signFn := signWithKey(t, priv)
	m := SkillManifest{
		SchemaVersion:  SkillSchemaVersionV2,
		Name:           name,
		Version:        "1.0.0",
		Tier:           0,
		Entrypoint:     "_start",
		WasmPath:       "skills/" + name + "/" + name + ".wasm",
		WasmSHA256:     sha256Hex(wasm),
		MaxMemoryPages: maxMemPages,
		MaxTimeoutMs:   maxTimeoutMs,
		MaxInputBytes:  64 * 1024,
		MaxOutputBytes: maxOut,
		IOFormat:       IOFormatJSONObject,
	}
	if err := m.Sign(pubHex, signFn); err != nil {
		t.Fatalf("Sign(%s): %v", name, err)
	}
	return m, signFn, pubHex
}

func TestBattle_RealCompiledGoWASISkill(t *testing.T) {
	if _, err := exec.LookPath("go"); err != nil {
		t.Skip("go toolchain not in PATH")
	}
	tmp := t.TempDir()
	src := `package main

import (
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"io"
	"os"
	"time"
)

type req struct {
	Score int    ` + "`json:\"score\"`" + `
	Probe string ` + "`json:\"probe,omitempty\"`" + `
}

func main() {
	raw, err := io.ReadAll(os.Stdin)
	if err != nil {
		os.Exit(2)
	}
	var r req
	if err := json.Unmarshal(raw, &r); err != nil {
		os.Exit(3)
	}
	if r.Probe == "escape" {
		_, readUnixErr := os.ReadFile("/etc/passwd")
		_, readWinErr := os.ReadFile("C:\\Windows\\win.ini")
		writeErr := os.WriteFile("/tmp/nektar_escape_probe", []byte("x"), 0o600)
		var rnd [8]byte
		_, _ = rand.Read(rnd[:])
		out := map[string]any{
			"ok":            true,
			"readUnixFail":  readUnixErr != nil,
			"readWinFail":   readWinErr != nil,
			"writeFail":     writeErr != nil,
			"envCount":      len(os.Environ()),
			"unixZero":      time.Now().Unix() == 0,
			"randHex":       hex.EncodeToString(rnd[:]),
		}
		_ = json.NewEncoder(os.Stdout).Encode(out)
		return
	}
	decision := "reject"
	if r.Score >= 70 {
		decision = "approve"
	}
	_ = json.NewEncoder(os.Stdout).Encode(map[string]any{
		"ok":       true,
		"decision": decision,
		"score":    r.Score,
	})
}
`
	if err := os.WriteFile(filepath.Join(tmp, "main.go"), []byte(src), 0o600); err != nil {
		t.Fatalf("write main.go: %v", err)
	}
	if err := os.WriteFile(filepath.Join(tmp, "go.mod"), []byte("module battlewasm\n\ngo 1.24\n"), 0o600); err != nil {
		t.Fatalf("write go.mod: %v", err)
	}
	wasmPath := filepath.Join(tmp, "skill.wasm")
	cmd := exec.Command("go", "build", "-o", wasmPath, ".")
	cmd.Dir = tmp
	cmd.Env = append(os.Environ(), "GOOS=wasip1", "GOARCH=wasm", "CGO_ENABLED=0")
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("compile real Go wasip1 binary: %v\n%s", err, string(out))
	}
	wasmBytes, err := os.ReadFile(wasmPath)
	if err != nil {
		t.Fatalf("read compiled wasm: %v", err)
	}
	t.Logf("compiled real Go wasip1 binary: %d bytes", len(wasmBytes))

	// Go wasip1 runtime needs ~16-32 MiB linear memory (512 pages = 32 MiB) for its allocator/GC.
	m, signFn, pubHex := makeBattleManifest(t, "real-go-wasi-decision", wasmBytes, 512, 5000, 64*1024)
	eng := NewEngine()

	// 1. Normal business decision call
	res, err := eng.Execute(context.Background(), ExecuteRequest{
		CapsuleHash: "battle-cap",
		Manifest:    m,
		WasmBytes:   wasmBytes,
		Input:       []byte(`{"score":88}`),
		ExecutorPub: pubHex,
		SignDigest:  signFn,
	})
	if err != nil {
		t.Fatalf("Execute(real Go WASM): %v", err)
	}
	var got map[string]any
	if err := json.Unmarshal(res.Output, &got); err != nil {
		t.Fatalf("decode output %q: %v", string(res.Output), err)
	}
	if got["decision"] != "approve" {
		t.Fatalf("expected decision=approve, got %v", got)
	}
	if res.ReceiptToken == "" {
		t.Fatalf("expected signed nektarx1.* receipt")
	}

	// 2. Host-escape & determinism probe inside Tier-0 WASI sandbox
	escRes, err := eng.Execute(context.Background(), ExecuteRequest{
		CapsuleHash: "battle-cap",
		Manifest:    m,
		WasmBytes:   wasmBytes,
		Input:       []byte(`{"score":50,"probe":"escape"}`),
		ExecutorPub: pubHex,
		SignDigest:  signFn,
	})
	if err != nil {
		t.Fatalf("Execute(escape probe): %v", err)
	}
	var esc map[string]any
	if err := json.Unmarshal(escRes.Output, &esc); err != nil {
		t.Fatalf("decode escape output %q: %v", string(escRes.Output), err)
	}
	if esc["readUnixFail"] != true || esc["readWinFail"] != true || esc["writeFail"] != true {
		t.Fatalf("WASI filesystem isolation breached: %v", esc)
	}
	if esc["envCount"] != float64(0) {
		t.Fatalf("expected 0 host env vars exposed, got %v", esc["envCount"])
	}
	if esc["unixZero"] != true {
		t.Fatalf("expected deterministic Tier-0 zero clock, got %v", esc["unixZero"])
	}
	if esc["randHex"] != "0000000000000000" {
		t.Fatalf("expected deterministic Tier-0 zero rand, got %v", esc["randHex"])
	}
}

func TestBattle_InfiniteLoopTimeout(t *testing.T) {
	// (loop (br 0)) => 0x03 0x40 0x0c 0x00 0x0b
	loopWasm := minimalWasmStartModule([]byte{0x03, 0x40, 0x0c, 0x00, 0x0b})
	m, signFn, pubHex := makeBattleManifest(t, "hostile-loop", loopWasm, 4, 150, 4096)
	eng := NewEngine()

	start := time.Now()
	_, err := eng.Execute(context.Background(), ExecuteRequest{
		CapsuleHash: "loop-cap",
		Manifest:    m,
		WasmBytes:   loopWasm,
		Input:       []byte(`{"x":1}`),
		ExecutorPub: pubHex,
		SignDigest:  signFn,
	})
	elapsed := time.Since(start)
	if err == nil || !strings.Contains(err.Error(), "exceeded timeout") {
		t.Fatalf("expected timeout error for infinite loop, got: %v", err)
	}
	if elapsed > 3*time.Second {
		t.Fatalf("infinite loop cancellation took too long: %v", elapsed)
	}

	// Verify Engine remains healthy after cancelling a runaway guest.
	demo := DemoDecisionSkillWasm()
	dm, dSign, dPub := makeBattleManifest(t, "post-loop-demo", demo, 16, 2000, 4096)
	if _, err := eng.Execute(context.Background(), ExecuteRequest{
		CapsuleHash: "ok-cap",
		Manifest:    dm,
		WasmBytes:   demo,
		Input:       []byte(`{"ok":true}`),
		ExecutorPub: dPub,
		SignDigest:  dSign,
	}); err != nil {
		t.Fatalf("engine unhealthy after timeout cancel: %v", err)
	}
}

func TestBattle_MemoryBombOOMCap(t *testing.T) {
	// Attempt memory.grow(1024 pages = 64 MiB); if it returns -1 (denied), trap via unreachable.
	// i32.const 1024 (LEB128: 0x41 0x80 0x08)
	// memory.grow 0 (0x40 0x00)
	// i32.const -1 (0x41 0x7f)
	// i32.eq (0x46)
	// if (0x04 0x40) unreachable (0x00) end (0x0b)
	bombWasm := minimalWasmStartModule([]byte{
		0x41, 0x80, 0x08, // i32.const 1024
		0x40, 0x00, // memory.grow 0
		0x41, 0x7f, // i32.const -1
		0x46,       // i32.eq
		0x04, 0x40, // if (void)
		0x00, // unreachable (proves grow returned -1)
		0x0b, // end if
	})
	m, signFn, pubHex := makeBattleManifest(t, "hostile-oom", bombWasm, 4, 2000, 4096)
	eng := NewEngine()

	_, err := eng.Execute(context.Background(), ExecuteRequest{
		CapsuleHash: "oom-cap",
		Manifest:    m,
		WasmBytes:   bombWasm,
		Input:       []byte(`{"a":1}`),
		ExecutorPub: pubHex,
		SignDigest:  signFn,
	})
	if err == nil || !strings.Contains(err.Error(), "unreachable") {
		t.Fatalf("expected memory.grow to be denied (-1 -> unreachable trap), got: %v", err)
	}
}

func TestBattle_TrapsAndMalformedBinaries(t *testing.T) {
	eng := NewEngine()
	cases := []struct {
		name string
		wasm []byte
	}{
		{name: "unreachable-trap", wasm: minimalWasmStartModule([]byte{0x00})},
		{name: "div-by-zero", wasm: minimalWasmStartModule([]byte{0x41, 0x01, 0x41, 0x00, 0x6d, 0x1a})},
		{name: "stack-overflow", wasm: minimalWasmStartModule([]byte{0x10, 0x00})}, // call 0 infinitely
		{name: "garbage-bytes", wasm: []byte("not-a-wasm-binary-at-all")},
		{name: "truncated-header", wasm: []byte{0x00, 0x61, 0x73, 0x6d, 0x01}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			m, signFn, pubHex := makeBattleManifest(t, tc.name, tc.wasm, 4, 2000, 4096)
			_, err := eng.Execute(context.Background(), ExecuteRequest{
				CapsuleHash: "trap-cap",
				Manifest:    m,
				WasmBytes:   tc.wasm,
				Input:       []byte(`{"x":1}`),
				ExecutorPub: pubHex,
				SignDigest:  signFn,
			})
			if err == nil {
				t.Fatalf("%s: expected error, got nil", tc.name)
			}
		})
	}
}

func TestBattle_HighConcurrencyMixedLoad(t *testing.T) {
	eng := NewEngine()
	demo := DemoDecisionSkillWasm()
	dm, dSign, dPub := makeBattleManifest(t, "conc-demo", demo, 16, 5000, 64*1024)

	trap := minimalWasmStartModule([]byte{0x00})
	tm, tSign, tPub := makeBattleManifest(t, "conc-trap", trap, 4, 2000, 4096)

	loop := minimalWasmStartModule([]byte{0x03, 0x40, 0x0c, 0x00, 0x0b})
	lm, lSign, lPub := makeBattleManifest(t, "conc-loop", loop, 4, 100, 4096)

	const workers = 64
	var okCount, trapErrCount, timeoutErrCount, badInErrCount atomic.Int64
	var unexpectedErr atomic.Pointer[error]

	var wg sync.WaitGroup
	wg.Add(workers)
	for i := range workers {
		go func(idx int) {
			defer wg.Done()
			switch idx % 4 {
			case 0:
				var nonce [8]byte
				_, _ = rand.Read(nonce[:])
				in, _ := json.Marshal(map[string]any{"worker": idx, "n": len(nonce)})
				res, err := eng.Execute(context.Background(), ExecuteRequest{
					CapsuleHash: "conc-cap",
					Manifest:    dm,
					WasmBytes:   demo,
					Input:       in,
					ExecutorPub: dPub,
					SignDigest:  dSign,
				})
				if err != nil {
					unexpectedErr.CompareAndSwap(nil, &err)
					return
				}
				if res.ReceiptToken == "" {
					e := errors.New("missing receipt token")
					unexpectedErr.CompareAndSwap(nil, &e)
					return
				}
				okCount.Add(1)
			case 1:
				_, err := eng.Execute(context.Background(), ExecuteRequest{
					CapsuleHash: "conc-cap",
					Manifest:    tm,
					WasmBytes:   trap,
					Input:       []byte(`{"k":1}`),
					ExecutorPub: tPub,
					SignDigest:  tSign,
				})
				if err != nil {
					trapErrCount.Add(1)
				}
			case 2:
				_, err := eng.Execute(context.Background(), ExecuteRequest{
					CapsuleHash: "conc-cap",
					Manifest:    lm,
					WasmBytes:   loop,
					Input:       []byte(`{"k":1}`),
					ExecutorPub: lPub,
					SignDigest:  lSign,
				})
				if err != nil && strings.Contains(err.Error(), "exceeded timeout") {
					timeoutErrCount.Add(1)
				}
			case 3:
				_, err := eng.Execute(context.Background(), ExecuteRequest{
					CapsuleHash: "conc-cap",
					Manifest:    dm,
					WasmBytes:   demo,
					Input:       []byte(`not-json`),
					ExecutorPub: dPub,
					SignDigest:  dSign,
				})
				if errors.Is(err, ErrInputValidation) {
					badInErrCount.Add(1)
				}
			}
		}(i)
	}
	wg.Wait()

	if ep := unexpectedErr.Load(); ep != nil {
		t.Fatalf("unexpected error in valid worker: %v", *ep)
	}
	if okCount.Load() != 16 || trapErrCount.Load() != 16 || timeoutErrCount.Load() != 16 || badInErrCount.Load() != 16 {
		t.Fatalf("unexpected counts: ok=%d trap=%d timeout=%d badIn=%d (want 16 each)",
			okCount.Load(), trapErrCount.Load(), timeoutErrCount.Load(), badInErrCount.Load())
	}
}
