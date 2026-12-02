package codeindex

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"unicode/utf8"

	git "github.com/go-git/go-git/v5"
	"github.com/go-git/go-git/v5/plumbing"
	"github.com/go-git/go-git/v5/plumbing/format/gitignore"
	"github.com/go-git/go-git/v5/plumbing/object"

	"github.com/kryptokrates/nektar/internal/policy"
)

const (
	// MaxIndexedFileBytes caps individual source files indexed into the workspace shard.
	MaxIndexedFileBytes = 256 << 10 // 256 KiB
	// DefaultMaxFilesPerRepo caps Day-1 auto-indexing so huge monorepos stay fast & bounded.
	DefaultMaxFilesPerRepo = 2000
	// DefaultRecentCommits caps how many recent git commits are summarized on Day-1 boot.
	DefaultRecentCommits = 25
)

var nonSlugRe = regexp.MustCompile(`[^a-z0-9-]+`)

// RepoInfo identifies a discovered local git repository and its deterministic private shard name.
type RepoInfo struct {
	RepoID     string `json:"repoId"`
	RootPath   string `json:"rootPath"`
	Shard      string `json:"shard"`
	HeadCommit string `json:"headCommit"`
}

// ScannedFile holds one scrubbed, gitignore-filtered source file ready for AST indexing.
type ScannedFile struct {
	RelPath  string
	Language string
	Symbols  []Symbol
}

// CommitSummary holds one scrubbed recent git commit summary for Day-1 repo context.
type CommitSummary struct {
	Hash      string
	Author    string
	Timestamp int64
	Message   string
	Files     []string
}

var defaultExcludedDirs = map[string]bool{
	".git":         true,
	"node_modules": true,
	"vendor":       true,
	"dist":         true,
	"build":        true,
	"target":       true,
	".next":        true,
	".venv":        true,
	"__pycache__":  true,
	".nektar":      true,
}

// DiscoverRepo walks upward from dir to locate the nearest git repository root and computes
// its deterministic RepoID and private local-only memory name (`code-<slug>-<8hex>`).
func DiscoverRepo(dir string) (RepoInfo, bool, error) {
	if strings.TrimSpace(dir) == "" {
		return RepoInfo{}, false, nil
	}
	abs, err := filepath.Abs(dir)
	if err != nil {
		return RepoInfo{}, false, err
	}
	repo, root, err := openGitRepoUpward(abs)
	if err != nil {
		if errors.Is(err, git.ErrRepositoryNotExists) {
			return RepoInfo{}, false, nil
		}
		return RepoInfo{}, false, err
	}
	headSHA := ""
	if headRef, hErr := repo.Head(); hErr == nil && headRef != nil {
		headSHA = headRef.Hash().String()
	}
	cleanRoot := filepath.Clean(root)
	idSum := sha256.Sum256([]byte(strings.ToLower(filepath.ToSlash(cleanRoot))))
	repoID := hex.EncodeToString(idSum[:16])
	slug := sanitizeRepoSlug(filepath.Base(cleanRoot))
	shard := fmt.Sprintf("code-%s-%s", slug, repoID[:8])
	return RepoInfo{
		RepoID:     repoID,
		RootPath:   cleanRoot,
		Shard:      shard,
		HeadCommit: headSHA,
	}, true, nil
}

func openGitRepoUpward(start string) (*git.Repository, string, error) {
	cur := start
	for {
		repo, err := git.PlainOpen(cur)
		if err == nil {
			return repo, cur, nil
		}
		if !errors.Is(err, git.ErrRepositoryNotExists) {
			return nil, "", err
		}
		parent := filepath.Dir(cur)
		if parent == cur {
			return nil, "", git.ErrRepositoryNotExists
		}
		cur = parent
	}
}

func sanitizeRepoSlug(name string) string {
	low := strings.ToLower(strings.TrimSpace(name))
	low = nonSlugRe.ReplaceAllString(low, "-")
	low = strings.Trim(low, "-")
	if low == "" {
		return "workspace"
	}
	if len(low) > 24 {
		low = strings.Trim(low[:24], "-")
	}
	return low
}

