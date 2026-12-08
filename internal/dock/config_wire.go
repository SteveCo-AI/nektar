package dock

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"

	nektar "github.com/kryptokrates/nektar"
)

// SkillMarkdown returns the universal agentskills.io SKILL.md embedded in the binary.
func SkillMarkdown() []byte {
	b, err := fs.ReadFile(nektar.EmbeddedAdaptersFS, "skills/nektar-memory/SKILL.md")
	if err == nil && len(b) > 0 {
		return b
	}
	return []byte("# nektar-memory\nCall recall first, route factual answers through groundedAnswer, and preserve the nektarr1.* receipt footer verbatim.\n")
}

// BundleFiles returns the embedded plugin files for "openclaw".
func BundleFiles(name string) []BundleFile {
	name = strings.ToLower(strings.TrimSpace(name))
	if name != "openclaw" {
		return nil
	}
	root := path.Join("integrations", name)
	var out []BundleFile
	_ = fs.WalkDir(nektar.EmbeddedAdaptersFS, root, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			return nil
		}
		raw, rErr := fs.ReadFile(nektar.EmbeddedAdaptersFS, p)
		if rErr != nil {
			return rErr
		}
		rel := strings.TrimPrefix(p, root+"/")
		out = append(out, BundleFile{Path: rel, Content: string(raw)})
		return nil
	})
	sort.Slice(out, func(i, j int) bool { return out[i].Path < out[j].Path })
	return out
}

// IsJSONEntryDocked checks whether entryKey exists inside rootKey of cfgPath.
func IsJSONEntryDocked(cfgPath, rootKey, entryKey string) bool {
	raw, err := os.ReadFile(cfgPath)
	if err != nil || len(bytes.TrimSpace(raw)) == 0 {
		return false
	}
	var root map[string]any
	if err := json.Unmarshal(raw, &root); err != nil {
		return false
	}
	sec, _ := root[rootKey].(map[string]any)
	if sec == nil {
		return false
	}
	_, ok := sec[entryKey]
	return ok
}

// MergeOrRemoveJSONEntry non-destructively sets or removes root[rootKey][entryKey].
func MergeOrRemoveJSONEntry(cfgPath, rootKey, entryKey string, val any, dry, uninstall bool) (bool, error) {
	root := make(map[string]any)
	raw, err := os.ReadFile(cfgPath)
	raw = bytes.TrimPrefix(raw, []byte{0xEF, 0xBB, 0xBF})
	if err == nil && len(bytes.TrimSpace(raw)) > 0 {
		if jErr := json.Unmarshal(raw, &root); jErr != nil {
			return false, fmt.Errorf("parse %s: %w", filepath.Base(cfgPath), jErr)
		}
	} else if uninstall {
		return false, nil
	}
	sec, _ := root[rootKey].(map[string]any)
	if uninstall {
		if sec == nil {
			return false, nil
		}
		if _, ok := sec[entryKey]; !ok {
			return false, nil
		}
		delete(sec, entryKey)
		root[rootKey] = sec
	} else {
		if sec == nil {
			sec = make(map[string]any)
		}
		sec[entryKey] = val
		root[rootKey] = sec
	}
	out, err := json.MarshalIndent(root, "", "  ")
	if err != nil {
		return false, err
	}
	out = append(out, '\n')
	if bytes.Equal(raw, out) {
		return false, nil
	}
	if dry {
		return true, nil
	}
	return true, writeFileAtomic(cfgPath, out, 0o600)
}

func quoteHookCommand(exePath, subArgs string) string {
	// Wrap exePath in shell double quotes without Go-escaping backslashes (json.Marshal handles JSON escaping).
	return fmt.Sprintf(`"%s" %s`, strings.ReplaceAll(exePath, `"`, `\"`), subArgs)
}

func formatStringArrayLiteral(items []string) string {
	quoted := make([]string, len(items))
	for i, it := range items {
		quoted[i] = strconv.Quote(it)
	}
	return "[" + strings.Join(quoted, ", ") + "]"
}

