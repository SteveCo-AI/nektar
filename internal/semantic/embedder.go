package semantic

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"math"
	"strings"

	potion "github.com/trengrj/go-potion"
)

const (
	// DefaultModelName is the default pure-Go Model2Vec static embedding model.
	DefaultModelName = "potion-base-8M"
	// ProviderModel2Vec uses pure-Go static Model2Vec embeddings via go-potion.
	ProviderModel2Vec = "model2vec"
	// ProviderOpenAICompat uses an OpenAI-compatible /v1/embeddings endpoint (e.g., local Ollama/LM Studio).
	ProviderOpenAICompat = "openai_compat"
	// ProviderOff disables vector embeddings (keyword-only recall).
	ProviderOff = "off"
)

// Embedder encodes UTF-8 text into L2-normalized dense float32 vectors.
type Embedder interface {
	ModelID() string
	Dim() int
	IsLocal() bool
	AllowsPrivate() bool
	Embed(ctx context.Context, text string) ([]float32, error)
	EmbedBatch(ctx context.Context, texts []string) ([][]float32, error)
}

// FileSpec pins an exact artifact filename, byte size, and SHA-256 digest for a Model2Vec release.
type FileSpec struct {
	Name   string
	Size   int64
	SHA256 string
}

// ModelSpec describes a commit-pinned MinishLab Model2Vec release supported by go-potion.
type ModelSpec struct {
	Name        string
	PotionModel potion.Model
	Repo        string
	Revision    string
	Dim         int
	Files       []FileSpec
}

// URLFor returns the commit-pinned Hugging Face resolve URL for filename.
func (m ModelSpec) URLFor(filename string) string {
	return fmt.Sprintf("https://huggingface.co/%s/resolve/%s/%s", m.Repo, m.Revision, filename)
}

var knownModels = []ModelSpec{
	{
		Name:        "potion-base-8M",
		PotionModel: potion.BASE8M,
		Repo:        "minishlab/potion-base-8M",
		Revision:    "bf8b056651a2c21b8d2565580b8569da283cab23",
		Dim:         256,
		Files: []FileSpec{
			{Name: "tokenizer.json", Size: 683666, SHA256: "e67e803f624fb4d67dea1c730d06e1067e1b14d830e2c2202569e3ef0f70bb50"},
			{Name: "model.safetensors", Size: 30236760, SHA256: "f65d0f325faadc1e121c319e2faa41170d3fa07d8c89abd48ca5358d9a223de2"},
		},
	},
	{
		Name:        "potion-retrieval-32M",
		PotionModel: potion.RETRIEVAL32M,
		Repo:        "minishlab/potion-retrieval-32M",
		Revision:    "6fc8051fab2a1e0ee76689cf08c853792ac285e7",
		Dim:         512,
		Files: []FileSpec{
			{Name: "tokenizer.json", Size: 1493150, SHA256: "7d75cbc54318138807c401b0f0c9721117c628b39de8e8e0edb6cb17e0ee7d18"},
			{Name: "model.safetensors", Size: 129210456, SHA256: "07609e5bd33aad37900b3fd62f4ec96f6daec88ca4d46b9d8b928bfababf6ea0"},
		},
	},
	{
		Name:        "potion-base-32M",
		PotionModel: potion.BASE32M,
		Repo:        "minishlab/potion-base-32M",
		Revision:    "1e5a03f8eeb2c98b928fbbd846f22f816360919f",
		Dim:         512,
		Files: []FileSpec{
			{Name: "tokenizer.json", Size: 1493150, SHA256: "7d75cbc54318138807c401b0f0c9721117c628b39de8e8e0edb6cb17e0ee7d18"},
			{Name: "model.safetensors", Size: 129210456, SHA256: "99f6c33204c9231a7391871b7a3c91409b532c8f587a9ea44fc282303d8dec28"},
		},
	},
	{
		Name:        "potion-base-4M",
		PotionModel: potion.BASE4M,
		Repo:        "minishlab/potion-base-4M",
		Revision:    "9b3cff412d30be9ae8603fe10224c224f3401869",
		Dim:         128,
		Files: []FileSpec{
			{Name: "tokenizer.json", Size: 683666, SHA256: "e67e803f624fb4d67dea1c730d06e1067e1b14d830e2c2202569e3ef0f70bb50"},
			{Name: "model.safetensors", Size: 15118424, SHA256: "8a7140edd17ffab30ddcff1135eda127df57abfae856203dbd7b3d061295c31a"},
		},
	},
	{
		Name:        "potion-base-2M",
		PotionModel: potion.BASE2M,
		Repo:        "minishlab/potion-base-2M",
		Revision:    "389b9f64be5aa4ae7a6bc6fe95ef20ce485ae5da",
		Dim:         64,
		Files: []FileSpec{
			{Name: "tokenizer.json", Size: 683666, SHA256: "e67e803f624fb4d67dea1c730d06e1067e1b14d830e2c2202569e3ef0f70bb50"},
			{Name: "model.safetensors", Size: 7559256, SHA256: "f95ffde02ad06f63ae38eb9d400038cd5ccaf8411ec3cb650c6025113f96cbb8"},
		},
	},
	{
		Name:        "potion-code-16M-v2",
		PotionModel: potion.CODE16MV2,
		Repo:        "minishlab/potion-code-16M-v2",
		Revision:    "e9d2a44ca6a05ac6685f3b23709ea57eb7352d5b",
		Dim:         512,
		Files: []FileSpec{
			{Name: "tokenizer.json", Size: 1024340, SHA256: "107bbdcbad4bff1d299b7a4c3a2fb17c52890688b7dd0e4c9deab79d3c4f3d45"},
			{Name: "model.safetensors", Size: 32490072, SHA256: "75cf7a6c2171b230ad19b1e7d8e0b1aee86da5a02af8e7cacedd9921d227623c"},
		},
	},
	{
		Name:        "potion-code-16M",
		PotionModel: potion.CODE16M,
		Repo:        "minishlab/potion-code-16M",
		Revision:    "1b0ff71095656b23306542bbad34a09109673720",
		Dim:         512,
		Files: []FileSpec{
			{Name: "tokenizer.json", Size: 1041917, SHA256: "8e84217af15e70e8127c855435fc3d8a4cd91d7bbe686f72e75f188118ec78ae"},
			{Name: "model.safetensors", Size: 64299272, SHA256: "ca6159081a6e96cebe4ad878e5e8437bfccc761e8db16223370149cd2faa6c0b"},
		},
	},
	{
		Name:        "potion-science-32M",
		PotionModel: potion.SCIENCE32M,
		Repo:        "minishlab/potion-science-32M",
		Revision:    "7366079845507de14a4330007cdfa01bb92bca52",
		Dim:         512,
		Files: []FileSpec{
			{Name: "tokenizer.json", Size: 3049851, SHA256: "fdf9372b4c0b0a5b4b841a9955be1834ffc5878734a207f80e349e2956c65e93"},
			{Name: "model.safetensors", Size: 127414360, SHA256: "5973432fc766d8f0fff07d4138bbb79d67854fe6af120aff2922f26b9b7e2055"},
		},
	},
	{
		Name:        "potion-multilingual-128M",
		PotionModel: potion.MULTILINGUAL128M,
		Repo:        "minishlab/potion-multilingual-128M",
		Revision:    "73908c3438cf03b6a01bcb9611d62b23d0726f08",
		Dim:         256,
		Files: []FileSpec{
			{Name: "tokenizer.json", Size: 18616131, SHA256: "19f1909063da3cfe3bd83a782381f040dccea475f4816de11116444a73e1b6a1"},
			{Name: "model.safetensors", Size: 512361560, SHA256: "14b5eb39cb4ce5666da8ad1f3dc6be4346e9b2d601c073302fa0a31bf7943397"},
		},
	},
}

