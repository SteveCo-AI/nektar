package dock

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"time"
)

const skillOwnershipMarker = ".nektar-managed.json"

type skillOwnershipRecord struct {
	ManagedBy string `json:"managedBy"`
	SHA256    string `json:"sha256"`
	UpdatedAt int64  `json:"updatedAt"`
}

// DetectOptions configures enhanced client detection with binary drift & health inspection.
type DetectOptions struct {
	Home         string
	ExpectedExe  string
	ClientID     string // optional: restrict scan to one client ID
	CheckMarket  bool
	ExpectMarket bool
	CheckPath    *bool // nil => auto (true only when Home is the real user home dir)
}

func isRealUserHome(home string) bool {
	realHome, err := os.UserHomeDir()
	if err != nil || strings.TrimSpace(realHome) == "" || strings.TrimSpace(home) == "" {
		return false
	}
	return strings.EqualFold(filepath.Clean(home), filepath.Clean(realHome))
}

func shouldCheckPath(opts DetectOptions) bool {
	if opts.CheckPath != nil {
		return *opts.CheckPath
	}
	return isRealUserHome(opts.Home)
}

var clientBinaryNames = map[string][]string{
	"claude":   {"claude"},
	"codex":    {"codex"},
	"gemini":   {"gemini"},
	"opencode": {"opencode"},
	"goose":    {"goose"},
	"cline":    {"cline"},
	"hermes":   {"hermes"},
	"copilot":  {"copilot"},
	"openbot":  {"openbot"},
}

var (
	pathBinCacheMu   sync.Mutex
	pathBinCacheKey  string
	pathBinCacheAt   time.Time
	pathBinCacheHits map[string]bool
)

const pathBinCacheTTL = 5 * time.Second

func lookupClientBinary(clientID string) bool {
	return lookupInstalledClientBinaries()[clientID]
}

func lookupInstalledClientBinaries() map[string]bool {
	pathEnv := os.Getenv("PATH")
	pathExt := ""
	if runtime.GOOS == "windows" {
		pathExt = os.Getenv("PATHEXT")
	}
	cacheKey := pathEnv + "\x00" + pathExt

	pathBinCacheMu.Lock()
	if pathBinCacheHits != nil && pathBinCacheKey == cacheKey && time.Since(pathBinCacheAt) < pathBinCacheTTL {
		hits := pathBinCacheHits
		pathBinCacheMu.Unlock()
		return hits
	}
	pathBinCacheMu.Unlock()

	hits := scanClientBinariesInPath(pathEnv, pathExt)

	pathBinCacheMu.Lock()
	pathBinCacheKey = cacheKey
	pathBinCacheAt = time.Now()
	pathBinCacheHits = hits
	pathBinCacheMu.Unlock()
	return hits
}

func buildWantedClientBinaryFiles(pathExt string) map[string]string {
	want := make(map[string]string, len(clientBinaryNames)*8)
	if runtime.GOOS != "windows" {
		for cid, names := range clientBinaryNames {
			for _, n := range names {
				want[n] = cid
			}
		}
		return want
	}
	var exts []string
	for raw := range strings.SplitSeq(pathExt, ";") {
		e := strings.ToLower(strings.TrimSpace(raw))
		if e == "" {
			continue
		}
		if !strings.HasPrefix(e, ".") {
			e = "." + e
		}
		exts = append(exts, e)
	}
	if len(exts) == 0 {
		exts = []string{".com", ".exe", ".bat", ".cmd"}
	}
	for cid, names := range clientBinaryNames {
		for _, n := range names {
			low := strings.ToLower(n)
			want[low] = cid
			for _, ext := range exts {
				want[low+ext] = cid
			}
		}
	}
	return want
}

func isRunnableClientFile(dir, name string, isDir bool) bool {
	if isDir {
		return false
	}
	st, err := os.Stat(filepath.Join(dir, filepath.Base(name))) //nolint:gosec // G703: dir is from PATH and name is an os.ReadDir entry
	if err != nil || st.IsDir() {
		return false
	}
	if runtime.GOOS == "windows" {
		return true
	}
	return st.Mode()&0o111 != 0
}

