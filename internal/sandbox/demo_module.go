package sandbox

import (
	"encoding/json"
	"sync"
)

const (
	// DemoSkillDefaultName is the canonical name used by `nektar skill publish --demo`.
	DemoSkillDefaultName = "decision-box"
	// DemoSkillDefaultDescription describes the built-in zero-setup Tier-0 WASM demo module.
	DemoSkillDefaultDescription = "Deterministic Tier-0 WebAssembly JSON decision blackbox"
)

// DemoDecisionSkillInputSchema returns the default fail-closed JSON Schema for the built-in
// DemoDecisionSkillWasm box: requires a non-empty JSON object (rejects primitives, arrays,
// null, and `{}` pre-pay with HTTP 400 and 0 sats spent).
func DemoDecisionSkillInputSchema() json.RawMessage {
	return json.RawMessage(`{"type":"object","minProperties":1}`)
}

// DemoDecisionSkillOutputSchema returns the canonical output JSON Schema for DemoDecisionSkillWasm.
func DemoDecisionSkillOutputSchema() json.RawMessage {
	return json.RawMessage(`{"type":"object","required":["ok","decision","engine","inputBytes"],"properties":{"ok":{"type":"boolean"},"decision":{"type":"string"},"engine":{"type":"string"},"inputBytes":{"type":"integer"}}}`)
}

var (
	demoWasmOnce  sync.Once
	demoWasmBytes []byte
)

// DemoDecisionSkillWasm returns a compact, deterministic Tier-0 WASI WebAssembly 1.0 binary (~215 bytes)
// that reads JSON from stdin (fd=0), computes the exact input byte count in linear memory, and writes
// a canonical JSON object `{"ok":true,"decision":"approved","engine":"nektar-blackbox-v2","inputBytes":<N>}`
// to stdout (fd=1) with zero external compiler dependencies.
func DemoDecisionSkillWasm() []byte {
	demoWasmOnce.Do(func() {
		demoWasmBytes = buildDemoDecisionWasm()
	})
	return append([]byte(nil), demoWasmBytes...)
}

