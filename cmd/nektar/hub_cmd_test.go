package main

import (
	"os"
	"path/filepath"
	"testing"
)

func TestParseHubRunOptsLightBSVEnvAlignment(t *testing.T) {
	t.Run("OVERLAY_PORT and OVERLAY_LISTEN and OVERLAY_CHAIN_NETWORK", func(t *testing.T) {
		env := map[string]string{
			"OVERLAY_LISTEN":        "0.0.0.0",
			"OVERLAY_PORT":          "8280",
			"OVERLAY_CHAIN_NETWORK": "test",
			"OVERLAY_GASP_PEERS":    "https://testnet.nektar.run",
		}
		opts := parseHubRunOptsWithEnv(nil, func(k string) string { return env[k] })
		if opts.addr != "0.0.0.0:8280" {
			t.Fatalf("expected addr 0.0.0.0:8280, got %q", opts.addr)
		}
		if opts.netName != "testnet" {
			t.Fatalf("expected netName testnet from OVERLAY_CHAIN_NETWORK=test, got %q", opts.netName)
		}
		if opts.sigVerifier != "decred" {
			t.Fatalf("expected default sigVerifier decred, got %q", opts.sigVerifier)
		}
		if len(opts.gaspPeers) != 1 || opts.gaspPeers[0] != "https://testnet.nektar.run" {
			t.Fatalf("unexpected gaspPeers: %v", opts.gaspPeers)
		}
	})

	t.Run("PaaS PORT fallback and OVERLAY_SIG_VERIFIER=sdk", func(t *testing.T) {
		env := map[string]string{
			"PORT":                  "8080",
			"OVERLAY_CHAIN_NETWORK": "all",
			"OVERLAY_SIG_VERIFIER":  "sdk",
		}
		opts := parseHubRunOptsWithEnv(nil, func(k string) string { return env[k] })
		if opts.addr != ":8080" {
			t.Fatalf("expected addr :8080 from PORT fallback, got %q", opts.addr)
		}
		if opts.netName != "regtest" {
			t.Fatalf("expected netName regtest from OVERLAY_CHAIN_NETWORK=all, got %q", opts.netName)
		}
		if opts.sigVerifier != "sdk" {
			t.Fatalf("expected sigVerifier sdk, got %q", opts.sigVerifier)
		}
	})

	t.Run("OVERLAY_ENV_FILE overrides process env", func(t *testing.T) {
		dir := t.TempDir()
		envPath := filepath.Join(dir, "overlay.env")
		content := "# LightBSV overlay env\nOVERLAY_PORT=9280\nOVERLAY_CHAIN_NETWORK=\"main\"\n"
		if err := os.WriteFile(envPath, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
		base := map[string]string{
			"OVERLAY_ENV_FILE": envPath,
			"OVERLAY_PORT":     "8280",
		}
		getter := loadOverlayEnvGetter(func(k string) string { return base[k] })
		opts := parseHubRunOptsWithEnv(nil, getter)
		if opts.addr != ":9280" {
			t.Fatalf("expected OVERLAY_ENV_FILE OVERLAY_PORT=9280, got %q", opts.addr)
		}
		if opts.netName != "main" {
			t.Fatalf("expected OVERLAY_ENV_FILE OVERLAY_CHAIN_NETWORK=main, got %q", opts.netName)
		}
	})
}
