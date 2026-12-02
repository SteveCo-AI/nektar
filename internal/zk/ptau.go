package zk

import (
	"bufio"
	"bytes"
	"crypto/rand"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"math/big"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"

	"github.com/consensys/gnark-crypto/ecc"
	bn254 "github.com/consensys/gnark-crypto/ecc/bn254"
	"github.com/consensys/gnark-crypto/ecc/bn254/fp"
	"github.com/consensys/gnark-crypto/ecc/bn254/fr"
	"github.com/consensys/gnark-crypto/ecc/bn254/kzg"
	"github.com/consensys/gnark/backend/groth16/bn254/mpcsetup"
)

const (
	ptauMagic             = "ptau"
	ptauSupportedVersion  = 1
	ptauMaxSections       = 64
	ptauMaxPower          = 28
	ptauDefaultMaxAutoPow = 20

	ptauSecHeader     = 1
	ptauSecTauG1      = 2
	ptauSecTauG2      = 3
	ptauSecAlphaTauG1 = 4
	ptauSecBetaTauG1  = 5
	ptauSecBetaG2     = 6

	ptauFpBytes = 32
	ptauG1Bytes = 64
	ptauG2Bytes = 128
)

var (
	// ErrInvalidPTau signals malformed, truncated, or cryptographically inconsistent .ptau data.
	ErrInvalidPTau = errors.New("zk: invalid ptau file")
	// ErrPTauChecksumMismatch signals a .ptau file whose SHA-256 failed the pinned digest.
	ErrPTauChecksumMismatch = errors.New("zk: ptau SHA-256 checksum mismatch")
)

// PTauInfo summarizes the verified header and provenance of an iden3/snarkjs/Hermez BN254 .ptau file.
type PTauInfo struct {
	Power         uint32 `json:"power"`
	CeremonyPower uint32 `json:"ceremonyPower,omitempty"`
	DomainSize    uint64 `json:"domainSize"`
	SHA256Hex     string `json:"sha256"`
	Montgomery    bool   `json:"montgomery"`
	TauG1Count    uint64 `json:"tauG1Count"`
	TauG2Count    uint64 `json:"tauG2Count"`
}

type ptauSection struct {
	offset int64
	size   uint64
}

type ptauLayout struct {
	info     PTauInfo
	sections map[uint32]ptauSection
}

// ReadPTauInfo verifies the .ptau file checksum (when expectedSHA256 is non-empty), parses its
// binary sections, validates the BN254 base field prime, and detects canonical vs Montgomery Fp layout.
func ReadPTauInfo(path, expectedSHA256 string) (*PTauInfo, error) {
	f, layout, err := openAndIndexPTau(path, expectedSHA256)
	if err != nil {
		return nil, err
	}
	_ = f.Close()
	info := layout.info
	return &info, nil
}

