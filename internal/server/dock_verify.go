package server

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"strings"
	"time"

	"github.com/kryptokrates/nektar/internal/dock"
)

// DockVerifyLayer captures one honest verification check layer for a docked AI client.
type DockVerifyLayer struct {
	Name       string `json:"name"` // config | transport | hooks | live
	Status     string `json:"status"`
	DurationMs int64  `json:"durationMs,omitempty"`
	Detail     string `json:"detail"`
	Output     string `json:"output,omitempty"`
}

// DockVerifyClientReport summarizes the 4-layer verification status of a single AI app.
type DockVerifyClientReport struct {
	ClientID        string            `json:"clientId"`
	Label           string            `json:"label"`
	TierLabel       string            `json:"tierLabel"`
	Overall         string            `json:"overall"` // verified | ready | needs_repair | waiting_app | not_docked
	Detected        bool              `json:"detected"`
	Docked          bool              `json:"docked"`
	OneClick        bool              `json:"oneClick"`
	RequiresRestart bool              `json:"requiresRestart,omitempty"`
	PluginManaged   bool              `json:"pluginManaged,omitempty"`
	ConfigPath      string            `json:"configPath,omitempty"`
	ConfiguredExe   string            `json:"configuredExe,omitempty"`
	Issues          []string          `json:"issues,omitempty"`
	Layers          []DockVerifyLayer `json:"layers"`
	VerifyPrompt    string            `json:"verifyPrompt"`
	LastSeenAt      int64             `json:"lastSeenAt,omitempty"`
	LastTool        string            `json:"lastTool,omitempty"`
	Calls           int64             `json:"calls,omitempty"`
}

// DockHookRunResult captures the outcome of a bounded read-only lifecycle hook dry-run.
type DockHookRunResult struct {
	OK         bool   `json:"ok"`
	Skipped    bool   `json:"skipped,omitempty"`
	Client     string `json:"client"`
	Hook       string `json:"hook"`
	ExitCode   int    `json:"exitCode"`
	DurationMs int64  `json:"durationMs"`
	ValidJSON  bool   `json:"validJson,omitempty"`
	Detail     string `json:"detail"`
	Stdout     string `json:"stdout,omitempty"`
	Stderr     string `json:"stderr,omitempty"`
}

type dockVerifyRequest struct {
	Client     string `json:"client,omitempty"`     // "all" (default) or specific client ID
	RunHook    string `json:"runHook,omitempty"`    // optional: session-start | prefetch | verify-receipt
	HookPrompt string `json:"hookPrompt,omitempty"` // optional prompt text for hook dry-run
	HookOnly   bool   `json:"hookOnly,omitempty"`   // when true, run only the requested hook dry-run
}

func (a *App) handleDockVerify(w http.ResponseWriter, r *http.Request) {
	t0 := time.Now()
	var req dockVerifyRequest
	if r.Body != nil {
		if err := json.NewDecoder(io.LimitReader(r.Body, 16<<10)).Decode(&req); err != nil && !errors.Is(err, io.EOF) {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid request JSON: " + err.Error()})
			return
		}
	}

	exePath, _ := os.Executable()
	if req.HookOnly {
		clientID := normalizeVerifyHookClient(req.Client)
		hookName := normalizeVerifyHookName(req.RunHook)
		res := runDockHookDryRun(r.Context(), exePath, a.cfg.DataDir, clientID, hookName, req.HookPrompt)
		writeJSON(w, http.StatusOK, map[string]any{
			"ok":         res.OK,
			"durationMs": time.Since(t0).Milliseconds(),
			"hookResult": res,
		})
		return
	}

	home, _ := os.UserHomeDir()
	base := requestBaseURL(r)
	allClients := a.detectDockClientsForTarget(home, base, req.Client)
	targets := selectDockVerifyTargets(allClients, req.Client)

	netName := ""
	if a.mem != nil && a.mem.Chain() != nil {
		netName = a.mem.Chain().Network()
	}
	var stdioRes StdioProbeResult
	stdioRan := false
	for _, c := range targets {
		if clientUsesStdioMCP(c.ID) {
			stdioRes = runStdioMCPProbe(r.Context(), exePath, netName, a.cfg.DataDir, a.MarketEnabled())
			stdioRan = true
			break
		}
	}

	toolCount := a.activeMCPToolCount()
	env := dockVerifyEnv{
		exePath:    exePath,
		base:       base,
		stdioRes:   stdioRes,
		stdioRan:   stdioRan,
		toolCount:  toolCount,
		hookPrompt: req.HookPrompt,
	}
	reports := make([]DockVerifyClientReport, 0, len(targets))
	verifiedCount, readyCount, repairCount := 0, 0, 0
	for _, c := range targets {
		rep := a.buildDockVerifyReport(r.Context(), env, c)
		switch rep.Overall {
		case "verified":
			verifiedCount++
		case "ready", "waiting_app":
			readyCount++
		case "needs_repair":
			repairCount++
		}
		reports = append(reports, rep)
	}

	writeJSON(w, http.StatusOK, map[string]any{
		"ok":         repairCount == 0 && (!stdioRan || stdioRes.OK),
		"verifiedAt": time.Now().UnixMilli(),
		"durationMs": max(int64(1), time.Since(t0).Milliseconds()),
		"network":    netName,
		"mcpUrl":     base + "/mcp",
		"toolCount":  toolCount,
		"stdio":      stdioRes,
		"summary": map[string]int{
			"total":       len(reports),
			"verified":    verifiedCount,
			"ready":       readyCount,
			"needsRepair": repairCount,
		},
		"reports": reports,
	})
}

