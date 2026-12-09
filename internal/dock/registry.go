package dock

import (
	"os"
	"path/filepath"
	"runtime"
	"strings"
)

// TargetSpec declaratively describes one AI client supported by Nektar's docking engine.
type TargetSpec struct {
	ID              string
	Label           string
	Tier            string // L0 | L1 | L2 | L3
	TierLabel       string
	Summary         string
	Kind            string // json | continue | codex | hermes | openclaw | goose | openbot | openai | open-webui | postman
	Path            string
	RootKey         string // mcpServers | servers | context_servers | mcp
	Mode            string // stdio | vscode | opencode | http | gemini
	OneClick        bool
	RequiresRestart bool
	UniversalSkill  bool
	Note            string
}

// AllTargets returns the single declarative registry of all 21 supported AI clients.
func AllTargets(home string) []TargetSpec {
	appData := resolveAppData(home)
	claudeDesktop := filepath.Join(home, ".config", "Claude", "claude_desktop_config.json")
	vscodeMCP := filepath.Join(home, ".config", "Code", "User", "mcp.json")
	zedSettings := filepath.Join(home, ".config", "zed", "settings.json")
	rooMCP := filepath.Join(home, ".config", "Code", "User", "globalStorage", "rooveterinaryinc.roo-cline", "settings", "mcp_settings.json")
	switch runtime.GOOS {
	case "darwin":
		claudeDesktop = filepath.Join(home, "Library", "Application Support", "Claude", "claude_desktop_config.json")
		vscodeMCP = filepath.Join(home, "Library", "Application Support", "Code", "User", "mcp.json")
		rooMCP = filepath.Join(home, "Library", "Application Support", "Code", "User", "globalStorage", "rooveterinaryinc.roo-cline", "settings", "mcp_settings.json")
	case "windows":
		claudeDesktop = filepath.Join(appData, "Claude", "claude_desktop_config.json")
		vscodeMCP = filepath.Join(appData, "Code", "User", "mcp.json")
		zedSettings = filepath.Join(appData, "Zed", "settings.json")
		rooMCP = filepath.Join(appData, "Code", "User", "globalStorage", "rooveterinaryinc.roo-cline", "settings", "mcp_settings.json")
	}
	clineMCP := resolveClinePath(home, appData)
	agyCfg := filepath.Join(resolveAntigravityDir(home), "mcp_config.json")
	hermesCfg := filepath.Join(resolveHermesDir(home), "config.yaml")
	gooseCfg := filepath.Join(resolveGooseDir(home), "config.yaml")
	ocCfg := filepath.Join(home, ".openclaw", "openclaw.json")

	return []TargetSpec{
		{ID: "claude", Label: "Claude Code", Tier: "L3", TierLabel: "MCP + Hooks + Skill", Summary: "Adds Nektar MCP tools, auto-recall hooks, Stop receipt verifier, and SKILL.md (deduplicates if Claude plugin is installed).", Kind: "json", Path: filepath.Join(home, ".claude.json"), RootKey: "mcpServers", Mode: "stdio", OneClick: true},
		{ID: "claude-desktop", Label: "Claude Desktop", Tier: "L1", TierLabel: "MCP Tools (.mcpb / JSON)", Summary: "Gives Claude Desktop encrypted memory, recall, and verifiable receipts (or install nektar.mcpb in 1 click).", Kind: "json", Path: claudeDesktop, RootKey: "mcpServers", Mode: "stdio", OneClick: true, RequiresRestart: true},
		{ID: "cursor", Label: "Cursor", Tier: "L2", TierLabel: "MCP + Hooks + Rule", Summary: "Wires Nektar MCP server, v1 hooks (beforeSubmitPrompt, afterAgentResponse, stop), and alwaysApply rule into Cursor.", Kind: "json", Path: filepath.Join(home, ".cursor", "mcp.json"), RootKey: "mcpServers", Mode: "stdio", OneClick: true, RequiresRestart: true, UniversalSkill: true},
		{ID: "vscode", Label: "VS Code", Tier: "L1", TierLabel: "MCP Tools", Summary: "Connects VS Code Copilot/MCP via nektar stdio bridge (auto-discovers live daemon).", Kind: "json", Path: vscodeMCP, RootKey: "servers", Mode: "vscode", OneClick: true, RequiresRestart: true},
		{ID: "windsurf", Label: "Windsurf", Tier: "L1", TierLabel: "MCP Tools", Summary: "Adds Nektar MCP tools to Windsurf.", Kind: "json", Path: filepath.Join(home, ".codeium", "windsurf", "mcp_config.json"), RootKey: "mcpServers", Mode: "stdio", OneClick: true, RequiresRestart: true, UniversalSkill: true},
		{ID: "zed", Label: "Zed", Tier: "L1", TierLabel: "MCP Context Server", Summary: "Adds Nektar as a Zed context server.", Kind: "json", Path: zedSettings, RootKey: "context_servers", Mode: "stdio", OneClick: true, RequiresRestart: true},
		{ID: "cline", Label: "Cline", Tier: "L1", TierLabel: "MCP Tools", Summary: "Adds Nektar MCP server to Cline.", Kind: "json", Path: clineMCP, RootKey: "mcpServers", Mode: "stdio", OneClick: true, RequiresRestart: true, UniversalSkill: true},
		{ID: "roo-code", Label: "Roo Code", Tier: "L1", TierLabel: "MCP Tools", Summary: "Adds Nektar MCP server and SEP-1865 MCP Apps to Roo Code.", Kind: "json", Path: rooMCP, RootKey: "mcpServers", Mode: "stdio", OneClick: true, RequiresRestart: true},
		{ID: "opencode", Label: "OpenCode", Tier: "L1", TierLabel: "MCP Tools", Summary: "Connects OpenCode via nektar stdio bridge (auto-discovers live daemon).", Kind: "json", Path: filepath.Join(home, ".config", "opencode", "opencode.json"), RootKey: "mcp", Mode: "opencode", OneClick: true, UniversalSkill: true},
		{ID: "gemini", Label: "Gemini CLI", Tier: "L2", TierLabel: "MCP + Hooks + Skill", Summary: "Connects Gemini CLI via nektar stdio bridge with SessionStart/AfterAgent hooks (or `gemini extensions install`).", Kind: "json", Path: filepath.Join(home, ".gemini", "settings.json"), RootKey: "mcpServers", Mode: "stdio", OneClick: true, UniversalSkill: true},
		{ID: "antigravity", Label: "Antigravity", Tier: "L2", TierLabel: "MCP + Skill", Summary: "Wires Nektar stdio MCP server and installs nektar-memory SKILL.md into Antigravity.", Kind: "json", Path: agyCfg, RootKey: "mcpServers", Mode: "stdio", OneClick: true, RequiresRestart: true, UniversalSkill: true},
		{ID: "copilot", Label: "GitHub Copilot CLI", Tier: "L1", TierLabel: "MCP + Skill", Summary: "Adds Nektar stdio MCP server to ~/.copilot/mcp-config.json and installs SKILL.md.", Kind: "json", Path: filepath.Join(home, ".copilot", "mcp-config.json"), RootKey: "mcpServers", Mode: "stdio", OneClick: true, UniversalSkill: true},
		{ID: "continue", Label: "Continue", Tier: "L1", TierLabel: "MCP Tools (YAML v1)", Summary: "Adds Nektar stdio MCP server in Continue v1 YAML format (.continue/mcpServers/nektar.yaml).", Kind: "continue", Path: filepath.Join(home, ".continue", "mcpServers", "nektar.yaml"), OneClick: true, RequiresRestart: true},
		{ID: "codex", Label: "Codex CLI", Tier: "L2", TierLabel: "MCP + Hooks + Skill", Summary: "Adds Nektar MCP server, native .codex/hooks.json (SessionStart + UserPromptSubmit), notify receipt check, and SKILL.md.", Kind: "codex", Path: filepath.Join(home, ".codex", "config.toml"), OneClick: true, UniversalSkill: true},
		{ID: "hermes", Label: "Hermes Agent", Tier: "L1", TierLabel: "MCP + Skill", Summary: "Adds mcp_servers.nektar via comment-preserving YAML AST and SKILL.md to Hermes Agent.", Kind: "hermes", Path: hermesCfg, OneClick: true},
		{ID: "openclaw", Label: "OpenClaw", Tier: "L2", TierLabel: "MCP + Skill (or Native Slot)", Summary: "Wires conflict-free mcp.servers.nektar + SKILL.md in openclaw.json (pass --native-slot for exclusive plugins.slots.memory).", Kind: "openclaw", Path: ocCfg, OneClick: true, RequiresRestart: true},
		{ID: "goose", Label: "Goose", Tier: "L1", TierLabel: "MCP Extension", Summary: "Adds Nektar as a stdio MCP extension in Goose config.yaml via comment-preserving YAML AST.", Kind: "goose", Path: gooseCfg, OneClick: true, RequiresRestart: true},
		{ID: "openbot", Label: "OpenBot", Tier: "L2", TierLabel: "Skill (~/.agents/skills) · Manual MCP", Summary: "Installs nektar-memory into ~/.agents/skills (read natively by OpenBot) and writes ~/.nektar/openbot-mcp.json for manual import.", Kind: "openbot", Path: filepath.Join(home, ".nektar", "openbot-mcp.json"), OneClick: true, RequiresRestart: true, Note: "Import ~/.nektar/openbot-mcp.json in OpenBot Settings -> MCP"},
		{ID: "openai", Label: "OpenAI SDK / Responses", Tier: "L1", TierLabel: "L0 Proxy (API-Key SDKs only)", Summary: "Writes ready-to-source OPENAI_BASE_URL proxy env (for raw API-key SDKs only, not OAuth CLIs) and Agents SDK MCP config.", Kind: "openai", Path: filepath.Join(home, ".nektar", "openai.env"), OneClick: true},
		{ID: "open-webui", Label: "Open WebUI", Tier: "L2", TierLabel: "Admin UI · Streamable HTTP", Summary: "Configure via Open WebUI Admin Settings -> External Tools -> Add MCP (Streamable HTTP).", Kind: "open-webui", Path: filepath.Join(home, ".nektar", "open-webui-mcp.json"), OneClick: false, Note: "http://127.0.0.1:18420/mcp"},
		{ID: "postman", Label: "Postman", Tier: "L1", TierLabel: "UI Import · MCP Client", Summary: "Import Nektar MCP snippet via Postman New -> MCP (generates ~/.nektar/postman-mcp.json).", Kind: "postman", Path: filepath.Join(home, ".nektar", "postman-mcp.json"), OneClick: false, Note: "nektar dock postman"},
	}
}

