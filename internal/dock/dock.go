package dock

import (
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
)

// BundleFile is one embedded adapter file (OpenClaw plugin source).
type BundleFile struct {
	Path    string `json:"path"`
	Content string `json:"content"`
}

// ClientStatus describes one AI client detected (or dockable) on this machine.
type ClientStatus struct {
	ID              string   `json:"id"`
	Label           string   `json:"label"`
	Tier            string   `json:"tier"`      // L1 | L2 | L3
	TierLabel       string   `json:"tierLabel"` // plain-English description
	Summary         string   `json:"summary"`
	ConfigPath      string   `json:"configPath"`
	Detected        bool     `json:"detected"`
	BinaryFound     bool     `json:"binaryFound,omitempty"`
	Docked          bool     `json:"docked"`
	OneClick        bool     `json:"oneClick"`
	RequiresRestart bool     `json:"requiresRestart,omitempty"` // true for GUI/IDE/gateway apps that do not hot-reload MCP configs
	PluginManaged   bool     `json:"pluginManaged,omitempty"`   // true when native plugin (e.g. Claude Code plugin) manages hooks
	Health          string   `json:"health,omitempty"`          // verified | configured | skill_only | needs_repair | disabled | ready | not_detected
	ConfiguredExe   string   `json:"configuredExe,omitempty"`   // command path parsed from the client's MCP config
	Issues          []string `json:"issues,omitempty"`          // drift, missing binary, duplicate hooks, or client-side disablement diagnostics
	HooksEnabled    *bool    `json:"hooksEnabled,omitempty"`    // whether lifecycle hooks are active
	LastSeenAt      int64    `json:"lastSeenAt,omitempty"`      // unix ms of latest live MCP/HTTP tool call from this client
	LastTool        string   `json:"lastTool,omitempty"`        // latest tool invoked by this client
	Calls           int64    `json:"calls,omitempty"`           // count of live MCP/HTTP calls observed in this daemon session
	Note            string   `json:"note,omitempty"`
}

// ApplyResult summarizes what Apply changed (or would change) for one client.
type ApplyResult struct {
	Client          string   `json:"client"`
	Label           string   `json:"label"`
	Level           string   `json:"level"`
	Changed         bool     `json:"changed"`
	RequiresRestart bool     `json:"requiresRestart,omitempty"`
	Files           []string `json:"files,omitempty"`
	Notes           []string `json:"notes,omitempty"`
	Error           string   `json:"error,omitempty"`
}

// Options configures a dock Apply, ApplyProject, or Uninstall run.
type Options struct {
	Home         string
	ExePath      string
	LiveURL      string
	Token        string
	EnableMarket bool
	DisableHooks bool // keep MCP docked without installing lifecycle hooks (Claude, Codex, Cursor, Gemini)
	NativeSlot   bool // OpenClaw: install exclusive plugins.slots.memory plugin instead of conflict-free mcp.servers
	PinExe       bool // always write absolute ExePath even if `nektar` is on PATH pointing to the same binary
	Dry          bool
	Uninstall    bool
}

func resolveAppData(home string) string {
	appData := filepath.Join(home, "AppData", "Roaming")
	if isRealUserHome(home) {
		if envAD := strings.TrimSpace(os.Getenv("APPDATA")); envAD != "" {
			appData = envAD
		}
	}
	return appData
}

// resolveAntigravityDir selects Antigravity 2.0 (~/.gemini/config) when present,
// falling back to legacy ~/.gemini/antigravity for older installations.
func resolveAntigravityDir(home string) string {
	modern := filepath.Join(home, ".gemini", "config")
	legacy := filepath.Join(home, ".gemini", "antigravity")
	if dirExists(modern) {
		return modern
	}
	if dirExists(legacy) {
		return legacy
	}
	return modern
}

