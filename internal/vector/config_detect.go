package vector

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/kryptokrates/nektar/internal/core"
)

const (
	EmbedConfigFileName = "embed.json"
	localProbeTimeout   = 400 * time.Millisecond
	DefaultOllamaURL    = "http://127.0.0.1:11434"
	DefaultLMStudioURL  = "http://127.0.0.1:1234"
	DefaultLlamaCppURL  = "http://127.0.0.1:8080"
)

// EmbedConfig is persisted globally at ~/.nektar/embed.json (non-DB pointer shared across main/test profiles).
type EmbedConfig struct {
	Provider           string `json:"provider"`                     // auto | ollama | lmstudio | llamacpp | openai | gemini | voyage | jina | custom | hash | disabled
	BaseURL            string `json:"baseUrl,omitempty"`
	Model              string `json:"model,omitempty"`
	APIKeyRef          string `json:"apiKeyRef,omitempty"`          // e.g. "bsecret://embed/api-key" or "env:OPENAI_API_KEY"
	APIKey             string `json:"apiKey,omitempty"`             // optional fallback stored with 0600 perms
	Dims               int    `json:"dims,omitempty"`
	AllowRemotePrivate bool   `json:"allowRemotePrivate,omitempty"` // default false: never send private memories to cloud APIs
	UpdatedAt          int64  `json:"updatedAt,omitempty"`
}

// DetectedEngine summarizes one reachable loopback neural embedding server.
type DetectedEngine struct {
	Provider      string   `json:"provider"`                // ollama | lmstudio | llamacpp
	BaseURL       string   `json:"baseUrl"`
	Models        []string `json:"models,omitempty"`        // installed embedding-capable models
	AllModelCount int      `json:"allModelCount,omitempty"` // total models served
	BestModel     string   `json:"bestModel,omitempty"`     // highest-ranked embedding model ready to use
}

// ProviderPreset describes default base URL & recommended model for a named provider.
type ProviderPreset struct {
	Provider     string
	BaseURL      string
	DefaultModel string
	EnvKey       string
	IsLocal      bool
}

var providerPresets = map[string]ProviderPreset{
	"ollama":   {Provider: "ollama", BaseURL: DefaultOllamaURL, DefaultModel: "bge-m3", IsLocal: true},
	"lmstudio": {Provider: "lmstudio", BaseURL: DefaultLMStudioURL, DefaultModel: "nomic-embed-text", IsLocal: true},
	"llamacpp": {Provider: "llamacpp", BaseURL: DefaultLlamaCppURL, DefaultModel: "bge-m3", IsLocal: true},
	"openai":   {Provider: "openai", BaseURL: "https://api.openai.com/v1", DefaultModel: "text-embedding-3-small", EnvKey: "OPENAI_API_KEY"},
	"gemini":   {Provider: "gemini", BaseURL: "https://generativelanguage.googleapis.com/v1beta/openai", DefaultModel: "text-embedding-004", EnvKey: "GEMINI_API_KEY"},
	"voyage":   {Provider: "voyage", BaseURL: "https://api.voyageai.com/v1", DefaultModel: "voyage-3-lite", EnvKey: "VOYAGE_API_KEY"},
	"jina":     {Provider: "jina", BaseURL: "https://api.jina.ai/v1", DefaultModel: "jina-embeddings-v3", EnvKey: "JINA_API_KEY"},
}

// LookupProviderPreset returns the preset for a known provider name.
func LookupProviderPreset(provider string) (ProviderPreset, bool) {
	p, ok := providerPresets[strings.ToLower(strings.TrimSpace(provider))]
	return p, ok
}

// EmbedConfigBaseDir returns the base directory for embed.json. Standard ~/.nektar/{main,test}
// profiles share ~/.nektar/embed.json (""), while isolated or custom --data-dir daemons keep
// their own <dataDir>/embed.json without mutating ~/.nektar.
func EmbedConfigBaseDir(dataDir string) string {
	d := strings.TrimSpace(dataDir)
	if d == "" {
		return ""
	}
	base := filepath.Clean(core.NektarBaseDir())
	cleanData := filepath.Clean(d)
	if cleanData == base || filepath.Dir(cleanData) == base {
		return ""
	}
	return cleanData
}

// EmbedConfigPath returns ~/.nektar/embed.json (or <baseDir>/embed.json).
func EmbedConfigPath(baseDir string) string {
	base := strings.TrimSpace(baseDir)
	if base == "" {
		base = core.NektarBaseDir()
	}
	return filepath.Join(base, EmbedConfigFileName)
}

// ReadEmbedConfig loads ~/.nektar/embed.json if present. Missing file returns default auto config (ok=false, err=nil).
func ReadEmbedConfig(baseDir string) (EmbedConfig, bool, error) {
	p := EmbedConfigPath(baseDir)
	raw, err := os.ReadFile(p)
	if err != nil {
		if os.IsNotExist(err) {
			return EmbedConfig{Provider: "auto"}, false, nil
		}
		return EmbedConfig{}, false, err
	}
	var cfg EmbedConfig
	if err := json.Unmarshal(raw, &cfg); err != nil {
		return EmbedConfig{}, false, fmt.Errorf("vector: parse %s: %w", p, err)
	}
	if strings.TrimSpace(cfg.Provider) == "" {
		cfg.Provider = "auto"
	}
	return cfg, true, nil
}

