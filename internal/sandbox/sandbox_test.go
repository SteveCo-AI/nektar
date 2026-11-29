package sandbox

import (
	"context"
	"encoding/hex"
	"os"
	"path/filepath"
	"testing"

	ec "github.com/bsv-blockchain/go-sdk/primitives/ec"
	"github.com/stretchr/testify/require"

	"github.com/kryptokrates/nektar/internal/policy"
)

// Minimal valid WASM binary helpers (hand-encoded standard WebAssembly 1.0 binary format).
// 1. wasmTier0Hello: imports wasi fd_write(fd=1, iov=0..8, len=1, nwritten=16) and writes "ok:42" to stdout.
func wasmTier0StdoutOK() []byte {
	return []byte{
		0x00, 0x61, 0x73, 0x6d, 0x01, 0x00, 0x00, 0x00, // magic + version
		// Type section (id=1): type0=(i32,i32,i32,i32)->(i32), type1=()->()
		0x01, 0x0c, 0x02,
		0x60, 0x04, 0x7f, 0x7f, 0x7f, 0x7f, 0x01, 0x7f,
		0x60, 0x00, 0x00,
		// Import section (id=2): wasi_snapshot_preview1.fd_write : func type0
		0x02, 0x23, 0x01,
		0x16, 'w', 'a', 's', 'i', '_', 's', 'n', 'a', 'p', 's', 'h', 'o', 't', '_', 'p', 'r', 'e', 'v', 'i', 'e', 'w', '1',
		0x08, 'f', 'd', '_', 'w', 'r', 'i', 't', 'e',
		0x00, 0x00,
		// Function section (id=3): func 1 has type1
		0x03, 0x02, 0x01, 0x01,
		// Memory section (id=5): 1 page min
		0x05, 0x03, 0x01, 0x00, 0x01,
		// Export section (id=7): export "memory" mem 0, export "_start" func 1
		0x07, 0x13, 0x02,
		0x06, 'm', 'e', 'm', 'o', 'r', 'y', 0x02, 0x00,
		0x06, '_', 's', 't', 'a', 'r', 't', 0x00, 0x01,
		// Code section (id=10): call fd_write(1, 0, 1, 16); drop
		0x0a, 0x0f, 0x01, 0x0d, 0x00,
		0x41, 0x01, 0x41, 0x00, 0x41, 0x01, 0x41, 0x10, 0x10, 0x00, 0x1a, 0x0b,
		// Data section (id=11): offset 0 -> iov{ptr=32, len=5}; offset 32 -> "ok:42"
		0x0b, 0x18, 0x02,
		0x00, 0x41, 0x00, 0x0b, 0x08, 0x20, 0x00, 0x00, 0x00, 0x05, 0x00, 0x00, 0x00,
		0x00, 0x41, 0x20, 0x0b, 0x05, 'o', 'k', ':', '4', '2',
	}
}

// 2. wasmInfiniteLoop: exports "_start" with an infinite loop to verify context-deadline preemption.
func wasmInfiniteLoop() []byte {
	return []byte{
		0x00, 0x61, 0x73, 0x6d, 0x01, 0x00, 0x00, 0x00,
		0x01, 0x04, 0x01, 0x60, 0x00, 0x00,
		0x03, 0x02, 0x01, 0x00,
		0x05, 0x03, 0x01, 0x00, 0x01,
		0x07, 0x13, 0x02,
		0x06, 'm', 'e', 'm', 'o', 'r', 'y', 0x02, 0x00,
		0x06, '_', 's', 't', 'a', 'r', 't', 0x00, 0x00,
		// (loop (br 0))
		0x0a, 0x09, 0x01, 0x07, 0x00, 0x03, 0x40, 0x0c, 0x00, 0x0b, 0x0b,
	}
}

