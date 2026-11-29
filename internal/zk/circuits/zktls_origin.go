package circuits

import (
	"encoding/binary"

	"github.com/consensys/gnark-crypto/ecc/bn254/fr"
	"github.com/consensys/gnark/frontend"
	"github.com/consensys/gnark/std/math/bits"
	"github.com/consensys/gnark/std/math/uints"

	"github.com/kryptokrates/nektar/internal/zk/poseidon2"
)

const (
	// ZKTLSReqBytes is 1 RFC 8439 ChaCha20 block (64 bytes) covering the HTTP request line + Host header.
	ZKTLSReqBytes = 64
	// ZKTLSRespBlocks is 1 RFC 8439 ChaCha20 block (64 bytes, or 4 AES-128 blocks) per chunk proof,
	// keeping SCS constraints ~50k (< 2^16) so proofs prove in ~1-2s inside Nektar's 64 MiB Universal SRS.
	ZKTLSRespBlocks = 1
	// ZKTLSRespBytes is the revealed response window size per proof (64 bytes).
	ZKTLSRespBytes = ZKTLSRespBlocks * 64
)

// ZKTLSOriginCircuit is a Gear 1 BN254 PLONK circuit proving that:
//  1. Prover knows TLS 1.3 ChaCha20 keys (ReqKey, RespKey) that decrypt the exact Hub-witnessed ciphertext
//     slices (ReqCipher, RespCipher) at (ReqNonce, ReqCounter) and (RespNonce, RespCounter).
//  2. Redacting sensitive bytes (API keys, Bearer tokens, cookies) using boolean masks (ReqMask, RespMask)
//     yields plaintext matching public commitments RevealedReqCommit and RevealedRespCommit.
//  3. The ciphertext inputs match public CipherCommit (verified against the Hub's signed TLSRecordCommitments)
//     and the proof is bound to CapsuleBindHash via TranscriptBind to prevent cross-capsule replay.
type ZKTLSOriginCircuit struct {
	// --- Public Inputs ---
	CipherCommit       frontend.Variable `gnark:",public"`
	RevealedReqCommit  frontend.Variable `gnark:",public"`
	RevealedRespCommit frontend.Variable `gnark:",public"`
	CapsuleBindHash    frontend.Variable `gnark:",public"`
	TranscriptBind     frontend.Variable `gnark:",public"`

	// --- Private Witnesses ---
	ReqKey     [32]uints.U8
	ReqNonce   [12]uints.U8
	ReqCounter uints.U32
	ReqCipher  [ZKTLSReqBytes]uints.U8
	ReqMask    [ZKTLSReqBytes]frontend.Variable

	RespKey     [32]uints.U8
	RespNonce   [12]uints.U8
	RespCounter uints.U32
	RespCipher  [ZKTLSRespBytes]uints.U8
	RespMask    [ZKTLSRespBytes]frontend.Variable
}

func (c *ZKTLSOriginCircuit) Define(api frontend.API) error {
	perm, err := poseidon2.NewCircuitPermutation(api)
	if err != nil {
		return err
	}

	// 1. In-circuit RFC 8439 ChaCha20 decryption of the 64-byte HTTP request window (~22k constraints).
	reqKS := chacha20BlockBitsInCircuit(api, c.ReqKey, c.ReqNonce, packU32ValInCircuit(api, c.ReqCounter))
	reqRedacted := make([]frontend.Variable, ZKTLSReqBytes)
	for i := range ZKTLSReqBytes {
		plainByte := xorByteVar(api, c.ReqCipher[i].Val, reqKS[i])
		api.AssertIsBoolean(c.ReqMask[i])
		reqRedacted[i] = api.Mul(c.ReqMask[i], plainByte)
	}

	// 2. In-circuit RFC 8439 ChaCha20 decryption of the 64-byte HTTP response window (~22k constraints).
	respRedacted := make([]frontend.Variable, ZKTLSRespBytes)
	respCtrBase := packU32ValInCircuit(api, c.RespCounter)
	for blk := range ZKTLSRespBlocks {
		ks := chacha20BlockBitsInCircuit(api, c.RespKey, c.RespNonce, api.Add(respCtrBase, blk))
		base := blk * 64
		for i := range 64 {
			plainByte := xorByteVar(api, c.RespCipher[base+i].Val, ks[i])
			api.AssertIsBoolean(c.RespMask[base+i])
			respRedacted[base+i] = api.Mul(c.RespMask[base+i], plainByte)
		}
	}

	// 3. Verify Poseidon2 commitment to Hub-witnessed ciphertext slices + nonces + counters.
	cipherElems := packZKTLSCommitInCircuit(api, c.ReqNonce[:], c.ReqCounter, c.ReqCipher[:], c.RespNonce[:], c.RespCounter, c.RespCipher[:])
	gotCipherCommit := poseidon2.HashInCircuit(api, perm, poseidon2.DomZKTLSOrigin, cipherElems...)
	api.AssertIsEqual(gotCipherCommit, c.CipherCommit)

	// 4. Verify Poseidon2 commitments to redacted request & response windows.
	reqElems := packRevealedBytesInCircuit(api, reqRedacted, c.ReqMask[:])
	gotReqCommit := poseidon2.HashInCircuit(api, perm, poseidon2.DomZKTLSOrigin, reqElems...)
	api.AssertIsEqual(gotReqCommit, c.RevealedReqCommit)

	respElems := packRevealedBytesInCircuit(api, respRedacted, c.RespMask[:])
	gotRespCommit := poseidon2.HashInCircuit(api, perm, poseidon2.DomZKTLSOrigin, respElems...)
	api.AssertIsEqual(gotRespCommit, c.RevealedRespCommit)

	// 5. Bind all public commitments + CapsuleBindHash into TranscriptBind to prevent proof replay.
	gotBind := poseidon2.HashInCircuit(api, perm, poseidon2.DomZKTLSOrigin,
		c.CipherCommit, c.RevealedReqCommit, c.RevealedRespCommit, c.CapsuleBindHash)
	api.AssertIsEqual(gotBind, c.TranscriptBind)
	return nil
}

