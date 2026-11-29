package zk

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"math/big"
	"os"
	"path/filepath"
	"testing"

	"github.com/consensys/gnark-crypto/ecc"
	bn254 "github.com/consensys/gnark-crypto/ecc/bn254"
	"github.com/consensys/gnark-crypto/ecc/bn254/fp"
	"github.com/consensys/gnark-crypto/ecc/bn254/fr"
	"github.com/consensys/gnark-crypto/ecc/bn254/kzg"
	"github.com/consensys/gnark/backend/groth16"
	"github.com/consensys/gnark/backend/groth16/bn254/mpcsetup"
	"github.com/consensys/gnark/backend/plonk"
	csbn254 "github.com/consensys/gnark/constraint/bn254"
	"github.com/consensys/gnark/frontend"
	"github.com/consensys/gnark/frontend/cs/r1cs"
	"github.com/consensys/gnark/frontend/cs/scs"
)

type ptauTinyCircuit struct {
	X frontend.Variable
	Y frontend.Variable `gnark:",public"`
}

func (c *ptauTinyCircuit) Define(api frontend.API) error {
	x2 := api.Mul(c.X, c.X)
	x3 := api.Mul(x2, c.X)
	api.AssertIsEqual(api.Add(x3, c.X, 5), c.Y)
	return nil
}

func encodeFpLETest(e fp.Element, montgomery bool) [32]byte {
	var out [32]byte
	if montgomery {
		binary.LittleEndian.PutUint64(out[0:8], e[0])
		binary.LittleEndian.PutUint64(out[8:16], e[1])
		binary.LittleEndian.PutUint64(out[16:24], e[2])
		binary.LittleEndian.PutUint64(out[24:32], e[3])
		return out
	}
	be := e.Bytes()
	for i := range 32 {
		out[i] = be[31-i]
	}
	return out
}

func writeG1Test(buf *bytes.Buffer, p bn254.G1Affine, montgomery bool) {
	x := encodeFpLETest(p.X, montgomery)
	y := encodeFpLETest(p.Y, montgomery)
	buf.Write(x[:])
	buf.Write(y[:])
}

func writeG2Test(buf *bytes.Buffer, p bn254.G2Affine, montgomery bool) {
	x0 := encodeFpLETest(p.X.A0, montgomery)
	x1 := encodeFpLETest(p.X.A1, montgomery)
	y0 := encodeFpLETest(p.Y.A0, montgomery)
	y1 := encodeFpLETest(p.Y.A1, montgomery)
	buf.Write(x0[:])
	buf.Write(x1[:])
	buf.Write(y0[:])
	buf.Write(y1[:])
}

func writeSectionTest(dst *bytes.Buffer, secID uint32, body []byte) {
	var sh [12]byte
	binary.LittleEndian.PutUint32(sh[0:4], secID)
	binary.LittleEndian.PutUint64(sh[4:12], uint64(len(body)))
	dst.Write(sh[:])
	dst.Write(body)
}

