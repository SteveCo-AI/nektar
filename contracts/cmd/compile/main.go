package main

import (
	"crypto/sha256"
	"encoding/hex"
	"flag"
	"fmt"
	"os"
	"path/filepath"

	"github.com/icellan/runar/compilers/go/compiler"
)

// productionContracts are compiled into both contracts/artifacts/<Name>.json
// and internal/contracts/artifacts/<Name>.json for //go:embed in cmd/nektar.
var productionContracts = []string{
	"NektarAnchor",
	"NektarAgentVault",
	"NektarCheckpointBond",
	"DisclosureSale",
	"ClaimVerdict",
}

func main() {
	writeDir := flag.String("out", "artifacts", "output directory for compiled artifacts")
	embedDir := flag.String("embed", filepath.Join("..", "internal", "contracts", "artifacts"), "embedded artifacts directory to sync")
	srcDir := flag.String("src", "src", "source directory containing *.runar.go contracts")
	groth16VK := flag.String("groth16-vk", filepath.Join("vk", "onchain_verdict_dev.vk.json"), "BN254 Groth16 SP1-format VK JSON for NektarGrothClaim")
	flag.Parse()

	if err := os.MkdirAll(*writeDir, 0o755); err != nil {
		fatalf("mkdir %s: %v", *writeDir, err)
	}
	if *embedDir != "" {
		if err := os.MkdirAll(*embedDir, 0o755); err != nil {
			fatalf("mkdir %s: %v", *embedDir, err)
		}
	}

	for _, name := range productionContracts {
		// Normalize to POSIX slashes so compiled artifact sourceLoc paths are identical across Windows, macOS, and Linux.
		srcPath := filepath.ToSlash(filepath.Join(*srcDir, name+".runar.go"))
		art, err := compiler.CompileFromSource(srcPath)
		if err != nil {
			fatalf("compile %s (%s): %v", name, srcPath, err)
		}
		raw, err := compiler.ArtifactToJSON(art)
		if err != nil {
			fatalf("serialize %s: %v", name, err)
		}
		outPath := filepath.Join(*writeDir, name+".json")
		if err := os.WriteFile(outPath, raw, 0o644); err != nil {
			fatalf("write %s: %v", outPath, err)
		}
		if *embedDir != "" {
			embPath := filepath.Join(*embedDir, name+".json")
			if err := os.WriteFile(embPath, raw, 0o644); err != nil {
				fatalf("write %s: %v", embPath, err)
			}
		}
		h := sha256.Sum256([]byte(art.Script))
		fmt.Printf("OK %-22s script=%5d B  sha256=%s\n", name, len(art.Script)/2, hex.EncodeToString(h[:8]))
	}

	if *groth16VK != "" {
		if _, err := os.Stat(*groth16VK); err == nil {
			name := "NektarGrothClaim"
			srcPath := filepath.ToSlash(filepath.Join(*srcDir, name+".runar.go"))
			art, err := compiler.CompileFromSource(srcPath, compiler.CompileOptions{
				Groth16WAVKey: *groth16VK,
			})
			if err != nil {
				fatalf("compile %s (%s with vk %s): %v", name, srcPath, *groth16VK, err)
			}
			raw, err := compiler.ArtifactToJSON(art)
			if err != nil {
				fatalf("serialize %s: %v", name, err)
			}
			outPath := filepath.Join(*writeDir, name+".json")
			if err := os.WriteFile(outPath, raw, 0o644); err != nil {
				fatalf("write %s: %v", outPath, err)
			}
			if *embedDir != "" {
				embPath := filepath.Join(*embedDir, name+".json")
				if err := os.WriteFile(embPath, raw, 0o644); err != nil {
					fatalf("write %s: %v", embPath, err)
				}
			}
			h := sha256.Sum256([]byte(art.Script))
			fmt.Printf("OK %-22s script=%7d B  sha256=%s (Groth16 WA VK=%s)\n", name, len(art.Script)/2, hex.EncodeToString(h[:8]), *groth16VK)
		} else {
			fmt.Fprintf(os.Stderr, "skip NektarGrothClaim: VK file %s not found\n", *groth16VK)
		}
	}
}

func fatalf(format string, args ...any) {
	fmt.Fprintf(os.Stderr, "compile error: "+format+"\n", args...)
	os.Exit(1)
}
