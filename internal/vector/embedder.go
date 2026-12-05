package vector

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"hash/fnv"
	"io"
	"net/http"
	"net/url"
	"os"
	"strings"
	"sync"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/kryptokrates/nektar/internal/core"
)

const (
	defaultHashDims       = 256
	defaultEmbedTimeout   = 45 * time.Second
	maxEmbedResponseBytes = 16 << 20
)

// EmbedKind distinguishes document indexing from query embedding so asymmetric models
// (e.g. nomic-embed-text, multilingual-e5) automatically receive their required prefixes.
type EmbedKind string

const (
	KindDocument EmbedKind = "document"
	KindQuery    EmbedKind = "query"
)

// Embedder maps text slices into dense float32 embedding vectors.
// Implementations must be safe for concurrent use by multiple goroutines.
type Embedder interface {
	ModelID() string
	Dims() int
	Embed(ctx context.Context, texts []string) ([][]float32, error)
}

// TypedEmbedder is an optional extension interface for embedders that support
// asymmetric document vs. query formatting.
type TypedEmbedder interface {
	Embedder
	EmbedTyped(ctx context.Context, kind EmbedKind, texts []string) ([][]float32, error)
}

// LocalityAware is an optional extension interface describing whether an embedder runs
// strictly locally (loopback/in-process) and whether private fragments may be sent to it.
type LocalityAware interface {
	IsLocal() bool
	ProviderName() string
	AllowsRemotePrivate() bool
}

// EmbedWithKind invokes EmbedTyped when supported, falling back cleanly to Embed.
func EmbedWithKind(ctx context.Context, emb Embedder, kind EmbedKind, texts []string) ([][]float32, error) {
	if emb == nil {
		return nil, errors.New("vector: nil embedder")
	}
	if te, ok := emb.(TypedEmbedder); ok {
		return te.EmbedTyped(ctx, kind, texts)
	}
	return emb.Embed(ctx, texts)
}

// EmbedderIsLocal reports whether emb runs strictly on localhost/in-process (safe for private plaintext).
func EmbedderIsLocal(emb Embedder) bool {
	if emb == nil {
		return false
	}
	if la, ok := emb.(LocalityAware); ok {
		return la.IsLocal()
	}
	return true
}

// EmbedderAllowsPrivate reports whether private/encrypted fragment plaintext is permitted to be embedded by emb.
func EmbedderAllowsPrivate(emb Embedder) bool {
	if emb == nil {
		return false
	}
	if la, ok := emb.(LocalityAware); ok {
		return la.IsLocal() || la.AllowsRemotePrivate()
	}
	return true
}

// HashEmbedder is a zero-dependency deterministic pure-Go feature-hashing embedder
// projecting normalized word tokens and character trigrams into an L2-normalized vector.
type HashEmbedder struct {
	dims int
}

// NewHashEmbedder creates a deterministic pure-Go feature-hashing embedder (default 256 dims).
func NewHashEmbedder(dims int) *HashEmbedder {
	if dims <= 0 || dims > maxVectorDims {
		dims = defaultHashDims
	}
	return &HashEmbedder{dims: dims}
}

func (e *HashEmbedder) ModelID() string          { return fmt.Sprintf("nektar-hash-v1-%d", e.dims) }
func (e *HashEmbedder) Dims() int                { return e.dims }
func (e *HashEmbedder) IsLocal() bool            { return true }
func (e *HashEmbedder) ProviderName() string     { return "hash" }
func (e *HashEmbedder) AllowsRemotePrivate() bool { return true }

func (e *HashEmbedder) Embed(ctx context.Context, texts []string) ([][]float32, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	out := make([][]float32, len(texts))
	for i, text := range texts {
		out[i] = e.embedOne(text)
	}
	return out, nil
}