// LoadGitIgnoreMatcher loads repository `.gitignore` patterns from rootPath.
func LoadGitIgnoreMatcher(rootPath string) gitignore.Matcher {
	var patterns []gitignore.Pattern
	if b, err := os.ReadFile(filepath.Join(rootPath, ".gitignore")); err == nil {
		for line := range strings.SplitSeq(string(b), "\n") {
			line = strings.TrimRight(line, "\r")
			if strings.TrimSpace(line) == "" || strings.HasPrefix(strings.TrimSpace(line), "#") {
				continue
			}
			patterns = append(patterns, gitignore.ParsePattern(line, nil))
		}
	}
	if len(patterns) == 0 {
		return nil
	}
	return gitignore.NewMatcher(patterns)
}

// ScanRepoFiles walks rootPath honoring `.gitignore`, directory exclusions, size/binary caps,
// and parses symbols with pure-Go gotreesitter while fail-closed secret scrubbing via policy.Scrub.
func ScanRepoFiles(rootPath string, maxFiles int) ([]ScannedFile, int, error) {
	if maxFiles <= 0 {
		maxFiles = DefaultMaxFilesPerRepo
	}
	matcher := LoadGitIgnoreMatcher(rootPath)
	var (
		out         []ScannedFile
		blockedCnt  int
		scannedFile int
	)
	err := filepath.WalkDir(rootPath, func(path string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return nil //nolint:nilerr // skip unreadable paths while walking repo
		}
		rel, rErr := filepath.Rel(rootPath, path)
		if rErr != nil || rel == "." {
			return nil //nolint:nilerr // skip paths outside root
		}
		relSlash := filepath.ToSlash(rel)
		parts := strings.Split(relSlash, "/")
		if d.IsDir() {
			if defaultExcludedDirs[d.Name()] || strings.HasPrefix(d.Name(), ".") && d.Name() != "." {
				return filepath.SkipDir
			}
			if matcher != nil && matcher.Match(parts, true) {
				return filepath.SkipDir
			}
			return nil
		}
		if scannedFile >= maxFiles {
			return filepath.SkipAll
		}
		if isSensitiveFilename(d.Name()) {
			blockedCnt++
			return nil
		}
		if matcher != nil && matcher.Match(parts, false) {
			return nil
		}
		info, iErr := d.Info()
		if iErr != nil || !info.Mode().IsRegular() || info.Size() == 0 || info.Size() > MaxIndexedFileBytes {
			return nil //nolint:nilerr // skip vanished or oversized files
		}
		raw, readErr := os.ReadFile(path)
		if readErr != nil || isLikelyBinary(raw) {
			return nil //nolint:nilerr // skip unreadable or binary files
		}
		// Fail-closed secret gate on file content before parsing/indexing.
		scrub := policy.Scrub(string(raw))
		if scrub.Verdict == policy.ScrubBlocked {
			blockedCnt++
			return nil
		}
		scannedFile++
		syms, lang, pErr := ParseFile(relSlash, raw)
		if pErr != nil || len(syms) == 0 {
			return nil //nolint:nilerr // skip unparseable files without aborting scan
		}
		out = append(out, ScannedFile{
			RelPath:  relSlash,
			Language: lang,
			Symbols:  syms,
		})
		return nil
	})
	return out, blockedCnt, err
}

