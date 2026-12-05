package vector

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestDetectLocalOllamaRanksBgeM3AboveNomicAndMiniLM(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/tags" {
			http.NotFound(w, r)
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"models": []map[string]string{
				{"name": "llama3.2:latest"},
				{"name": "all-minilm:l6-v2"},
				{"name": "nomic-embed-text:latest"},
				{"name": "bge-m3:latest"},
			},
		})
	}))
	defer srv.Close()

	detected := detectEnginesAt(context.Background(), []probeTarget{
		{provider: "ollama", baseURL: srv.URL},
	})
	if len(detected) != 1 {
		t.Fatalf("expected 1 detected engine, got %d", len(detected))
	}
	if detected[0].BestModel != "bge-m3:latest" {
		t.Fatalf("expected bge-m3:latest ranked #1, got %q (all=%v)", detected[0].BestModel, detected[0].Models)
	}
	if len(detected[0].Models) != 3 {
		t.Fatalf("expected 3 embedding models (filtering out llama3.2), got %v", detected[0].Models)
	}
}

func TestOpenAICompatAsymmetricPrefixesAndDynamicDims(t *testing.T) {
	var seenInputs []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Model string   `json:"model"`
			Input []string `json:"input"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			t.Errorf("decode req: %v", err)
		}
		seenInputs = append(seenInputs, req.Input...)
		_ = json.NewEncoder(w).Encode(map[string]any{
			"embeddings": [][]float32{{0.6, 0.8, 0.0, 0.0}},
		})
	}))
	defer srv.Close()

	emb, err := NewOpenAICompatEmbedder(OpenAICompatConfig{
		Provider: "ollama",
		BaseURL:  srv.URL,
		Model:    "nomic-embed-text",
	})
	if err != nil {
		t.Fatal(err)
	}
	if !emb.IsLocal() {
		t.Fatal("expected loopback httptest server to report IsLocal() == true")
	}
	if _, err := emb.EmbedTyped(context.Background(), KindDocument, []string{"Kfz-Police"}); err != nil {
		t.Fatal(err)
	}
	if _, err := emb.EmbedTyped(context.Background(), KindQuery, []string{"Autoversicherung"}); err != nil {
		t.Fatal(err)
	}
	if len(seenInputs) != 2 || seenInputs[0] != "search_document: Kfz-Police" || seenInputs[1] != "search_query: Autoversicherung" {
		t.Fatalf("unexpected asymmetric prefixes: %#v", seenInputs)
	}
	if emb.Dims() != 4 {
		t.Fatalf("expected dynamically learned dims=4, got %d", emb.Dims())
	}
	// bge-m3 must NOT receive nomic/e5 prefixes
	if got := formatTextForModel("bge-m3", KindQuery, "Autoversicherung"); got != "Autoversicherung" {
		t.Fatalf("expected raw text for bge-m3, got %q", got)
	}
	if got := formatTextForModel("multilingual-e5-large", KindQuery, "Autoversicherung"); got != "query: Autoversicherung" {
		t.Fatalf("expected e5 query prefix, got %q", got)
	}
}

func TestAdaptiveEmbedderCircuitBreakerAndHotUpgrade(t *testing.T) {
	var failMode atomic.Bool
	var ready atomic.Bool
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/tags":
			if !ready.Load() {
				http.Error(w, "offline", http.StatusServiceUnavailable)
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"models": []map[string]string{{"name": "bge-m3"}},
			})
		case "/api/embed":
			if failMode.Load() {
				http.Error(w, "upstream down", http.StatusBadGateway)
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"embeddings": [][]float32{{1, 0, 0, 0}},
			})
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	now := time.Now()
	a := &AdaptiveEmbedder{
		baseDir:      t.TempDir(),
		probeTargets: []probeTarget{{provider: "ollama", baseURL: srv.URL}},
		nowFn:        func() time.Time { return now },
	}
	var activatedModel string
	a.SetOnActivated(func(m string) { activatedModel = m })

	// 1. Offline at boot -> stays bm25_only (no HashEmbedder pollution!)
	_ = a.ApplyConfig(context.Background(), EmbedConfig{Provider: "auto"}, false)
	if st := a.Status(); st.Active || st.Mode != "bm25_only" {
		t.Fatalf("expected inactive bm25_only when Ollama offline, got %+v", st)
	}

	// 2. Ollama comes online -> TryAutoAttach hot-upgrades to bge-m3 and fires callback!
	ready.Store(true)
	if !a.TryAutoAttach(context.Background()) {
		t.Fatal("expected TryAutoAttach to hot-upgrade to bge-m3")
	}
	if activatedModel != "http:bge-m3" || a.Status().Mode != "neural_local" {
		t.Fatalf("unexpected hot-upgrade state: model=%q status=%+v", activatedModel, a.Status())
	}

	// 3. 3 consecutive failures open circuit breaker -> 4th call fails fast without hitting server!
	failMode.Store(true)
	for range cbFailureThreshold {
		if _, err := a.Embed(context.Background(), []string{"test"}); err == nil {
			t.Fatal("expected embed error while failMode=true")
		}
	}
	if st := a.Status(); st.CircuitState != "open" {
		t.Fatalf("expected circuit open after %d failures, got %q", cbFailureThreshold, st.CircuitState)
	}
	if _, err := a.Embed(context.Background(), []string{"fast-fail"}); err == nil || !strings.Contains(err.Error(), "circuit open") {
		t.Fatalf("expected fast-fail circuit open error, got %v", err)
	}

	// 4. Advance clock past cbOpenDuration and restore server -> half-open probe recovers!
	now = now.Add(cbOpenDuration + time.Second)
	failMode.Store(false)
	if vecs, err := a.Embed(context.Background(), []string{"recovered"}); err != nil || len(vecs) != 1 {
		t.Fatalf("expected half-open recovery to succeed, got err=%v", err)
	}
	if st := a.Status(); st.CircuitState != "closed" {
		t.Fatalf("expected circuit closed after recovery, got %q", st.CircuitState)
	}
}

func TestEmbedConfigAtomicRoundTrip(t *testing.T) {
	dir := t.TempDir()
	want := EmbedConfig{
		Provider:           "openai",
		Model:              "text-embedding-3-small",
		APIKeyRef:          "bsecret://embed/api-key",
		AllowRemotePrivate: false,
	}
	if err := WriteEmbedConfig(dir, want); err != nil {
		t.Fatal(err)
	}
	got, ok, err := ReadEmbedConfig(dir)
	if err != nil || !ok {
		t.Fatalf("ReadEmbedConfig: ok=%v err=%v", ok, err)
	}
	if got.Provider != want.Provider || got.Model != want.Model || got.APIKeyRef != want.APIKeyRef || got.AllowRemotePrivate {
		t.Fatalf("config mismatch: got %+v want %+v", got, want)
	}
}

func TestContainerComposeSidecarHostRecognizedAsLocalPrivateSafe(t *testing.T) {
	// Outside container: single-label service host must NOT be treated as local (strict SSRF protection).
	t.Setenv("NEKTAR_CONTAINER", "")
	if isLocalEmbedHost("ollama") {
		t.Fatal("expected ollama not to be treated as local outside container")
	}
	// Inside Docker Compose (NEKTAR_CONTAINER=1): co-located `ollama` and `host.docker.internal` are local private-safe!
	t.Setenv("NEKTAR_CONTAINER", "1")
	emb, err := NewOpenAICompatEmbedder(OpenAICompatConfig{
		Provider: "ollama",
		BaseURL:  "http://ollama:11434",
		Model:    "bge-m3",
	})
	if err != nil {
		t.Fatalf("NewOpenAICompatEmbedder(http://ollama:11434): %v", err)
	}
	if !emb.IsLocal() || !EmbedderAllowsPrivate(emb) {
		t.Fatal("expected Docker Compose sidecar http://ollama:11434 to be local & private-safe")
	}
	if emb.Endpoint() != "http://ollama:11434/api/embed" {
		t.Fatalf("unexpected ollama endpoint: %q", emb.Endpoint())
	}
	// External dotted domain MUST STILL remain non-local even inside container!
	if isLocalEmbedHost("api.openai.com") {
		t.Fatal("expected external domain api.openai.com never to be local")
	}
}
