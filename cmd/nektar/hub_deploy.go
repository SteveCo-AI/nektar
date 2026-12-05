package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"github.com/kryptokrates/nektar/internal/chain"
	"github.com/kryptokrates/nektar/internal/server"
)

const embeddedHubComposeYAML = `services:
  nektar-hub:
    image: ghcr.io/kryptokrates/nektar:v0.1.2
    restart: unless-stopped
    env_file:
      - .env
    ports:
      - "${NEKTAR_HUB_PORT:-18421}:${NEKTAR_HUB_PORT:-18421}"
    volumes:
      - ./data:/data
    command: ["hub", "run", "--listen", "0.0.0.0:${NEKTAR_HUB_PORT:-18421}", "--data-dir", "/data"]
`

type hubUpConfig struct {
	hubDir         string
	net            string
	domain         string
	publicEndpoint string
	gaspPeers      string
	bdnsZones      string
	bwebSites      string
	bsecretCrypts  string
	borgHalls      string
	prices         string
	termsListen    string
	useDocker      bool
	hubPort        string
	dry            bool
	noJoin         bool
}

func httpGetWithContext(hc *http.Client, targetURL string) (*http.Response, error) {
	req, err := http.NewRequestWithContext(context.Background(), http.MethodGet, targetURL, nil)
	if err != nil {
		return nil, err
	}
	return hc.Do(req)
}

func parseHubUpConfig(args []string) (hubUpConfig, error) {
	fs := flag.NewFlagSet("hub up", flag.ExitOnError)
	domainFlag := fs.String("domain", "", "Public bare domain (serves LightBSV BRC-180 /manifest.json + /submit + /lookup)")
	pubEndpoint := fs.String("public-endpoint", os.Getenv("NEKTAR_PUBLIC_ENDPOINT"), "Optional host:port for zero-DNS nektar://pub/<pubkey>@<host:port>")
	gaspPeers := fs.String("gasp-peers", os.Getenv("OVERLAY_GASP_PEERS"), "Comma-separated sibling bare origins for BRC-88 GASP + Replayer catch-up")
	bdnsZones := fs.String("bdns-zone", os.Getenv("BDNS_ZONES"), "Comma-separated 64-hex LightBSV bdns zone/origin IDs")
	bwebSites := fs.String("bweb-site", os.Getenv("BWEB_SITES"), "Comma-separated 64-hex LightBSV bweb site IDs")
	bsecretCrypts := fs.String("bsecret-crypts", os.Getenv("BSECRET_CRYPTS"), "Comma-separated LightBSV bsecret crypt IDs (<name>_<10letters>)")
	borgHalls := fs.String("borg-halls", os.Getenv("BORG_HALLS"), "Comma-separated LightBSV borg hall IDs (<name>_<10letters>)")
	prices := fs.String("prices", os.Getenv("NEKTAR_PRICES"), "Optional NEKTAR_PRICES for termsroute (e.g. history=5,export=20)")
	termsListen := fs.String("terms-listen", os.Getenv("NEKTAR_LISTEN"), "Optional NEKTAR_LISTEN for priced termsroute.Front (e.g. :18422)")
	portFlag := fs.String("port", envOr("NEKTAR_HUB_PORT", "18421"), "Bare-origin HTTP port")
	dockerMode := fs.Bool("docker", false, "Deploy via Docker Compose instead of default zero-Docker native binary mode")
	nativeMode := fs.Bool("native", true, "Zero-Docker native binary mode (default)")
	netFlag := fs.String("network", envOr("NEKTAR_NETWORK", "testnet"), "Network (testnet|main)")
	mainnetShort := fs.Bool("mainnet", false, "Shorthand for --network main (requires --confirm I_UNDERSTAND)")
	confirm := fs.String("confirm", os.Getenv("NEKTAR_MAINNET_CONFIRM"), "Required I_UNDERSTAND for mainnet")
	hubDir := fs.String("dir", defaultHubDir(), "Host directory")
	dry := fs.Bool("dry", false, "Write .env + systemd unit / compose.yaml without starting process")
	noJoin := fs.Bool("no-join", false, "Skip auto-joining local agent to this bare origin")
	_ = fs.Parse(args)

	if *mainnetShort {
		*netFlag = "main"
	}
	useDocker := *dockerMode
	fs.Visit(func(f *flag.Flag) {
		if f.Name == "native" && !*nativeMode {
			useDocker = true
		}
	})

	net := strings.ToLower(strings.TrimSpace(*netFlag))
	if net == "mainnet" {
		net = "main"
	}
	if net != "testnet" && net != "main" {
		return hubUpConfig{}, fmt.Errorf("--network must be testnet|main, got %q", net)
	}
	if net == "main" && *confirm != "I_UNDERSTAND" {
		return hubUpConfig{}, errors.New("refusing mainnet overlay host without --confirm I_UNDERSTAND")
	}

	hubPort := strings.TrimSpace(*portFlag)
	if hubPort == "" {
		hubPort = "18421"
	}
	return hubUpConfig{
		hubDir:         *hubDir,
		net:            net,
		domain:         normalizeHubDomain(*domainFlag),
		publicEndpoint: strings.TrimSpace(*pubEndpoint),
		gaspPeers:      strings.TrimSpace(*gaspPeers),
		bdnsZones:      strings.TrimSpace(*bdnsZones),
		bwebSites:      strings.TrimSpace(*bwebSites),
		bsecretCrypts:  strings.TrimSpace(*bsecretCrypts),
		borgHalls:      strings.TrimSpace(*borgHalls),
		prices:         strings.TrimSpace(*prices),
		termsListen:    strings.TrimSpace(*termsListen),
		useDocker:      useDocker,
		hubPort:        hubPort,
		dry:            *dry,
		noJoin:         *noJoin,
	}, nil
}

