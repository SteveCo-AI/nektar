package main

import (
	"flag"
	"strings"
)

// parseInterspersedFlags parses args into fs even when flags appear AFTER positional arguments
// (e.g. `nektar dock claude --dry`, `nektar buy "query" --max 50`, `nektar box call --url u my-box --input '{}'`).
// It inspects fs.VisitAll to accurately distinguish bool flags from value-taking flags and honors `--`.
func parseInterspersedFlags(fs *flag.FlagSet, args []string) ([]string, error) {
	boolFlags := make(map[string]bool)
	knownFlags := make(map[string]bool)
	fs.VisitAll(func(f *flag.Flag) {
		knownFlags[f.Name] = true
		if bf, ok := f.Value.(interface{ IsBoolFlag() bool }); ok && bf.IsBoolFlag() {
			boolFlags[f.Name] = true
		}
	})

	var flagArgs, posArgs []string
	for i := 0; i < len(args); i++ {
		a := args[i]
		if a == "--" {
			posArgs = append(posArgs, args[i+1:]...)
			break
		}
		if len(a) > 1 && a[0] == '-' {
			trimmed := strings.TrimLeft(a, "-")
			name, _, hasEq := strings.Cut(trimmed, "=")
			flagArgs = append(flagArgs, a)
			if !hasEq && knownFlags[name] && !boolFlags[name] && i+1 < len(args) {
				i++
				flagArgs = append(flagArgs, args[i])
			}
			continue
		}
		posArgs = append(posArgs, a)
	}
	if err := fs.Parse(flagArgs); err != nil {
		return nil, err
	}
	posArgs = append(posArgs, fs.Args()...)
	return posArgs, nil
}
