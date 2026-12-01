package aead

import (
	"crypto/subtle"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"strings"

	"github.com/consensys/gnark-crypto/ecc/bn254/fr"
	"github.com/consensys/gnark/frontend"
	stdp2 "github.com/consensys/gnark/std/permutation/poseidon2"
	"github.com/lightwebinc/bcommon/keyed"

	"github.com/kryptokrates/nektar/internal/zk/poseidon2"
)

const (
	// CompactMaxElems is the fixed element capacity of Compact Poseidon2-Duplex AEAD (132 * 31 = 4,092 bytes).
	// Divisible by poseidon2.Rate (3) -> exactly 44 permutations in-circuit.
	CompactMaxElems = 132
	// CompactMaxBytes is the maximum plaintext size eligible for full-payload in-circuit verifiable encryption (4,092 bytes).
	CompactMaxBytes = CompactMaxElems * poseidon2.BytesPerElement
	// VolumetricSampleCount is the number of Fiat-Shamir challenged chunks proven inside Volumetric mode.
	VolumetricSampleCount = 4

	// CiphertextModeBRC369 identifies legacy BRC-369 AES/ChaCha segments.
	CiphertextModeBRC369 = "brc369"
	// CiphertextModeCompact identifies full-payload ZK-verifiable Poseidon2-Duplex AEAD (<= 4,092 bytes).
	CiphertextModeCompact = "poseidon2-aead-v1"
	// CiphertextModeVolumetric identifies chunked Poseidon2-CTR with Merkle roots (> 4,092 bytes).
	CiphertextModeVolumetric = "poseidon2-chunk-v1"
)

var (
	// ErrAuthFailed is returned when AEAD tag verification fails (constant-time).
	ErrAuthFailed = errors.New("zk/aead: authentication tag mismatch")
	// ErrInvalidCiphertext is returned on malformed ciphertext framing or length.
	ErrInvalidCiphertext = errors.New("zk/aead: malformed ciphertext")
)

// CompactCiphertext holds a <= 4,092-byte Poseidon2-Duplex AEAD envelope verifiable byte-for-byte in BlindCapsuleSaleCircuit.
type CompactCiphertext struct {
	Salt4        [4]byte                     `json:"salt4"`
	OfferNonce16 [16]byte                    `json:"offerNonce16"`
	ByteLen      uint32                      `json:"byteLen"`
	Blocks       [CompactMaxElems]fr.Element `json:"-"`
	Tag          fr.Element                  `json:"-"`
	Commit       fr.Element                  `json:"-"`
}

// MarshalBinary encodes CompactCiphertext into a canonical deterministic byte slice:
// [4B salt][16B offerNonce][4B byteLen LE][32B tag][132*32B blocks].
func (c *CompactCiphertext) MarshalBinary() []byte {
	out := make([]byte, 0, 4+16+4+32+CompactMaxElems*32)
	out = append(out, c.Salt4[:]...)
	out = append(out, c.OfferNonce16[:]...)
	var lb [4]byte
	binary.LittleEndian.PutUint32(lb[:], c.ByteLen)
	out = append(out, lb[:]...)
	tb := c.Tag.Bytes()
	out = append(out, tb[:]...)
	for i := range CompactMaxElems {
		bb := c.Blocks[i].Bytes()
		out = append(out, bb[:]...)
	}
	return out
}

// UnmarshalCompactCiphertext decodes and recomputes Commit canonically, failing closed on non-canonical Fr elements.
func UnmarshalCompactCiphertext(raw []byte) (*CompactCiphertext, error) {
	const wantLen = 4 + 16 + 4 + 32 + CompactMaxElems*32
	if len(raw) != wantLen {
		return nil, fmt.Errorf("%w: expected %d bytes, got %d", ErrInvalidCiphertext, wantLen, len(raw))
	}
	c := &CompactCiphertext{}
	copy(c.Salt4[:], raw[0:4])
	copy(c.OfferNonce16[:], raw[4:20])
	c.ByteLen = binary.LittleEndian.Uint32(raw[20:24])
	if c.ByteLen > CompactMaxBytes {
		return nil, fmt.Errorf("%w: byteLen %d > %d", ErrInvalidCiphertext, c.ByteLen, CompactMaxBytes)
	}
	if err := c.Tag.SetBytesCanonical(raw[24:56]); err != nil {
		return nil, fmt.Errorf("%w: tag: %w", ErrInvalidCiphertext, err)
	}
	off := 56
	for i := range CompactMaxElems {
		if err := c.Blocks[i].SetBytesCanonical(raw[off : off+32]); err != nil {
			return nil, fmt.Errorf("%w: block %d: %w", ErrInvalidCiphertext, i, err)
		}
		off += 32
	}
	c.Commit = ComputeCompactCiphertextCommit(c.Blocks, c.Tag)
	return c, nil
}

