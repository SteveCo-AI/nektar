package semantic

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strings"
	"sync/atomic"
	"time"

	"github.com/kryptokrates/nektar/internal/core"
)

const (
	defaultOpenAICompatURL   = "http://127.0.0.1:11434/v1/embeddings"
	defaultOpenAICompatModel = "nomic-embed-text"
	maxEmbedResponseBytes    = 8 << 20
	maxEmbedBatchSize        = 32
)

// OpenAICompatConfig configures an optional OpenAI-compatible /v1/embeddings provider
// (such as local Ollama, LM Studio, or an explicitly opted-in cloud API).
type OpenAICompatConfig struct {
	BaseURL           string
	Model             string
	APIKey            string
	Network           string
	Timeout           time.Duration
	AllowCloudPrivate bool // fail-closed default false: blocks CLKA private text on non-loopback hosts
	HTTPClient        *http.Client
}

// OpenAICompatEmbedder implements Embedder against any OpenAI-compatible /v1/embeddings endpoint.
type OpenAICompatEmbedder struct {
	endpointURL       string
	model             string
	apiKey            string
	isLoopback        bool
	allowCloudPrivate bool
	httpClient        *http.Client
	dim               atomic.Int32
}

// NewOpenAICompatEmbedder validates the endpoint and constructs an SSRF-safe OpenAI-compatible embedder.
func NewOpenAICompatEmbedder(cfg OpenAICompatConfig) (*OpenAICompatEmbedder, error) {
	rawURL := strings.TrimSpace(cfg.BaseURL)
	if rawURL == "" {
		rawURL = defaultOpenAICompatURL
	}
	if !strings.HasSuffix(strings.ToLower(rawURL), "/embeddings") {
		rawURL = strings.TrimRight(rawURL, "/") + "/embeddings"
	}
	u, err := url.Parse(rawURL)
	if err != nil || u.Hostname() == "" {
		return nil, fmt.Errorf("semantic: invalid embed base URL %q", rawURL)
	}
	if u.User != nil {
		return nil, errors.New("semantic: embed URL userinfo is forbidden")
	}
	scheme := strings.ToLower(u.Scheme)
	if scheme != "http" && scheme != "https" {
		return nil, fmt.Errorf("semantic: unsupported embed URL scheme %q", u.Scheme)
	}

	timeout := cfg.Timeout
	if timeout <= 0 {
		timeout = 10 * time.Second
	}
	loopback := isLoopbackHost(u.Hostname())
	hc := cfg.HTTPClient
	if hc == nil {
		if loopback {
			hc = &http.Client{
				Timeout: timeout,
				CheckRedirect: func(*http.Request, []*http.Request) error {
					return http.ErrUseLastResponse
				},
			}
		} else {
			netName := strings.ToLower(strings.TrimSpace(cfg.Network))
			safeOpts := core.SafeHTTPOpts{
				Timeout:      timeout,
				AllowPrivate: netName == "memory" || netName == "regtest",
				RequireHTTPS: true,
			}
			if _, err := core.ValidateOutboundURL(rawURL, safeOpts); err != nil {
				return nil, fmt.Errorf("semantic: invalid remote embed endpoint: %w", err)
			}
			hc = core.SafeHTTPClient(safeOpts)
		}
	}

	model := strings.TrimSpace(cfg.Model)
	if model == "" {
		model = defaultOpenAICompatModel
	}
	return &OpenAICompatEmbedder{
		endpointURL:       rawURL,
		model:             model,
		apiKey:            strings.TrimSpace(cfg.APIKey),
		isLoopback:        loopback,
		allowCloudPrivate: cfg.AllowCloudPrivate,
		httpClient:        hc,
	}, nil
}

func (e *OpenAICompatEmbedder) ModelID() string   { return ProviderOpenAICompat + ":" + e.model }
func (e *OpenAICompatEmbedder) Dim() int          { return int(e.dim.Load()) }
func (e *OpenAICompatEmbedder) IsLocal() bool     { return e.isLoopback }
func (e *OpenAICompatEmbedder) AllowsPrivate() bool { return e.isLoopback || e.allowCloudPrivate }
func (e *OpenAICompatEmbedder) Endpoint() string  { return e.endpointURL }

