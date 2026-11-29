package circuits

import (
	"math/big"

	"github.com/consensys/gnark/frontend"
	"github.com/consensys/gnark/std/math/uints"
)

// brc369KeyCommitDomain is the exact 35-byte domain prefix verified on-chain in DisclosureSale.runar.go:
// sha256("metanet keyed content commitment v1" || k32) == HWrapped.
var brc369KeyCommitDomain = []byte("metanet keyed content commitment v1")

// FIPS 180-4 SHA-256 initial hash values and round constants.
var sha256IV = [8]uint32{
	0x6a09e667, 0xbb67ae85, 0x3c6ef372, 0xa54ff53a,
	0x510e527f, 0x9b05688c, 0x1f83d9ab, 0x5be0cd19,
}

var sha256K = [64]uint32{
	0x428a2f98, 0x71374491, 0xb5c0fbcf, 0xe9b5dba5, 0x3956c25b, 0x59f111f1, 0x923f82a4, 0xab1c5ed5,
	0xd807aa98, 0x12835b01, 0x243185be, 0x550c7dc3, 0x72be5d74, 0x80deb1fe, 0x9bdc06a7, 0xc19bf174,
	0xe49b69c1, 0xefbe4786, 0x0fc19dc6, 0x240ca1cc, 0x2de92c6f, 0x4a7484aa, 0x5cb0a9dc, 0x76f988da,
	0x983e5152, 0xa831c66d, 0xb00327c8, 0xbf597fc7, 0xc6e00bf3, 0xd5a79147, 0x06ca6351, 0x14292967,
	0x27b70a85, 0x2e1b2138, 0x4d2c6dfc, 0x53380d13, 0x650a7354, 0x766a0abb, 0x81c2c92e, 0x92722c85,
	0xa2bfe8a1, 0xa81a664b, 0xc24b8b70, 0xc76c51a3, 0xd192e819, 0xd6990624, 0xf40e3585, 0x106aa070,
	0x19a4c116, 0x1e376c08, 0x2748774c, 0x34b0bcb5, 0x391c0cb3, 0x4ed8aa4a, 0x5b9cca4f, 0x682e6ff3,
	0x748f82ee, 0x78a5636f, 0x84c87814, 0x8cc70208, 0x90befffa, 0xa4506ceb, 0xbef9a3f7, 0xc67178f2,
}

type shaWord [32]frontend.Variable // LSB-first: w[0] = 2^0, w[31] = 2^31

func constWord(v uint32) shaWord {
	var w shaWord
	for i := 0; i < 32; i++ {
		w[i] = (v >> i) & 1
	}
	return w
}

func wordFromBytes(b0, b1, b2, b3 [8]frontend.Variable) shaWord {
	var w shaWord
	for i := 0; i < 8; i++ {
		w[i] = b3[i]
		w[8+i] = b2[i]
		w[16+i] = b1[i]
		w[24+i] = b0[i]
	}
	return w
}

func constByteBits(b byte) [8]frontend.Variable {
	var out [8]frontend.Variable
	for i := 0; i < 8; i++ {
		out[i] = (b >> i) & 1
	}
	return out
}

func rotr(w shaWord, n int) shaWord {
	var out shaWord
	for i := 0; i < 32; i++ {
		out[i] = w[(i+n)%32]
	}
	return out
}

func shr(w shaWord, n int) shaWord {
	var out shaWord
	for i := 0; i < 32; i++ {
		if i+n < 32 {
			out[i] = w[i+n]
		} else {
			out[i] = 0
		}
	}
	return out
}

func xor3Words(api frontend.API, a, b, c shaWord) shaWord {
	var out shaWord
	for i := 0; i < 32; i++ {
		out[i] = api.Xor(api.Xor(a[i], b[i]), c[i])
	}
	return out
}

func chWord(api frontend.API, e, f, g shaWord) shaWord {
	var out shaWord
	for i := 0; i < 32; i++ {
		out[i] = api.Select(e[i], f[i], g[i])
	}
	return out
}

