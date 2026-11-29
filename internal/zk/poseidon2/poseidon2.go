package poseidon2

import (
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"math/big"
	"sync"

	"github.com/consensys/gnark-crypto/ecc/bn254/fr"
	p2 "github.com/consensys/gnark-crypto/ecc/bn254/fr/poseidon2"
	"github.com/consensys/gnark/frontend"
	stdp2 "github.com/consensys/gnark/std/permutation/poseidon2"
)

const (
	// Width is the Poseidon2 permutation width (HorizenLabs BN254 128-bit security margin: t=4, rF=8, rP=56).
	Width = 4
	// Rate is the number of field elements absorbed per permutation call (capacity = 1).
	Rate = 3
	// FullRounds is the HorizenLabs BN254 t=4 full round count.
	FullRounds = 8
	// PartialRounds is the HorizenLabs BN254 t=4 partial round count.
	PartialRounds = 56
	// BytesPerElement is the injective chunk size per BN254 Fr element (31 bytes = 248 bits < 254-bit r).
	BytesPerElement = 31
)

var (
	// ErrInvalidHexField indicates a non-canonical or malformed BN254 Fr hex string.
	ErrInvalidHexField = errors.New("zk/poseidon2: invalid canonical BN254 Fr hex")
	// ErrPayloadTooLarge indicates plaintext exceeds the configured fixed circuit capacity.
	ErrPayloadTooLarge = errors.New("zk/poseidon2: payload exceeds maximum element capacity")

	// Domain separation constants (248-bit SHA-256 digests, guaranteed canonical < r).
	DomZKLeaf    = HashTagToFr("nektar:zk:leaf:v1")
	DomZKNode    = HashTagToFr("nektar:zk:node:v1")
	DomZKAead    = HashTagToFr("nektar:zk:aead:v1")
	DomZKChunk   = HashTagToFr("nektar:zk:chunk:v1")
	DomZKCred    = HashTagToFr("nektar:zk:cred:v1")
	DomZKRule    = HashTagToFr("nektar:zk:rule:v1")
	DomZKDeriv   = HashTagToFr("nektar:zk:deriv:v1")
	DomZKQuery     = HashTagToFr("nektar:zk:query:v1")
	DomZKVerdict   = HashTagToFr("nektar:zk:verdict:v1")
	DomZKTLSOrigin = HashTagToFr("nektar:zk:zktls-origin:v1")

	hostPermOnce sync.Once
	hostPerm     *p2.Permutation
)

func getHostPermutation() *p2.Permutation {
	hostPermOnce.Do(func() {
		hostPerm = p2.NewPermutation(Width, FullRounds, PartialRounds)
	})
	return hostPerm
}

// NewCircuitPermutation returns the BN254 t=4, rF=8, rP=56 Poseidon2 gadget matching getHostPermutation bit-for-bit.
func NewCircuitPermutation(api frontend.API) (*stdp2.Permutation, error) {
	return stdp2.NewPoseidon2FromParameters(api, Width, FullRounds, PartialRounds)
}

// HashTagToFr maps an arbitrary ASCII domain string deterministically to a canonical BN254 Fr element
// by taking the lower 31 bytes (248 bits < r) of SHA-256(tag).
func HashTagToFr(tag string) fr.Element {
	sum := sha256.Sum256([]byte(tag))
	var padded [32]byte
	copy(padded[1:], sum[:31])
	var e fr.Element
	if err := e.SetBytesCanonical(padded[:]); err != nil {
		panic("zk/poseidon2: 248-bit domain tag failed canonical Fr decode: " + err.Error())
	}
	return e
}

// Bytes32ToLimbs losslessly splits a 32-byte digest into two 128-bit unsigned BN254 Fr limbs (lo = b[0:16], hi = b[16:32], big-endian within each 16-byte limb).
// Collision-free: no modular reduction ever occurs.
func Bytes32ToLimbs(b []byte) (lo, hi fr.Element, err error) {
	if len(b) != 32 {
		return lo, hi, fmt.Errorf("zk/poseidon2: expected 32 bytes, got %d", len(b))
	}
	lo.SetBytes(b[:16])
	hi.SetBytes(b[16:32])
	return lo, hi, nil
}

// Bytes32ToLimbsZeroPadded accepts nil/empty (returning 0, 0) or exactly 32 bytes.
func Bytes32ToLimbsZeroPadded(b []byte) (lo, hi fr.Element, err error) {
	if len(b) == 0 {
		return lo, hi, nil
	}
	return Bytes32ToLimbs(b)
}