// ImportPTauToKZGSRS parses an audited iden3/Hermez BN254 .ptau file into a canonical gnark KZG SRS
// suitable for Gear 1 PLONK circuits, verifying subgroup membership and randomized bilinear pairing
// consistency across every imported G1 power.
//
// If targetPower is 0, the file's power is used when <= 20; larger files require an explicit targetPower
// (e.g. 17 or 18) to avoid excessive memory allocation.
func ImportPTauToKZGSRS(path, expectedSHA256 string, targetPower uint32) (*kzg.SRS, *PTauInfo, error) {
	f, layout, err := openAndIndexPTau(path, expectedSHA256)
	if err != nil {
		return nil, nil, err
	}
	defer f.Close()

	pow, err := resolveTargetPower(layout.info.Power, targetPower)
	if err != nil {
		return nil, nil, err
	}
	domainSize := uint64(1) << pow
	// PLONK requires domainSize + 3 G1 canonical powers; a .ptau of power p contains 2^(p+1)-1 G1 powers.
	wantG1 := domainSize + 3
	if wantG1 > layout.info.TauG1Count {
		wantG1 = layout.info.TauG1Count
	}
	if wantG1 < 2 {
		return nil, nil, fmt.Errorf("%w: need at least 2 tauG1 points", ErrInvalidPTau)
	}

	tauG1, err := readPTauG1Slice(f, layout.sections[ptauSecTauG1], wantG1, layout.info.Montgomery)
	if err != nil {
		return nil, nil, fmt.Errorf("zk: read tauG1: %w", err)
	}
	tauG2, err := readPTauG2Slice(f, layout.sections[ptauSecTauG2], 2, layout.info.Montgomery)
	if err != nil {
		return nil, nil, fmt.Errorf("zk: read tauG2: %w", err)
	}

	if err := validateG1Points(tauG1); err != nil {
		return nil, nil, fmt.Errorf("zk: validate tauG1: %w", err)
	}
	if err := validateG2Points(tauG2); err != nil {
		return nil, nil, fmt.Errorf("zk: validate tauG2: %w", err)
	}
	if err := verifyTauGenerators(tauG1[0], tauG2[0]); err != nil {
		return nil, nil, err
	}
	if err := verifyKZGConsistency(tauG1, tauG2[0], tauG2[1]); err != nil {
		return nil, nil, err
	}

	srs := &kzg.SRS{
		Pk: kzg.ProvingKey{G1: tauG1},
		Vk: kzg.VerifyingKey{
			G1: tauG1[0],
			G2: [2]bn254.G2Affine{tauG2[0], tauG2[1]},
		},
	}
	srs.Vk.Lines[0] = bn254.PrecomputeLines(srs.Vk.G2[0])
	srs.Vk.Lines[1] = bn254.PrecomputeLines(srs.Vk.G2[1])

	info := layout.info
	return srs, &info, nil
}

// ImportPTauToPhase1Commons parses an audited iden3/Hermez BN254 .ptau file into a gnark Groth16
// Phase-1 SrsCommons of domain size 2^targetPower, verifying subgroup membership and randomized
// bilinear pairing consistency across all tauG1, tauG2, alphaTauG1, betaTauG1, and betaG2 elements.
func ImportPTauToPhase1Commons(path, expectedSHA256 string, targetPower uint32) (*mpcsetup.SrsCommons, *PTauInfo, error) {
	f, layout, err := openAndIndexPTau(path, expectedSHA256)
	if err != nil {
		return nil, nil, err
	}
	defer f.Close()

	pow, err := resolveTargetPower(layout.info.Power, targetPower)
	if err != nil {
		return nil, nil, err
	}
	n := uint64(1) << pow
	wantTauG1 := 2*n - 1
	if wantTauG1 > layout.info.TauG1Count || n > layout.info.TauG2Count {
		return nil, nil, fmt.Errorf("%w: target power %d exceeds ptau power %d", ErrInvalidPTau, pow, layout.info.Power)
	}
	for _, secID := range []uint32{ptauSecAlphaTauG1, ptauSecBetaTauG1, ptauSecBetaG2} {
		if _, ok := layout.sections[secID]; !ok {
			return nil, nil, fmt.Errorf("%w: missing required section %d for Groth16 Phase-1", ErrInvalidPTau, secID)
		}
	}

	tauG1, err := readPTauG1Slice(f, layout.sections[ptauSecTauG1], wantTauG1, layout.info.Montgomery)
	if err != nil {
		return nil, nil, fmt.Errorf("zk: read tauG1: %w", err)
	}
	tauG2, err := readPTauG2Slice(f, layout.sections[ptauSecTauG2], n, layout.info.Montgomery)
	if err != nil {
		return nil, nil, fmt.Errorf("zk: read tauG2: %w", err)
	}
	alphaTauG1, err := readPTauG1Slice(f, layout.sections[ptauSecAlphaTauG1], n, layout.info.Montgomery)
	if err != nil {
		return nil, nil, fmt.Errorf("zk: read alphaTauG1: %w", err)
	}
	betaTauG1, err := readPTauG1Slice(f, layout.sections[ptauSecBetaTauG1], n, layout.info.Montgomery)
	if err != nil {
		return nil, nil, fmt.Errorf("zk: read betaTauG1: %w", err)
	}
	betaG2Slice, err := readPTauG2Slice(f, layout.sections[ptauSecBetaG2], 1, layout.info.Montgomery)
	if err != nil {
		return nil, nil, fmt.Errorf("zk: read betaG2: %w", err)
	}
	betaG2 := betaG2Slice[0]

	if err := validateG1Points(tauG1); err != nil {
		return nil, nil, fmt.Errorf("zk: validate tauG1: %w", err)
	}
	if err := validateG2Points(tauG2); err != nil {
		return nil, nil, fmt.Errorf("zk: validate tauG2: %w", err)
	}
	if err := validateG1Points(alphaTauG1); err != nil {
		return nil, nil, fmt.Errorf("zk: validate alphaTauG1: %w", err)
	}
	if err := validateG1Points(betaTauG1); err != nil {
		return nil, nil, fmt.Errorf("zk: validate betaTauG1: %w", err)
	}
	if err := validateG2Points([]bn254.G2Affine{betaG2}); err != nil {
		return nil, nil, fmt.Errorf("zk: validate betaG2: %w", err)
	}
	if err := verifyTauGenerators(tauG1[0], tauG2[0]); err != nil {
		return nil, nil, err
	}
	if err := verifyPhase1Consistency(tauG1, tauG2, alphaTauG1, betaTauG1, betaG2); err != nil {
		return nil, nil, err
	}

	commons := &mpcsetup.SrsCommons{}
	commons.G1.Tau = tauG1
	commons.G1.AlphaTau = alphaTauG1
	commons.G1.BetaTau = betaTauG1
	commons.G2.Tau = tauG2
	commons.G2.Beta = betaG2

	info := layout.info
	return commons, &info, nil
}

