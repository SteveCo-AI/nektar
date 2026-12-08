package dock

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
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

type hermesWireSpec struct {
	exePath      string
	liveURL      string
	tok          string
	enableMarket bool
	dry          bool
	uninstall    bool
}

func wireHermesConfigYaml(cfgPath string, spec hermesWireSpec) (bool, error) {
	raw, err := os.ReadFile(cfgPath)
	if err != nil && !os.IsNotExist(err) {
		return false, err
	}
	content := strings.TrimPrefix(string(raw), "\uFEFF")
	if spec.uninstall {
		return uninstallHermesConfigYaml(cfgPath, content, spec.dry)
	}
	// Pure MCP + Skill: automatically strip any legacy Python memory.provider=nektar block
	// and replace any prior managed or unmanaged mcp_servers.nektar entry so Hermes stays
	// aligned across restarts, token rotations, and Testnet <-> Mainnet switches.
	next := stripLegacyHermesMemoryBlock(content)
	next = reHermesMcpBlock.ReplaceAllString(next, "")
	next = stripYAMLSectionChild(next, "mcp_servers", "nektar")
	if strings.TrimSpace(next) == "" {
		next = ""
	}
	next = buildHermesMcpContent(next, spec)
	if next == content {
		return false, nil
	}
	if spec.dry {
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
	next = stripYAMLSectionChild(next, "mcp_servers", "nektar")
	if next == content {
		return false, nil
	}
	if dry {
		return true, nil
	}
	return true, writeFileAtomic(cfgPath, []byte(next), 0o600)
}

func hermesNektarEntryLines(spec hermesWireSpec) []string {
	// Use Hermes native stdio transport for local daemons so `nektar mcp` dynamically discovers
	// active-daemon.json + rotating authToken across restarts and Testnet <-> Mainnet switches.
	// Only emit static Streamable HTTP `url:` when explicitly targeting a remote non-loopback host.
	if isLoopbackURL(spec.liveURL) && strings.TrimSpace(spec.exePath) != "" {
		return []string{
			"  # BEGIN NEKTAR MCP",
			"  nektar:",
			"    command: " + strconv.Quote(spec.exePath),
			"    args: " + formatStringArrayLiteral(mcpCommandArgs(spec.enableMarket)),
			"    enabled: true",
			"  # END NEKTAR MCP",
		}
	}
	mcpURL := strings.TrimRight(strings.TrimSpace(spec.liveURL), "/")
	if mcpURL == "" {
		mcpURL = "http://127.0.0.1:18430"
	}
	if !strings.HasSuffix(mcpURL, "/mcp") {
		mcpURL += "/mcp"
	}
	lines := []string{
		"  # BEGIN NEKTAR MCP",
		"  nektar:",
		"    url: " + mcpURL,
		"    enabled: true",
	}
	if tok := strings.TrimSpace(spec.tok); tok != "" {
		lines = append(lines,
			"    headers:",
			"      Authorization: \"Bearer "+tok+"\"",
		)
	}
	lines = append(lines, "  # END NEKTAR MCP")
	return lines
}

func buildHermesMcpContent(content string, spec hermesWireSpec) string {
	entryLines := hermesNektarEntryLines(spec)
	if !reHermesMcpKey.MatchString(content) {
		var sb strings.Builder
		sb.WriteString("# BEGIN NEKTAR MCP\nmcp_servers:\n")
		for _, ln := range entryLines {
			if strings.Contains(ln, "# BEGIN NEKTAR MCP") || strings.Contains(ln, "# END NEKTAR MCP") {
				continue
			}
			sb.WriteString(ln)
			sb.WriteByte('\n')
		}
		sb.WriteString("# END NEKTAR MCP\n")
		block := sb.String()
		if strings.TrimSpace(content) == "" {
			return block
		}
		return strings.TrimRight(content, "\r\n") + "\n\n" + block
	}
	lines := strings.Split(content, "\n")
	out := make([]string, 0, len(lines)+len(entryLines))
	inserted := false
	for _, ln := range lines {
		out = append(out, ln)
		trimmed := strings.TrimSpace(ln)
		if !inserted && (trimmed == "mcp_servers:" || strings.HasPrefix(trimmed, "mcp_servers: #")) {
			out = append(out, entryLines...)
			inserted = true
		}
	}
	return strings.Join(out, "\n")
}

func dockHermes(hermesDir, exePath, liveURL string, opts Options) ApplyResult {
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
			if !opts.Dry {
				_ = os.RemoveAll(legacy)
			}
			res.Changed = true
			res.Notes = append(res.Notes, "cleaned legacy plugin -> "+legacy)
		}
	}
	spec := hermesWireSpec{
		exePath:      exePath,
		liveURL:      liveURL,
		tok:          opts.Token,
		enableMarket: opts.EnableMarket,
		dry:          opts.Dry,
		uninstall:    opts.Uninstall,
	}
	if cChanged, cErr := wireHermesConfigYaml(cfgPath, spec); cErr != nil {
		res.Error = cErr.Error()
		res.Notes = append(res.Notes, "config.yaml error: "+cErr.Error())
		return res
	} else if cChanged {
		res.Changed = true
		if opts.Uninstall {
			res.Notes = append(res.Notes, "removed mcp_servers.nektar from "+cfgPath)
		} else {
			res.Notes = append(res.Notes, "mcp_servers.nektar -> "+cfgPath)
		}
	} else if !opts.Uninstall {
		res.Notes = append(res.Notes, cfgPath)
	}
	if sChanged, sErr := installEmbeddedSkill(skillDst, opts.Dry, opts.Uninstall); sErr == nil && sChanged {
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

func dockOpenAI(home, exePath, liveURL string, opts Options) ApplyResult {
	envPath := filepath.Join(home, ".nektar", "openai.env")
	mcpCfgPath := filepath.Join(home, ".nektar", "openai-mcp.json")
	res := ApplyResult{
		Client: "openai",
		Label:  "OpenAI SDK / Responses",
		Level:  "L1",
		Files:  []string{envPath, mcpCfgPath},
	}
	if opts.Uninstall {
		return uninstallOpenAI(&res, []string{envPath, mcpCfgPath}, envPath, opts.Dry)
	}

	envBytes, mcpBytes := buildOpenAIDockFiles(exePath, liveURL, opts.Token, opts.EnableMarket)
	oldEnv, errEnv := os.ReadFile(envPath)
	oldMCP, errMCP := os.ReadFile(mcpCfgPath)
	envChanged := errEnv != nil || !bytes.Equal(oldEnv, envBytes)
	mcpChanged := errMCP != nil || !bytes.Equal(oldMCP, mcpBytes)
	res.Changed = envChanged || mcpChanged
	if err := writeChangedFile(envPath, envBytes, envChanged && !opts.Dry); err != nil {
		res.Error = err.Error()
		return res
	}
	if err := writeChangedFile(mcpCfgPath, mcpBytes, mcpChanged && !opts.Dry); err != nil {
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

func buildOpenAIDockFiles(exePath, liveURL, tok string, enableMarket bool) ([]byte, []byte) {
	proxyURL := strings.TrimRight(liveURL, "/") + "/v1/proxy/openai/v1"
	mcpURL := strings.TrimRight(liveURL, "/") + "/mcp"
	mcpArgs := mcpCommandArgs(enableMarket)
	envBody := fmt.Sprintf("# Source in bash/zsh (`source ~/.nektar/openai.env`) or load via dotenv in Python/TS OpenAI SDKs\nOPENAI_BASE_URL=%q\nNEKTAR_MCP_URL=%q\n", proxyURL, mcpURL)
	mcpDoc := map[string]any{
		"mcpServers": map[string]any{
			"nektar": map[string]any{
				"command": exePath,
				"args":    mcpArgs,
			},
		},
		"openaiAgentsSDK": map[string]any{
			"stdio": map[string]any{
				"command": exePath,
				"args":    mcpArgs,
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

func dockOpenWebUISnippet(home, liveURL, tok string, dry, uninstall bool) ApplyResult {
	dst := filepath.Join(home, ".nektar", "open-webui-mcp.json")
	res := ApplyResult{Client: "open-webui", Label: "Open WebUI", Level: "L2", Files: []string{dst}}
	if uninstall {
		return uninstallOpenAI(&res, []string{dst}, dst, dry)
	}
	mcpURL := strings.TrimRight(liveURL, "/") + "/mcp"
	doc := map[string]any{
		"type": "mcp-streamable-http",
		"url":  mcpURL,
		"instructions": "Open WebUI stores MCP servers in Admin Settings -> External Tools -> + -> MCP (Streamable HTTP). Paste the url (and Bearer token if configured).",
	}
	if tok != "" {
		doc["headers"] = map[string]string{"Authorization": "Bearer " + tok}
	}
	out, _ := json.MarshalIndent(doc, "", "  ")
	out = append(out, '\n')
	old, err := os.ReadFile(dst)
	changed := err != nil || !bytes.Equal(old, out)
	res.Changed = changed
	if err := writeChangedFile(dst, out, changed && !dry); err != nil {
		res.Error = err.Error()
		return res
	}
	res.Notes = append(res.Notes, "snippet -> "+dst, "Admin Settings -> External Tools -> Add MCP (Streamable HTTP): "+mcpURL)
	return res
}

func dockPostmanSnippet(home, exePath, liveURL string, opts Options) ApplyResult {
	dst := filepath.Join(home, ".nektar", "postman-mcp.json")
	res := ApplyResult{Client: "postman", Label: "Postman", Level: "L1", Files: []string{dst}}
	if opts.Uninstall {
		return uninstallOpenAI(&res, []string{dst}, dst, opts.Dry)
	}
	mcpURL := strings.TrimRight(liveURL, "/") + "/mcp"
	httpEntry := map[string]any{"type": "http", "url": mcpURL}
	if opts.Token != "" {
		httpEntry["headers"] = map[string]string{"Authorization": "Bearer " + opts.Token}
	}
	doc := map[string]any{
		"mcpServers": map[string]any{
			"nektar": map[string]any{
				"command": exePath,
				"args":    mcpCommandArgs(opts.EnableMarket),
			},
			"nektar-http": httpEntry,
		},
	}
	out, _ := json.MarshalIndent(doc, "", "  ")
	out = append(out, '\n')
	old, err := os.ReadFile(dst)
	changed := err != nil || !bytes.Equal(old, out)
	res.Changed = changed
	if err := writeChangedFile(dst, out, changed && !opts.Dry); err != nil {
		res.Error = err.Error()
		return res
	}
	res.Notes = append(res.Notes, "import snippet -> "+dst, "In Postman: New -> MCP -> paste snippet from "+dst)
	return res
}

func writeChangedFile(dst string, data []byte, shouldWrite bool) error {
	if !shouldWrite {
		return nil
	}
	return writeFileAtomic(dst, data, 0o600)
}