var conceptClusters = map[string]string{
	"doublespend": "__c_utxo_concurrency", "double": "__c_utxo_concurrency",
	"concurr": "__c_utxo_concurrency", "parallel": "__c_utxo_concurrency",
	"utxo": "__c_utxo_concurrency", "content": "__c_utxo_concurrency",
	"lock": "__c_utxo_concurrency", "race": "__c_utxo_concurrency",
	"fanout": "__c_utxo_concurrency", "postag": "__c_utxo_concurrency",
	"reentr": "__c_contract_vuln", "vulner": "__c_contract_vuln",
	"exploit": "__c_contract_vuln", "recurs": "__c_contract_vuln",
	"audit": "__c_contract_vuln", "slash": "__c_contract_vuln",
	"sybil": "__c_contract_vuln",
	"spv": "__c_spv_proof", "merkl": "__c_spv_proof", "bump": "__c_spv_proof",
	"anchor": "__c_spv_proof", "mined": "__c_spv_proof", "receipt": "__c_spv_proof",
	"encrypt": "__c_privacy_crypto", "privat": "__c_privacy_crypto",
	"clka": "__c_privacy_crypto", "borg": "__c_privacy_crypto",
	"shred": "__c_privacy_crypto", "forget": "__c_privacy_crypto",
	"escrow": "__c_market_settle", "refund": "__c_market_settle",
	"hostag": "__c_market_settle", "nondeliveri": "__c_market_settle",
	"brc29": "__c_market_settle", "micropay": "__c_market_settle",
	"failov": "__c_net_relay", "breaker": "__c_net_relay",
	"bbox": "__c_net_relay", "gasp": "__c_net_relay", "multihub": "__c_net_relay",
	"wasm": "__c_wasm_box", "wazero": "__c_wasm_box", "enclav": "__c_wasm_box",
	"sevsnp": "__c_wasm_box", "pipelin": "__c_wasm_box",
	"backup": "__c_disaster_rec", "restor": "__c_disaster_rec",
	"shamir": "__c_disaster_rec", "threshold": "__c_disaster_rec",
}

// StemToken applies lightweight deterministic English/German suffix normalization so both
// private-shard BM25 and HashEmbedder match inflections cleanly with zero CGO or external models.
func StemToken(tok string) string {
	s := strings.ToLower(strings.TrimSpace(tok))
	if len(s) <= 3 {
		return s
	}
	suffixes := []string{
		"izations", "ization", "ational", "fulness", "ousness", "iveness",
		"ilities", "biliti", "encies", "ancies", "ements", "ments", "ation",
		"ition", "ating", "izing", "ising", "ences", "ances", "ities",
		"tions", "sions", "ingly", "edly", "ness", "ment", "able", "ible",
		"ence", "ance", "ency", "ancy", "tion", "sion", "ings", "ions",
		"ies", "ied", "ing", "ers", "est", "ity", "ive", "ous", "ful",
		"ung", "heit", "keit", "isch", "lich", "ed", "er", "es", "ly", "en", "s",
	}
	for _, suf := range suffixes {
		if len(s)-len(suf) >= 3 && strings.HasSuffix(s, suf) {
			s = s[:len(s)-len(suf)]
			break
		}
	}
	if strings.HasSuffix(s, "y") && len(s) > 4 {
		s = s[:len(s)-1] + "i"
	}
	return s
}

func (e *HashEmbedder) embedOne(text string) []float32 {
	vec := make([]float32, e.dims)
	toks := tokenizeEmbed(text)
	seenConcept := make(map[string]int, 8)
	for i, rawTok := range toks {
		tok := StemToken(rawTok)
		projectFeature(vec, "w:"+tok, 2.0)
		if i+1 < len(toks) {
			nextTok := StemToken(toks[i+1])
			projectFeature(vec, "b:"+tok+"_"+nextTok, 1.4)
			if cl, ok := conceptClusters[tok+nextTok]; ok && seenConcept[cl] < 3 {
				seenConcept[cl]++
				projectFeature(vec, "c:"+cl, 3.0)
			}
		}
		if cl, ok := conceptClusters[tok]; ok && seenConcept[cl] < 3 {
			seenConcept[cl]++
			projectFeature(vec, "c:"+cl, 2.6)
		} else {
			for k, cl := range conceptClusters {
				if len(k) >= 5 && strings.HasPrefix(tok, k) && seenConcept[cl] < 2 {
					seenConcept[cl]++
					projectFeature(vec, "c:"+cl, 2.2)
					break
				}
			}
		}
		runes := []rune(tok)
		if len(runes) >= 3 {
			for j := 0; j+3 <= len(runes); j++ {
				projectFeature(vec, "g:"+string(runes[j:j+3]), 0.7)
			}
		}
	}
	unit := NormalizeL2(vec)
	if unit == nil {
		return vec
	}
	return unit
}