// WriteKZGSRSFile atomically writes srs in gnark binary format to dstPath and returns its SHA-256 hex digest and byte length.
func WriteKZGSRSFile(dstPath string, srs *kzg.SRS) (string, int64, error) {
	if srs == nil || len(srs.Pk.G1) < 2 {
		return "", 0, errors.New("zk: cannot write empty KZG SRS")
	}
	if err := os.MkdirAll(filepath.Dir(dstPath), 0o750); err != nil {
		return "", 0, fmt.Errorf("zk: create SRS directory: %w", err)
	}
	tmpPath := dstPath + ".tmp"
	f, err := os.OpenFile(tmpPath, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o600)
	if err != nil {
		return "", 0, fmt.Errorf("zk: create temp SRS file: %w", err)
	}
	h := sha256.New()
	bw := bufio.NewWriterSize(io.MultiWriter(f, h), 1<<20)
	n, wErr := srs.WriteTo(bw)
	if wErr == nil {
		wErr = bw.Flush()
	}
	cErr := f.Close()
	if wErr != nil {
		_ = os.Remove(tmpPath)
		return "", 0, fmt.Errorf("zk: encode KZG SRS: %w", wErr)
	}
	if cErr != nil {
		_ = os.Remove(tmpPath)
		return "", 0, fmt.Errorf("zk: close temp SRS file: %w", cErr)
	}
	if err := os.Rename(tmpPath, dstPath); err != nil {
		_ = os.Remove(tmpPath)
		return "", 0, fmt.Errorf("zk: commit SRS file %s: %w", dstPath, err)
	}
	return hex.EncodeToString(h.Sum(nil)), n, nil
}

func resolveTargetPower(filePower, targetPower uint32) (uint32, error) {
	if targetPower == 0 {
		if filePower > ptauDefaultMaxAutoPow {
			return 0, fmt.Errorf("zk: ptau power %d exceeds automatic cap %d; pass explicit -power (e.g. 17 or 18)", filePower, ptauDefaultMaxAutoPow)
		}
		return filePower, nil
	}
	if targetPower > filePower {
		return 0, fmt.Errorf("%w: requested power %d exceeds ptau file power %d", ErrInvalidPTau, targetPower, filePower)
	}
	if targetPower > ptauMaxPower {
		return 0, fmt.Errorf("%w: requested power %d exceeds max %d", ErrInvalidPTau, targetPower, ptauMaxPower)
	}
	return targetPower, nil
}

