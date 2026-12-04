package memory

import (
	"context"
	"errors"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"runtime"
	"strings"

	"github.com/kryptokrates/nektar/internal/codeindex"
	"github.com/kryptokrates/nektar/internal/store"
)

// StartCodeWatcher initializes and starts the Two-Tier Merkle Automaton workspace watcher
// over all registered watched_repos.
func (s *Service) StartCodeWatcher(parentCtx context.Context) error {
	if s == nil {
		return errors.New("memory: nil service")
	}
	w := codeindex.NewWatcher(s.db, s)
	if err := w.Start(parentCtx); err != nil {
		return err
	}
	s.codeMu.Lock()
	prev := s.codeWatcher
	s.codeWatcher = w
	s.codeMu.Unlock()
	if prev != nil {
		_ = prev.Close()
	}
	return nil
}

func (s *Service) closeCodeWatcher() {
	s.codeMu.Lock()
	w := s.codeWatcher
	s.codeWatcher = nil
	s.codeMu.Unlock()
	if w != nil {
		_ = w.Close()
	}
}

func (s *Service) ensureCodeWatcher() *codeindex.Watcher {
	s.codeMu.RLock()
	w := s.codeWatcher
	s.codeMu.RUnlock()
	if w != nil {
		return w
	}
	s.codeMu.Lock()
	defer s.codeMu.Unlock()
	if s.codeWatcher == nil {
		s.codeWatcher = codeindex.NewWatcher(s.db, s)
	}
	return s.codeWatcher
}

// WatchWorkspace indexes the git repository containing dir into a private local-only `repo-*` shard
// and registers it for Two-Tier Merkle Automaton AST drift watching.
func (s *Service) WatchWorkspace(ctx context.Context, dir string) (*codeindex.IndexStats, error) {
	if s == nil {
		return nil, errors.New("memory: nil service")
	}
	return s.ensureCodeWatcher().WatchRepo(ctx, dir)
}

// UnwatchWorkspace unregisters a watched repository by directory path or repoID.
func (s *Service) UnwatchWorkspace(dirOrID string) error {
	if s == nil {
		return errors.New("memory: nil service")
	}
	return s.ensureCodeWatcher().UnwatchRepo(dirOrID)
}

// SyncWorkspaceHead executes an explicit Tier-1 commit-boundary Merkle Automaton sync for repoID.
func (s *Service) SyncWorkspaceHead(ctx context.Context, repoID string) (*codeindex.SyncResult, error) {
	if s == nil {
		return nil, errors.New("memory: nil service")
	}
	return s.ensureCodeWatcher().SyncHead(ctx, repoID)
}

// ListWatchedRepos returns all registered local repositories watched for AST drift.
func (s *Service) ListWatchedRepos() ([]store.WatchedRepo, error) {
	if s == nil || s.db == nil {
		return nil, errors.New("memory: nil store")
	}
	return s.db.ListWatchedRepos()
}

// WorkingTreeDrift returns ephemeral Tier-2 working-tree drift warnings for (shard, seq).
func (s *Service) WorkingTreeDrift(shard string, seq int64) []codeindex.DriftWarning {
	s.codeMu.RLock()
	w := s.codeWatcher
	s.codeMu.RUnlock()
	if w == nil {
		return nil
	}
	return w.DirtyDrift(shard, seq)
}

// PinMemoryToSymbol binds an existing memory fragment (shard, seq) to a live AST symbol in dir/relPath,
// recording its structural ASTHash so future commit-boundary refactors emit append-only supersession transitions.
func (s *Service) PinMemoryToSymbol(ctx context.Context, shard string, seq int64, dir, relPath, symbolID string) (*store.FragmentASTPin, error) {
	if s == nil {
		return nil, errors.New("memory: nil service")
	}
	if _, err := s.db.GetFragment(shard, seq); err != nil {
		return nil, fmt.Errorf("memory: target fragment %s#%d not found: %w", shard, seq, err)
	}
	info, ok, err := codeindex.DiscoverRepo(dir)
	if err != nil || !ok {
		return nil, fmt.Errorf("memory: %q is not inside a git repository", dir)
	}
	relSlash := filepath.ToSlash(strings.TrimSpace(relPath))
	raw, err := os.ReadFile(filepath.Join(info.RootPath, filepath.FromSlash(relSlash)))
	if err != nil {
		return nil, fmt.Errorf("memory: read %s: %w", relSlash, err)
	}
	syms, lang, err := codeindex.ParseFile(relSlash, raw)
	if err != nil {
		return nil, err
	}
	symMap := codeindex.SymbolMap(syms)
	sym, exists := symMap[strings.TrimSpace(symbolID)]
	if !exists {
		return nil, fmt.Errorf("memory: symbol %q not found in %s (available: %v)", symbolID, relSlash, codeindex.SortedSymbolNames(symMap))
	}
	pin := store.FragmentASTPin{
		Shard:     shard,
		Seq:       seq,
		RepoID:    info.RepoID,
		RelPath:   relSlash,
		SymbolID:  sym.QualifiedName,
		Language:  lang,
		ASTHash:   sym.ASTHash,
		CommitSHA: info.HeadCommit,
		Status:    "active",
	}
	if err := s.db.UpsertFragmentASTPins([]store.FragmentASTPin{pin}); err != nil {
		return nil, err
	}
	// Ensure repo is registered in watched_repos so commit-boundary syncs track this pin.
	if _, found, _ := s.db.GetWatchedRepo(info.RepoID); !found {
		if err := s.db.UpsertWatchedRepo(store.WatchedRepo{
			RepoID:     info.RepoID,
			RootPath:   info.RootPath,
			Shard:      info.Shard,
			HeadCommit: info.HeadCommit,
			AutoWatch:  true,
		}); err != nil {
			log.Printf("memory/codeindex: register watched repo %s: %v", info.RepoID, err)
		}
	}
	return &pin, nil
}

