package vector

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strings"
	"sync"
	"time"
)

const (
	cbFailureThreshold = 3
	cbOpenDuration     = 30 * time.Second
)

// SecretResolver resolves optional `bsecret://...` or `env:...` references for remote API keys.
type SecretResolver func(ctx context.Context, ref string) (string, error)

// EmbedStatus captures live semantic embedder configuration, health, locality, and discovered local engines.
type EmbedStatus struct {
	ConfiguredProvider string           `json:"configuredProvider"`
	Active             bool             `json:"active"`
	Mode               string           `json:"mode"` // neural_local | neural_remote | hash | bm25_only | disabled
	Provider           string           `json:"provider,omitempty"`
	Model              string           `json:"model,omitempty"`
	ModelID            string           `json:"modelId,omitempty"`
	BaseURL            string           `json:"baseUrl,omitempty"`
	Dims               int              `json:"dims,omitempty"`
	IsLocal            bool             `json:"isLocal"`
	AllowRemotePrivate bool             `json:"allowRemotePrivate"`
	PrivateSafe        bool             `json:"privateSafe"`
	CircuitState       string           `json:"circuitState"` // closed | open | half_open | inactive
	LastError          string           `json:"lastError,omitempty"`
	DetectedEngines    []DetectedEngine `json:"detectedEngines,omitempty"`
	Source             string           `json:"source"` // env | config | auto_detected | none
}

// AdaptiveEmbedder wraps a dynamically reconfigurable, circuit-breaker-protected Embedder
// with silent localhost auto-detection and hot-upgrade support.
type AdaptiveEmbedder struct {
	mu               sync.RWMutex
	baseDir          string
	secretResolver   SecretResolver
	probeTargets     []probeTarget
	onActivated      func(modelID string)
	cfg              EmbedConfig
	source           string
	backend          Embedder
	activeProvider   string
	activeModel      string
	activeBaseURL    string
	detected         []DetectedEngine
	consecutiveFails int
	circuitOpenUntil time.Time
	lastErr          string
	nowFn            func() time.Time
}

// NewAdaptiveEmbedder initializes an AdaptiveEmbedder using precedence:
//  1. Explicit environment variables (NEKTAR_EMBED_URL / NEKTAR_EMBED_PROVIDER)
//  2. Persisted ~/.nektar/embed.json
//  3. Fast loopback auto-detection (Ollama :11434 -> LM Studio :1234 -> llama.cpp :8080)
func NewAdaptiveEmbedder(ctx context.Context, baseDir string, resolver SecretResolver) *AdaptiveEmbedder {
	a := &AdaptiveEmbedder{
		baseDir:        strings.TrimSpace(baseDir),
		secretResolver: resolver,
		probeTargets:   defaultLocalProbeTargets(),
		nowFn:          time.Now,
	}
	a.Refresh(ctx)
	return a
}

// SetOnActivated registers a callback invoked whenever a new neural model becomes active (e.g. to kick off backfill).
func (a *AdaptiveEmbedder) SetOnActivated(fn func(modelID string)) {
	a.mu.Lock()
	a.onActivated = fn
	a.mu.Unlock()
}

