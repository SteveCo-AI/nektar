package dock

import (
	"archive/zip"
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestYAMLCommentPreservingASTHermesAndGoose(t *testing.T) {
	home := t.TempDir()
	hermesDir := filepath.Join(home, ".hermes")
	gooseDir := resolveGooseDir(home)
	for _, d := range []string{hermesDir, gooseDir} {
		if err := os.MkdirAll(d, 0o750); err != nil {
			t.Fatal(err)
		}
	}

	hermesCfg := filepath.Join(hermesDir, "config.yaml")
	hermesInitial := "# User Hermes settings comment\nmodel:\n  name: claude-sonnet # preferred model\nmcp_servers:\n  # Keep existing sqlite server\n  sqlite:\n    command: uvx\n    args: [mcp-server-sqlite]\n"
	if err := os.WriteFile(hermesCfg, []byte(hermesInitial), 0o600); err != nil {
		t.Fatal(err)
	}

	gooseCfg := filepath.Join(gooseDir, "config.yaml")
	gooseInitial := "# User Goose config\nGOOSE_PROVIDER: anthropic\nextensions: {} # inline empty map\n"
	if err := os.WriteFile(gooseCfg, []byte(gooseInitial), 0o600); err != nil {
		t.Fatal(err)
	}

	opts := Options{Home: home, ExePath: "/usr/local/bin/nektar", EnableMarket: true}
	res := Apply(opts, []string{"hermes", "goose"})
	for _, r := range res {
		if r.Error != "" || !r.Changed {
			t.Fatalf("dock %s failed: %+v", r.Client, r)
		}
	}

	hAfter, _ := os.ReadFile(hermesCfg)
	for _, want := range []string{"# User Hermes settings comment", "# Keep existing sqlite server", "sqlite:", "nektar:", "--enable-market"} {
		if !strings.Contains(string(hAfter), want) {
			t.Fatalf("hermes YAML lost %q:\n%s", want, string(hAfter))
		}
	}

	gAfter, _ := os.ReadFile(gooseCfg)
	for _, want := range []string{"# User Goose config", "GOOSE_PROVIDER: anthropic", "nektar:", "type: stdio", "--enable-market"} {
		if !strings.Contains(string(gAfter), want) {
			t.Fatalf("goose YAML lost %q:\n%s", want, string(gAfter))
		}
	}

	// Uninstall cleans nektar without clobbering comments or sibling entries!
	opts.Uninstall = true
	_ = Apply(opts, []string{"hermes", "goose"})
	hUn, _ := os.ReadFile(hermesCfg)
	if strings.Contains(string(hUn), "nektar") || !strings.Contains(string(hUn), "# User Hermes settings comment") || !strings.Contains(string(hUn), "sqlite:") {
		t.Fatalf("hermes uninstall broke comments/siblings:\n%s", string(hUn))
	}
	gUn, _ := os.ReadFile(gooseCfg)
	if strings.Contains(string(gUn), "nektar") || !strings.Contains(string(gUn), "GOOSE_PROVIDER: anthropic") {
		t.Fatalf("goose uninstall broke comments/siblings:\n%s", string(gUn))
	}
}

func TestClaudePluginDedupPreventsDoubleHooks(t *testing.T) {
	home := t.TempDir()
	plugDir := filepath.Join(home, ".claude", "plugins")
	if err := os.MkdirAll(plugDir, 0o750); err != nil {
		t.Fatal(err)
	}
	fakeExe := filepath.Join(home, "nektar")
	if err := os.WriteFile(fakeExe, []byte("bin"), 0o700); err != nil {
		t.Fatal(err)
	}
	// Simulate native Claude Code plugin already installed AND stale settings.json hooks present!
	if err := os.WriteFile(filepath.Join(plugDir, "installed_plugins.json"), []byte(`{"plugins":{"nektar@nektar":{"version":"0.2.2"}}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	settingsPath := filepath.Join(home, ".claude", "settings.json")
	if err := os.WriteFile(settingsPath, []byte(`{"hooks":{"UserPromptSubmit":[{"hooks":[{"type":"command","command":"nektar hook prefetch"}]}]}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	claudeCfg, _ := json.Marshal(map[string]any{"mcpServers": map[string]any{"nektar": map[string]any{"command": fakeExe, "args": []string{"mcp"}}}})
	if err := os.WriteFile(filepath.Join(home, ".claude.json"), claudeCfg, 0o600); err != nil {
		t.Fatal(err)
	}

	checkPathFalse := false
	before := DetectAllWithOptions(DetectOptions{Home: home, ExpectedExe: fakeExe, CheckPath: &checkPathFalse})
	var claudeBefore ClientStatus
	for _, c := range before {
		if c.ID == "claude" {
			claudeBefore = c
		}
	}
	if !claudeBefore.PluginManaged || claudeBefore.Health != "needs_repair" || !strings.Contains(strings.Join(claudeBefore.Issues, "; "), "duplicate hooks") {
		t.Fatalf("expected duplicate hooks warning when both Claude plugin & settings.json hooks exist, got %+v", claudeBefore)
	}

	// Repair (`Apply` claude) removes duplicate settings.json hooks while keeping plugin hooks active!
	res := Apply(Options{Home: home, ExePath: fakeExe}, []string{"claude"})
	if len(res) != 1 || res[0].Error != "" || !res[0].Changed {
		t.Fatalf("unexpected claude repair result: %+v", res)
	}
	rawSettings, _ := os.ReadFile(settingsPath)
	if strings.Contains(string(rawSettings), "hook prefetch") {
		t.Fatalf("expected duplicate settings.json hook to be removed when Claude plugin is installed:\n%s", string(rawSettings))
	}
	after := DetectAllWithOptions(DetectOptions{Home: home, ExpectedExe: fakeExe, CheckPath: &checkPathFalse})
	for _, c := range after {
		if c.ID == "claude" {
			if c.HooksEnabled == nil || !*c.HooksEnabled || !c.PluginManaged || len(c.Issues) > 0 {
				t.Fatalf("expected clean plugin-managed Claude state after dedup, got %+v", c)
			}
		}
	}
}

func TestCodexCursorGeminiLifecycleHooksAndRules(t *testing.T) {
	home := t.TempDir()
	for _, d := range []string{".codex", ".cursor", ".gemini"} {
		if err := os.MkdirAll(filepath.Join(home, d), 0o750); err != nil {
			t.Fatal(err)
		}
	}
	opts := Options{Home: home, ExePath: "/usr/local/bin/nektar"}
	res := Apply(opts, []string{"codex", "cursor", "gemini"})
	for _, r := range res {
		if r.Error != "" || !r.Changed {
			t.Fatalf("dock %s failed: %+v", r.Client, r)
		}
	}

	// Codex ~/.codex/hooks.json has SessionStart + UserPromptSubmit!
	codexHooks, err := os.ReadFile(filepath.Join(home, ".codex", "hooks.json"))
	if err != nil {
		t.Fatalf("missing ~/.codex/hooks.json: %v", err)
	}
	for _, want := range []string{"SessionStart", "UserPromptSubmit", "hook session-start --client codex", "hook prefetch --client codex"} {
		if !strings.Contains(string(codexHooks), want) {
			t.Fatalf("codex hooks.json missing %q:\n%s", want, string(codexHooks))
		}
	}

	// Cursor ~/.cursor/hooks.json has beforeSubmitPrompt, afterAgentResponse, stop + managed nektar-memory.mdc!
	cursorHooks, err := os.ReadFile(filepath.Join(home, ".cursor", "hooks.json"))
	if err != nil {
		t.Fatalf("missing ~/.cursor/hooks.json: %v", err)
	}
	for _, want := range []string{"beforeSubmitPrompt", "afterAgentResponse", "stop", "--client cursor"} {
		if !strings.Contains(string(cursorHooks), want) {
			t.Fatalf("cursor hooks.json missing %q:\n%s", want, string(cursorHooks))
		}
	}
	ruleRaw, err := os.ReadFile(filepath.Join(home, ".cursor", "rules", "nektar-memory.mdc"))
	if err != nil || !strings.Contains(string(ruleRaw), "alwaysApply: true") {
		t.Fatalf("missing or invalid Cursor nektar-memory.mdc: err=%v body=%q", err, string(ruleRaw))
	}

	// Gemini ~/.gemini/settings.json has SessionStart + AfterAgent hooks!
	geminiCfg, err := os.ReadFile(filepath.Join(home, ".gemini", "settings.json"))
	if err != nil {
		t.Fatalf("missing ~/.gemini/settings.json: %v", err)
	}
	for _, want := range []string{"SessionStart", "AfterAgent", "--client gemini"} {
		if !strings.Contains(string(geminiCfg), want) {
			t.Fatalf("gemini settings.json missing %q:\n%s", want, string(geminiCfg))
		}
	}

	// Uninstall removes all hooks & managed Cursor rule cleanly.
	opts.Uninstall = true
	_ = Apply(opts, []string{"codex", "cursor", "gemini"})
	if fileExists(filepath.Join(home, ".codex", "hooks.json")) {
		t.Fatal("uninstall left ~/.codex/hooks.json behind")
	}
	if fileExists(filepath.Join(home, ".cursor", "rules", "nektar-memory.mdc")) {
		t.Fatal("uninstall left ~/.cursor/rules/nektar-memory.mdc behind")
	}
}

func TestOpenClawConflictFreeDefaultPreservesSiblingMemorySlot(t *testing.T) {
	home := t.TempDir()
	ocDir := filepath.Join(home, ".openclaw")
	if err := os.MkdirAll(ocDir, 0o750); err != nil {
		t.Fatal(err)
	}
	cfgPath := filepath.Join(ocDir, "openclaw.json")
	initial := `{"plugins":{"slots":{"memory":"supermemory"},"allow":["supermemory"]}}`
	if err := os.WriteFile(cfgPath, []byte(initial), 0o600); err != nil {
		t.Fatal(err)
	}

	// Default dock MUST use conflict-free mcp.servers.nektar without touching supermemory's slot!
	res := Apply(Options{Home: home, ExePath: "/usr/local/bin/nektar"}, []string{"openclaw"})
	if len(res) != 1 || res[0].Error != "" || !res[0].Changed {
		t.Fatalf("openclaw default dock failed: %+v", res)
	}
	raw, _ := os.ReadFile(cfgPath)
	if !strings.Contains(string(raw), `"memory": "supermemory"`) || !strings.Contains(string(raw), `"servers"`) {
		t.Fatalf("default openclaw dock clobbered sibling memory slot or missed mcp.servers:\n%s", string(raw))
	}

	// Explicit --native-slot (`NativeSlot: true`) installs embedded L3 plugin!
	resSlot := Apply(Options{Home: home, ExePath: "/usr/local/bin/nektar", NativeSlot: true}, []string{"openclaw"})
	if len(resSlot) != 1 || resSlot[0].Error != "" || !resSlot[0].Changed {
		t.Fatalf("openclaw native-slot dock failed: %+v", resSlot)
	}
	if !fileExists(filepath.Join(ocDir, "plugins", "nektar", "index.mjs")) {
		t.Fatal("expected native-slot to install plugins/nektar/index.mjs")
	}
	rawSlot, _ := os.ReadFile(cfgPath)
	if !strings.Contains(string(rawSlot), `"memory": "nektar-memory"`) {
		t.Fatalf("expected native-slot to claim plugins.slots.memory:\n%s", string(rawSlot))
	}
}

func TestApplyProjectRepoScopedDockAndUninstall(t *testing.T) {
	repo := t.TempDir()
	mcpPath := filepath.Join(repo, ".mcp.json")
	if err := os.WriteFile(mcpPath, []byte(`{"mcpServers":{"sibling":{"command":"foo"}}}`), 0o600); err != nil {
		t.Fatal(err)
	}

	res := ApplyProject(repo, Options{EnableMarket: false})
	if res.Error != "" || !res.Changed {
		t.Fatalf("ApplyProject failed: %+v", res)
	}
	raw, _ := os.ReadFile(mcpPath)
	if !strings.Contains(string(raw), `"command": "nektar"`) || !strings.Contains(string(raw), `"sibling"`) {
		t.Fatalf("unexpected project .mcp.json:\n%s", string(raw))
	}
	if !fileExists(filepath.Join(repo, ".agents", "skills", "nektar-memory", "SKILL.md")) {
		t.Fatal("missing project .agents/skills/nektar-memory/SKILL.md")
	}
	if !fileExists(filepath.Join(repo, ".cursor", "rules", "nektar-memory.mdc")) {
		t.Fatal("missing project .cursor/rules/nektar-memory.mdc")
	}

	// Idempotent 2nd run
	res2 := ApplyProject(repo, Options{EnableMarket: false})
	if res2.Changed {
		t.Fatalf("expected idempotent 2nd ApplyProject Changed=false, notes=%v", res2.Notes)
	}

	// Uninstall preserves sibling server in .mcp.json and removes managed files
	resUn := ApplyProject(repo, Options{Uninstall: true})
	if !resUn.Changed {
		t.Fatalf("expected ApplyProject uninstall Changed=true")
	}
	afterRaw, _ := os.ReadFile(mcpPath)
	if strings.Contains(string(afterRaw), `"nektar"`) || !strings.Contains(string(afterRaw), `"sibling"`) {
		t.Fatalf("project uninstall clobbered sibling or left nektar:\n%s", string(afterRaw))
	}
}

func TestNativeEcosystemManifestsAndPackMCPB(t *testing.T) {
	// 1. Validate repo-root native manifests parse cleanly as JSON with expected keys.
	repoRoot := filepath.Join("..", "..")
	for _, rel := range []string{
		filepath.Join(".claude-plugin", "plugin.json"),
		filepath.Join(".claude-plugin", "marketplace.json"),
		filepath.Join(".claude-plugin", "hooks", "hooks.json"),
		filepath.Join(".cursor-plugin", "plugin.json"),
		filepath.Join(".cursor-plugin", "hooks", "hooks.json"),
		"gemini-extension.json",
	} {
		raw, err := os.ReadFile(filepath.Join(repoRoot, rel))
		if err != nil {
			t.Fatalf("read manifest %s: %v", rel, err)
		}
		var doc map[string]any
		if err := json.Unmarshal(raw, &doc); err != nil {
			t.Fatalf("invalid JSON in %s: %v", rel, err)
		}
	}

	// 2. Pack and inspect a real .mcpb ZIP bundle for Windows & Darwin.
	tmp := t.TempDir()
	fakeBin := filepath.Join(tmp, "nektar.exe")
	if err := os.WriteFile(fakeBin, []byte("MZ-test-binary"), 0o755); err != nil {
		t.Fatal(err)
	}
	outMCPB := filepath.Join(tmp, "nektar-windows-amd64.mcpb")
	if err := PackMCPB(outMCPB, fakeBin, "v0.2.2", "windows"); err != nil {
		t.Fatalf("PackMCPB failed: %v", err)
	}

	zr, err := zip.OpenReader(outMCPB)
	if err != nil {
		t.Fatalf("open mcpb zip: %v", err)
	}
	defer zr.Close()
	entries := make(map[string][]byte)
	for _, f := range zr.File {
		rc, err := f.Open()
		if err != nil {
			t.Fatal(err)
		}
		b, _ := io.ReadAll(rc)
		_ = rc.Close()
		entries[f.Name] = b
	}
	if _, ok := entries["bin/nektar.exe"]; !ok {
		t.Fatalf("mcpb missing bin/nektar.exe, entries=%v", entries)
	}
	var mf map[string]any
	if err := json.Unmarshal(entries["manifest.json"], &mf); err != nil {
		t.Fatalf("invalid mcpb manifest.json: %v", err)
	}
	if mf["manifest_version"] != "0.4" || mf["version"] != "0.2.2" {
		t.Fatalf("unexpected mcpb manifest header: %+v", mf)
	}
	srv, _ := mf["server"].(map[string]any)
	if srv["type"] != "binary" || srv["entry_point"] != "bin/nektar.exe" {
		t.Fatalf("unexpected mcpb server spec: %+v", srv)
	}
}
