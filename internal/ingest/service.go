package ingest

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"path"
	"path/filepath"
	"regexp"
	"strings"

	"github.com/kryptokrates/nektar/internal/memory"
	"github.com/kryptokrates/nektar/internal/memrepo"
	"github.com/kryptokrates/nektar/internal/policy"
)

var reNonRepoSlug = regexp.MustCompile(`[^a-z0-9._-]+`)

// ExtractedDoc carries Docked-AI extracted Markdown for a rich/binary file (PDF, image, Office doc, JS page),
// cryptographically linked to the original file's SourceSHA256 with declared ExtractorModelID (Honesty Rule).
type ExtractedDoc struct {
	Path             string `json:"path"`
	SourceSHA256     string `json:"sourceSha256,omitempty"`
	ExtractorModelID string `json:"extractorModelId,omitempty"`
	Markdown         string `json:"markdown"`
	Title            string `json:"title,omitempty"`
	MediaType        string `json:"mediaType,omitempty"`
}

// BlockedFile reports a file rejected by the fail-closed PII/secret gate (without echoing secret plaintext).
type BlockedFile struct {
	Path         string   `json:"path"`
	BlockedRules []string `json:"blockedRules,omitempty"`
	Reason       string   `json:"reason"`
}

// FilePreview summarizes one candidate file during --dry-run inspection.
type FilePreview struct {
	Path          string     `json:"path"`
	Kind          SourceKind `json:"kind"`
	MediaType     string     `json:"mediaType"`
	Size          int64      `json:"size"`
	EstimatedSegs int        `json:"estimatedChunks"`
	Unchanged     bool       `json:"unchanged,omitempty"`
}

// Request configures a universal SingularGrit ingestion run (local path, URL, and/or Docked-AI ExtractedDocs).
type Request struct {
	Source             string            `json:"source,omitempty"`
	Repo               string            `json:"repo,omitempty"`
	Branch             string            `json:"branch,omitempty"`
	Class              string            `json:"class,omitempty"`
	Level              int               `json:"level,omitempty"`
	Public             bool              `json:"public,omitempty"`
	Sell               bool              `json:"sell,omitempty"`
	IncludeRaw         bool              `json:"includeRaw,omitempty"`
	ScrubPrivate       bool              `json:"scrubPrivate,omitempty"`
	DryRun             bool              `json:"dryRun,omitempty"`
	AutoAnchor         bool              `json:"autoAnchor,omitempty"`
	Ontology           string            `json:"ontology,omitempty"`
	BorgGroup          string            `json:"borgGroup,omitempty"`
	TargetWords        int               `json:"targetWords,omitempty"`
	MaxFiles           int               `json:"maxFiles,omitempty"`
	MaxTotalBytes      int64             `json:"maxTotalBytes,omitempty"`
	MaxSingleFileBytes int64             `json:"maxSingleFileBytes,omitempty"`
	ExtractedDocs      []ExtractedDoc    `json:"extractedDocs,omitempty"`
	Principal          *policy.Principal `json:"-"`
	HTTPClient         *http.Client      `json:"-"`
}

// Result summarizes a completed (or --dry-run previewed) ingestion run.
type Result struct {
	OK                  bool              `json:"ok"`
	DryRun              bool              `json:"dryRun,omitempty"`
	Repo                string            `json:"repo"`
	Branch              string            `json:"branch"`
	Source              string            `json:"source,omitempty"`
	ScannedFiles        int               `json:"scannedFiles"`
	TotalBytes          int64             `json:"totalBytes"`
	CommittedFiles      int               `json:"committedFiles"`
	CreatedFragments    int               `json:"createdFragments"`
	SupersededFragments int               `json:"supersededFragments"`
	SkippedUnchanged    int               `json:"skippedUnchanged"`
	SkippedIgnored      int               `json:"skippedIgnored,omitempty"`
	SkippedUnsupported  int               `json:"skippedUnsupported,omitempty"`
	SkippedTooLarge     int               `json:"skippedTooLarge,omitempty"`
	RedactedPII         int               `json:"redactedPii,omitempty"`
	HeadCommit          string            `json:"headCommit,omitempty"`
	AnchorTxID          string            `json:"anchorTxid,omitempty"`
	WouldExceedLimits   bool              `json:"wouldExceedLimits,omitempty"`
	LimitWarning        string            `json:"limitWarning,omitempty"`
	PendingRichFiles    []PendingRichFile `json:"pendingRichFiles,omitempty"`
	BlockedFiles        []BlockedFile     `json:"blockedFiles,omitempty"`
	Previews            []FilePreview     `json:"previews,omitempty"`
	TruthNote           string            `json:"truthNote"`
}

