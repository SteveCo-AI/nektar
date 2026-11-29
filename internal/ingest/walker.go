package ingest

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"sort"
	"strings"
	"unicode/utf8"
)

const (
	// DefaultMaxFiles guards against accidentally blasting a huge monorepo without --dry-run or -max-files.
	DefaultMaxFiles = 500
	// DefaultMaxTotalBytes caps total scanned payload bytes per ingest batch (128 MiB) unless overridden.
	DefaultMaxTotalBytes = int64(128 << 20)
	// DefaultMaxSingleFileBytes caps individual file size (32 MiB) unless overridden.
	DefaultMaxSingleFileBytes = int64(32 << 20)
	// dryRunSafetyFileCeiling bounds --dry-run directory walks on giant filesystems.
	dryRunSafetyFileCeiling = 25000
)

// ErrBlastLimitExceeded indicates a directory scan exceeded MaxFiles or MaxTotalBytes without DryRun.
var ErrBlastLimitExceeded = errors.New("ingest: directory exceeds safety blast limits")

// SourceKind classifies how an input source is processed.
type SourceKind string

const (
	KindUTF8       SourceKind = "utf8"
	KindStaticHTML SourceKind = "html"
	KindRichBinary SourceKind = "rich_binary"
)

// ScannedItem represents one local file or fetched URL ready for chunking or Docked-AI extraction.
type ScannedItem struct {
	RelPath       string     `json:"path"`
	AbsPath       string     `json:"absPath,omitempty"`
	SourceURI     string     `json:"sourceUri,omitempty"`
	Kind          SourceKind `json:"kind"`
	MediaType     string     `json:"mediaType"`
	Size          int64      `json:"size"`
	ContentSHA256 string     `json:"contentSha256"`
	RawBytes      []byte     `json:"-"`
	Text          string     `json:"-"`
	Title         string     `json:"title,omitempty"`
	RichReason    string     `json:"richReason,omitempty"`
}

// PendingRichFile describes a non-UTF-8 / rich document (PDF, image, Office doc, JS-shell URL)
// queued for native multimodal extraction by the Docked AI.
type PendingRichFile struct {
	Path          string `json:"path"`
	AbsPath       string `json:"absPath,omitempty"`
	SourceURI     string `json:"sourceUri,omitempty"`
	MediaType     string `json:"mediaType"`
	Size          int64  `json:"size"`
	SourceSHA256  string `json:"sourceSha256"`
	Reason        string `json:"reason,omitempty"`
	TreeCommitted bool   `json:"treeCommitted,omitempty"`
}

// WalkOptions configures filesystem scanning and monorepo blast protection.
type WalkOptions struct {
	MaxFiles           int
	MaxTotalBytes      int64
	MaxSingleFileBytes int64
	DryRun             bool
}

// WalkReport summarizes a local file or directory scan.
type WalkReport struct {
	Items              []ScannedItem
	SkippedIgnored     int
	SkippedUnsupported int
	SkippedTooLarge    int
	TotalBytes         int64
	WouldExceedLimits  bool
	LimitWarning       string
}

var defaultIgnoredDirs = map[string]bool{
	".git": true, ".hg": true, ".svn": true, "node_modules": true, "vendor": true,
	".venv": true, "venv": true, "__pycache__": true, "dist": true, "build": true,
	"target": true, ".next": true, ".nuxt": true, ".cache": true, ".idea": true,
	".vscode": true, ".obsidian": true, ".trash": true, "coverage": true,
}

var defaultIgnoredFiles = map[string]bool{
	"package-lock.json": true, "pnpm-lock.yaml": true, "yarn.lock": true,
	"bun.lockb": true, "go.sum": true, "cargo.lock": true, "poetry.lock": true,
	".ds_store": true, "thumbs.db": true,
}

