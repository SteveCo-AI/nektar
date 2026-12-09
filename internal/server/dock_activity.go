package server

import (
	"context"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// ClientActivity records live MCP / REST tool traffic observed from a docked AI client.
type ClientActivity struct {
	ClientID      string `json:"clientId"`
	ClientName    string `json:"clientName"`
	ClientVersion string `json:"clientVersion,omitempty"`
	LastSeenAt    int64  `json:"lastSeenAt"`
	LastTool      string `json:"lastTool,omitempty"`
	Calls         int64  `json:"calls"`
}

type dockActivityTracker struct {
	mu         sync.RWMutex
	clients    map[string]ClientActivity
	lastNotify map[string]int64
	onActivity func(clientID string, firstSeen bool)
}

func newDockActivityTracker() *dockActivityTracker {
	return &dockActivityTracker{
		clients:    make(map[string]ClientActivity, 16),
		lastNotify: make(map[string]int64, 16),
	}
}

func (t *dockActivityTracker) SetOnActivity(fn func(clientID string, firstSeen bool)) {
	if t == nil {
		return
	}
	t.mu.Lock()
	t.onActivity = fn
	t.mu.Unlock()
}

func normalizeDockClientID(raw string) string {
	low := strings.ToLower(strings.TrimSpace(raw))
	if low == "" || low == "local" || low == "nektar" || strings.HasPrefix(low, "nektar-") {
		return ""
	}
	switch {
	case strings.Contains(low, "claude-desktop") || strings.Contains(low, "claude desktop") || strings.Contains(low, "claude-ai"):
		return "claude-desktop"
	case strings.Contains(low, "claude"):
		return "claude"
	case strings.Contains(low, "antigravity") || strings.Contains(low, "agy"):
		return "antigravity"
	case strings.Contains(low, "cursor"):
		return "cursor"
	case strings.Contains(low, "codex"):
		return "codex"
	case strings.Contains(low, "windsurf") || strings.Contains(low, "codeium"):
		return "windsurf"
	case strings.Contains(low, "copilot"):
		return "copilot"
	case strings.Contains(low, "vscode") || strings.Contains(low, "vs code") || strings.Contains(low, "visual studio code"):
		return "vscode"
	case strings.Contains(low, "zed"):
		return "zed"
	case strings.Contains(low, "roo"):
		return "roo-code"
	case strings.Contains(low, "cline"):
		return "cline"
	case strings.Contains(low, "opencode"):
		return "opencode"
	case strings.Contains(low, "openbot"):
		return "openbot"
	case strings.Contains(low, "openclaw"):
		return "openclaw"
	case strings.Contains(low, "hermes"):
		return "hermes"
	case strings.Contains(low, "gemini"):
		return "gemini"
	case strings.Contains(low, "continue"):
		return "continue"
	case strings.Contains(low, "goose"):
		return "goose"
	case strings.Contains(low, "postman"):
		return "postman"
	default:
		return ""
	}
}

func (t *dockActivityTracker) Record(rawClient, version, tool string) {
	if t == nil {
		return
	}
	id := normalizeDockClientID(rawClient)
	if id == "" {
		return
	}
	nowMs := time.Now().UnixMilli()
	var notifyFn func(string, bool)
	var firstSeen bool
	t.mu.Lock()
	cur := t.clients[id]
	firstSeen = cur.Calls == 0
	cur.ClientID = id
	if strings.TrimSpace(rawClient) != "" {
		cur.ClientName = strings.TrimSpace(rawClient)
	}
	if strings.TrimSpace(version) != "" {
		cur.ClientVersion = strings.TrimSpace(version)
	}
	cur.LastSeenAt = nowMs
	if strings.TrimSpace(tool) != "" {
		cur.LastTool = strings.TrimSpace(tool)
	}
	cur.Calls++
	t.clients[id] = cur
	if t.onActivity != nil && (firstSeen || nowMs-t.lastNotify[id] >= 1500) {
		t.lastNotify[id] = nowMs
		notifyFn = t.onActivity
	}
	t.mu.Unlock()
	if notifyFn != nil {
		notifyFn(id, firstSeen)
	}
}

func (t *dockActivityTracker) Snapshot() map[string]ClientActivity {
	if t == nil {
		return nil
	}
	t.mu.RLock()
	defer t.mu.RUnlock()
	if len(t.clients) == 0 {
		return nil
	}
	out := make(map[string]ClientActivity, len(t.clients))
	for k, v := range t.clients {
		out[k] = v
	}
	return out
}

type mcpClientMetaCtxKey struct{}

type mcpClientMeta struct {
	Name    string
	Version string
	MCPApps bool
}

func withMCPClientMeta(ctx context.Context, meta mcpClientMeta) context.Context {
	return context.WithValue(ctx, mcpClientMetaCtxKey{}, meta)
}

func mcpClientMetaFrom(ctx context.Context) (mcpClientMeta, bool) {
	m, ok := ctx.Value(mcpClientMetaCtxKey{}).(mcpClientMeta)
	return m, ok
}

func (a *App) withMCPClientTracking(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		cName := strings.TrimSpace(r.Header.Get("X-Nektar-Client"))
		cVer := strings.TrimSpace(r.Header.Get("X-Nektar-Client-Version"))
		mcpApps := strings.TrimSpace(r.Header.Get("X-Nektar-MCP-Apps")) == "1"
		if cName == "" {
			cName = inferCallerLabel(r)
		}
		if cName != "" && a.toolbox != nil && a.toolbox.activity != nil {
			a.toolbox.activity.Record(cName, cVer, "")
		}
		ctx := withMCPClientMeta(r.Context(), mcpClientMeta{
			Name:    cName,
			Version: cVer,
			MCPApps: mcpApps,
		})
		next.ServeHTTP(w, r.WithContext(ctx))
	})
}