// ApplyProject writes (or removes) team-shareable, repo-scoped Nektar docking files inside projectDir:
//   - <projectDir>/.mcp.json (portable "command": "nektar" unless opts.PinExe is true)
//   - <projectDir>/.agents/skills/nektar-memory/SKILL.md (agentskills.io standard)
//   - <projectDir>/.cursor/rules/nektar-memory.mdc (alwaysApply Cursor grounding rule)
func ApplyProject(projectDir string, opts Options) ApplyResult {
	dir := strings.TrimSpace(projectDir)
	if dir == "" {
		var err error
		dir, err = os.Getwd()
		if err != nil {
			return ApplyResult{Client: "project", Label: "Project Repo", Level: "L2", Error: err.Error()}
		}
	}
	cmd := "nektar"
	if opts.PinExe && strings.TrimSpace(opts.ExePath) != "" {
		cmd = strings.TrimSpace(opts.ExePath)
	}
	mcpPath := filepath.Join(dir, ".mcp.json")
	skillPath := filepath.Join(dir, ".agents", "skills", "nektar-memory", "SKILL.md")
	cursorRule := filepath.Join(dir, ".cursor", "rules", "nektar-memory.mdc")

	res := ApplyResult{
		Client: "project",
		Label:  "Project (" + filepath.Base(dir) + ")",
		Level:  "L2",
		Files:  []string{mcpPath, skillPath, cursorRule},
	}

	entry := map[string]any{"command": cmd, "args": mcpCommandArgs(opts.EnableMarket)}
	mChanged, mErr := MergeOrRemoveJSONEntry(mcpPath, "mcpServers", "nektar", entry, opts.Dry, opts.Uninstall)
	if mErr != nil {
		res.Error = mErr.Error()
		res.Notes = append(res.Notes, ".mcp.json error: "+mErr.Error())
		return res
	}
	if mChanged {
		res.Changed = true
		res.Notes = append(res.Notes, ".mcp.json -> "+mcpPath)
	} else if !opts.Uninstall {
		res.Notes = append(res.Notes, mcpPath)
	}
	if opts.Uninstall && !opts.Dry {
		removeEmptyMCPJSON(mcpPath)
	}

	if sChanged, preserved, sErr := installManagedSkill(skillPath, opts.Dry, opts.Uninstall); sErr != nil {
		res.Error = sErr.Error()
		res.Notes = append(res.Notes, "skill error: "+sErr.Error())
	} else if sChanged {
		res.Changed = true
		res.Notes = append(res.Notes, "skill -> "+skillPath)
	} else if preserved {
		res.Notes = append(res.Notes, "preserved user-edited "+skillPath)
	}

	if rChanged, preserved, rErr := installManagedCursorRule(cursorRule, opts.Dry, opts.Uninstall); rErr != nil {
		res.Notes = append(res.Notes, "cursor rule error: "+rErr.Error())
	} else if rChanged {
		res.Changed = true
		res.Notes = append(res.Notes, "cursor rule -> "+cursorRule)
	} else if preserved {
		res.Notes = append(res.Notes, "preserved user-edited "+cursorRule)
	}
	return res
}

func removeEmptyMCPJSON(p string) {
	raw, err := os.ReadFile(p) //nolint:gosec // project .mcp.json path
	if err != nil {
		return
	}
	trimmed := strings.TrimSpace(strings.ReplaceAll(strings.ReplaceAll(string(raw), "\n", ""), " ", ""))
	if trimmed == `{}` || trimmed == `{"mcpServers":{}}` {
		_ = os.Remove(p)
	}
}