func openAndIndexPTau(path, expectedSHA256 string) (*os.File, *ptauLayout, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, nil, fmt.Errorf("zk: open ptau %s: %w", path, err)
	}
	closeOnErr := true
	defer func() {
		if closeOnErr {
			_ = f.Close()
		}
	}()

	h := sha256.New()
	if _, err := io.CopyBuffer(h, f, make([]byte, 1<<20)); err != nil {
		return nil, nil, fmt.Errorf("zk: hash ptau %s: %w", path, err)
	}
	gotHash := hex.EncodeToString(h.Sum(nil))
	wantHash := strings.ToLower(strings.TrimSpace(expectedSHA256))
	if wantHash != "" && !strings.EqualFold(gotHash, wantHash) {
		return nil, nil, fmt.Errorf("%w: got %s want %s", ErrPTauChecksumMismatch, gotHash, wantHash)
	}
	st, err := f.Stat()
	if err != nil {
		return nil, nil, fmt.Errorf("zk: stat ptau %s: %w", path, err)
	}
	fileSize := st.Size()
	if _, err := f.Seek(0, io.SeekStart); err != nil {
		return nil, nil, fmt.Errorf("zk: seek ptau %s: %w", path, err)
	}

	var hdr [12]byte
	if _, err := io.ReadFull(f, hdr[:]); err != nil {
		return nil, nil, fmt.Errorf("%w: read header: %w", ErrInvalidPTau, err)
	}
	if string(hdr[0:4]) != ptauMagic {
		return nil, nil, fmt.Errorf("%w: bad magic %q (want %q)", ErrInvalidPTau, string(hdr[0:4]), ptauMagic)
	}
	ver := binary.LittleEndian.Uint32(hdr[4:8])
	if ver != ptauSupportedVersion {
		return nil, nil, fmt.Errorf("%w: unsupported version %d (want %d)", ErrInvalidPTau, ver, ptauSupportedVersion)
	}
	nSec := binary.LittleEndian.Uint32(hdr[8:12])
	if nSec < 3 || nSec > ptauMaxSections {
		return nil, nil, fmt.Errorf("%w: invalid section count %d", ErrInvalidPTau, nSec)
	}

	sections := make(map[uint32]ptauSection, nSec)
	pos := int64(12)
	for i := uint32(0); i < nSec; i++ {
		var sh [12]byte
		if _, err := io.ReadFull(f, sh[:]); err != nil {
			return nil, nil, fmt.Errorf("%w: read section %d header: %w", ErrInvalidPTau, i, err)
		}
		secID := binary.LittleEndian.Uint32(sh[0:4])
		secSize := binary.LittleEndian.Uint64(sh[4:12])
		pos += 12
		if secSize > uint64(fileSize-pos) {
			return nil, nil, fmt.Errorf("%w: section %d size %d exceeds file bounds", ErrInvalidPTau, secID, secSize)
		}
		if _, exists := sections[secID]; !exists {
			sections[secID] = ptauSection{offset: pos, size: secSize}
		}
		pos += int64(secSize)
		if _, err := f.Seek(pos, io.SeekStart); err != nil {
			return nil, nil, fmt.Errorf("%w: seek past section %d: %w", ErrInvalidPTau, secID, err)
		}
	}

	secHdr, ok := sections[ptauSecHeader]
	if !ok || secHdr.size < 40 || secHdr.size > 128 {
		return nil, nil, fmt.Errorf("%w: missing or malformed header section", ErrInvalidPTau)
	}
	hdrBody := make([]byte, secHdr.size)
	if _, err := f.ReadAt(hdrBody, secHdr.offset); err != nil {
		return nil, nil, fmt.Errorf("%w: read header section: %w", ErrInvalidPTau, err)
	}
	n8 := binary.LittleEndian.Uint32(hdrBody[0:4])
	if n8 != ptauFpBytes {
		return nil, nil, fmt.Errorf("%w: unsupported field byte width %d (want %d for BN254)", ErrInvalidPTau, n8, ptauFpBytes)
	}
	primeBE := reverse32(hdrBody[4:36])
	prime := new(big.Int).SetBytes(primeBE[:])
	if prime.Cmp(fp.Modulus()) != 0 {
		return nil, nil, fmt.Errorf("%w: prime does not match BN254 Fp modulus", ErrInvalidPTau)
	}
	power := binary.LittleEndian.Uint32(hdrBody[36:40])
	if power < 1 || power > ptauMaxPower {
		return nil, nil, fmt.Errorf("%w: unsupported power %d", ErrInvalidPTau, power)
	}
	var ceremonyPower uint32
	if len(hdrBody) >= 44 {
		ceremonyPower = binary.LittleEndian.Uint32(hdrBody[40:44])
	}

	dom := uint64(1) << power
	tauG1Count := 2*dom - 1
	tauG2Count := dom
	secG1, okG1 := sections[ptauSecTauG1]
	secG2, okG2 := sections[ptauSecTauG2]
	if !okG1 || secG1.size < tauG1Count*ptauG1Bytes {
		return nil, nil, fmt.Errorf("%w: tauG1 section missing or truncated (got %d bytes, need >= %d)", ErrInvalidPTau, secG1.size, tauG1Count*ptauG1Bytes)
	}
	if !okG2 || secG2.size < tauG2Count*ptauG2Bytes {
		return nil, nil, fmt.Errorf("%w: tauG2 section missing or truncated (got %d bytes, need >= %d)", ErrInvalidPTau, secG2.size, tauG2Count*ptauG2Bytes)
	}

	// Auto-detect Montgomery vs canonical LE encoding strictly against the BN254 G1 generator.
	var firstG1 [ptauG1Bytes]byte
	if _, err := f.ReadAt(firstG1[:], secG1.offset); err != nil {
		return nil, nil, fmt.Errorf("%w: read tauG1[0]: %w", ErrInvalidPTau, err)
	}
	_, _, g1Gen, g2Gen := bn254.Generators()
	mont := false
	if pMont, errM := decodeG1Point(firstG1[:], true); errM == nil && pMont.Equal(&g1Gen) {
		mont = true
	} else if pCanon, errC := decodeG1Point(firstG1[:], false); errC == nil && pCanon.Equal(&g1Gen) {
		mont = false
	} else {
		return nil, nil, fmt.Errorf("%w: tauG1[0] is not BN254 G1 generator in Montgomery or canonical LE format", ErrInvalidPTau)
	}

	// Confirm tauG2[0] matches BN254 G2 generator under the same Fp representation and Fp2 (A0, A1) limb order.
	var firstG2 [ptauG2Bytes]byte
	if _, err := f.ReadAt(firstG2[:], secG2.offset); err != nil {
		return nil, nil, fmt.Errorf("%w: read tauG2[0]: %w", ErrInvalidPTau, err)
	}
	pG2, err := decodeG2Point(firstG2[:], mont)
	if err != nil || !pG2.Equal(&g2Gen) {
		return nil, nil, fmt.Errorf("%w: tauG2[0] is not BN254 G2 generator", ErrInvalidPTau)
	}

	closeOnErr = false
	return f, &ptauLayout{
		info: PTauInfo{
			Power:         power,
			CeremonyPower: ceremonyPower,
			DomainSize:    dom,
			SHA256Hex:     gotHash,
			Montgomery:    mont,
			TauG1Count:    tauG1Count,
			TauG2Count:    tauG2Count,
		},
		sections: sections,
	}, nil
}