func projectFeature(vec []float32, feat string, weight float32) {
	h := fnv.New64a()
	_, _ = h.Write([]byte(feat))
	sum := h.Sum64()
	idx := int(sum % uint64(len(vec)))
	sign := float32(1.0)
	if (sum>>63)&1 == 1 {
		sign = -1.0
	}
	vec[idx] += sign * weight
}

func tokenizeEmbed(s string) []string {
	var out []string
	var cur strings.Builder
	flush := func() {
		if cur.Len() >= 2 {
			out = append(out, cur.String())
		}
		cur.Reset()
	}
	for _, r := range strings.ToLower(s) {
		if unicode.IsLetter(r) || unicode.IsDigit(r) {
			cur.WriteRune(r)
		} else {
			flush()
		}
	}
	flush()
	return out
}

// OpenAICompatConfig configures an HTTP OpenAI/Ollama/LM Studio/llama.cpp-compatible embeddings provider.
type OpenAICompatConfig struct {
	Provider           string
	BaseURL            string
	Model              string
	APIKey             string
	Dims               int
	AllowRemotePrivate bool
	Timeout            time.Duration
	Client             *http.Client // optional override for testing
}

// OpenAICompatEmbedder calls an OpenAI/Ollama-compatible embeddings endpoint using Nektar's SSRF-safe HTTP client.
type OpenAICompatEmbedder struct {
	provider           string
	endpoint           string
	model              string
	apiKey             string
	isLocal            bool
	allowRemotePrivate bool
	client             *http.Client

	mu   sync.RWMutex
	dims int
}

// NewOpenAICompatEmbedder builds a validated HTTP embedder for local (Ollama/LM Studio/llama.cpp) or remote endpoints.
func NewOpenAICompatEmbedder(cfg OpenAICompatConfig) (*OpenAICompatEmbedder, error) {
	rawURL := strings.TrimRight(strings.TrimSpace(cfg.BaseURL), "/")
	if rawURL == "" {
		return nil, errors.New("vector: embedding base URL is required")
	}
	u, err := url.Parse(rawURL)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return nil, fmt.Errorf("vector: invalid embedding URL %q", cfg.BaseURL)
	}
	host := strings.ToLower(u.Hostname())
	isLocal := isLocalEmbedHost(host)
	provider := strings.ToLower(strings.TrimSpace(cfg.Provider))
	if provider == "" {
		if isLocal && u.Port() == "11434" {
			provider = "ollama"
		} else if isLocal && u.Port() == "1234" {
			provider = "lmstudio"
		} else if isLocal {
			provider = "local"
		} else {
			provider = "custom"
		}
	}
	endpoint := rawURL
	if !strings.HasSuffix(u.Path, "/embeddings") && !strings.HasSuffix(u.Path, "/embed") {
		if provider == "ollama" && (u.Path == "" || u.Path == "/") {
			endpoint += "/api/embed"
		} else if strings.HasSuffix(u.Path, "/v1") {
			endpoint += "/embeddings"
		} else {
			endpoint += "/v1/embeddings"
		}
	}
	model := strings.TrimSpace(cfg.Model)
	if model == "" {
		model = "bge-m3"
	}
	timeout := cfg.Timeout
	if timeout <= 0 {
		timeout = defaultEmbedTimeout
	}
	client := cfg.Client
	if client == nil {
		client = core.SafeHTTPClient(core.SafeHTTPOpts{
			Timeout:      timeout,
			AllowPrivate: isLocal,
			RequireHTTPS: !isLocal,
			MaxRedirects: -1,
		})
	}
	return &OpenAICompatEmbedder{
		provider:           provider,
		endpoint:           endpoint,
		model:              model,
		apiKey:             strings.TrimSpace(cfg.APIKey),
		isLocal:            isLocal,
		allowRemotePrivate: cfg.AllowRemotePrivate,
		dims:               cfg.Dims,
		client:             client,
	}, nil
}

