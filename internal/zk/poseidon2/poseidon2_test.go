package poseidon2

import (
	"bytes"
	"crypto/rand"
	"testing"

	"github.com/consensys/gnark-crypto/ecc"
	"github.com/consensys/gnark-crypto/ecc/bn254/fr"
	"github.com/consensys/gnark/frontend"
	"github.com/consensys/gnark/test"
)

type hashParityCircuit struct {
	Domain frontend.Variable    `gnark:",public"`
	Inputs [5]frontend.Variable
	Digest frontend.Variable    `gnark:",public"`
}

func (c *hashParityCircuit) Define(api frontend.API) error {
	perm, err := NewCircuitPermutation(api)
	if err != nil {
		return err
	}
	got := HashInCircuit(api, perm, c.Domain, c.Inputs[0], c.Inputs[1], c.Inputs[2], c.Inputs[3], c.Inputs[4])
	api.AssertIsEqual(got, c.Digest)
	return nil
}

type treeParityCircuit struct {
	Leaf      frontend.Variable
	Root      frontend.Variable            `gnark:",public"`
	Index     frontend.Variable
	BatchSize frontend.Variable            `gnark:",public"`
	Siblings  [TreeDepth]frontend.Variable
}

func (c *treeParityCircuit) Define(api frontend.API) error {
	perm, err := NewCircuitPermutation(api)
	if err != nil {
		return err
	}
	VerifyInclusionInCircuit(api, perm, c.Leaf, c.Root, c.Index, c.BatchSize, c.Siblings)
	return nil
}

func TestPoseidon2HostCircuitParity(t *testing.T) {
	assert := test.NewAssert(t)
	var in [5]fr.Element
	for i := range in {
		in[i].SetUint64(uint64(1000 + i*777))
	}
	digest := Hash(DomZKLeaf, in[0], in[1], in[2], in[3], in[4])

	var circuit hashParityCircuit
	w := &hashParityCircuit{
		Domain: DomZKLeaf,
		Digest: digest,
	}
	for i := range in {
		w.Inputs[i] = in[i]
	}
	assert.ProverSucceeded(&circuit, w, test.WithCurves(ecc.BN254))

	// Mutated digest must fail.
	bad := *w
	var wrong fr.Element
	wrong.SetUint64(42)
	bad.Digest = wrong
	assert.ProverFailed(&circuit, &bad, test.WithCurves(ecc.BN254))
}

func TestZKTreeParityAndBounds(t *testing.T) {
	assert := test.NewAssert(t)
	leaves := make([]fr.Element, 7)
	for i := range leaves {
		var sha [32]byte
		sha[0] = byte(i + 1)
		leaves[i] = ComputeZKLeaf(LeafMeta{
			PayloadHash: HashTagToFr("frag"),
			SHALeaf:     sha,
			UnitCount:   uint32(10 + i),
			Grade:       GradeToUint8("A"),
			Level:       0,
			Distilled:   true,
			CreatedAt:   1730000000 + uint64(i),
		})
	}
	tree, err := BuildTree(leaves)
	if err != nil {
		t.Fatalf("BuildTree: %v", err)
	}
	prf, err := tree.Prove(5)
	if err != nil {
		t.Fatalf("Prove: %v", err)
	}
	if !VerifyInclusion(leaves[5], tree.Root(), tree.Size(), prf) {
		t.Fatal("host VerifyInclusion failed on valid proof")
	}
	if VerifyInclusion(leaves[5], tree.Root(), 5, prf) {
		t.Fatal("host VerifyInclusion must reject index == batchSize")
	}

	var circuit treeParityCircuit
	w := &treeParityCircuit{
		Leaf:      leaves[5],
		Root:      tree.Root(),
		Index:     5,
		BatchSize: tree.Size(),
	}
	for i := 0; i < TreeDepth; i++ {
		w.Siblings[i] = prf.Siblings[i]
	}
	assert.ProverSucceeded(&circuit, w, test.WithCurves(ecc.BN254))

	// Out-of-bounds index == batchSize must fail in-circuit (prevents CVE-2012-2459 / padding slot forgery).
	oob := *w
	oob.BatchSize = 5
	assert.ProverFailed(&circuit, &oob, test.WithCurves(ecc.BN254))
}

func TestBytes32LimbsAndPackBytes31RoundTrip(t *testing.T) {
	var raw [32]byte
	_, _ = rand.Read(raw[:])
	lo, hi, err := Bytes32ToLimbs(raw[:])
	if err != nil {
		t.Fatalf("Bytes32ToLimbs: %v", err)
	}
	got, err := LimbsToBytes32(lo, hi)
	if err != nil || got != raw {
		t.Fatalf("LimbsToBytes32 mismatch: err=%v", err)
	}

	msg := []byte("Verifiable AI memory anchored on BSV with BN254 Poseidon2!")
	packed, err := PackBytes31(msg, 4)
	if err != nil {
		t.Fatalf("PackBytes31: %v", err)
	}
	unpacked, err := UnpackBytes31(packed, len(msg))
	if err != nil || !bytes.Equal(unpacked, msg) {
		t.Fatalf("UnpackBytes31 mismatch: err=%v got=%q", err, unpacked)
	}
}