func resolveClinePath(home, appData string) string {
	standalone := filepath.Join(home, ".cline", "data", "settings", "cline_mcp_settings.json")
	if dirExists(filepath.Dir(standalone)) || fileExists(standalone) {
		return standalone
	}
	switch runtime.GOOS {
	case "darwin":
		return filepath.Join(home, "Library", "Application Support", "Code", "User", "globalStorage", "saoudrizwan.claude-dev", "settings", "cline_mcp_settings.json")
	case "windows":
		return filepath.Join(appData, "Code", "User", "globalStorage", "saoudrizwan.claude-dev", "settings", "cline_mcp_settings.json")
	default:
		return filepath.Join(home, ".config", "Code", "User", "globalStorage", "saoudrizwan.claude-dev", "settings", "cline_mcp_settings.json")
	}
}

func resolveGooseDir(home string) string {
	unixDir := filepath.Join(home, ".config", "goose")
	if runtime.GOOS == "windows" {
		winDir := filepath.Join(resolveAppData(home), "Block", "goose", "config")
		if dirExists(winDir) || !dirExists(unixDir) {
			return winDir
		}
	}
	return unixDir
}

func resolveHermesDir(home string) string {
	if envHome := strings.TrimSpace(os.Getenv("HERMES_HOME")); envHome != "" && isRealUserHome(home) {
		return envHome
	}
	if runtime.GOOS == "windows" {
		localHermes := filepath.Join(home, "AppData", "Local", "hermes")
		if dirExists(localHermes) {
			return localHermes
		}
		if localApp := strings.TrimSpace(os.Getenv("LOCALAPPDATA")); localApp != "" && isRealUserHome(home) {
			cand := filepath.Join(localApp, "hermes")
			if dirExists(cand) {
				return cand
			}
		}
	}
	return filepath.Join(home, ".hermes")
}

func dirExists(p string) bool {
	st, err := os.Stat(p)
	return err == nil && st.IsDir()
}

func fileExists(p string) bool {
	st, err := os.Stat(p)
	return err == nil && !st.IsDir()
}

func writeFileAtomic(dst string, data []byte, perm os.FileMode) error {
	if err := os.MkdirAll(filepath.Dir(dst), 0o750); err != nil {
		return err
	}
	tmp := dst + ".tmp"
	if err := os.WriteFile(tmp, data, perm); err != nil {
		return err
	}
	return os.Rename(tmp, dst)
}

// DetectAll inspects the user's home directory and reports every supported AI client and its dock status.
func DetectAll(home string) []ClientStatus {
	return DetectAllWithOptions(DetectOptions{Home: home})
}

// DetectAllWithOptions inspects all 21 registered AI clients via the declarative TargetSpec registry,
// checking PATH binaries + config dirs, AST config drift, Claude plugin dedup, and Cursor mcp-disabled.json.
func DetectAllWithOptions(opts DetectOptions) []ClientStatus {
	home := strings.TrimSpace(opts.Home)
	if home == "" {
		home, _ = os.UserHomeDir()
	}
	opts.Home = home
	checkPath := shouldCheckPath(opts)

	specs := AllTargets(home)
	filterID := strings.ToLower(strings.TrimSpace(opts.ClientID))
	var installedBins map[string]bool
	if checkPath {
		installedBins = lookupInstalledClientBinaries()
	}
	out := make([]ClientStatus, 0, len(specs))
	for _, t := range specs {
		if filterID != "" && t.ID != filterID {
			continue
		}
		out = append(out, detectSpec(home, t, installedBins[t.ID], opts))
	}
	return out
}