// chacha20BlockBitsInCircuit implements exact RFC 8439 §2.3 ChaCha20 using 32-bit bit-vectors
// (0-constraint wire rotations, ~22k SCS constraints per block — 5x smaller than uints.Bytes table).
func chacha20BlockBitsInCircuit(api frontend.API, key [32]uints.U8, nonce [12]uints.U8, counterVar frontend.Variable) [64]frontend.Variable {
	var initState [16][]frontend.Variable
	initState[0] = u32ConstBits(0x61707865)
	initState[1] = u32ConstBits(0x3320646e)
	initState[2] = u32ConstBits(0x79622d32)
	initState[3] = u32ConstBits(0x6b206574)
	for i := range 8 {
		initState[4+i] = pack4BytesLEBits(api, key[i*4].Val, key[i*4+1].Val, key[i*4+2].Val, key[i*4+3].Val)
	}
	initState[12] = bits.ToBinary(api, counterVar, bits.WithNbDigits(32))
	for i := range 3 {
		initState[13+i] = pack4BytesLEBits(api, nonce[i*4].Val, nonce[i*4+1].Val, nonce[i*4+2].Val, nonce[i*4+3].Val)
	}

	w := initState
	for range 10 {
		// Column rounds
		chachaQRBits(api, &w[0], &w[4], &w[8], &w[12])
		chachaQRBits(api, &w[1], &w[5], &w[9], &w[13])
		chachaQRBits(api, &w[2], &w[6], &w[10], &w[14])
		chachaQRBits(api, &w[3], &w[7], &w[11], &w[15])
		// Diagonal rounds
		chachaQRBits(api, &w[0], &w[5], &w[10], &w[15])
		chachaQRBits(api, &w[1], &w[6], &w[11], &w[12])
		chachaQRBits(api, &w[2], &w[7], &w[8], &w[13])
		chachaQRBits(api, &w[3], &w[4], &w[9], &w[14])
	}

	var out [64]frontend.Variable
	for i := range 16 {
		sumBits := add32Bits(api, w[i], initState[i])
		for b := range 4 {
			out[i*4+b] = bits.FromBinary(api, sumBits[b*8:(b+1)*8])
		}
	}
	return out
}

func u32ConstBits(v uint32) []frontend.Variable {
	b := make([]frontend.Variable, 32)
	for i := range 32 {
		b[i] = (v >> i) & 1
	}
	return b
}

func pack4BytesLEBits(api frontend.API, b0, b1, b2, b3 frontend.Variable) []frontend.Variable {
	out := make([]frontend.Variable, 0, 32)
	out = append(out, bits.ToBinary(api, b0, bits.WithNbDigits(8))...)
	out = append(out, bits.ToBinary(api, b1, bits.WithNbDigits(8))...)
	out = append(out, bits.ToBinary(api, b2, bits.WithNbDigits(8))...)
	out = append(out, bits.ToBinary(api, b3, bits.WithNbDigits(8))...)
	return out
}

func add32Bits(api frontend.API, a, b []frontend.Variable) []frontend.Variable {
	sum := api.Add(bits.FromBinary(api, a), bits.FromBinary(api, b))
	return bits.ToBinary(api, sum, bits.WithNbDigits(33))[:32]
}