// Refresh reloads env/config and probes local engines if in auto mode.
func (a *AdaptiveEmbedder) Refresh(ctx context.Context) {
	// 1. Explicit env override takes top precedence.
	if rawURL := strings.TrimSpace(os.Getenv("NEKTAR_EMBED_URL")); rawURL != "" {
		model := strings.TrimSpace(os.Getenv("NEKTAR_EMBED_MODEL"))
		if model == "" {
			model = "bge-m3"
		}
		emb, err := NewOpenAICompatEmbedder(OpenAICompatConfig{
			Provider:           strings.TrimSpace(os.Getenv("NEKTAR_EMBED_PROVIDER")),
			BaseURL:            rawURL,
			Model:              model,
			APIKey:             strings.TrimSpace(os.Getenv("NEKTAR_EMBED_API_KEY")),
			AllowRemotePrivate: os.Getenv("NEKTAR_EMBED_ALLOW_REMOTE_PRIVATE") == "1",
		})
		if err == nil {
			a.setBackend(EmbedConfig{
				Provider:           emb.ProviderName(),
				BaseURL:            rawURL,
				Model:              model,
				AllowRemotePrivate: emb.AllowsRemotePrivate(),
			}, "env", emb, emb.ProviderName(), model, rawURL, nil)
			return
		}
	}
	if envProv := strings.ToLower(strings.TrimSpace(os.Getenv("NEKTAR_EMBED_PROVIDER"))); envProv != "" {
		switch envProv {
		case "hash":
			h := NewHashEmbedder(defaultHashDims)
			a.setBackend(EmbedConfig{Provider: "hash"}, "env", h, "hash", h.ModelID(), "", nil)
			return
		case "disabled", "none", "off":
			a.setBackend(EmbedConfig{Provider: "disabled"}, "env", nil, "", "", "", nil)
			return
		}
	}

	// 2. Persisted ~/.nektar/embed.json
	cfg, hasFile, err := ReadEmbedConfig(a.baseDir)
	if err != nil {
		a.mu.Lock()
		a.lastErr = err.Error()
		a.mu.Unlock()
		cfg = EmbedConfig{Provider: "auto"}
	}
	_ = a.ApplyConfig(ctx, cfg, hasFile)
}

// ApplyConfig activates cfg in memory without requiring a daemon restart.
func (a *AdaptiveEmbedder) ApplyConfig(ctx context.Context, cfg EmbedConfig, fromFile bool) error {
	prov := strings.ToLower(strings.TrimSpace(cfg.Provider))
	if prov == "" {
		prov = "auto"
	}
	cfg.Provider = prov
	src := "config"
	if !fromFile && prov == "auto" {
		src = "auto_detected"
	}

	switch prov {
	case "disabled", "none", "off":
		a.setBackend(cfg, src, nil, "", "", "", nil)
		return nil
	case "hash":
		dims := cfg.Dims
		if dims <= 0 {
			dims = defaultHashDims
		}
		h := NewHashEmbedder(dims)
		a.setBackend(cfg, src, h, "hash", h.ModelID(), "", nil)
		return nil
	case "auto":
		return a.tryAutoDetectLocked(ctx, cfg)
	default:
		baseURL := strings.TrimSpace(cfg.BaseURL)
		model := strings.TrimSpace(cfg.Model)
		apiKey := strings.TrimSpace(cfg.APIKey)
		if preset, ok := LookupProviderPreset(prov); ok {
			if baseURL == "" {
				baseURL = preset.BaseURL
			}
			if model == "" {
				model = preset.DefaultModel
			}
			if apiKey == "" && cfg.APIKeyRef == "" && preset.EnvKey != "" {
				apiKey = strings.TrimSpace(os.Getenv(preset.EnvKey))
			}
		}
		if apiKey == "" && cfg.APIKeyRef != "" {
			if resolved := a.resolveSecret(ctx, cfg.APIKeyRef); resolved != "" {
				apiKey = resolved
			}
		}
		if apiKey == "" {
			apiKey = strings.TrimSpace(os.Getenv("NEKTAR_EMBED_API_KEY"))
		}
		emb, err := NewOpenAICompatEmbedder(OpenAICompatConfig{
			Provider:           prov,
			BaseURL:            baseURL,
			Model:              model,
			APIKey:             apiKey,
			Dims:               cfg.Dims,
			AllowRemotePrivate: cfg.AllowRemotePrivate,
		})
		if err != nil {
			a.mu.Lock()
			a.cfg = cfg
			a.lastErr = err.Error()
			a.mu.Unlock()
			return err
		}
		a.setBackend(cfg, src, emb, emb.ProviderName(), model, baseURL, nil)
		return nil
	}
}

func (a *AdaptiveEmbedder) resolveSecret(ctx context.Context, ref string) string {
	ref = strings.TrimSpace(ref)
	if ref == "" {
		return ""
	}
	if strings.HasPrefix(ref, "env:") {
		return strings.TrimSpace(os.Getenv(strings.TrimSpace(strings.TrimPrefix(ref, "env:"))))
	}
	if a.secretResolver != nil {
		if val, err := a.secretResolver(ctx, ref); err == nil && strings.TrimSpace(val) != "" {
			return strings.TrimSpace(val)
		}
	}
	return ""
}