func detectSpec(home string, t TargetSpec, binFound bool, opts DetectOptions) ClientStatus {
	cs := ClientStatus{
		ID:              t.ID,
		Label:           t.Label,
		Tier:            t.Tier,
		TierLabel:       t.TierLabel,
		Summary:         t.Summary,
		ConfigPath:      t.Path,
		BinaryFound:     binFound,
		OneClick:        t.OneClick,
		RequiresRestart: t.RequiresRestart,
		Note:            t.Note,
	}

	switch t.Kind {
	case "json":
		detectJSONSpec(home, t, binFound, opts, &cs)
	case "continue":
		cs.Detected = dirExists(filepath.Join(home, ".continue"))
		cs.Docked = fileExists(t.Path)
		if cs.Docked {
			cs.ConfiguredExe, cs.Issues = inspectContinueYAMLHealth(t.Path, opts.ExpectedExe, opts.CheckMarket, opts.ExpectMarket)
		}
	case "codex":
		cs.Detected = dirExists(filepath.Join(home, ".codex")) || binFound
		cs.Docked = isCodexTOMLDocked(t.Path)
		if cs.Docked {
			cs.ConfiguredExe, cs.Issues = inspectCodexTOMLHealth(t.Path, opts.ExpectedExe, opts.CheckMarket, opts.ExpectMarket)
		}
		he := codexHooksEnabled(home)
		cs.HooksEnabled = &he
	case "hermes":
		cs.Detected = dirExists(filepath.Dir(t.Path)) || binFound
		cs.Docked = isYAMLMapChildPresent(t.Path, "mcp_servers", "nektar")
		if cs.Docked {
			cs.ConfiguredExe, cs.Issues = inspectYAMLChildHealth(t.Path, "mcp_servers", "nektar", opts.ExpectedExe, opts.CheckMarket, opts.ExpectMarket)
		}
	case "openclaw":
		ocDir := filepath.Dir(t.Path)
		cs.Detected = dirExists(ocDir)
		mode, ok := inspectOpenClawDockedMode(ocDir, t.Path)
		cs.Docked = ok
		switch mode {
		case "native_slot":
			cs.Tier = "L3"
			cs.TierLabel = "Native Memory Slot"
		case "mcp":
			cs.Tier = "L2"
			cs.TierLabel = "MCP + Skill"
			cs.ConfiguredExe, cs.Issues = inspectOpenClawMCPHealth(t.Path, opts.ExpectedExe, opts.CheckMarket, opts.ExpectMarket)
		}
	case "goose":
		cs.Detected = dirExists(filepath.Dir(t.Path)) || binFound
		cs.Docked = isYAMLMapChildPresent(t.Path, "extensions", "nektar")
		if cs.Docked {
			cs.ConfiguredExe, cs.Issues = inspectYAMLChildHealth(t.Path, "extensions", "nektar", opts.ExpectedExe, opts.CheckMarket, opts.ExpectMarket)
		}
	case "openbot":
		openbotDir := resolveOpenBotDir(home)
		universalSkill := filepath.Join(home, ".agents", "skills", "nektar-memory", "SKILL.md")
		cs.Detected = dirExists(openbotDir) || binFound || fileExists(t.Path)
		// OpenBot has no auto-patched MCP config yet: report skill_only honestly rather than fake Docked=true.
		if fileExists(universalSkill) && fileExists(t.Path) {
			cs.Health = "skill_only"
			return cs
		}
	case "openai":
		cs.Detected = dirExists(filepath.Join(home, ".openai")) || fileExists(t.Path)
		cs.Docked = fileExists(t.Path)
	case "open-webui":
		cs.Detected = dirExists(filepath.Join(home, ".open-webui")) || fileExists(t.Path)
		cs.Docked = fileExists(t.Path)
	case "postman":
		cs.Detected = dirExists(filepath.Join(home, ".postman")) || fileExists(t.Path)
		cs.Docked = fileExists(t.Path)
	}

	cs.Health = computeClientHealth(cs)
	return cs
}

func detectJSONSpec(home string, t TargetSpec, binFound bool, opts DetectOptions, cs *ClientStatus) {
	cs.Detected = detectJSONTarget(home, t) || binFound
	cs.Docked = IsJSONEntryDocked(t.Path, t.RootKey, "nektar")
	if cs.Docked {
		cs.ConfiguredExe, cs.Issues = inspectJSONEntryHealth(t.Path, t.RootKey, t.Mode, opts.ExpectedExe, opts.CheckMarket, opts.ExpectMarket)
	}
	switch t.ID {
	case "claude":
		pluginInstalled := isClaudePluginInstalled(home)
		settingsHooks := claudeHooksEnabled(home)
		cs.PluginManaged = pluginInstalled
		he := pluginInstalled || settingsHooks
		cs.HooksEnabled = &he
		if pluginInstalled && settingsHooks {
			cs.Issues = append(cs.Issues, "duplicate hooks active in both Claude plugin and ~/.claude/settings.json (run Repair)")
		}
	case "cursor":
		if cs.Docked {
			if disabled := cursorDisabledProjects(home); len(disabled) > 0 {
				cs.Issues = append(cs.Issues, "disabled in Cursor project(s): "+strings.Join(disabled, ", "))
			}
		}
		he := cursorHooksEnabled(home)
		cs.HooksEnabled = &he
	case "gemini":
		he := geminiHooksEnabled(t.Path)
		cs.HooksEnabled = &he
	}
}