func normalizeHubDomain(raw string) string {
	d := strings.TrimSpace(raw)
	d = strings.TrimPrefix(strings.TrimPrefix(d, "https://"), "http://")
	if idx := strings.IndexByte(d, '/'); idx >= 0 {
		d = d[:idx]
	}
	return d
}

func writeHubComposeFile(composeDst string) error {
	if local := locateLocalHubDeployDir(); local != "" {
		raw, err := os.ReadFile(filepath.Join(local, "compose.yaml"))
		if err != nil {
			return err
		}
		return os.WriteFile(composeDst, raw, 0o644)
	}
	return os.WriteFile(composeDst, []byte(embeddedHubComposeYAML), 0o644)
}

func prepareHubEnvFile(cfg hubUpConfig) (envPath, envText string, profiles []string, err error) {
	envPath = filepath.Join(cfg.hubDir, ".env")
	if raw, rErr := os.ReadFile(envPath); rErr == nil {
		envText = string(raw)
	}
	envText = upsertEnvKV(envText, "NEKTAR_NETWORK", cfg.net)
	envText = upsertEnvKV(envText, "NEKTAR_HUB_PORT", cfg.hubPort)
	if cfg.bdnsZones != "" {
		envText = upsertEnvKV(envText, "BDNS_ZONES", cfg.bdnsZones)
	}
	if cfg.bwebSites != "" {
		envText = upsertEnvKV(envText, "BWEB_SITES", cfg.bwebSites)
	}
	if cfg.bsecretCrypts != "" {
		envText = upsertEnvKV(envText, "BSECRET_CRYPTS", cfg.bsecretCrypts)
	}
	if cfg.borgHalls != "" {
		envText = upsertEnvKV(envText, "BORG_HALLS", cfg.borgHalls)
	}
	if cfg.prices != "" {
		envText = upsertEnvKV(envText, "NEKTAR_PRICES", cfg.prices)
	}
	if cfg.termsListen != "" {
		envText = upsertEnvKV(envText, "NEKTAR_LISTEN", cfg.termsListen)
	}

	seedPeer := "https://testnet.nektar.run"
	if cfg.net == "main" {
		seedPeer = "https://overlay.nektar.run"
		envText = upsertEnvKV(envText, "NEKTAR_MAINNET_CONFIRM", "I_UNDERSTAND")
		envText = upsertEnvKV(envText, "NEKTAR_HEADERS_SOURCE", chain.DefaultHubHeaderSources("main"))
		envText = upsertEnvKV(envText, "NEKTAR_SETTLE_SPEC", chain.DefaultSettleSpec("main"))
	} else {
		envText = upsertEnvKV(envText, "NEKTAR_HEADERS_SOURCE", chain.DefaultHubHeaderSources("testnet"))
		envText = upsertEnvKV(envText, "NEKTAR_SETTLE_SPEC", chain.DefaultSettleSpec("testnet"))
	}
	if cfg.gaspPeers != "" {
		envText = upsertEnvKV(envText, "OVERLAY_GASP_PEERS", cfg.gaspPeers)
	} else if !hasEnvKey(envText, "OVERLAY_GASP_PEERS") {
		envText = upsertEnvKV(envText, "OVERLAY_GASP_PEERS", seedPeer)
	}
	if !hasEnvKey(envText, "OVERLAY_GASP_INTERVAL_SECONDS") {
		// DEV-06 (Paper 006 §4.3 & Paper 008 §6): GASP is for boot/offline gap catch-up, not 60s steady-state polling.
		envText = upsertEnvKV(envText, "OVERLAY_GASP_INTERVAL_SECONDS", "0")
	}
	if !hasEnvKey(envText, "NEKTAR_HUB_BRC223_UDP") {
		envText = upsertEnvKV(envText, "NEKTAR_HUB_BRC223_UDP", "127.0.0.1:18423")
	}
	if !hasEnvKey(envText, "NEKTAR_FABRIC_ALLOW_CIDRS") {
		envText = upsertEnvKV(envText, "NEKTAR_FABRIC_ALLOW_CIDRS", "127.0.0.0/8,::1/128")
	}
	if cfg.domain != "" {
		envText = upsertEnvKV(envText, "NEKTAR_DOMAIN", cfg.domain)
		profiles = append(profiles, "tls")
	}

	tmpEnv := envPath + ".tmp"
	if err = os.WriteFile(tmpEnv, []byte(envText), 0o600); err != nil {
		_ = os.Remove(tmpEnv)
		return "", "", nil, err
	}
	_ = os.Chmod(tmpEnv, 0o600)
	if err = os.Rename(tmpEnv, envPath); err != nil {
		_ = os.Remove(tmpEnv)
		return "", "", nil, err
	}
	return envPath, envText, profiles, nil
}