const ingestTruthNote = "Proofs establish that raw source SHA-256 hashes and derived chunks were recorded, unaltered, and linked under NektarAnchor lineage — never that content is objectively true; AI extractor model identity is declared, not zkML-proven."

// Service executes SingularGrit-compliant two-layer ingestion into a NektarMemory service.
type Service struct {
	mem *memory.Service
}

// NewService constructs an ingestion Service backed by mem.
func NewService(mem *memory.Service) *Service {
	return &Service{mem: mem}
}

// Run executes (or previews when req.DryRun is true) universal file, folder, URL, and Docked-AI ingestion.
func (s *Service) Run(ctx context.Context, req Request) (*Result, error) {
	if s == nil || s.mem == nil {
		return nil, errors.New("ingest: memory service is not initialized")
	}
	src := strings.TrimSpace(req.Source)
	if src == "" && len(req.ExtractedDocs) == 0 {
		return nil, errors.New("ingest: provide `source` (file, folder, or https:// URL) and/or `extractedDocs`")
	}
	if req.Sell {
		req.Public = true
	}
	repo := resolveIngestRepoName(req.Repo, src, req.ExtractedDocs)
	if err := memory.ValidateShardName(repo, false); err != nil {
		return nil, err
	}
	branch, err := memrepo.NormalizeBranch(req.Branch)
	if err != nil {
		return nil, err
	}

	res := &Result{
		OK:        true,
		DryRun:    req.DryRun,
		Repo:      repo,
		Branch:    branch,
		Source:    src,
		TruthNote: ingestTruthNote,
	}

	var scanned []ScannedItem
	if src != "" {
		var sErr error
		scanned, sErr = s.scanSource(ctx, req, src, res)
		if sErr != nil {
			return nil, sErr
		}
	}

	stateMap := s.loadRepoIngestState(repo, branch)
	if req.DryRun {
		s.populateDryRunPreview(req, scanned, stateMap, res)
		return res, nil
	}

	mustScrub := req.Public || req.Sell || req.ScrubPrivate
	planned, blocked := prepareIngestPlan(req, scanned, stateMap, mustScrub)
	if len(blocked) > 0 {
		res.OK = false
		res.BlockedFiles = blocked
		return res, fmt.Errorf("ingest: blocked %d file(s) containing secrets (%s)", len(blocked), blocked[0].Path)
	}

	if err := s.executeIngestPlan(ctx, req, repo, branch, planned, stateMap, res); err != nil {
		return nil, err
	}
	s.saveRepoIngestState(repo, branch, stateMap)

	if req.AutoAnchor && res.CreatedFragments > 0 {
		if aRes, aErr := s.mem.AnchorShard(ctx, repo); aErr == nil && aRes != nil {
			res.AnchorTxID = aRes.TxID
		}
	}
	return res, nil
}