// KnownModels returns a copy of all commit-pinned Model2Vec model specifications.
func KnownModels() []ModelSpec {
	out := make([]ModelSpec, len(knownModels))
	for i, m := range knownModels {
		cp := m
		cp.Files = append([]FileSpec(nil), m.Files...)
		out[i] = cp
	}
	return out
}

// LookupModelSpec resolves a Model2Vec model by HuggingFace name (e.g. "potion-base-8M", "minishlab/blink-8M")
// or go-potion constant name (e.g. "BASE8M", "RETRIEVAL32M", "CODE16MV2", "MULTILINGUAL128M").
func LookupModelSpec(name string) (ModelSpec, bool) {
	q := strings.TrimSpace(name)
	if q == "" {
		q = DefaultModelName
	}
	q = strings.TrimPrefix(strings.ToLower(q), "minishlab/")
	for _, m := range knownModels {
		if strings.ToLower(m.Name) == q || strings.ToLower(string(m.PotionModel)) == q {
			cp := m
			cp.Files = append([]FileSpec(nil), m.Files...)
			return cp, true
		}
	}
	return ModelSpec{}, false
}

// EncodeVectorLE packs a float32 vector into little-endian bytes (4 bytes per element).
func EncodeVectorLE(vec []float32) []byte {
	out := make([]byte, len(vec)*4)
	for i, v := range vec {
		binary.LittleEndian.PutUint32(out[i*4:], math.Float32bits(v))
	}
	return out
}

// DecodeVectorLE unpacks little-endian bytes into a float32 vector, validating length and finite values.
func DecodeVectorLE(raw []byte, expectedDim int) ([]float32, error) {
	if len(raw) == 0 || len(raw)%4 != 0 {
		return nil, fmt.Errorf("semantic: invalid vector byte length %d", len(raw))
	}
	dim := len(raw) / 4
	if expectedDim > 0 && dim != expectedDim {
		return nil, fmt.Errorf("semantic: vector dim mismatch: got %d want %d", dim, expectedDim)
	}
	out := make([]float32, dim)
	for i := range dim {
		v := math.Float32frombits(binary.LittleEndian.Uint32(raw[i*4:]))
		if math.IsNaN(float64(v)) || math.IsInf(float64(v), 0) {
			return nil, errors.New("semantic: non-finite float32 in vector")
		}
		out[i] = v
	}
	return out, nil
}

// NormalizeL2 normalizes vec in place to unit L2 length (leaving zero vectors unchanged).
func NormalizeL2(vec []float32) []float32 {
	var sum float64
	for _, v := range vec {
		f := float64(v)
		sum += f * f
	}
	if sum <= 0 || math.IsNaN(sum) || math.IsInf(sum, 0) {
		return vec
	}
	inv := float32(1.0 / math.Sqrt(sum))
	for i := range vec {
		vec[i] *= inv
	}
	return vec
}

// DotProduct computes the inner product of two equal-length vectors using a 4-wide unrolled loop.
func DotProduct(a, b []float32) float32 {
	n := len(a)
	if len(b) < n {
		n = len(b)
	}
	var s0, s1, s2, s3 float32
	i := 0
	for ; i+3 < n; i += 4 {
		s0 += a[i] * b[i]
		s1 += a[i+1] * b[i+1]
		s2 += a[i+2] * b[i+2]
		s3 += a[i+3] * b[i+3]
	}
	sum := (s0 + s1) + (s2 + s3)
	for ; i < n; i++ {
		sum += a[i] * b[i]
	}
	return sum
}