// Embed computes a single L2-normalized embedding via POST /v1/embeddings.
func (e *OpenAICompatEmbedder) Embed(ctx context.Context, text string) ([]float32, error) {
	vecs, err := e.EmbedBatch(ctx, []string{text})
	if err != nil {
		return nil, err
	}
	if len(vecs) != 1 {
		return nil, errors.New("semantic: embed endpoint returned unexpected vector count")
	}
	return vecs[0], nil
}

// EmbedBatch embeds texts in bounded chunks of up to 32 items.
func (e *OpenAICompatEmbedder) EmbedBatch(ctx context.Context, texts []string) ([][]float32, error) {
	if len(texts) == 0 {
		return nil, nil
	}
	out := make([][]float32, 0, len(texts))
	for start := 0; start < len(texts); start += maxEmbedBatchSize {
		end := start + maxEmbedBatchSize
		if end > len(texts) {
			end = len(texts)
		}
		chunk, err := e.embedChunk(ctx, texts[start:end])
		if err != nil {
			return nil, err
		}
		out = append(out, chunk...)
	}
	return out, nil
}

type openAIEmbedRequest struct {
	Model string   `json:"model"`
	Input []string `json:"input"`
}

type openAIEmbedResponse struct {
	Data []struct {
		Index     int       `json:"index"`
		Embedding []float32 `json:"embedding"`
	} `json:"data"`
}

func (e *OpenAICompatEmbedder) embedChunk(ctx context.Context, texts []string) ([][]float32, error) {
	payload, err := json.Marshal(openAIEmbedRequest{Model: e.model, Input: texts})
	if err != nil {
		return nil, fmt.Errorf("semantic: marshal embed request: %w", err)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, e.endpointURL, bytes.NewReader(payload))
	if err != nil {
		return nil, fmt.Errorf("semantic: build embed request: %w", err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json")
	if e.apiKey != "" {
		req.Header.Set("Authorization", "Bearer "+e.apiKey)
	}

	resp, err := e.httpClient.Do(req)
	if err != nil {
		return nil, fmt.Errorf("semantic: embed request failed: %w", err)
	}
	defer resp.Body.Close()

	body, err := io.ReadAll(io.LimitReader(resp.Body, maxEmbedResponseBytes+1))
	if err != nil {
		return nil, fmt.Errorf("semantic: read embed response: %w", err)
	}
	if len(body) > maxEmbedResponseBytes {
		return nil, errors.New("semantic: embed response exceeded 8 MiB cap")
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		snippet := strings.TrimSpace(string(body))
		if len(snippet) > 200 {
			snippet = snippet[:200] + "..."
		}
		return nil, fmt.Errorf("semantic: embed upstream HTTP %d: %s", resp.StatusCode, snippet)
	}

	var parsed openAIEmbedResponse
	if err := json.Unmarshal(body, &parsed); err != nil {
		return nil, fmt.Errorf("semantic: decode embed response: %w", err)
	}
	if len(parsed.Data) != len(texts) {
		return nil, fmt.Errorf("semantic: embed response returned %d vectors for %d inputs", len(parsed.Data), len(texts))
	}
	out := make([][]float32, len(texts))
	for _, item := range parsed.Data {
		if item.Index < 0 || item.Index >= len(texts) || len(item.Embedding) == 0 {
			return nil, errors.New("semantic: malformed embed response item")
		}
		vec := make([]float32, len(item.Embedding))
		copy(vec, item.Embedding)
		NormalizeL2(vec)
		e.dim.Store(int32(len(vec)))
		out[item.Index] = vec
	}
	for i := range out {
		if len(out[i]) == 0 {
			return nil, fmt.Errorf("semantic: missing embedding at index %d", i)
		}
	}
	return out, nil
}

func isLoopbackHost(host string) bool {
	h := strings.ToLower(strings.TrimSpace(host))
	if h == "localhost" || h == "127.0.0.1" || h == "::1" {
		return true
	}
	ip := net.ParseIP(h)
	return ip != nil && ip.IsLoopback()
}