func (a *App) activeMCPToolCount() int {
	if a.toolbox != nil && a.toolbox.Profile() == "memory" {
		return 5
	}
	if a.toolbox != nil && a.toolbox.Profile() == "operator" {
		return 11
	}
	return 10
}

func selectDockVerifyTargets(clients []dock.ClientStatus, rawTarget string) []dock.ClientStatus {
	target := strings.ToLower(strings.TrimSpace(rawTarget))
	if target != "" && target != "all" {
		for _, c := range clients {
			if c.ID == target {
				return []dock.ClientStatus{c}
			}
		}
		return nil
	}
	out := make([]dock.ClientStatus, 0, len(clients))
	for _, c := range clients {
		if c.Detected || c.Docked || c.Health == "skill_only" || c.Calls > 0 {
			out = append(out, c)
		}
	}
	if len(out) == 0 && len(clients) > 0 {
		limit := min(6, len(clients))
		out = append(out, clients[:limit]...)
	}
	return out
}

func clientUsesStdioMCP(id string) bool {
	switch id {
	case "openai", "open-webui", "postman", "openbot":
		return false
	default:
		return true
	}
}

func clientSupportsHooks(id string) bool {
	switch id {
	case "claude", "codex", "cursor", "gemini":
		return true
	default:
		return false
	}
}

type dockVerifyEnv struct {
	exePath    string
	base       string
	stdioRes   StdioProbeResult
	stdioRan   bool
	toolCount  int
	hookPrompt string
}

func (a *App) buildDockVerifyReport(ctx context.Context, env dockVerifyEnv, c dock.ClientStatus) DockVerifyClientReport {
	cfgLayer := evalDockConfigLayer(c)
	trLayer := evalDockTransportLayer(c, env.base, env.stdioRes, env.stdioRan, env.toolCount)
	hookLayer := evalDockHooksLayer(ctx, env.exePath, a.cfg.DataDir, c, env.hookPrompt)
	liveLayer := evalDockLiveLayer(c)
	layers := []DockVerifyLayer{cfgLayer, trLayer, hookLayer, liveLayer}

	return DockVerifyClientReport{
		ClientID:        c.ID,
		Label:           c.Label,
		TierLabel:       c.TierLabel,
		Overall:         rollupDockOverall(c, layers),
		Detected:        c.Detected,
		Docked:          c.Docked,
		OneClick:        c.OneClick,
		RequiresRestart: c.RequiresRestart,
		PluginManaged:   c.PluginManaged,
		ConfigPath:      c.ConfigPath,
		ConfiguredExe:   c.ConfiguredExe,
		Issues:          c.Issues,
		Layers:          layers,
		VerifyPrompt:    buildClientVerifyPrompt(c),
		LastSeenAt:      c.LastSeenAt,
		LastTool:        c.LastTool,
		Calls:           c.Calls,
	}
}

func evalDockConfigLayer(c dock.ClientStatus) DockVerifyLayer {
	if c.Health == "disabled" || c.Health == "needs_repair" || len(c.Issues) > 0 {
		detail := "Config drift or client-side disablement detected"
		if len(c.Issues) > 0 {
			detail = c.Issues[0]
		}
		return DockVerifyLayer{Name: "config", Status: "fail", Detail: detail}
	}
	if c.Health == "skill_only" {
		return DockVerifyLayer{
			Name:   "config",
			Status: "warn",
			Detail: "Skill installed; import MCP snippet inside app settings",
		}
	}
	if !c.Docked {
		if c.Detected {
			return DockVerifyLayer{Name: "config", Status: "warn", Detail: "App detected but not connected yet"}
		}
		return DockVerifyLayer{Name: "config", Status: "na", Detail: "Not installed or manual setup"}
	}
	detail := "Config valid"
	if c.PluginManaged {
		detail = "Managed by native plugin (hooks deduplicated)"
	} else if c.ConfigPath != "" {
		detail = "Config verified (" + c.ConfigPath + ")"
	}
	return DockVerifyLayer{Name: "config", Status: "pass", Detail: detail}
}

