package memory

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/kryptokrates/nektar/internal/memrepo"
	"github.com/kryptokrates/nektar/internal/policy"
	"github.com/kryptokrates/nektar/internal/sandbox"
)

// PackSkillInput packs and signs a WebAssembly module + SkillManifest into a Memory Repo shard
// as backward-compatible nektar-capsule-v1 BlobObjects.
type PackSkillInput struct {
	Shard          string                  `json:"shard"`
	Name           string                  `json:"name"`
	Version        string                  `json:"version,omitempty"`
	Description    string                  `json:"description,omitempty"`
	Tier           int                     `json:"tier,omitempty"`
	WasmBytes      []byte                  `json:"-"`
	Entrypoint     string                  `json:"entrypoint,omitempty"`
	MaxMemoryPages uint32                  `json:"maxMemoryPages,omitempty"`
	MaxTimeoutMs   int64                   `json:"maxTimeoutMs,omitempty"`
	RequestedCaps  []sandbox.CapabilityReq `json:"requestedCaps,omitempty"`
	Public         bool                    `json:"public,omitempty"`
}

// PackSkillResult summarizes a packed Active .nkt skill committed into a Memory Repo shard.
type PackSkillResult struct {
	Shard        string                `json:"shard"`
	WasmPath     string                `json:"wasmPath"`
	ManifestPath string                `json:"manifestPath"`
	Manifest     sandbox.SkillManifest `json:"manifest"`
	CommitHash   string                `json:"commitHash"`
}

// RunSkillInput invokes a verified Active .nkt WASM skill inside wazero with live Cedar enforcement.
type RunSkillInput struct {
	Shard      string           `json:"shard,omitempty"`
	SkillName  string           `json:"skillName,omitempty"`
	CapsuleRaw []byte           `json:"-"`
	Input      []byte           `json:"input,omitempty"`
	Principal  policy.Principal `json:"principal"`
	RepoRoot   string           `json:"repoRoot,omitempty"`
}

// PackSkill signs a SkillManifest with the node's identity key and commits both the .wasm module
// and skill-manifest.json into shard so they export cleanly as an Active .nkt capsule.
func (s *Service) PackSkill(ctx context.Context, in PackSkillInput) (*PackSkillResult, error) {
	if s == nil {
		return nil, errors.New("memory: nil service")
	}
	shard := strings.TrimSpace(in.Shard)
	if shard == "" {
		shard = "skills"
	}
	name := strings.TrimSpace(in.Name)
	if name == "" {
		return nil, errors.New("memory: skill name is required")
	}
	if len(in.WasmBytes) == 0 || len(in.WasmBytes) > sandbox.MaxWasmModuleBytes {
		return nil, fmt.Errorf("memory: invalid wasm size %d", len(in.WasmBytes))
	}
	version := strings.TrimSpace(in.Version)
	if version == "" {
		version = "1.0.0"
	}
	wasmSum := sha256.Sum256(in.WasmBytes)
	safeName := strings.NewReplacer("/", "_", "\\", "_", " ", "_").Replace(name)
	wasmPath := fmt.Sprintf("skills/%s/%s.wasm", safeName, safeName)
	manPath := fmt.Sprintf("skills/%s/skill-manifest.json", safeName)

	man := sandbox.SkillManifest{
		SchemaVersion:  sandbox.SkillSchemaVersion,
		Name:           name,
		Version:        version,
		Description:    in.Description,
		Tier:           in.Tier,
		WasmPath:       wasmPath,
		WasmSHA256:     hex.EncodeToString(wasmSum[:]),
		Entrypoint:     in.Entrypoint,
		MaxMemoryPages: in.MaxMemoryPages,
		MaxTimeoutMs:   in.MaxTimeoutMs,
		RequestedCaps:  in.RequestedCaps,
	}
	pubHex := s.commitAuthorPubHex(ctx)
	if err := man.Sign(pubHex, func(digest []byte) ([]byte, error) {
		return s.port.SignDigest(ctx, digest)
	}); err != nil {
		return nil, err
	}
	manBytes, err := json.MarshalIndent(man, "", "  ")
	if err != nil {
		return nil, err
	}

	// Commit WASM binary blob first, then signed manifest blob.
	if _, err := s.Remember(ctx, RememberInput{
		Shard:         shard,
		Path:          wasmPath,
		MediaType:     sandbox.SkillWasmMediaType,
		Blob:          in.WasmBytes,
		Class:         "active_skill_wasm",
		Public:        in.Public,
		CommitMessage: fmt.Sprintf("skill: add wasm %s@%s", name, version),
	}); err != nil {
		return nil, fmt.Errorf("memory: commit skill wasm: %w", err)
	}
	res, err := s.Remember(ctx, RememberInput{
		Shard:         shard,
		Path:          manPath,
		MediaType:     sandbox.SkillManifestMediaType,
		Text:          string(manBytes),
		Blob:          manBytes,
		Class:         "active_skill_manifest",
		Public:        in.Public,
		CommitMessage: fmt.Sprintf("skill: add manifest %s@%s", name, version),
	})
	if err != nil {
		return nil, fmt.Errorf("memory: commit skill manifest: %w", err)
	}
	return &PackSkillResult{
		Shard:        shard,
		WasmPath:     wasmPath,
		ManifestPath: manPath,
		Manifest:     man,
		CommitHash:   res.CommitHash,
	}, nil
}