func readPTauG1Slice(f *os.File, sec ptauSection, count uint64, montgomery bool) ([]bn254.G1Affine, error) {
	needBytes := count * ptauG1Bytes
	if sec.size < needBytes {
		return nil, fmt.Errorf("%w: section truncated (%d < %d bytes)", ErrInvalidPTau, sec.size, needBytes)
	}
	out := make([]bn254.G1Affine, count)
	const chunkPts = 4096
	buf := make([]byte, chunkPts*ptauG1Bytes)
	var done uint64
	for done < count {
		batch := uint64(chunkPts)
		if count-done < batch {
			batch = count - done
		}
		slice := buf[:batch*ptauG1Bytes]
		if _, err := f.ReadAt(slice, sec.offset+int64(done*ptauG1Bytes)); err != nil {
			return nil, fmt.Errorf("%w: read G1 at index %d: %w", ErrInvalidPTau, done, err)
		}
		for i := uint64(0); i < batch; i++ {
			p, err := decodeG1Point(slice[i*ptauG1Bytes:(i+1)*ptauG1Bytes], montgomery)
			if err != nil {
				return nil, fmt.Errorf("index %d: %w", done+i, err)
			}
			out[done+i] = p
		}
		done += batch
	}
	return out, nil
}

func readPTauG2Slice(f *os.File, sec ptauSection, count uint64, montgomery bool) ([]bn254.G2Affine, error) {
	needBytes := count * ptauG2Bytes
	if sec.size < needBytes {
		return nil, fmt.Errorf("%w: section truncated (%d < %d bytes)", ErrInvalidPTau, sec.size, needBytes)
	}
	out := make([]bn254.G2Affine, count)
	const chunkPts = 2048
	buf := make([]byte, chunkPts*ptauG2Bytes)
	var done uint64
	for done < count {
		batch := uint64(chunkPts)
		if count-done < batch {
			batch = count - done
		}
		slice := buf[:batch*ptauG2Bytes]
		if _, err := f.ReadAt(slice, sec.offset+int64(done*ptauG2Bytes)); err != nil {
			return nil, fmt.Errorf("%w: read G2 at index %d: %w", ErrInvalidPTau, done, err)
		}
		for i := uint64(0); i < batch; i++ {
			p, err := decodeG2Point(slice[i*ptauG2Bytes:(i+1)*ptauG2Bytes], montgomery)
			if err != nil {
				return nil, fmt.Errorf("index %d: %w", done+i, err)
			}
			out[done+i] = p
		}
		done += batch
	}
	return out, nil
}

