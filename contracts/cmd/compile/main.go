package main

import (
	"bytes"
	"compress/gzip"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"flag"
	"fmt"
	"os"
	"path/filepath"

	"github.com/icellan/runar/compilers/go/compiler"
)

// productionContracts are compiled directly into internal/contracts/artifacts/
// for //go:embed in cmd/nektar (single canonical artifact directory).
var productionContracts = []string{
	"NektarAnchor",
	"NektarAutomaton",
	"NektarAgentVault",
	"NektarCheckpointBond",
	"DisclosureSale",
	"ClaimVerdict",
}

const gzipArtifactThreshold = 64 * 1024

// compactArtifactJSON strips multi-megabyte debug fields ("asm", "anf", "buildTimestamp")
// that are never read at runtime and re-serializes deterministic compact JSON.
func compactArtifactJSON(raw []byte) ([]byte, error) {
	var m map[string]any
	if err := json.Unmarshal(raw, &m); err != nil {
		return nil, err
	}
	delete(m, "asm")
	delete(m, "anf")
	delete(m, "buildTimestamp")
	return json.Marshal(m)
}

func writeArtifact(outDir, name string, raw []byte) (int, bool, error) {
	compact, err := compactArtifactJSON(raw)
	if err != nil {
		return 0, false, err
	}
	jsonPath := filepath.Join(outDir, name+".json")
	gzPath := filepath.Join(outDir, name+".json.gz")
	if len(compact) >= gzipArtifactThreshold {
		var buf bytes.Buffer
		zw, err := gzip.NewWriterLevel(&buf, gzip.BestCompression)
		if err != nil {
			return 0, false, err
		}
		if _, err := zw.Write(compact); err != nil {
			return 0, false, err
		}
		if err := zw.Close(); err != nil {
			return 0, false, err
		}
		_ = os.Remove(jsonPath)
		if err := os.WriteFile(gzPath, buf.Bytes(), 0o644); err != nil {
			return 0, false, err
		}
		return buf.Len(), true, nil
	}
	_ = os.Remove(gzPath)
	compact = append(compact, '\n')
	if err := os.WriteFile(jsonPath, compact, 0o644); err != nil {
		return 0, false, err
	}
	return len(compact), false, nil
}

func main() {
	outDir := flag.String("out", filepath.Join("..", "internal", "contracts", "artifacts"), "output directory for embedded compiled artifacts")
	srcDir := flag.String("src", "src", "source directory containing *.runar.go contracts")
	groth16VK := flag.String("groth16-vk", filepath.Join("vk", "onchain_verdict_dev.vk.json"), "BN254 Groth16 SP1-format dev/testnet VK JSON for NektarGrothClaim")
	groth16MainnetVK := flag.String("groth16-mainnet-vk", filepath.Join("vk", "onchain_verdict_mainnet.vk.json"), "Optional ceremony-finalized BN254 Groth16 SP1-format VK JSON for NektarGrothClaimMainnet")
	flag.Parse()

	if err := os.MkdirAll(*outDir, 0o755); err != nil {
		fatalf("mkdir %s: %v", *outDir, err)
	}

	for _, name := range productionContracts {
		srcPath := filepath.ToSlash(filepath.Join(*srcDir, name+".runar.go"))
		art, err := compiler.CompileFromSource(srcPath)
		if err != nil {
			fatalf("compile %s (%s): %v", name, srcPath, err)
		}
		raw, err := compiler.ArtifactToJSON(art)
		if err != nil {
			fatalf("serialize %s: %v", name, err)
		}
		written, gz, err := writeArtifact(*outDir, name, raw)
		if err != nil {
			fatalf("write %s: %v", name, err)
		}
		h := sha256.Sum256([]byte(art.Script))
		fmt.Printf("OK %-22s script=%5d B  artifact=%6d B (gz=%v)  sha256=%s\n", name, len(art.Script)/2, written, gz, hex.EncodeToString(h[:8]))
	}

	if *groth16VK != "" {
		if _, err := os.Stat(*groth16VK); err == nil {
			compileGroth16Variant(*srcDir, *outDir, "NektarGrothClaim", *groth16VK, false)
		} else {
			fmt.Fprintf(os.Stderr, "skip NektarGrothClaim: VK file %s not found\n", *groth16VK)
		}
	}

	if *groth16MainnetVK != "" {
		if _, err := os.Stat(*groth16MainnetVK); err == nil {
			compileGroth16Variant(*srcDir, *outDir, "NektarGrothClaimMainnet", *groth16MainnetVK, true)
		} else {
			fmt.Fprintf(os.Stderr, "info NektarGrothClaimMainnet: mainnet ceremony VK %s not present (mainnet Gear 2 will fail closed until ceremony finalizes)\n", *groth16MainnetVK)
		}
	}
}

func compileGroth16Variant(srcDir, outDir, outName, vkPath string, requireProduction bool) {
	if requireProduction {
		rawVK, err := os.ReadFile(vkPath)
		if err != nil {
			fatalf("read mainnet VK %s: %v", vkPath, err)
		}
		var meta struct {
			ProductionReady bool   `json:"productionReady"`
			CeremonyDigest  string `json:"ceremonyDigest"`
		}
		if err := json.Unmarshal(rawVK, &meta); err != nil {
			fatalf("parse mainnet VK %s: %v", vkPath, err)
		}
		if !meta.ProductionReady || meta.CeremonyDigest == "" {
			fatalf("refusing to compile %s from non-production VK %s (productionReady=%v ceremonyDigest=%q)", outName, vkPath, meta.ProductionReady, meta.CeremonyDigest)
		}
	}
	srcPath := filepath.ToSlash(filepath.Join(srcDir, "NektarGrothClaim.runar.go"))
	art, err := compiler.CompileFromSource(srcPath, compiler.CompileOptions{
		Groth16WAVKey: vkPath,
	})
	if err != nil {
		fatalf("compile %s (%s with vk %s): %v", outName, srcPath, vkPath, err)
	}
	raw, err := compiler.ArtifactToJSON(art)
	if err != nil {
		fatalf("serialize %s: %v", outName, err)
	}
	written, gz, err := writeArtifact(outDir, outName, raw)
	if err != nil {
		fatalf("write %s: %v", outName, err)
	}
	h := sha256.Sum256([]byte(art.Script))
	fmt.Printf("OK %-22s script=%7d B  artifact=%6d B (gz=%v)  sha256=%s (Groth16 WA VK=%s)\n", outName, len(art.Script)/2, written, gz, hex.EncodeToString(h[:8]), vkPath)
}

func fatalf(format string, args ...any) {
	fmt.Fprintf(os.Stderr, "compile error: "+format+"\n", args...)
	os.Exit(1)
}