// Hex32ToLimbs decodes a 64-char hex digest (or empty -> 0, 0) into lossless (lo, hi) 128-bit limbs.
func Hex32ToLimbs(hexStr string) (lo, hi fr.Element, err error) {
	if hexStr == "" {
		return lo, hi, nil
	}
	b, err := hex.DecodeString(hexStr)
	if err != nil {
		return lo, hi, fmt.Errorf("zk/poseidon2: decode hex32: %w", err)
	}
	return Bytes32ToLimbs(b)
}

// LimbsToBytes32 reconstructs a 32-byte big-endian digest from two 128-bit limbs, failing closed if either limb >= 2^128.
func LimbsToBytes32(lo, hi fr.Element) ([32]byte, error) {
	var out [32]byte
	lb := lo.Bytes()
	hb := hi.Bytes()
	for i := 0; i < 16; i++ {
		if lb[i] != 0 || hb[i] != 0 {
			return out, errors.New("zk/poseidon2: limb exceeds 128 bits")
		}
	}
	copy(out[:16], lb[16:32])
	copy(out[16:32], hb[16:32])
	return out, nil
}

// Bytes20ToFr encodes a 20-byte Hash160 (160 bits < r) losslessly into a single BN254 Fr element.
func Bytes20ToFr(b []byte) (fr.Element, error) {
	var e fr.Element
	if len(b) != 20 {
		return e, fmt.Errorf("zk/poseidon2: expected 20 bytes, got %d", len(b))
	}
	e.SetBytes(b)
	return e, nil
}

// FrToHex encodes a canonical BN254 Fr element as 64 lowercase big-endian hex characters.
func FrToHex(e fr.Element) string {
	b := e.Bytes()
	return hex.EncodeToString(b[:])
}

// HexToFr strictly parses a 64-char big-endian hex string as a canonical BN254 Fr element (< r).
func HexToFr(s string) (fr.Element, error) {
	var e fr.Element
	b, err := hex.DecodeString(s)
	if err != nil || len(b) != 32 {
		return e, ErrInvalidHexField
	}
	if err := e.SetBytesCanonical(b); err != nil {
		return e, fmt.Errorf("%w: %w", ErrInvalidHexField, err)
	}
	return e, nil
}

// FrToBigInt returns a fresh *big.Int copy of e.
func FrToBigInt(e fr.Element) *big.Int {
	var out big.Int
	e.BigInt(&out)
	return &out
}

// PackBytes31 injectively packs raw bytes into exactly maxElems BN254 Fr elements (31 bytes big-endian per element, zero-padded).
func PackBytes31(data []byte, maxElems int) ([]fr.Element, error) {
	if maxElems <= 0 {
		return nil, errors.New("zk/poseidon2: maxElems must be > 0")
	}
	if len(data) > maxElems*BytesPerElement {
		return nil, fmt.Errorf("%w: %d > %d bytes", ErrPayloadTooLarge, len(data), maxElems*BytesPerElement)
	}
	out := make([]fr.Element, maxElems)
	for i := 0; i < maxElems; i++ {
		start := i * BytesPerElement
		if start >= len(data) {
			break
		}
		end := start + BytesPerElement
		if end > len(data) {
			end = len(data)
		}
		var chunk [32]byte
		copy(chunk[1:1+(end-start)], data[start:end])
		if err := out[i].SetBytesCanonical(chunk[:]); err != nil {
			return nil, err
		}
	}
	return out, nil
}

// UnpackBytes31 recovers exact byteLen bytes from PackBytes31 elements, rejecting non-zero padding beyond 248 bits.
func UnpackBytes31(elems []fr.Element, byteLen int) ([]byte, error) {
	if byteLen < 0 || byteLen > len(elems)*BytesPerElement {
		return nil, fmt.Errorf("zk/poseidon2: invalid byteLen %d for %d elements", byteLen, len(elems))
	}
	out := make([]byte, 0, byteLen)
	rem := byteLen
	for i, e := range elems {
		b := e.Bytes()
		if b[0] != 0 {
			return nil, fmt.Errorf("zk/poseidon2: element %d exceeds 248 bits", i)
		}
		if rem == 0 {
			continue
		}
		take := BytesPerElement
		if take > rem {
			take = rem
		}
		out = append(out, b[1:1+take]...)
		rem -= take
	}
	return out, nil
}

// PackNonce20 packs a 4-byte salt and 16-byte offer nonce (160 bits total < r) into a single BN254 Fr element.
func PackNonce20(salt4 [4]byte, offerNonce16 [16]byte) fr.Element {
	var buf [20]byte
	copy(buf[:4], salt4[:])
	copy(buf[4:], offerNonce16[:])
	var e fr.Element
	e.SetBytes(buf[:])
	return e
}

