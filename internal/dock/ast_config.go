package dock

import (
	"archive/zip"
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/pelletier/go-toml/v2"
	"gopkg.in/yaml.v3"

	nektar "github.com/kryptokrates/nektar"
)

// CursorRuleMarkdown returns the embedded Cursor alwaysApply rule (.cursor-plugin/rules/nektar-memory.mdc).
func CursorRuleMarkdown() []byte {
	b, err := fs.ReadFile(nektar.EmbeddedAdaptersFS, ".cursor-plugin/rules/nektar-memory.mdc")
	if err == nil && len(b) > 0 {
		return b
	}
	return []byte("---\ndescription: Use Nektar provable memory\nalwaysApply: true\n---\nCall recall first, route factual answers through groundedAnswer, and keep the nektarr1.* receipt footer verbatim.\n")
}

// RenderMCPBManifest renders the official MCPB v0.4 manifest.json for a target OS and version.
func RenderMCPBManifest(version, goos string) ([]byte, error) {
	tmpl, err := fs.ReadFile(nektar.EmbeddedAdaptersFS, "packaging/mcpb/manifest.json.tmpl")
	if err != nil {
		return nil, fmt.Errorf("read embedded mcpb template: %w", err)
	}
	ver := strings.TrimPrefix(strings.TrimSpace(version), "v")
	if ver == "" {
		ver = "0.1.0"
	}
	ext := ""
	platform := "linux"
	switch strings.ToLower(strings.TrimSpace(goos)) {
	case "windows", "win32":
		ext = ".exe"
		platform = "win32"
	case "darwin":
		platform = "darwin"
	}
	repl := strings.NewReplacer(
		"{{VERSION}}", ver,
		"{{EXT}}", ext,
		"{{PLATFORM}}", platform,
	)
	rendered := []byte(repl.Replace(string(tmpl)))
	var check map[string]any
	if err := json.Unmarshal(rendered, &check); err != nil {
		return nil, fmt.Errorf("validate rendered mcpb manifest: %w", err)
	}
	return rendered, nil
}

// PackMCPB builds a self-contained .mcpb ZIP bundle (manifest.json + bin/nektar[.exe]) in pure Go.
func PackMCPB(outPath, binaryPath, version, goos string) error {
	manifest, err := RenderMCPBManifest(version, goos)
	if err != nil {
		return err
	}
	binFile, err := os.Open(binaryPath) //nolint:gosec // caller-supplied build artifact path
	if err != nil {
		return fmt.Errorf("open binary %s: %w", binaryPath, err)
	}
	defer binFile.Close()
	st, err := binFile.Stat()
	if err != nil {
		return err
	}

	if err := os.MkdirAll(filepath.Dir(outPath), 0o750); err != nil {
		return err
	}
	tmp := outPath + ".tmp"
	zf, err := os.OpenFile(tmp, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0o600) //nolint:gosec // controlled output path
	if err != nil {
		return err
	}
	zw := zip.NewWriter(zf)
	if err := writeMCPBEntry(zw, "manifest.json", 0o644, bytes.NewReader(manifest)); err != nil {
		_ = zw.Close()
		_ = zf.Close()
		_ = os.Remove(tmp)
		return err
	}
	entryName := "bin/nektar"
	if strings.EqualFold(goos, "windows") || strings.EqualFold(goos, "win32") {
		entryName = "bin/nektar.exe"
	}
	mode := st.Mode().Perm()
	if mode == 0 {
		mode = 0o755
	}
	if err := writeMCPBEntry(zw, entryName, mode, binFile); err != nil {
		_ = zw.Close()
		_ = zf.Close()
		_ = os.Remove(tmp)
		return err
	}
	if err := zw.Close(); err != nil {
		_ = zf.Close()
		_ = os.Remove(tmp)
		return err
	}
	if err := zf.Close(); err != nil {
		_ = os.Remove(tmp)
		return err
	}
	return os.Rename(tmp, outPath)
}

func writeMCPBEntry(zw *zip.Writer, name string, perm os.FileMode, r io.Reader) error {
	hdr := &zip.FileHeader{Name: name, Method: zip.Deflate}
	hdr.SetMode(perm)
	w, err := zw.CreateHeader(hdr)
	if err != nil {
		return err
	}
	_, err = io.Copy(w, r)
	return err
}

// --- Comment-preserving YAML AST helpers (gopkg.in/yaml.v3) ---

