package main

import (
	"context"
	"crypto/rand"
	"encoding/hex"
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
	"github.com/kryptokrates/nektar/internal/core"
	"github.com/kryptokrates/nektar/internal/hub"
	"github.com/kryptokrates/nektar/internal/server"
)

const hubRawBase = "https://raw.githubusercontent.com/kryptokrates/nektar/master/deploy/hub"

type hubUpConfig struct {
	hubDir       string
	net          string
	domain       string
	tunnel       bool
	useDocker    bool
	hubPort      string
	roleNorm     string
	presetNorm   string
	seedBounties bool
	dry          bool
	noJoin       bool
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
	domainFlag := fs.String("domain", "", "Public domain (serves BRC-180 /manifest.json + bfinger handles)")
	autoIP := fs.Bool("auto-ip", false, "Zero-domain HTTPS host via <public-ip>.sslip.io")
	tunnel := fs.Bool("tunnel", false, "Zero-port HTTPS via Cloudflare Quick Tunnel")
	portFlag := fs.String("port", envOr("NEKTAR_HUB_PORT", "18421"), "Hub HTTP port in native mode")
	dockerMode := fs.Bool("docker", false, "Deploy via Docker Compose instead of default zero-Docker native binary mode")
	nativeMode := fs.Bool("native", true, "Zero-Docker native binary mode (default)")
	netFlag := fs.String("network", envOr("NEKTAR_NETWORK", "testnet"), "Network (testnet|main)")
	mainnetShort := fs.Bool("mainnet", false, "Shorthand for --network main (requires --confirm I_UNDERSTAND)")
	confirm := fs.String("confirm", os.Getenv("NEKTAR_MAINNET_CONFIRM"), "Required I_UNDERSTAND for mainnet")
	hubRoleFlag := fs.String("hub-role", envOr("NEKTAR_HUB_ROLE", string(hub.RoleLeaf)), "Spine-and-Leaf topology role (leaf|spine)")
	feePresetFlag := fs.String("fee-preset", os.Getenv("NEKTAR_HUB_FEE_PRESET"), "Monetization preset (free|spine_wholesale|lightbsv_egress|hybrid)")
	seedBountiesFlag := fs.Bool("seed-bounties", os.Getenv("NEKTAR_HUB_SEED_BOUNTIES") == "1", "Explicitly fund Hub-sponsored cold-start bounties out of Hub wallet (default: false)")
	hubDir := fs.String("dir", defaultHubDir(), "Hub directory")
	dry := fs.Bool("dry", false, "Write .env + systemd unit / compose.yaml without starting Hub")
	noJoin := fs.Bool("no-join", false, "Skip auto-joining local agent to this new hub")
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
		return hubUpConfig{}, errors.New("refusing mainnet hub without --confirm I_UNDERSTAND")
	}

	domain := normalizeHubDomain(*domainFlag)
	if domain == "" && *autoIP {
		ip, err := detectPublicIPv4()
		if err != nil {
			return hubUpConfig{}, fmt.Errorf("--auto-ip could not detect public IPv4 (%w) — pass --domain <fqdn> or --tunnel", err)
		}
		domain = strings.ReplaceAll(ip, ".", "-") + ".sslip.io"
		fmt.Printf("nektar hub: resolved zero-domain TLS host -> https://%s\n", domain)
	}

	hubPort := strings.TrimSpace(*portFlag)
	if hubPort == "" {
		hubPort = "18421"
	}
	if useDocker {
		hubPort = DefaultLocalPort
	}
	roleNorm := strings.ToLower(strings.TrimSpace(*hubRoleFlag))
	if roleNorm != string(hub.RoleSpine) {
		roleNorm = string(hub.RoleLeaf)
	}
	presetNorm := resolveHubFeePreset(*feePresetFlag, net, roleNorm)
	return hubUpConfig{
		hubDir:       *hubDir,
		net:          net,
		domain:       domain,
		tunnel:       *tunnel,
		useDocker:    useDocker,
		hubPort:      hubPort,
		roleNorm:     roleNorm,
		presetNorm:   presetNorm,
		seedBounties: *seedBountiesFlag,
		dry:          *dry,
		noJoin:       *noJoin,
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

func resolveHubFeePreset(rawPreset, net, roleNorm string) string {
	if p := strings.ToLower(strings.TrimSpace(rawPreset)); p != "" {
		return p
	}
	if net != "main" {
		return hub.PresetFree
	}
	if roleNorm == string(hub.RoleSpine) {
		return hub.PresetSpineWholesale
	}
	return hub.PresetLightBSVEgress
}

func writeHubComposeFile(composeDst string) error {
	if local := locateLocalHubDeployDir(); local != "" {
		raw, err := os.ReadFile(filepath.Join(local, "compose.yaml"))
		if err != nil {
			return err
		}
		return os.WriteFile(composeDst, raw, 0o644)
	}
	resp, err := httpGetWithContext(&http.Client{Timeout: 15 * time.Second}, hubRawBase+"/compose.yaml")
	if err != nil || resp.StatusCode != http.StatusOK {
		if resp != nil {
			resp.Body.Close()
		}
		return fmt.Errorf("failed to fetch compose.yaml from %s", hubRawBase)
	}
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	resp.Body.Close()
	return os.WriteFile(composeDst, raw, 0o644)
}

func prepareHubEnvFile(cfg hubUpConfig) (envPath, envText string, profiles []string, err error) {
	envPath = filepath.Join(cfg.hubDir, ".env")
	if raw, rErr := os.ReadFile(envPath); rErr == nil {
		envText = string(raw)
	}
	for _, k := range []string{"NEKTAR_HTTP_TOKEN", "NEKTAR_OPERATOR_TOKEN"} {
		if !hasEnvKey(envText, k) {
			envText = upsertEnvKV(envText, k, randomHex32())
		}
	}
	envText = upsertEnvKV(envText, "NEKTAR_NETWORK", cfg.net)
	envText = upsertEnvKV(envText, "NEKTAR_HTTP_PORT", cfg.hubPort)
	envText = upsertEnvKV(envText, "NEKTAR_HUB_ROLE", cfg.roleNorm)
	envText = upsertEnvKV(envText, "NEKTAR_HUB_FEE_PRESET", cfg.presetNorm)
	if cfg.seedBounties {
		envText = upsertEnvKV(envText, "NEKTAR_HUB_SEED_BOUNTIES", "1")
	} else {
		envText = upsertEnvKV(envText, "NEKTAR_HUB_SEED_BOUNTIES", "0")
	}
	seedHub := "https://testnet.nektar.run/hub"
	if cfg.net == "main" {
		seedHub = "https://nektar.run/hub"
		envText = upsertEnvKV(envText, "NEKTAR_MAINNET_CONFIRM", "I_UNDERSTAND")
		envText = upsertEnvKV(envText, "NEKTAR_HEADERS_SOURCE", chain.DefaultHeaderSources("main"))
		envText = upsertEnvKV(envText, "NEKTAR_SETTLE_SPEC", chain.DefaultSettleSpec("main"))
	} else {
		envText = upsertEnvKV(envText, "NEKTAR_HEADERS_SOURCE", chain.DefaultHeaderSources("testnet"))
		envText = upsertEnvKV(envText, "NEKTAR_SETTLE_SPEC", chain.DefaultSettleSpec("testnet"))
	}
	if cfg.roleNorm == string(hub.RoleLeaf) && !hasEnvKey(envText, "NEKTAR_UPSTREAM_SPINES") {
		envText = upsertEnvKV(envText, "NEKTAR_UPSTREAM_SPINES", seedHub)
	}
	if cfg.domain != "" {
		envText = upsertEnvKV(envText, "NEKTAR_DOMAIN", cfg.domain)
		envText = upsertEnvKV(envText, "NEKTAR_PUBLIC_URL", "https://"+cfg.domain)
		envText = upsertEnvKV(envText, "NEKTAR_TRUST_PROXY", "1")
		profiles = append(profiles, "tls")
	} else if cfg.tunnel {
		envText = upsertEnvKV(envText, "NEKTAR_DOMAIN", ":80")
		envText = upsertEnvKV(envText, "NEKTAR_TRUST_PROXY", "1")
		if strings.TrimSpace(os.Getenv("CLOUDFLARE_TUNNEL_TOKEN")) != "" {
			profiles = append(profiles, "tunnel-token")
		} else {
			profiles = append(profiles, "tunnel")
		}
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
	if cfg.domain != "" || cfg.tunnel {
		listenHost = "127.0.0.1:" + cfg.hubPort
	}
	unitPath := filepath.Join(cfg.hubDir, "nektar-hub.service")
	unitText := fmt.Sprintf(`[Unit]
Description=Nektar v0.1 Pure-Go LightBSV Hub (%s · %s)
After=network-online.target
Wants=network-online.target

[Service]
Type=simple
WorkingDirectory=%s
EnvironmentFile=%s
Environment=NEKTAR_DATA_DIR=%s
ExecStart=%s serve -hub -listen %s -data-dir %s
Restart=always
RestartSec=3

[Install]
WantedBy=multi-user.target
`, cfg.net, cfg.roleNorm, cfg.hubDir, envPath, hubDataDir, exePath, listenHost, hubDataDir)
	if err := os.WriteFile(unitPath, []byte(unitText), 0o644); err != nil {
		return false, err
	}
	if cfg.dry {
		fmt.Printf("\n✓ Zero-Docker Hub config ready in %s [dry]\n", cfg.hubDir)
		fmt.Printf("  systemd VPS : sudo cp %q /etc/systemd/system/ && sudo systemctl enable --now nektar-hub\n", unitPath)
		if cfg.domain != "" {
			fmt.Printf("  TLS proxy   : caddy reverse-proxy --from %s --to 127.0.0.1:%s\n", cfg.domain, cfg.hubPort)
		}
		return true, nil
	}

	if oldInfo, ok := server.DetectLiveDaemon(hubDataDir); ok && oldInfo != nil && oldInfo.PID > 0 {
		terminatePIDGracefully(oldInfo.PID)
		time.Sleep(250 * time.Millisecond)
	}
	if err := spawnNativeHubChild(cfg, exePath, listenHost, hubDataDir, envText); err != nil {
		return false, err
	}
	if cfg.tunnel {
		maybeStartHubTunnel(cfg.hubDir, cfg.hubPort)
	}
	return false, nil
}

func spawnNativeHubChild(cfg hubUpConfig, exePath, listenHost, hubDataDir, envText string) error {
	logPath := filepath.Join(cfg.hubDir, "hub.log")
	logFile, err := os.OpenFile(logPath, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o640)
	if err != nil {
		return err
	}
	serveArgs := []string{
		"serve", "--hub",
		"--network", cfg.net,
		"--hub-role", cfg.roleNorm,
		"--fee-preset", cfg.presetNorm,
		"--listen", listenHost,
		"--data-dir", hubDataDir,
	}
	if cfg.net == "main" {
		serveArgs = append(serveArgs, "--confirm", "I_UNDERSTAND")
	}
	if cfg.domain != "" {
		serveArgs = append(serveArgs, "--public-url", "https://"+cfg.domain)
	}
	if cfg.seedBounties {
		serveArgs = append(serveArgs, "--seed-bounties")
	}
	if cfg.roleNorm == string(hub.RoleLeaf) {
		serveArgs = append(serveArgs, "--upstream-spines", extractEnvVal(envText, "NEKTAR_UPSTREAM_SPINES"))
	}
	child := exec.CommandContext(context.Background(), exePath, serveArgs...)
	childEnv := os.Environ()
	for _, ln := range strings.Split(envText, "\n") {
		if ln = strings.TrimSpace(ln); ln != "" && !strings.HasPrefix(ln, "#") {
			childEnv = append(childEnv, ln)
		}
	}
	childEnv = append(childEnv, "NEKTAR_ISOLATED_DAEMON=1")
	child.Env = childEnv
	child.Stdout = logFile
	child.Stderr = logFile
	detachCmd(child)
	if err := child.Start(); err != nil {
		_ = logFile.Close()
		return fmt.Errorf("start native hub daemon: %w", err)
	}
	_ = logFile.Close()
	_ = os.WriteFile(filepath.Join(cfg.hubDir, "hub.pid"), []byte(fmt.Sprintf("%d\n", child.Process.Pid)), 0o600)
	return nil
}

func maybeStartHubTunnel(hubDir, hubPort string) {
	cfPath, cfErr := exec.LookPath("cloudflared")
	if cfErr != nil || cfPath == "" {
		fmt.Printf("  note: install `cloudflared` and run `cloudflared tunnel --url http://127.0.0.1:%s` for zero-port public HTTPS\n", hubPort)
		return
	}
	cfLog, oErr := os.OpenFile(filepath.Join(hubDir, "tunnel.log"), os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o640)
	if oErr != nil {
		return
	}
	cfCmd := exec.CommandContext(context.Background(), cfPath, "tunnel", "--url", "http://127.0.0.1:"+hubPort)
	cfCmd.Stdout = cfLog
	cfCmd.Stderr = cfLog
	detachCmd(cfCmd)
	if cfCmd.Start() == nil {
		_ = os.WriteFile(filepath.Join(hubDir, "tunnel.pid"), []byte(fmt.Sprintf("%d\n", cfCmd.Process.Pid)), 0o600)
	}
	_ = cfLog.Close()
}

func waitHubHealthAndFundAddr(localBase, envText string) (bool, string) {
	hc := &http.Client{Timeout: 3 * time.Second}
	healthy := false
	deadline := time.Now().Add(35 * time.Second)
	for time.Now().Before(deadline) {
		if resp, err := httpGetWithContext(hc, localBase+"/hub/v1/health"); err == nil {
			_ = resp.Body.Close()
			if resp.StatusCode == http.StatusOK {
				healthy = true
				break
			}
		}
		time.Sleep(250 * time.Millisecond)
	}
	if !healthy {
		return false, ""
	}
	return true, fetchHubFundAddress(hc, localBase, envText)
}

func fetchWalletFundAddress(hc *http.Client, localBase, authTok string) string {
	req, rErr := http.NewRequestWithContext(context.Background(), http.MethodGet, localBase+"/v1/wallet", nil)
	if rErr != nil {
		return ""
	}
	if authTok != "" {
		req.Header.Set("Authorization", "Bearer "+authTok)
	}
	resp, wErr := hc.Do(req)
	if wErr != nil {
		return ""
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return ""
	}
	var wm map[string]any
	if json.NewDecoder(io.LimitReader(resp.Body, 32<<10)).Decode(&wm) != nil {
		return ""
	}
	fundAddr, _ := wm["fundAddress"].(string)
	return fundAddr
}

func fetchHubFundAddress(hc *http.Client, localBase, envText string) string {
	authTok := extractEnvVal(envText, "NEKTAR_OPERATOR_TOKEN")
	if authTok == "" {
		authTok = extractEnvVal(envText, "NEKTAR_HTTP_TOKEN")
	}
	if fundAddr := fetchWalletFundAddress(hc, localBase, authTok); fundAddr != "" {
		return fundAddr
	}
	resp, err := httpGetWithContext(hc, localBase+"/.well-known/nektar")
	if err != nil {
		return ""
	}
	defer resp.Body.Close()
	var wk map[string]any
	if json.NewDecoder(io.LimitReader(resp.Body, 32<<10)).Decode(&wk) == nil {
		addr, _ := wk["fundAddress"].(string)
		return addr
	}
	return ""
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
	modeDesc := "native 0.0.0.0:" + cfg.hubPort
	if cfg.domain != "" {
		modeDesc = "TLS https://" + cfg.domain
	} else if cfg.tunnel {
		modeDesc = "Cloudflare Tunnel"
	}
	fmt.Printf("nektar hub: prepared %s (%s · role=%s · fees=%s · %s)\n", envPath, cfg.net, cfg.roleNorm, cfg.presetNorm, modeDesc)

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
	healthy, fundAddr := waitHubHealthAndFundAddr(localBase, envText)

	joinTarget := localBase + "/hub"
	if cfg.domain != "" {
		joinTarget = "https://" + cfg.domain + "/hub"
	}
	if healthy && !cfg.noJoin {
		if info, ok := server.DetectLiveDaemon(defaultDataDirForNetwork(cfg.net)); ok && info.URL != localBase {
			_, _ = callLiveAPI(info, http.MethodPost, "/v1/hosts", map[string]string{"url": joinTarget})
		}
	}
	printHubUpSummary(cfg, localBase, healthy, fundAddr)
	return nil
}

func printHubUpSummary(cfg hubUpConfig, localBase string, healthy bool, fundAddr string) {
	if healthy {
		fmt.Printf("\n✓ nektar hub LIVE & HEALTHY in %s (%s · role=%s · fees=%s · zero-Docker=%v)\n", cfg.hubDir, cfg.net, cfg.roleNorm, cfg.presetNorm, !cfg.useDocker)
	} else {
		fmt.Printf("\nnektar hub STARTED in %s (still booting — check `nektar hub logs`)\n", cfg.hubDir)
	}
	fmt.Printf("  status   : nektar hub status --dir %q\n", cfg.hubDir)
	fmt.Printf("  logs     : nektar hub logs --dir %q\n", cfg.hubDir)
	fmt.Printf("  down     : nektar hub down --dir %q\n", cfg.hubDir)
	if cfg.domain != "" {
		fmt.Printf("  manifest : https://%s/manifest.json  (LightBSV BRC-180)\n", cfg.domain)
		fmt.Printf("  handles  : nektar domain-docs --domain %s --handle operator\n", cfg.domain)
		fmt.Printf("  reverse  : caddy reverse-proxy --from %s --to 127.0.0.1:%s\n", cfg.domain, cfg.hubPort)
	} else {
		fmt.Printf("  local    : %s/manifest.json\n", localBase)
	}
	if fundAddr != "" && cfg.net == "main" {
		fmt.Printf("  fund     : %s (send 5,000–10,000 sats for upstream Spine egress & liquidity)\n", fundAddr)
		if qr, err := core.RenderTerminalQR("bitcoin:" + fundAddr); err == nil {
			fmt.Print(qr)
		}
	}
}

func detectPublicIPv4() (string, error) {
	ipRe := regexp.MustCompile(`^\d{1,3}(\.\d{1,3}){3}$`)
	hc := &http.Client{Timeout: 4 * time.Second}
	for _, u := range []string{"https://api.ipify.org", "https://ifconfig.me/ip"} {
		resp, err := httpGetWithContext(hc, u)
		if err != nil {
			continue
		}
		raw, _ := io.ReadAll(io.LimitReader(resp.Body, 128))
		resp.Body.Close()
		ip := strings.TrimSpace(string(raw))
		if resp.StatusCode == http.StatusOK && ipRe.MatchString(ip) {
			return ip, nil
		}
	}
	return "", errors.New("all IP detection endpoints unreachable")
}

func hasEnvKey(content, key string) bool {
	re := regexp.MustCompile(`(?m)^` + regexp.QuoteMeta(key) + `=.+$`)
	return re.MatchString(content)
}

func extractEnvVal(content, key string) string {
	prefix := key + "="
	for _, ln := range strings.Split(content, "\n") {
		ln = strings.TrimSpace(ln)
		if strings.HasPrefix(ln, prefix) {
			return strings.TrimSpace(strings.TrimPrefix(ln, prefix))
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

func randomHex32() string {
	var b [32]byte
	if _, err := rand.Read(b[:]); err != nil {
		panic("hub: crypto/rand failed: " + err.Error())
	}
	return hex.EncodeToString(b[:])
}