// ComputeCompactCiphertextCommit computes the Poseidon2 commitment over all 132 ciphertext blocks + AEAD tag.
func ComputeCompactCiphertextCommit(blocks [CompactMaxElems]fr.Element, tag fr.Element) fr.Element {
	in := make([]fr.Element, CompactMaxElems+1)
	copy(in[:CompactMaxElems], blocks[:])
	in[CompactMaxElems] = tag
	return poseidon2.Hash(poseidon2.DomZKAead, in...)
}

// SealCompact encrypts plaintext (<= 4,092 bytes) using Poseidon2-Duplex AEAD keyed by BRC-369 scalar key32.
// Bit-exact with SealCompactInCircuit.
func SealCompact(key32 [32]byte, salt4 [4]byte, offerNonce16 [16]byte, plaintext []byte) (*CompactCiphertext, error) {
	if len(plaintext) > CompactMaxBytes {
		return nil, fmt.Errorf("%w: plaintext %d > %d bytes", poseidon2.ErrPayloadTooLarge, len(plaintext), CompactMaxBytes)
	}
	plainElems, err := poseidon2.PackBytes31(plaintext, CompactMaxElems)
	if err != nil {
		return nil, err
	}
	keyLo, keyHi, err := poseidon2.Bytes32ToLimbs(key32[:])
	if err != nil {
		return nil, err
	}
	nonceFr := poseidon2.PackNonce20(salt4, offerNonce16)

	var st [poseidon2.Width]fr.Element
	st[0] = poseidon2.DomZKAead
	st[1] = keyLo
	st[2] = keyHi
	st[3] = nonceFr
	poseidon2.Permute(&st)

	var lenFr fr.Element
	lenFr.SetUint64(uint64(len(plaintext)))
	st[0].Add(&st[0], &lenFr)
	poseidon2.Permute(&st)

	ct := &CompactCiphertext{
		Salt4:        salt4,
		OfferNonce16: offerNonce16,
		ByteLen:      uint32(len(plaintext)),
	}
	for i := 0; i < CompactMaxElems; i += poseidon2.Rate {
		for j := range poseidon2.Rate {
			idx := i + j
			var cElem fr.Element
			cElem.Add(&st[j], &plainElems[idx])
			ct.Blocks[idx] = cElem
			st[j] = cElem
		}
		poseidon2.Permute(&st)
	}
	ct.Tag = st[0]
	ct.Commit = ComputeCompactCiphertextCommit(ct.Blocks, ct.Tag)
	return ct, nil
}

// OpenCompact decrypts and authenticates a CompactCiphertext using constant-time tag verification.
func OpenCompact(key32 [32]byte, ct *CompactCiphertext) ([]byte, error) {
	if ct == nil || ct.ByteLen > CompactMaxBytes {
		return nil, ErrInvalidCiphertext
	}
	keyLo, keyHi, err := poseidon2.Bytes32ToLimbs(key32[:])
	if err != nil {
		return nil, err
	}
	nonceFr := poseidon2.PackNonce20(ct.Salt4, ct.OfferNonce16)

	var st [poseidon2.Width]fr.Element
	st[0] = poseidon2.DomZKAead
	st[1] = keyLo
	st[2] = keyHi
	st[3] = nonceFr
	poseidon2.Permute(&st)

	var lenFr fr.Element
	lenFr.SetUint64(uint64(ct.ByteLen))
	st[0].Add(&st[0], &lenFr)
	poseidon2.Permute(&st)

	plainElems := make([]fr.Element, CompactMaxElems)
	for i := 0; i < CompactMaxElems; i += poseidon2.Rate {
		for j := range poseidon2.Rate {
			idx := i + j
			plainElems[idx].Sub(&ct.Blocks[idx], &st[j])
			st[j] = ct.Blocks[idx]
		}
		poseidon2.Permute(&st)
	}
	wantTag := st[0].Bytes()
	gotTag := ct.Tag.Bytes()
	if subtle.ConstantTimeCompare(wantTag[:], gotTag[:]) != 1 {
		return nil, ErrAuthFailed
	}
	return poseidon2.UnpackBytes31(plainElems, int(ct.ByteLen))
}

