package vector

import (
	"encoding/binary"
	"errors"
	"fmt"
	"math"
)

const (
	// quantHeaderBytes is the fixed binary prefix for an int8-quantized unit vector:
	// [0:4] magic "VQ\x01\x00", [4:6] uint16 LE dims, [6:10] float32 LE scale.
	quantHeaderBytes = 10
	maxVectorDims    = 8192
)

var (
	quantMagic       = [4]byte{'V', 'Q', 1, 0}
	errInvalidVector = errors.New("vector: invalid or empty vector")
	errInvalidBlob   = errors.New("vector: invalid quantized vector blob")
)

// NormalizeL2 returns a unit-length copy of v. If v has zero or non-finite norm, returns nil.
func NormalizeL2(v []float32) []float32 {
	if len(v) == 0 || len(v) > maxVectorDims {
		return nil
	}
	var sum float64
	for _, x := range v {
		if math.IsNaN(float64(x)) || math.IsInf(float64(x), 0) {
			return nil
		}
		sum += float64(x) * float64(x)
	}
	if sum <= 0 {
		return nil
	}
	inv := float32(1.0 / math.Sqrt(sum))
	out := make([]float32, len(v))
	for i, x := range v {
		out[i] = x * inv
	}
	return out
}

// QuantizeInt8 L2-normalizes v and encodes it into a compact 10+D byte blob
// using symmetric per-vector scalar int8 quantization (~4x smaller than float32).
func QuantizeInt8(v []float32) ([]byte, error) {
	unit := NormalizeL2(v)
	if len(unit) == 0 {
		return nil, errInvalidVector
	}
	var maxAbs float32
	for _, x := range unit {
		if ax := float32(math.Abs(float64(x))); ax > maxAbs {
			maxAbs = ax
		}
	}
	scale := maxAbs / 127.0
	if scale <= 0 {
		scale = 1.0 / 127.0
	}
	invScale := 1.0 / scale
	blob := make([]byte, quantHeaderBytes+len(unit))
	copy(blob[0:4], quantMagic[:])
	binary.LittleEndian.PutUint16(blob[4:6], uint16(len(unit)))
	binary.LittleEndian.PutUint32(blob[6:10], math.Float32bits(scale))
	for i, x := range unit {
		q := int(math.Round(float64(x * invScale)))
		if q > 127 {
			q = 127
		} else if q < -127 {
			q = -127
		}
		blob[quantHeaderBytes+i] = byte(int8(q))
	}
	return blob, nil
}

// DequantizeInt8 decodes a quantized blob back into an approximate unit float32 slice.
func DequantizeInt8(blob []byte) ([]float32, error) {
	dims, scale, err := parseQuantHeader(blob)
	if err != nil {
		return nil, err
	}
	out := make([]float32, dims)
	payload := blob[quantHeaderBytes:]
	for i := range dims {
		out[i] = float32(int8(payload[i])) * scale
	}
	return out, nil
}

// BlobDims extracts the dimensionality of a validated quantized vector blob.
func BlobDims(blob []byte) (int, error) {
	dims, _, err := parseQuantHeader(blob)
	return dims, err
}

func parseQuantHeader(blob []byte) (int, float32, error) {
	if len(blob) <= quantHeaderBytes {
		return 0, 0, errInvalidBlob
	}
	if blob[0] != quantMagic[0] || blob[1] != quantMagic[1] || blob[2] != quantMagic[2] || blob[3] != quantMagic[3] {
		return 0, 0, fmt.Errorf("%w: bad magic", errInvalidBlob)
	}
	dims := int(binary.LittleEndian.Uint16(blob[4:6]))
	if dims == 0 || dims > maxVectorDims || len(blob) != quantHeaderBytes+dims {
		return 0, 0, fmt.Errorf("%w: dim mismatch (%d vs %d)", errInvalidBlob, dims, len(blob)-quantHeaderBytes)
	}
	scale := math.Float32frombits(binary.LittleEndian.Uint32(blob[6:10]))
	if scale <= 0 || math.IsNaN(float64(scale)) || math.IsInf(float64(scale), 0) {
		return 0, 0, fmt.Errorf("%w: bad scale", errInvalidBlob)
	}
	return dims, scale, nil
}

// CosineFloat32Int8 computes the cosine similarity between an L2-normalized float32 query vector
// and an int8-quantized unit vector blob with zero heap allocations.
func CosineFloat32Int8(queryUnit []float32, blob []byte) (float32, bool) {
	dims, scale, err := parseQuantHeader(blob)
	if err != nil || dims != len(queryUnit) {
		return 0, false
	}
	payload := blob[quantHeaderBytes:]
	var acc float32
	for i := range dims {
		acc += queryUnit[i] * float32(int8(payload[i]))
	}
	sim := acc * scale
	if sim > 1.0 {
		sim = 1.0
	} else if sim < -1.0 {
		sim = -1.0
	}
	return sim, true
}

// CosineInt8Int8 computes cosine similarity directly between two int8-quantized unit vector blobs
// using integer dot product accumulation (zero heap allocations).
func CosineInt8Int8(a, b []byte) (float32, bool) {
	dimsA, scaleA, errA := parseQuantHeader(a)
	dimsB, scaleB, errB := parseQuantHeader(b)
	if errA != nil || errB != nil || dimsA != dimsB {
		return 0, false
	}
	pa := a[quantHeaderBytes:]
	pb := b[quantHeaderBytes:]
	var acc int32
	for i := range dimsA {
		acc += int32(int8(pa[i])) * int32(int8(pb[i]))
	}
	sim := float32(acc) * scaleA * scaleB
	if sim > 1.0 {
		sim = 1.0
	} else if sim < -1.0 {
		sim = -1.0
	}
	return sim, true
}