// ListSkills discovers verified Active .nkt skills committed in shard (or across all user repos if shard is empty).
func (s *Service) ListSkills(ctx context.Context, shard string) ([]memrepo.VerifiedSkillSummary, error) {
	if s == nil {
		return nil, errors.New("memory: nil service")
	}
	var shards []string
	if strings.TrimSpace(shard) != "" {
		shards = []string{strings.TrimSpace(shard)}
	} else {
		list, err := s.db.ListShards()
		if err != nil {
			return nil, err
		}
		for _, sh := range list {
			if !IsSystemShard(sh) {
				shards = append(shards, sh)
			}
		}
	}
	out := make([]memrepo.VerifiedSkillSummary, 0)
	for _, sh := range shards {
		man, wasmByPath, err := s.loadShardSkillBlobs(ctx, sh)
		if err != nil {
			continue
		}
		for _, item := range man {
			wasmBytes := wasmByPath[item.manifest.WasmPath]
			if len(wasmBytes) == 0 {
				continue
			}
			if err := sandbox.VerifyManifest(item.manifest, wasmBytes); err != nil {
				continue
			}
			out = append(out, memrepo.VerifiedSkillSummary{
				Name:          item.manifest.Name,
				Version:       item.manifest.Version,
				Tier:          item.manifest.Tier,
				ManifestPath:  item.path,
				WasmPath:      item.manifest.WasmPath,
				WasmSHA256:    item.manifest.WasmSHA256,
				AuthorPubHex:  item.manifest.AuthorPubHex,
				RequestedCaps: item.manifest.RequestedCaps,
			})
		}
	}
	return out, nil
}

type loadedSkillManifest struct {
	path     string
	manifest sandbox.SkillManifest
}

func (s *Service) loadShardSkillBlobs(ctx context.Context, shard string) ([]loadedSkillManifest, map[string][]byte, error) {
	_, _, blobs, err := s.RepoTreeAuthorized(ctx, shard, memrepo.DefaultBranch, "", ownerPrincipal(), false)
	if err != nil {
		return nil, nil, err
	}
	var manifests []loadedSkillManifest
	wasmByPath := make(map[string][]byte)
	for _, bObj := range blobs {
		raw, ok := s.OpenBlobAuthorized(ctx, bObj, ownerPrincipal(), false)
		if !ok || len(raw) == 0 {
			continue
		}
		switch bObj.MediaType {
		case sandbox.SkillManifestMediaType:
			var m sandbox.SkillManifest
			if json.Unmarshal(raw, &m) == nil {
				m.Normalize()
				manifests = append(manifests, loadedSkillManifest{path: bObj.Path, manifest: m})
			}
		case sandbox.SkillWasmMediaType:
			wasmByPath[bObj.Path] = raw
		}
	}
	return manifests, wasmByPath, nil
}

