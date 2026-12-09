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

	"gopkg.in/yaml.v3"
)

var (
	reHermesManagedBlock = regexp.MustCompile(`(?ms)^([ \t]*)# BEGIN NEKTAR MEMORY\r?\n(.*?)^[ \t]*# END NEKTAR MEMORY[ \t]*\r?\n?`)
	reHermesPrevProvider = regexp.MustCompile(`(?m)^[ \t]*# nektar-prev-provider:\s*(.+?)\s*$`)
)

func stripLegacyHermesMemoryBlock(content string) string {
	return reHermesManagedBlock.ReplaceAllStringFunc(content, func(match string) string {
		sub := reHermesManagedBlock.FindStringSubmatch(match)
		if len(sub) < 3 {
			return ""
		}
		if prev := reHermesPrevProvider.FindStringSubmatch(sub[2]); len(prev) >= 2 && strings.TrimSpace(prev[1]) != "" {
			return sub[1] + "provider: " + strings.TrimSpace(prev[1]) + "\n"
		}
		return ""
	})
}

func stripLegacyHermesMemoryProviderAST(root *yaml.Node) {
	idx := yamlMapFind(root, "memory")
	if idx < 0 || root.Content[idx].Kind != yaml.MappingNode {
		return
	}
	mem := root.Content[idx]
	if pIdx := yamlMapFind(mem, "provider"); pIdx >= 0 && strings.TrimSpace(mem.Content[pIdx].Value) == "nektar" {
		yamlMapDelete(mem, "provider")
	}
}

type hermesWireSpec struct {
	exePath      string
	liveURL      string
	tok          string
	enableMarket bool
	dry          bool
	uninstall    bool
}

// wireHermesConfigYaml merges or removes mcp_servers.nektar in Hermes config.yaml via comment-preserving yaml.v3 AST.
func wireHermesConfigYaml(cfgPath string, spec hermesWireSpec) (bool, error) {
	raw, err := os.ReadFile(cfgPath) //nolint:gosec // user config file path
	if err != nil && !os.IsNotExist(err) {
		return false, err
	}
	if spec.uninstall && len(bytes.TrimSpace(raw)) == 0 {
		return false, nil
	}
	// First restore any legacy `# BEGIN NEKTAR MEMORY` block so `# nektar-prev-provider:` is preserved before AST parse.
	pre := stripLegacyHermesMemoryBlock(strings.TrimPrefix(string(raw), "\uFEFF"))
	doc, err := parseYAMLDoc([]byte(pre))
	if err != nil {
		return false, fmt.Errorf("parse hermes config.yaml: %w", err)
	}
	root := doc.Content[0]
	stripLegacyHermesMemoryProviderAST(root)

	if spec.uninstall {
		if idx := yamlMapFind(root, "mcp_servers"); idx >= 0 {
			ms := root.Content[idx]
			yamlMapDelete(ms, "nektar")
			if len(ms.Content) == 0 {
				yamlMapDelete(root, "mcp_servers")
			}
		}
	} else {
		ms := yamlEnsureSubMap(root, "mcp_servers")
		yamlMapSet(ms, "nektar", buildHermesNektarNode(spec))
	}

	out, err := encodeYAMLDoc(doc)
	if err != nil {
		return false, err
	}
	if bytes.Equal(bytes.TrimPrefix(raw, []byte{0xEF, 0xBB, 0xBF}), out) {
		return false, nil
	}
	if spec.dry {
		return true, nil
	}
	if !spec.uninstall && len(raw) > 0 && !fileExists(cfgPath+".nektar.bak") {
		if bErr := writeFileAtomic(cfgPath+".nektar.bak", raw, 0o600); bErr != nil {
			return false, fmt.Errorf("dock: write backup %s.nektar.bak: %w", cfgPath, bErr)
		}
	}
	return true, writeFileAtomic(cfgPath, out, 0o600)
}