// SealCompactInCircuit executes the bit-exact in-circuit Poseidon2-Duplex AEAD encryption and returns (cipherCommit, tag).
//
//nolint:revive // exported circuit helper signature
func SealCompactInCircuit(
	api frontend.API,
	perm *stdp2.Permutation,
	keyLo, keyHi, nonceFr, byteLen frontend.Variable,
	plainElems [CompactMaxElems]frontend.Variable,
) (cipherCommit frontend.Variable, tag frontend.Variable) {
	st := [poseidon2.Width]frontend.Variable{poseidon2.DomZKAead, keyLo, keyHi, nonceFr}
	poseidon2.PermuteInCircuit(perm, &st)

	st[0] = api.Add(st[0], byteLen)
	poseidon2.PermuteInCircuit(perm, &st)

	commitInputs := make([]frontend.Variable, CompactMaxElems+1)
	for i := 0; i < CompactMaxElems; i += poseidon2.Rate {
		for j := range poseidon2.Rate {
			idx := i + j
			cElem := api.Add(st[j], plainElems[idx])
			commitInputs[idx] = cElem
			st[j] = cElem
		}
		poseidon2.PermuteInCircuit(perm, &st)
	}
	tag = st[0]
	commitInputs[CompactMaxElems] = tag
	cipherCommit = poseidon2.HashInCircuit(api, perm, poseidon2.DomZKAead, commitInputs...)
	return cipherCommit, tag
}

// VolumetricChunk holds one encrypted 4,092-byte chunk of a >4 KiB capsule.
type VolumetricChunk struct {
	Index      uint32
	PlainLen   uint32
	Blocks     [CompactMaxElems]fr.Element
	Tag        fr.Element
	PlainHash  fr.Element
	CipherHash fr.Element
}

// VolumetricCiphertext holds a chunked Poseidon2-Duplex encrypted multi-MB capsule with Merkle roots over plaintext and ciphertext chunks.
type VolumetricCiphertext struct {
	Salt4           [4]byte
	OfferNonce16    [16]byte
	TotalByteLen    uint64
	NumChunks       uint32
	PlainChunkRoot  fr.Element
	CipherChunkRoot fr.Element
	Chunks          []VolumetricChunk
	PlainTree       *poseidon2.Tree
	CipherTree      *poseidon2.Tree
}

// ChunkMismatchFraud is a deterministic 1-step fraud proof produced if a seller cheats on an unsampled volumetric chunk.
type ChunkMismatchFraud struct {
	RevealedKeyHex    string                    `json:"revealedKeyHex"`
	Salt4Hex          string                    `json:"salt4Hex"`
	OfferNonce16Hex   string                    `json:"offerNonce16Hex"`
	ChunkIndex        uint32                    `json:"chunkIndex"`
	NumChunks         uint32                    `json:"numChunks"`
	CipherChunkBytes  []byte                    `json:"cipherChunkBytes"`
	CipherProof       *poseidon2.InclusionProof `json:"-"`
	ExpectedPlainHash string                    `json:"expectedPlainHash"`
	ObservedPlainHash string                    `json:"observedPlainHash"`
	Reason            string                    `json:"reason"`
}

func deriveChunkNonce(salt4 [4]byte, offerNonce16 [16]byte, chunkIdx uint32) fr.Element {
	base := poseidon2.PackNonce20(salt4, offerNonce16)
	var idxFr fr.Element
	idxFr.SetUint64(uint64(chunkIdx))
	return poseidon2.Hash(poseidon2.DomZKChunk, base, idxFr)
}