var richBinaryExts = map[string]string{
	".pdf":  "application/pdf",
	".png":  "image/png",
	".jpg":  "image/jpeg",
	".jpeg": "image/jpeg",
	".webp": "image/webp",
	".gif":  "image/gif",
	".docx": "application/vnd.openxmlformats-officedocument.wordprocessingml.document",
	".xlsx": "application/vnd.openxmlformats-officedocument.spreadsheetml.sheet",
	".pptx": "application/vnd.openxmlformats-officedocument.presentationml.presentation",
	".epub": "application/epub+zip",
	".odt":  "application/vnd.oasis.opendocument.text",
	".rtf":  "application/rtf",
}

var skippedBinaryExts = map[string]bool{
	".nkt": true, ".sqlite": true, ".sqlite3": true, ".db": true, ".wal": true, ".shm": true,
	".exe": true, ".dll": true, ".so": true, ".dylib": true, ".o": true, ".a": true, ".wasm": true,
	".zip": true, ".tar": true, ".gz": true, ".tgz": true, ".bz2": true, ".xz": true, ".7z": true,
	".jar": true, ".pyc": true, ".class": true, ".bin": true, ".dat": true, ".safetensors": true,
	".onnx": true, ".gguf": true, ".pt": true, ".mp4": true, ".mov": true, ".avi": true, ".mkv": true,
	".mp3": true, ".wav": true, ".flac": true, ".ogg": true, ".woff": true, ".woff2": true, ".ttf": true,
}

// ScanLocalPath walks a single local file or directory, enforcing ignore rules and blast guards.
func ScanLocalPath(target string, opts WalkOptions) (WalkReport, error) {
	normOpts := normalizeWalkOptions(opts)
	absTarget, err := filepath.Abs(strings.TrimSpace(target))
	if err != nil {
		return WalkReport{}, fmt.Errorf("ingest: resolve path %q: %w", target, err)
	}
	info, err := os.Lstat(absTarget)
	if err != nil {
		return WalkReport{}, fmt.Errorf("ingest: stat %q: %w", target, err)
	}
	if info.Mode()&os.ModeSymlink != 0 {
		return WalkReport{}, fmt.Errorf("ingest: refusing top-level symlink %q", target)
	}
	if !info.IsDir() {
		item, skippedReason, sErr := scanSingleFile(absTarget, filepath.ToSlash(filepath.Base(absTarget)), info.Size(), normOpts.MaxSingleFileBytes)
		if sErr != nil {
			return WalkReport{}, sErr
		}
		var rep WalkReport
		if skippedReason == "too_large" {
			rep.SkippedTooLarge = 1
			return rep, nil
		}
		if skippedReason != "" {
			rep.SkippedUnsupported = 1
			return rep, nil
		}
		rep.Items = []ScannedItem{item}
		rep.TotalBytes = item.Size
		return rep, nil
	}
	return walkDirectory(absTarget, normOpts)
}

func normalizeWalkOptions(opts WalkOptions) WalkOptions {
	if opts.MaxFiles <= 0 {
		opts.MaxFiles = DefaultMaxFiles
	}
	if opts.MaxTotalBytes <= 0 {
		opts.MaxTotalBytes = DefaultMaxTotalBytes
	}
	if opts.MaxSingleFileBytes <= 0 {
		opts.MaxSingleFileBytes = DefaultMaxSingleFileBytes
	}
	return opts
}

func walkDirectory(root string, opts WalkOptions) (WalkReport, error) {
	ignoreRules := loadIgnorePatterns(root)
	var rep WalkReport

	walkErr := filepath.WalkDir(root, func(curr string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if curr == root {
			return nil
		}
		if d.Type()&os.ModeSymlink != 0 {
			rep.SkippedIgnored++
			if d.IsDir() {
				return filepath.SkipDir
			}
			return nil
		}
		relOS, rErr := filepath.Rel(root, curr)
		if rErr != nil {
			return rErr
		}
		rel := filepath.ToSlash(relOS)
		if shouldIgnoreEntry(rel, d.Name(), d.IsDir(), ignoreRules) {
			rep.SkippedIgnored++
			if d.IsDir() {
				return filepath.SkipDir
			}
			return nil
		}
		if d.IsDir() {
			return nil
		}
		return collectWalkedFile(curr, rel, d, opts, &rep)
	})
	if walkErr != nil {
		return rep, walkErr
	}
	sort.Slice(rep.Items, func(i, j int) bool { return rep.Items[i].RelPath < rep.Items[j].RelPath })
	return rep, nil
}

