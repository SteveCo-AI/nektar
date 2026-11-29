package circuits

import (
	"github.com/consensys/gnark/frontend"
	"github.com/consensys/gnark/std/lookup/logderivlookup"
	"github.com/consensys/gnark/std/math/bits"
	"github.com/consensys/gnark/std/math/uints"

	"github.com/kryptokrates/nektar/internal/zk/poseidon2"
)

// FIPS 197 AES S-Box (256 entries).
var aesSBox = [256]byte{
	0x63, 0x7c, 0x77, 0x7b, 0xf2, 0x6b, 0x6f, 0xc5, 0x30, 0x01, 0x67, 0x2b, 0xfe, 0xd7, 0xab, 0x76,
	0xca, 0x82, 0xc9, 0x7d, 0xfa, 0x59, 0x47, 0xf0, 0xad, 0xd4, 0xa2, 0xaf, 0x9c, 0xa4, 0x72, 0xc0,
	0xb7, 0xfd, 0x93, 0x26, 0x36, 0x3f, 0xf7, 0xcc, 0x34, 0xa5, 0xe5, 0xf1, 0x71, 0xd8, 0x31, 0x15,
	0x04, 0xc7, 0x23, 0xc3, 0x18, 0x96, 0x05, 0x9a, 0x07, 0x12, 0x80, 0xe2, 0xeb, 0x27, 0xb2, 0x75,
	0x09, 0x83, 0x2c, 0x1a, 0x1b, 0x6e, 0x5a, 0xa0, 0x52, 0x3b, 0xd6, 0xb3, 0x29, 0xe3, 0x2f, 0x84,
	0x53, 0xd1, 0x00, 0xed, 0x20, 0xfc, 0xb1, 0x5b, 0x6a, 0xcb, 0xbe, 0x39, 0x4a, 0x4c, 0x58, 0xcf,
	0xd0, 0xef, 0xaa, 0xfb, 0x43, 0x4d, 0x33, 0x85, 0x45, 0xf9, 0x02, 0x7f, 0x50, 0x3c, 0x9f, 0xa8,
	0x51, 0xa3, 0x40, 0x8f, 0x92, 0x9d, 0x38, 0xf5, 0xbc, 0xb6, 0xda, 0x21, 0x10, 0xff, 0xf3, 0xd2,
	0xcd, 0x0c, 0x13, 0xec, 0x5f, 0x97, 0x44, 0x17, 0xc4, 0xa7, 0x7e, 0x3d, 0x64, 0x5d, 0x19, 0x73,
	0x60, 0x81, 0x4f, 0xdc, 0x22, 0x2a, 0x90, 0x88, 0x46, 0xee, 0xb8, 0x14, 0xde, 0x5e, 0x0b, 0xdb,
	0xe0, 0x32, 0x3a, 0x0a, 0x49, 0x06, 0x24, 0x5c, 0xc2, 0xd3, 0xac, 0x62, 0x91, 0x95, 0xe4, 0x79,
	0xe7, 0xc8, 0x37, 0x6d, 0x8d, 0xd5, 0x4e, 0xa9, 0x6c, 0x56, 0xf4, 0xea, 0x65, 0x7a, 0xae, 0x08,
	0xba, 0x78, 0x25, 0x2e, 0x1c, 0xa6, 0xb4, 0xc6, 0xe8, 0xdd, 0x74, 0x1f, 0x4b, 0xbd, 0x8b, 0x8a,
	0x70, 0x3e, 0xb5, 0x66, 0x48, 0x03, 0xf6, 0x0e, 0x61, 0x35, 0x57, 0xb9, 0x86, 0xc1, 0x1d, 0x9e,
	0xe1, 0xf8, 0x98, 0x11, 0x69, 0xd9, 0x8e, 0x94, 0x9b, 0x1e, 0x87, 0xe9, 0xce, 0x55, 0x28, 0xdf,
	0x8c, 0xa1, 0x89, 0x0d, 0xbf, 0xe6, 0x42, 0x68, 0x41, 0x99, 0x2d, 0x0f, 0xb0, 0x54, 0xbb, 0x16,
}

var aesRcon = [10]byte{0x01, 0x02, 0x04, 0x08, 0x10, 0x20, 0x40, 0x80, 0x1b, 0x36}

type byteBits [8]frontend.Variable