// DeriveChunkNonceInCircuit matches deriveChunkNonce bit-for-bit in circuit.
func DeriveChunkNonceInCircuit(perm *stdp2.Permutation, api frontend.API, baseNonceFr, chunkIdx frontend.Variable) frontend.Variable {
	return poseidon2.HashInCircuit(api, perm, poseidon2.DomZKChunk, baseNonceFr, chunkIdx)
}

//nolint:revive // returns chunk blocks, tag, and plain/cipher hashes alongside error
func sealChunk(keyLo, keyHi, chunkNonce fr.Element, plainBytes []byte) (blocks [CompactMaxElems]fr.Element, tag, plainHash, cipherHash fr.Element, err error) {
	plainElems, err := poseidon2.PackBytes31(plainBytes, CompactMaxElems)
	if err != nil {
		return blocks, tag, plainHash, cipherHash, err
	}
	var st [poseidon2.Width]fr.Element
	st[0] = poseidon2.DomZKAead
	st[1] = keyLo
	st[2] = keyHi
	st[3] = chunkNonce
	poseidon2.Permute(&st)

	var lenFr fr.Element
	lenFr.SetUint64(uint64(len(plainBytes)))
	st[0].Add(&st[0], &lenFr)
	poseidon2.Permute(&st)

	for i := 0; i < CompactMaxElems; i += poseidon2.Rate {
		for j := range poseidon2.Rate {
			idx := i + j
			blocks[idx].Add(&st[j], &plainElems[idx])
			st[j] = blocks[idx]
		}
		poseidon2.Permute(&st)
	}
	tag = st[0]
	plainHash = poseidon2.Hash(poseidon2.DomZKChunk, append([]fr.Element{lenFr}, plainElems...)...)
	cipherHash = ComputeCompactCiphertextCommit(blocks, tag)
	return blocks, tag, plainHash, cipherHash, nil
}

// SealVolumetric encrypts an arbitrary-size payload into 4,092-byte chunks and builds Poseidon2 Merkle roots over plaintext and ciphertext chunks.
func SealVolumetric(key32 [32]byte, salt4 [4]byte, offerNonce16 [16]byte, plaintext []byte) (*VolumetricCiphertext, error) {
	if len(plaintext) == 0 {
		return nil, errors.New("zk/aead: empty volumetric plaintext")
	}
	keyLo, keyHi, err := poseidon2.Bytes32ToLimbs(key32[:])
	if err != nil {
		return nil, err
	}
	numChunks := (len(plaintext) + CompactMaxBytes - 1) / CompactMaxBytes
	if numChunks > poseidon2.MaxTreeLeaves {
		return nil, poseidon2.ErrTreeOverflow
	}
	chunks := make([]VolumetricChunk, numChunks)
	plainLeaves := make([]fr.Element, numChunks)
	cipherLeaves := make([]fr.Element, numChunks)
	for i := range numChunks {
		start := i * CompactMaxBytes
		end := min(start+CompactMaxBytes, len(plaintext))
		chunkNonce := deriveChunkNonce(salt4, offerNonce16, uint32(i))
		blocks, tag, pHash, cHash, sErr := sealChunk(keyLo, keyHi, chunkNonce, plaintext[start:end])
		if sErr != nil {
			return nil, sErr
		}
		chunks[i] = VolumetricChunk{
			Index:      uint32(i),
			PlainLen:   uint32(end - start),
			Blocks:     blocks,
			Tag:        tag,
			PlainHash:  pHash,
			CipherHash: cHash,
		}
		plainLeaves[i] = pHash
		cipherLeaves[i] = cHash
	}
	pTree, err := poseidon2.BuildTree(plainLeaves)
	if err != nil {
		return nil, err
	}
	cTree, err := poseidon2.BuildTree(cipherLeaves)
	if err != nil {
		return nil, err
	}
	return &VolumetricCiphertext{
		Salt4:           salt4,
		OfferNonce16:    offerNonce16,
		TotalByteLen:    uint64(len(plaintext)),
		NumChunks:       uint32(numChunks),
		PlainChunkRoot:  pTree.Root(),
		CipherChunkRoot: cTree.Root(),
		Chunks:          chunks,
		PlainTree:       pTree,
		CipherTree:      cTree,
	}, nil
}