func launchNativeHub(cfg hubUpConfig, envPath, envText string) (bool, error) {
	exePath, _ := os.Executable()
	if exePath == "" {
		exePath = "nektar"
	}
	hubDataDir := filepath.Join(cfg.hubDir, "data")
	if err := os.MkdirAll(hubDataDir, 0o750); err != nil {
		return false, err
	}
	listenHost := "0.0.0.0:" + cfg.hubPort
	if cfg.domain != "" {
		listenHost = "127.0.0.1:" + cfg.hubPort
	}
	unitPath := filepath.Join(cfg.hubDir, "nektar-hub.service")
	unitText := fmt.Sprintf(`[Unit]
Description=Nektar v0.1 Pure LightBSV Bare-Origin Overlay Host (%s)
After=network-online.target
Wants=network-online.target

[Service]
Type=simple
WorkingDirectory=%s
EnvironmentFile=%s
Environment=GOMEMLIMIT=750MiB
LimitNOFILE=65535
TimeoutStopSec=25
ExecStart=%s hub run -listen %s -data-dir %s
Restart=always
RestartSec=3

[Install]
WantedBy=multi-user.target
`, cfg.net, cfg.hubDir, envPath, exePath, listenHost, hubDataDir)
	if err := os.WriteFile(unitPath, []byte(unitText), 0o644); err != nil {
		return false, err
	}
	if cfg.dry {
		fmt.Printf("\n✓ Zero-Docker LightBSV Overlay Host config ready in %s [dry]\n", cfg.hubDir)
		fmt.Printf("  systemd VPS : sudo cp %q /etc/systemd/system/ && sudo systemctl enable --now nektar-hub\n", unitPath)
		if cfg.domain != "" {
			caddyPath := filepath.Join(cfg.hubDir, "Caddyfile")
			caddyCfg := fmt.Sprintf(`%s {
	log {
		output discard
	}
	@admin path /admin/*
	respond @admin 403
	reverse_proxy 127.0.0.1:%s {
		flush_interval -1
	}
}
`, cfg.domain, cfg.hubPort)
			_ = os.WriteFile(caddyPath, []byte(caddyCfg), 0o644)
			fmt.Printf("  TLS proxy   : caddy run --config %q\n", caddyPath)
		}
		return true, nil
	}

	_ = stopNativeHubProcesses(cfg.hubDir, hubDataDir)
	if err := spawnNativeHubChild(cfg, exePath, listenHost, hubDataDir, envText); err != nil {
		return false, err
	}
	return false, nil
}

