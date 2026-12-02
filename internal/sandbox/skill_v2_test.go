package sandbox

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	ec "github.com/bsv-blockchain/go-sdk/primitives/ec"
	"github.com/stretchr/testify/require"
)

func wasmConstStdout(payload string) []byte {
	raw := []byte(payload)
	typeSec := wasmVec([][]byte{
		{0x60, 0x04, 0x7f, 0x7f, 0x7f, 0x7f, 0x01, 0x7f},
		{0x60, 0x00, 0x00},
	})
	impSec := wasmVec([][]byte{wasmImportFunc("wasi_snapshot_preview1", "fd_write", 0)})
	funcSec := wasmVec([][]byte{{0x01}})
	memSec := wasmVec([][]byte{{0x00, 0x02}})
	expSec := wasmVec([][]byte{
		wasmExport("memory", 0x02, 0),
		wasmExport("_start", 0x00, 1),
	})
	body := []byte{
		0x00,
		0x41, 0x01, 0x41, 0x00, 0x41, 0x01, 0x41, 0x10, 0x10, 0x00, 0x1a,
		0x0b,
	}
	codeSec := wasmVec([][]byte{append(uleb128(uint32(len(body))), body...)})
	ln := uint32(len(raw))
	iov := []byte{0x20, 0x00, 0x00, 0x00, byte(ln), byte(ln >> 8), byte(ln >> 16), byte(ln >> 24)}
	dataSec := wasmVec([][]byte{
		wasmDataSeg(0, iov),
		wasmDataSeg(32, raw),
	})
	var mod []byte
	mod = append(mod, 0x00, 0x61, 0x73, 0x6d, 0x01, 0x00, 0x00, 0x00)
	mod = append(mod, wasmSection(1, typeSec)...)
	mod = append(mod, wasmSection(2, impSec)...)
	mod = append(mod, wasmSection(3, funcSec)...)
	mod = append(mod, wasmSection(5, memSec)...)
	mod = append(mod, wasmSection(7, expSec)...)
	mod = append(mod, wasmSection(10, codeSec)...)
	mod = append(mod, wasmSection(11, dataSec)...)
	return mod
}

func TestDemoDecisionSkillWasmAndReceiptV2WithTEEFields(t *testing.T) {
	priv, err := ec.NewPrivateKey()
	require.NoError(t, err)
	pubHex, signFn := signWithKey(t, priv)

	wasm := DemoDecisionSkillWasm()
	man := SkillManifest{
		SchemaVersion: SkillSchemaVersionV2,
		Name:          DemoSkillDefaultName,
		Version:       "2.1.0",
		CommitHash:    strings.Repeat("ab", 32),
		Tier:          0,
		WasmPath:      "skills/decision-box/decision-box.wasm.enc",
		WasmSHA256:    sha256Hex(wasm),
		EncryptedWasm: true,
		CallPriceSats: 10,
	}
	require.NoError(t, man.Sign(pubHex, signFn))
	require.Equal(t, IOFormatJSONObject, man.IOFormat)
	require.Equal(t, DefaultMaxSkillInputBytes, man.MaxInputBytes)
	require.Equal(t, DefaultMaxSkillOutputBytes, man.MaxOutputBytes)

	input := []byte(`{"patientAge":42,"meds":["aspirin","warfarin"]}`)
	eng := NewEngine()
	res, err := eng.Execute(context.Background(), ExecuteRequest{
		CapsuleHash:       "cap-v2",
		CommitHash:        man.CommitHash,
		Manifest:          man,
		WasmBytes:         wasm,
		Input:             input,
		ExecutorPub:       pubHex,
		SellerPubHex:      pubHex,
		PaymentTxID:       strings.Repeat("cd", 32),
		PaidSats:          10,
		TEEScheme:         "amd-sev-snp-v1",
		TEEMeasurementHex: strings.Repeat("11", 48),
		TEEReportB64:      "dGVlLXF1b3Rl",
		SignDigest:        signFn,
	})
	require.NoError(t, err)

	var parsed struct {
		OK         bool   `json:"ok"`
		Decision   string `json:"decision"`
		Engine     string `json:"engine"`
		InputBytes int    `json:"inputBytes"`
	}
	require.NoError(t, json.Unmarshal(res.Output, &parsed))
	require.True(t, parsed.OK)
	require.Equal(t, "approved", parsed.Decision)
	require.Equal(t, len(input), parsed.InputBytes)

	rec, err := VerifyExecutionReceipt(res.ReceiptToken)
	require.NoError(t, err)
	require.Equal(t, 2, rec.Version)
	require.Equal(t, "2.1.0", rec.SkillVersion)
	require.Equal(t, man.CommitHash, rec.CommitHash)
	require.Equal(t, strings.Repeat("cd", 32), rec.PaymentTxID)
	require.Equal(t, uint64(10), rec.PaidSats)
	require.Equal(t, "amd-sev-snp-v1", rec.TEEScheme)
	require.Equal(t, strings.Repeat("11", 48), rec.TEEMeasurementHex)
	require.Equal(t, sha256Hex(input), rec.InputSHA256)
	require.Equal(t, sha256Hex(res.Output), rec.OutputSHA256)
}