// 3. wasmTier1FSRead: imports nektar_v1.nektar_fs_read and wasi fd_write; reads path at mem[32..32+len] into mem[128..256],
// then writes the returned bytes (if >=0) to stdout.
func wasmTier1FSRead(relPath string) []byte {
	pLen := byte(len(relPath))
	// Build data segment for relPath at offset 32 (0x20, positive 1-byte signed LEB128).
	dataSeg := []byte{0x00, 0x41, 0x20, 0x0b, pLen}
	dataSeg = append(dataSeg, []byte(relPath)...)
	// Code body for _start:
	// local 0 (i32) = n = nektar_fs_read(32, pLen, 128, 128)
	// if n >= 0: store iov{128, n} at mem[0..8]; fd_write(1, 0, 1, 16)
	body := []byte{
		0x01, 0x01, 0x7f, // 1 local i32
		0x41, 0x20, 0x41, pLen, 0x41, 0x80, 0x01, 0x41, 0x80, 0x01, 0x10, 0x00, // call nektar_fs_read
		0x22, 0x00, // local.tee 0
		0x41, 0x00, 0x4e, // i32.ge_s 0
		0x04, 0x40, // if
		0x41, 0x00, 0x41, 0x80, 0x01, 0x36, 0x02, 0x00, // i32.store [0] = 128
		0x41, 0x04, 0x20, 0x00, 0x36, 0x02, 0x00, // i32.store [4] = local 0
		0x41, 0x01, 0x41, 0x00, 0x41, 0x01, 0x41, 0x10, 0x10, 0x01, 0x1a, // call fd_write; drop
		0x0b, // end if
		0x0b, // end func
	}
	var out []byte
	out = append(out, 0x00, 0x61, 0x73, 0x6d, 0x01, 0x00, 0x00, 0x00)
	// Type section: type0=(i32,i32,i32,i32)->(i32), type1=()->()
	out = append(out, 0x01, 0x0c, 0x02,
		0x60, 0x04, 0x7f, 0x7f, 0x7f, 0x7f, 0x01, 0x7f,
		0x60, 0x00, 0x00)
	// Import section: func0 = nektar_v1.nektar_fs_read, func1 = wasi_snapshot_preview1.fd_write
	imp1 := []byte{0x09, 'n', 'e', 'k', 't', 'a', 'r', '_', 'v', '1', 0x0e, 'n', 'e', 'k', 't', 'a', 'r', '_', 'f', 's', '_', 'r', 'e', 'a', 'd', 0x00, 0x00}
	imp2 := []byte{0x16, 'w', 'a', 's', 'i', '_', 's', 'n', 'a', 'p', 's', 'h', 'o', 't', '_', 'p', 'r', 'e', 'v', 'i', 'e', 'w', '1', 0x08, 'f', 'd', '_', 'w', 'r', 'i', 't', 'e', 0x00, 0x00}
	impSec := append([]byte{0x02}, append(imp1, imp2...)...)
	out = append(out, 0x02, byte(len(impSec)))
	out = append(out, impSec...)
	// Function section: func2 = type1
	out = append(out, 0x03, 0x02, 0x01, 0x01)
	// Memory section: 1 page
	out = append(out, 0x05, 0x03, 0x01, 0x00, 0x01)
	// Export section: memory + _start (func 2)
	out = append(out, 0x07, 0x13, 0x02,
		0x06, 'm', 'e', 'm', 'o', 'r', 'y', 0x02, 0x00,
		0x06, '_', 's', 't', 'a', 'r', 't', 0x00, 0x02)
	// Code section
	codeSec := append([]byte{0x01, byte(len(body))}, body...)
	out = append(out, 0x0a, byte(len(codeSec)))
	out = append(out, codeSec...)
	// Data section
	dSec := append([]byte{0x01}, dataSeg...)
	out = append(out, 0x0b, byte(len(dSec)))
	out = append(out, dSec...)
	return out
}

type stubHostBridge struct {
	repoRoot string
}

func (s stubHostBridge) RecallJSON(_ context.Context, _ policy.Principal, _, _ string, _ int) ([]byte, error) {
	return []byte(`[{"text":"ok"}]`), nil
}
func (s stubHostBridge) RememberText(_ context.Context, _ policy.Principal, _, _ string) ([]byte, error) {
	return []byte(`{"seq":1}`), nil
}
func (s stubHostBridge) RepoRootForRead() string { return s.repoRoot }

func signWithKey(t *testing.T, priv *ec.PrivateKey) (string, func([]byte) ([]byte, error)) {
	t.Helper()
	pubHex := hex.EncodeToString(priv.PubKey().Compressed())
	return pubHex, func(digest []byte) ([]byte, error) {
		sig, err := priv.Sign(digest)
		if err != nil {
			return nil, err
		}
		return sig.Serialize(), nil
	}
}

func TestTier0DeterministicExecutionAndReceiptVerification(t *testing.T) {
	priv, err := ec.NewPrivateKey()
	require.NoError(t, err)
	pubHex, signFn := signWithKey(t, priv)

	wasm := wasmTier0StdoutOK()
	man := SkillManifest{
		Name:           "check-port",
		Version:        "1.0.0",
		Tier:           0,
		WasmPath:       "skills/check.wasm",
		WasmSHA256:     sha256Hex(wasm),
		MaxMemoryPages: 16,
		MaxTimeoutMs:   1000,
	}
	require.NoError(t, man.Sign(pubHex, signFn))

	eng := NewEngine()
	res, err := eng.Execute(context.Background(), ExecuteRequest{
		CapsuleHash: "cap-demo-1",
		Manifest:    man,
		WasmBytes:   wasm,
		Input:       []byte(`{"port":8080}`),
		ExecutorPub: pubHex,
		SignDigest:  signFn,
	})
	require.NoError(t, err)
	require.Equal(t, "ok:42", string(res.Output))
	require.NotEmpty(t, res.ReceiptToken)

	verified, err := VerifyExecutionReceipt(res.ReceiptToken)
	require.NoError(t, err)
	require.Equal(t, "check-port", verified.SkillName)
	require.Equal(t, sha256Hex([]byte("ok:42")), verified.OutputSHA256)
	require.Len(t, verified.CedarDecisionHashes, 1)
}

