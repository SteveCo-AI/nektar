package dock

import (
	"encoding/json"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

// TestDockAll19ClientsSchemaIdempotencyAndUninstall exercises every single one of the 21 supported AI
// clients end-to-end: detection, valid config schema generation, --enable-market propagation,
// idempotent re-docking, and non-destructive uninstall.
func TestDockAll19ClientsSchemaIdempotencyAndUninstall(t *testing.T) {
	home := t.TempDir()
	allIDs := []string{
		"claude", "claude-desktop", "cursor", "vscode", "windsurf",
		"zed", "cline", "roo-code", "opencode", "gemini", "antigravity",
		"copilot", "continue", "codex", "hermes", "openclaw", "goose",
		"openbot", "openai", "open-webui", "postman",
	}

	// Verify DetectAll returns all 21 clients cleanly.
	detected := DetectAll(home)
	if len(detected) != len(allIDs) {
		t.Fatalf("expected %d supported clients in DetectAll, got %d", len(allIDs), len(detected))
	}
	detMap := make(map[string]ClientStatus, len(detected))
	for _, c := range detected {
		detMap[c.ID] = c
	}
	for _, id := range allIDs {
		if _, ok := detMap[id]; !ok {
			t.Fatalf("DetectAll missing client %q", id)
		}
	}

	exe := `C:\Users\alice\AppData\Local\nektar\nektar.exe`
	opts := Options{
		Home:         home,
		ExePath:      exe,
		LiveURL:      "http://127.0.0.1:18430",
		Token:        "tok-audit-123",
		EnableMarket: true,
	}

	// 1. Apply all 19 clients explicitly and assert zero errors + Changed=true.
	res := Apply(opts, allIDs)
	if len(res) != len(allIDs) {
		t.Fatalf("expected %d Apply results, got %d", len(allIDs), len(res))
	}
	resMap := make(map[string]ApplyResult, len(res))
	for _, r := range res {
		if r.Error != "" {
			t.Fatalf("client %s failed Apply: %s", r.Client, r.Error)
		}
		if !r.Changed {
			t.Fatalf("client %s expected Changed=true on initial dock", r.Client)
		}
		resMap[r.Client] = r
	}

	// 2. Validate generated schema for every single client!
	validateJSONClients(t, resMap, exe)
	validateNonJSONClients(t, home, resMap)

	// 3. Verify DetectAll reports all MCP-dockable clients as Docked=true and OpenBot honestly as skill_only!
	afterDock := DetectAll(home)
	for _, c := range afterDock {
		if c.ID == "openbot" {
			if c.Docked || c.Health != "skill_only" {
				t.Fatalf("after dock: expected openbot Docked=false Health=skill_only, got %+v", c)
			}
			continue
		}
		if !c.Docked {
			t.Fatalf("after dock: expected client %q Docked=true (path=%s)", c.ID, c.ConfigPath)
		}
	}

	// 4. Idempotent second run must report Changed=false for all 19 clients!
	res2 := Apply(opts, allIDs)
	for _, r := range res2 {
		if r.Error != "" {
			t.Fatalf("second dock of %s errored: %s", r.Client, r.Error)
		}
		if r.Changed {
			t.Fatalf("second dock of %s was not idempotent (Changed=true, notes=%v)", r.Client, r.Notes)
		}
	}

	// 5. Uninstall must cleanly undock all 19 clients!
	opts.Uninstall = true
	resUn := Apply(opts, allIDs)
	for _, r := range resUn {
		if r.Error != "" {
			t.Fatalf("uninstall of %s errored: %s", r.Client, r.Error)
		}
	}
	afterUn := DetectAll(home)
	for _, c := range afterUn {
		if c.Docked {
			t.Fatalf("after uninstall: expected client %q Docked=false (path=%s)", c.ID, c.ConfigPath)
		}
	}
}

func validateJSONClients(t *testing.T, resMap map[string]ApplyResult, exe string) {
	t.Helper()
	stdMCP := []string{"claude", "claude-desktop", "cursor", "windsurf", "cline", "roo-code", "gemini", "antigravity", "copilot"}
	for _, id := range stdMCP {
		raw, err := os.ReadFile(resMap[id].Files[0])
		if err != nil {
			t.Fatalf("%s read %s: %v", id, resMap[id].Files[0], err)
		}
		var doc map[string]any
		if err := json.Unmarshal(raw, &doc); err != nil {
			t.Fatalf("%s invalid JSON: %v\n%s", id, err, string(raw))
		}
		srv := doc["mcpServers"].(map[string]any)["nektar"].(map[string]any)
		if srv["command"] != exe {
			t.Fatalf("%s command mismatch: got %v want %s", id, srv["command"], exe)
		}
		args := srv["args"].([]any)
		if len(args) != 2 || args[0] != "mcp" || args[1] != "--enable-market" {
			t.Fatalf("%s unexpected args: %v", id, args)
		}
	}

	// VS Code uses root key "servers" + type:"stdio"
	vsRaw, _ := os.ReadFile(resMap["vscode"].Files[0])
	var vsDoc map[string]any
	if err := json.Unmarshal(vsRaw, &vsDoc); err != nil {
		t.Fatalf("vscode invalid JSON: %v", err)
	}
	vsSrv := vsDoc["servers"].(map[string]any)["nektar"].(map[string]any)
	if vsSrv["type"] != "stdio" || vsSrv["command"] != exe {
		t.Fatalf("vscode schema mismatch: %+v", vsSrv)
	}

	// Zed uses root key "context_servers"
	zedRaw, _ := os.ReadFile(resMap["zed"].Files[0])
	var zedDoc map[string]any
	if err := json.Unmarshal(zedRaw, &zedDoc); err != nil {
		t.Fatalf("zed invalid JSON: %v", err)
	}
	zedSrv := zedDoc["context_servers"].(map[string]any)["nektar"].(map[string]any)
	if zedSrv["command"] != exe {
		t.Fatalf("zed schema mismatch: %+v", zedSrv)
	}

	// OpenCode uses root key "mcp" + type:"local" + command:[exe, "mcp", "--enable-market"] + enabled:true
	ocRaw, _ := os.ReadFile(resMap["opencode"].Files[0])
	var ocDoc map[string]any
	if err := json.Unmarshal(ocRaw, &ocDoc); err != nil {
		t.Fatalf("opencode invalid JSON: %v", err)
	}
	ocSrv := ocDoc["mcp"].(map[string]any)["nektar"].(map[string]any)
	cmdArr := ocSrv["command"].([]any)
	if ocSrv["type"] != "local" || ocSrv["enabled"] != true || len(cmdArr) != 3 || cmdArr[0] != exe || cmdArr[2] != "--enable-market" {
		t.Fatalf("opencode schema mismatch: %+v", ocSrv)
	}
}

func validateNonJSONClients(t *testing.T, home string, resMap map[string]ApplyResult) {
	t.Helper()
	// Continue v1 YAML schema
	contRaw, err := os.ReadFile(resMap["continue"].Files[0])
	if err != nil {
		t.Fatalf("continue read: %v", err)
	}
	contStr := string(contRaw)
	for _, want := range []string{"schema: v1", "mcpServers:", "  - name: nektar", "--enable-market"} {
		if !strings.Contains(contStr, want) {
			t.Fatalf("continue YAML missing %q:\n%s", want, contStr)
		}
	}

	// Cursor v1 stop hook includes type:"command"
	cursorHookRaw, err := os.ReadFile(filepath.Join(home, ".cursor", "hooks.json"))
	if err != nil {
		t.Fatalf("cursor hooks.json missing: %v", err)
	}
	if !strings.Contains(string(cursorHookRaw), `"type": "command"`) {
		t.Fatalf("cursor hooks.json missing type:command:\n%s", string(cursorHookRaw))
	}

	// Codex CLI TOML
	codexRaw, _ := os.ReadFile(resMap["codex"].Files[0])
	if !strings.Contains(string(codexRaw), `args = ["mcp", "--enable-market"]`) {
		t.Fatalf("codex config.toml missing --enable-market:\n%s", string(codexRaw))
	}

	// Hermes Agent uses stdio command for loopback daemon
	hermesRaw, _ := os.ReadFile(resMap["hermes"].Files[0])
	if !strings.Contains(string(hermesRaw), "command:") || !strings.Contains(string(hermesRaw), `"--enable-market"`) {
		t.Fatalf("hermes config.yaml expected stdio command + --enable-market:\n%s", string(hermesRaw))
	}

	// Goose YAML has full stdio schema & platform-appropriate path
	goosePath := resMap["goose"].Files[0]
	if runtime.GOOS == "windows" && !strings.Contains(strings.ToLower(goosePath), filepath.Join("block", "goose", "config")) {
		t.Fatalf("expected Windows Goose path under AppData/Roaming/Block/goose/config, got %s", goosePath)
	}
	gooseRaw, _ := os.ReadFile(goosePath)
	for _, want := range []string{"type: stdio", "description:", "envs: {}", "timeout: 300", "--enable-market"} {
		if !strings.Contains(string(gooseRaw), want) {
			t.Fatalf("goose config.yaml missing %q:\n%s", want, string(gooseRaw))
		}
	}

	// OpenClaw default mode writes conflict-free mcp.servers.nektar + SKILL.md
	ocCfgRaw, err := os.ReadFile(filepath.Join(home, ".openclaw", "openclaw.json"))
	if err != nil {
		t.Fatalf("openclaw openclaw.json missing: %v", err)
	}
	if !strings.Contains(string(ocCfgRaw), `"servers"`) || !strings.Contains(string(ocCfgRaw), `"--enable-market"`) {
		t.Fatalf("openclaw openclaw.json missing conflict-free mcp.servers.nektar:\n%s", string(ocCfgRaw))
	}
	if !fileExists(filepath.Join(home, ".openclaw", "skills", "nektar-memory", "SKILL.md")) {
		t.Fatalf("openclaw SKILL.md missing")
	}

	// OpenBot, OpenAI SDK, Open WebUI, Postman JSON snippets valid
	for _, id := range []string{"openbot", "openai", "open-webui", "postman"} {
		p := resMap[id].Files[len(resMap[id].Files)-1]
		b, err := os.ReadFile(p)
		if err != nil {
			t.Fatalf("%s snippet read %s: %v", id, p, err)
		}
		var j map[string]any
		if err := json.Unmarshal(b, &j); err != nil {
			t.Fatalf("%s invalid snippet JSON %s: %v", id, p, err)
		}
	}
}

func TestDockCodexDeduplicatesExistingUnmanagedTable(t *testing.T) {
	home := t.TempDir()
	codexDir := filepath.Join(home, ".codex")
	if err := os.MkdirAll(codexDir, 0o750); err != nil {
		t.Fatal(err)
	}
	cfgPath := filepath.Join(codexDir, "config.toml")
	// Simulate a user who previously had an unmanaged [mcp_servers.nektar] + sub-table + siblings.
	initial := strings.Join([]string{
		`model = "gpt-5"`,
		"",
		"[mcp_servers.nektar]",
		`url = "http://old.example:8080/mcp"`,
		`bearer_token_env_var = "OLD_TOK"`,
		"",
		"[mcp_servers.nektar.env]",
		`FOO = "bar"`,
		"",
		"[mcp_servers.nektar-alice]",
		`url = "http://localhost:8461/mcp"`,
		"",
		"[tui]",
		"notifications = true",
		"",
	}, "\n")
	if err := os.WriteFile(cfgPath, []byte(initial), 0o600); err != nil {
		t.Fatal(err)
	}

	res := Apply(Options{Home: home, ExePath: `C:\nektar.exe`}, []string{"codex"})
	if len(res) != 1 || res[0].Error != "" {
		t.Fatalf("unexpected codex dock result: %+v", res)
	}
	after, _ := os.ReadFile(cfgPath)
	s := string(after)
	if count := strings.Count(s, "[mcp_servers.nektar]"); count != 1 {
		t.Fatalf("expected exactly 1 [mcp_servers.nektar] table, got %d:\n%s", count, s)
	}
	if strings.Contains(s, "old.example") || strings.Contains(s, "[mcp_servers.nektar.env]") {
		t.Fatalf("stale unmanaged [mcp_servers.nektar] entry was not stripped:\n%s", s)
	}
	if !strings.Contains(s, "[mcp_servers.nektar-alice]") || !strings.Contains(s, "[tui]") {
		t.Fatalf("sibling Codex tables were clobbered:\n%s", s)
	}
}

func TestDockAntigravity2PrefersGeminiConfigOverLegacy(t *testing.T) {
	home := t.TempDir()
	modernDir := filepath.Join(home, ".gemini", "config")
	legacyDir := filepath.Join(home, ".gemini", "antigravity")
	if err := os.MkdirAll(modernDir, 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(legacyDir, 0o750); err != nil {
		t.Fatal(err)
	}
	modernCfg := filepath.Join(modernDir, "mcp_config.json")
	if err := os.WriteFile(modernCfg, []byte(`{"mcpServers":{"keep":{"command":"keep"}}}`), 0o600); err != nil {
		t.Fatal(err)
	}

	res := Apply(Options{Home: home, ExePath: "/usr/local/bin/nektar"}, []string{"antigravity"})
	if len(res) != 1 || res[0].Error != "" || !res[0].Changed {
		t.Fatalf("unexpected antigravity dock result: %+v", res)
	}
	if res[0].Files[0] != modernCfg {
		t.Fatalf("expected Antigravity 2.0 to target %s, got %s", modernCfg, res[0].Files[0])
	}
	if !IsJSONEntryDocked(modernCfg, "mcpServers", "nektar") {
		t.Fatalf("expected nektar in %s", modernCfg)
	}
	if !fileExists(filepath.Join(modernDir, "skills", "nektar-memory", "SKILL.md")) {
		t.Fatalf("expected SKILL.md under ~/.gemini/config/skills/nektar-memory/SKILL.md")
	}
}

func TestDockHermesReplacesUnmanagedHTTPAndSupportsRemoteURL(t *testing.T) {
	home := t.TempDir()
	hermesDir := resolveHermesDir(home)
	if err := os.MkdirAll(hermesDir, 0o750); err != nil {
		t.Fatal(err)
	}
	cfgPath := filepath.Join(hermesDir, "config.yaml")
	initial := "mcp_servers:\n  nektar:\n    url: http://127.0.0.1:18420/mcp\n    enabled: true\n  sibling:\n    command: other\n"
	if err := os.WriteFile(cfgPath, []byte(initial), 0o600); err != nil {
		t.Fatal(err)
	}

	// Local loopback dock replaces stale unmanaged HTTP entry with stdio command while keeping sibling!
	res := Apply(Options{Home: home, ExePath: "/usr/local/bin/nektar", LiveURL: "http://127.0.0.1:18430"}, []string{"hermes"})
	if len(res) != 1 || res[0].Error != "" {
		t.Fatalf("hermes local dock failed: %+v", res)
	}
	localRaw, _ := os.ReadFile(cfgPath)
	localStr := string(localRaw)
	if strings.Count(localStr, "  nektar:") != 1 {
		t.Fatalf("expected exactly 1 nektar entry in hermes config.yaml:\n%s", localStr)
	}
	if !strings.Contains(localStr, `command: "/usr/local/bin/nektar"`) || !strings.Contains(localStr, "  sibling:") {
		t.Fatalf("unexpected local hermes config:\n%s", localStr)
	}

	// Remote non-loopback URL switches cleanly to Streamable HTTP with Authorization header!
	resRemote := Apply(Options{Home: home, ExePath: "/usr/local/bin/nektar", LiveURL: "https://brain.example.com", Token: "secret-tok"}, []string{"hermes"})
	if len(resRemote) != 1 || resRemote[0].Error != "" || !resRemote[0].Changed {
		t.Fatalf("hermes remote dock failed: %+v", resRemote)
	}
	remoteRaw, _ := os.ReadFile(cfgPath)
	remoteStr := string(remoteRaw)
	if !strings.Contains(remoteStr, "url: https://brain.example.com/mcp") || !strings.Contains(remoteStr, `Authorization: "Bearer secret-tok"`) {
		t.Fatalf("unexpected remote hermes config:\n%s", remoteStr)
	}
}