// isLocalEmbedHost returns true for loopback hosts and, inside a container (NEKTAR_CONTAINER=1),
// co-located Docker Compose service hosts (e.g. `ollama`, `host.docker.internal`) on the private bridge.
func isLocalEmbedHost(host string) bool {
	h := strings.ToLower(strings.TrimSpace(host))
	if h == "127.0.0.1" || h == "localhost" || h == "::1" {
		return true
	}
	if os.Getenv("NEKTAR_CONTAINER") == "1" {
		if h == "host.docker.internal" {
			return true
		}
		// Single-label internal Compose service hostname (e.g. "ollama", "lmstudio", "llamacpp").
		if h != "" && !strings.Contains(h, ".") && !strings.Contains(h, ":") {
			return true
		}
	}
	return false
}

func (e *OpenAICompatEmbedder) ModelID() string { return "http:" + e.model }
func (e *OpenAICompatEmbedder) Dims() int {
	e.mu.RLock()
	defer e.mu.RUnlock()
	return e.dims
}
func (e *OpenAICompatEmbedder) IsLocal() bool             { return e.isLocal }
func (e *OpenAICompatEmbedder) ProviderName() string      { return e.provider }
func (e *OpenAICompatEmbedder) AllowsRemotePrivate() bool { return e.allowRemotePrivate }
func (e *OpenAICompatEmbedder) Endpoint() string          { return e.endpoint }

func (e *OpenAICompatEmbedder) setDimsIfUnset(d int) {
	if d <= 0 {
		return
	}
	e.mu.Lock()
	if e.dims == 0 {
		e.dims = d
	}
	e.mu.Unlock()
}

func formatTextForModel(model string, kind EmbedKind, text string) string {
	t := strings.TrimSpace(text)
	if t == "" {
		return ""
	}
	maxChars := maxCharsForModel(model)
	if len(t) > maxChars {
		t = truncateHeadTailUTF8(t, maxChars)
	}
	low := strings.ToLower(model)
	switch {
	case strings.Contains(low, "nomic-embed"):
		if kind == KindQuery {
			return "search_query: " + t
		}
		return "search_document: " + t
	case strings.Contains(low, "e5-") || strings.Contains(low, "/e5") || strings.HasPrefix(low, "e5"):
		if kind == KindQuery {
			return "query: " + t
		}
		return "passage: " + t
	default:
		return t
	}
}

func maxCharsForModel(model string) int {
	low := strings.ToLower(model)
	switch {
	case strings.Contains(low, "bge-m3"), strings.Contains(low, "nomic-embed"),
		strings.Contains(low, "text-embedding-3"), strings.Contains(low, "jina-embeddings-v3"),
		strings.Contains(low, "voyage-3"):
		return 24_000
	case strings.Contains(low, "minilm"), strings.Contains(low, "bge-small"),
		strings.Contains(low, "bge-base"), strings.Contains(low, "mxbai"):
		return 1_800
	default:
		return 6_000
	}
}

func truncateHeadTailUTF8(s string, maxBytes int) string {
	if len(s) <= maxBytes || maxBytes < 64 {
		return s
	}
	headLen := (maxBytes * 3) / 4
	tailLen := maxBytes - headLen - 5
	for headLen > 0 && !utf8.RuneStart(s[headLen]) {
		headLen--
	}
	tailStart := len(s) - tailLen
	for tailStart < len(s) && !utf8.RuneStart(s[tailStart]) {
		tailStart++
	}
	if tailStart <= headLen {
		return s[:headLen]
	}
	return s[:headLen] + "\n...\n" + s[tailStart:]
}

