package server

import (
	"bytes"
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/prometheus/common/expfmt"
	"github.com/prometheus/common/model"

	"github.com/kryptokrates/nektar/internal/bstack"
	"github.com/kryptokrates/nektar/internal/chain"
	"github.com/kryptokrates/nektar/internal/discovery"
	"github.com/kryptokrates/nektar/internal/hub"
	"github.com/kryptokrates/nektar/internal/market"
	"github.com/kryptokrates/nektar/internal/memory"
	"github.com/kryptokrates/nektar/internal/store"
)

func TestObservabilityMetricsFormatCountersAndIsolation(t *testing.T) {
	ctx := context.Background()
	db, err := store.Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = db.Close() }()

	port, err := chain.Open(ctx, chain.Config{Network: "memory", DataDir: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = port.Close() }()

	mem, err := memory.New(db, port, bstack.NewGroupRegistry(), bstack.NewMemoryObjectStore(), memory.Config{})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = mem.Close() }()

	hNode, err := hub.NewNode(hub.Config{
		Network: "memory",
		DataDir: t.TempDir(),
	})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = hNode.Close() }()

	mkt := market.NewEngine(mem, market.DefaultPolicy())
	disc := discovery.New(mem, nil, nil)
	broker := market.NewBroker(mem, mkt, disc, market.BrokerConfig{Hub: hNode})
	app, err := NewApp(mem, mkt, Config{
		Broker:    broker,
		Discovery: disc,
		Hub:       hNode,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer app.Close()

	// Simulate BBox relay call, SPV verification, GASP peer error, and reputation update through shared telemetry.
	broker.Telemetry().ObserveBBoxRelay(35*time.Millisecond, "ok")
	broker.Telemetry().ObserveBBoxRelay(120*time.Millisecond, "fallback")
	hNode.Telemetry().IncSPVVerification("valid")
	hNode.Telemetry().IncSPVVerification("invalid")
	hNode.Telemetry().IncGASPPeerError("overlay2.nektar.run")
	broker.Telemetry().IncReputationUpdate()

	// 1. Direct loopback scrape on server GET /metrics succeeds and parses cleanly via Prometheus expfmt.
	req := httptest.NewRequest(http.MethodGet, "http://127.0.0.1:18430/metrics", nil)
	req.RemoteAddr = "127.0.0.1:54321"
	req.Host = "127.0.0.1:18430"
	rec := httptest.NewRecorder()
	app.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /metrics (loopback) status=%d body=%s", rec.Code, rec.Body.String())
	}

	parser := expfmt.NewTextParser(model.UTF8Validation)
	mfs, err := parser.TextToMetricFamilies(bytes.NewReader(rec.Body.Bytes()))
	if err != nil {
		t.Fatalf("server GET /metrics failed Prometheus expfmt parse: %v\n%s", err, rec.Body.String())
	}

	requiredMetrics := []string{
		"nektar_wallet_utxo_count",
		"nektar_wallet_confirmed_sats",
		"nektar_wallet_pending_sats",
		"nektar_postage_tree_depth",
		"nektar_sweep_errors_total",
		"nektar_gasp_sync_lag_seconds",
		"nektar_gasp_peer_errors_total",
		"nektar_hub_active_subscriptions",
		"nektar_bbox_relay_latency_seconds",
		"nektar_bbox_delivery_total",
		"nektar_spv_verifications_total",
		"nektar_reputation_updates_total",
	}
	for _, name := range requiredMetrics {
		mf, ok := mfs[name]
		if !ok {
			t.Errorf("server /metrics missing metric family %q", name)
			continue
		}
		for _, m := range mf.GetMetric() {
			hasNet := false
			for _, lp := range m.GetLabel() {
				if lp.GetName() == "network" && lp.GetValue() == "regtest" {
					hasNet = true
				}
			}
			if !hasNet {
				t.Errorf("metric %q missing network=\"regtest\" label", name)
			}
		}
	}

	// Verify exact counter increments from simulated BBox + SPV + reputation events.
	if got := mfs["nektar_bbox_relay_latency_seconds"].GetMetric()[0].GetHistogram().GetSampleCount(); got != 2 {
		t.Fatalf("nektar_bbox_relay_latency_seconds sample_count=%d want 2", got)
	}
	if got := mfs["nektar_reputation_updates_total"].GetMetric()[0].GetCounter().GetValue(); got != 1 {
		t.Fatalf("nektar_reputation_updates_total=%g want 1", got)
	}
	body := rec.Body.String()
	for _, want := range []string{
		`nektar_bbox_delivery_total{network="regtest",status="ok"} 1`,
		`nektar_bbox_delivery_total{network="regtest",status="fallback"} 1`,
		`nektar_spv_verifications_total{network="regtest",result="valid"} 1`,
		`nektar_spv_verifications_total{network="regtest",result="invalid"} 1`,
		`nektar_gasp_peer_errors_total{network="regtest",peer="overlay2.nektar.run"} 1`,
	} {
		if !strings.Contains(body, want) {
			t.Errorf("server /metrics missing expected line %q", want)
		}
	}

	// 2. Non-loopback / proxied public request to server GET /metrics MUST be rejected with 403.
	pubReq := httptest.NewRequest(http.MethodGet, "https://nektar.run/metrics", nil)
	pubReq.RemoteAddr = "127.0.0.1:54321"
	pubReq.Header.Set("X-Forwarded-For", "203.0.113.42")
	pubRec := httptest.NewRecorder()
	app.Handler().ServeHTTP(pubRec, pubReq)
	if pubRec.Code != http.StatusForbidden {
		t.Fatalf("proxied unauthenticated GET /metrics status=%d want 403", pubRec.Code)
	}

	// 3. Standalone Hub GET /metrics parses cleanly via expfmt and also rejects proxied requests.
	hubReq := httptest.NewRequest(http.MethodGet, "http://127.0.0.1:18432/metrics", nil)
	hubReq.RemoteAddr = "127.0.0.1:54322"
	hubReq.Host = "127.0.0.1:18432"
	hubRec := httptest.NewRecorder()
	hNode.Handler().ServeHTTP(hubRec, hubReq)
	if hubRec.Code != http.StatusOK {
		t.Fatalf("hub GET /metrics status=%d body=%s", hubRec.Code, hubRec.Body.String())
	}
	hubParser := expfmt.NewTextParser(model.UTF8Validation)
	if _, err := hubParser.TextToMetricFamilies(bytes.NewReader(hubRec.Body.Bytes())); err != nil {
		t.Fatalf("hub GET /metrics failed Prometheus expfmt parse: %v\n%s", err, hubRec.Body.String())
	}

	hubPubReq := httptest.NewRequest(http.MethodGet, "https://overlay.nektar.run/metrics", nil)
	hubPubReq.RemoteAddr = "127.0.0.1:54322"
	hubPubReq.Header.Set("X-Forwarded-For", "203.0.113.42")
	hubPubRec := httptest.NewRecorder()
	hNode.Handler().ServeHTTP(hubPubRec, hubPubReq)
	if hubPubRec.Code != http.StatusForbidden {
		t.Fatalf("hub proxied unauthenticated GET /metrics status=%d want 403", hubPubRec.Code)
	}
}

func TestObservabilityCaddyBlocksPublicMetricsRoutes(t *testing.T) {
	files := []string{
		filepath.Join("..", "..", "deploy", "iac", "templates", "Caddyfile.hetzner"),
		filepath.Join("..", "..", "deploy", "iac", "templates", "Caddyfile.gcp"),
	}
	for _, f := range files {
		raw, err := os.ReadFile(f)
		if err != nil {
			t.Fatalf("read %s: %v", f, err)
		}
		txt := string(raw)
		if !strings.Contains(txt, "/metrics") || !strings.Contains(txt, "/metrics/*") || !strings.Contains(txt, "403") {
			t.Fatalf("%s must explicitly block /metrics and /metrics/* with 403 on public routes", f)
		}
		if !strings.Contains(txt, "/admin") || !strings.Contains(txt, "/admin/*") {
			t.Fatalf("%s must explicitly block /admin and /admin/* with 403 on public routes", f)
		}
	}
}