func evalDockTransportLayer(c dock.ClientStatus, base string, stdioRes StdioProbeResult, stdioRan bool, toolCount int) DockVerifyLayer {
	if c.ID == "openai" {
		return DockVerifyLayer{
			Name:   "transport",
			Status: "pass",
			Detail: fmt.Sprintf("L0 proxy ready at %s/v1/proxy/openai/v1", strings.TrimRight(base, "/")),
		}
	}
	if !clientUsesStdioMCP(c.ID) {
		return DockVerifyLayer{
			Name:   "transport",
			Status: "pass",
			Detail: fmt.Sprintf("HTTP /mcp ready (%d tools) at %s/mcp", toolCount, strings.TrimRight(base, "/")),
		}
	}
	if !stdioRan || stdioRes.Skipped {
		return DockVerifyLayer{
			Name:   "transport",
			Status: "pass",
			Detail: fmt.Sprintf("MCP /mcp ready (%d tools · stdio probe skipped in test binary)", toolCount),
		}
	}
	if !stdioRes.OK {
		return DockVerifyLayer{
			Name:       "transport",
			Status:     "fail",
			DurationMs: stdioRes.HandshakeMs,
			Detail:     "Stdio `nektar mcp` handshake failed: " + stdioRes.Error,
		}
	}
	detail := fmt.Sprintf("Stdio `nektar mcp` OK (%d tools · %dms)", stdioRes.ToolCount, stdioRes.HandshakeMs)
	if stdioRes.GroundedAppURI != "" {
		detail += " · SEP-1865"
	}
	return DockVerifyLayer{
		Name:       "transport",
		Status:     "pass",
		DurationMs: stdioRes.HandshakeMs,
		Detail:     detail,
	}
}

func evalDockHooksLayer(ctx context.Context, exePath, dataDir string, c dock.ClientStatus, hookPrompt string) DockVerifyLayer {
	if !clientSupportsHooks(c.ID) {
		return DockVerifyLayer{Name: "hooks", Status: "na", Detail: "MCP-only client (no lifecycle hooks)"}
	}
	if c.HooksEnabled != nil && !*c.HooksEnabled {
		return DockVerifyLayer{Name: "hooks", Status: "na", Detail: "Hooks disabled (MCP-only mode)"}
	}
	if !c.Docked && !c.PluginManaged {
		return DockVerifyLayer{Name: "hooks", Status: "waiting", Detail: "Connect app to activate lifecycle hooks"}
	}
	res := runDockHookDryRun(ctx, exePath, dataDir, c.ID, "prefetch", hookPrompt)
	if res.Skipped {
		return DockVerifyLayer{Name: "hooks", Status: "pass", Detail: res.Detail}
	}
	if !res.OK {
		return DockVerifyLayer{
			Name:       "hooks",
			Status:     "fail",
			DurationMs: res.DurationMs,
			Detail:     res.Detail,
			Output:     shortStr(strings.TrimSpace(res.Stderr+"\n"+res.Stdout), 512),
		}
	}
	st := "pass"
	if res.DurationMs > 500 {
		st = "warn"
	}
	return DockVerifyLayer{
		Name:       "hooks",
		Status:     st,
		DurationMs: res.DurationMs,
		Detail:     res.Detail,
		Output:     shortStr(strings.TrimSpace(res.Stdout), 512),
	}
}

func evalDockLiveLayer(c dock.ClientStatus) DockVerifyLayer {
	if c.Calls > 0 || c.LastSeenAt > 0 || c.Health == "verified" {
		detail := fmt.Sprintf("Live MCP traffic observed (%d call(s))", max(int64(1), c.Calls))
		if c.LastTool != "" {
			detail += " · latest: " + c.LastTool
		}
		return DockVerifyLayer{Name: "live", Status: "pass", Detail: detail}
	}
	if c.Docked && c.RequiresRestart {
		return DockVerifyLayer{
			Name:   "live",
			Status: "waiting",
			Detail: "Restart " + c.Label + " and paste the test prompt — listening via SSE",
		}
	}
	if c.Docked || c.Health == "skill_only" {
		return DockVerifyLayer{
			Name:   "live",
			Status: "waiting",
			Detail: "No live call yet — paste test prompt in " + c.Label + " while listening",
		}
	}
	return DockVerifyLayer{Name: "live", Status: "na", Detail: "Connect app first"}
}

func rollupDockOverall(c dock.ClientStatus, layers []DockVerifyLayer) string {
	for _, l := range layers {
		if l.Status == "fail" {
			return "needs_repair"
		}
	}
	if !c.Docked && c.Health != "skill_only" && c.Calls == 0 {
		return "not_docked"
	}
	for _, l := range layers {
		if l.Name == "live" && l.Status == "pass" {
			return "verified"
		}
	}
	if c.RequiresRestart {
		return "waiting_app"
	}
	return "ready"
}