func mcpCommandArgs(enableMarket bool) []string {
	if enableMarket {
		return []string{"mcp", "--enable-market"}
	}
	return []string{"mcp"}
}

func entryPayload(t TargetSpec, exePath, mcpURL, tok string, enableMarket bool) any {
	mcpArgs := mcpCommandArgs(enableMarket)
	switch t.Mode {
	case "vscode":
		return map[string]any{"type": "stdio", "command": exePath, "args": mcpArgs}
	case "opencode":
		cmd := append([]string{exePath}, mcpArgs...)
		return map[string]any{"type": "local", "command": cmd, "enabled": true}
	case "http":
		e := map[string]any{"type": "http", "url": mcpURL}
		if tok != "" {
			e["headers"] = map[string]string{"Authorization": "Bearer " + tok}
		}
		return e
	case "gemini":
		e := map[string]any{"httpUrl": mcpURL}
		if tok != "" {
			e["headers"] = map[string]string{"Authorization": "Bearer " + tok}
		}
		return e
	default:
		return map[string]any{"command": exePath, "args": mcpArgs}
	}
}

func detectJSONTarget(home string, t TargetSpec) bool {
	switch t.ID {
	case "claude":
		return dirExists(filepath.Join(home, ".claude")) || fileExists(t.Path)
	case "antigravity":
		return dirExists(filepath.Join(home, ".gemini", "config")) ||
			dirExists(filepath.Join(home, ".gemini", "antigravity")) ||
			fileExists(t.Path)
	default:
		return dirExists(filepath.Dir(t.Path))
	}
}

// resolveStableCommand returns "nektar" when running against the real user home and `nektar` on PATH
// resolves to the same executable as exePath (preventing binary-path drift across upgrades/builds).
func resolveStableCommand(home, exePath string, pinExe bool) string {
	exePath = strings.TrimSpace(exePath)
	if exePath == "" {
		return "nektar"
	}
	if pinExe || !isRealUserHome(home) {
		return exePath
	}
	if looked, err := exec.LookPath("nektar"); err == nil && pathsEqual(looked, exePath) {
		return "nektar"
	}
	return exePath
}

func resolveDockContext(opts Options) (home, exePath, liveURL string) {
	home = strings.TrimSpace(opts.Home)
	if home == "" {
		home, _ = os.UserHomeDir()
	}
	exePath = strings.TrimSpace(opts.ExePath)
	if exePath == "" {
		if p, err := os.Executable(); err == nil && p != "" {
			exePath = p
		} else {
			exePath = "nektar"
		}
	}
	exePath = resolveStableCommand(home, exePath, opts.PinExe)
	liveURL = strings.TrimRight(strings.TrimSpace(opts.LiveURL), "/")
	if liveURL == "" {
		liveURL = "http://127.0.0.1:18420"
	}
	return home, exePath, liveURL
}

func parseSelectedTargets(targets []string) (map[string]bool, bool) {
	selected := make(map[string]bool)
	explicit := false
	for _, t := range targets {
		t = strings.ToLower(strings.TrimSpace(t))
		if t == "" || t == "auto" {
			continue
		}
		explicit = true
		selected[t] = true
	}
	return selected, explicit
}

func shouldAutoDockSpec(home string, t TargetSpec, checkPath bool) bool {
	switch t.Kind {
	case "json":
		return detectJSONTarget(home, t) || (checkPath && lookupClientBinary(t.ID))
	case "continue":
		return dirExists(filepath.Join(home, ".continue"))
	case "codex":
		return dirExists(filepath.Join(home, ".codex")) || (checkPath && lookupClientBinary("codex"))
	case "hermes":
		return dirExists(filepath.Dir(t.Path)) || (checkPath && lookupClientBinary("hermes"))
	case "openclaw":
		return dirExists(filepath.Dir(t.Path))
	case "goose":
		return dirExists(filepath.Dir(t.Path)) || (checkPath && lookupClientBinary("goose"))
	case "openbot":
		return dirExists(resolveOpenBotDir(home)) || (checkPath && lookupClientBinary("openbot"))
	case "openai":
		return dirExists(filepath.Join(home, ".openai")) || fileExists(t.Path)
	default:
		return false // open-webui and postman are explicit-only snippets
	}
}