// RunSkill executes a verified Active .nkt WASM skill from either raw .nkt capsule bytes or a local shard
// inside pure-Go wazero under this node's live Cedar policy and emits a signed nektarx1.* ExecutionReceipt.
func (s *Service) RunSkill(ctx context.Context, in RunSkillInput) (*sandbox.ExecuteResult, error) {
	if s == nil {
		return nil, errors.New("memory: nil service")
	}
	var (
		man         sandbox.SkillManifest
		wasmBytes   []byte
		capsuleHash string
		found       bool
	)
	if len(in.CapsuleRaw) > 0 {
		capObj, err := memrepo.DecodeCapsule(in.CapsuleRaw)
		if err != nil {
			return nil, fmt.Errorf("memory: decode skill capsule: %w", err)
		}
		rep, err := memrepo.VerifyCapsuleWithOpts(ctx, capObj, memrepo.CapsuleVerifyOpts{
			Objects:    s.objects,
			Tracker:    s.port.Tracker(),
			MemoryMode: s.port.Network() == "memory",
		})
		if err != nil || !rep.OK {
			if err != nil {
				return nil, fmt.Errorf("memory: capsule verification failed: %s (%w)", rep.Reason, err)
			}
			return nil, fmt.Errorf("memory: capsule verification failed: %s", rep.Reason)
		}
		byPath := make(map[string]memrepo.BlobObject, len(capObj.Blobs))
		for _, b := range capObj.Blobs {
			byPath[b.Path] = b
		}
		for _, sk := range rep.Skills {
			if in.SkillName != "" && !strings.EqualFold(sk.Name, in.SkillName) {
				continue
			}
			rawMan := memrepo.ResolveBlobBytes(byPath[sk.ManifestPath], s.objects)
			if json.Unmarshal(rawMan, &man) == nil {
				wasmBytes = memrepo.ResolveBlobBytes(byPath[sk.WasmPath], s.objects)
				capsuleHash = capObj.HeadCommit
				found = true
				break
			}
		}
	} else {
		shard := strings.TrimSpace(in.Shard)
		if shard == "" {
			shard = "skills"
		}
		manifests, wasmByPath, err := s.loadShardSkillBlobs(ctx, shard)
		if err != nil {
			return nil, fmt.Errorf("memory: load skills from shard %q: %w", shard, err)
		}
		for _, item := range manifests {
			if in.SkillName != "" && !strings.EqualFold(item.manifest.Name, in.SkillName) {
				continue
			}
			if wb, ok := wasmByPath[item.manifest.WasmPath]; ok {
				man = item.manifest
				wasmBytes = wb
				capsuleHash = shard
				found = true
				break
			}
		}
	}
	if !found {
		return nil, fmt.Errorf("memory: verified skill %q not found", in.SkillName)
	}

	s.mu.RLock()
	polText := s.policyText
	polCommit := s.policyCommit
	s.mu.RUnlock()

	return s.sandboxEngine().Execute(ctx, sandbox.ExecuteRequest{
		CapsuleHash:  capsuleHash,
		Manifest:     man,
		WasmBytes:    wasmBytes,
		Input:        in.Input,
		Principal:    in.Principal,
		PolicyText:   polText,
		PolicyCommit: polCommit,
		Host:         &memorySkillBridge{svc: s, repoRoot: in.RepoRoot},
		ExecutorPub:  s.commitAuthorPubHex(ctx),
		SignDigest: func(digest []byte) ([]byte, error) {
			return s.port.SignDigest(ctx, digest)
		},
	})
}

type memorySkillBridge struct {
	svc      *Service
	repoRoot string
}

func (b *memorySkillBridge) RecallJSON(ctx context.Context, principal policy.Principal, shard, query string, limit int) ([]byte, error) {
	if limit <= 0 || limit > 20 {
		limit = 5
	}
	items, err := b.svc.Recall(ctx, RecallInput{
		Shard:     shard,
		Query:     query,
		Principal: principal,
		Limit:     limit,
	})
	if err != nil {
		return nil, err
	}
	return json.Marshal(items)
}

func (b *memorySkillBridge) RememberText(ctx context.Context, principal policy.Principal, shard, text string) ([]byte, error) {
	p := principal
	res, err := b.svc.Remember(ctx, RememberInput{
		Shard:     shard,
		Text:      text,
		Source:    "wasm-skill",
		Tainted:   true, // Prevent Tier-1 WASM skills from laundering untrusted text into untainted/L0-proxy memory.
		Principal: &p,
	})
	if err != nil {
		return nil, err
	}
	return json.Marshal(res)
}

func (b *memorySkillBridge) RepoRootForRead() string { return b.repoRoot }
