package server

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/kryptokrates/nektar/internal/buildinfo"
	"github.com/kryptokrates/nektar/internal/core"
)

// DaemonInfo is written atomically to <dataDir>/daemon.json while `nektar serve` is running,
// enabling Hermes, `nektar open`, `nektar dock`, `nektar hook`, and `nektar mcp` (stdio->HTTP bridge)
// to share one brain across many AI clients with zero SQLite/wallet contention.
type DaemonInfo struct {
	PID             int    `json:"pid"`
	Port            int    `json:"port"`
	URL             string `json:"url"`
	Network         string `json:"network"`
	DataDir         string `json:"dataDir"`
	Version         string `json:"version,omitempty"`
	ProtocolVersion int    `json:"protocolVersion,omitempty"`
	AuthToken       string `json:"authToken,omitempty"`
	Token           string `json:"token,omitempty"`
	StartedAt       int64  `json:"startedAt"`
}

func DaemonInfoPath(dataDir string) string {
	return filepath.Join(dataDir, "daemon.json")
}

// ActiveDaemonPointerPath returns the cross-network active-daemon pointer file (~/.nektar/active-daemon.json)
// so zero-flag CLI commands, MCP stdio bridges, hooks, Hermes, and OpenClaw automatically find a running
// Mainnet (~/.nektar/main) or Testnet (~/.nektar) daemon without split-brain DB creation.
func ActiveDaemonPointerPath(home string) string {
	if strings.TrimSpace(home) == "" {
		home, _ = os.UserHomeDir()
	}
	if strings.TrimSpace(home) == "" {
		return ""
	}
	return filepath.Join(home, ".nektar", "active-daemon.json")
}

func writeDaemonFileAtomic(path string, info DaemonInfo) error {
	if info.Version == "" {
		info.Version = buildinfo.CleanVersion()
	}
	if info.ProtocolVersion == 0 {
		info.ProtocolVersion = buildinfo.APIProtocolVersion
	}
	if info.AuthToken != "" && info.Token == "" {
		info.Token = info.AuthToken
	} else if info.Token != "" && info.AuthToken == "" {
		info.AuthToken = info.Token
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	b, err := json.MarshalIndent(info, "", "  ")
	if err != nil {
		return err
	}
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, b, 0o600); err != nil {
		_ = os.Remove(tmp)
		return err
	}
	_ = os.Chmod(tmp, 0o600)
	if err := os.Rename(tmp, path); err != nil {
		_ = os.Remove(tmp)
		return err
	}
	return nil
}

// WriteDaemonInfo atomically writes <dataDir>/daemon.json (mode 0600) so sibling tools can discover the running daemon.
func WriteDaemonInfo(dataDir string, info DaemonInfo) error {
	return writeDaemonFileAtomic(DaemonInfoPath(dataDir), info)
}

// WriteActiveDaemonPointer writes ~/.nektar/active-daemon.json unless dataDir is under os.TempDir()
// or NEKTAR_ISOLATED_DAEMON=1 (preventing test harnesses from clobbering a live user daemon pointer).
func WriteActiveDaemonPointer(home, dataDir string, info DaemonInfo) error {
	if os.Getenv("NEKTAR_ISOLATED_DAEMON") == "1" {
		return nil
	}
	if home == "" && isUnderTempDir(dataDir) {
		return nil
	}
	p := ActiveDaemonPointerPath(home)
	if p == "" {
		return nil
	}
	return writeDaemonFileAtomic(p, info)
}

// RemoveDaemonInfo deletes <dataDir>/daemon.json (and active-daemon.json if owned by this PID) on clean exit.
func RemoveDaemonInfo(dataDir string) {
	removeDaemonFileIfOwned(DaemonInfoPath(dataDir))
	if p := ActiveDaemonPointerPath(""); p != "" {
		removeDaemonFileIfOwned(p)
	}
}

func removeDaemonFileIfOwned(p string) {
	if b, err := os.ReadFile(p); err == nil {
		var info DaemonInfo
		if json.Unmarshal(b, &info) == nil && info.PID > 0 && info.PID != os.Getpid() {
			return
		}
	}
	_ = os.Remove(p)
}

