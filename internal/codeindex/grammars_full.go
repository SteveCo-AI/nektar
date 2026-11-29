//go:build fullgrammars

package codeindex

import (
	"github.com/odvcencio/gotreesitter"
	"github.com/odvcencio/gotreesitter/grammars"
)

// SupportedLanguages returns all grammar names available when built with -tags fullgrammars.
func SupportedLanguages() []string {
	all := grammars.AllLanguages()
	out := make([]string, 0, len(all))
	for _, entry := range all {
		out = append(out, entry.Name)
	}
	return out
}

func resolveGrammar(relPath string) (string, *gotreesitter.Language) {
	entry := grammars.DetectLanguage(relPath)
	if entry == nil {
		return "", nil
	}
	return entry.Name, entry.Language()
}