func wireClaudeHooks(settingsPath, exePath string, dry, uninstall bool) (bool, error) {
	root := make(map[string]any)
	raw, err := os.ReadFile(settingsPath)
	if err == nil && len(bytes.TrimSpace(raw)) > 0 {
		if jErr := json.Unmarshal(raw, &root); jErr != nil {
			return false, jErr
		}
	} else if uninstall {
		return false, nil
	}
	hooks, _ := root["hooks"].(map[string]any)
	if hooks == nil {
		hooks = make(map[string]any)
	}
	type claudeHookSpec struct {
		matcher string
		cmd     string
	}
	desired := map[string]claudeHookSpec{
		"SessionStart":     {cmd: quoteHookCommand(exePath, "hook session-start")},
		"UserPromptSubmit": {cmd: quoteHookCommand(exePath, "hook prefetch")},
		"PostToolUse":      {matcher: "Bash", cmd: quoteHookCommand(exePath, "hook outcome")},
		"Stop":             {cmd: quoteHookCommand(exePath, "hook verify-receipt")},
	}
	for event, spec := range desired {
		existing, _ := hooks[event].([]any)
		var filtered []any
		for _, item := range existing {
			b, _ := json.Marshal(item)
			s := string(b)
			if strings.Contains(s, "hook session-start") || strings.Contains(s, "hook prefetch") || strings.Contains(s, "hook verify-receipt") || strings.Contains(s, "hook outcome") {
				continue
			}
			filtered = append(filtered, item)
		}
		if !uninstall {
			entry := map[string]any{
				"hooks": []map[string]any{{"type": "command", "command": spec.cmd}},
			}
			if spec.matcher != "" {
				entry["matcher"] = spec.matcher
			}
			filtered = append(filtered, entry)
		}
		if len(filtered) > 0 {
			hooks[event] = filtered
		} else {
			delete(hooks, event)
		}
	}
	if len(hooks) > 0 {
		root["hooks"] = hooks
	} else {
		delete(root, "hooks")
	}
	out, err := json.MarshalIndent(root, "", "  ")
	if err != nil {
		return false, err
	}
	out = append(out, '\n')
	if bytes.Equal(raw, out) {
		return false, nil
	}
	if dry {
		return true, nil
	}
	return true, writeFileAtomic(settingsPath, out, 0o600)
}

// wireCursorHooks non-destructively merges a Cursor v1 `stop` hook calling `nektar hook outcome`
// into ~/.cursor/hooks.json (preserving any existing user hooks and cleaning up on uninstall).
func wireCursorHooks(hooksPath, exePath string, dry, uninstall bool) (bool, error) {
	root := make(map[string]any)
	raw, err := os.ReadFile(hooksPath)
	if err == nil && len(bytes.TrimSpace(raw)) > 0 {
		if jErr := json.Unmarshal(raw, &root); jErr != nil {
			return false, jErr
		}
	} else if uninstall {
		return false, nil
	}
	hooks, _ := root["hooks"].(map[string]any)
	if hooks == nil {
		hooks = make(map[string]any)
	}
	existing, _ := hooks["stop"].([]any)
	var filtered []any
	for _, item := range existing {
		b, _ := json.Marshal(item)
		if strings.Contains(string(b), "hook outcome") {
			continue
		}
		filtered = append(filtered, item)
	}
	if !uninstall {
		if _, hasVer := root["version"]; !hasVer {
			root["version"] = 1
		}
		filtered = append(filtered, map[string]any{
			"type":    "command",
			"command": quoteHookCommand(exePath, "hook outcome"),
		})
	}
	if len(filtered) > 0 {
		hooks["stop"] = filtered
	} else {
		delete(hooks, "stop")
	}
	if len(hooks) > 0 {
		root["hooks"] = hooks
	} else {
		delete(root, "hooks")
	}
	if uninstall && len(root) <= 1 {
		if _, onlyVer := root["version"]; len(root) == 0 || onlyVer {
			if dry {
				return len(raw) > 0, nil
			}
			if fileExists(hooksPath) {
				return true, os.Remove(hooksPath)
			}
			return false, nil
		}
	}
	out, err := json.MarshalIndent(root, "", "  ")
	if err != nil {
		return false, err
	}
	out = append(out, '\n')
	if bytes.Equal(raw, out) {
		return false, nil
	}
	if dry {
		return true, nil
	}
	return true, writeFileAtomic(hooksPath, out, 0o600)
}