// ZKTLSAES128OriginCircuit proves TLS 1.3 TLS_AES_128_GCM_SHA256 (0x1301) record opening & redaction
// in BN254 PLONK keeping AES state in 8-bit boolean vectors with a single 256-entry S-box logderivlookup
// (~70k SCS constraints total, well under 2^17 and fitting cleanly inside Nektar's 64 MiB Universal SRS).
type ZKTLSAES128OriginCircuit struct {
	// --- Public Inputs (identical layout to ZKTLSOriginCircuit) ---
	CipherCommit       frontend.Variable `gnark:",public"`
	RevealedReqCommit  frontend.Variable `gnark:",public"`
	RevealedRespCommit frontend.Variable `gnark:",public"`
	CapsuleBindHash    frontend.Variable `gnark:",public"`
	TranscriptBind     frontend.Variable `gnark:",public"`

	// --- Private Witnesses ---
	ReqKey     [16]uints.U8
	ReqNonce   [12]uints.U8
	ReqCounter uints.U32 // initial big-endian GCM block counter (starts at 2 for byte offset 0)
	ReqCipher  [ZKTLSReqBytes]uints.U8
	ReqMask    [ZKTLSReqBytes]frontend.Variable

	RespKey     [16]uints.U8
	RespNonce   [12]uints.U8
	RespCounter uints.U32
	RespCipher  [ZKTLSRespBytes]uints.U8
	RespMask    [ZKTLSRespBytes]frontend.Variable
}

func (c *ZKTLSAES128OriginCircuit) Define(api frontend.API) error {
	perm, err := poseidon2.NewCircuitPermutation(api)
	if err != nil {
		return err
	}
	sboxTbl := logderivlookup.New(api)
	for i := range 256 {
		sboxTbl.Insert(aesSBox[i])
	}
	eng := aesBitEngine{api: api, sbox: sboxTbl}

	var reqKeyB, respKeyB [16]byteBits
	for i := range 16 {
		reqKeyB[i] = toByteBits(api, c.ReqKey[i].Val)
		respKeyB[i] = toByteBits(api, c.RespKey[i].Val)
	}
	var reqNonceB, respNonceB [12]byteBits
	for i := range 12 {
		reqNonceB[i] = toByteBits(api, c.ReqNonce[i].Val)
		respNonceB[i] = toByteBits(api, c.RespNonce[i].Val)
	}

	// 1. Expand AES-128 round keys & decrypt 4 request blocks (64 bytes).
	reqRK := eng.expandKey128(reqKeyB)
	reqRedacted := make([]frontend.Variable, ZKTLSReqBytes)
	reqCtrBase := packU32ValInCircuit(api, c.ReqCounter)
	for blk := range ZKTLSReqBytes / 16 {
		ks := eng.encryptBlock128(reqRK, makeGCMCounterBlockBits(api, reqNonceB, api.Add(reqCtrBase, blk)))
		base := blk * 16
		for i := range 16 {
			cBits := toByteBits(api, c.ReqCipher[base+i].Val)
			plainByte := fromByteBits(api, eng.xor(cBits, ks[i]))
			api.AssertIsBoolean(c.ReqMask[base+i])
			reqRedacted[base+i] = api.Mul(c.ReqMask[base+i], plainByte)
		}
	}

	// 2. Expand AES-128 round keys & decrypt 4 response blocks (64 bytes).
	respRK := eng.expandKey128(respKeyB)
	respRedacted := make([]frontend.Variable, ZKTLSRespBytes)
	respCtrBase := packU32ValInCircuit(api, c.RespCounter)
	for blk := range ZKTLSRespBytes / 16 {
		ks := eng.encryptBlock128(respRK, makeGCMCounterBlockBits(api, respNonceB, api.Add(respCtrBase, blk)))
		base := blk * 16
		for i := range 16 {
			cBits := toByteBits(api, c.RespCipher[base+i].Val)
			plainByte := fromByteBits(api, eng.xor(cBits, ks[i]))
			api.AssertIsBoolean(c.RespMask[base+i])
			respRedacted[base+i] = api.Mul(c.RespMask[base+i], plainByte)
		}
	}

	// 3. Shared Poseidon2 commitments matching ComputeZKTLS* helpers bit-for-bit.
	cipherElems := packZKTLSCommitInCircuit(api, c.ReqNonce[:], c.ReqCounter, c.ReqCipher[:], c.RespNonce[:], c.RespCounter, c.RespCipher[:])
	api.AssertIsEqual(poseidon2.HashInCircuit(api, perm, poseidon2.DomZKTLSOrigin, cipherElems...), c.CipherCommit)

	reqElems := packRevealedBytesInCircuit(api, reqRedacted, c.ReqMask[:])
	api.AssertIsEqual(poseidon2.HashInCircuit(api, perm, poseidon2.DomZKTLSOrigin, reqElems...), c.RevealedReqCommit)

	respElems := packRevealedBytesInCircuit(api, respRedacted, c.RespMask[:])
	api.AssertIsEqual(poseidon2.HashInCircuit(api, perm, poseidon2.DomZKTLSOrigin, respElems...), c.RevealedRespCommit)

	gotBind := poseidon2.HashInCircuit(api, perm, poseidon2.DomZKTLSOrigin,
		c.CipherCommit, c.RevealedReqCommit, c.RevealedRespCommit, c.CapsuleBindHash)
	api.AssertIsEqual(gotBind, c.TranscriptBind)
	return nil
}

