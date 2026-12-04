package codeindex

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/kryptokrates/nektar/internal/core"
	"github.com/kryptokrates/nektar/internal/store"
)

// CodeFragmentRequest is a decoupled request emitted by codeindex to commit a local-only
// code-symbol, commit-summary, or AST-drift transition fragment into NektarMemory.
type CodeFragmentRequest struct {
	Shard         string
	Path          string
	Text          string
	Class         string
	Source        string
	CommitMessage string
	SupersedesSeq int64
	Level         int
	Refines       []core.RefinementEdge
	CodePins      []core.CodePinRef
}

// MemoryWriter is implemented by memory.Service so codeindex stays free of circular imports.
type MemoryWriter interface {
	CommitCodeFragment(ctx context.Context, req CodeFragmentRequest) (seq int64, hdp string, leaf string, err error)
}

// BatchMemoryWriter is an optional fast-path implemented by memory.Service that commits a slice
// of codeindex fragments in chunked SQLite WAL transactions (eliminating per-symbol fsync stalls).
type BatchMemoryWriter interface {
	CommitCodeFragmentsBatch(ctx context.Context, shard string, reqs []CodeFragmentRequest) ([]int64, error)
}

// IndexStats summarizes one repository indexing pass.
type IndexStats struct {
	RepoID          string `json:"repoId"`
	RootPath        string `json:"rootPath"`
	Shard           string `json:"shard"`
	HeadCommit      string `json:"headCommit"`
	FilesIndexed    int    `json:"filesIndexed"`
	SymbolsIndexed  int    `json:"symbolsIndexed"`
	CommitsIndexed  int    `json:"commitsIndexed"`
	SecretsBlocked  int    `json:"secretsBlocked"`
	DriftedPins     int    `json:"driftedPins"`
	ElapsedMs       int64  `json:"elapsedMs"`
}