func (e *OpenAICompatEmbedder) Embed(ctx context.Context, texts []string) ([][]float32, error) {
	return e.EmbedTyped(ctx, KindDocument, texts)
}

func (e *OpenAICompatEmbedder) EmbedTyped(ctx context.Context, kind EmbedKind, texts []string) ([][]float32, error) {
	if len(texts) == 0 {
		return nil, nil
	}
	formatted := make([]string, len(texts))
	for i, t := range texts {
		formatted[i] = formatTextForModel(e.model, kind, t)
	}
	reqPayload := map[string]any{
		"model": e.model,
		"input": formatted,
	}
	bodyBytes, err := json.Marshal(reqPayload)
	if err != nil {
		return nil, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, e.endpoint, bytes.NewReader(bodyBytes))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	if e.apiKey != "" {
		req.Header.Set("Authorization", "Bearer "+e.apiKey)
	}
	resp, err := e.client.Do(req)
	if err != nil {
		return nil, err
	}
	defer func() { _ = resp.Body.Close() }()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, maxEmbedResponseBytes))
	if err != nil {
		return nil, err
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, fmt.Errorf("vector: embed HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(raw)))
	}
	var parsed struct {
		Data []struct {
			Index     int       `json:"index"`
			Embedding []float32 `json:"embedding"`
		} `json:"data"`
		Embeddings [][]float32 `json:"embeddings"` // Ollama /api/embed compatibility
	}
	if err := json.Unmarshal(raw, &parsed); err != nil {
		return nil, fmt.Errorf("vector: decode embeddings response: %w", err)
	}
	if len(parsed.Data) > 0 {
		out := make([][]float32, len(texts))
		for _, item := range parsed.Data {
			if item.Index < 0 || item.Index >= len(out) {
				continue
			}
			out[item.Index] = NormalizeL2(item.Embedding)
		}
		for i := range out {
			if len(out[i]) == 0 {
				return nil, fmt.Errorf("vector: missing embedding for index %d", i)
			}
		}
		e.setDimsIfUnset(len(out[0]))
		return out, nil
	}
	if len(parsed.Embeddings) == len(texts) {
		out := make([][]float32, len(texts))
		for i, emb := range parsed.Embeddings {
			out[i] = NormalizeL2(emb)
			if len(out[i]) == 0 {
				return nil, fmt.Errorf("vector: empty embedding for index %d", i)
			}
		}
		e.setDimsIfUnset(len(out[0]))
		return out, nil
	}
	return nil, errors.New("vector: embedding response contained no vectors")
}

// NewFromEnv builds an optional Embedder from environment variables:
//   - NEKTAR_EMBED_URL (+ NEKTAR_EMBED_MODEL, NEKTAR_EMBED_API_KEY) -> OpenAICompatEmbedder
//   - NEKTAR_EMBED_PROVIDER=hash -> pure-Go deterministic HashEmbedder
//
// Returns nil when unconfigured so offline/CI deployments degrade cleanly with zero network or RAM overhead.
func NewFromEnv() Embedder {
	if rawURL := strings.TrimSpace(os.Getenv("NEKTAR_EMBED_URL")); rawURL != "" {
		emb, err := NewOpenAICompatEmbedder(OpenAICompatConfig{
			BaseURL: rawURL,
			Model:   os.Getenv("NEKTAR_EMBED_MODEL"),
			APIKey:  os.Getenv("NEKTAR_EMBED_API_KEY"),
		})
		if err == nil {
			return emb
		}
	}
	if strings.EqualFold(strings.TrimSpace(os.Getenv("NEKTAR_EMBED_PROVIDER")), "hash") {
		return NewHashEmbedder(defaultHashDims)
	}
	return nil
}