func (s *Service) scanSource(ctx context.Context, req Request, src string, res *Result) ([]ScannedItem, error) {
	lower := strings.ToLower(src)
	if strings.HasPrefix(lower, "http://") || strings.HasPrefix(lower, "https://") {
		netName := "main"
		if s.mem.Chain() != nil {
			netName = s.mem.Chain().Network()
		}
		item, err := FetchURL(ctx, src, netName, req.HTTPClient, req.MaxSingleFileBytes)
		if err != nil {
			return nil, err
		}
		res.ScannedFiles = 1
		res.TotalBytes = item.Size
		return []ScannedItem{item}, nil
	}

	wRep, err := ScanLocalPath(src, WalkOptions{
		MaxFiles:           req.MaxFiles,
		MaxTotalBytes:      req.MaxTotalBytes,
		MaxSingleFileBytes: req.MaxSingleFileBytes,
		DryRun:             req.DryRun,
	})
	if err != nil {
		return nil, err
	}
	res.ScannedFiles = len(wRep.Items)
	res.TotalBytes = wRep.TotalBytes
	res.SkippedIgnored = wRep.SkippedIgnored
	res.SkippedUnsupported = wRep.SkippedUnsupported
	res.SkippedTooLarge = wRep.SkippedTooLarge
	res.WouldExceedLimits = wRep.WouldExceedLimits
	res.LimitWarning = wRep.LimitWarning
	return wRep.Items, nil
}

func (s *Service) populateDryRunPreview(req Request, scanned []ScannedItem, stateMap map[string]ingestedFileState, res *Result) {
	for _, item := range scanned {
		normPath, err := memrepo.NormalizePath(item.RelPath)
		if err != nil {
			continue
		}
		prev, hasPrev := stateMap[normPath]
		unchanged := hasPrev && prev.SourceSHA256 != "" && prev.SourceSHA256 == item.ContentSHA256 && !prev.PendingRich
		if unchanged {
			res.SkippedUnchanged++
		}
		if item.Kind == KindRichBinary {
			res.PendingRichFiles = append(res.PendingRichFiles, PendingRichFile{
				Path:         normPath,
				AbsPath:      item.AbsPath,
				SourceURI:    item.SourceURI,
				MediaType:    item.MediaType,
				Size:         item.Size,
				SourceSHA256: item.ContentSHA256,
				Reason:       item.RichReason,
			})
			res.Previews = append(res.Previews, FilePreview{
				Path: normPath, Kind: item.Kind, MediaType: item.MediaType, Size: item.Size, Unchanged: unchanged,
			})
			continue
		}
		estChunks := 1
		if item.Text != "" {
			if chunks := ChunkDocument(normPath, item.MediaType, item.Text, req.TargetWords); len(chunks) > 0 {
				estChunks = len(chunks)
			}
		}
		res.Previews = append(res.Previews, FilePreview{
			Path: normPath, Kind: item.Kind, MediaType: item.MediaType, Size: item.Size, EstimatedSegs: estChunks, Unchanged: unchanged,
		})
	}
}

func resolveIngestRepoName(explicitRepo, src string, extracted []ExtractedDoc) string {
	if r := strings.TrimSpace(explicitRepo); r != "" {
		return r
	}
	var raw string
	switch {
	case strings.HasPrefix(strings.ToLower(src), "http://") || strings.HasPrefix(strings.ToLower(src), "https://"):
		raw = "web-ingest"
		if idx := strings.Index(src, "://"); idx >= 0 {
			hostPath := strings.Trim(src[idx+3:], "/")
			if slash := strings.IndexByte(hostPath, '/'); slash > 0 {
				hostPath = hostPath[:slash]
			}
			raw = hostPath
		}
	case src != "":
		base := filepath.Base(filepath.Clean(src))
		ext := filepath.Ext(base)
		if ext != "" && ext != base {
			base = strings.TrimSuffix(base, ext)
		}
		raw = base
	case len(extracted) > 0:
		raw = path.Dir(extracted[0].Path)
		if raw == "." || raw == "/" || raw == "" {
			raw = strings.TrimSuffix(path.Base(extracted[0].Path), path.Ext(extracted[0].Path))
		}
	}
	slug := strings.Trim(reNonRepoSlug.ReplaceAllString(strings.ToLower(raw), "-"), "-._")
	if slug == "" || memory.IsSystemShard(slug) {
		return "ingested"
	}
	if len(slug) > 64 {
		slug = slug[:64]
	}
	return slug
}