func xor32Bits(api frontend.API, a, b []frontend.Variable) []frontend.Variable {
	out := make([]frontend.Variable, 32)
	for i := range 32 {
		out[i] = api.Xor(a[i], b[i])
	}
	return out
}

func rotl32Bits(a []frontend.Variable, r int) []frontend.Variable {
	out := make([]frontend.Variable, 32)
	for i := range 32 {
		out[(i+r)&31] = a[i]
	}
	return out
}

func chachaQRBits(api frontend.API, a, b, c, d *[]frontend.Variable) {
	*a = add32Bits(api, *a, *b)
	*d = rotl32Bits(xor32Bits(api, *d, *a), 16)
	*c = add32Bits(api, *c, *d)
	*b = rotl32Bits(xor32Bits(api, *b, *c), 12)
	*a = add32Bits(api, *a, *b)
	*d = rotl32Bits(xor32Bits(api, *d, *a), 8)
	*c = add32Bits(api, *c, *d)
	*b = rotl32Bits(xor32Bits(api, *b, *c), 7)
}

func xorByteVar(api frontend.API, a, b frontend.Variable) frontend.Variable {
	ab := bits.ToBinary(api, a, bits.WithNbDigits(8))
	bb := bits.ToBinary(api, b, bits.WithNbDigits(8))
	xb := make([]frontend.Variable, 8)
	for i := range 8 {
		xb[i] = api.Xor(ab[i], bb[i])
	}
	return bits.FromBinary(api, xb)
}

func packBytesLE16InCircuit(api frontend.API, bs []uints.U8) []frontend.Variable {
	n := (len(bs) + 15) / 16
	out := make([]frontend.Variable, n)
	for i := range n {
		acc := frontend.Variable(0)
		shift := uint64(1)
		for j := range 16 {
			idx := i*16 + j
			if idx >= len(bs) {
				break
			}
			if j < 8 {
				acc = api.Add(acc, api.Mul(bs[idx].Val, shift))
				shift <<= 8
			} else {
				if j == 8 {
					shift = 1
				}
				hiScaled := api.Mul(api.Mul(api.Mul(bs[idx].Val, shift), uint64(1<<32)), uint64(1<<32))
				acc = api.Add(acc, hiScaled)
				shift <<= 8
			}
		}
		out[i] = acc
	}
	return out
}

func packVarsLE16InCircuit(api frontend.API, vs []frontend.Variable) []frontend.Variable {
	n := (len(vs) + 15) / 16
	out := make([]frontend.Variable, n)
	for i := range n {
		acc := frontend.Variable(0)
		shift := uint64(1)
		for j := range 16 {
			idx := i*16 + j
			if idx >= len(vs) {
				break
			}
			if j < 8 {
				acc = api.Add(acc, api.Mul(vs[idx], shift))
				shift <<= 8
			} else {
				if j == 8 {
					shift = 1
				}
				hiScaled := api.Mul(api.Mul(api.Mul(vs[idx], shift), uint64(1<<32)), uint64(1<<32))
				acc = api.Add(acc, hiScaled)
				shift <<= 8
			}
		}
		out[i] = acc
	}
	return out
}

func packU32ValInCircuit(api frontend.API, v uints.U32) frontend.Variable {
	acc := frontend.Variable(0)
	acc = api.Add(acc, v[0].Val)
	acc = api.Add(acc, api.Mul(v[1].Val, uint64(1<<8)))
	acc = api.Add(acc, api.Mul(v[2].Val, uint64(1<<16)))
	acc = api.Add(acc, api.Mul(v[3].Val, uint64(1<<24)))
	return acc
}

func packZKTLSCommitInCircuit(api frontend.API, reqNonce []uints.U8, reqCtr uints.U32, reqCipher []uints.U8, respNonce []uints.U8, respCtr uints.U32, respCipher []uints.U8) []frontend.Variable {
	var all []frontend.Variable
	all = append(all, packBytesLE16InCircuit(api, reqNonce)...)
	all = append(all, packU32ValInCircuit(api, reqCtr))
	all = append(all, packBytesLE16InCircuit(api, reqCipher)...)
	all = append(all, packBytesLE16InCircuit(api, respNonce)...)
	all = append(all, packU32ValInCircuit(api, respCtr))
	all = append(all, packBytesLE16InCircuit(api, respCipher)...)
	return all
}

func packRevealedBytesInCircuit(api frontend.API, redacted []frontend.Variable, mask []frontend.Variable) []frontend.Variable {
	var all []frontend.Variable
	all = append(all, packVarsLE16InCircuit(api, redacted)...)
	all = append(all, packVarsLE16InCircuit(api, mask)...)
	return all
}