func detectLiveDaemonAtFile(path string) (*DaemonInfo, bool) {
	if strings.TrimSpace(path) == "" {
		return nil, false
	}
	b, err := os.ReadFile(path)
	if err != nil {
		return nil, false
	}
	var info DaemonInfo
	if err := json.Unmarshal(b, &info); err != nil || info.URL == "" {
		return nil, false
	}
	if !core.IsLoopbackEndpointURL(info.URL) {
		return nil, false
	}
	if info.AuthToken == "" && info.Token != "" {
		info.AuthToken = info.Token
	} else if info.Token == "" && info.AuthToken != "" {
		info.Token = info.AuthToken
	}
	hc := &http.Client{Timeout: 1500 * time.Millisecond}
	req, err := http.NewRequestWithContext(context.Background(), http.MethodGet, strings.TrimRight(info.URL, "/")+"/v1/health", nil)
	if err != nil {
		return nil, false
	}
	resp, err := hc.Do(req)
	if err != nil {
		return nil, false
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, false
	}
	var health struct {
		OK      bool   `json:"ok"`
		Network string `json:"network"`
	}
	if json.NewDecoder(io.LimitReader(resp.Body, 4096)).Decode(&health) == nil && health.Network != "" {
		info.Network = health.Network
	}
	return &info, true
}

// DetectLiveDaemon reads <dataDir>/daemon.json and verifies GET /v1/health responds within 500ms.
func DetectLiveDaemon(dataDir string) (*DaemonInfo, bool) {
	return detectLiveDaemonAtFile(DaemonInfoPath(dataDir))
}

// DetectAnyLiveDaemon finds the active Nektar daemon across preferredDir, ~/.nektar/active-daemon.json,
// ~/.nektar/main/daemon.json (BSV Mainnet), and ~/.nektar/daemon.json (BSV Testnet).
func DetectAnyLiveDaemon(preferredDir string) (*DaemonInfo, bool) {
	home, _ := os.UserHomeDir()
	return DetectAnyLiveDaemonInHome(home, preferredDir)
}

// DetectAnyLiveDaemonInHome is the hermetic testable core of DetectAnyLiveDaemon.
func DetectAnyLiveDaemonInHome(home, preferredDir string) (*DaemonInfo, bool) {
	var cands []string
	seen := make(map[string]bool)
	add := func(p string) {
		p = strings.TrimSpace(p)
		if p == "" {
			return
		}
		clean := filepath.Clean(p)
		key := strings.ToLower(clean)
		if !seen[key] {
			seen[key] = true
			cands = append(cands, clean)
		}
	}
	if strings.TrimSpace(preferredDir) != "" {
		add(DaemonInfoPath(preferredDir))
	}
	if strings.TrimSpace(home) != "" {
		if prof, ok := core.ReadActiveProfile(filepath.Join(home, ".nektar")); ok && prof.Network != "" {
			add(DaemonInfoPath(core.ProfileDataDir(filepath.Join(home, ".nektar"), prof.Network)))
		}
		add(ActiveDaemonPointerPath(home))
		add(filepath.Join(home, ".nektar", "test", "daemon.json"))
		add(filepath.Join(home, ".nektar", "main", "daemon.json"))
		add(filepath.Join(home, ".nektar", "daemon.json"))
	}
	for _, p := range cands {
		if info, ok := detectLiveDaemonAtFile(p); ok {
			return info, true
		}
	}
	return nil, false
}

var detectLiveDaemonFn = DetectAnyLiveDaemon

func extractJSONRPCID(raw []byte) (json.RawMessage, bool) {
	var env struct {
		ID json.RawMessage `json:"id"`
	}
	if json.Unmarshal(raw, &env) != nil || len(bytes.TrimSpace(env.ID)) == 0 {
		return nil, false
	}
	return bytes.TrimSpace(env.ID), true
}

func isValidJSONRPCFrame(raw []byte) bool {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 {
		return false
	}
	if trimmed[0] == '{' {
		var obj map[string]json.RawMessage
		if json.Unmarshal(trimmed, &obj) != nil {
			return false
		}
		_, hasVer := obj["jsonrpc"]
		return hasVer
	}
	if trimmed[0] == '[' {
		var arr []map[string]json.RawMessage
		if json.Unmarshal(trimmed, &arr) != nil || len(arr) == 0 {
			return false
		}
		_, hasVer := arr[0]["jsonrpc"]
		return hasVer
	}
	return false
}

func writeJSONRPCBridgeError(out io.Writer, id json.RawMessage, code int, message string) {
	var idVal any
	if len(id) > 0 {
		idVal = id
	}
	frame, err := json.Marshal(map[string]any{
		"jsonrpc": "2.0",
		"id":      idVal,
		"error": map[string]any{
			"code":    code,
			"message": message,
		},
	})
	if err != nil {
		return
	}
	_, _ = fmt.Fprintln(out, string(frame))
}