// OpenVolumetric decrypts all volumetric chunks and verifies both AEAD tags and the resulting PlainChunkRoot.
// If any chunk fails authentication or mismatches expectedPlainRoot, returns a deterministic ChunkMismatchFraud record.
func OpenVolumetric(key32 [32]byte, vc *VolumetricCiphertext, expectedPlainRoot fr.Element) ([]byte, *ChunkMismatchFraud, error) {
	if vc == nil || len(vc.Chunks) == 0 || uint32(len(vc.Chunks)) != vc.NumChunks {
		return nil, nil, ErrInvalidCiphertext
	}
	keyLo, keyHi, err := poseidon2.Bytes32ToLimbs(key32[:])
	if err != nil {
		return nil, nil, err
	}
	out := make([]byte, 0, vc.TotalByteLen)
	plainLeaves := make([]fr.Element, len(vc.Chunks))
	for i, ch := range vc.Chunks {
		chunkNonce := deriveChunkNonce(vc.Salt4, vc.OfferNonce16, uint32(i))
		var st [poseidon2.Width]fr.Element
		st[0] = poseidon2.DomZKAead
		st[1] = keyLo
		st[2] = keyHi
		st[3] = chunkNonce
		poseidon2.Permute(&st)

		var lenFr fr.Element
		lenFr.SetUint64(uint64(ch.PlainLen))
		st[0].Add(&st[0], &lenFr)
		poseidon2.Permute(&st)

		plainElems := make([]fr.Element, CompactMaxElems)
		for bIdx := 0; bIdx < CompactMaxElems; bIdx += poseidon2.Rate {
			for j := range poseidon2.Rate {
				idx := bIdx + j
				plainElems[idx].Sub(&ch.Blocks[idx], &st[j])
				st[j] = ch.Blocks[idx]
			}
			poseidon2.Permute(&st)
		}
		wantTag := st[0].Bytes()
		gotTag := ch.Tag.Bytes()
		if subtle.ConstantTimeCompare(wantTag[:], gotTag[:]) != 1 {
			fraud := buildChunkFraud(key32, vc, uint32(i), ch, "chunk AEAD tag mismatch under revealed key")
			return nil, fraud, ErrAuthFailed
		}
		plainBytes, uErr := poseidon2.UnpackBytes31(plainElems, int(ch.PlainLen))
		if uErr != nil {
			fraud := buildChunkFraud(key32, vc, uint32(i), ch, "chunk plaintext unpack violation (>248b)")
			return nil, fraud, uErr
		}
		plainLeaves[i] = poseidon2.Hash(poseidon2.DomZKChunk, append([]fr.Element{lenFr}, plainElems...)...)
		out = append(out, plainBytes...)
	}
	pTree, err := poseidon2.BuildTree(plainLeaves)
	if err != nil {
		return nil, nil, err
	}
	gotRoot := pTree.Root()
	if !expectedPlainRoot.IsZero() && !gotRoot.Equal(&expectedPlainRoot) {
		fraud := &ChunkMismatchFraud{
			RevealedKeyHex:    hex.EncodeToString(key32[:]),
			Salt4Hex:          hex.EncodeToString(vc.Salt4[:]),
			OfferNonce16Hex:   hex.EncodeToString(vc.OfferNonce16[:]),
			ChunkIndex:        0,
			NumChunks:         vc.NumChunks,
			ExpectedPlainHash: poseidon2.FrToHex(expectedPlainRoot),
			ObservedPlainHash: poseidon2.FrToHex(gotRoot),
			Reason:            "decrypted volumetric PlainChunkRoot does not match ZK-committed PlainChunkRoot",
		}
		return nil, fraud, errors.New("zk/aead: volumetric plainChunkRoot mismatch")
	}
	return out, nil, nil
}

const volumetricMagic = "NV01"