// Permute applies the host BN254 Poseidon2 t=4 permutation in-place.
func Permute(state *[Width]fr.Element) {
	if err := getHostPermutation().Permutation(state[:]); err != nil {
		panic("zk/poseidon2: host permutation failed: " + err.Error())
	}
}

// PermuteInCircuit applies the in-circuit BN254 Poseidon2 t=4 permutation in-place.
func PermuteInCircuit(perm *stdp2.Permutation, state *[Width]frontend.Variable) {
	if err := perm.Permutation(state[:]); err != nil {
		panic("zk/poseidon2: circuit permutation failed: " + err.Error())
	}
}

// Hash computes a length-prefixed, domain-separated Poseidon2 rate-3 sponge digest over arbitrary Fr inputs.
// Initial state: [domain, len(inputs), 0, 0] -> Permute -> absorb chunks of Rate=3 -> squeeze state[0].
func Hash(domain fr.Element, inputs ...fr.Element) fr.Element {
	var st [Width]fr.Element
	st[0] = domain
	st[1].SetUint64(uint64(len(inputs)))
	Permute(&st)
	for i := 0; i < len(inputs); i += Rate {
		end := i + Rate
		if end > len(inputs) {
			end = len(inputs)
		}
		for j := i; j < end; j++ {
			st[j-i].Add(&st[j-i], &inputs[j])
		}
		Permute(&st)
	}
	return st[0]
}

// HashInCircuit is the exact in-circuit equivalent of Hash.
func HashInCircuit(api frontend.API, perm *stdp2.Permutation, domain frontend.Variable, inputs ...frontend.Variable) frontend.Variable {
	st := [Width]frontend.Variable{domain, len(inputs), 0, 0}
	PermuteInCircuit(perm, &st)
	for i := 0; i < len(inputs); i += Rate {
		end := i + Rate
		if end > len(inputs) {
			end = len(inputs)
		}
		for j := i; j < end; j++ {
			st[j-i] = api.Add(st[j-i], inputs[j])
		}
		PermuteInCircuit(perm, &st)
	}
	return st[0]
}

// HashPair compresses two Merkle child nodes in a single permutation: Permute([DomZKNode, left, right, 0])[0].
func HashPair(left, right fr.Element) fr.Element {
	st := [Width]fr.Element{DomZKNode, left, right}
	Permute(&st)
	return st[0]
}

// HashPairInCircuit is the exact in-circuit equivalent of HashPair (1 permutation per Merkle level).
func HashPairInCircuit(perm *stdp2.Permutation, left, right frontend.Variable) frontend.Variable {
	st := [Width]frontend.Variable{DomZKNode, left, right, 0}
	PermuteInCircuit(perm, &st)
	return st[0]
}

// HashBytesWithDomain hashes arbitrary host bytes cleanly by packing them in 31-byte Fr chunks with explicit byte length.
func HashBytesWithDomain(domain fr.Element, b []byte) fr.Element {
	numElems := (len(b) + BytesPerElement - 1) / BytesPerElement
	if numElems == 0 {
		numElems = 1
	}
	packed, err := PackBytes31(b, numElems)
	if err != nil {
		panic("zk/poseidon2: pack bytes: " + err.Error())
	}
	inputs := make([]fr.Element, 0, len(packed)+1)
	var lenFr fr.Element
	lenFr.SetUint64(uint64(len(b)))
	inputs = append(inputs, lenFr)
	inputs = append(inputs, packed...)
	return Hash(domain, inputs...)
}

// HashOfferBind computes the canonical anti-replay offer binding digest for BlindCapsuleSaleCircuit.
func HashOfferBind(wantID, buyerPub, sellerPub string, offerNonce16 [16]byte, priceSats uint64) fr.Element {
	var buf []byte
	appendField := func(s string) {
		var l [4]byte
		binary.LittleEndian.PutUint32(l[:], uint32(len(s)))
		buf = append(buf, l[:]...)
		buf = append(buf, s...)
	}
	appendField(wantID)
	appendField(buyerPub)
	appendField(sellerPub)
	buf = append(buf, offerNonce16[:]...)
	var p [8]byte
	binary.LittleEndian.PutUint64(p[:], priceSats)
	buf = append(buf, p[:]...)
	sum := sha256.Sum256(buf)
	lo, hi, _ := Bytes32ToLimbs(sum[:])
	return Hash(DomZKQuery, lo, hi)
}
