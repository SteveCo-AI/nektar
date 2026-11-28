package aead

import (
	"bytes"
	"crypto/rand"
	"testing"

	"github.com/consensys/gnark-crypto/ecc"
	"github.com/consensys/gnark-crypto/ecc/bn254/fr"
	"github.com/consensys/gnark/frontend"
	"github.com/consensys/gnark/test"
	"github.com/lightwebinc/bcommon/keyed"

	"github.com/kryptokrates/nektar/internal/zk/poseidon2"
)

type compactAEADCircuit struct {
	KeyLo        frontend.Variable
	KeyHi        frontend.Variable
	NonceFr      frontend.Variable                    `gnark:",public"`
	ByteLen      frontend.Variable                    `gnark:",public"`
	PlainElems   [CompactMaxElems]frontend.Variable
	CipherCommit frontend.Variable                    `gnark:",public"`
	Tag          frontend.Variable                    `gnark:",public"`
}

func (c *compactAEADCircuit) Define(api frontend.API) error {
	perm, err := poseidon2.NewCircuitPermutation(api)
	if err != nil {
		return err
	}
	gotCommit, gotTag := SealCompactInCircuit(api, perm, c.KeyLo, c.KeyHi, c.NonceFr, c.ByteLen, c.PlainElems)
	api.AssertIsEqual(gotCommit, c.CipherCommit)
	api.AssertIsEqual(gotTag, c.Tag)
	return nil
}

func TestCompactAEADRoundTripAndCircuitParity(t *testing.T) {
	assert := test.NewAssert(t)
	k, err := keyed.SampleKey(rand.Reader)
	if err != nil {
		t.Fatalf("SampleKey: %v", err)
	}
	salt, err := keyed.SampleSalt(rand.Reader)
	if err != nil {
		t.Fatalf("SampleSalt: %v", err)
	}
	var offerNonce [16]byte
	_, _ = rand.Read(offerNonce[:])

	plaintext := []byte("Fact: BSV NektarAnchor commits zkRoot inside StateHash Q_n with zero covenant redeploy.")
	ct, err := SealCompact(k, salt, offerNonce, plaintext)
	if err != nil {
		t.Fatalf("SealCompact: %v", err)
	}
	raw := ct.MarshalBinary()
	dec, err := UnmarshalCompactCiphertext(raw)
	if err != nil {
		t.Fatalf("UnmarshalCompactCiphertext: %v", err)
	}
	opened, err := OpenCompact(k, dec)
	if err != nil || !bytes.Equal(opened, plaintext) {
		t.Fatalf("OpenCompact failed: err=%v got=%q", err, opened)
	}

	// Tampered ciphertext block must fail constant-time tag verification.
	decTampered := *dec
	decTampered.Blocks[0].SetUint64(123456789)
	if _, err := OpenCompact(k, &decTampered); err == nil {
		t.Fatal("expected ErrAuthFailed on tampered block")
	}

	// Circuit bit-exact parity check.
	keyLo, keyHi, _ := poseidon2.Bytes32ToLimbs(k[:])
	plainElems, _ := poseidon2.PackBytes31(plaintext, CompactMaxElems)
	var circuit compactAEADCircuit
	w := &compactAEADCircuit{
		KeyLo:        keyLo,
		KeyHi:        keyHi,
		NonceFr:      poseidon2.PackNonce20(salt, offerNonce),
		ByteLen:      len(plaintext),
		CipherCommit: ct.Commit,
		Tag:          ct.Tag,
	}
	for i := 0; i < CompactMaxElems; i++ {
		w.PlainElems[i] = plainElems[i]
	}
	assert.ProverSucceeded(&circuit, w, test.WithCurves(ecc.BN254))

	// Wrong key must fail in circuit.
	bad := *w
	bad.KeyLo = 9999
	assert.ProverFailed(&circuit, &bad, test.WithCurves(ecc.BN254))
}

func TestVolumetricAEADAndFraudDetection(t *testing.T) {
	k, _ := keyed.SampleKey(rand.Reader)
	salt, _ := keyed.SampleSalt(rand.Reader)
	var offerNonce [16]byte
	_, _ = rand.Read(offerNonce[:])

	bigPlain := bytes.Repeat([]byte("nektar-volumetric-capsule-chunk-data-"), 400) // ~14.8 KiB -> 4 chunks
	vc, err := SealVolumetric(k, salt, offerNonce, bigPlain)
	if err != nil {
		t.Fatalf("SealVolumetric: %v", err)
	}
	if vc.NumChunks < 3 {
		t.Fatalf("expected >=3 chunks, got %d", vc.NumChunks)
	}
	got, fraud, err := OpenVolumetric(k, vc, vc.PlainChunkRoot)
	if err != nil || fraud != nil || !bytes.Equal(got, bigPlain) {
		t.Fatalf("OpenVolumetric failed: err=%v fraud=%v len=%d", err, fraud, len(got))
	}

	// Simulate seller corrupting chunk 2 before delivery -> deterministic fraud proof must verify!
	corrupted := *vc
	corrupted.Chunks = append([]VolumetricChunk(nil), vc.Chunks...)
	corrupted.Chunks[2].Blocks[0].SetUint64(0xdeadbeef)
	corrupted.Chunks[2].CipherHash = ComputeCompactCiphertextCommit(corrupted.Chunks[2].Blocks, corrupted.Chunks[2].Tag)
	cLeaves := make([]fr.Element, len(corrupted.Chunks))
	for i, ch := range corrupted.Chunks {
		cLeaves[i] = ch.CipherHash
	}
	cTree, err := poseidon2.BuildTree(cLeaves)
	if err != nil {
		t.Fatalf("rebuild CipherTree: %v", err)
	}
	corrupted.CipherTree = cTree
	corrupted.CipherChunkRoot = cTree.Root()

	_, fraud, err = OpenVolumetric(k, &corrupted, vc.PlainChunkRoot)
	if err == nil || fraud == nil {
		t.Fatalf("expected ErrAuthFailed + fraud proof on corrupted chunk, got err=%v fraud=%v", err, fraud)
	}
	hWrapped := keyed.Commitment(k)
	if vErr := VerifyChunkFraud(fraud, hWrapped, corrupted.CipherChunkRoot); vErr != nil {
		t.Fatalf("VerifyChunkFraud failed on genuine fraud: %v", vErr)
	}
}