func buildSyntheticPTauFile(t *testing.T, dir string, power uint32, montgomery bool, tamper func(tauG1 []bn254.G1Affine, alphaTauG1 []bn254.G1Affine)) (string, string) {
	t.Helper()
	n := uint64(1) << power
	tau := new(fr.Element).SetUint64(7777771)
	alpha := new(fr.Element).SetUint64(1234567)
	beta := new(fr.Element).SetUint64(8910111)

	_, _, g1Gen, g2Gen := bn254.Generators()

	tauG1 := make([]bn254.G1Affine, 2*n-1)
	tauG2 := make([]bn254.G2Affine, n)
	alphaTauG1 := make([]bn254.G1Affine, n)
	betaTauG1 := make([]bn254.G1Affine, n)

	var cur fr.Element
	cur.SetOne()
	var bi big.Int
	for i := range 2*n - 1 {
		cur.BigInt(&bi)
		tauG1[i].ScalarMultiplication(&g1Gen, &bi)
		if i < n {
			tauG2[i].ScalarMultiplication(&g2Gen, &bi)
			var aT, bT fr.Element
			aT.Mul(&cur, alpha)
			bT.Mul(&cur, beta)
			aT.BigInt(&bi)
			alphaTauG1[i].ScalarMultiplication(&g1Gen, &bi)
			bT.BigInt(&bi)
			betaTauG1[i].ScalarMultiplication(&g1Gen, &bi)
		}
		cur.Mul(&cur, tau)
	}
	var betaBI big.Int
	beta.BigInt(&betaBI)
	var betaG2 bn254.G2Affine
	betaG2.ScalarMultiplication(&g2Gen, &betaBI)

	if tamper != nil {
		tamper(tauG1, alphaTauG1)
	}

	var out bytes.Buffer
	out.WriteString("ptau")
	var meta [8]byte
	binary.LittleEndian.PutUint32(meta[0:4], 1)
	binary.LittleEndian.PutUint32(meta[4:8], 6)
	out.Write(meta[:])

	// Section 1: header
	var sec1 bytes.Buffer
	var u32 [4]byte
	binary.LittleEndian.PutUint32(u32[:], 32)
	sec1.Write(u32[:])
	primeBE := fp.Modulus().FillBytes(make([]byte, 32))
	primeLE := reverse32(primeBE)
	sec1.Write(primeLE[:])
	binary.LittleEndian.PutUint32(u32[:], power)
	sec1.Write(u32[:])
	binary.LittleEndian.PutUint32(u32[:], power)
	sec1.Write(u32[:])
	writeSectionTest(&out, ptauSecHeader, sec1.Bytes())

	// Section 2: tauG1
	var sec2 bytes.Buffer
	for _, p := range tauG1 {
		writeG1Test(&sec2, p, montgomery)
	}
	writeSectionTest(&out, ptauSecTauG1, sec2.Bytes())

	// Section 3: tauG2
	var sec3 bytes.Buffer
	for _, p := range tauG2 {
		writeG2Test(&sec3, p, montgomery)
	}
	writeSectionTest(&out, ptauSecTauG2, sec3.Bytes())

	// Section 4: alphaTauG1
	var sec4 bytes.Buffer
	for _, p := range alphaTauG1 {
		writeG1Test(&sec4, p, montgomery)
	}
	writeSectionTest(&out, ptauSecAlphaTauG1, sec4.Bytes())

	// Section 5: betaTauG1
	var sec5 bytes.Buffer
	for _, p := range betaTauG1 {
		writeG1Test(&sec5, p, montgomery)
	}
	writeSectionTest(&out, ptauSecBetaTauG1, sec5.Bytes())

	// Section 6: betaG2
	var sec6 bytes.Buffer
	writeG2Test(&sec6, betaG2, montgomery)
	writeSectionTest(&out, ptauSecBetaG2, sec6.Bytes())

	p := filepath.Join(dir, "test.ptau")
	if err := os.WriteFile(p, out.Bytes(), 0o600); err != nil {
		t.Fatalf("write test ptau: %v", err)
	}
	sum := sha256.Sum256(out.Bytes())
	return p, hex.EncodeToString(sum[:])
}

func TestImportPTauToKZGSRSAndPLONKProveVerify(t *testing.T) {
	for _, mont := range []bool{true, false} {
		name := "montgomery"
		if !mont {
			name = "canonical"
		}
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			ptauPath, ptauSHA := buildSyntheticPTauFile(t, dir, 5, mont, nil)

			srs, info, err := ImportPTauToKZGSRS(ptauPath, ptauSHA, 0)
			if err != nil {
				t.Fatalf("ImportPTauToKZGSRS: %v", err)
			}
			if info.Power != 5 || info.Montgomery != mont || info.SHA256Hex != ptauSHA {
				t.Fatalf("unexpected PTauInfo: %+v", info)
			}

			srsPath := filepath.Join(dir, "bn254_kzg_universal.srs")
			srsSHA, nBytes, err := WriteKZGSRSFile(srsPath, srs)
			if err != nil {
				t.Fatalf("WriteKZGSRSFile: %v", err)
			}
			if nBytes <= 0 || len(srsSHA) != 64 {
				t.Fatalf("invalid written SRS metadata: bytes=%d sha=%q", nBytes, srsSHA)
			}

			// Verify mainnet srsManager accepts the imported SRS with pinned SHA-256 and produces a valid PLONK proof.
			mgr := newSRSManager(SRSConfig{
				DataDir:        dir,
				Network:        "main",
				SRSPath:        srsPath,
				ExpectedSHA256: srsSHA,
				AllowSynthetic: false,
			})
			ccs, err := frontend.Compile(ecc.BN254.ScalarField(), scs.NewBuilder, &ptauTinyCircuit{})
			if err != nil {
				t.Fatalf("compile scs: %v", err)
			}
			loaded, err := mgr.ResolveForCS(context.Background(), ccs)
			if err != nil {
				t.Fatalf("ResolveForCS on mainnet with imported ptau SRS: %v", err)
			}
			if loaded.Synthetic {
				t.Fatal("expected imported ptau SRS to have Synthetic=false")
			}
			pk, vk, err := plonk.Setup(ccs, &loaded.Canonical, &loaded.Lagrange)
			if err != nil {
				t.Fatalf("plonk.Setup: %v", err)
			}
			wFull, err := frontend.NewWitness(&ptauTinyCircuit{X: 3, Y: 35}, ecc.BN254.ScalarField())
			if err != nil {
				t.Fatalf("witness: %v", err)
			}
			wPub, err := wFull.Public()
			if err != nil {
				t.Fatalf("public witness: %v", err)
			}
			prf, err := plonk.Prove(ccs, pk, wFull)
			if err != nil {
				t.Fatalf("plonk.Prove: %v", err)
			}
			if err := plonk.Verify(prf, vk, wPub); err != nil {
				t.Fatalf("plonk.Verify: %v", err)
			}
		})
	}
}