// Apply docks or undocks the requested targets ("auto" or explicit client IDs) cleanly and idempotently.
func Apply(opts Options, targets []string) []ApplyResult {
	home, exePath, liveURL := resolveDockContext(opts)
	mcpURL := liveURL + "/mcp"
	selected, explicit := parseSelectedTargets(targets)
	checkPath := isRealUserHome(home)

	var results []ApplyResult
	wantUniversalSkill := false

	for _, t := range AllTargets(home) {
		if explicit && !selected[t.ID] {
			continue
		}
		if !explicit && !shouldAutoDockSpec(home, t, checkPath) {
			continue
		}
		res := applySpec(home, exePath, liveURL, mcpURL, t, opts)
		res.RequiresRestart = t.RequiresRestart
		results = append(results, res)
		if t.UniversalSkill {
			wantUniversalSkill = true
		}
	}

	if wantUniversalSkill {
		agentSkill := filepath.Join(home, ".agents", "skills", "nektar-memory", "SKILL.md")
		_, _ = installEmbeddedSkill(agentSkill, opts.Dry, opts.Uninstall)
	}

	if selected["proxy"] {
		results = append(results, ApplyResult{
			Client: "proxy",
			Label:  "L0 LLM Memory Proxy (API-Key SDKs only)",
			Level:  "L0",
			Notes: []string{
				liveURL + "/v1/proxy/openai/v1",
				liveURL + "/v1/proxy/anthropic",
				"API-key SDKs & headless agents only (do not export for OAuth CLIs like Claude Code/Codex)",
			},
		})
	}
	return results
}

func applySpec(home, exePath, liveURL, mcpURL string, t TargetSpec, opts Options) ApplyResult {
	switch t.Kind {
	case "json":
		return applyJSONTarget(home, exePath, mcpURL, t, opts)
	case "continue":
		return applyContinueTarget(filepath.Join(home, ".continue"), exePath, opts)
	case "codex":
		return applyCodexTarget(filepath.Join(home, ".codex"), exePath, opts)
	case "hermes":
		return dockHermes(filepath.Dir(t.Path), exePath, liveURL, opts)
	case "openclaw":
		return dockOpenClaw(filepath.Dir(t.Path), exePath, liveURL, opts)
	case "goose":
		return applyGooseTarget(filepath.Dir(t.Path), exePath, opts)
	case "openbot":
		return dockOpenBot(home, exePath, liveURL, opts)
	case "openai":
		return dockOpenAI(home, exePath, liveURL, opts)
	case "open-webui":
		return dockOpenWebUISnippet(home, liveURL, opts.Token, opts.Dry, opts.Uninstall)
	case "postman":
		return dockPostmanSnippet(home, exePath, liveURL, opts)
	default:
		return ApplyResult{Client: t.ID, Label: t.Label, Level: t.Tier, Error: "unsupported target kind: " + t.Kind}
	}
}

func applyJSONTarget(home, exePath, mcpURL string, t TargetSpec, opts Options) ApplyResult {
	res := ApplyResult{Client: t.ID, Label: t.Label, Level: t.Tier, Files: []string{t.Path}}
	entry := entryPayload(t, exePath, mcpURL, opts.Token, opts.EnableMarket)
	changed, mErr := MergeOrRemoveJSONEntry(t.Path, t.RootKey, "nektar", entry, opts.Dry, opts.Uninstall)
	if mErr != nil {
		res.Error = mErr.Error()
		res.Notes = append(res.Notes, "error: "+mErr.Error())
	} else {
		res.Changed = changed
		res.Notes = append(res.Notes, t.Path)
	}
	switch t.ID {
	case "claude":
		applyClaudeExtras(home, exePath, opts, &res)
	case "antigravity":
		applyAntigravityExtras(home, t.Path, opts, &res)
	case "cursor":
		applyCursorExtras(home, exePath, opts, &res)
	case "gemini":
		applyGeminiExtras(t.Path, exePath, opts, &res)
	}
	return res
}