func collectWalkedFile(curr, rel string, d fs.DirEntry, opts WalkOptions, rep *WalkReport) error {
	fInfo, err := d.Info()
	if err != nil {
		return err
	}
	if !fInfo.Mode().IsRegular() {
		rep.SkippedUnsupported++
		return nil
	}
	nextFiles := len(rep.Items) + 1
	nextBytes := rep.TotalBytes + fInfo.Size()
	if nextFiles > opts.MaxFiles || nextBytes > opts.MaxTotalBytes {
		limitErr := fmt.Errorf(
			"%w: scanned %d files (%s) exceeding cap (%d files / %s); preview with `nektar ingest <path> --dry-run`, add patterns to `.nektarignore`, or raise `-max-files` / `-max-mb`",
			ErrBlastLimitExceeded, nextFiles, humanBytes(nextBytes), opts.MaxFiles, humanBytes(opts.MaxTotalBytes),
		)
		if !opts.DryRun {
			return limitErr
		}
		rep.WouldExceedLimits = true
		if rep.LimitWarning == "" {
			rep.LimitWarning = limitErr.Error()
		}
		if nextFiles > dryRunSafetyFileCeiling {
			return fs.SkipAll
		}
	}

	var item ScannedItem
	var skipped string
	if opts.DryRun && rep.WouldExceedLimits {
		item, skipped = classifyFileHeaderOnly(curr, rel, fInfo.Size(), opts.MaxSingleFileBytes)
	} else {
		var sErr error
		item, skipped, sErr = scanSingleFile(curr, rel, fInfo.Size(), opts.MaxSingleFileBytes)
		if sErr != nil {
			return sErr
		}
	}
	switch skipped {
	case "too_large":
		rep.SkippedTooLarge++
	case "":
		rep.Items = append(rep.Items, item)
		rep.TotalBytes += item.Size
	default:
		rep.SkippedUnsupported++
	}
	return nil
}

func scanSingleFile(absPath, relPath string, size, maxSingleBytes int64) (ScannedItem, string, error) {
	if size == 0 {
		return ScannedItem{}, "empty", nil
	}
	if size > maxSingleBytes {
		return ScannedItem{}, "too_large", nil
	}
	ext := strings.ToLower(path.Ext(relPath))
	if skippedBinaryExts[ext] {
		return ScannedItem{}, "binary_ignored", nil
	}

	raw, err := os.ReadFile(absPath)
	if err != nil {
		return ScannedItem{}, "", fmt.Errorf("ingest: read %q: %w", relPath, err)
	}
	sum := sha256.Sum256(raw)
	shaHex := hex.EncodeToString(sum[:])

	if richMT, isRich := richBinaryExts[ext]; isRich {
		return ScannedItem{
			RelPath:       relPath,
			AbsPath:       absPath,
			Kind:          KindRichBinary,
			MediaType:     richMT,
			Size:          int64(len(raw)),
			ContentSHA256: shaHex,
			RawBytes:      raw,
			RichReason:    "multimodal_binary",
		}, "", nil
	}
	if bytes.IndexByte(raw, 0) >= 0 || !utf8.Valid(raw) {
		return ScannedItem{}, "non_utf8_binary", nil
	}
	mt := inferUTF8MediaType(relPath, ext)
	kind := KindUTF8
	if ext == ".html" || ext == ".htm" || ext == ".xhtml" {
		kind = KindStaticHTML
	}
	return ScannedItem{
		RelPath:       relPath,
		AbsPath:       absPath,
		Kind:          kind,
		MediaType:     mt,
		Size:          int64(len(raw)),
		ContentSHA256: shaHex,
		RawBytes:      raw,
		Text:          string(raw),
	}, "", nil
}

