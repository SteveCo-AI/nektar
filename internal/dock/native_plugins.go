package dock

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strings"
)

var (
	reHermesManagedBlock = regexp.MustCompile(`(?ms)^([ \t]*)# BEGIN NEKTAR MEMORY\r?\n(.*?)^[ \t]*# END NEKTAR MEMORY[ \t]*\r?\n?`)
	reHermesMcpBlock     = regexp.MustCompile(`(?ms)^([ \t]*)# BEGIN NEKTAR MCP\r?\n(.*?)^[ \t]*# END NEKTAR MCP[ \t]*\r?\n?`)
	reHermesPrevProvider = regexp.MustCompile(`(?m)^[ \t]*# nektar-prev-provider:\s*(.+?)\s*$`)
	reHermesMcpKey       = regexp.MustCompile(`(?m)^mcp_servers:\s*(?:#.*)?$`)
	reHermesNektarMcpKey = regexp.MustCompile(`(?m)^[ \t]+nektar:\s*(?:#.*)?$`)
)

func isHermesProviderNektar(trimmed string) bool {
	if !strings.HasPrefix(trimmed, "provider:") {
		return false
	}
	val := strings.TrimSpace(strings.TrimPrefix(trimmed, "provider:"))
	val = strings.Trim(val, `"'`)
	return val == "nektar"
}

func stripInlineHermesNektarProvider(content string) string {
	lines := strings.Split(content, "\n")
	out := make([]string, 0, len(lines))
	inMemory := false
	for _, ln := range lines {
		trimmed := strings.TrimSpace(ln)
		if inMemory && len(ln) > 0 && ln[0] != ' ' && ln[0] != '\t' && !strings.HasPrefix(trimmed, "#") {
			inMemory = false
		}
		if !inMemory && (trimmed == "memory:" || strings.HasPrefix(trimmed, "memory: #")) {
			inMemory = true
			out = append(out, ln)
			continue
		}
		if inMemory && isHermesProviderNektar(trimmed) {
			continue
		}
		out = append(out, ln)
	}
	return strings.Join(out, "\n")
}

func isHermesMCPDocked(content string) bool {
	return reHermesMcpBlock.MatchString(content) || reHermesNektarMcpKey.MatchString(content)
}

func stripLegacyHermesMemoryBlock(content string) string {
	next := reHermesManagedBlock.ReplaceAllStringFunc(content, func(match string) string {
		sub := reHermesManagedBlock.FindStringSubmatch(match)
		if len(sub) < 3 {
			return ""
		}
		if prev := reHermesPrevProvider.FindStringSubmatch(sub[2]); len(prev) >= 2 && strings.TrimSpace(prev[1]) != "" {
			return sub[1] + "provider: " + strings.TrimSpace(prev[1]) + "\n"
		}
		return ""
	})
	return stripInlineHermesNektarProvider(next)
}

func wireHermesConfigYaml(cfgPath, liveURL, tok string, dry, uninstall bool) (bool, error) {
	raw, err := os.ReadFile(cfgPath)
	if err != nil && !os.IsNotExist(err) {
		return false, err
	}
	content := string(raw)
	if uninstall {
		return uninstallHermesConfigYaml(cfgPath, content, dry)
	}
	// Pure MCP + Skill: automatically strip any legacy Python memory.provider=nektar block
	// and always refresh our managed `# BEGIN NEKTAR MCP` block so Testnet <-> Mainnet port switches
	// and auth tokens update Hermes cleanly instead of pinning it to its first port forever!
	next := stripLegacyHermesMemoryBlock(content)
	if reHermesMcpBlock.MatchString(next) {
		next = reHermesMcpBlock.ReplaceAllString(next, "")
		next = strings.TrimRight(next, "\n") + "\n"
		if strings.TrimSpace(next) == "" {
			next = ""
		}
		next = buildHermesMcpContent(next, liveURL, tok)
	} else if !isHermesMCPDocked(next) {
		next = buildHermesMcpContent(next, liveURL, tok)
	}
	if next == content {
		return false, nil
	}
	if dry {
		return true, nil
	}
	// Save one-time backup of existing config before mutating.
	if len(raw) > 0 && !fileExists(cfgPath+".nektar.bak") {
		if err := os.WriteFile(cfgPath+".nektar.bak", raw, 0o600); err != nil {
			return false, fmt.Errorf("dock: write backup %s.nektar.bak: %w", cfgPath, err)
		}
	}
	return true, writeFileAtomic(cfgPath, []byte(next), 0o600)
}