func applyCursorExtras(home, exePath string, opts Options, res *ApplyResult) {
	chPath := filepath.Join(home, ".cursor", "hooks.json")
	if hChanged, hErr := wireCursorHooks(chPath, exePath, opts.Dry, opts.Uninstall || opts.DisableHooks); hErr != nil {
		res.Notes = append(res.Notes, "hooks error: "+hErr.Error())
	} else if hChanged {
		res.Changed = true
		res.Files = append(res.Files, chPath)
		res.Notes = append(res.Notes, "hooks (beforeSubmitPrompt/afterAgentResponse/stop) -> "+chPath)
	}
	rulePath := filepath.Join(home, ".cursor", "rules", "nektar-memory.mdc")
	if rChanged, preserved, rErr := installManagedCursorRule(rulePath, opts.Dry, opts.Uninstall); rErr == nil {
		if rChanged {
			res.Changed = true
			res.Files = append(res.Files, rulePath)
			res.Notes = append(res.Notes, "rule -> "+rulePath)
		} else if preserved {
			res.Notes = append(res.Notes, "preserved custom user-edited nektar-memory.mdc")
		}
	}
	if !opts.Uninstall {
		if reEnabled, cErr := enableCursorDisabledProjects(home, opts.Dry); cErr == nil && len(reEnabled) > 0 {
			res.Changed = true
			res.Files = append(res.Files, reEnabled...)
			res.Notes = append(res.Notes, "re-enabled nektar in Cursor mcp-disabled.json")
		}
	}
}

func applyGeminiExtras(settingsPath, exePath string, opts Options, res *ApplyResult) {
	if hChanged, hErr := wireGeminiHooks(settingsPath, exePath, opts.Dry, opts.Uninstall || opts.DisableHooks); hErr != nil {
		res.Notes = append(res.Notes, "hooks error: "+hErr.Error())
	} else if hChanged {
		res.Changed = true
		res.Notes = append(res.Notes, "hooks (SessionStart/AfterAgent) -> "+settingsPath)
	}
}

func applyAntigravityExtras(home, cfgPath string, opts Options, res *ApplyResult) {
	agyDir := filepath.Dir(cfgPath)
	agySkill := filepath.Join(agyDir, "skills", "nektar-memory", "SKILL.md")
	if sChanged, sErr := installEmbeddedSkill(agySkill, opts.Dry, opts.Uninstall); sErr == nil && sChanged {
		res.Changed = true
		res.Files = append(res.Files, agySkill)
		res.Notes = append(res.Notes, "skill -> "+agySkill)
	}
	legacyDir := filepath.Join(home, ".gemini", "antigravity")
	if opts.Uninstall && !strings.EqualFold(filepath.Clean(agyDir), filepath.Clean(legacyDir)) {
		legacyCfg := filepath.Join(legacyDir, "mcp_config.json")
		if lCh, _ := MergeOrRemoveJSONEntry(legacyCfg, "mcpServers", "nektar", nil, opts.Dry, true); lCh {
			res.Changed = true
			res.Files = append(res.Files, legacyCfg)
		}
		legacySkill := filepath.Join(legacyDir, "skills", "nektar-memory", "SKILL.md")
		if sCh, _ := installEmbeddedSkill(legacySkill, opts.Dry, true); sCh {
			res.Changed = true
			res.Files = append(res.Files, legacySkill)
		}
	}
}