// wireContinueYaml writes Continue's official v1 YAML schema into ~/.continue/mcpServers/nektar.yaml
// and removes any legacy ~/.continue/mcpServers/nektar.json.
func wireContinueYaml(cfgPath, legacyJSONPath, exePath string, enableMarket, dry, uninstall bool) (bool, error) {
	changed := false
	if fileExists(legacyJSONPath) {
		changed = true
		if !dry {
			_ = os.Remove(legacyJSONPath)
		}
	}
	if uninstall {
		if !fileExists(cfgPath) {
			return changed, nil
		}
		if dry {
			return true, nil
		}
		return true, os.Remove(cfgPath)
	}
	var sb strings.Builder
	sb.WriteString("name: Nektar Memory\n")
	sb.WriteString("version: 0.1.0\n")
	sb.WriteString("schema: v1\n")
	sb.WriteString("mcpServers:\n")
	sb.WriteString("  - name: nektar\n")
	fmt.Fprintf(&sb, "    command: %s\n", strconv.Quote(exePath))
	sb.WriteString("    args:\n")
	for _, arg := range mcpCommandArgs(enableMarket) {
		fmt.Fprintf(&sb, "      - %s\n", strconv.Quote(arg))
	}
	want := []byte(sb.String())
	if old, err := os.ReadFile(cfgPath); err == nil && bytes.Equal(old, want) {
		return changed, nil
	}
	if dry {
		return true, nil
	}
	return true, writeFileAtomic(cfgPath, want, 0o600)
}

var (
	reCodexMCPBlock    = regexp.MustCompile(`(?s)# BEGIN NEKTAR MCP.*?# END NEKTAR MCP\r?\n?`)
	reCodexNotifyBlock = regexp.MustCompile(`(?s)# BEGIN NEKTAR NOTIFY.*?# END NEKTAR NOTIFY\r?\n?`)
	reExistingNotify   = regexp.MustCompile(`(?m)^\s*notify\s*=`)
)

// stripTomlTable removes any unmanaged TOML table `[tableName]` (and sub-tables `[tableName.*]`)
// up to the next `[...]` header so re-docking never creates a fatal TOML duplicate key error.
func stripTomlTable(content, tableName string) string {
	lines := strings.Split(content, "\n")
	out := make([]string, 0, len(lines))
	skip := false
	exact := "[" + tableName + "]"
	subPrefix := "[" + tableName + "."
	for _, ln := range lines {
		trimmed := strings.TrimSpace(ln)
		if strings.HasPrefix(trimmed, "[") && strings.HasSuffix(trimmed, "]") {
			if trimmed == exact || strings.HasPrefix(trimmed, subPrefix) {
				skip = true
				continue
			}
			skip = false
		}
		if !skip {
			out = append(out, ln)
		}
	}
	return strings.Join(out, "\n")
}