func buildHermesNektarNode(spec hermesWireSpec) *yaml.Node {
	if isLoopbackURL(spec.liveURL) && strings.TrimSpace(spec.exePath) != "" {
		return yamlKVNode(
			"command", yamlQuotedStrNode(spec.exePath),
			"args", yamlStrSeqNode(mcpCommandArgs(spec.enableMarket), true),
			"enabled", yamlBoolNode(true),
		)
	}
	mcpURL := strings.TrimRight(strings.TrimSpace(spec.liveURL), "/")
	if mcpURL == "" {
		mcpURL = "http://127.0.0.1:18420"
	}
	if !strings.HasSuffix(mcpURL, "/mcp") {
		mcpURL += "/mcp"
	}
	node := yamlKVNode(
		"url", yamlStrNode(mcpURL),
		"enabled", yamlBoolNode(true),
	)
	if tok := strings.TrimSpace(spec.tok); tok != "" {
		yamlMapSet(node, "headers", yamlKVNode("Authorization", yamlQuotedStrNode("Bearer "+tok)))
	}
	return node
}

func dockHermes(hermesDir, exePath, liveURL string, opts Options) ApplyResult {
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

// inspectOpenClawDockedMode reports whether OpenClaw is docked via "mcp" (conflict-free mcp.servers.nektar)
// or "native_slot" (exclusive plugins.slots.memory = "nektar-memory").
func inspectOpenClawDockedMode(ocDir, cfgPath string) (string, bool) {
	raw, err := os.ReadFile(cfgPath) //nolint:gosec // user config file path
	if err != nil || len(bytes.TrimSpace(raw)) == 0 {
		return "", false
	}
	var root map[string]any
	if err := json.Unmarshal(bytes.TrimPrefix(raw, []byte{0xEF, 0xBB, 0xBF}), &root); err != nil {
		return "", false
	}
	if plugins, _ := root["plugins"].(map[string]any); plugins != nil {
		plugExists := fileExists(filepath.Join(ocDir, "plugins", "nektar", "index.mjs"))
		if slots, _ := plugins["slots"].(map[string]any); slots != nil && slots["memory"] == "nektar-memory" && plugExists {
			return "native_slot", true
		}
		if entries, _ := plugins["entries"].(map[string]any); entries != nil {
			if _, ok := entries["nektar-memory"]; ok && plugExists {
				return "native_slot", true
			}
		}
	}
	if mcpObj, _ := root["mcp"].(map[string]any); mcpObj != nil {
		if servers, _ := mcpObj["servers"].(map[string]any); servers != nil {
			if _, ok := servers["nektar"]; ok {
				return "mcp", true
			}
		}
	}
	return "", false
}

func inspectOpenClawMCPHealth(cfgPath, expectedExe string, checkMarket, expectMarket bool) (string, []string) {
	raw, err := os.ReadFile(cfgPath) //nolint:gosec // user config file path
	if err != nil || len(bytes.TrimSpace(raw)) == 0 {
		return "", nil
	}
	var root map[string]any
	if err := json.Unmarshal(bytes.TrimPrefix(raw, []byte{0xEF, 0xBB, 0xBF}), &root); err != nil {
		return "", []string{"invalid openclaw.json: " + err.Error()}
	}
	mcpObj, _ := root["mcp"].(map[string]any)
	servers, _ := mcpObj["servers"].(map[string]any)
	entry, _ := servers["nektar"].(map[string]any)
	if entry == nil {
		return "", nil
	}
	cmd, args, isHTTP := extractJSONEntryCommand(entry, "stdio")
	if isHTTP {
		return "", nil
	}
	return cmd, checkCommandHealth(cmd, args, expectedExe, checkMarket, expectMarket)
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

func wireOpenClawMCP(cfgPath, exePath string, enableMarket, dry, uninstall bool) (bool, error) {
	root := make(map[string]any)
	raw, err := os.ReadFile(cfgPath) //nolint:gosec // user config file path
	raw = bytes.TrimPrefix(raw, []byte{0xEF, 0xBB, 0xBF})
	if err == nil && len(bytes.TrimSpace(raw)) > 0 {
		if jErr := json.Unmarshal(raw, &root); jErr != nil {
			return false, fmt.Errorf("parse openclaw.json: %w", jErr)
		}
	} else if uninstall {
		return false, nil
	}
	mcpObj, _ := root["mcp"].(map[string]any)
	if uninstall {
		if mcpObj == nil {
			return false, nil
		}
		servers, _ := mcpObj["servers"].(map[string]any)
		if servers == nil {
			return false, nil
		}
		if _, ok := servers["nektar"]; !ok {
			return false, nil
		}
		delete(servers, "nektar")
		setOrDeleteMapKey(mcpObj, "servers", servers)
		setOrDeleteMapKey(root, "mcp", mcpObj)
		return writeJSONIfChanged(cfgPath, raw, root, dry)
	}
	if mcpObj == nil {
		mcpObj = make(map[string]any)
	}
	servers, _ := mcpObj["servers"].(map[string]any)
	if servers == nil {
		servers = make(map[string]any)
	}
	servers["nektar"] = map[string]any{
		"command": exePath,
		"args":    mcpCommandArgs(enableMarket),
	}
	mcpObj["servers"] = servers
	root["mcp"] = mcpObj
	return writeJSONIfChanged(cfgPath, raw, root, dry)
}

func wireOpenClawSlotConfig(cfgPath, pluginDir, liveURL string, dry, uninstall bool) (bool, error) {
	root := make(map[string]any)
	raw, err := os.ReadFile(cfgPath) //nolint:gosec // user config file path
	raw = bytes.TrimPrefix(raw, []byte{0xEF, 0xBB, 0xBF})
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
		setOrDeleteMapKey(root, "plugins", plugins)
	} else {
		installOpenClawPlugins(plugins, pluginDir, liveURL)
		root["plugins"] = plugins
	}
	return writeJSONIfChanged(cfgPath, raw, root, dry)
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

// dockOpenClaw defaults to conflict-free `mcp.servers.nektar` + SKILL.md (never clobbering sibling
// memory-slot plugins). Pass opts.NativeSlot=true (`--native-slot`) for the exclusive `plugins.slots.memory` plugin.
func dockOpenClaw(ocDir, exePath, liveURL string, opts Options) ApplyResult {
	plugDir := filepath.Join(ocDir, "plugins", "nektar")
	cfgPath := filepath.Join(ocDir, "openclaw.json")
	skillDst := filepath.Join(ocDir, "skills", "nektar-memory", "SKILL.md")

	if opts.Uninstall {
		return uninstallOpenClaw(plugDir, cfgPath, skillDst, opts.Dry)
	}
	if opts.NativeSlot {
		return dockOpenClawNativeSlot(plugDir, cfgPath, liveURL, opts.Dry)
	}

	res := ApplyResult{Client: "openclaw", Label: "OpenClaw", Level: "L2", Files: []string{cfgPath, skillDst}}
	if mChanged, mErr := wireOpenClawMCP(cfgPath, exePath, opts.EnableMarket, opts.Dry, false); mErr != nil {
		res.Error = mErr.Error()
		res.Notes = append(res.Notes, "openclaw.json error: "+mErr.Error())
		return res
	} else if mChanged {
		res.Changed = true
		res.Notes = append(res.Notes, "mcp.servers.nektar (conflict-free) -> "+cfgPath)
	} else {
		res.Notes = append(res.Notes, cfgPath)
	}
	if sChanged, sErr := installEmbeddedSkill(skillDst, opts.Dry, false); sErr == nil && sChanged {
		res.Changed = true
		res.Notes = append(res.Notes, "skill -> "+skillDst)
	}
	return res
}

func dockOpenClawNativeSlot(plugDir, cfgPath, liveURL string, dry bool) ApplyResult {
	res := ApplyResult{Client: "openclaw", Label: "OpenClaw", Level: "L3", Files: []string{plugDir, cfgPath}}
	changed, count, err := installEmbeddedBundle("openclaw", plugDir, dry, false)
	if err != nil {
		res.Error = err.Error()
		res.Notes = append(res.Notes, "plugin error: "+err.Error())
		return res
	}
	if changed {
		res.Changed = true
		res.Notes = append(res.Notes, fmt.Sprintf("plugin (%d files) -> %s", count, plugDir))
	} else {
		res.Notes = append(res.Notes, plugDir)
	}
	if cChanged, cErr := wireOpenClawSlotConfig(cfgPath, plugDir, liveURL, dry, false); cErr != nil {
		res.Error = cErr.Error()
		res.Notes = append(res.Notes, "openclaw.json error: "+cErr.Error())
	} else if cChanged {
		res.Changed = true
		res.Notes = append(res.Notes, "native memory slot -> "+cfgPath)
	}
	return res
}

func uninstallOpenClaw(plugDir, cfgPath, skillDst string, dry bool) ApplyResult {
	res := ApplyResult{Client: "openclaw", Label: "OpenClaw", Level: "L2", Files: []string{cfgPath, plugDir, skillDst}}
	if mChanged, mErr := wireOpenClawMCP(cfgPath, "", false, dry, true); mErr != nil {
		res.Error = mErr.Error()
	} else if mChanged {
		res.Changed = true
		res.Notes = append(res.Notes, "removed mcp.servers.nektar from "+cfgPath)
	}
	if pChanged, _, pErr := installEmbeddedBundle("openclaw", plugDir, dry, true); pErr == nil && pChanged {
		res.Changed = true
		res.Notes = append(res.Notes, "removed "+plugDir)
	}
	if cChanged, cErr := wireOpenClawSlotConfig(cfgPath, plugDir, "", dry, true); cErr != nil {
		if res.Error == "" {
			res.Error = cErr.Error()
		}
	} else if cChanged {
		res.Changed = true
		res.Notes = append(res.Notes, "removed native memory slot from "+cfgPath)
	}
	if sChanged, sErr := installEmbeddedSkill(skillDst, dry, true); sErr == nil && sChanged {
		res.Changed = true
		res.Notes = append(res.Notes, "removed "+skillDst)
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
		return uninstallFiles(&res, []string{envPath, mcpCfgPath}, envPath, opts.Dry)
	}

	envBytes, mcpBytes := buildOpenAIDockFiles(exePath, liveURL, opts.Token, opts.EnableMarket)
	oldEnv, errEnv := os.ReadFile(envPath)    //nolint:gosec // user config file path
	oldMCP, errMCP := os.ReadFile(mcpCfgPath) //nolint:gosec // user config file path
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
	res.Notes = append(res.Notes, "proxy env (API-key SDKs only) -> "+envPath, "MCP/SDK config -> "+mcpCfgPath)
	return res
}

func uninstallFiles(res *ApplyResult, paths []string, primary string, dry bool) ApplyResult {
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
		res.Notes = append(res.Notes, "removed "+primary)
	}
	return *res
}

func buildOpenAIDockFiles(exePath, liveURL, tok string, enableMarket bool) ([]byte, []byte) {
	proxyURL := strings.TrimRight(liveURL, "/") + "/v1/proxy/openai/v1"
	mcpURL := strings.TrimRight(liveURL, "/") + "/mcp"
	mcpArgs := mcpCommandArgs(enableMarket)
	envBody := fmt.Sprintf(
		"# For raw API-key SDKs & headless agents ONLY — do NOT export for OAuth CLIs (Claude Code, Codex, Cursor).\n"+
			"# Source in bash/zsh (`source ~/.nektar/openai.env`) or load via dotenv in Python/TS OpenAI SDKs.\n"+
			"OPENAI_BASE_URL=%q\nNEKTAR_MCP_URL=%q\n",
		proxyURL, mcpURL,
	)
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
		return uninstallFiles(&res, []string{dst}, dst, dry)
	}
	mcpURL := strings.TrimRight(liveURL, "/") + "/mcp"
	doc := map[string]any{
		"type":         "mcp-streamable-http",
		"url":          mcpURL,
		"instructions": "Open WebUI stores MCP servers in Admin Settings -> External Tools -> + -> MCP (Streamable HTTP). Paste the url (and Bearer token if configured).",
	}
	if tok != "" {
		doc["headers"] = map[string]string{"Authorization": "Bearer " + tok}
	}
	out, _ := json.MarshalIndent(doc, "", "  ")
	out = append(out, '\n')
	old, err := os.ReadFile(dst) //nolint:gosec // user config file path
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
		return uninstallFiles(&res, []string{dst}, dst, opts.Dry)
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
	old, err := os.ReadFile(dst) //nolint:gosec // user config file path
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