func uninstallHermesConfigYaml(cfgPath, content string, dry bool) (bool, error) {
	if strings.TrimSpace(content) == "" {
		return false, nil
	}
	next := stripLegacyHermesMemoryBlock(content)
	next = reHermesMcpBlock.ReplaceAllString(next, "")
	if next == content {
		return false, nil
	}
	if dry {
		return true, nil
	}
	return true, writeFileAtomic(cfgPath, []byte(next), 0o600)
}

func buildHermesMcpContent(content, liveURL, tok string) string {
	mcpURL := strings.TrimRight(strings.TrimSpace(liveURL), "/")
	if mcpURL == "" {
		mcpURL = "http://127.0.0.1:18420"
	}
	if !strings.HasSuffix(mcpURL, "/mcp") {
		mcpURL += "/mcp"
	}
	authLines := ""
	if strings.TrimSpace(tok) != "" {
		authLines = "    headers:\n      Authorization: \"Bearer " + strings.TrimSpace(tok) + "\"\n"
	}
	if !reHermesMcpKey.MatchString(content) {
		block := "# BEGIN NEKTAR MCP\nmcp_servers:\n  nektar:\n    url: " + mcpURL + "\n    enabled: true\n" + authLines + "# END NEKTAR MCP\n"
		if strings.TrimSpace(content) == "" {
			return block
		}
		return strings.TrimRight(content, "\n") + "\n\n" + block
	}
	lines := strings.Split(content, "\n")
	out := make([]string, 0, len(lines)+8)
	inserted := false
	for _, ln := range lines {
		out = append(out, ln)
		trimmed := strings.TrimSpace(ln)
		if !inserted && (trimmed == "mcp_servers:" || strings.HasPrefix(trimmed, "mcp_servers: #")) {
			out = append(out,
				"  # BEGIN NEKTAR MCP",
				"  nektar:",
				"    url: "+mcpURL,
				"    enabled: true",
			)
			if strings.TrimSpace(tok) != "" {
				out = append(out,
					"    headers:",
					"      Authorization: \"Bearer "+strings.TrimSpace(tok)+"\"",
				)
			}
			out = append(out, "  # END NEKTAR MCP")
			inserted = true
		}
	}
	return strings.Join(out, "\n")
}

func dockHermes(hermesDir, liveURL, tok string, dry, uninstall bool) ApplyResult {
	// Pure MCP + Skill integration (zero Python plugin API coupling across Hermes upgrades).
	// Also cleans up any legacy Python plugin directories left by earlier Nektar builds.
	skillDst := filepath.Join(hermesDir, "skills", "nektar-memory", "SKILL.md")
	cfgPath := filepath.Join(hermesDir, "config.yaml")
	res := ApplyResult{
		Client: "hermes",
		Label:  "Hermes Agent",
		Level:  "L1",
		Files:  []string{cfgPath, skillDst},
	}
	for _, legacy := range []string{
		filepath.Join(hermesDir, "plugins", "nektar"),
		filepath.Join(hermesDir, "plugins", "hermes-memory-nektar"),
	} {
		if dirExists(legacy) {
			if !dry {
				_ = os.RemoveAll(legacy)
			}
			res.Changed = true
			res.Notes = append(res.Notes, "cleaned legacy plugin -> "+legacy)
		}
	}
	if cChanged, cErr := wireHermesConfigYaml(cfgPath, liveURL, tok, dry, uninstall); cErr != nil {
		res.Error = cErr.Error()
		res.Notes = append(res.Notes, "config.yaml error: "+cErr.Error())
		return res
	} else if cChanged {
		res.Changed = true
		if uninstall {
			res.Notes = append(res.Notes, "removed mcp_servers.nektar from "+cfgPath)
		} else {
			res.Notes = append(res.Notes, "mcp_servers.nektar -> "+cfgPath)
		}
	} else if !uninstall {
		res.Notes = append(res.Notes, cfgPath)
	}
	if sChanged, sErr := installEmbeddedSkill(skillDst, dry, uninstall); sErr == nil && sChanged {
		res.Changed = true
		res.Notes = append(res.Notes, "skill -> "+skillDst)
	}
	return res
}

