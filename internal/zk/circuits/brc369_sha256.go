package circuits

import (
	"math/big"

	"github.com/consensys/gnark/frontend"
	"github.com/consensys/gnark/std/hash/sha2"
	"github.com/consensys/gnark/std/math/uints"
)

// brc369KeyCommitDomain is the exact 35-byte domain prefix verified on-chain in DisclosureSale.runar.go:
// sha256("metanet keyed content commitment v1" || k32) == HWrapped.
var brc369KeyCommitDomain = []byte("metanet keyed content commitment v1")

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

// AssertBRC369KeyCommitment enforces inside the circuit that:
//   SHA256("metanet keyed content commitment v1" || keyBytes[0..31]) == (hWrappedLo, hWrappedHi),
// and returns the exact byte-constrained 128-bit limbs (keyLo, keyHi) of keyBytes so the SAME scalar
// is guaranteed to key the Poseidon2 AEAD encryption (closing crypto/fair-exchange-mismatch).
func AssertBRC369KeyCommitment(
	api frontend.API,
	keyBytes [32]uints.U8,
	hWrappedLo, hWrappedHi frontend.Variable,
) (keyLo, keyHi frontend.Variable, err error) {
	bapi, err := uints.NewBytes(api)
	if err != nil {
		return nil, nil, err
	}
	// Explicitly range-check every private key byte via uints.Bytes so no byte exceeds 0..255.
	for i := 0; i < 32; i++ {
		bapi.Value(keyBytes[i])
	}
	h, err := sha2.New(api)
	if err != nil {
		return nil, nil, err
	}
	h.Write(uints.NewU8Array(brc369KeyCommitDomain))
	h.Write(keyBytes[:])
	digest := h.Sum()

	gotLo, gotHi := BytesToLimbs128(api, digest)
	api.AssertIsEqual(gotLo, hWrappedLo)
	api.AssertIsEqual(gotHi, hWrappedHi)

	keyLo, keyHi = BytesToLimbs128(api, keyBytes[:])
	return keyLo, keyHi, nil
}