// StdioProbeResult reports the outcome of a real out-of-process stdio MCP handshake (`nektar mcp`).
type StdioProbeResult struct {
	OK             bool     `json:"ok"`
	Skipped        bool     `json:"skipped,omitempty"`
	HandshakeMs    int64    `json:"handshakeMs"`
	ToolCount      int      `json:"toolCount"`
	Tools          []string `json:"tools,omitempty"`
	GroundedAppURI string   `json:"groundedAppUri,omitempty"`
	Executable     string   `json:"executable,omitempty"`
	Error          string   `json:"error,omitempty"`
}

func isGoTestBinary(exePath string) bool {
	base := strings.ToLower(filepath.Base(strings.TrimSpace(exePath)))
	return strings.HasSuffix(base, ".test") || strings.HasSuffix(base, ".test.exe")
}

// runStdioMCPProbe spawns the active nektar binary in `mcp` stdio mode and executes a real
// JSON-RPC `initialize` -> `tools/list` handshake (read-only, zero sats spent) with a 5s timeout.
func runStdioMCPProbe(ctx context.Context, exePath, network, dataDir string, enableMarket bool) StdioProbeResult {
	exePath = strings.TrimSpace(exePath)
	if exePath == "" {
		if p, err := os.Executable(); err == nil {
			exePath = p
		}
	}
	if exePath == "" || isGoTestBinary(exePath) {
		return StdioProbeResult{OK: true, Skipped: true, Executable: exePath}
	}
	pCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()

	args := []string{"mcp"}
	if d := strings.TrimSpace(dataDir); d != "" {
		args = append(args, "--data-dir", d)
	}
	if n := strings.TrimSpace(network); n != "" {
		args = append(args, "--network", n)
	}
	if enableMarket {
		args = append(args, "--enable-market")
	}
	t0 := time.Now()
	cmd := exec.CommandContext(pCtx, exePath, args...) //nolint:gosec // probes the daemon's own running binary
	cmd.Env = append(os.Environ(), "NEKTAR_MCP_NO_AUTOSTART=1")

	cli := mcp.NewClient(&mcp.Implementation{Name: "nektar-dock-probe", Version: "0.1.0"}, nil)
	sess, err := cli.Connect(pCtx, &mcp.CommandTransport{Command: cmd}, nil)
	if err != nil {
		return StdioProbeResult{
			OK:          false,
			HandshakeMs: time.Since(t0).Milliseconds(),
			Executable:  exePath,
			Error:       err.Error(),
		}
	}
	defer sess.Close()

	listRes, lErr := sess.ListTools(pCtx, &mcp.ListToolsParams{})
	if lErr != nil {
		return StdioProbeResult{
			OK:          false,
			HandshakeMs: time.Since(t0).Milliseconds(),
			Executable:  exePath,
			Error:       lErr.Error(),
		}
	}
	names := make([]string, 0, len(listRes.Tools))
	var appURI string
	for _, tl := range listRes.Tools {
		names = append(names, tl.Name)
		if tl.Name == "groundedAnswer" && tl.Meta != nil {
			if uiMap, ok := tl.Meta["ui"].(map[string]any); ok {
				if u, ok2 := uiMap["resourceUri"].(string); ok2 {
					appURI = u
				}
			}
		}
	}
	return StdioProbeResult{
		OK:             true,
		HandshakeMs:    max(int64(1), time.Since(t0).Milliseconds()),
		ToolCount:      len(names),
		Tools:          names,
		GroundedAppURI: appURI,
		Executable:     exePath,
	}
}
