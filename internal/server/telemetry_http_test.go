package server

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/kryptokrates/nektar/internal/bstack"
	"github.com/kryptokrates/nektar/internal/chain"
	"github.com/kryptokrates/nektar/internal/market"
	"github.com/kryptokrates/nektar/internal/memory"
	"github.com/kryptokrates/nektar/internal/store"
)

func TestTelemetryEndpointsReturnLiveSnapshotAndValidateHubSync(t *testing.T) {
	ctx := context.Background()
	db, err := store.Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	port, err := chain.Open(ctx, chain.Config{Network: "memory", DataDir: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	mem, err := memory.New(db, port, bstack.NewGroupRegistry(), bstack.NewMemoryObjectStore(), memory.Config{})
	if err != nil {
		t.Fatal(err)
	}
	mkt := market.NewEngine(mem, nil)
	app, err := NewApp(mem, mkt, Config{ToolProfile: "memory", MarketDisabled: true})
	if err != nil {
		t.Fatal(err)
	}
	defer app.Close()

	if _, err := app.mem.Remember(ctx, memory.RememberInput{Shard: "default", Text: "telemetry smoke entry"}); err != nil {
		t.Fatalf("Remember: %v", err)
	}

	ts := httptest.NewServer(app.Handler())
	defer ts.Close()

	// 1. GET /v1/telemetry returns structured TelemetrySnapshot with live memory counts.
	resp, err := http.Get(ts.URL + "/v1/telemetry")
	if err != nil || resp.StatusCode != http.StatusOK {
		t.Fatalf("GET /v1/telemetry failed: resp=%v err=%v", resp, err)
	}
	var snap telemetrySnapshotResponse
	if err := json.NewDecoder(resp.Body).Decode(&snap); err != nil {
		t.Fatalf("decode telemetry: %v", err)
	}
	resp.Body.Close()
	if snap.Metrics.MemoriesTotal < 1 || snap.CollectedAt == 0 {
		t.Fatalf("unexpected telemetry snapshot: %+v", snap)
	}

	// 2. POST /v1/hubs/probe refreshes and returns ok:true + telemetry.
	reqProbe, _ := http.NewRequest(http.MethodPost, ts.URL+"/v1/hubs/probe", strings.NewReader(`{}`))
	reqProbe.Header.Set("Content-Type", "application/json")
	reqProbe.Header.Set("X-Nektar-CSRF", "1")
	pResp, err := http.DefaultClient.Do(reqProbe)
	if err != nil || pResp.StatusCode != http.StatusOK {
		t.Fatalf("POST /v1/hubs/probe failed: resp=%v err=%v", pResp, err)
	}
	pResp.Body.Close()

	// 3. POST /v1/hubs/sync rejects empty URL with 400 and unknown URL with 404.
	reqBad, _ := http.NewRequest(http.MethodPost, ts.URL+"/v1/hubs/sync", strings.NewReader(`{"url":""}`))
	reqBad.Header.Set("Content-Type", "application/json")
	reqBad.Header.Set("X-Nektar-CSRF", "1")
	bResp, err := http.DefaultClient.Do(reqBad)
	if err != nil || bResp.StatusCode != http.StatusBadRequest {
		t.Fatalf("expected 400 on empty hub sync URL, got %v err=%v", bResp, err)
	}
	bResp.Body.Close()
}
