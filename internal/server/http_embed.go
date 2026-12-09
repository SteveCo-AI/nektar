package server

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/kryptokrates/nektar/internal/bstack"
	"github.com/kryptokrates/nektar/internal/core"
	"github.com/kryptokrates/nektar/internal/vector"
)

func (a *App) registerEmbedRoutes(mux *http.ServeMux) {
	mux.Handle("GET /v1/embeddings/status", a.withAuth(http.HandlerFunc(a.handleEmbedStatus)))
	mux.Handle("POST /v1/embeddings/config", a.withOperatorAuth(http.HandlerFunc(a.handleEmbedConfig)))
	mux.Handle("POST /v1/embeddings/reindex", a.withOperatorAuth(http.HandlerFunc(a.handleEmbedReindex)))
	mux.Handle("POST /v1/embeddings/pull", a.withOperatorAuth(http.HandlerFunc(a.handleEmbedPull)))
}

func (a *App) embedSecretResolver() vector.SecretResolver {
	return func(ctx context.Context, ref string) (string, error) {
		if a.mem == nil || a.mem.DB() == nil || a.mem.Chain() == nil || a.mem.Chain().BRC100Wallet() == nil {
			return "", errors.New("bsecret vault unavailable")
		}
		raw, err := bstack.ResolveBsecretURI(ctx, a.mem.DB(), a.mem.Chain().BRC100Wallet(), a.cfg.HTTPClient, ref)
		return strings.TrimSpace(string(raw)), err
	}
}

func (a *App) handleEmbedStatus(w http.ResponseWriter, r *http.Request) {
	if a.mem == nil {
		writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": "memory service unavailable"})
		return
	}
	snap := a.mem.EmbeddingStatus(r.Context())
	// Refresh local engine list on explicit ?probe=1 (used by Settings UI and `nektar embed status`).
	if r.URL.Query().Get("probe") == "1" || len(snap.DetectedEngines) == 0 {
		if a.mem.Chain() == nil || a.mem.Chain().Network() != "memory" {
			pCtx, cancel := context.WithTimeout(r.Context(), 1200*time.Millisecond)
			snap.DetectedEngines = vector.DetectLocalEngines(pCtx)
			cancel()
		}
	}
	writeJSON(w, http.StatusOK, snap)
}

func (a *App) embedConfigBaseDir() string {
	return vector.EmbedConfigBaseDir(a.cfg.DataDir)
}

func (a *App) handleEmbedConfig(w http.ResponseWriter, r *http.Request) {
	if a.mem == nil {
		writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": "memory service unavailable"})
		return
	}
	var cfg vector.EmbedConfig
	if err := json.NewDecoder(io.LimitReader(r.Body, 32<<10)).Decode(&cfg); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid embed config JSON: " + err.Error()})
		return
	}
	cfg.Provider = strings.ToLower(strings.TrimSpace(cfg.Provider))
	if cfg.Provider == "" {
		cfg.Provider = "auto"
	}
	baseDir := a.embedConfigBaseDir()
	// Preserve existing stored API key if caller sent masked sentinel or omitted key while keeping same provider.
	if cfg.APIKey == "***configured***" || cfg.APIKey == "" {
		if existing, ok, err := vector.ReadEmbedConfig(baseDir); err == nil && ok && existing.Provider == cfg.Provider && existing.APIKey != "" {
			cfg.APIKey = existing.APIKey
		}
	}
	if err := vector.WriteEmbedConfig(baseDir, cfg); err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "persist embed.json: " + err.Error()})
		return
	}
	ae, ok := a.mem.HybridEmbedder().(*vector.AdaptiveEmbedder)
	if !ok || ae == nil {
		ae = vector.NewAdaptiveEmbedder(r.Context(), baseDir, a.embedSecretResolver())
		a.mem.SetHybridEmbedder(ae)
	}
	if err := ae.ApplyConfig(r.Context(), cfg, true); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	a.mem.ResetVectorIndexCache()
	if ae.Active() {
		_, _ = a.mem.TriggerEmbeddingBackfill(r.Context(), false, false)
	}
	a.BroadcastDashboardEvent("embed_updated")
	writeJSON(w, http.StatusOK, a.mem.EmbeddingStatus(r.Context()))
}

func (a *App) handleEmbedReindex(w http.ResponseWriter, r *http.Request) {
	if a.mem == nil {
		writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": "memory service unavailable"})
		return
	}
	var in struct {
		Wait  bool `json:"wait"`
		Prune bool `json:"prune"`
	}
	if r.Body != nil {
		_ = json.NewDecoder(io.LimitReader(r.Body, 8<<10)).Decode(&in)
	}
	rep, err := a.mem.TriggerEmbeddingBackfill(r.Context(), in.Wait, in.Prune)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	a.BroadcastDashboardEvent("embed_updated")
	writeJSON(w, http.StatusOK, rep)
}

var allowedOllamaPullModels = map[string]bool{
	"bge-m3":                 true,
	"nomic-embed-text":       true,
	"mxbai-embed-large":      true,
	"snowflake-arctic-embed": true,
	"all-minilm":             true,
}

func (a *App) handleEmbedPull(w http.ResponseWriter, r *http.Request) {
	if a.mem == nil {
		writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": "memory service unavailable"})
		return
	}
	var in struct {
		Model   string `json:"model"`
		BaseURL string `json:"baseUrl"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 8<<10)).Decode(&in); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	model := strings.ToLower(strings.TrimSpace(in.Model))
	if model == "" {
		model = "bge-m3"
	}
	if !allowedOllamaPullModels[model] {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "unsupported model for 1-click pull (allowed: bge-m3, nomic-embed-text, mxbai-embed-large, snowflake-arctic-embed, all-minilm)"})
		return
	}
	baseURL := strings.TrimSpace(in.BaseURL)
	if baseURL == "" {
		baseURL = vector.DefaultOllamaURL
	}
	if !core.IsLoopbackEndpointURL(baseURL) {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "Ollama pull is restricted to loopback URLs"})
		return
	}
	if err := vector.PullOllamaModel(r.Context(), baseURL, model, nil); err != nil {
		writeJSON(w, http.StatusBadGateway, map[string]string{"error": err.Error()})
		return
	}
	cfg := vector.EmbedConfig{
		Provider: "ollama",
		BaseURL:  baseURL,
		Model:    model,
	}
	baseDir := a.embedConfigBaseDir()
	if err := vector.WriteEmbedConfig(baseDir, cfg); err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "persist embed.json: " + err.Error()})
		return
	}
	ae, ok := a.mem.HybridEmbedder().(*vector.AdaptiveEmbedder)
	if !ok || ae == nil {
		ae = vector.NewAdaptiveEmbedder(r.Context(), baseDir, a.embedSecretResolver())
		a.mem.SetHybridEmbedder(ae)
	}
	if err := ae.ApplyConfig(r.Context(), cfg, true); err != nil {
		writeJSON(w, http.StatusBadGateway, map[string]string{"error": err.Error()})
		return
	}
	a.mem.ResetVectorIndexCache()
	_, _ = a.mem.TriggerEmbeddingBackfill(r.Context(), false, false)
	a.BroadcastDashboardEvent("embed_updated")
	writeJSON(w, http.StatusOK, a.mem.EmbeddingStatus(r.Context()))
}