func spawnNativeHubChild(cfg hubUpConfig, exePath, listenHost, hubDataDir, envText string) error {
	logPath := filepath.Join(cfg.hubDir, "hub.log")
	logFile, err := os.OpenFile(logPath, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o640)
	if err != nil {
		return err
	}
	runArgs := []string{
		"hub", "run",
		"--network", cfg.net,
		"--listen", listenHost,
		"--data-dir", hubDataDir,
	}
	if gp := extractEnvVal(envText, "OVERLAY_GASP_PEERS"); gp != "" {
		runArgs = append(runArgs, "--gasp-peers", gp)
	}
	child := exec.CommandContext(context.Background(), exePath, runArgs...)
	childEnv := os.Environ()
	for ln := range strings.SplitSeq(envText, "\n") {
		if ln = strings.TrimSpace(ln); ln != "" && !strings.HasPrefix(ln, "#") {
			childEnv = append(childEnv, ln)
		}
	}
	child.Env = childEnv
	child.Stdout = logFile
	child.Stderr = logFile
	detachCmd(child)
	if err := child.Start(); err != nil {
		_ = logFile.Close()
		return fmt.Errorf("start native overlay host: %w", err)
	}
	_ = logFile.Close()
	_ = os.WriteFile(filepath.Join(cfg.hubDir, "hub.pid"), []byte(fmt.Sprintf("%d\n", child.Process.Pid)), 0o600)
	return nil
}

func waitHubReadyz(localBase string) bool {
	hc := &http.Client{Timeout: 3 * time.Second}
	deadline := time.Now().Add(35 * time.Second)
	for time.Now().Before(deadline) {
		if resp, err := httpGetWithContext(hc, localBase+"/readyz"); err == nil {
			var rMap map[string]any
			_ = json.NewDecoder(io.LimitReader(resp.Body, 16<<10)).Decode(&rMap)
			_ = resp.Body.Close()
			if resp.StatusCode == http.StatusOK {
				return true
			}
		}
		time.Sleep(250 * time.Millisecond)
	}
	return false
}

