package main

import (
	"net/netip"
	"testing"

	"github.com/kryptokrates/nektar/internal/hub"
)

func TestDEV04_StandaloneHubHeaderHandlerAndLanRelayCLI(t *testing.T) {
	// 1. Standalone Hub live-network tracker MUST wire HeaderHandler (/v1/tip, /v1/root/{h}, /v1/header/{id})
	//    AND accept loopback BRC-135 lane:http://127.0.0.1:9178 (Paper 008 §4).
	var hCfg hub.Config
	envMap := map[string]string{
		"NEKTAR_HEADERS_SOURCE": "lane:http://127.0.0.1:9178",
		"NEKTAR_CHAIN_SPEC":     "woc:test",
		"NEKTAR_SETTLE_SPEC":    "broadcaster:test",
	}
	if err := attachStandaloneHubTracker(&hCfg, "testnet", func(k string) string { return envMap[k] }); err != nil {
		t.Fatalf("attachStandaloneHubTracker with loopback BRC-135 lane failed: %v", err)
	}
	if hCfg.ChainTracker == nil {
		t.Fatal("expected ChainTracker to be attached on standalone testnet hub")
	}
	if hCfg.HeaderHandler == nil {
		t.Fatal("expected HeaderHandler to be attached on standalone testnet hub (DEV-04)")
	}

	// 2. --transport lan-relay parses --brc223-upstreams, --brc223-publish-ingress, --brc223-publish-source, and --brc223-allow.
	opts := parseHubRunOptsWithEnv([]string{
		"--transport", "lan-relay",
		"--brc223-udp", "127.0.0.20:18423",
		"--brc223-allow", "127.0.0.0/8,10.42.0.0/16",
		"--brc223-upstreams", "127.0.0.10:18423",
		"--brc223-publish", "127.0.0.20:18424",
		"--brc223-publish-ingress", "127.0.0.10:9175",
		"--brc223-publish-source", "127.0.0.20",
	}, func(string) string { return "" })
	allow, err := parseAllowCIDRsHelper(opts.fabricAllowCIDRs)
	if err != nil {
		t.Fatalf("parse allow CIDRs: %v", err)
	}
	lrCfg, err := buildLanRelayConfigFromOpts(opts, allow)
	if err != nil {
		t.Fatalf("buildLanRelayConfigFromOpts failed: %v", err)
	}
	if lrCfg == nil || len(lrCfg.Upstreams) != 1 || lrCfg.Upstreams[0] != netip.MustParseAddrPort("127.0.0.10:18423") {
		t.Fatalf("unexpected LanRelayConfig.Upstreams: %+v", lrCfg)
	}
	if len(lrCfg.PublishIngress) != 1 || lrCfg.PublishIngress[0] != "127.0.0.10:9175" || lrCfg.PublishSource != netip.MustParseAddr("127.0.0.20") {
		t.Fatalf("unexpected LanRelayConfig publish wiring: %+v", lrCfg)
	}

	// Missing upstreams on lan-relay must fail fast with actionable error.
	badOpts := parseHubRunOptsWithEnv([]string{"--transport", "lan-relay"}, func(string) string { return "" })
	if _, err := buildLanRelayConfigFromOpts(badOpts, nil); err == nil {
		t.Fatal("expected --transport lan-relay without --brc223-upstreams to fail")
	}
}

func parseAllowCIDRsHelper(csv string) ([]netip.Prefix, error) {
	var out []netip.Prefix
	for _, s := range splitCSV(csv) {
		p, err := netip.ParsePrefix(s)
		if err != nil {
			return nil, err
		}
		out = append(out, p)
	}
	return out, nil
}