// IndexRepo discovers, scans, scrubs, AST-parses, and commits a local git repository into its
// private local-only shard (`repo-<slug>-<hash>`), registering it in watched_repos & fragment_ast_pins.
func IndexRepo(ctx context.Context, db *store.DB, writer MemoryWriter, dir string, maxFiles int) (*IndexStats, error) {
	start := time.Now()
	info, ok, err := DiscoverRepo(dir)
	if err != nil {
		return nil, fmt.Errorf("codeindex: discover repo: %w", err)
	}
	if !ok {
		return nil, fmt.Errorf("codeindex: %q is not inside a git repository", dir)
	}

	// Preserve existing watched shard name (e.g. legacy repo-* shards) and skip redundant work at identical HEAD.
	if existing, found, gErr := db.GetWatchedRepo(info.RepoID); gErr == nil && found {
		if existing.Shard != "" {
			info.Shard = existing.Shard
		}
		if existing.HeadCommit != "" && existing.HeadCommit == info.HeadCommit {
			return &IndexStats{
				RepoID:     info.RepoID,
				RootPath:   info.RootPath,
				Shard:      info.Shard,
				HeadCommit: info.HeadCommit,
				ElapsedMs:  time.Since(start).Milliseconds(),
			}, nil
		}
	}

	files, blocked, err := ScanRepoFiles(info.RootPath, maxFiles)
	if err != nil {
		return nil, fmt.Errorf("codeindex: scan repo: %w", err)
	}

	stats := &IndexStats{
		RepoID:         info.RepoID,
		RootPath:       info.RootPath,
		Shard:          info.Shard,
		HeadCommit:     info.HeadCommit,
		FilesIndexed:   len(files),
		SecretsBlocked: blocked,
	}

	var symReqs []CodeFragmentRequest
	var symPins []store.FragmentASTPin
	for _, f := range files {
		if ctx.Err() != nil {
			return stats, ctx.Err()
		}
		for _, sym := range f.Symbols {
			if ctx.Err() != nil {
				return stats, ctx.Err()
			}
			pin := core.CodePinRef{
				RepoID:    info.RepoID,
				CommitSHA: info.HeadCommit,
				RelPath:   sym.RelPath,
				SymbolID:  sym.QualifiedName,
				ASTHash:   sym.ASTHash,
				Language:  sym.Language,
			}
			text := formatSymbolFragmentText(sym, info.HeadCommit)
			symReqs = append(symReqs, CodeFragmentRequest{
				Shard:         info.Shard,
				Path:          fmt.Sprintf("symbols/%s/%s.md", sym.RelPath, sanitizePathToken(sym.QualifiedName)),
				Text:          text,
				Class:         "code_symbol",
				Source:        "codeindex:gotreesitter",
				CommitMessage: fmt.Sprintf("codeindex: %s:%s", sym.RelPath, sym.QualifiedName),
				CodePins:      []core.CodePinRef{pin},
			})
			symPins = append(symPins, store.FragmentASTPin{
				Shard:     info.Shard,
				RepoID:    info.RepoID,
				RelPath:   sym.RelPath,
				SymbolID:  sym.QualifiedName,
				Language:  sym.Language,
				ASTHash:   sym.ASTHash,
				CommitSHA: info.HeadCommit,
				Status:    "active",
			})
		}
	}

	var pinsToSave []store.FragmentASTPin
	if bw, ok := writer.(BatchMemoryWriter); ok && len(symReqs) > 0 {
		seqs, bErr := bw.CommitCodeFragmentsBatch(ctx, info.Shard, symReqs)
		if bErr != nil && ctx.Err() != nil {
			return stats, ctx.Err()
		}
		for i, seq := range seqs {
			if seq <= 0 || i >= len(symPins) {
				continue
			}
			stats.SymbolsIndexed++
			p := symPins[i]
			p.Seq = seq
			pinsToSave = append(pinsToSave, p)
		}
	} else {
		for i, req := range symReqs {
			if ctx.Err() != nil {
				return stats, ctx.Err()
			}
			seq, _, _, cErr := writer.CommitCodeFragment(ctx, req)
			if cErr != nil {
				continue
			}
			stats.SymbolsIndexed++
			p := symPins[i]
			p.Seq = seq
			pinsToSave = append(pinsToSave, p)
		}
	}

	if len(pinsToSave) > 0 {
		if err := db.UpsertFragmentASTPins(pinsToSave); err != nil {
			return stats, fmt.Errorf("codeindex: save ast pins: %w", err)
		}
	}

	if commits, cErr := RecentCommits(info.RootPath, DefaultRecentCommits); cErr == nil && len(commits) > 0 {
		var cmReqs []CodeFragmentRequest
		for _, cm := range commits {
			cmReqs = append(cmReqs, CodeFragmentRequest{
				Shard:         info.Shard,
				Path:          fmt.Sprintf("commits/%s.md", cm.Hash[:min(12, len(cm.Hash))]),
				Text:          formatCommitSummaryText(cm),
				Class:         "git_commit",
				Source:        "codeindex:go-git",
				CommitMessage: fmt.Sprintf("codeindex: commit %s", cm.Hash[:min(12, len(cm.Hash))]),
			})
		}
		if bw, ok := writer.(BatchMemoryWriter); ok {
			if seqs, bErr := bw.CommitCodeFragmentsBatch(ctx, info.Shard, cmReqs); bErr == nil {
				for _, seq := range seqs {
					if seq > 0 {
						stats.CommitsIndexed++
					}
				}
			}
		} else {
			for _, req := range cmReqs {
				if ctx.Err() != nil {
					break
				}
				if _, _, _, wErr := writer.CommitCodeFragment(ctx, req); wErr == nil {
					stats.CommitsIndexed++
				}
			}
		}
	}

	if err := db.UpsertWatchedRepo(store.WatchedRepo{
		RepoID:        info.RepoID,
		RootPath:      info.RootPath,
		Shard:         info.Shard,
		HeadCommit:    info.HeadCommit,
		LastIndexedAt: time.Now().Unix(),
		AutoWatch:     true,
	}); err != nil {
		return stats, fmt.Errorf("codeindex: save watched repo: %w", err)
	}

	stats.ElapsedMs = time.Since(start).Milliseconds()
	return stats, nil
}

func formatSymbolFragmentText(sym Symbol, commitSHA string) string {
	shortSHA := commitSHA
	if len(shortSHA) > 12 {
		shortSHA = shortSHA[:12]
	}
	var b strings.Builder
	fmt.Fprintf(&b, "[%s %s] %s in %s (lines %d-%d, commit %s)\n", sym.Language, sym.Kind, sym.QualifiedName, sym.RelPath, sym.StartLine, sym.EndLine, shortSHA)
	if sym.Signature != "" {
		fmt.Fprintf(&b, "Signature: %s\n", sym.Signature)
	}
	if sym.Snippet != "" && sym.Snippet != sym.Signature {
		fmt.Fprintf(&b, "Code:\n%s", sym.Snippet)
	}
	return b.String()
}

func formatCommitSummaryText(cm CommitSummary) string {
	shortSHA := cm.Hash
	if len(shortSHA) > 12 {
		shortSHA = shortSHA[:12]
	}
	var b strings.Builder
	fmt.Fprintf(&b, "Git commit %s (%s): %s", shortSHA, cm.Author, cm.Message)
	if len(cm.Files) > 0 {
		fmt.Fprintf(&b, "\nFiles: %s", strings.Join(cm.Files, ", "))
	}
	return b.String()
}

func sanitizePathToken(s string) string {
	s = strings.ReplaceAll(s, "/", "_")
	s = strings.ReplaceAll(s, "\\", "_")
	s = strings.ReplaceAll(s, " ", "_")
	s = strings.ReplaceAll(s, ":", "_")
	if len(s) > 64 {
		s = s[:64]
	}
	return s
}