func TestImportPTauToPhase1CommonsAndGroth16Phase2(t *testing.T) {
	dir := t.TempDir()
	ptauPath, ptauSHA := buildSyntheticPTauFile(t, dir, 4, true, nil)

	commons, info, err := ImportPTauToPhase1Commons(ptauPath, ptauSHA, 3)
	if err != nil {
		t.Fatalf("ImportPTauToPhase1Commons: %v", err)
	}
	if info.Power != 4 || len(commons.G1.AlphaTau) != 8 || len(commons.G1.Tau) != 15 || len(commons.G2.Tau) != 8 {
		t.Fatalf("unexpected commons sizes: G1.Tau=%d G1.AlphaTau=%d G2.Tau=%d", len(commons.G1.Tau), len(commons.G1.AlphaTau), len(commons.G2.Tau))
	}

	ccs, err := frontend.Compile(ecc.BN254.ScalarField(), r1cs.NewBuilder, &ptauTinyCircuit{})
	if err != nil {
		t.Fatalf("compile r1cs: %v", err)
	}
	r1 := ccs.(*csbn254.R1CS)
	var p2 mpcsetup.Phase2
	evals := p2.Initialize(r1, commons)

	var prevBuf bytes.Buffer
	if _, err := p2.WriteTo(&prevBuf); err != nil {
		t.Fatalf("encode p2: %v", err)
	}
	var prev mpcsetup.Phase2
	_, _ = prev.ReadFrom(bytes.NewReader(prevBuf.Bytes()))
	p2.Contribute()
	if err := prev.Verify(&p2); err != nil {
		t.Fatalf("Phase2.Verify: %v", err)
	}
	pk, vk := p2.Seal(commons, &evals, []byte("test-public-beacon"))

	wFull, err := frontend.NewWitness(&ptauTinyCircuit{X: 3, Y: 35}, ecc.BN254.ScalarField())
	if err != nil {
		t.Fatalf("witness: %v", err)
	}
	wPub, _ := wFull.Public()
	prf, err := groth16.Prove(ccs, pk, wFull)
	if err != nil {
		t.Fatalf("groth16.Prove: %v", err)
	}
	if err := groth16.Verify(prf, vk, wPub); err != nil {
		t.Fatalf("groth16.Verify: %v", err)
	}
}

func TestImportPTauFailClosed(t *testing.T) {
	t.Run("checksum_mismatch", func(t *testing.T) {
		dir := t.TempDir()
		p, _ := buildSyntheticPTauFile(t, dir, 3, true, nil)
		_, _, err := ImportPTauToKZGSRS(p, "0000000000000000000000000000000000000000000000000000000000000000", 0)
		if !errors.Is(err, ErrPTauChecksumMismatch) {
			t.Fatalf("expected ErrPTauChecksumMismatch, got %v", err)
		}
	})

	t.Run("tampered_tauG1_progression", func(t *testing.T) {
		dir := t.TempDir()
		p, sha := buildSyntheticPTauFile(t, dir, 3, true, func(tauG1 []bn254.G1Affine, _ []bn254.G1Affine) {
			// Swap valid curve points so curve/subgroup checks pass, but bilinear power relation breaks.
			tauG1[2], tauG1[3] = tauG1[3], tauG1[2]
		})
		_, _, err := ImportPTauToKZGSRS(p, sha, 0)
		if !errors.Is(err, ErrInvalidPTau) {
			t.Fatalf("expected ErrInvalidPTau for tampered tauG1, got %v", err)
		}
	})

	t.Run("tampered_alphaTauG1_progression", func(t *testing.T) {
		dir := t.TempDir()
		p, sha := buildSyntheticPTauFile(t, dir, 3, true, func(_ []bn254.G1Affine, alphaTauG1 []bn254.G1Affine) {
			alphaTauG1[1], alphaTauG1[2] = alphaTauG1[2], alphaTauG1[1]
		})
		_, _, err := ImportPTauToPhase1Commons(p, sha, 3)
		if !errors.Is(err, ErrInvalidPTau) {
			t.Fatalf("expected ErrInvalidPTau for tampered alphaTauG1, got %v", err)
		}
	})

	t.Run("off_curve_point", func(t *testing.T) {
		dir := t.TempDir()
		p, sha := buildSyntheticPTauFile(t, dir, 3, true, func(tauG1 []bn254.G1Affine, _ []bn254.G1Affine) {
			tauG1[1].Y.SetUint64(999999) // breaks y^2 = x^3 + 3
		})
		_, _, err := ImportPTauToKZGSRS(p, sha, 0)
		if !errors.Is(err, ErrInvalidPTau) {
			t.Fatalf("expected ErrInvalidPTau for off-curve point, got %v", err)
		}
	})
}

func TestWriteKZGSRSFileRejectsNil(t *testing.T) {
	if _, _, err := WriteKZGSRSFile(filepath.Join(t.TempDir(), "x.srs"), &kzg.SRS{}); err == nil {
		t.Fatal("expected error writing empty SRS")
	}
}