// BN254 Fp modulus q in little-endian uint64 limbs for fast canonical < q validation.
var fpModulusLimbs = [4]uint64{
	0x3c208c16d87cfd47,
	0x97816a916871ca8d,
	0xb85045b68181585d,
	0x30644e72e131a029,
}

func limbsLessThanQ(l [4]uint64) bool {
	for i := 3; i >= 0; i-- {
		if l[i] < fpModulusLimbs[i] {
			return true
		}
		if l[i] > fpModulusLimbs[i] {
			return false
		}
	}
	return false
}

func decodeFpLE(b []byte, montgomery bool) (fp.Element, error) {
	var e fp.Element
	if len(b) != ptauFpBytes {
		return e, fmt.Errorf("%w: fp length %d", ErrInvalidPTau, len(b))
	}
	limbs := [4]uint64{
		binary.LittleEndian.Uint64(b[0:8]),
		binary.LittleEndian.Uint64(b[8:16]),
		binary.LittleEndian.Uint64(b[16:24]),
		binary.LittleEndian.Uint64(b[24:32]),
	}
	if !limbsLessThanQ(limbs) {
		return e, fmt.Errorf("%w: non-canonical Fp element >= q", ErrInvalidPTau)
	}
	if montgomery {
		e = fp.Element(limbs)
		return e, nil
	}
	be := reverse32(b)
	if err := e.SetBytesCanonical(be[:]); err != nil {
		return e, fmt.Errorf("%w: canonical Fp decode: %w", ErrInvalidPTau, err)
	}
	return e, nil
}

func decodeG1Point(b []byte, montgomery bool) (bn254.G1Affine, error) {
	var p bn254.G1Affine
	x, err := decodeFpLE(b[0:32], montgomery)
	if err != nil {
		return p, err
	}
	y, err := decodeFpLE(b[32:64], montgomery)
	if err != nil {
		return p, err
	}
	p.X = x
	p.Y = y
	return p, nil
}

func decodeG2Point(b []byte, montgomery bool) (bn254.G2Affine, error) {
	var p bn254.G2Affine
	x0, err := decodeFpLE(b[0:32], montgomery)
	if err != nil {
		return p, err
	}
	x1, err := decodeFpLE(b[32:64], montgomery)
	if err != nil {
		return p, err
	}
	y0, err := decodeFpLE(b[64:96], montgomery)
	if err != nil {
		return p, err
	}
	y1, err := decodeFpLE(b[96:128], montgomery)
	if err != nil {
		return p, err
	}
	p.X.A0 = x0
	p.X.A1 = x1
	p.Y.A0 = y0
	p.Y.A1 = y1
	return p, nil
}

func reverse32(b []byte) [32]byte {
	var out [32]byte
	for i := range 32 {
		out[i] = b[31-i]
	}
	return out
}