type aesBitEngine struct {
	api  frontend.API
	sbox logderivlookup.Table
}

func toByteBits(api frontend.API, v frontend.Variable) byteBits {
	bs := bits.ToBinary(api, v, bits.WithNbDigits(8))
	var out byteBits
	copy(out[:], bs[:8])
	return out
}

func aesConstByteBits(b byte) byteBits {
	var out byteBits
	for i := range 8 {
		out[i] = (b >> i) & 1
	}
	return out
}

func fromByteBits(api frontend.API, b byteBits) frontend.Variable {
	return bits.FromBinary(api, b[:])
}

func (e aesBitEngine) xor(a, b byteBits) byteBits {
	var out byteBits
	for i := range 8 {
		out[i] = e.api.Xor(a[i], b[i])
	}
	return out
}

// mul2 multiplies a GF(2^8) byte by x (mod x^8 + x^4 + x^3 + x + 1 = 0x1b) in only 3 XOR constraints!
func (e aesBitEngine) mul2(a byteBits) byteBits {
	hi := a[7]
	return byteBits{
		hi,
		e.api.Xor(a[0], hi),
		a[1],
		e.api.Xor(a[2], hi),
		e.api.Xor(a[3], hi),
		a[4],
		a[5],
		a[6],
	}
}

func (e aesBitEngine) subByte(b byteBits) byteBits {
	v := e.sbox.Lookup(fromByteBits(e.api, b))[0]
	return toByteBits(e.api, v)
}

func (e aesBitEngine) expandKey128(key [16]byteBits) [11][16]byteBits {
	var rk [11][16]byteBits
	rk[0] = key
	for r := 1; r <= 10; r++ {
		prev := rk[r-1]
		t0 := e.xor(e.subByte(prev[13]), aesConstByteBits(aesRcon[r-1]))
		t1 := e.subByte(prev[14])
		t2 := e.subByte(prev[15])
		t3 := e.subByte(prev[12])

		rk[r][0] = e.xor(prev[0], t0)
		rk[r][1] = e.xor(prev[1], t1)
		rk[r][2] = e.xor(prev[2], t2)
		rk[r][3] = e.xor(prev[3], t3)
		for i := 4; i < 16; i++ {
			rk[r][i] = e.xor(prev[i], rk[r][i-4])
		}
	}
	return rk
}

func (e aesBitEngine) encryptBlock128(rk [11][16]byteBits, in [16]byteBits) [16]byteBits {
	var st [16]byteBits
	for i := range 16 {
		st[i] = e.xor(in[i], rk[0][i])
	}
	for r := 1; r <= 10; r++ {
		for i := range 16 {
			st[i] = e.subByte(st[i])
		}
		st[1], st[5], st[9], st[13] = st[5], st[9], st[13], st[1]
		st[2], st[6], st[10], st[14] = st[10], st[14], st[2], st[6]
		st[3], st[7], st[11], st[15] = st[15], st[3], st[7], st[11]
		if r < 10 {
			for col := range 4 {
				c := col * 4
				s0, s1, s2, s3 := st[c], st[c+1], st[c+2], st[c+3]
				tSum := e.xor(e.xor(s0, s1), e.xor(s2, s3))
				st[c] = e.xor(e.xor(s0, tSum), e.mul2(e.xor(s0, s1)))
				st[c+1] = e.xor(e.xor(s1, tSum), e.mul2(e.xor(s1, s2)))
				st[c+2] = e.xor(e.xor(s2, tSum), e.mul2(e.xor(s2, s3)))
				st[c+3] = e.xor(e.xor(s3, tSum), e.mul2(e.xor(s3, s0)))
			}
		}
		for i := range 16 {
			st[i] = e.xor(st[i], rk[r][i])
		}
	}
	return st
}

func makeGCMCounterBlockBits(api frontend.API, nonce [12]byteBits, ctrVar frontend.Variable) [16]byteBits {
	var blk [16]byteBits
	copy(blk[:12], nonce[:])
	b := bits.ToBinary(api, ctrVar, bits.WithNbDigits(32))
	for byteIdx := range 4 {
		shiftBase := (3 - byteIdx) * 8
		var bb byteBits
		copy(bb[:], b[shiftBase:shiftBase+8])
		blk[12+byteIdx] = bb
	}
	return blk
}