func summarizeBridgeHTTPError(status int, body []byte) string {
	trimmed := bytes.TrimSpace(body)
	var j struct {
		Error string `json:"error"`
		Hint  string `json:"hint"`
	}
	if json.Unmarshal(trimmed, &j) == nil && strings.TrimSpace(j.Error) != "" {
		if strings.TrimSpace(j.Hint) != "" {
			return fmt.Sprintf("HTTP %d: %s (%s)", status, j.Error, j.Hint)
		}
		return fmt.Sprintf("HTTP %d: %s", status, j.Error)
	}
	msg := strings.TrimSpace(string(trimmed))
	if len(msg) > 200 {
		msg = msg[:200] + "..."
	}
	if msg == "" {
		return fmt.Sprintf("HTTP %d from nektar daemon", status)
	}
	return fmt.Sprintf("HTTP %d: %s", status, msg)
}

func isUnderTempDir(dataDir string) bool {
	absDir, err := filepath.Abs(dataDir)
	if err != nil {
		return false
	}
	absTmp, err := filepath.Abs(os.TempDir())
	if err != nil {
		return false
	}
	return strings.HasPrefix(strings.ToLower(absDir), strings.ToLower(absTmp))
}

type bridgeClientHeaders struct {
	name    string
	version string
	mcpApps bool
}

func inspectBridgeInitializeLine(line string, hdr *bridgeClientHeaders) {
	if !strings.Contains(line, `"initialize"`) {
		return
	}
	var env struct {
		Method string `json:"method"`
		Params struct {
			ClientInfo struct {
				Name    string `json:"name"`
				Version string `json:"version"`
			} `json:"clientInfo"`
			Capabilities struct {
				Extensions   map[string]any `json:"extensions"`
				Experimental map[string]any `json:"experimental"`
			} `json:"capabilities"`
		} `json:"params"`
	}
	if json.Unmarshal([]byte(line), &env) != nil || env.Method != "initialize" {
		return
	}
	if n := strings.TrimSpace(env.Params.ClientInfo.Name); n != "" {
		hdr.name = n
		hdr.version = strings.TrimSpace(env.Params.ClientInfo.Version)
	}
	_, extOK := env.Params.Capabilities.Extensions["io.modelcontextprotocol/ui"]
	_, expOK := env.Params.Capabilities.Experimental["io.modelcontextprotocol/ui"]
	hdr.mcpApps = extOK || expOK
}

func postBridgeLine(ctx context.Context, hc *http.Client, endpoint, bearerToken, line string, hdr bridgeClientHeaders) (*http.Response, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader([]byte(line)))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json, text/event-stream")
	if bearerToken != "" {
		req.Header.Set("Authorization", "Bearer "+bearerToken)
	}
	if hdr.name != "" {
		req.Header.Set("X-Nektar-Client", hdr.name)
	}
	if hdr.version != "" {
		req.Header.Set("X-Nektar-Client-Version", hdr.version)
	}
	if hdr.mcpApps {
		req.Header.Set("X-Nektar-MCP-Apps", "1")
	}
	return hc.Do(req)
}

func writeBridgeHTTPResponse(out io.Writer, reqID json.RawMessage, hasID bool, status int, ct string, body []byte) {
	// Notifications (202 Accepted or empty 2xx body) produce no stdout frame.
	if status == http.StatusAccepted || (status >= 200 && status < 300 && len(bytes.TrimSpace(body)) == 0) {
		return
	}
	if status < 200 || status >= 300 {
		if hasID {
			writeJSONRPCBridgeError(out, reqID, -32000, summarizeBridgeHTTPError(status, body))
		}
		return
	}
	if strings.Contains(ct, "text/event-stream") {
		for ln := range strings.SplitSeq(string(body), "\n") {
			if after, ok := strings.CutPrefix(ln, "data: "); ok {
				payload := strings.TrimSpace(after)
				if payload != "" && isValidJSONRPCFrame([]byte(payload)) {
					_, _ = fmt.Fprintln(out, payload)
				}
			}
		}
		return
	}
	trimmed := bytes.TrimSpace(body)
	if !isValidJSONRPCFrame(trimmed) {
		if hasID {
			writeJSONRPCBridgeError(out, reqID, -32000, "non-JSON-RPC response from nektar daemon: "+summarizeBridgeHTTPError(status, trimmed))
		}
		return
	}
	_, _ = fmt.Fprintln(out, string(trimmed))
}