func cmdHubUp(args []string) error {
	cfg, err := parseHubUpConfig(args)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(cfg.hubDir, 0o700); err != nil {
		return err
	}
	composeDst := filepath.Join(cfg.hubDir, "compose.yaml")
	if cfg.useDocker {
		if err := writeHubComposeFile(composeDst); err != nil {
			return err
		}
	}
	envPath, envText, profiles, err := prepareHubEnvFile(cfg)
	if err != nil {
		return err
	}
	modeDesc := "bare-origin 0.0.0.0:" + cfg.hubPort
	if cfg.domain != "" {
		modeDesc = "bare-origin https://" + cfg.domain
	}
	fmt.Printf("nektar hub: prepared %s (%s · %s)\n", envPath, cfg.net, modeDesc)

	if !cfg.useDocker {
		dryDone, err := launchNativeHub(cfg, envPath, envText)
		if err != nil || dryDone {
			return err
		}
	} else {
		if cfg.dry {
			fmt.Println("nektar hub [dry]: skipping docker compose up")
			return nil
		}
		cArgs := []string{"compose", "-f", composeDst, "--env-file", envPath}
		for _, p := range profiles {
			cArgs = append(cArgs, "--profile", p)
		}
		cArgs = append(cArgs, "up", "-d")
		cmd := exec.CommandContext(context.Background(), "docker", cArgs...)
		cmd.Stdout = os.Stdout
		cmd.Stderr = os.Stderr
		if err := cmd.Run(); err != nil {
			return err
		}
	}

	localBase := "http://127.0.0.1:" + cfg.hubPort
	ready := waitHubReadyz(localBase)

	joinTarget := localBase
	if cfg.domain != "" {
		joinTarget = "https://" + cfg.domain
	}
	if ready && !cfg.noJoin {
		if info, ok := server.DetectLiveDaemon(defaultDataDirForNetwork(cfg.net)); ok && info.URL != localBase {
			_, _ = callLiveAPI(info, http.MethodPost, "/v1/hosts", map[string]string{"url": joinTarget})
		}
	}
	printHubUpSummary(cfg, localBase, ready)
	return nil
}

func printHubUpSummary(cfg hubUpConfig, localBase string, ready bool) {
	if ready {
		fmt.Printf("\n✓ nektar hub LIVE & READY in %s (%s · bare-origin · zero-Docker=%v)\n", cfg.hubDir, cfg.net, !cfg.useDocker)
	} else {
		fmt.Printf("\nnektar hub STARTED in %s (still restoring — check `nektar hub logs`)\n", cfg.hubDir)
	}
	fmt.Printf("  status   : nektar hub status --dir %q\n", cfg.hubDir)
	fmt.Printf("  logs     : nektar hub logs --dir %q\n", cfg.hubDir)
	fmt.Printf("  down     : nektar hub down --dir %q\n", cfg.hubDir)
	if cfg.domain != "" {
		fmt.Printf("  manifest : https://%s/manifest.json  (BRC-180 bare origin)\n", cfg.domain)
		fmt.Printf("  handles  : nektar domain-docs --domain %s --handle operator\n", cfg.domain)
		fmt.Printf("  reverse  : caddy reverse-proxy --from %s --to 127.0.0.1:%s\n", cfg.domain, cfg.hubPort)
	} else {
		fmt.Printf("  local    : %s/manifest.json\n", localBase)
	}
}

func hasEnvKey(content, key string) bool {
	re := regexp.MustCompile(`(?m)^` + regexp.QuoteMeta(key) + `=.+$`)
	return re.MatchString(content)
}

func extractEnvVal(content, key string) string {
	prefix := key + "="
	for ln := range strings.SplitSeq(content, "\n") {
		ln = strings.TrimSpace(ln)
		if after, ok := strings.CutPrefix(ln, prefix); ok {
			return strings.TrimSpace(after)
		}
	}
	return ""
}

func upsertEnvKV(content, key, val string) string {
	re := regexp.MustCompile(`(?m)^` + regexp.QuoteMeta(key) + `=.*$`)
	if re.MatchString(content) {
		return re.ReplaceAllString(content, key+"="+val)
	}
	if content != "" && !strings.HasSuffix(content, "\n") {
		content += "\n"
	}
	return content + key + "=" + val + "\n"
}