func isOpenClawDocked(cfgPath string) bool {
	raw, err := os.ReadFile(cfgPath)
	if err != nil || len(bytes.TrimSpace(raw)) == 0 {
		return false
	}
	var root map[string]any
	if err := json.Unmarshal(raw, &root); err != nil {
		return false
	}
	plugins, _ := root["plugins"].(map[string]any)
	if plugins == nil {
		return false
	}
	slots, _ := plugins["slots"].(map[string]any)
	if slots != nil && slots["memory"] == "nektar-memory" {
		return true
	}
	entries, _ := plugins["entries"].(map[string]any)
	if entries != nil {
		_, ok := entries["nektar-memory"]
		return ok
	}
	return false
}

func isLoopbackURL(raw string) bool {
	s := strings.TrimSpace(raw)
	if s == "" {
		return true
	}
	u, err := url.Parse(s)
	if err != nil {
		return false
	}
	h := strings.ToLower(strings.TrimSpace(u.Hostname()))
	return h == "" || h == "127.0.0.1" || h == "localhost" || h == "::1"
}

func wireOpenClawConfig(cfgPath, pluginDir, liveURL string, dry, uninstall bool) (bool, error) {
	root := make(map[string]any)
	raw, err := os.ReadFile(cfgPath)
	if err == nil && len(bytes.TrimSpace(raw)) > 0 {
		if jErr := json.Unmarshal(raw, &root); jErr != nil {
			return false, fmt.Errorf("parse openclaw.json: %w", jErr)
		}
	} else if uninstall {
		return false, nil
	}

	plugins, _ := root["plugins"].(map[string]any)
	if plugins == nil {
		if uninstall {
			return false, nil
		}
		plugins = make(map[string]any)
	}

	if uninstall {
		uninstallOpenClawPlugins(plugins, pluginDir)
	} else {
		installOpenClawPlugins(plugins, pluginDir, liveURL)
	}
	root["plugins"] = plugins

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

func uninstallOpenClawPlugins(plugins map[string]any, pluginDir string) {
	if slots, _ := plugins["slots"].(map[string]any); slots != nil && slots["memory"] == "nektar-memory" {
		delete(slots, "memory")
		setOrDeleteMapKey(plugins, "slots", slots)
	}
	if entries, _ := plugins["entries"].(map[string]any); entries != nil {
		delete(entries, "nektar-memory")
		setOrDeleteMapKey(plugins, "entries", entries)
	}
	if allow, ok := plugins["allow"].([]any); ok {
		filtered := filterAnySlice(allow, func(s string) bool { return s != "nektar-memory" })
		setOrDeleteSliceKey(plugins, "allow", filtered)
	}
	if loadObj, _ := plugins["load"].(map[string]any); loadObj != nil {
		if paths, ok := loadObj["paths"].([]any); ok {
			filtered := filterAnySlice(paths, func(s string) bool {
				return !strings.EqualFold(filepath.Clean(s), filepath.Clean(pluginDir))
			})
			setOrDeleteSliceKey(loadObj, "paths", filtered)
			setOrDeleteMapKey(plugins, "load", loadObj)
		}
	}
}

func installOpenClawPlugins(plugins map[string]any, pluginDir, liveURL string) {
	slots, _ := plugins["slots"].(map[string]any)
	if slots == nil {
		slots = make(map[string]any)
	}
	slots["memory"] = "nektar-memory"
	plugins["slots"] = slots

	allow, _ := plugins["allow"].([]any)
	plugins["allow"] = appendUniqueString(allow, "nektar-memory", func(a, b string) bool { return a == b })

	loadObj, _ := plugins["load"].(map[string]any)
	if loadObj == nil {
		loadObj = make(map[string]any)
	}
	paths, _ := loadObj["paths"].([]any)
	loadObj["paths"] = appendUniqueString(paths, pluginDir, func(a, b string) bool {
		return strings.EqualFold(filepath.Clean(a), filepath.Clean(b))
	})
	plugins["load"] = loadObj

	entries, _ := plugins["entries"].(map[string]any)
	if entries == nil {
		entries = make(map[string]any)
	}
	pluginCfg := map[string]any{
		"autoRecall":     true,
		"verifyReceipts": true,
	}
	// Omit static loopback URL so OpenClaw dynamically discovers active-daemon.json + authToken
	// across daemon restarts, port changes, and token rotations. Only pin remote non-loopback URLs.
	if !isLoopbackURL(liveURL) {
		pluginCfg["url"] = liveURL
	}
	entries["nektar-memory"] = map[string]any{
		"enabled": true,
		"config":  pluginCfg,
		"hooks": map[string]any{
			"allowPromptInjection":    true,
			"allowConversationAccess": true,
		},
	}
	plugins["entries"] = entries
}

func setOrDeleteMapKey(parent map[string]any, key string, m map[string]any) {
	if len(m) > 0 {
		parent[key] = m
	} else {
		delete(parent, key)
	}
}

func setOrDeleteSliceKey(parent map[string]any, key string, s []any) {
	if len(s) > 0 {
		parent[key] = s
	} else {
		delete(parent, key)
	}
}

func filterAnySlice(items []any, keep func(string) bool) []any {
	var filtered []any
	for _, v := range items {
		if s, _ := v.(string); keep(s) {
			filtered = append(filtered, v)
		}
	}
	return filtered
}

func appendUniqueString(items []any, target string, eq func(string, string) bool) []any {
	for _, v := range items {
		if s, _ := v.(string); eq(s, target) {
			return items
		}
	}
	return append(items, target)
}

func dockOpenClaw(ocDir, liveURL string, dry, uninstall bool) ApplyResult {
	plugDir := filepath.Join(ocDir, "plugins", "nektar")
	cfgPath := filepath.Join(ocDir, "openclaw.json")
	res := ApplyResult{
		Client: "openclaw",
		Label:  "OpenClaw",
		Level:  "L3",
		Files:  []string{plugDir, cfgPath},
	}
	changed, count, err := installEmbeddedBundle("openclaw", plugDir, dry, uninstall)
	if err != nil {
		res.Error = err.Error()
		res.Notes = append(res.Notes, "plugin error: "+err.Error())
		return res
	}
	if changed {
		res.Changed = true
		if uninstall {
			res.Notes = append(res.Notes, "removed "+plugDir)
		} else {
			res.Notes = append(res.Notes, fmt.Sprintf("plugin (%d files) -> %s", count, plugDir))
		}
	} else if !uninstall {
		res.Notes = append(res.Notes, plugDir)
	}
	if cChanged, cErr := wireOpenClawConfig(cfgPath, plugDir, liveURL, dry, uninstall); cErr != nil {
		res.Error = cErr.Error()
		res.Notes = append(res.Notes, "openclaw.json error: "+cErr.Error())
	} else if cChanged {
		res.Changed = true
		res.Notes = append(res.Notes, "memory slot -> "+cfgPath)
	}
	return res
}

func dockOpenAI(home, exePath, liveURL, tok string, dry, uninstall bool) ApplyResult {
	envPath := filepath.Join(home, ".nektar", "openai.env")
	mcpCfgPath := filepath.Join(home, ".nektar", "openai-mcp.json")
	res := ApplyResult{
		Client: "openai",
		Label:  "OpenAI SDK / Responses",
		Level:  "L1",
		Files:  []string{envPath, mcpCfgPath},
	}
	if uninstall {
		return uninstallOpenAI(&res, []string{envPath, mcpCfgPath}, envPath, dry)
	}

	envBytes, mcpBytes := buildOpenAIDockFiles(exePath, liveURL, tok)
	oldEnv, errEnv := os.ReadFile(envPath)
	oldMCP, errMCP := os.ReadFile(mcpCfgPath)
	envChanged := errEnv != nil || !bytes.Equal(oldEnv, envBytes)
	mcpChanged := errMCP != nil || !bytes.Equal(oldMCP, mcpBytes)
	res.Changed = envChanged || mcpChanged
	if err := writeChangedFile(envPath, envBytes, envChanged && !dry); err != nil {
		res.Error = err.Error()
		return res
	}
	if err := writeChangedFile(mcpCfgPath, mcpBytes, mcpChanged && !dry); err != nil {
		res.Error = err.Error()
		return res
	}
	res.Notes = append(res.Notes, "proxy env -> "+envPath, "MCP/SDK config -> "+mcpCfgPath)
	return res
}

func uninstallOpenAI(res *ApplyResult, paths []string, envPath string, dry bool) ApplyResult {
	removedAny := false
	for _, p := range paths {
		if !fileExists(p) {
			continue
		}
		removedAny = true
		if !dry {
			if err := os.Remove(p); err != nil {
				res.Error = err.Error()
				return *res
			}
		}
	}
	res.Changed = removedAny
	if removedAny {
		res.Notes = append(res.Notes, "removed "+envPath)
	}
	return *res
}

func buildOpenAIDockFiles(exePath, liveURL, tok string) ([]byte, []byte) {
	proxyURL := strings.TrimRight(liveURL, "/") + "/v1/proxy/openai/v1"
	mcpURL := strings.TrimRight(liveURL, "/") + "/mcp"
	envBody := fmt.Sprintf("# Source in bash/zsh (`source ~/.nektar/openai.env`) or load via dotenv in Python/TS OpenAI SDKs\nOPENAI_BASE_URL=%q\nNEKTAR_MCP_URL=%q\n", proxyURL, mcpURL)
	mcpDoc := map[string]any{
		"mcpServers": map[string]any{
			"nektar": map[string]any{
				"command": exePath,
				"args":    []string{"mcp"},
			},
		},
		"openaiAgentsSDK": map[string]any{
			"stdio": map[string]any{
				"command": exePath,
				"args":    []string{"mcp"},
			},
			"streamableHttp": map[string]any{
				"url": mcpURL,
			},
			"l0ProxyBaseUrl": proxyURL,
		},
	}
	if tok != "" {
		envBody += fmt.Sprintf("NEKTAR_API_TOKEN=%q\n", tok)
		if sh, ok := mcpDoc["openaiAgentsSDK"].(map[string]any)["streamableHttp"].(map[string]any); ok {
			sh["headers"] = map[string]string{"Authorization": "Bearer " + tok}
		}
	}
	mcpBytes, _ := json.MarshalIndent(mcpDoc, "", "  ")
	mcpBytes = append(mcpBytes, '\n')
	return []byte(envBody), mcpBytes
}

func writeChangedFile(dst string, data []byte, shouldWrite bool) error {
	if !shouldWrite {
		return nil
	}
	return writeFileAtomic(dst, data, 0o600)
}