// TryAutoAttach re-probes local loopback engines when in `auto` mode and currently unattached (60s hot-upgrade).
// Returns true if a neural engine newly became active.
func (a *AdaptiveEmbedder) TryAutoAttach(ctx context.Context) bool {
	a.mu.RLock()
	cfg := a.cfg
	hasBackend := a.backend != nil
	a.mu.RUnlock()
	if hasBackend || (cfg.Provider != "" && cfg.Provider != "auto") {
		return false
	}
	_ = a.tryAutoDetectLocked(ctx, cfg)
	a.mu.RLock()
	nowActive := a.backend != nil
	a.mu.RUnlock()
	return nowActive
}

func (a *AdaptiveEmbedder) tryAutoDetectLocked(ctx context.Context, cfg EmbedConfig) error {
	a.mu.RLock()
	targets := append([]probeTarget(nil), a.probeTargets...)
	a.mu.RUnlock()

	detected := detectEnginesAt(ctx, targets)
	for _, eng := range detected {
		if eng.BestModel == "" {
			continue
		}
		emb, err := NewOpenAICompatEmbedder(OpenAICompatConfig{
			Provider:           eng.Provider,
			BaseURL:            eng.BaseURL,
			Model:              eng.BestModel,
			AllowRemotePrivate: cfg.AllowRemotePrivate,
		})
		if err == nil {
			a.setBackend(cfg, "auto_detected", emb, eng.Provider, eng.BestModel, eng.BaseURL, detected)
			return nil
		}
	}
	a.setBackend(cfg, "none", nil, "", "", "", detected)
	return nil
}

func (a *AdaptiveEmbedder) setBackend(cfg EmbedConfig, source string, emb Embedder, provider, model, baseURL string, detected []DetectedEngine) {
	a.mu.Lock()
	var prevModelID string
	if a.backend != nil {
		prevModelID = a.backend.ModelID()
	}
	a.cfg = cfg
	a.source = source
	a.backend = emb
	a.activeProvider = provider
	a.activeModel = model
	a.activeBaseURL = baseURL
	if detected != nil {
		a.detected = detected
	}
	a.consecutiveFails = 0
	a.circuitOpenUntil = time.Time{}
	a.lastErr = ""
	cb := a.onActivated
	var newModelID string
	if emb != nil {
		newModelID = emb.ModelID()
	}
	a.mu.Unlock()

	if cb != nil && newModelID != "" && newModelID != prevModelID {
		cb(newModelID)
	}
}

// Active reports whether a backend embedder is currently attached.
func (a *AdaptiveEmbedder) Active() bool {
	if a == nil {
		return false
	}
	a.mu.RLock()
	ok := a.backend != nil
	a.mu.RUnlock()
	return ok
}

func (a *AdaptiveEmbedder) ModelID() string {
	if a == nil {
		return ""
	}
	a.mu.RLock()
	b := a.backend
	a.mu.RUnlock()
	if b == nil {
		return ""
	}
	return b.ModelID()
}

func (a *AdaptiveEmbedder) Dims() int {
	if a == nil {
		return 0
	}
	a.mu.RLock()
	b := a.backend
	a.mu.RUnlock()
	if b == nil {
		return 0
	}
	return b.Dims()
}

func (a *AdaptiveEmbedder) IsLocal() bool {
	if a == nil {
		return false
	}
	a.mu.RLock()
	b := a.backend
	a.mu.RUnlock()
	return EmbedderIsLocal(b)
}

func (a *AdaptiveEmbedder) ProviderName() string {
	if a == nil {
		return ""
	}
	a.mu.RLock()
	p := a.activeProvider
	a.mu.RUnlock()
	return p
}