func majWord(api frontend.API, a, b, c shaWord) shaWord {
	var out shaWord
	for i := 0; i < 32; i++ {
		// Maj(a,b,c) = b*c + a*(b + c - 2*b*c) (2 constraints per bit)
		bc := api.Mul(b[i], c[i])
		out[i] = api.Add(bc, api.Mul(a[i], api.Sub(api.Add(b[i], c[i]), api.Mul(2, bc))))
	}
	return out
}

func wordToScalar(api frontend.API, w shaWord) frontend.Variable {
	return api.FromBinary(w[:]...)
}

func addWordsMod32(api frontend.API, extraBits int, terms ...frontend.Variable) shaWord {
	sum := frontend.Variable(0)
	for _, t := range terms {
		sum = api.Add(sum, t)
	}
	bits := api.ToBinary(sum, 32+extraBits)
	var out shaWord
	copy(out[:], bits[:32])
	return out
}

func sha256CompressBlock(api frontend.API, state [8]shaWord, block [16]shaWord) [8]shaWord {
	var w [64]shaWord
	copy(w[:16], block[:])
	for i := 16; i < 64; i++ {
		s0 := xor3Words(api, rotr(w[i-15], 7), rotr(w[i-15], 18), shr(w[i-15], 3))
		s1 := xor3Words(api, rotr(w[i-2], 17), rotr(w[i-2], 19), shr(w[i-2], 10))
		w[i] = addWordsMod32(api, 2,
			wordToScalar(api, w[i-16]),
			wordToScalar(api, s0),
			wordToScalar(api, w[i-7]),
			wordToScalar(api, s1),
		)
	}

	a, b, c, d, e, f, g, h := state[0], state[1], state[2], state[3], state[4], state[5], state[6], state[7]
	for i := 0; i < 64; i++ {
		s1 := xor3Words(api, rotr(e, 6), rotr(e, 11), rotr(e, 25))
		ch := chWord(api, e, f, g)
		t1Sum := api.Add(
			wordToScalar(api, h),
			wordToScalar(api, s1),
			wordToScalar(api, ch),
			sha256K[i],
			wordToScalar(api, w[i]),
		)
		s0 := xor3Words(api, rotr(a, 2), rotr(a, 13), rotr(a, 22))
		maj := majWord(api, a, b, c)
		t2Sum := api.Add(wordToScalar(api, s0), wordToScalar(api, maj))

		// Note: t1Sum < 5*2^32, t1Sum + d < 6*2^32 (< 2^35), t1Sum + t2Sum < 7*2^32 (< 2^35).
		eNew := addWordsMod32(api, 3, wordToScalar(api, d), t1Sum)
		aNew := addWordsMod32(api, 3, t1Sum, t2Sum)

		h = g
		g = f
		f = e
		e = eNew
		d = c
		c = b
		b = a
		a = aNew
	}

	return [8]shaWord{
		addWordsMod32(api, 1, wordToScalar(api, state[0]), wordToScalar(api, a)),
		addWordsMod32(api, 1, wordToScalar(api, state[1]), wordToScalar(api, b)),
		addWordsMod32(api, 1, wordToScalar(api, state[2]), wordToScalar(api, c)),
		addWordsMod32(api, 1, wordToScalar(api, state[3]), wordToScalar(api, d)),
		addWordsMod32(api, 1, wordToScalar(api, state[4]), wordToScalar(api, e)),
		addWordsMod32(api, 1, wordToScalar(api, state[5]), wordToScalar(api, f)),
		addWordsMod32(api, 1, wordToScalar(api, state[6]), wordToScalar(api, g)),
		addWordsMod32(api, 1, wordToScalar(api, state[7]), wordToScalar(api, h)),
	}
}

// BytesToLimbs128 converts 32 byte-constrained uints.U8 variables into two 128-bit big-endian BN254 Fr variables (lo = b[0:16], hi = b[16:32]).
func BytesToLimbs128(api frontend.API, b []uints.U8) (lo, hi frontend.Variable) {
	lo = frontend.Variable(0)
	hi = frontend.Variable(0)
	base := big.NewInt(256)
	for i := 0; i < 16; i++ {
		lo = api.Add(api.Mul(lo, base), b[i].Val)
		hi = api.Add(api.Mul(hi, base), b[16+i].Val)
	}
	return lo, hi
}

