package memrepo

import (
	"encoding/json"
	"fmt"
	"strings"

	"github.com/kryptokrates/nektar/internal/sandbox"
)

// VerifiedSkillSummary summarizes one cryptographically verified Active .nkt WASM skill
// discovered during offline capsule verification (never auto-executed on import).
type VerifiedSkillSummary struct {
	Name          string                  `json:"name"`
	Version       string                  `json:"version"`
	Tier          int                     `json:"tier"`
	ManifestPath  string                  `json:"manifestPath"`
	WasmPath      string                  `json:"wasmPath"`
	WasmSHA256    string                  `json:"wasmSha256"`
	AuthorPubHex  string                  `json:"authorPubHex"`
	RequestedCaps []sandbox.CapabilityReq `json:"requestedCaps,omitempty"`
}

func verifyCapsuleSkills(cap *MemoryCapsule, opts CapsuleVerifyOpts, rep *CapsuleVerifyReport) bool {
	byPath := make(map[string]BlobObject, len(cap.Blobs))
	for _, b := range cap.Blobs {
		if b.Path != "" {
			byPath[b.Path] = b
		}
	}
	for _, b := range cap.Blobs {
		if b.MediaType != sandbox.SkillManifestMediaType || b.Encrypted || b.Forgotten || b.Redacted {
			continue
		}
		rawMan := ResolveBlobBytes(b, opts.Objects)
		if len(rawMan) == 0 {
			continue
		}
		var man sandbox.SkillManifest
		if err := json.Unmarshal(rawMan, &man); err != nil {
			rep.OK = false
			rep.Reason = fmt.Sprintf("active skill manifest %q invalid JSON: %v", b.Path, err)
			return false
		}
		man.Normalize()
		wasmBlob, ok := byPath[man.WasmPath]
		if !ok {
			rep.OK = false
			rep.Reason = fmt.Sprintf("active skill %q references missing wasm blob %q", man.Name, man.WasmPath)
			return false
		}
		if wasmBlob.Encrypted || wasmBlob.Forgotten || wasmBlob.Redacted {
			continue
		}
		wasmBytes := ResolveBlobBytes(wasmBlob, opts.Objects)
		if len(wasmBytes) == 0 {
			if !opts.AllowMissingExternal {
				rep.OK = false
				rep.Reason = fmt.Sprintf("active skill %q wasm bytes missing for %q", man.Name, man.WasmPath)
				return false
			}
			continue
		}
		if err := sandbox.VerifyManifest(man, wasmBytes); err != nil {
			rep.OK = false
			rep.Reason = fmt.Sprintf("active skill %q verification failed: %v", man.Name, err)
			return false
		}
		if !strings.EqualFold(wasmBlob.ContentSHA256, man.WasmSHA256) {
			rep.OK = false
			rep.Reason = fmt.Sprintf("active skill %q wasm blob ContentSHA256 mismatch", man.Name)
			return false
		}
		rep.Skills = append(rep.Skills, VerifiedSkillSummary{
			Name:          man.Name,
			Version:       man.Version,
			Tier:          man.Tier,
			ManifestPath:  b.Path,
			WasmPath:      man.WasmPath,
			WasmSHA256:    man.WasmSHA256,
			AuthorPubHex:  man.AuthorPubHex,
			RequestedCaps: man.RequestedCaps,
		})
	}
	return true
}