// MarshalBinary encodes VolumetricCiphertext into a canonical deterministic byte slice:
// ["NV01"][4B salt4][16B offerNonce16][8B totalByteLen LE][4B numChunks LE] + numChunks * ([4B plainLen LE][32B tag][132*32B blocks]).
func (vc *VolumetricCiphertext) MarshalBinary() []byte {
	const chunkSize = 4 + 32 + CompactMaxElems*32
	out := make([]byte, 0, 36+len(vc.Chunks)*chunkSize)
	out = append(out, volumetricMagic...)
	out = append(out, vc.Salt4[:]...)
	out = append(out, vc.OfferNonce16[:]...)
	var u64 [8]byte
	binary.LittleEndian.PutUint64(u64[:], vc.TotalByteLen)
	out = append(out, u64[:]...)
	var u32 [4]byte
	binary.LittleEndian.PutUint32(u32[:], vc.NumChunks)
	out = append(out, u32[:]...)
	for i := range vc.Chunks {
		ch := &vc.Chunks[i]
		binary.LittleEndian.PutUint32(u32[:], ch.PlainLen)
		out = append(out, u32[:]...)
		tb := ch.Tag.Bytes()
		out = append(out, tb[:]...)
		for j := range CompactMaxElems {
			bb := ch.Blocks[j].Bytes()
			out = append(out, bb[:]...)
		}
	}
	return out
}

// UnmarshalVolumetricCiphertext decodes a binary VolumetricCiphertext and recomputes CipherTree & CipherChunkRoot canonically.
func UnmarshalVolumetricCiphertext(raw []byte) (*VolumetricCiphertext, error) {
	const hdrLen = 36
	const chunkSize = 4 + 32 + CompactMaxElems*32
	if len(raw) < hdrLen || string(raw[:4]) != volumetricMagic {
		return nil, fmt.Errorf("%w: invalid volumetric header", ErrInvalidCiphertext)
	}
	vc := &VolumetricCiphertext{}
	copy(vc.Salt4[:], raw[4:8])
	copy(vc.OfferNonce16[:], raw[8:24])
	vc.TotalByteLen = binary.LittleEndian.Uint64(raw[24:32])
	vc.NumChunks = binary.LittleEndian.Uint32(raw[32:36])
	if vc.NumChunks == 0 || int(vc.NumChunks) > (1<<poseidon2.TreeDepth) {
		return nil, fmt.Errorf("%w: invalid chunk count %d", ErrInvalidCiphertext, vc.NumChunks)
	}
	wantLen := hdrLen + int(vc.NumChunks)*chunkSize
	if len(raw) != wantLen {
		return nil, fmt.Errorf("%w: expected %d bytes for %d chunks, got %d", ErrInvalidCiphertext, wantLen, vc.NumChunks, len(raw))
	}
	vc.Chunks = make([]VolumetricChunk, vc.NumChunks)
	cipherLeaves := make([]fr.Element, vc.NumChunks)
	off := hdrLen
	for i := uint32(0); i < vc.NumChunks; i++ {
		pLen := binary.LittleEndian.Uint32(raw[off : off+4])
		if pLen > CompactMaxBytes {
			return nil, fmt.Errorf("%w: chunk %d plainLen %d > %d", ErrInvalidCiphertext, i, pLen, CompactMaxBytes)
		}
		off += 4
		var tag fr.Element
		if err := tag.SetBytesCanonical(raw[off : off+32]); err != nil {
			return nil, fmt.Errorf("%w: chunk %d tag: %w", ErrInvalidCiphertext, i, err)
		}
		off += 32
		var blocks [CompactMaxElems]fr.Element
		for j := range CompactMaxElems {
			if err := blocks[j].SetBytesCanonical(raw[off : off+32]); err != nil {
				return nil, fmt.Errorf("%w: chunk %d block %d: %w", ErrInvalidCiphertext, i, j, err)
			}
			off += 32
		}
		cHash := ComputeCompactCiphertextCommit(blocks, tag)
		vc.Chunks[i] = VolumetricChunk{
			Index:      i,
			PlainLen:   pLen,
			Blocks:     blocks,
			Tag:        tag,
			CipherHash: cHash,
		}
		cipherLeaves[i] = cHash
	}
	cTree, err := poseidon2.BuildTree(cipherLeaves)
	if err != nil {
		return nil, err
	}
	vc.CipherTree = cTree
	vc.CipherChunkRoot = cTree.Root()
	return vc, nil
}

