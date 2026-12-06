package server

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/kryptokrates/nektar/internal/bstack"
	"github.com/kryptokrates/nektar/internal/chain"
	"github.com/kryptokrates/nektar/internal/market"
	"github.com/kryptokrates/nektar/internal/memory"
	"github.com/kryptokrates/nektar/internal/store"
)

func TestEmbedRESTStatusConfigAndReindex(t *testing.T) {
	t.Setenv("NEKTAR_HOME", t.TempDir())
	ctx := context.Background()

	// Mock local Ollama server returning deterministic vectors.
	ollama := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/embed":
			var req struct {
				Input []string `json:"input"`
			}
			_ = json.NewDecoder(r.Body).Decode(&req)
			embs := make([][]float32, len(req.Input))
			for i := range embs {
				embs[i] = []float32{0.8, 0.6, 0.0, 0.0}
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"embeddings": embs})
		default:
			http.NotFound(w, r)
		}
	}))
	defer ollama.Close()

	db, err := store.Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	port, err := chain.Open(ctx, chain.Config{Network: "memory", DataDir: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	defer port.Close()
	mem, err := memory.New(db, port, bstack.NewGroupRegistry(), bstack.NewMemoryObjectStore(), memory.Config{})
	if err != nil {
		t.Fatal(err)
	}
	defer mem.Close()
	if _, err := mem.Remember(ctx, memory.RememberInput{
		Shard:      "personal",
		Text:       "Meine Kfz-Police läuft bis Dezember",
		Public:     false,
		AutoAnchor: true,
	}); err != nil {
		t.Fatal(err)
	}
	eng := market.NewEngine(mem, market.DefaultPolicy())
	app, err := NewApp(mem, eng, Config{DataDir: t.TempDir(), OperatorToken: "op-secret", APIToken: "ag-secret"})
	if err != nil {
		t.Fatal(err)
	}
	h := app.Handler()

	// 1. GET /v1/embeddings/status before config -> bm25_only
	req := httptest.NewRequest(http.MethodGet, "/v1/embeddings/status", nil)
	req.Header.Set("Authorization", "Bearer ag-secret")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /v1/embeddings/status expected 200, got %d: %s", rec.Code, rec.Body.String())
	}

	// 2. Agent token MUST be rejected on POST /v1/embeddings/config (operator-only!)
	cfgBody, _ := json.Marshal(map[string]any{
		"provider": "ollama",
		"baseUrl":  ollama.URL,
		"model":    "bge-m3",
	})
	reqAg := httptest.NewRequest(http.MethodPost, "/v1/embeddings/config", bytes.NewReader(cfgBody))
	reqAg.Header.Set("Authorization", "Bearer ag-secret")
	recAg := httptest.NewRecorder()
	h.ServeHTTP(recAg, reqAg)
	if recAg.Code != http.StatusForbidden {
		t.Fatalf("expected 403 for agent token on POST /v1/embeddings/config, got %d", recAg.Code)
	}

	// 3. Operator configures local Ollama bge-m3 -> hot-activates!
	reqOp := httptest.NewRequest(http.MethodPost, "/v1/embeddings/config", bytes.NewReader(cfgBody))
	reqOp.Header.Set("Authorization", "Bearer op-secret")
	recOp := httptest.NewRecorder()
	h.ServeHTTP(recOp, reqOp)
	if recOp.Code != http.StatusOK {
		t.Fatalf("POST /v1/embeddings/config expected 200, got %d: %s", recOp.Code, recOp.Body.String())
	}

	// 4. Synchronous reindex embeds the pre-existing private fragment & returns 100% coverage!
	reqIdx := httptest.NewRequest(http.MethodPost, "/v1/embeddings/reindex", bytes.NewReader([]byte(`{"wait":true}`)))
	reqIdx.Header.Set("Authorization", "Bearer op-secret")
	recIdx := httptest.NewRecorder()
	h.ServeHTTP(recIdx, reqIdx)
	if recIdx.Code != http.StatusOK {
		t.Fatalf("POST /v1/embeddings/reindex expected 200, got %d: %s", recIdx.Code, recIdx.Body.String())
	}
	var rep struct {
		ModelID       string `json:"modelId"`
		EmbeddedTotal int    `json:"embeddedTotal"`
		EligibleTotal int    `json:"eligibleTotal"`
	}
	_ = json.Unmarshal(recIdx.Body.Bytes(), &rep)
	if rep.ModelID != "http:bge-m3" || rep.EmbeddedTotal < 1 || rep.EmbeddedTotal != rep.EligibleTotal {
		t.Fatalf("unexpected reindex report: %+v", rep)
	}
}