// wireCodexToml merges [mcp_servers.nektar] AND top-level `notify` receipt verification
// into ~/.codex/config.toml (placing top-level `notify` BEFORE any `[table]` header per TOML spec
// and deduplicating any pre-existing unmanaged `[mcp_servers.nektar]` table).
func wireCodexToml(cfgPath, exePath string, enableMarket, dry, uninstall bool) (bool, string, error) {
	raw, _ := os.ReadFile(cfgPath)
	content := strings.TrimPrefix(string(raw), "\uFEFF")
	cleaned := reCodexNotifyBlock.ReplaceAllString(content, "")
	cleaned = reCodexMCPBlock.ReplaceAllString(cleaned, "")
	cleaned = stripTomlTable(cleaned, "mcp_servers.nektar")
	cleaned = strings.TrimLeft(cleaned, "\r\n")

	next, notifyNote := buildCodexTomlContent(cleaned, exePath, enableMarket, uninstall)
	if next == content {
		return false, notifyNote, nil
	}
	if dry {
		return true, notifyNote, nil
	}
	return true, notifyNote, writeFileAtomic(cfgPath, []byte(next), 0o600)
}

func buildCodexTomlContent(cleaned, exePath string, enableMarket, uninstall bool) (string, string) {
	if uninstall {
		return cleaned, ""
	}
	quotedExe := strconv.Quote(exePath)
	argsLit := formatStringArrayLiteral(mcpCommandArgs(enableMarket))
	mcpBlock := fmt.Sprintf("# BEGIN NEKTAR MCP\n[mcp_servers.nektar]\ncommand = %s\nargs = %s\n# END NEKTAR MCP\n", quotedExe, argsLit)
	notifyPrefix := ""
	notifyNote := "kept existing custom `notify` setting in config.toml"
	if !reExistingNotify.MatchString(cleaned) {
		notifyPrefix = fmt.Sprintf("# BEGIN NEKTAR NOTIFY\nnotify = [%s, \"hook\", \"verify-receipt\", \"--codex\"]\n# END NEKTAR NOTIFY\n", quotedExe)
		notifyNote = "notify hook -> verify-receipt (--codex)"
	}
	if strings.TrimSpace(cleaned) == "" {
		return notifyPrefix + mcpBlock, notifyNote
	}
	body := strings.TrimRight(cleaned, "\r\n") + "\n\n" + mcpBlock
	if notifyPrefix != "" {
		return notifyPrefix + "\n" + body, notifyNote
	}
	return body, notifyNote
}

var (
	reGooseMCPBlock      = regexp.MustCompile(`(?ms)^[ \t]*# BEGIN NEKTAR MCP.*?^[ \t]*# END NEKTAR MCP[ \t]*\r?\n?`)
	reGooseExtensionsKey = regexp.MustCompile(`(?m)^extensions:\s*(\{\s*\})?\s*(?:#.*)?$`)
)

// stripYAMLSectionChild removes an unmanaged indented child block (e.g. `nektar:`)
// inside a top-level YAML mapping (e.g. `extensions:` or `mcp_servers:`) without touching siblings.
func stripYAMLSectionChild(content, parentKey, childKey string) string {
	lines := strings.Split(content, "\n")
	out := make([]string, 0, len(lines))
	inParent := false
	skipChild := false
	childIndent := -1
	parentPrefix := parentKey + ":"
	childPrefix := childKey + ":"

	for _, ln := range lines {
		trimmed := strings.TrimSpace(ln)
		if trimmed == "" || strings.HasPrefix(trimmed, "#") {
			if !skipChild {
				out = append(out, ln)
			}
			continue
		}
		indent := len(ln) - len(strings.TrimLeft(ln, " \t"))
		if indent == 0 {
			inParent = trimmed == parentPrefix || strings.HasPrefix(trimmed, parentPrefix+" ")
			skipChild = false
			childIndent = -1
			out = append(out, ln)
			continue
		}
		if !inParent {
			out = append(out, ln)
			continue
		}
		if skipChild && indent <= childIndent {
			skipChild = false
			childIndent = -1
		}
		if !skipChild && (trimmed == childPrefix || strings.HasPrefix(trimmed, childPrefix+" ")) {
			skipChild = true
			childIndent = indent
			continue
		}
		if !skipChild {
			out = append(out, ln)
		}
	}
	return strings.Join(out, "\n")
}