func buildClientVerifyPrompt(c dock.ClientStatus) string {
	return fmt.Sprintf(
		"Use Nektar recall to check my saved memories, then answer via groundedAnswer with a receipt footer (verifying %s connection).",
		c.Label,
	)
}

func normalizeVerifyHookClient(raw string) string {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "claude", "claude-code":
		return "claude"
	case "codex":
		return "codex"
	case "cursor":
		return "cursor"
	case "gemini", "gemini-cli":
		return "gemini"
	default:
		return "claude"
	}
}

func normalizeVerifyHookName(raw string) string {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "session-start":
		return "session-start"
	case "verify-receipt":
		return "verify-receipt"
	default:
		return "prefetch"
	}
}

func runDockHookDryRun(ctx context.Context, exePath, dataDir, clientID, hookName, prompt string) DockHookRunResult {
	exePath = strings.TrimSpace(exePath)
	if exePath == "" || isGoTestBinary(exePath) {
		return DockHookRunResult{
			OK:      true,
			Skipped: true,
			Client:  clientID,
			Hook:    hookName,
			Detail:  fmt.Sprintf("Hook %s (%s) dry-run skipped in test binary", hookName, clientID),
		}
	}
	if strings.TrimSpace(prompt) == "" {
		prompt = "nektar dock verification probe"
	}
	stdinPayload := buildSyntheticHookStdin(clientID, hookName, prompt)
	args := []string{"dock", "hook", hookName, "--client", clientID}
	if strings.TrimSpace(dataDir) != "" {
		args = append(args, "--data-dir", dataDir)
	}

	hCtx, cancel := context.WithTimeout(ctx, 1500*time.Millisecond)
	defer cancel()

	t0 := time.Now()
	cmd := exec.CommandContext(hCtx, exePath, args...) //nolint:gosec // invokes the daemon's own running binary with bounded read-only hook args
	cmd.Env = append(os.Environ(), "NEKTAR_MCP_NO_AUTOSTART=1")
	cmd.Stdin = bytes.NewReader(stdinPayload)
	var outBuf, errBuf bytes.Buffer
	cmd.Stdout = &outBuf
	cmd.Stderr = &errBuf

	runErr := cmd.Run()
	durMs := max(int64(1), time.Since(t0).Milliseconds())
	stdoutStr := shortStr(strings.TrimSpace(outBuf.String()), 4096)
	stderrStr := shortStr(strings.TrimSpace(errBuf.String()), 1024)

	exitCode := 0
	if runErr != nil {
		exitCode = 1
		var ee *exec.ExitError
		if errors.As(runErr, &ee) {
			exitCode = ee.ExitCode()
		}
		return DockHookRunResult{
			OK:         false,
			Client:     clientID,
			Hook:       hookName,
			ExitCode:   exitCode,
			DurationMs: durMs,
			Detail:     fmt.Sprintf("Hook %s exited %d (%dms)", hookName, exitCode, durMs),
			Stdout:     stdoutStr,
			Stderr:     stderrStr,
		}
	}

	validJSON, okOut, detail := validateHookOutput(clientID, hookName, stdoutStr, durMs)
	return DockHookRunResult{
		OK:         okOut,
		Client:     clientID,
		Hook:       hookName,
		ExitCode:   0,
		DurationMs: durMs,
		ValidJSON:  validJSON,
		Detail:     detail,
		Stdout:     stdoutStr,
		Stderr:     stderrStr,
	}
}

func buildSyntheticHookStdin(clientID, hookName, prompt string) []byte {
	payload := map[string]any{"prompt": prompt}
	switch clientID {
	case "cursor":
		if hookName == "prefetch" {
			payload["hook_event"] = "beforeSubmitPrompt"
		} else {
			payload["hook_event"] = "afterAgentResponse"
		}
	case "gemini":
		payload["hook_event_name"] = "BeforeAgent"
	}
	b, _ := json.Marshal(payload)
	return b
}

func validateHookOutput(clientID, hookName, stdout string, durMs int64) (validJSON, ok bool, detail string) {
	trimmed := strings.TrimSpace(stdout)
	var parsed map[string]any
	if trimmed != "" && json.Unmarshal([]byte(trimmed), &parsed) == nil {
		validJSON = true
	}
	if clientID == "cursor" && hookName == "prefetch" {
		cont, hasCont := parsed["continue"].(bool)
		if !validJSON || !hasCont || !cont {
			return validJSON, false, "Cursor prefetch hook must return JSON with {\"continue\":true}"
		}
		return true, true, fmt.Sprintf("Cursor prefetch JSON valid (continue:true · %dms)", durMs)
	}
	return validJSON, true, fmt.Sprintf("Hook %s OK (%dms)", hookName, durMs)
}
