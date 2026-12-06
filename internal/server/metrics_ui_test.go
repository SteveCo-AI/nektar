package server

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/kryptokrates/nektar/internal/bstack"
	"github.com/kryptokrates/nektar/internal/chain"
	"github.com/kryptokrates/nektar/internal/discovery"
	"github.com/kryptokrates/nektar/internal/market"
	"github.com/kryptokrates/nektar/internal/memory"
	"github.com/kryptokrates/nektar/internal/store"
)

func TestMetricsSummaryAndHubTokenScrape(t *testing.T) {
	// Mock remote bare-origin hub serving /readyz publicly and /metrics behind Bearer auth.
	const wantTok = "hub-secret-metrics-token"
	mockHub := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/readyz":
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"status":"ready","version":"0.1.0","network":"memory","gaspPeers":1,"gaspLagSeconds":2,"gaspSyncErrors":0,"sseSubscribers":3,"topics":22,"lookups":9}`))
		case "/metrics":
			if r.Header.Get("Authorization") != "Bearer "+wantTok {
				w.WriteHeader(http.StatusForbidden)
				return
			}
			w.Header().Set("Content-Type", "text/plain; version=0.0.4")
			_, _ = w.Write([]byte(
				"# TYPE go_goroutines gauge\n" +
					"go_goroutines 42\n" +
					"go_memstats_heap_alloc_bytes 8388608\n" +
					"nektar_uptime_seconds 1234.5\n" +
					"nektar_disk_free_bytes 10737418240\n" +
					"nektar_disk_free_ratio 0.72\n" +
					"nektar_spv_tip_height 950000\n" +
					"nektar_records 17\n" +
					"nektar_journal_lines 99\n",
			))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer mockHub.Close()

	db, err := store.Open(":memory:")
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	defer func() { _ = db.Close() }()

	ctx := context.Background()
	port, err := chain.Open(ctx, chain.Config{Network: "memory", DataDir: t.TempDir()})
	if err != nil {
		t.Fatalf("chain.Open: %v", err)
	}
	defer func() { _ = port.Close() }()

	mem, err := memory.New(db, port, bstack.NewGroupRegistry(), bstack.NewMemoryObjectStore(), memory.Config{})
	if err != nil {
		t.Fatalf("memory.New: %v", err)
	}
	defer func() { _ = mem.Close() }()
	mkt := market.NewEngine(mem, market.DefaultPolicy())
	disc := discovery.New(mem, []string{mockHub.URL}, nil)
	app, err := NewApp(mem, mkt, Config{
		Discovery: disc,
	})
	if err != nil {
		t.Fatalf("NewApp: %v", err)
	}
	h := app.Handler()

	// 1. Before setting hub token: local metrics are populated and remote hub /readyz is visible with no_token.
	req1 := httptest.NewRequest(http.MethodGet, "/v1/metrics/summary", nil)
	rec1 := httptest.NewRecorder()
	h.ServeHTTP(rec1, req1)
	if rec1.Code != http.StatusOK {
		t.Fatalf("GET /v1/metrics/summary status=%d body=%s", rec1.Code, rec1.Body.String())
	}
	var sum1 metricsSummaryResponse
	if err := json.Unmarshal(rec1.Body.Bytes(), &sum1); err != nil {
		t.Fatalf("decode summary 1: %v", err)
	}
	if !sum1.OK || !strings.Contains(sum1.Local.RawText, "nektar_uptime_seconds") {
		t.Fatalf("expected local Prometheus metrics, got %+v", sum1.Local)
	}
	if len(sum1.Hubs) != 1 || !sum1.Hubs[0].Reachable || sum1.Hubs[0].MetricsStatus != "no_token" || sum1.Hubs[0].Topics != 22 {
		t.Fatalf("unexpected initial hub summary: %+v", sum1.Hubs)
	}

	// 2. Save hub Bearer token via POST /v1/metrics/hub-token and re-fetch summary -> live remote Prometheus stats!
	body, _ := json.Marshal(setHubMetricsTokenReq{URL: mockHub.URL, Token: wantTok})
	reqSet := httptest.NewRequest(http.MethodPost, "/v1/metrics/hub-token", bytes.NewReader(body))
	reqSet.Header.Set("Content-Type", "application/json")
	reqSet.Header.Set("X-Nektar-CSRF", "1")
	recSet := httptest.NewRecorder()
	h.ServeHTTP(recSet, reqSet)
	if recSet.Code != http.StatusOK {
		t.Fatalf("POST /v1/metrics/hub-token status=%d body=%s", recSet.Code, recSet.Body.String())
	}

	req2 := httptest.NewRequest(http.MethodGet, "/v1/metrics/summary", nil)
	rec2 := httptest.NewRecorder()
	h.ServeHTTP(rec2, req2)
	if rec2.Code != http.StatusOK {
		t.Fatalf("GET /v1/metrics/summary #2 status=%d body=%s", rec2.Code, rec2.Body.String())
	}
	var sum2 metricsSummaryResponse
	if err := json.Unmarshal(rec2.Body.Bytes(), &sum2); err != nil {
		t.Fatalf("decode summary 2: %v", err)
	}
	if len(sum2.Hubs) != 1 || sum2.Hubs[0].MetricsStatus != "live" || sum2.Hubs[0].SPVTipHeight != 950000 || sum2.Hubs[0].Records != 17 || sum2.Hubs[0].Goroutines != 42 {
		t.Fatalf("expected live scraped hub Prometheus stats, got %+v", sum2.Hubs)
	}
	if strings.Contains(rec2.Body.String(), wantTok) {
		t.Fatalf("hub bearer token leaked in /v1/metrics/summary response!")
	}
}