// CommitCodeFragment implements codeindex.MemoryWriter so workspace symbol indexing and commit-boundary
// AST drift transitions commit through Nektar's canonical encrypted Merkle Automaton Remember pipeline.
func (s *Service) CommitCodeFragment(ctx context.Context, req codeindex.CodeFragmentRequest) (int64, string, string, error) {
	res, err := s.Remember(ctx, RememberInput{
		Shard:         req.Shard,
		Path:          req.Path,
		Text:          req.Text,
		Class:         req.Class,
		Source:        req.Source,
		CommitMessage: req.CommitMessage,
		Supersedes:    req.SupersedesSeq,
		Refines:       req.Refines,
		CodePins:      req.CodePins,
		Level:         req.Level,
	})
	if err != nil {
		return 0, "", "", err
	}
	if len(req.CodePins) > 0 && !res.Dedup {
		var rows []store.FragmentASTPin
		for _, cp := range req.CodePins {
			rows = append(rows, store.FragmentASTPin{
				Shard:     res.Shard,
				Seq:       res.Seq,
				RepoID:    cp.RepoID,
				RelPath:   cp.RelPath,
				SymbolID:  cp.SymbolID,
				Language:  cp.Language,
				ASTHash:   cp.ASTHash,
				CommitSHA: cp.CommitSHA,
				Status:    "active",
			})
		}
		if err := s.db.UpsertFragmentASTPins(rows); err != nil {
			log.Printf("memory/codeindex: upsert %d AST pins for %s#%d: %v", len(rows), res.Shard, res.Seq, err)
		}
	}
	return res.Seq, res.HDP, res.Leaf, nil
}

// CommitCodeFragmentsBatch implements codeindex.BatchMemoryWriter: prepares fragment payloads
// lock-free in chunks of 64 and commits each chunk in a single SQLite RunRepoTx transaction,
// yielding between chunks so concurrent user Remember/sellCapsule/buyCapsule writes never stall.
func (s *Service) CommitCodeFragmentsBatch(ctx context.Context, shard string, reqs []codeindex.CodeFragmentRequest) ([]int64, error) {
	if len(reqs) == 0 {
		return nil, nil
	}
	const chunkSize = 64
	seqs := make([]int64, len(reqs))
	for start := 0; start < len(reqs); start += chunkSize {
		if ctx.Err() != nil {
			return seqs, ctx.Err()
		}
		end := min(start+chunkSize, len(reqs))
		type preparedItem struct {
			idx    int
			params rememberTxParams
		}
		batch := make([]preparedItem, 0, end-start)
		for i := start; i < end; i++ {
			req := reqs[i]
			in := RememberInput{
				Shard:         req.Shard,
				Path:          req.Path,
				Text:          req.Text,
				Class:         req.Class,
				Source:        req.Source,
				CommitMessage: req.CommitMessage,
				Supersedes:    req.SupersedesSeq,
				Refines:       req.Refines,
				CodePins:      req.CodePins,
				Level:         req.Level,
			}
			branch, normPath, vErr := s.validateAndAuthorizeRemember(&in)
			if vErr != nil {
				continue
			}
			resolvedRefines, rErr := s.resolveRememberRefinements(in)
			if rErr != nil {
				continue
			}
			if eErr := s.enforcePremiseLevelFloor(&in, resolvedRefines); eErr != nil {
				continue
			}
			txParams, bErr := s.buildRememberTxParams(ctx, in, branch, normPath, resolvedRefines)
			if bErr != nil {
				continue
			}
			batch = append(batch, preparedItem{idx: i, params: txParams})
		}
		if len(batch) == 0 {
			continue
		}
		unlockShard := s.lockShard(shard)
		txErr := s.db.RunRepoTx(func(rtx *store.RepoTx) error {
			for _, item := range batch {
				out, pErr := s.persistRememberTx(ctx, rtx, item.params)
				if pErr != nil {
					continue
				}
				seqs[item.idx] = out.stored.Seq
			}
			return nil
		})
		unlockShard()
		if txErr != nil {
			return seqs, txErr
		}
		// Yield between chunks so interactive user writes on nektar.sqlite acquire WAL promptly.
		runtime.Gosched()
	}
	return seqs, nil
}