func validateG1Points(pts []bn254.G1Affine) error {
	return parallelCheck(len(pts), func(i int) error {
		if pts[i].IsInfinity() {
			return fmt.Errorf("%w: G1 point %d is infinity", ErrInvalidPTau, i)
		}
		if !pts[i].IsOnCurve() || !pts[i].IsInSubGroup() {
			return fmt.Errorf("%w: G1 point %d not in BN254 G1 subgroup", ErrInvalidPTau, i)
		}
		return nil
	})
}

func validateG2Points(pts []bn254.G2Affine) error {
	return parallelCheck(len(pts), func(i int) error {
		if pts[i].IsInfinity() {
			return fmt.Errorf("%w: G2 point %d is infinity", ErrInvalidPTau, i)
		}
		if !pts[i].IsOnCurve() || !pts[i].IsInSubGroup() {
			return fmt.Errorf("%w: G2 point %d not in BN254 G2 subgroup", ErrInvalidPTau, i)
		}
		return nil
	})
}

func parallelCheck(n int, fn func(i int) error) error {
	if n == 0 {
		return nil
	}
	workers := runtime.GOMAXPROCS(0)
	if workers < 1 {
		workers = 1
	}
	if n < 256 || workers == 1 {
		for i := range n {
			if err := fn(i); err != nil {
				return err
			}
		}
		return nil
	}
	if workers > n {
		workers = n
	}
	chunk := (n + workers - 1) / workers
	var (
		wg       sync.WaitGroup
		firstErr error
		errOnce  sync.Once
	)
	for w := range workers {
		start := w * chunk
		if start >= n {
			break
		}
		end := start + chunk
		if end > n {
			end = n
		}
		wg.Add(1)
		go func(s, e int) {
			defer wg.Done()
			for i := s; i < e; i++ {
				if err := fn(i); err != nil {
					errOnce.Do(func() { firstErr = err })
					return
				}
			}
		}(start, end)
	}
	wg.Wait()
	return firstErr
}

func verifyTauGenerators(p1 bn254.G1Affine, p2 bn254.G2Affine) error {
	_, _, wantG1, wantG2 := bn254.Generators()
	if !p1.Equal(&wantG1) {
		return fmt.Errorf("%w: tauG1[0] != BN254 G1 generator", ErrInvalidPTau)
	}
	if !p2.Equal(&wantG2) {
		return fmt.Errorf("%w: tauG2[0] != BN254 G2 generator", ErrInvalidPTau)
	}
	return nil
}

func randomNonZeroFr() (fr.Element, error) {
	var r fr.Element
	for range 16 {
		var buf [32]byte
		if _, err := rand.Read(buf[:]); err != nil {
			return r, fmt.Errorf("zk: sample pairing challenge: %w", err)
		}
		r.SetBytes(buf[:])
		if !r.IsZero() && !r.IsOne() {
			return r, nil
		}
	}
	return r, errors.New("zk: failed to sample non-trivial pairing challenge")
}

func randomPowersFr(n int) ([]fr.Element, error) {
	if n <= 0 {
		return nil, nil
	}
	r, err := randomNonZeroFr()
	if err != nil {
		return nil, err
	}
	out := make([]fr.Element, n)
	out[0].SetOne()
	for i := 1; i < n; i++ {
		out[i].Mul(&out[i-1], &r)
	}
	return out, nil
}

func verifyG1Progression(pts []bn254.G1Affine, g2Gen, tauG2 bn254.G2Affine, label string) error {
	if len(pts) < 2 {
		return nil
	}
	m := len(pts) - 1
	scalars, err := randomPowersFr(m)
	if err != nil {
		return err
	}
	var lhs, rhs, negLhs bn254.G1Affine
	if _, err := lhs.MultiExp(pts[:m], scalars, ecc.MultiExpConfig{}); err != nil {
		return fmt.Errorf("zk: %s lhs multiexp: %w", label, err)
	}
	if _, err := rhs.MultiExp(pts[1:], scalars, ecc.MultiExpConfig{}); err != nil {
		return fmt.Errorf("zk: %s rhs multiexp: %w", label, err)
	}
	negLhs.Neg(&lhs)
	ok, err := bn254.PairingCheck([]bn254.G1Affine{rhs, negLhs}, []bn254.G2Affine{g2Gen, tauG2})
	if err != nil {
		return fmt.Errorf("zk: %s pairing check: %w", label, err)
	}
	if !ok {
		return fmt.Errorf("%w: %s bilinear power consistency check failed", ErrInvalidPTau, label)
	}
	return nil
}