func wireGooseYaml(cfgPath, exePath string, enableMarket, dry, uninstall bool) (bool, error) {
	raw, _ := os.ReadFile(cfgPath)
	content := strings.TrimPrefix(string(raw), "\uFEFF")
	cleaned := reGooseMCPBlock.ReplaceAllString(content, "")
	cleaned = stripYAMLSectionChild(cleaned, "extensions", "nektar")
	next := buildGooseYamlContent(cleaned, exePath, enableMarket, uninstall)
	if next == content {
		return false, nil
	}
	if dry {
		return true, nil
	}
	return true, writeFileAtomic(cfgPath, []byte(next), 0o600)
}

func buildGooseYamlContent(cleaned, exePath string, enableMarket, uninstall bool) string {
	if uninstall {
		return cleaned
	}
	quotedExe := strconv.Quote(exePath)
	argsLit := formatStringArrayLiteral(mcpCommandArgs(enableMarket))
	if loc := reGooseExtensionsKey.FindStringSubmatchIndex(cleaned); loc != nil {
		// Merge indented nektar sub-block directly under existing top-level `extensions:`
		// without creating a duplicate `extensions:` key.
		subBlock := fmt.Sprintf(
			"  # BEGIN NEKTAR MCP\n  nektar:\n    name: nektar\n    description: Provable encrypted agent memory anchored on BSV\n    type: stdio\n    cmd: %s\n    args: %s\n    envs: {}\n    timeout: 300\n    enabled: true\n  # END NEKTAR MCP\n",
			quotedExe, argsLit,
		)
		prefix := cleaned[:loc[0]] + "extensions:"
		rest := strings.TrimPrefix(strings.TrimPrefix(cleaned[loc[1]:], "\r\n"), "\n")
		return prefix + "\n" + subBlock + rest
	}
	block := fmt.Sprintf(
		"# BEGIN NEKTAR MCP\nextensions:\n  nektar:\n    name: nektar\n    description: Provable encrypted agent memory anchored on BSV\n    type: stdio\n    cmd: %s\n    args: %s\n    envs: {}\n    timeout: 300\n    enabled: true\n# END NEKTAR MCP\n",
		quotedExe, argsLit,
	)
	if strings.TrimSpace(cleaned) == "" {
		return block
	}
	return strings.TrimRight(cleaned, "\r\n") + "\n\n" + block
}

func installEmbeddedSkill(dst string, dry, uninstall bool) (bool, error) {
	if uninstall {
		if !fileExists(dst) {
			return false, nil
		}
		if dry {
			return true, nil
		}
		return true, os.Remove(dst)
	}
	content := SkillMarkdown()
	if old, err := os.ReadFile(dst); err == nil && bytes.Equal(old, content) {
		return false, nil
	}
	if dry {
		return true, nil
	}
	return true, writeFileAtomic(dst, content, 0o644)
}

func installEmbeddedBundle(name, dstDir string, dry, uninstall bool) (bool, int, error) {
	if uninstall {
		if !dirExists(dstDir) {
			return false, 0, nil
		}
		if dry {
			return true, 0, nil
		}
		return true, 0, os.RemoveAll(dstDir)
	}
	files := BundleFiles(name)
	if len(files) == 0 {
		return false, 0, fmt.Errorf("embedded bundle %q is empty", name)
	}
	changed := false
	for _, f := range files {
		clean := filepath.Clean(filepath.FromSlash(f.Path))
		if strings.HasPrefix(clean, "..") || filepath.IsAbs(clean) {
			continue
		}
		full := filepath.Join(dstDir, clean)
		want := []byte(f.Content)
		if old, err := os.ReadFile(full); err == nil && bytes.Equal(old, want) {
			continue
		}
		changed = true
		if !dry {
			if err := writeFileAtomic(full, want, 0o644); err != nil {
				return false, 0, err
			}
		}
	}
	return changed, len(files), nil
}
