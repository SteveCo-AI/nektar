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
//   - Bare-origin mainnet seed Hub (`NEKTAR_LIVE_OVERLAY_URL` or `https://overlay.nektar.run`) serves
//     healthy `/readyz`, BRC-180 `/manifest.json` with `ls_nektar`, `ls_bweb`, `ls_bstore`, `ls_finger`,
//     and answers live `POST /lookup` queries without error.
//
// Run explicitly once DNS & Caddy are live:
//   go test -mod=readonly -tags=live_smoke -v -run TestLiveMainnetOverlayAndQuorumSmoke ./internal/e2e
func TestLiveMainnetOverlayAndQuorumSmoke(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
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

	// 2. Verify live bare-origin Mainnet Overlay Host (/readyz + BRC-180 /manifest.json + POST /lookup).
	baseURL := strings.TrimRight(strings.TrimSpace(os.Getenv("NEKTAR_LIVE_OVERLAY_URL")), "/")
	if baseURL == "" {
		baseURL = "https://overlay.nektar.run"
	}
	hc := &http.Client{Timeout: 10 * time.Second}

	reqReady, _ := http.NewRequestWithContext(ctx, http.MethodGet, baseURL+"/readyz", nil)
	respReady, err := hc.Do(reqReady)
	if err != nil || respReady.StatusCode != http.StatusOK {
		t.Fatalf("GET %s/readyz failed: resp=%v err=%v", baseURL, respReady, err)
	}
	_ = respReady.Body.Close()

	reqMan, _ := http.NewRequestWithContext(ctx, http.MethodGet, baseURL+"/manifest.json", nil)
	respMan, err := hc.Do(reqMan)
	if err != nil || respMan.StatusCode != http.StatusOK {
		t.Fatalf("GET %s/manifest.json failed: resp=%v err=%v", baseURL, respMan, err)
	}
	var manifest map[string]any
	if err := json.NewDecoder(respMan.Body).Decode(&manifest); err != nil {
		_ = respMan.Body.Close()
		t.Fatalf("decode /manifest.json: %v", err)
	}
	_ = respMan.Body.Close()
	rawMan, _ := json.Marshal(manifest)
	for _, svc := range []string{"ls_nektar", "ls_bstore", "ls_bweb", "ls_finger"} {
		if !strings.Contains(string(rawMan), svc) {
			t.Fatalf("expected %s in %s/manifest.json, got %s", svc, baseURL, string(rawMan))
		}
	}

	reqLookup, _ := http.NewRequestWithContext(ctx, http.MethodPost, baseURL+"/lookup", strings.NewReader(`{"service":"ls_nektar","query":{"class":"live","limit":5}}`))
	reqLookup.Header.Set("Content-Type", "application/json")
	respLookup, err := hc.Do(reqLookup)
	if err != nil || respLookup.StatusCode != http.StatusOK {
		t.Fatalf("POST %s/lookup (ls_nektar) failed: resp=%v err=%v", baseURL, respLookup, err)
	}
	_ = respLookup.Body.Close()
	t.Logf("live mainnet overlay OK: %s", baseURL)
}