// AssertBRC369KeyCommitment enforces inside the circuit (using pure bit-level SHA-256 with ZERO
// lookup/BSB22 Pedersen commitments so Gear 2 Groth16 stays 100% standard and compatible with Rúnar) that:
//   SHA256("metanet keyed content commitment v1" || keyBytes[0..31]) == (hWrappedLo, hWrappedHi),
// and returns the exact byte-constrained 128-bit limbs (keyLo, keyHi) of keyBytes so the SAME scalar
// is guaranteed to key Poseidon2-Duplex AEAD (closing crypto/fair-exchange-mismatch).
func AssertBRC369KeyCommitment(
	api frontend.API,
	keyBytes [32]uints.U8,
	hWrappedLo, hWrappedHi frontend.Variable,
) (keyLo, keyHi frontend.Variable, err error) {
	// Decompose each key byte into 8 boolean bits (enforces 0 <= keyBytes[i] <= 255 with zero Commit/lookup).
	var keyBits [32][8]frontend.Variable
	for i := 0; i < 32; i++ {
		bits := api.ToBinary(keyBytes[i].Val, 8)
		copy(keyBits[i][:], bits[:8])
	}

	// Build exact 2-block (128-byte) padded message for 67-byte input:
	//   bytes [0..34]  = "metanet keyed content commitment v1" (35 constant bytes)
	//   bytes [35..66] = keyBytes[0..31] (32 secret bytes)
	//   byte  [67]     = 0x80
	//   bytes [68..125]= 0x00
	//   bytes [126..127] = 0x02, 0x18 (bit length 67 * 8 = 536)
	var msg [128][8]frontend.Variable
	for i := 0; i < 35; i++ {
		msg[i] = constByteBits(brc369KeyCommitDomain[i])
	}
	for i := 0; i < 32; i++ {
		msg[35+i] = keyBits[i]
	}
	msg[67] = constByteBits(0x80)
	for i := 68; i < 126; i++ {
		msg[i] = constByteBits(0x00)
	}
	msg[126] = constByteBits(0x02)
	msg[127] = constByteBits(0x18)

	var block0, block1 [16]shaWord
	for i := 0; i < 16; i++ {
		block0[i] = wordFromBytes(msg[4*i], msg[4*i+1], msg[4*i+2], msg[4*i+3])
		block1[i] = wordFromBytes(msg[64+4*i], msg[64+4*i+1], msg[64+4*i+2], msg[64+4*i+3])
	}

	var st [8]shaWord
	for i := 0; i < 8; i++ {
		st[i] = constWord(sha256IV[i])
	}
	st = sha256CompressBlock(api, st, block0)
	st = sha256CompressBlock(api, st, block1)

	shift32 := new(big.Int).Lsh(big.NewInt(1), 32)
	shift64 := new(big.Int).Lsh(big.NewInt(1), 64)
	shift96 := new(big.Int).Lsh(big.NewInt(1), 96)

	gotLo := api.Add(
		api.Mul(wordToScalar(api, st[0]), shift96),
		api.Mul(wordToScalar(api, st[1]), shift64),
		api.Mul(wordToScalar(api, st[2]), shift32),
		wordToScalar(api, st[3]),
	)
	gotHi := api.Add(
		api.Mul(wordToScalar(api, st[4]), shift96),
		api.Mul(wordToScalar(api, st[5]), shift64),
		api.Mul(wordToScalar(api, st[6]), shift32),
		wordToScalar(api, st[7]),
	)

	api.AssertIsEqual(gotLo, hWrappedLo)
	api.AssertIsEqual(gotHi, hWrappedHi)

	keyLo, keyHi = BytesToLimbs128(api, keyBytes[:])
	return keyLo, keyHi, nil
}