// --- Native Host-Side Commitments (Bit-for-Bit Identical to ZKTLSOriginCircuit) ---

func packBytesLE16Native(bs []byte) []fr.Element {
	n := (len(bs) + 15) / 16
	out := make([]fr.Element, n)
	var two64 fr.Element
	two64.SetUint64(1 << 32)
	two64.Mul(&two64, &two64)
	for i := range n {
		var lo, hi uint64
		for j := range 16 {
			idx := i*16 + j
			if idx >= len(bs) {
				break
			}
			if j < 8 {
				lo |= uint64(bs[idx]) << (8 * j)
			} else {
				hi |= uint64(bs[idx]) << (8 * (j - 8))
			}
		}
		var loE, hiE, acc fr.Element
		loE.SetUint64(lo)
		hiE.SetUint64(hi)
		hiE.Mul(&hiE, &two64)
		acc.Add(&loE, &hiE)
		out[i] = acc
	}
	return out
}

// ComputeZKTLSCipherCommit computes the exact Poseidon2 CipherCommit public input matching ZKTLSOriginCircuit.
func ComputeZKTLSCipherCommit(reqNonce [12]byte, reqCounter uint32, reqCipher [ZKTLSReqBytes]byte, respNonce [12]byte, respCounter uint32, respCipher [ZKTLSRespBytes]byte) fr.Element {
	var elems []fr.Element
	elems = append(elems, packBytesLE16Native(reqNonce[:])...)
	var rc fr.Element
	rc.SetUint64(uint64(reqCounter))
	elems = append(elems, rc)
	elems = append(elems, packBytesLE16Native(reqCipher[:])...)
	elems = append(elems, packBytesLE16Native(respNonce[:])...)
	var rpc fr.Element
	rpc.SetUint64(uint64(respCounter))
	elems = append(elems, rpc)
	elems = append(elems, packBytesLE16Native(respCipher[:])...)
	return poseidon2.Hash(poseidon2.DomZKTLSOrigin, elems...)
}

// ComputeZKTLSRevealedCommit computes the exact Poseidon2 RevealedReqCommit / RevealedRespCommit public input.
func ComputeZKTLSRevealedCommit(redacted []byte, mask []byte) fr.Element {
	var elems []fr.Element
	elems = append(elems, packBytesLE16Native(redacted)...)
	elems = append(elems, packBytesLE16Native(mask)...)
	return poseidon2.Hash(poseidon2.DomZKTLSOrigin, elems...)
}

// ComputeZKTLSTranscriptBind computes the exact Poseidon2 TranscriptBind public input.
func ComputeZKTLSTranscriptBind(cipherCommit, reqCommit, respCommit, capsuleBind fr.Element) fr.Element {
	return poseidon2.Hash(poseidon2.DomZKTLSOrigin, cipherCommit, reqCommit, respCommit, capsuleBind)
}

// ChaCha20BlockNative computes a single RFC 8439 ChaCha20 64-byte keystream block (for host witness prep & tests).
func ChaCha20BlockNative(key [32]byte, nonce [12]byte, counter uint32) [64]byte {
	var initState [16]uint32
	initState[0] = 0x61707865
	initState[1] = 0x3320646e
	initState[2] = 0x79622d32
	initState[3] = 0x6b206574
	for i := range 8 {
		initState[4+i] = binary.LittleEndian.Uint32(key[i*4 : i*4+4])
	}
	initState[12] = counter
	for i := range 3 {
		initState[13+i] = binary.LittleEndian.Uint32(nonce[i*4 : i*4+4])
	}
	w := initState
	qr := func(a, b, c, d *uint32) {
		*a += *b
		*d = rotl32(*d^*a, 16)
		*c += *d
		*b = rotl32(*b^*c, 12)
		*a += *b
		*d = rotl32(*d^*a, 8)
		*c += *d
		*b = rotl32(*b^*c, 7)
	}
	for range 10 {
		qr(&w[0], &w[4], &w[8], &w[12])
		qr(&w[1], &w[5], &w[9], &w[13])
		qr(&w[2], &w[6], &w[10], &w[14])
		qr(&w[3], &w[7], &w[11], &w[15])
		qr(&w[0], &w[5], &w[10], &w[15])
		qr(&w[1], &w[6], &w[11], &w[12])
		qr(&w[2], &w[7], &w[8], &w[13])
		qr(&w[3], &w[4], &w[9], &w[14])
	}
	var out [64]byte
	for i := range 16 {
		binary.LittleEndian.PutUint32(out[i*4:i*4+4], w[i]+initState[i])
	}
	return out
}

func rotl32(v uint32, n uint) uint32 {
	return (v << n) | (v >> (32 - n))
}