func verifyDaemonNetworkMatch(hc *http.Client, daemonURL, expectedNet string) error {
	want := strings.TrimSpace(expectedNet)
	if want == "" {
		return nil
	}
	want = core.NormalizeNetwork(want)
	req, err := http.NewRequestWithContext(context.Background(), http.MethodGet, strings.TrimRight(daemonURL, "/")+"/v1/health", nil)
	if err != nil {
		return err
	}
	resp, err := hc.Do(req)
	if err != nil {
		return nil
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil
	}
	var h struct {
		Network string `json:"network"`
	}
	if json.NewDecoder(io.LimitReader(resp.Body, 4096)).Decode(&h) == nil && strings.TrimSpace(h.Network) != "" {
		got := core.NormalizeNetwork(h.Network)
		if got != want {
			return fmt.Errorf("%w: mcp bridge expected network %q, live daemon at %s is on %q", core.ErrCrossNetworkArtifact, want, daemonURL, got)
		}
	}
	return nil
}

// RunStdioBridge proxies newline-delimited JSON-RPC stdio (stdin -> stdout) to a live daemon's
// Streamable HTTP `/mcp` endpoint so Claude Code, Cursor, Codex, and Hermes share one daemon seamlessly.
func RunStdioBridge(ctx context.Context, daemonURL, bearerToken string, in io.Reader, out io.Writer) error {
	return RunStdioBridgeForNetwork(ctx, daemonURL, bearerToken, os.Getenv("NEKTAR_NETWORK"), in, out)
}

// RunStdioBridgeForNetwork proxies stdio MCP JSON-RPC while strictly enforcing expectedNetwork against `/v1/health`.
func RunStdioBridgeForNetwork(ctx context.Context, daemonURL, bearerToken, expectedNetwork string, in io.Reader, out io.Writer) error {
	if !core.IsLoopbackEndpointURL(daemonURL) {
		return fmt.Errorf("mcp bridge: refusing non-loopback daemon URL %q", daemonURL)
	}
	endpoint := strings.TrimRight(daemonURL, "/") + "/mcp"
	hc := &http.Client{Timeout: 60 * time.Second}
	if err := verifyDaemonNetworkMatch(hc, daemonURL, expectedNetwork); err != nil {
		return err
	}
	sc := bufio.NewScanner(in)
	sc.Buffer(make([]byte, 0, 64*1024), 8*1024*1024)
	var clientHdr bridgeClientHeaders

	for sc.Scan() {
		select {
		case <-ctx.Done():
			return nil
		default:
		}
		line := strings.TrimSpace(sc.Text())
		if line == "" {
			continue
		}
		inspectBridgeInitializeLine(line, &clientHdr)
		reqID, hasID := extractJSONRPCID([]byte(line))

		resp, err := postBridgeLine(ctx, hc, endpoint, bearerToken, line, clientHdr)
		if err != nil {
			// On connection refused / daemon restart, re-discover the live daemon once.
			// When expectedNetwork is explicitly pinned (--network / NEKTAR_NETWORK), enforce strict match;
			// otherwise (default `nektar mcp`), hot-rebind seamlessly across `nektar switch-network`!
			if info, ok := detectLiveDaemonFn(""); ok && info != nil && strings.TrimSpace(info.URL) != "" {
				if strings.TrimSpace(expectedNetwork) != "" {
					if mErr := verifyDaemonNetworkMatch(hc, info.URL, expectedNetwork); mErr != nil {
						if hasID {
							writeJSONRPCBridgeError(out, reqID, -32000, mErr.Error())
						}
						return mErr
					}
				}
				endpoint = strings.TrimRight(info.URL, "/") + "/mcp"
				if info.AuthToken != "" {
					bearerToken = info.AuthToken
				} else if info.Token != "" {
					bearerToken = info.Token
				}
				resp, err = postBridgeLine(ctx, hc, endpoint, bearerToken, line, clientHdr)
			}
		}
		if err != nil {
			if hasID {
				writeJSONRPCBridgeError(out, reqID, -32000, err.Error())
			}
			continue
		}
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 8<<20))
		ct := resp.Header.Get("Content-Type")
		status := resp.StatusCode
		resp.Body.Close()
		writeBridgeHTTPResponse(out, reqID, hasID, status, ct, body)
	}
	return sc.Err()
}