func (a *AdaptiveEmbedder) AllowsRemotePrivate() bool {
	if a == nil {
		return false
	}
	a.mu.RLock()
	allow := a.cfg.AllowRemotePrivate
	b := a.backend
	a.mu.RUnlock()
	if la, ok := b.(LocalityAware); ok {
		return la.AllowsRemotePrivate()
	}
	return allow
}

func (a *AdaptiveEmbedder) Embed(ctx context.Context, texts []string) ([][]float32, error) {
	return a.EmbedTyped(ctx, KindDocument, texts)
}

func (a *AdaptiveEmbedder) EmbedTyped(ctx context.Context, kind EmbedKind, texts []string) ([][]float32, error) {
	if a == nil {
		return nil, errors.New("vector: nil adaptive embedder")
	}
	a.mu.RLock()
	b := a.backend
	openUntil := a.circuitOpenUntil
	now := a.nowFn()
	a.mu.RUnlock()

	if b == nil {
		return nil, errors.New("vector: no active embedding provider")
	}
	if !openUntil.IsZero() && now.Before(openUntil) {
		return nil, fmt.Errorf("vector: embedding circuit open until %s", openUntil.Format(time.RFC3339))
	}
	vecs, err := EmbedWithKind(ctx, b, kind, texts)
	if err != nil {
		a.mu.Lock()
		a.consecutiveFails++
		a.lastErr = err.Error()
		if a.consecutiveFails >= cbFailureThreshold {
			a.circuitOpenUntil = a.nowFn().Add(cbOpenDuration)
		}
		a.mu.Unlock()
		return nil, err
	}
	a.mu.Lock()
	a.consecutiveFails = 0
	a.circuitOpenUntil = time.Time{}
	a.lastErr = ""
	a.mu.Unlock()
	return vecs, nil
}

// Status returns a snapshot of the embedder's live configuration, health, and detected local engines.
func (a *AdaptiveEmbedder) Status() EmbedStatus {
	if a == nil {
		return EmbedStatus{ConfiguredProvider: "disabled", Mode: "bm25_only", CircuitState: "inactive", Source: "none"}
	}
	a.mu.RLock()
	defer a.mu.RUnlock()

	st := EmbedStatus{
		ConfiguredProvider: a.cfg.Provider,
		Active:             a.backend != nil,
		Provider:           a.activeProvider,
		Model:              a.activeModel,
		BaseURL:            a.activeBaseURL,
		AllowRemotePrivate: a.cfg.AllowRemotePrivate,
		LastError:          a.lastErr,
		DetectedEngines:    append([]DetectedEngine(nil), a.detected...),
		Source:             a.source,
	}
	if st.ConfiguredProvider == "" {
		st.ConfiguredProvider = "auto"
	}
	if a.backend == nil {
		if st.ConfiguredProvider == "disabled" {
			st.Mode = "disabled"
		} else {
			st.Mode = "bm25_only"
		}
		st.CircuitState = "inactive"
		return st
	}
	st.ModelID = a.backend.ModelID()
	st.Dims = a.backend.Dims()
	st.IsLocal = EmbedderIsLocal(a.backend)
	st.PrivateSafe = st.IsLocal
	switch {
	case st.Provider == "hash" || strings.HasPrefix(st.ModelID, "nektar-hash-"):
		st.Mode = "hash"
	case st.IsLocal:
		st.Mode = "neural_local"
	default:
		st.Mode = "neural_remote"
	}
	now := a.nowFn()
	switch {
	case !a.circuitOpenUntil.IsZero() && now.Before(a.circuitOpenUntil):
		st.CircuitState = "open"
	case !a.circuitOpenUntil.IsZero() && !now.Before(a.circuitOpenUntil):
		st.CircuitState = "half_open"
	default:
		st.CircuitState = "closed"
	}
	return st
}

// RedactedConfig returns the persisted config without exposing any raw API key.
func (a *AdaptiveEmbedder) RedactedConfig() EmbedConfig {
	if a == nil {
		return EmbedConfig{Provider: "auto"}
	}
	a.mu.RLock()
	cfg := a.cfg
	a.mu.RUnlock()
	if cfg.APIKey != "" {
		cfg.APIKey = "***configured***"
	}
	return cfg
}