func scanClientBinariesInPath(pathEnv, pathExt string) map[string]bool {
	found := make(map[string]bool, len(clientBinaryNames))
	want := buildWantedClientBinaryFiles(pathExt)
	remaining := len(clientBinaryNames)
	for _, dir := range filepath.SplitList(pathEnv) {
		if dir == "" || remaining == 0 {
			continue
		}
		entries, err := os.ReadDir(dir)
		if err != nil {
			continue
		}
		for _, ent := range entries {
			name := ent.Name()
			key := name
			if runtime.GOOS == "windows" {
				key = strings.ToLower(name)
			}
			cid, ok := want[key]
			if !ok || found[cid] {
				continue
			}
			if isRunnableClientFile(dir, name, ent.IsDir()) {
				found[cid] = true
				remaining--
			}
		}
	}
	return found
}

func pathsEqual(a, b string) bool {
	ca := filepath.Clean(strings.TrimSpace(a))
	cb := filepath.Clean(strings.TrimSpace(b))
	if ca == "" || cb == "" {
		return false
	}
	if runtime.GOOS == "windows" {
		return strings.EqualFold(ca, cb)
	}
	return ca == cb
}

func configuredBinaryExists(cmd string) bool {
	cmd = strings.TrimSpace(cmd)
	if cmd == "" {
		return false
	}
	if filepath.IsAbs(cmd) || strings.ContainsAny(cmd, `/\`) {
		return fileExists(cmd)
	}
	_, err := exec.LookPath(cmd)
	return err == nil
}

func commandMatchesExpected(cmd, expectedExe string) bool {
	if pathsEqual(cmd, expectedExe) {
		return true
	}
	// Bare "nektar" on PATH matches expectedExe when LookPath resolves to the same binary.
	if !filepath.IsAbs(cmd) && !strings.ContainsAny(cmd, `/\`) {
		if resolved, err := exec.LookPath(cmd); err == nil && pathsEqual(resolved, expectedExe) {
			return true
		}
	}
	return false
}

func extractJSONEntryCommand(entry map[string]any, mode string) (cmd string, args []string, isHTTP bool) {
	if mode == "http" || mode == "gemini" {
		return "", nil, true
	}
	if typ, _ := entry["type"].(string); strings.EqualFold(typ, "http") {
		return "", nil, true
	}
	if rawCmd, ok := entry["command"].(string); ok {
		cmd = strings.TrimSpace(rawCmd)
		if rawArgs, ok2 := entry["args"].([]any); ok2 {
			for _, a := range rawArgs {
				if s, ok3 := a.(string); ok3 {
					args = append(args, s)
				}
			}
		}
		return cmd, args, false
	}
	if arr, ok := entry["command"].([]any); ok && len(arr) > 0 {
		if s, ok2 := arr[0].(string); ok2 {
			cmd = strings.TrimSpace(s)
		}
		for _, a := range arr[1:] {
			if s, ok2 := a.(string); ok2 {
				args = append(args, s)
			}
		}
	}
	return cmd, args, false
}

func checkCommandHealth(cmd string, args []string, expectedExe string, checkMarket, expectMarket bool) []string {
	var issues []string
	if cmd != "" {
		if !configuredBinaryExists(cmd) {
			issues = append(issues, fmt.Sprintf("configured binary not found: %s", cmd))
		} else if expectedExe != "" && !commandMatchesExpected(cmd, expectedExe) {
			issues = append(issues, fmt.Sprintf("binary path drift (%s vs active %s)", filepath.Base(cmd), filepath.Base(expectedExe)))
		}
	}
	if checkMarket {
		explicitDisabled := slices.Contains(args, "--enable-market=false") || slices.Contains(args, "-enable-market=false")
		explicitEnabled := slices.Contains(args, "--enable-market") || slices.Contains(args, "--enable-market=true") ||
			slices.Contains(args, "-enable-market") || slices.Contains(args, "-enable-market=true")
		if expectMarket && explicitDisabled {
			issues = append(issues, "market disabled in config (--enable-market=false); run Repair to enable market/box tools")
		} else if !expectMarket && explicitEnabled {
			issues = append(issues, "extra --enable-market flag (daemon is in memory-only mode)")
		}
	}
	return issues
}

func inspectJSONEntryHealth(cfgPath, rootKey, mode, expectedExe string, checkMarket, expectMarket bool) (string, []string) {
	raw, err := os.ReadFile(cfgPath) //nolint:gosec // user config file path
	if err != nil || len(bytes.TrimSpace(raw)) == 0 {
		return "", nil
	}
	raw = bytes.TrimPrefix(raw, []byte{0xEF, 0xBB, 0xBF})
	var root map[string]any
	if err := json.Unmarshal(raw, &root); err != nil {
		return "", []string{"invalid JSON config: " + err.Error()}
	}
	sec, _ := root[rootKey].(map[string]any)
	entry, _ := sec["nektar"].(map[string]any)
	if entry == nil {
		return "", nil
	}
	cmd, args, isHTTP := extractJSONEntryCommand(entry, mode)
	if isHTTP {
		return "", nil
	}
	return cmd, checkCommandHealth(cmd, args, expectedExe, checkMarket, expectMarket)
}

func cursorDataHomes(home string) []string {
	homes := []string{filepath.Join(home, ".cursor")}
	switch runtime.GOOS {
	case "windows":
		homes = append(homes, filepath.Join(resolveAppData(home), "Cursor"))
	case "darwin":
		homes = append(homes, filepath.Join(home, "Library", "Application Support", "Cursor"))
	default:
		homes = append(homes, filepath.Join(home, ".config", "Cursor"))
	}
	return homes
}

// cursorDisabledProjects scans Cursor's per-project mcp-disabled.json files for "nektar".
func cursorDisabledProjects(home string) []string {
	var disabled []string
	seen := make(map[string]bool)
	for _, root := range cursorDataHomes(home) {
		matches, _ := filepath.Glob(filepath.Join(root, "projects", "*", "mcp-disabled.json"))
		for _, p := range matches {
			raw, err := os.ReadFile(p) //nolint:gosec // bounded Cursor project config glob
			if err != nil {
				continue
			}
			var list []string
			if json.Unmarshal(bytes.TrimPrefix(raw, []byte{0xEF, 0xBB, 0xBF}), &list) != nil {
				continue
			}
			if slices.Contains(list, "nektar") {
				slug := filepath.Base(filepath.Dir(p))
				if !seen[slug] {
					seen[slug] = true
					disabled = append(disabled, slug)
				}
			}
		}
	}
	return disabled
}

// enableCursorDisabledProjects removes "nektar" from any Cursor project mcp-disabled.json files
// without altering any other disabled MCP servers.
func enableCursorDisabledProjects(home string, dry bool) ([]string, error) {
	var updated []string
	for _, root := range cursorDataHomes(home) {
		matches, _ := filepath.Glob(filepath.Join(root, "projects", "*", "mcp-disabled.json"))
		for _, p := range matches {
			raw, err := os.ReadFile(p) //nolint:gosec // bounded Cursor project config glob
			if err != nil {
				continue
			}
			var list []string
			if json.Unmarshal(bytes.TrimPrefix(raw, []byte{0xEF, 0xBB, 0xBF}), &list) != nil {
				continue
			}
			kept := make([]string, 0, len(list))
			removed := false
			for _, name := range list {
				if name == "nektar" {
					removed = true
					continue
				}
				kept = append(kept, name)
			}
			if !removed {
				continue
			}
			updated = append(updated, p)
			if dry {
				continue
			}
			out, mErr := json.MarshalIndent(kept, "", "  ")
			if mErr != nil {
				return updated, mErr
			}
			if wErr := writeFileAtomic(p, append(out, '\n'), 0o600); wErr != nil {
				return updated, wErr
			}
		}
	}
	return updated, nil
}

// isClaudePluginInstalled checks whether Nektar's native Claude Code plugin is already registered
// in ~/.claude/plugins/installed_plugins.json or enabled via ~/.claude/settings.json enabledPlugins.
func isClaudePluginInstalled(home string) bool {
	if raw, err := os.ReadFile(filepath.Join(home, ".claude", "plugins", "installed_plugins.json")); err == nil { //nolint:gosec // user Claude plugin manifest
		var doc struct {
			Plugins map[string]any `json:"plugins"`
		}
		if json.Unmarshal(bytes.TrimPrefix(raw, []byte{0xEF, 0xBB, 0xBF}), &doc) == nil {
			for k := range doc.Plugins {
				low := strings.ToLower(strings.TrimSpace(k))
				if low == "nektar" || strings.HasPrefix(low, "nektar@") {
					return true
				}
			}
		}
	}
	if raw, err := os.ReadFile(filepath.Join(home, ".claude", "settings.json")); err == nil { //nolint:gosec // user Claude settings
		var doc struct {
			EnabledPlugins map[string]bool `json:"enabledPlugins"`
		}
		if json.Unmarshal(bytes.TrimPrefix(raw, []byte{0xEF, 0xBB, 0xBF}), &doc) == nil {
			for k, enabled := range doc.EnabledPlugins {
				low := strings.ToLower(strings.TrimSpace(k))
				if enabled && (low == "nektar" || strings.HasPrefix(low, "nektar@")) {
					return true
				}
			}
		}
	}
	return false
}

func claudeHooksEnabled(home string) bool {
	return fileContainsAnyHook(filepath.Join(home, ".claude", "settings.json"))
}

func cursorHooksEnabled(home string) bool {
	return fileContainsAnyHook(filepath.Join(home, ".cursor", "hooks.json"))
}

func codexHooksEnabled(home string) bool {
	return fileContainsAnyHook(filepath.Join(home, ".codex", "hooks.json"))
}

func geminiHooksEnabled(settingsPath string) bool {
	return fileContainsAnyHook(settingsPath)
}

func fileContainsAnyHook(p string) bool {
	raw, err := os.ReadFile(p) //nolint:gosec // user hook config file
	if err != nil {
		return false
	}
	s := string(raw)
	return strings.Contains(s, "hook prefetch") ||
		strings.Contains(s, "hook verify-receipt") ||
		strings.Contains(s, "hook session-start") ||
		strings.Contains(s, "hook outcome")
}

func sha256Hex(b []byte) string {
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}

func installManagedSkill(dst string, dry, uninstall bool) (changed, preservedUserEdit bool, err error) {
	return installManagedFile(dst, SkillMarkdown(), skillOwnershipMarker, "name: nektar-memory", dry, uninstall)
}

func installManagedCursorRule(dst string, dry, uninstall bool) (changed, preservedUserEdit bool, err error) {
	return installManagedFile(dst, CursorRuleMarkdown(), ".nektar-rule-managed.json", "# Nektar Provable Memory Protocol", dry, uninstall)
}

// installManagedFile writes a Nektar-managed skill or rule file alongside an ownership SHA-256 marker.
// Unmodified managed files upgrade or uninstall cleanly; hand-edited user files are preserved without clobbering.
func installManagedFile(dst string, want []byte, markerName, legacySig string, dry, uninstall bool) (changed, preservedUserEdit bool, err error) {
	markerPath := filepath.Join(filepath.Dir(dst), markerName)
	var marker skillOwnershipRecord
	hasMarker := false
	if mRaw, mErr := os.ReadFile(markerPath); mErr == nil { //nolint:gosec // managed marker path
		if json.Unmarshal(mRaw, &marker) == nil && marker.ManagedBy == "nektar" && marker.SHA256 != "" {
			hasMarker = true
		}
	}

	existing, existErr := os.ReadFile(dst) //nolint:gosec // managed skill/rule path
	exists := existErr == nil
	wantHash := sha256Hex(want)

	isUserModified := func() bool {
		if !exists || bytes.Equal(existing, want) {
			return false
		}
		if hasMarker && strings.EqualFold(sha256Hex(existing), marker.SHA256) {
			return false
		}
		if !hasMarker && legacySig != "" && bytes.Contains(existing, []byte(legacySig)) {
			return false
		}
		return true
	}

	if uninstall {
		return uninstallManagedFile(dst, markerPath, exists, hasMarker, isUserModified(), dry)
	}

	if exists && isUserModified() {
		return false, true, nil
	}
	if exists && bytes.Equal(existing, want) && hasMarker && strings.EqualFold(marker.SHA256, wantHash) {
		return false, false, nil
	}
	if dry {
		return true, false, nil
	}
	if err := writeFileAtomic(dst, want, 0o644); err != nil {
		return false, false, err
	}
	rec, _ := json.MarshalIndent(skillOwnershipRecord{
		ManagedBy: "nektar",
		SHA256:    wantHash,
		UpdatedAt: time.Now().Unix(),
	}, "", "  ")
	_ = writeFileAtomic(markerPath, append(rec, '\n'), 0o644)
	return true, false, nil
}

func uninstallManagedFile(dst, markerPath string, exists, hasMarker, userModified, dry bool) (bool, bool, error) {
	if !exists {
		if !dry && hasMarker {
			_ = os.Remove(markerPath)
		}
		return false, false, nil
	}
	if userModified {
		return false, true, nil
	}
	if dry {
		return true, false, nil
	}
	_ = os.Remove(markerPath)
	return true, false, os.Remove(dst)
}

func resolveOpenBotDir(home string) string {
	dot := filepath.Join(home, ".openbot")
	if dirExists(dot) {
		return dot
	}
	switch runtime.GOOS {
	case "windows":
		if cand := filepath.Join(resolveAppData(home), "OpenBot"); dirExists(cand) {
			return cand
		}
	case "darwin":
		if cand := filepath.Join(home, "Library", "Application Support", "OpenBot"); dirExists(cand) {
			return cand
		}
	default:
		if cand := filepath.Join(home, ".config", "OpenBot"); dirExists(cand) {
			return cand
		}
	}
	return dot
}

func dockOpenBot(home, exePath, liveURL string, opts Options) ApplyResult {
	skillPath := filepath.Join(home, ".agents", "skills", "nektar-memory", "SKILL.md")
	snippetPath := filepath.Join(home, ".nektar", "openbot-mcp.json")
	res := ApplyResult{Client: "openbot", Label: "OpenBot", Level: "L2", Files: []string{skillPath, snippetPath}}

	sChanged, preserved, sErr := installManagedSkill(skillPath, opts.Dry, opts.Uninstall)
	if sErr != nil {
		res.Error = sErr.Error()
		res.Notes = append(res.Notes, "skill error: "+sErr.Error())
	} else {
		if sChanged {
			res.Changed = true
		}
		if preserved {
			res.Notes = append(res.Notes, "preserved user-edited SKILL.md")
		} else {
			res.Notes = append(res.Notes, "skill -> "+skillPath)
		}
	}

	if opts.Uninstall {
		if fileExists(snippetPath) {
			res.Changed = true
			if !opts.Dry {
				_ = os.Remove(snippetPath)
			}
		}
		return res
	}

	snippet, _ := json.MarshalIndent(map[string]any{
		"name":      "nektar",
		"transport": "stdio",
		"command":   exePath,
		"args":      mcpCommandArgs(opts.EnableMarket),
		"httpUrl":   strings.TrimRight(liveURL, "/") + "/mcp",
		"skillDir":  filepath.Dir(skillPath),
		"note":      "Import this MCP server in OpenBot Settings -> MCP (skill is already auto-loaded from ~/.agents/skills).",
	}, "", "  ")
	snippet = append(snippet, '\n')
	if old, err := os.ReadFile(snippetPath); err != nil || !bytes.Equal(old, snippet) { //nolint:gosec // user snippet path
		res.Changed = true
		if !opts.Dry {
			if wErr := writeFileAtomic(snippetPath, snippet, 0o600); wErr != nil {
				res.Error = wErr.Error()
			}
		}
	}
	res.Notes = append(res.Notes, "skill-only (import MCP snippet in OpenBot UI) -> "+snippetPath)
	return res
}

func computeClientHealth(c ClientStatus) string {
	if !c.Docked {
		if c.Health == "skill_only" {
			return "skill_only"
		}
		if c.Detected {
			return "ready"
		}
		return "not_detected"
	}
	for _, iss := range c.Issues {
		if strings.Contains(strings.ToLower(iss), "disabled in cursor") {
			return "disabled"
		}
	}
	if len(c.Issues) > 0 {
		return "needs_repair"
	}
	if c.LastSeenAt > 0 {
		return "verified"
	}
	return "configured"
}
