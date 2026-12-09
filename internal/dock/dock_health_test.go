package dock

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestDetectHealthDriftAndCursorDisabled(t *testing.T) {
	home := t.TempDir()
	fakeActiveExe := filepath.Join(home, "bin", "nektar")
	if err := os.MkdirAll(filepath.Dir(fakeActiveExe), 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(fakeActiveExe, []byte("bin"), 0o700); err != nil {
		t.Fatal(err)
	}

	// Prepare Claude Code, Cursor (with disabled project!), Copilot, and OpenBot dirs.
	for _, d := range []string{
		filepath.Join(home, ".claude"),
		filepath.Join(home, ".cursor"),
		filepath.Join(home, ".copilot"),
		filepath.Join(home, ".openbot"),
	} {
		if err := os.MkdirAll(d, 0o750); err != nil {
			t.Fatal(err)
		}
	}

	// 1. Dock with an OLD stale exe path + EnableMarket=false, then detect with new exe + ExpectMarket=true.
	staleExe := filepath.Join(home, "old", "nektar-missing")
	Apply(Options{Home: home, ExePath: staleExe, LiveURL: "http://127.0.0.1:18430", EnableMarket: false}, []string{"auto"})

	// Simulate Cursor disabling "nektar" in a project's mcp-disabled.json (OpenBot quirk).
	curDisabledPath := filepath.Join(home, ".cursor", "projects", "demo-repo", "mcp-disabled.json")
	if err := os.MkdirAll(filepath.Dir(curDisabledPath), 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(curDisabledPath, []byte(`["nektar","other-mcp"]`), 0o600); err != nil {
		t.Fatal(err)
	}

	checkPathFalse := false
	clients := DetectAllWithOptions(DetectOptions{
		Home:         home,
		ExpectedExe:  fakeActiveExe,
		CheckMarket:  true,
		ExpectMarket: true,
		CheckPath:    &checkPathFalse,
	})
	byID := make(map[string]ClientStatus, len(clients))
	for _, c := range clients {
		byID[c.ID] = c
	}

	if c := byID["claude"]; !c.Docked || c.Health != "needs_repair" || len(c.Issues) == 0 {
		t.Fatalf("expected claude needs_repair with missing binary drift, got %+v", c)
	}
	if c := byID["claude"]; c.HooksEnabled == nil || !*c.HooksEnabled {
		t.Fatalf("expected claude HooksEnabled=true, got %+v", c.HooksEnabled)
	}
	if c := byID["cursor"]; !c.Docked || c.Health != "disabled" || !strings.Contains(strings.Join(c.Issues, "; "), "disabled in Cursor") {
		t.Fatalf("expected cursor health=disabled due to mcp-disabled.json, got %+v", c)
	}
	if c := byID["copilot"]; !c.Docked || c.Health != "needs_repair" {
		t.Fatalf("expected copilot docked with needs_repair drift, got %+v", c)
	}
	if c := byID["openbot"]; c.Docked || c.Health != "skill_only" {
		t.Fatalf("expected openbot honest skill_only status (Docked=false), got %+v", c)
	}

	// 2. Repair with active exe + EnableMarket=true -> fixes drift AND re-enables Cursor without dropping "other-mcp"!
	Apply(Options{Home: home, ExePath: fakeActiveExe, LiveURL: "http://127.0.0.1:18430", EnableMarket: true}, []string{"auto"})
	after := DetectAllWithOptions(DetectOptions{
		Home:         home,
		ExpectedExe:  fakeActiveExe,
		CheckMarket:  true,
		ExpectMarket: true,
		CheckPath:    &checkPathFalse,
	})
	afterByID := make(map[string]ClientStatus, len(after))
	for _, c := range after {
		afterByID[c.ID] = c
	}
	if c := afterByID["claude"]; c.Health != "configured" || len(c.Issues) != 0 {
		t.Fatalf("expected repaired claude health=configured with 0 issues, got %+v", c)
	}
	if c := afterByID["cursor"]; c.Health != "configured" || len(c.Issues) != 0 {
		t.Fatalf("expected repaired cursor health=configured with 0 issues, got %+v", c)
	}
	curRaw, _ := os.ReadFile(curDisabledPath)
	if strings.Contains(string(curRaw), "nektar") || !strings.Contains(string(curRaw), "other-mcp") {
		t.Fatalf("Cursor mcp-disabled.json should remove nektar while preserving other-mcp, got: %s", string(curRaw))
	}

	// 3. Claude Code MCP-only mode (DisableHooks=true) removes hooks cleanly while keeping MCP docked.
	Apply(Options{Home: home, ExePath: fakeActiveExe, LiveURL: "http://127.0.0.1:18430", EnableMarket: true, DisableHooks: true}, []string{"claude"})
	mcpOnly := DetectAllWithOptions(DetectOptions{Home: home, ExpectedExe: fakeActiveExe, CheckPath: &checkPathFalse})
	for _, c := range mcpOnly {
		if c.ID == "claude" {
			if !c.Docked || c.HooksEnabled == nil || *c.HooksEnabled {
				t.Fatalf("expected claude docked with HooksEnabled=false in MCP-only mode, got %+v", c)
			}
		}
	}

	// 4. Plain `args: ["mcp"]` (no explicit --enable-market flag) is healthy when ExpectMarket=true
	// because market is enabled by default in `nektar mcp`, while `--enable-market=false` is flagged as drift.
	if issues := checkCommandHealth(fakeActiveExe, []string{"mcp"}, fakeActiveExe, true, true); len(issues) != 0 {
		t.Fatalf("expected plain `mcp` args to have 0 issues when market is enabled by default, got %v", issues)
	}
	if issues := checkCommandHealth(fakeActiveExe, []string{"mcp", "--enable-market=false"}, fakeActiveExe, true, true); len(issues) == 0 {
		t.Fatalf("expected explicit --enable-market=false to trigger drift issue")
	}
}

func TestManagedSkillOwnershipPreservesUserEdits(t *testing.T) {
	dir := t.TempDir()
	skillPath := filepath.Join(dir, "nektar-memory", "SKILL.md")

	// 1. Fresh install writes SKILL.md + .nektar-managed.json marker.
	changed, preserved, err := installManagedSkill(skillPath, false, false)
	if err != nil || !changed || preserved {
		t.Fatalf("fresh install = (%v, %v, %v), want (true, false, nil)", changed, preserved, err)
	}
	markerPath := filepath.Join(dir, "nektar-memory", skillOwnershipMarker)
	if !fileExists(markerPath) {
		t.Fatalf("expected ownership marker at %s", markerPath)
	}

	// 2. Hand-edit SKILL.md -> re-install and uninstall MUST preserve user edits without clobbering!
	customBody := []byte("# my custom user-edited skill\nkeep me\n")
	if err := os.WriteFile(skillPath, customBody, 0o644); err != nil {
		t.Fatal(err)
	}
	changed, preserved, err = installManagedSkill(skillPath, false, false)
	if err != nil || changed || !preserved {
		t.Fatalf("re-install over user edit = (%v, %v, %v), want (false, true, nil)", changed, preserved, err)
	}
	changed, preserved, err = installManagedSkill(skillPath, false, true)
	if err != nil || changed || !preserved {
		t.Fatalf("uninstall over user edit = (%v, %v, %v), want (false, true, nil)", changed, preserved, err)
	}
	got, _ := os.ReadFile(skillPath)
	if string(got) != string(customBody) {
		t.Fatalf("user-edited SKILL.md was modified: got %q", string(got))
	}
}