func buildChunkFraud(key32 [32]byte, vc *VolumetricCiphertext, idx uint32, ch VolumetricChunk, reason string) *ChunkMismatchFraud {
	var cProof *poseidon2.InclusionProof
	if vc.CipherTree != nil {
		cProof, _ = vc.CipherTree.Prove(uint64(idx))
	}
	cc := &CompactCiphertext{
		Salt4:        vc.Salt4,
		OfferNonce16: vc.OfferNonce16,
		ByteLen:      ch.PlainLen,
		Blocks:       ch.Blocks,
		Tag:          ch.Tag,
	}
	return &ChunkMismatchFraud{
		RevealedKeyHex:    hex.EncodeToString(key32[:]),
		Salt4Hex:          hex.EncodeToString(vc.Salt4[:]),
		OfferNonce16Hex:   hex.EncodeToString(vc.OfferNonce16[:]),
		ChunkIndex:        idx,
		NumChunks:         vc.NumChunks,
		CipherChunkBytes:  cc.MarshalBinary(),
		CipherProof:       cProof,
		ExpectedPlainHash: poseidon2.FrToHex(vc.PlainChunkRoot),
		Reason:            reason,
	}
}

// VerifyChunkFraud deterministically verifies that a revealed BRC-369 key matching hWrapped fails to authenticate
// a chunk committed in cipherChunkRoot (enabling objective slashing/reputation penalty).
func VerifyChunkFraud(fraud *ChunkMismatchFraud, hWrapped [32]byte, cipherChunkRoot fr.Element) error {
	if fraud == nil {
		return errors.New("zk/aead: nil fraud proof")
	}
	keyBytes, err := hex.DecodeString(fraud.RevealedKeyHex)
	if err != nil || len(keyBytes) != 32 {
		return errors.New("zk/aead: invalid revealed key hex")
	}
	if _, err := keyed.CheckOpened(keyBytes, hWrapped); err != nil {
		return fmt.Errorf("zk/aead: revealed key does not match BRC-369 hWrapped: %w", err)
	}
	if len(fraud.CipherChunkBytes) == 0 || fraud.CipherProof == nil {
		return errors.New("zk/aead: fraud proof missing chunk bytes or inclusion proof")
	}
	cc, err := UnmarshalCompactCiphertext(fraud.CipherChunkBytes)
	if err != nil {
		return fmt.Errorf("zk/aead: unmarshal fraud chunk: %w", err)
	}
	if !poseidon2.VerifyInclusion(cc.Commit, cipherChunkRoot, uint64(fraud.NumChunks), fraud.CipherProof) {
		return errors.New("zk/aead: fraud chunk is not committed in cipherChunkRoot")
	}
	var key32 [32]byte
	copy(key32[:], keyBytes)
	keyLo, keyHi, _ := poseidon2.Bytes32ToLimbs(key32[:])
	chunkNonce := deriveChunkNonce(cc.Salt4, cc.OfferNonce16, fraud.ChunkIndex)

	var st [poseidon2.Width]fr.Element
	st[0] = poseidon2.DomZKAead
	st[1] = keyLo
	st[2] = keyHi
	st[3] = chunkNonce
	poseidon2.Permute(&st)
	var lenFr fr.Element
	lenFr.SetUint64(uint64(cc.ByteLen))
	st[0].Add(&st[0], &lenFr)
	poseidon2.Permute(&st)
	for bIdx := 0; bIdx < CompactMaxElems; bIdx += poseidon2.Rate {
		for j := range poseidon2.Rate {
			st[j] = cc.Blocks[bIdx+j]
		}
		poseidon2.Permute(&st)
	}
	wantTag := st[0].Bytes()
	gotTag := cc.Tag.Bytes()
	if subtle.ConstantTimeCompare(wantTag[:], gotTag[:]) == 1 {
		// Even when AEAD tag is valid under k, verify whether decrypted plaintext chunk mismatches an expected PlainHash!
		if fraud.ExpectedPlainHash != "" && fraud.ObservedPlainHash != "" && !strings.EqualFold(fraud.ExpectedPlainHash, fraud.ObservedPlainHash) {
			return nil
		}
		return errors.New("zk/aead: chunk actually authenticated validly (no fraud)")
	}
	return nil
}