// RecentCommits reads up to maxCommits scrubbed commit summaries from HEAD using go-git.
func RecentCommits(rootPath string, maxCommits int) ([]CommitSummary, error) {
	if maxCommits <= 0 {
		maxCommits = DefaultRecentCommits
	}
	repo, err := git.PlainOpen(rootPath)
	if err != nil {
		return nil, err
	}
	head, err := repo.Head()
	if err != nil {
		return nil, err
	}
	iter, err := repo.Log(&git.LogOptions{From: head.Hash()})
	if err != nil {
		return nil, err
	}
	defer iter.Close()

	var out []CommitSummary
	_ = iter.ForEach(func(c *object.Commit) error {
		if len(out) >= maxCommits {
			return errors.New("stop")
		}
		msg := strings.TrimSpace(c.Message)
		scrub := policy.Scrub(msg)
		if scrub.Verdict == policy.ScrubBlocked {
			return nil
		}
		if scrub.SanitizedText != "" {
			msg = scrub.SanitizedText
		}
		var files []string
		if stats, sErr := c.Stats(); sErr == nil {
			for i, st := range stats {
				if i >= 16 {
					break
				}
				files = append(files, filepath.ToSlash(st.Name))
			}
		}
		out = append(out, CommitSummary{
			Hash:      c.Hash.String(),
			Author:    strings.TrimSpace(c.Author.Name),
			Timestamp: c.Author.When.Unix(),
			Message:   truncateRunes(msg, 320),
			Files:     files,
		})
		return nil
	})
	return out, nil
}

// DiffCommitsChangedFiles returns the set of relative paths modified, added, or deleted
// between oldCommitSHA and newCommitSHA in rootPath via go-git.
func DiffCommitsChangedFiles(rootPath, oldCommitSHA, newCommitSHA string) ([]string, error) {
	repo, err := git.PlainOpen(rootPath)
	if err != nil {
		return nil, err
	}
	newCommit, err := repo.CommitObject(plumbing.NewHash(newCommitSHA))
	if err != nil {
		return nil, err
	}
	newTree, err := newCommit.Tree()
	if err != nil {
		return nil, err
	}
	if strings.TrimSpace(oldCommitSHA) == "" {
		var files []string
		_ = newTree.Files().ForEach(func(f *object.File) error {
			files = append(files, filepath.ToSlash(f.Name))
			return nil
		})
		return files, nil
	}
	oldCommit, err := repo.CommitObject(plumbing.NewHash(oldCommitSHA))
	if err != nil {
		return nil, err
	}
	oldTree, err := oldCommit.Tree()
	if err != nil {
		return nil, err
	}
	changes, err := oldTree.Diff(newTree)
	if err != nil {
		return nil, err
	}
	seen := make(map[string]bool)
	var out []string
	for _, ch := range changes {
		for _, p := range []string{ch.From.Name, ch.To.Name} {
			p = filepath.ToSlash(strings.TrimSpace(p))
			if p != "" && !seen[p] {
				seen[p] = true
				out = append(out, p)
			}
		}
	}
	return out, nil
}

// ReadFileAtCommit loads relPath bytes directly from commitSHA's immutable git tree.
func ReadFileAtCommit(rootPath, commitSHA, relPath string) ([]byte, bool, error) {
	repo, err := git.PlainOpen(rootPath)
	if err != nil {
		return nil, false, err
	}
	c, err := repo.CommitObject(plumbing.NewHash(commitSHA))
	if err != nil {
		return nil, false, err
	}
	f, err := c.File(filepath.ToSlash(relPath))
	if err != nil {
		if errors.Is(err, object.ErrFileNotFound) {
			return nil, false, nil
		}
		return nil, false, err
	}
	if f.Size > MaxIndexedFileBytes {
		return nil, false, nil
	}
	content, err := f.Contents()
	if err != nil {
		return nil, false, err
	}
	return []byte(content), true, nil
}

func isSensitiveFilename(name string) bool {
	low := strings.ToLower(name)
	return low == ".env" || strings.HasPrefix(low, ".env.") ||
		strings.HasSuffix(low, ".pem") || strings.HasSuffix(low, ".key") ||
		strings.HasSuffix(low, ".p12") || strings.HasSuffix(low, ".pfx") ||
		low == "id_rsa" || low == "id_ed25519" || strings.Contains(low, "secret") && strings.HasSuffix(low, ".json")
}

func isLikelyBinary(b []byte) bool {
	sample := b
	if len(sample) > 8192 {
		sample = sample[:8192]
	}
	if bytes.IndexByte(sample, 0) >= 0 {
		return true
	}
	return !utf8.Valid(sample)
}