// WriteEmbedConfig atomically persists ~/.nektar/embed.json with 0600 permissions.
func WriteEmbedConfig(baseDir string, cfg EmbedConfig) error {
	base := strings.TrimSpace(baseDir)
	if base == "" {
		base = core.NektarBaseDir()
	}
	if err := os.MkdirAll(base, 0o700); err != nil {
		return fmt.Errorf("vector: mkdir %s: %w", base, err)
	}
	cfg.Provider = strings.ToLower(strings.TrimSpace(cfg.Provider))
	if cfg.Provider == "" {
		cfg.Provider = "auto"
	}
	cfg.UpdatedAt = time.Now().Unix()
	raw, err := json.MarshalIndent(cfg, "", "  ")
	if err != nil {
		return err
	}
	raw = append(raw, '\n')
	dst := filepath.Join(base, EmbedConfigFileName)
	tmpFile, err := os.CreateTemp(base, "embed-*.tmp")
	if err != nil {
		return fmt.Errorf("vector: create temp embed.json: %w", err)
	}
	tmpPath := tmpFile.Name()
	if _, err := tmpFile.Write(raw); err != nil {
		_ = tmpFile.Close()
		_ = os.Remove(tmpPath)
		return err
	}
	_ = tmpFile.Sync()
	if err := tmpFile.Close(); err != nil {
		_ = os.Remove(tmpPath)
		return err
	}
	_ = os.Chmod(tmpPath, 0o600)
	if err := os.Rename(tmpPath, dst); err != nil {
		_ = os.Remove(tmpPath)
		return fmt.Errorf("vector: commit embed.json: %w", err)
	}
	return nil
}

// localEngineProbeTargets can be overridden in tests.
type probeTarget struct {
	provider string
	baseURL  string
}

func defaultLocalProbeTargets() []probeTarget {
	targets := []probeTarget{
		{provider: "ollama", baseURL: DefaultOllamaURL},
		{provider: "lmstudio", baseURL: DefaultLMStudioURL},
		{provider: "llamacpp", baseURL: DefaultLlamaCppURL},
	}
	if os.Getenv("NEKTAR_CONTAINER") == "1" {
		targets = append([]probeTarget{
			{provider: "ollama", baseURL: "http://ollama:11434"},
			{provider: "ollama", baseURL: "http://host.docker.internal:11434"},
		}, targets...)
	}
	return targets
}

// DetectLocalEngines probes loopback Ollama (:11434), LM Studio (:1234), and llama.cpp (:8080)
// with tight 400ms timeouts and ranks installed embedding models (bge-m3 > nomic-embed-text > mxbai > e5).
func DetectLocalEngines(ctx context.Context) []DetectedEngine {
	return detectEnginesAt(ctx, defaultLocalProbeTargets())
}

func detectEnginesAt(ctx context.Context, targets []probeTarget) []DetectedEngine {
	client := core.SafeHTTPClient(core.SafeHTTPOpts{
		Timeout:      localProbeTimeout,
		AllowPrivate: true,
		RequireHTTPS: false,
		MaxRedirects: -1,
	})
	var found []DetectedEngine
	for _, t := range targets {
		if ctx.Err() != nil {
			break
		}
		var eng *DetectedEngine
		if t.provider == "ollama" {
			eng = probeOllamaEngine(ctx, client, t.baseURL)
		} else {
			eng = probeOpenAICompatLocalEngine(ctx, client, t.provider, t.baseURL)
		}
		if eng != nil {
			found = append(found, *eng)
		}
	}
	return found
}

func probeOllamaEngine(ctx context.Context, client *http.Client, baseURL string) *DetectedEngine {
	pCtx, cancel := context.WithTimeout(ctx, localProbeTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(pCtx, http.MethodGet, strings.TrimRight(baseURL, "/")+"/api/tags", nil)
	if err != nil {
		return nil
	}
	resp, err := client.Do(req)
	if err != nil {
		return nil
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		return nil
	}
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 2<<20))
	if err != nil {
		return nil
	}
	var parsed struct {
		Models []struct {
			Name string `json:"name"`
		} `json:"models"`
	}
	if json.Unmarshal(raw, &parsed) != nil {
		return nil
	}
	allNames := make([]string, 0, len(parsed.Models))
	for _, m := range parsed.Models {
		if n := strings.TrimSpace(m.Name); n != "" {
			allNames = append(allNames, n)
		}
	}
	embedModels := rankEmbeddingModels(allNames)
	eng := &DetectedEngine{
		Provider:      "ollama",
		BaseURL:       strings.TrimRight(baseURL, "/"),
		Models:        embedModels,
		AllModelCount: len(allNames),
	}
	if len(embedModels) > 0 {
		eng.BestModel = embedModels[0]
	}
	return eng
}