func classifyFileHeaderOnly(absPath, relPath string, size, maxSingleBytes int64) (ScannedItem, string) {
	if size == 0 {
		return ScannedItem{}, "empty"
	}
	if size > maxSingleBytes {
		return ScannedItem{}, "too_large"
	}
	ext := strings.ToLower(path.Ext(relPath))
	if skippedBinaryExts[ext] {
		return ScannedItem{}, "binary_ignored"
	}
	if richMT, isRich := richBinaryExts[ext]; isRich {
		return ScannedItem{RelPath: relPath, AbsPath: absPath, Kind: KindRichBinary, MediaType: richMT, Size: size}, ""
	}
	kind := KindUTF8
	if ext == ".html" || ext == ".htm" || ext == ".xhtml" {
		kind = KindStaticHTML
	}
	return ScannedItem{RelPath: relPath, AbsPath: absPath, Kind: kind, MediaType: inferUTF8MediaType(relPath, ext), Size: size}, ""
}

func loadIgnorePatterns(root string) []string {
	var patterns []string
	for _, fname := range []string{".gitignore", ".nektarignore"} {
		raw, err := os.ReadFile(filepath.Join(root, fname))
		if err != nil {
			continue
		}
		for ln := range strings.SplitSeq(string(raw), "\n") {
			ln = strings.TrimSpace(ln)
			if ln == "" || strings.HasPrefix(ln, "#") || strings.HasPrefix(ln, "!") {
				continue
			}
			patterns = append(patterns, strings.TrimPrefix(ln, "/"))
		}
	}
	return patterns
}

func shouldIgnoreEntry(relPath, baseName string, isDir bool, patterns []string) bool {
	lowerBase := strings.ToLower(baseName)
	if isDir && defaultIgnoredDirs[lowerBase] {
		return true
	}
	if !isDir && (defaultIgnoredFiles[lowerBase] || strings.HasSuffix(lowerBase, ".lock")) {
		return true
	}
	if strings.HasPrefix(lowerBase, ".") && lowerBase != ".env.example" {
		return true
	}
	for _, pat := range patterns {
		cleanPat := strings.TrimSuffix(pat, "/")
		if matched, _ := path.Match(cleanPat, baseName); matched {
			return true
		}
		if matched, _ := path.Match(cleanPat, relPath); matched {
			return true
		}
		if strings.HasPrefix(relPath, cleanPat+"/") || relPath == cleanPat {
			return true
		}
	}
	return false
}

func inferUTF8MediaType(relPath, ext string) string {
	switch ext {
	case ".md", ".mdx", ".markdown":
		return "text/markdown"
	case ".html", ".htm", ".xhtml":
		return "text/html"
	case ".json", ".jsonl":
		return "application/json"
	case ".yaml", ".yml":
		return "application/yaml"
	case ".csv":
		return "text/csv"
	case ".tsv":
		return "text/tab-separated-values"
	case ".go":
		return "text/x-go"
	case ".py":
		return "text/x-python"
	case ".ts", ".tsx", ".js", ".jsx":
		return "text/javascript"
	case ".rs":
		return "text/x-rust"
	default:
		_ = relPath
		return "text/plain"
	}
}

func humanBytes(b int64) string {
	const mib = 1024 * 1024
	if b >= mib {
		return fmt.Sprintf("%.1f MiB", float64(b)/float64(mib))
	}
	if b >= 1024 {
		return fmt.Sprintf("%.1f KiB", float64(b)/1024.0)
	}
	return fmt.Sprintf("%d B", b)
}