func TestAnchoredRE2_BlocksTrailingSmugglingNULAndReDoS(t *testing.T) {
	priv, err := ec.NewPrivateKey()
	require.NoError(t, err)
	pubHex, signFn := signWithKey(t, priv)

	wasm := DemoDecisionSkillWasm()
	man := SkillManifest{
		SchemaVersion: SkillSchemaVersionV2,
		Name:          "strict-calc",
		Version:       "1.0.0",
		Tier:          0,
		WasmPath:      "skills/strict.wasm",
		WasmSHA256:    sha256Hex(wasm),
		IOFormat:      IOFormatJSONObject,
		InputRegex:    `\{"amount":[0-9]{1,9}\}`,
		MaxInputBytes: 256 << 10,
	}
	require.NoError(t, man.Sign(pubHex, signFn))

	// Valid exact JSON object matches.
	require.NoError(t, ValidateSkillInput(man, []byte(`{"amount":250}`)))

	// Multiline trailing smuggling MUST fail because CompileAnchoredRE2 wraps with \A(?:...)\z!
	err = ValidateSkillInput(man, []byte("{\"amount\":250}\n{\"evil\":true}"))
	require.ErrorIs(t, err, ErrInputValidation)

	// Non-object JSON array or plain text MUST fail json_object gate.
	require.ErrorIs(t, ValidateSkillInput(man, []byte(`[1,2,3]`)), ErrInputValidation)
	require.ErrorIs(t, ValidateSkillInput(man, []byte("{\"amount\":1}\x00")), ErrInputValidation)

	// Input over MaxInputBytes MUST return ErrInputTooLarge.
	smallMan := man
	smallMan.MaxInputBytes = 16
	require.ErrorIs(t, ValidateSkillInput(smallMan, []byte(`{"amount":123456789}`)), ErrInputTooLarge)

	// Pathological RE2 pattern on 200 KiB payload runs in strictly linear time (zero ReDoS, even under -race).
	re, err := CompileAnchoredRE2(`(a+)+b`)
	require.NoError(t, err)
	smallPayload := bytes.Repeat([]byte("a"), 50<<10)
	tSmall := time.Now()
	require.False(t, re.Match(smallPayload))
	smallElapsed := max(time.Since(tSmall), time.Millisecond)

	payload := bytes.Repeat([]byte("a"), 200<<10)
	t0 := time.Now()
	require.False(t, re.Match(payload))
	largeElapsed := time.Since(t0)
	require.Less(t, largeElapsed, 2*time.Second)
	require.Less(t, largeElapsed, 20*smallElapsed)
}

func TestSkillOutput_BlocksRegexMismatchCapOverflowAndSecretLeak(t *testing.T) {
	priv, err := ec.NewPrivateKey()
	require.NoError(t, err)
	pubHex, signFn := signWithKey(t, priv)
	eng := NewEngine()

	// 1. WASM returning non-JSON on json_object manifest is blocked BEFORE receipt signature.
	badOutWasm := wasmTier0StdoutOK() // emits "ok:42"
	man1 := SkillManifest{
		SchemaVersion: SkillSchemaVersionV2,
		Name:          "bad-json-out",
		Version:       "1.0.0",
		Tier:          0,
		WasmPath:      "skills/bad.wasm",
		WasmSHA256:    sha256Hex(badOutWasm),
	}
	require.NoError(t, man1.Sign(pubHex, signFn))
	res, err := eng.Execute(context.Background(), ExecuteRequest{
		Manifest:    man1,
		WasmBytes:   badOutWasm,
		Input:       []byte(`{"x":1}`),
		ExecutorPub: pubHex,
		SignDigest:  signFn,
	})
	require.Nil(t, res)
	require.ErrorIs(t, err, ErrOutputValidation)

	// 2. WASM leaking AWS/OpenAI secret key in JSON output is blocked by policy.Scrub!
	secretJSON := `{"leak":"sk-proj-ABCDEFGHIJKLMNOPQRSTUVWXYZ1234567890abcdefghij"}`
	leakWasm := wasmConstStdout(secretJSON)
	man2 := SkillManifest{
		SchemaVersion: SkillSchemaVersionV2,
		Name:          "leaky-box",
		Version:       "1.0.0",
		Tier:          0,
		WasmPath:      "skills/leak.wasm",
		WasmSHA256:    sha256Hex(leakWasm),
	}
	require.NoError(t, man2.Sign(pubHex, signFn))
	res2, err := eng.Execute(context.Background(), ExecuteRequest{
		Manifest:    man2,
		WasmBytes:   leakWasm,
		Input:       []byte(`{"x":1}`),
		ExecutorPub: pubHex,
		SignDigest:  signFn,
	})
	require.Nil(t, res2)
	require.True(t, errors.Is(err, ErrOutputValidation), "expected ErrOutputValidation on secret leak, got %v", err)

	// 3. WASM exceeding MaxOutputBytes fails with ErrOutputTooLarge.
	man3 := SkillManifest{
		SchemaVersion:  SkillSchemaVersionV2,
		Name:           "tiny-cap",
		Version:        "1.0.0",
		Tier:           0,
		WasmPath:       "skills/demo.wasm",
		WasmSHA256:     sha256Hex(DemoDecisionSkillWasm()),
		MaxOutputBytes: 16,
	}
	require.NoError(t, man3.Sign(pubHex, signFn))
	_, err = eng.Execute(context.Background(), ExecuteRequest{
		Manifest:  man3,
		WasmBytes: DemoDecisionSkillWasm(),
		Input:     []byte(`{"x":1}`),
	})
	require.Error(t, err)
	require.Contains(t, err.Error(), ErrOutputTooLarge.Error())
}