func probeOpenAICompatLocalEngine(ctx context.Context, client *http.Client, provider, baseURL string) *DetectedEngine {
	pCtx, cancel := context.WithTimeout(ctx, localProbeTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(pCtx, http.MethodGet, strings.TrimRight(baseURL, "/")+"/v1/models", nil)
	if err != nil {
		return nil
	}
	resp, err := client.Do(req)
	if err != nil {
		return nil
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		return nil
	}
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 2<<20))
	if err != nil {
		return nil
	}
	var parsed struct {
		Data []struct {
			ID string `json:"id"`
		} `json:"data"`
	}
	if json.Unmarshal(raw, &parsed) != nil {
		return nil
	}
	allNames := make([]string, 0, len(parsed.Data))
	for _, m := range parsed.Data {
		if id := strings.TrimSpace(m.ID); id != "" {
			allNames = append(allNames, id)
		}
	}
	embedModels := rankEmbeddingModels(allNames)
	eng := &DetectedEngine{
		Provider:      provider,
		BaseURL:       strings.TrimRight(baseURL, "/"),
		Models:        embedModels,
		AllModelCount: len(allNames),
	}
	if len(embedModels) > 0 {
		eng.BestModel = embedModels[0]
	}
	return eng
}

// rankEmbeddingModels filters and orders model names by multilingual semantic quality.
func rankEmbeddingModels(names []string) []string {
	type scored struct {
		name  string
		score int
	}
	var cands []scored
	for _, n := range names {
		sc := embeddingModelScore(n)
		if sc > 0 {
			cands = append(cands, scored{name: n, score: sc})
		}
	}
	sort.SliceStable(cands, func(i, j int) bool {
		if cands[i].score != cands[j].score {
			return cands[i].score > cands[j].score
		}
		return cands[i].name < cands[j].name
	})
	out := make([]string, len(cands))
	for i, c := range cands {
		out[i] = c.name
	}
	return out
}

func embeddingModelScore(name string) int {
	low := strings.ToLower(strings.TrimSpace(name))
	switch {
	case strings.Contains(low, "bge-m3"):
		return 100
	case strings.Contains(low, "nomic-embed"):
		return 90
	case strings.Contains(low, "mxbai-embed"):
		return 85
	case strings.Contains(low, "snowflake-arctic-embed"):
		return 80
	case strings.Contains(low, "multilingual-e5") || strings.Contains(low, "e5-large") || strings.Contains(low, "e5-base"):
		return 78
	case strings.Contains(low, "jina-embeddings") || strings.Contains(low, "bge-large") || strings.Contains(low, "bge-base"):
		return 75
	case strings.Contains(low, "all-minilm") || strings.Contains(low, "minilm"):
		return 65
	case strings.Contains(low, "embed"):
		return 50
	default:
		return 0
	}
}

// PullProgress reports streamed Ollama /api/pull progress events.
type PullProgress struct {
	Status    string `json:"status"`
	Completed int64  `json:"completed,omitempty"`
	Total     int64  `json:"total,omitempty"`
	Error     string `json:"error,omitempty"`
}

// PullOllamaModel streams `POST /api/pull` against a local Ollama server to install e.g. `bge-m3` or `nomic-embed-text`.
func PullOllamaModel(ctx context.Context, baseURL, model string, onProgress func(PullProgress)) error {
	base := strings.TrimRight(strings.TrimSpace(baseURL), "/")
	if base == "" {
		base = DefaultOllamaURL
	}
	model = strings.TrimSpace(model)
	if model == "" {
		model = "bge-m3"
	}
	// Restrict pull to loopback Ollama only to prevent SSRF abuse.
	if !core.IsLoopbackEndpointURL(base) {
		return errors.New("vector: Ollama model pull is restricted to loopback URLs")
	}
	client := core.SafeHTTPClient(core.SafeHTTPOpts{
		Timeout:      30 * time.Minute,
		AllowPrivate: true,
		RequireHTTPS: false,
		MaxRedirects: -1,
	})
	body, _ := json.Marshal(map[string]any{"name": model, "stream": true})
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, base+"/api/pull", bytes.NewReader(body))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := client.Do(req)
	if err != nil {
		return err
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		raw, _ := io.ReadAll(io.LimitReader(resp.Body, 8192))
		return fmt.Errorf("vector: ollama pull HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(raw)))
	}
	sc := bufio.NewScanner(resp.Body)
	sc.Buffer(make([]byte, 0, 16*1024), 256*1024)
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if line == "" {
			continue
		}
		var ev PullProgress
		if json.Unmarshal([]byte(line), &ev) == nil {
			if ev.Error != "" {
				return fmt.Errorf("vector: ollama pull %s: %s", model, ev.Error)
			}
			if onProgress != nil {
				onProgress(ev)
			}
		}
	}
	return sc.Err()
}