func parseYAMLDoc(raw []byte) (*yaml.Node, error) {
	trimmed := bytes.TrimPrefix(raw, []byte{0xEF, 0xBB, 0xBF})
	var doc yaml.Node
	if len(bytes.TrimSpace(trimmed)) == 0 {
		doc.Kind = yaml.DocumentNode
		doc.Content = []*yaml.Node{{Kind: yaml.MappingNode, Tag: "!!map"}}
		return &doc, nil
	}
	if err := yaml.Unmarshal(trimmed, &doc); err != nil {
		return nil, err
	}
	if doc.Kind != yaml.DocumentNode || len(doc.Content) == 0 {
		doc.Kind = yaml.DocumentNode
		doc.Content = []*yaml.Node{{Kind: yaml.MappingNode, Tag: "!!map"}}
	}
	if doc.Content[0].Kind != yaml.MappingNode {
		return nil, fmt.Errorf("expected top-level YAML mapping")
	}
	return &doc, nil
}

func encodeYAMLDoc(doc *yaml.Node) ([]byte, error) {
	if doc == nil || len(doc.Content) == 0 || len(doc.Content[0].Content) == 0 {
		return nil, nil
	}
	var buf bytes.Buffer
	enc := yaml.NewEncoder(&buf)
	enc.SetIndent(2)
	if err := enc.Encode(doc); err != nil {
		_ = enc.Close()
		return nil, err
	}
	if err := enc.Close(); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

func yamlMapFind(m *yaml.Node, key string) (valIdx int) {
	if m == nil || m.Kind != yaml.MappingNode {
		return -1
	}
	for i := 0; i+1 < len(m.Content); i += 2 {
		if m.Content[i].Value == key {
			return i + 1
		}
	}
	return -1
}

func yamlMapSet(m *yaml.Node, key string, val *yaml.Node) {
	if idx := yamlMapFind(m, key); idx >= 0 {
		m.Content[idx] = val
		return
	}
	m.Content = append(m.Content, &yaml.Node{Kind: yaml.ScalarNode, Tag: "!!str", Value: key}, val)
}

func yamlMapDelete(m *yaml.Node, key string) bool {
	idx := yamlMapFind(m, key)
	if idx < 0 {
		return false
	}
	m.Content = append(m.Content[:idx-1], m.Content[idx+1:]...)
	return true
}

func yamlEnsureSubMap(root *yaml.Node, key string) *yaml.Node {
	if idx := yamlMapFind(root, key); idx >= 0 {
		cur := root.Content[idx]
		if cur.Kind == yaml.MappingNode {
			cur.Style = 0 // expand `{}` inline style to block style
			return cur
		}
	}
	sub := &yaml.Node{Kind: yaml.MappingNode, Tag: "!!map"}
	yamlMapSet(root, key, sub)
	return sub
}

func yamlStrNode(v string) *yaml.Node {
	return &yaml.Node{Kind: yaml.ScalarNode, Tag: "!!str", Value: v}
}

func yamlQuotedStrNode(v string) *yaml.Node {
	return &yaml.Node{Kind: yaml.ScalarNode, Tag: "!!str", Value: v, Style: yaml.DoubleQuotedStyle}
}

func yamlBoolNode(v bool) *yaml.Node {
	s := "false"
	if v {
		s = "true"
	}
	return &yaml.Node{Kind: yaml.ScalarNode, Tag: "!!bool", Value: s}
}

func yamlIntNode(v int) *yaml.Node {
	return &yaml.Node{Kind: yaml.ScalarNode, Tag: "!!int", Value: strconv.Itoa(v)}
}

func yamlStrSeqNode(items []string, flow bool) *yaml.Node {
	seq := &yaml.Node{Kind: yaml.SequenceNode, Tag: "!!seq"}
	if flow {
		seq.Style = yaml.FlowStyle
	}
	for _, it := range items {
		seq.Content = append(seq.Content, yamlQuotedStrNode(it))
	}
	return seq
}

func yamlKVNode(pairs ...any) *yaml.Node {
	m := &yaml.Node{Kind: yaml.MappingNode, Tag: "!!map"}
	for i := 0; i+1 < len(pairs); i += 2 {
		k, _ := pairs[i].(string)
		v, ok := pairs[i+1].(*yaml.Node)
		if !ok {
			v = yamlStrNode(fmt.Sprint(pairs[i+1]))
		}
		yamlMapSet(m, k, v)
	}
	return m
}

// isYAMLMapChildPresent checks via yaml.v3 AST whether root[parentKey][childKey] exists.
func isYAMLMapChildPresent(cfgPath, parentKey, childKey string) bool {
	raw, err := os.ReadFile(cfgPath) //nolint:gosec // user config file path
	if err != nil || len(bytes.TrimSpace(raw)) == 0 {
		return false
	}
	doc, err := parseYAMLDoc(raw)
	if err != nil {
		return false
	}
	pIdx := yamlMapFind(doc.Content[0], parentKey)
	if pIdx < 0 || doc.Content[0].Content[pIdx].Kind != yaml.MappingNode {
		return false
	}
	return yamlMapFind(doc.Content[0].Content[pIdx], childKey) >= 0
}

// inspectYAMLChildHealth extracts command/cmd & args from root[parentKey][childKey] via yaml.v3 AST.
func inspectYAMLChildHealth(cfgPath, parentKey, childKey, expectedExe string, checkMarket, expectMarket bool) (string, []string) {
	raw, err := os.ReadFile(cfgPath) //nolint:gosec // user config file path
	if err != nil || len(bytes.TrimSpace(raw)) == 0 {
		return "", nil
	}
	var root map[string]any
	if err := yaml.Unmarshal(bytes.TrimPrefix(raw, []byte{0xEF, 0xBB, 0xBF}), &root); err != nil {
		return "", []string{"invalid YAML config: " + err.Error()}
	}
	parent, _ := root[parentKey].(map[string]any)
	entry, _ := parent[childKey].(map[string]any)
	if entry == nil {
		return "", nil
	}
	cmd, _ := entry["command"].(string)
	if cmd == "" {
		cmd, _ = entry["cmd"].(string)
	}
	if cmd == "" {
		// Remote HTTP entry (e.g. Hermes `url: https://...`) has no local command drift.
		return "", nil
	}
	var args []string
	if rawArgs, ok := entry["args"].([]any); ok {
		for _, a := range rawArgs {
			if s, ok2 := a.(string); ok2 {
				args = append(args, s)
			}
		}
	}
	return cmd, checkCommandHealth(cmd, args, expectedExe, checkMarket, expectMarket)
}

// inspectContinueYAMLHealth parses Continue v1 YAML (`mcpServers: [{name: nektar, command, args}]`).
func inspectContinueYAMLHealth(cfgPath, expectedExe string, checkMarket, expectMarket bool) (string, []string) {
	raw, err := os.ReadFile(cfgPath) //nolint:gosec // user config file path
	if err != nil || len(bytes.TrimSpace(raw)) == 0 {
		return "", nil
	}
	var doc struct {
		MCPServers []struct {
			Name    string   `yaml:"name"`
			Command string   `yaml:"command"`
			Args    []string `yaml:"args"`
		} `yaml:"mcpServers"`
	}
	if err := yaml.Unmarshal(bytes.TrimPrefix(raw, []byte{0xEF, 0xBB, 0xBF}), &doc); err != nil {
		return "", []string{"invalid Continue YAML: " + err.Error()}
	}
	for _, srv := range doc.MCPServers {
		if srv.Name == "nektar" {
			return srv.Command, checkCommandHealth(srv.Command, srv.Args, expectedExe, checkMarket, expectMarket)
		}
	}
	return "", nil
}

// --- Validated TOML helpers (github.com/pelletier/go-toml/v2) ---

type codexTomlDoc struct {
	MCPServers map[string]struct {
		Command string   `toml:"command"`
		Args    []string `toml:"args"`
		URL     string   `toml:"url"`
	} `toml:"mcp_servers"`
}

func isCodexTOMLDocked(cfgPath string) bool {
	raw, err := os.ReadFile(cfgPath) //nolint:gosec // user config file path
	if err != nil || len(bytes.TrimSpace(raw)) == 0 {
		return false
	}
	var doc codexTomlDoc
	if err := toml.Unmarshal(bytes.TrimPrefix(raw, []byte{0xEF, 0xBB, 0xBF}), &doc); err != nil {
		return strings.Contains(string(raw), "[mcp_servers.nektar]")
	}
	_, ok := doc.MCPServers["nektar"]
	return ok
}

func inspectCodexTOMLHealth(cfgPath, expectedExe string, checkMarket, expectMarket bool) (string, []string) {
	raw, err := os.ReadFile(cfgPath) //nolint:gosec // user config file path
	if err != nil || len(bytes.TrimSpace(raw)) == 0 {
		return "", nil
	}
	var doc codexTomlDoc
	if err := toml.Unmarshal(bytes.TrimPrefix(raw, []byte{0xEF, 0xBB, 0xBF}), &doc); err != nil {
		return "", []string{"invalid Codex TOML: " + err.Error()}
	}
	srv, ok := doc.MCPServers["nektar"]
	if !ok || srv.Command == "" {
		return "", nil
	}
	return srv.Command, checkCommandHealth(srv.Command, srv.Args, expectedExe, checkMarket, expectMarket)
}

func validateTOML(content string) error {
	if strings.TrimSpace(content) == "" {
		return nil
	}
	var check map[string]any
	return toml.Unmarshal([]byte(content), &check)
}