func applyClaudeExtras(home, exePath string, opts Options, res *ApplyResult) {
	hPath := filepath.Join(home, ".claude", "settings.json")
	pluginInstalled := isClaudePluginInstalled(home)
	// Deduplicate: if Claude Code's native plugin manages Nektar hooks, remove/skip duplicate settings.json hooks.
	removeSettingsHooks := opts.Uninstall || opts.DisableHooks || pluginInstalled
	if hChanged, hErr := wireClaudeHooks(hPath, exePath, opts.Dry, removeSettingsHooks); hErr != nil {
		res.Notes = append(res.Notes, "hooks error: "+hErr.Error())
	} else if hChanged {
		res.Changed = true
		res.Files = append(res.Files, hPath)
		switch {
		case pluginInstalled && !opts.Uninstall:
			res.Notes = append(res.Notes, "deduplicated settings.json hooks (managed by Claude Code plugin)")
		case opts.DisableHooks && !opts.Uninstall:
			res.Notes = append(res.Notes, "hooks removed (MCP-only mode) -> "+hPath)
		default:
			res.Notes = append(res.Notes, "hooks -> "+hPath)
		}
	} else if pluginInstalled && !opts.Uninstall {
		res.Notes = append(res.Notes, "hooks managed by native Claude Code plugin")
	}

	skillDst := filepath.Join(home, ".claude", "skills", "nektar-memory", "SKILL.md")
	if sChanged, preserved, sErr := installManagedSkill(skillDst, opts.Dry, opts.Uninstall); sErr == nil {
		if sChanged {
			res.Changed = true
			res.Files = append(res.Files, skillDst)
			res.Notes = append(res.Notes, "skill -> "+skillDst)
		} else if preserved {
			res.Notes = append(res.Notes, "preserved custom user-edited SKILL.md")
		}
	}
}

func applyContinueTarget(continueDir, exePath string, opts Options) ApplyResult {
	cfg := filepath.Join(continueDir, "mcpServers", "nektar.yaml")
	legacy := filepath.Join(continueDir, "mcpServers", "nektar.json")
	changed, cErr := wireContinueYaml(cfg, legacy, exePath, opts.EnableMarket, opts.Dry, opts.Uninstall)
	r := ApplyResult{Client: "continue", Label: "Continue", Level: "L1", Changed: changed, Files: []string{cfg}}
	if cErr != nil {
		r.Error = cErr.Error()
		r.Notes = append(r.Notes, "error: "+cErr.Error())
	} else {
		r.Notes = append(r.Notes, cfg)
	}
	return r
}

func applyCodexTarget(codexDir, exePath string, opts Options) ApplyResult {
	cfg := filepath.Join(codexDir, "config.toml")
	r := ApplyResult{Client: "codex", Label: "Codex CLI", Level: "L2", Files: []string{cfg}}
	changed, notifyNote, cErr := wireCodexToml(cfg, exePath, opts.EnableMarket, opts.DisableHooks, opts.Dry, opts.Uninstall)
	if cErr != nil {
		r.Error = cErr.Error()
		r.Notes = append(r.Notes, "error: "+cErr.Error())
	} else {
		r.Changed = changed
		r.Notes = append(r.Notes, cfg)
		if notifyNote != "" {
			r.Notes = append(r.Notes, notifyNote)
		}
	}
	hooksPath := filepath.Join(codexDir, "hooks.json")
	if hChanged, hErr := wireCodexHooks(hooksPath, exePath, opts.Dry, opts.Uninstall || opts.DisableHooks); hErr != nil {
		r.Notes = append(r.Notes, "hooks.json error: "+hErr.Error())
	} else if hChanged {
		r.Changed = true
		r.Files = append(r.Files, hooksPath)
		r.Notes = append(r.Notes, "hooks (SessionStart/UserPromptSubmit) -> "+hooksPath)
	}
	codexSkill := filepath.Join(codexDir, "skills", "nektar-memory", "SKILL.md")
	if sChanged, sErr := installEmbeddedSkill(codexSkill, opts.Dry, opts.Uninstall); sErr == nil && sChanged {
		r.Changed = true
		r.Files = append(r.Files, codexSkill)
		r.Notes = append(r.Notes, "skill -> "+codexSkill)
	}
	return r
}

func applyGooseTarget(gooseDir, exePath string, opts Options) ApplyResult {
	cfg := filepath.Join(gooseDir, "config.yaml")
	changed, gErr := wireGooseYaml(cfg, exePath, opts.EnableMarket, opts.Dry, opts.Uninstall)
	r := ApplyResult{Client: "goose", Label: "Goose", Level: "L1", Changed: changed, Files: []string{cfg}}
	if gErr != nil {
		r.Error = gErr.Error()
		r.Notes = append(r.Notes, "error: "+gErr.Error())
	} else {
		r.Notes = append(r.Notes, cfg)
	}
	return r
}