func buildDemoDecisionWasm() []byte {
	const prefix = `{"ok":true,"decision":"approved","engine":"nektar-blackbox-v2","inputBytes":`
	const suffix = `}`

	// Type section: type0 = (i32,i32,i32,i32)->(i32), type1 = ()->()
	typeSec := wasmVec([][]byte{
		{0x60, 0x04, 0x7f, 0x7f, 0x7f, 0x7f, 0x01, 0x7f},
		{0x60, 0x00, 0x00},
	})

	// Import section: func0 = fd_read, func1 = fd_write
	impSec := wasmVec([][]byte{
		wasmImportFunc("wasi_snapshot_preview1", "fd_read", 0),
		wasmImportFunc("wasi_snapshot_preview1", "fd_write", 0),
	})

	// Function section: func2 has type1 ()->()
	funcSec := wasmVec([][]byte{{0x01}})

	// Memory section: 1 page min (64 KiB)
	memSec := wasmVec([][]byte{{0x00, 0x01}})

	// Export section: memory (mem 0), _start (func 2)
	expSec := wasmVec([][]byte{
		wasmExport("memory", 0x02, 0),
		wasmExport("_start", 0x00, 2),
	})

	// Code body for _start:
	// Memory map:
	//   [0..8]     iov_in  { ptr=512, len=60000 }
	//   [16..20]   nread   u32
	//   [24..28]   nwritten u32
	//   [32..40]   iov_out[0] { ptr=64, len=len(prefix) }
	//   [40..48]   iov_out[1] { ptr=pos, len=240-pos } (ASCII decimal digits of nread)
	//   [48..56]   iov_out[2] { ptr=240, len=1 } ("}")
	//   [64..]     prefix bytes
	//   [224..240] decimal scratch buffer
	//   [240]      '}'
	var body []byte
	body = append(body, 0x01, 0x02, 0x7f) // 2 locals of type i32: local0=val, local1=pos
	// fd_read(0, 0, 1, 16); drop
	body = append(body,
		0x41, 0x00,
		0x41, 0x00,
		0x41, 0x01,
		0x41, 0x10,
		0x10, 0x00,
		0x1a,
	)
	// local0 (val) = i32.load [16]; local1 (pos) = 240
	body = append(body,
		0x41, 0x10, 0x28, 0x02, 0x00, 0x21, 0x00,
		0x41, 0xf0, 0x01, 0x21, 0x01,
	)
	// do { pos--; mem8[pos] = 48 + (val % 10); val /= 10 } while (val > 0)
	body = append(body,
		0x03, 0x40, // loop
		0x20, 0x01, 0x41, 0x01, 0x6b, 0x22, 0x01, // pos = pos - 1 (leaves pos on stack)
		0x20, 0x00, 0x41, 0x0a, 0x70, 0x41, 0x30, 0x6a, // '0' + (val rem_u 10)
		0x3a, 0x00, 0x00, // i32.store8 [pos]
		0x20, 0x00, 0x41, 0x0a, 0x6e, 0x22, 0x00, // val = val div_u 10 (leaves val on stack)
		0x41, 0x00, 0x4b, // i32.gt_u 0
		0x0d, 0x00, // br_if 0
		0x0b, // end loop
	)
	// iov_out[1].ptr = pos ([40] = pos); iov_out[1].len = 240 - pos ([44] = 240 - pos)
	body = append(body,
		0x41, 0x28, 0x20, 0x01, 0x36, 0x02, 0x00,
		0x41, 0x2c, 0x41, 0xf0, 0x01, 0x20, 0x01, 0x6b, 0x36, 0x02, 0x00,
	)
	// fd_write(1, 32, 3, 24); drop; end func
	body = append(body,
		0x41, 0x01,
		0x41, 0x20,
		0x41, 0x03,
		0x41, 0x18,
		0x10, 0x01,
		0x1a,
		0x0b,
	)
	codeEntry := append(uleb128(uint32(len(body))), body...)
	codeSec := wasmVec([][]byte{codeEntry})

	// Data segments:
	//   seg0 at 0:   iov_in { ptr=512 (0x0200), len=60000 (0xea60) }
	//   seg1 at 32:  iov_out[0] {64, len(prefix)}, iov_out[1] {0,0}, iov_out[2] {240, 1}
	//   seg2 at 64:  prefix
	//   seg3 at 240: suffix "}"
	iovIn := []byte{0x00, 0x02, 0x00, 0x00, 0x60, 0xea, 0x00, 0x00}
	pLen := byte(len(prefix))
	iovOut := []byte{
		0x40, 0x00, 0x00, 0x00, pLen, 0x00, 0x00, 0x00,
		0x00, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00,
		0xf0, 0x00, 0x00, 0x00, 0x01, 0x00, 0x00, 0x00,
	}
	dataSec := wasmVec([][]byte{
		wasmDataSeg(0, iovIn),
		wasmDataSeg(32, iovOut),
		wasmDataSeg(64, []byte(prefix)),
		wasmDataSeg(240, []byte(suffix)),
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

func uleb128(v uint32) []byte {
	var out []byte
	for {
		b := byte(v & 0x7f)
		v >>= 7
		if v != 0 {
			b |= 0x80
		}
		out = append(out, b)
		if v == 0 {
			return out
		}
	}
}

func sleb128(v int32) []byte {
	var out []byte
	for {
		b := byte(v & 0x7f)
		v >>= 7
		done := (v == 0 && (b&0x40) == 0) || (v == -1 && (b&0x40) != 0)
		if !done {
			b |= 0x80
		}
		out = append(out, b)
		if done {
			return out
		}
	}
}

func wasmSection(id byte, payload []byte) []byte {
	out := []byte{id}
	out = append(out, uleb128(uint32(len(payload)))...)
	return append(out, payload...)
}

func wasmVec(items [][]byte) []byte {
	out := uleb128(uint32(len(items)))
	for _, it := range items {
		out = append(out, it...)
	}
	return out
}

func wasmStr(s string) []byte {
	return append(uleb128(uint32(len(s))), []byte(s)...)
}

func wasmImportFunc(mod, name string, typeIdx uint32) []byte {
	var b []byte
	b = append(b, wasmStr(mod)...)
	b = append(b, wasmStr(name)...)
	b = append(b, 0x00)
	return append(b, uleb128(typeIdx)...)
}

func wasmExport(name string, kind byte, idx uint32) []byte {
	b := wasmStr(name)
	b = append(b, kind)
	return append(b, uleb128(idx)...)
}

func wasmDataSeg(offset int32, data []byte) []byte {
	var b []byte
	b = append(b, 0x00, 0x41)
	b = append(b, sleb128(offset)...)
	b = append(b, 0x0b)
	b = append(b, uleb128(uint32(len(data)))...)
	return append(b, data...)
}