func verifyG2Progression(pts []bn254.G2Affine, g1Gen, tauG1 bn254.G1Affine, label string) error {
	if len(pts) < 2 {
		return nil
	}
	m := len(pts) - 1
	scalars, err := randomPowersFr(m)
	if err != nil {
		return err
	}
	var lhs, rhs bn254.G2Affine
	if _, err := lhs.MultiExp(pts[:m], scalars, ecc.MultiExpConfig{}); err != nil {
		return fmt.Errorf("zk: %s lhs multiexp: %w", label, err)
	}
	if _, err := rhs.MultiExp(pts[1:], scalars, ecc.MultiExpConfig{}); err != nil {
		return fmt.Errorf("zk: %s rhs multiexp: %w", label, err)
	}
	var negTauG1 bn254.G1Affine
	negTauG1.Neg(&tauG1)
	ok, err := bn254.PairingCheck([]bn254.G1Affine{g1Gen, negTauG1}, []bn254.G2Affine{rhs, lhs})
	if err != nil {
		return fmt.Errorf("zk: %s pairing check: %w", label, err)
	}
	if !ok {
		return fmt.Errorf("%w: %s bilinear power consistency check failed", ErrInvalidPTau, label)
	}
	return nil
}

func verifyKZGConsistency(tauG1 []bn254.G1Affine, g2Gen, tauG2 bn254.G2Affine) error {
	// 1. Direct tau consistency between G1 and G2: e([tau]_1, G2) == e(G1, [tau]_2).
	var negG1 bn254.G1Affine
	negG1.Neg(&tauG1[0])
	ok, err := bn254.PairingCheck([]bn254.G1Affine{tauG1[1], negG1}, []bn254.G2Affine{g2Gen, tauG2})
	if err != nil {
		return fmt.Errorf("zk: tau G1/G2 pairing check: %w", err)
	}
	if !ok {
		return fmt.Errorf("%w: tauG1[1] and tauG2[1] pairing mismatch", ErrInvalidPTau)
	}
	// 2. Batched progression check across every imported tauG1 power.
	return verifyG1Progression(tauG1, g2Gen, tauG2, "tauG1")
}

func verifyPhase1Consistency(tauG1 []bn254.G1Affine, tauG2 []bn254.G2Affine, alphaTauG1, betaTauG1 []bn254.G1Affine, betaG2 bn254.G2Affine) error {
	if err := verifyKZGConsistency(tauG1, tauG2[0], tauG2[1]); err != nil {
		return err
	}
	if err := verifyG2Progression(tauG2, tauG1[0], tauG1[1], "tauG2"); err != nil {
		return err
	}
	if err := verifyG1Progression(alphaTauG1, tauG2[0], tauG2[1], "alphaTauG1"); err != nil {
		return err
	}
	if err := verifyG1Progression(betaTauG1, tauG2[0], tauG2[1], "betaTauG1"); err != nil {
		return err
	}
	// Verify beta consistency between G1 and G2: e([beta]_1, G2) == e(G1, [beta]_2).
	var negG1 bn254.G1Affine
	negG1.Neg(&tauG1[0])
	ok, err := bn254.PairingCheck([]bn254.G1Affine{betaTauG1[0], negG1}, []bn254.G2Affine{tauG2[0], betaG2})
	if err != nil {
		return fmt.Errorf("zk: beta G1/G2 pairing check: %w", err)
	}
	if !ok {
		return fmt.Errorf("%w: betaTauG1[0] and betaG2 pairing mismatch", ErrInvalidPTau)
	}
	return nil
}

// ComputeSRSFileSHA256 returns the SHA-256 hex digest of an SRS file on disk.
func ComputeSRSFileSHA256(path string) (string, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer f.Close()
	h := sha256.New()
	if _, err := io.CopyBuffer(h, f, make([]byte, 1<<20)); err != nil {
		return "", err
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

// EncodeKZGSRSToBytes serializes srs using gnark's canonical WriterTo encoding.
func EncodeKZGSRSToBytes(srs *kzg.SRS) ([]byte, error) {
	var buf bytes.Buffer
	if _, err := srs.WriteTo(&buf); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}