func TestTier0InfiniteLoopKilledByTimeout(t *testing.T) {
	priv, err := ec.NewPrivateKey()
	require.NoError(t, err)
	pubHex, signFn := signWithKey(t, priv)

	wasm := wasmInfiniteLoop()
	man := SkillManifest{
		Name:           "spin-forever",
		Version:        "1.0.0",
		Tier:           0,
		WasmPath:       "skills/spin.wasm",
		WasmSHA256:     sha256Hex(wasm),
		MaxMemoryPages: 4,
		MaxTimeoutMs:   80,
	}
	require.NoError(t, man.Sign(pubHex, signFn))

	eng := NewEngine()
	_, err = eng.Execute(context.Background(), ExecuteRequest{
		Manifest:  man,
		WasmBytes: wasm,
	})
	require.Error(t, err)
	require.Contains(t, err.Error(), "exceeded timeout")
}

func TestTier1DefaultDenyAndCedarPermittedHostcallWithPathTraversalBlock(t *testing.T) {
	priv, err := ec.NewPrivateKey()
	require.NoError(t, err)
	pubHex, signFn := signWithKey(t, priv)

	repoDir := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(repoDir, "README.md"), []byte("hello-sandbox"), 0o600))

	wasmSafe := wasmTier1FSRead("README.md")
	man := SkillManifest{
		Name:           "repo-reader",
		Version:        "1.0.0",
		Tier:           1,
		WasmPath:       "skills/reader.wasm",
		WasmSHA256:     sha256Hex(wasmSafe),
		MaxMemoryPages: 16,
		MaxTimeoutMs:   1000,
		RequestedCaps:  []CapabilityReq{{Action: "cap_fs_read", TargetPath: "README.md"}},
	}
	require.NoError(t, man.Sign(pubHex, signFn))

	eng := NewEngine()
	// 1. DefaultPolicySet MUST deny Tier-1 execution fail-closed!
	_, err = eng.Execute(context.Background(), ExecuteRequest{
		Manifest:  man,
		WasmBytes: wasmSafe,
		Host:      stubHostBridge{repoRoot: repoDir},
	})
	require.Error(t, err)
	require.Contains(t, err.Error(), "cedar denied execute_skill")

	// 2. Explicit operator Cedar permit for execute_skill + cap_fs_read succeeds & audits both decisions.
	tier1Pol := policy.DefaultPolicySet + `
permit (principal, action == Action::"execute_skill", resource) when { context has tier && context.tier == 1 };
permit (principal, action == Action::"cap_fs_read", resource) when { context has targetPath && context.targetPath == "README.md" };
`
	res, err := eng.Execute(context.Background(), ExecuteRequest{
		Manifest:   man,
		WasmBytes:  wasmSafe,
		PolicyText: tier1Pol,
		Host:       stubHostBridge{repoRoot: repoDir},
	})
	require.NoError(t, err)
	require.Equal(t, "hello-sandbox", string(res.Output))
	require.Len(t, res.DecisionReceipts, 2)
	require.Equal(t, "Allow", res.DecisionReceipts[1].Decision)

	// 3. Path traversal ("../secret.txt") MUST be blocked even if policy permits all cap_fs_read!
	wasmEvil := wasmTier1FSRead("../secret.txt")
	manEvil := man
	manEvil.WasmSHA256 = sha256Hex(wasmEvil)
	require.NoError(t, manEvil.Sign(pubHex, signFn))

	permissivePol := policy.DefaultPolicySet + `
permit (principal, action in [Action::"execute_skill", Action::"cap_fs_read"], resource);
`
	resEvil, err := eng.Execute(context.Background(), ExecuteRequest{
		Manifest:   manEvil,
		WasmBytes:  wasmEvil,
		PolicyText: permissivePol,
		Host:       stubHostBridge{repoRoot: repoDir},
	})
	require.NoError(t, err)
	require.Empty(t, resEvil.Output, "path traversal must return -1 and zero bytes")
	require.Equal(t, "Deny", resEvil.DecisionReceipts[1].Decision)

	// 4. Undeclared capability target ("OTHER.md" when manifest only requested "README.md") MUST be denied even under permissive policy!
	require.NoError(t, os.WriteFile(filepath.Join(repoDir, "OTHER.md"), []byte("undeclared-target"), 0o600))
	wasmUndeclared := wasmTier1FSRead("OTHER.md")
	manUndeclared := man
	manUndeclared.WasmSHA256 = sha256Hex(wasmUndeclared)
	require.NoError(t, manUndeclared.Sign(pubHex, signFn))
	resUndec, err := eng.Execute(context.Background(), ExecuteRequest{
		Manifest:   manUndeclared,
		WasmBytes:  wasmUndeclared,
		PolicyText: permissivePol,
		Host:       stubHostBridge{repoRoot: repoDir},
	})
	require.NoError(t, err)
	require.Empty(t, resUndec.Output, "undeclared manifest capability target must return -1")
	require.Equal(t, "Deny", resUndec.DecisionReceipts[1].Decision)
}
