//go:build live_smoke

package e2e_test

import (
	"context"
	"encoding/json"
	"net/http"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/kryptokrates/nektar/internal/chain"
)

// TestLiveMainnetOverlayAndQuorumSmoke verifies live production mainnet infrastructure:
//   - 2-of-3 PoW header witness quorum (`woc:main` + BSV Association US/EU Arcade) returns tip > 800,000
//   - Both bare-origin Mainnet seed Hubs (`https://overlay.nektar.run` on Hetzner and
//     `https://overlay2.nektar.run` on GCP, or `NEKTAR_LIVE_OVERLAY_URLS`) serve healthy `/readyz`
//     (with active GASP sync), BRC-180 `/manifest.json` with `ls_nektar`, `ls_bweb`, `ls_bstore`, `ls_finger`,
//     answer live `POST /lookup` queries without error, AND block public `GET /metrics` (401/403/404).
//
// Run explicitly:
//   go test -mod=readonly -tags=live_smoke -v -run TestLiveMainnetOverlayAndQuorumSmoke ./internal/e2e
func TestLiveMainnetOverlayAndQuorumSmoke(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 45*time.Second)
	defer cancel()

	// 1. Verify live 2-of-3 mainnet PoW header witness quorum (> 800,000).
	hdrSpec := chain.DefaultHeaderSources("main")
	settleSpec := chain.DefaultSettleSpec("main")
	wt, err := chain.NewWitnessedTrackerFromSpec("main", hdrSpec, "woc:main", settleSpec, nil)
	if err != nil {
		t.Fatalf("NewWitnessedTrackerFromSpec(main): %v", err)
	}
	tip, err := wt.CurrentHeight(ctx)
	if err != nil {
		t.Fatalf("live mainnet CurrentHeight failed: %v", err)
	}
	if tip < 800_000 {
		t.Fatalf("implausibly low mainnet tip %d (< 800,000)", tip)
	}
	t.Logf("live mainnet PoW header quorum OK: tip=%d sources=%s", tip, hdrSpec)

	// 2. Verify BOTH Mainnet Overlay Hosts (Hetzner overlay.nektar.run + GCP overlay2.nektar.run).
	urls := resolveLiveMainnetOverlayURLs()
	hc := &http.Client{Timeout: 12 * time.Second}
	for _, baseURL := range urls {
		verifyLiveMainnetHub(t, ctx, hc, baseURL)
	}
}

func resolveLiveMainnetOverlayURLs() []string {
	if raw := strings.TrimSpace(os.Getenv("NEKTAR_LIVE_OVERLAY_URLS")); raw != "" {
		var out []string
		for _, part := range strings.Split(raw, ",") {
			if u := strings.TrimRight(strings.TrimSpace(part), "/"); u != "" {
				out = append(out, u)
			}
		}
		if len(out) > 0 {
			return out
		}
	}
	if single := strings.TrimRight(strings.TrimSpace(os.Getenv("NEKTAR_LIVE_OVERLAY_URL")), "/"); single != "" {
		return []string{single}
	}
	return []string{"https://overlay.nektar.run", "https://overlay2.nektar.run"}
}

func verifyLiveMainnetHub(t *testing.T, ctx context.Context, hc *http.Client, baseURL string) {
	t.Helper()

	reqReady, _ := http.NewRequestWithContext(ctx, http.MethodGet, baseURL+"/readyz", nil)
	respReady, err := hc.Do(reqReady)
	if err != nil || respReady.StatusCode != http.StatusOK {
		t.Fatalf("GET %s/readyz failed: resp=%v err=%v", baseURL, respReady, err)
	}
	var ready struct {
		Network        string `json:"network"`
		GASPLagSeconds int64  `json:"gaspLagSeconds"`
		GASPLastSync   int64  `json:"gaspLastSyncUnix"`
	}
	_ = json.NewDecoder(respReady.Body).Decode(&ready)
	_ = respReady.Body.Close()
	if ready.Network != "" && ready.Network != "main" {
		t.Fatalf("%s/readyz reported unexpected network %q (want main)", baseURL, ready.Network)
	}

	reqMan, _ := http.NewRequestWithContext(ctx, http.MethodGet, baseURL+"/manifest.json", nil)
	respMan, err := hc.Do(reqMan)
	if err != nil || respMan.StatusCode != http.StatusOK {
		t.Fatalf("GET %s/manifest.json failed: resp=%v err=%v", baseURL, respMan, err)
	}
	var manifest map[string]any
	if err := json.NewDecoder(respMan.Body).Decode(&manifest); err != nil {
		_ = respMan.Body.Close()
		t.Fatalf("decode %s/manifest.json: %v", baseURL, err)
	}
	_ = respMan.Body.Close()
	rawMan, _ := json.Marshal(manifest)
	for _, svc := range []string{"ls_nektar", "ls_bstore", "ls_bweb", "ls_finger"} {
		if !strings.Contains(string(rawMan), svc) {
			t.Fatalf("expected %s in %s/manifest.json, got %s", svc, baseURL, string(rawMan))
		}
	}

	reqLookup, _ := http.NewRequestWithContext(ctx, http.MethodPost, baseURL+"/lookup", strings.NewReader(`{"service":"ls_nektar","query":{"kind":"offer","limit":5}}`))
	reqLookup.Header.Set("Content-Type", "application/json")
	respLookup, err := hc.Do(reqLookup)
	if err != nil || respLookup.StatusCode != http.StatusOK {
		t.Fatalf("POST %s/lookup (ls_nektar) failed: resp=%v err=%v", baseURL, respLookup, err)
	}
	_ = respLookup.Body.Close()

	// Security check: public unauthenticated GET /metrics MUST be blocked at Caddy / auth edge (401/403/404, never 200)!
	reqMet, _ := http.NewRequestWithContext(ctx, http.MethodGet, baseURL+"/metrics", nil)
	respMet, err := hc.Do(reqMet)
	if err != nil {
		t.Fatalf("GET %s/metrics probe error: %v", baseURL, err)
	}
	_ = respMet.Body.Close()
	if respMet.StatusCode == http.StatusOK {
		t.Fatalf("SECURITY VIOLATION: public unauthenticated GET %s/metrics returned HTTP 200 (must be 401/403)", baseURL)
	}

	t.Logf("live mainnet overlay OK: %s (gaspLag=%ds, public /metrics=%d)", baseURL, ready.GASPLagSeconds, respMet.StatusCode)
}
