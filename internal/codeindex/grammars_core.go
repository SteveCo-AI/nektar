//go:build !fullgrammars

package codeindex

import (
	"path/filepath"
	"strings"
	"sync"

	"github.com/odvcencio/gotreesitter"
	"github.com/odvcencio/gotreesitter/grammars/bash"
	clang "github.com/odvcencio/gotreesitter/grammars/c"
	"github.com/odvcencio/gotreesitter/grammars/c_sharp"
	"github.com/odvcencio/gotreesitter/grammars/cpp"
	golang "github.com/odvcencio/gotreesitter/grammars/go"
	"github.com/odvcencio/gotreesitter/grammars/java"
	"github.com/odvcencio/gotreesitter/grammars/javascript"
	jsonlang "github.com/odvcencio/gotreesitter/grammars/json"
	"github.com/odvcencio/gotreesitter/grammars/markdown"
	"github.com/odvcencio/gotreesitter/grammars/python"
	"github.com/odvcencio/gotreesitter/grammars/ruby"
	"github.com/odvcencio/gotreesitter/grammars/rust"
	"github.com/odvcencio/gotreesitter/grammars/sql"
	"github.com/odvcencio/gotreesitter/grammars/toml"
	"github.com/odvcencio/gotreesitter/grammars/tsx"
	"github.com/odvcencio/gotreesitter/grammars/typescript"
	"github.com/odvcencio/gotreesitter/grammars/yaml"
)

type grammarLoader struct {
	name string
	load func() *gotreesitter.Language
}

var (
	langCacheMu sync.RWMutex
	langCache   = map[string]*gotreesitter.Language{}
)

var coreExtensionMap = map[string]grammarLoader{
	".go":   {name: "go", load: golang.Language},
	".ts":   {name: "typescript", load: typescript.Language},
	".mts":  {name: "typescript", load: typescript.Language},
	".cts":  {name: "typescript", load: typescript.Language},
	".tsx":  {name: "tsx", load: tsx.Language},
	".js":   {name: "javascript", load: javascript.Language},
	".mjs":  {name: "javascript", load: javascript.Language},
	".cjs":  {name: "javascript", load: javascript.Language},
	".jsx":  {name: "javascript", load: javascript.Language},
	".py":   {name: "python", load: python.Language},
	".rs":   {name: "rust", load: rust.Language},
	".c":    {name: "c", load: clang.Language},
	".h":    {name: "c", load: clang.Language},
	".cc":   {name: "cpp", load: cpp.Language},
	".cpp":  {name: "cpp", load: cpp.Language},
	".cxx":  {name: "cpp", load: cpp.Language},
	".hpp":  {name: "cpp", load: cpp.Language},
	".java": {name: "java", load: java.Language},
	".cs":   {name: "csharp", load: c_sharp.Language},
	".rb":   {name: "ruby", load: ruby.Language},
	".sql":  {name: "sql", load: sql.Language},
	".sh":   {name: "bash", load: bash.Language},
	".bash": {name: "bash", load: bash.Language},
	".json": {name: "json", load: jsonlang.Language},
	".yml":  {name: "yaml", load: yaml.Language},
	".yaml": {name: "yaml", load: yaml.Language},
	".toml": {name: "toml", load: toml.Language},
	".md":   {name: "markdown", load: markdown.Language},
}

// SupportedLanguages returns the core built-in grammar names linked into this binary.
func SupportedLanguages() []string {
	return []string{
		"go", "typescript", "tsx", "javascript", "python", "rust",
		"c", "cpp", "java", "csharp", "ruby", "sql", "bash",
		"json", "yaml", "toml", "markdown",
	}
}

func resolveGrammar(relPath string) (string, *gotreesitter.Language) {
	ext := strings.ToLower(filepath.Ext(relPath))
	entry, ok := coreExtensionMap[ext]
	if !ok {
		return "", nil
	}
	langCacheMu.RLock()
	if l, hit := langCache[entry.name]; hit {
		langCacheMu.RUnlock()
		return entry.name, l
	}
	langCacheMu.RUnlock()

	lang := entry.load()
	langCacheMu.Lock()
	langCache[entry.name] = lang
	langCacheMu.Unlock()
	return entry.name, lang
}
