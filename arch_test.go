package nektar_test

import (
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"path/filepath"
	"strings"
	"testing"
)

const moduleInternalPrefix = "github.com/kryptokrates/nektar/internal/"

// packageLayer defines Nektar's directed architectural layering for internal/* packages.
// A package in layer L may only import internal/* packages in layers <= L.
var packageLayer = map[string]int{
	// Layer 0: foundational leaf packages (core must have zero internal/* imports).
	"buildinfo": 0,
	"core":      0,
	"eventbus":  0,
	"store":     0,
	"dock":      0,
	"telemetry": 0,

	// Layer 1: domain primitives, cryptography, policy, reasoning, wallet custody.
	"autonomy":    1,
	"contracts":   1,
	"policy":      1,
	"reasoning":   1,
	"reputation":  1,
	"nmu":         1,
	"lattice":     1,
	"jev":         1,
	"jevgraph":    1,
	"wallet":      1,
	"bstack":      1,
	"spendpolicy": 1,
	"fabric":      1,
	"zk":          1,
	"sandbox":     1,
	"tee":         1,
	"codeindex":   1,
	"vector":      1,

	// Layer 2: chain, storage repositories, backup, shared testkit.
	"chain":   2,
	"backup":  2,
	"memrepo": 2,
	"testkit": 2,

	// Layer 3: core domain services, distillation, and network planes.
	"memory":    3,
	"distill":   3,
	"discovery": 3,
	"hub":       3,

	// Layer 4: autonomous market orchestration & document ingestion.
	"market": 4,
	"ingest": 4,

	// Layer 5: HTTP / MCP / A2A / dashboard transport.
	"server": 5,

	// Layer 6: end-to-end integration tests.
	"e2e": 6,
}

var allowedPrivateKeyPkgs = map[string]bool{
	"core":      true,
	"wallet":    true,
	"bstack":    true,
	"contracts": true,
	"nmu":       true,
	"tee":       true, // ephemeral in-RAM enclave ECDH key only (never wallet/funding keys)
}

func walkProdGoFiles(t *testing.T, roots []string, fn func(relPath string, f *ast.File)) {
	t.Helper()
	fset := token.NewFileSet()
	for _, root := range roots {
		err := filepath.WalkDir(root, func(path string, d fs.DirEntry, walkErr error) error {
			if walkErr != nil {
				return walkErr
			}
			if d.IsDir() {
				if d.Name() == "ui_dist" || d.Name() == "testdata" {
					return filepath.SkipDir
				}
				return nil
			}
			if !strings.HasSuffix(d.Name(), ".go") || strings.HasSuffix(d.Name(), "_test.go") {
				return nil
			}
			f, pErr := parser.ParseFile(fset, path, nil, 0)
			if pErr != nil {
				t.Errorf("parse %s: %v", path, pErr)
				return nil
			}
			fn(filepath.ToSlash(path), f)
			return nil
		})
		if err != nil {
			t.Fatalf("walk %s: %v", root, err)
		}
	}
}

func internalPkgName(relPath string) string {
	rest, ok := strings.CutPrefix(relPath, "internal/")
	if !ok {
		return ""
	}
	pkg, _, _ := strings.Cut(rest, "/")
	return pkg
}

func TestArchLayerBoundaries(t *testing.T) {
	walkProdGoFiles(t, []string{"internal"}, func(relPath string, f *ast.File) {
		srcPkg := internalPkgName(relPath)
		srcLayer, ok := packageLayer[srcPkg]
		if !ok {
			t.Errorf("%s: internal/%s is not registered in packageLayer (arch_test.go)", relPath, srcPkg)
			return
		}
		for _, imp := range f.Imports {
			target := strings.Trim(imp.Path.Value, `"`)
			dstPkg, isInternal := strings.CutPrefix(target, moduleInternalPrefix)
			if !isInternal {
				continue
			}
			dstPkg, _, _ = strings.Cut(dstPkg, "/")
			if dstPkg == srcPkg {
				continue
			}
			if srcPkg == "core" {
				t.Errorf("%s: foundational leaf internal/core must not import internal/%s", relPath, dstPkg)
				continue
			}
			dstLayer, known := packageLayer[dstPkg]
			if !known {
				t.Errorf("%s: imports unregistered internal/%s", relPath, dstPkg)
				continue
			}
			if dstLayer > srcLayer {
				t.Errorf("%s: layer violation — internal/%s (L%d) must not import internal/%s (L%d)",
					relPath, srcPkg, srcLayer, dstPkg, dstLayer)
			}
		}
	})
}

func TestArchKeyCustodyBoundary(t *testing.T) {
	walkProdGoFiles(t, []string{"internal", "cmd"}, func(relPath string, f *ast.File) {
		if pkg := internalPkgName(relPath); allowedPrivateKeyPkgs[pkg] {
			return
		}
		ast.Inspect(f, func(n ast.Node) bool {
			sel, ok := n.(*ast.SelectorExpr)
			if !ok {
				return true
			}
			id, ok := sel.X.(*ast.Ident)
			if ok && (id.Name == "ec" || id.Name == "dsecp") && sel.Sel.Name == "PrivateKey" {
				t.Errorf("%s: raw %s.PrivateKey reference outside allowed key-custody packages", relPath, id.Name)
			}
			return true
		})
	})
}

func TestArchForbiddenImportsAndSymbols(t *testing.T) {
	walkProdGoFiles(t, []string{"internal", "cmd"}, func(relPath string, f *ast.File) {
		ast.Inspect(f, func(n ast.Node) bool {
			sel, ok := n.(*ast.SelectorExpr)
			if !ok {
				return true
			}
			id, ok := sel.X.(*ast.Ident)
			if ok && id.Name == "http" && sel.Sel.Name == "DefaultClient" {
				t.Errorf("%s: forbidden http.DefaultClient (use core.SafeHTTPClientForNetwork or explicit timeout client)", relPath)
			}
			return true
		})
	})
}

// TestArchGuardedBEEFParsing enforces 1BSV Paper 008 §3 (Gate G1): every production wire BEEF parser
// must route through github.com/lightwebinc/bcommon/guard.ParseBEEF so malicious Merkle paths cannot
// trigger unbounded allocations / OOM process kills.
func TestArchGuardedBEEFParsing(t *testing.T) {
	forbidden := map[string]bool{
		"ParseBeef":                 true,
		"NewBeefFromBytes":          true,
		"NewBeefFromAtomicBytes":    true,
		"NewTransactionFromBEEF":    true,
		"NewTransactionFromBEEFHex": true,
		"NewMerklePathFromBinary":   true,
	}
	walkProdGoFiles(t, []string{"internal", "cmd", "module"}, func(relPath string, f *ast.File) {
		if internalPkgName(relPath) == "testkit" {
			return
		}
		ast.Inspect(f, func(n ast.Node) bool {
			sel, ok := n.(*ast.SelectorExpr)
			if !ok {
				return true
			}
			id, ok := sel.X.(*ast.Ident)
			if ok && id.Name == "transaction" && forbidden[sel.Sel.Name] {
				t.Errorf("%s: unguarded transaction.%s violates 1BSV Paper 008 §3 (use guard.ParseBEEF)", relPath, sel.Sel.Name)
			}
			return true
		})
	})
}
