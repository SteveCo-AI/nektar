package codeindex

import (
	"context"
	"fmt"
	"io/fs"
	"log"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/fsnotify/fsnotify"

	"github.com/kryptokrates/nektar/internal/core"
	"github.com/kryptokrates/nektar/internal/policy"
	"github.com/kryptokrates/nektar/internal/store"
)

// DriftWarning is an ephemeral Tier-2 working-tree warning attached to RecalledFragment when
// uncommitted fsnotify edits have altered a pinned AST symbol since the last git commit.
type DriftWarning struct {
	RepoID           string `json:"repoId"`
	RelPath          string `json:"relPath"`
	SymbolID         string `json:"symbolId"`
	CommittedASTHash string `json:"committedAstHash"`
	WorkingASTHash   string `json:"workingAstHash,omitempty"` // empty if deleted in working tree
	Reason           string `json:"reason"`                   // "working_tree_modified" | "working_tree_deleted"
	DetectedAt       int64  `json:"detectedAt"`
}

// SyncResult reports the outcome of a commit-boundary Merkle Automaton HEAD sync pass.
type SyncResult struct {
	RepoID         string `json:"repoId"`
	OldCommit      string `json:"oldCommit"`
	NewCommit      string `json:"newCommit"`
	ChangedFiles   int    `json:"changedFiles"`
	DriftedPins    int    `json:"driftedPins"`
	DeletedPins    int    `json:"deletedPins"`
	UpdatedSymbols int    `json:"updatedSymbols"`
}

type fragKey struct {
	shard string
	seq   int64
}

// Watcher implements Nektar's Two-Tier Merkle Automaton workspace engine:
//   - Tier 1 (Commit Boundary): watches .git/HEAD & refs; on new commit SHA emits signed append-only
//     RefinementSupersedes transitions in the DAG so drift is provable, replayable, and downgrades
//     citing receipts to "amber".
//   - Tier 2 (Working Tree Overlay): debounced fsnotify edits compute ephemeral AST drift warnings
//     in memory without writing unverified mid-refactor noise to the immutable DAG.
type Watcher struct {
	db     *store.DB
	writer MemoryWriter

	mu         sync.RWMutex
	dirtyDrift map[fragKey][]DriftWarning
	repos      map[string]store.WatchedRepo // repoID -> repo

	fsWatcher *fsnotify.Watcher
	ctx       context.Context
	cancel    context.CancelFunc
	wg        sync.WaitGroup
}

// NewWatcher constructs a Two-Tier Merkle Automaton workspace watcher.
func NewWatcher(db *store.DB, writer MemoryWriter) *Watcher {
	return &Watcher{
		db:         db,
		writer:     writer,
		dirtyDrift: make(map[fragKey][]DriftWarning),
		repos:      make(map[string]store.WatchedRepo),
	}
}

// Start begins watching all registered watched_repos in the background.
func (w *Watcher) Start(parentCtx context.Context) error {
	fsw, err := fsnotify.NewWatcher()
	if err != nil {
		return fmt.Errorf("codeindex: create fsnotify watcher: %w", err)
	}
	w.mu.Lock()
	w.fsWatcher = fsw
	w.ctx, w.cancel = context.WithCancel(parentCtx)
	w.mu.Unlock()

	if repos, err := w.db.ListWatchedRepos(); err == nil {
		for _, r := range repos {
			if r.AutoWatch {
				_ = w.addRepoWatches(r)
			}
		}
	}

	w.wg.Add(1)
	go w.eventLoop()
	return nil
}

// Close stops background watching and releases OS file descriptors.
func (w *Watcher) Close() error {
	w.mu.Lock()
	cancel := w.cancel
	fsw := w.fsWatcher
	w.fsWatcher = nil
	w.mu.Unlock()
	if cancel != nil {
		cancel()
	}
	var err error
	if fsw != nil {
		err = fsw.Close()
	}
	w.wg.Wait()
	return err
}

// WatchRepo indexes dir (if needed) and registers fsnotify watches on its git metadata and source tree.
func (w *Watcher) WatchRepo(ctx context.Context, dir string) (*IndexStats, error) {
	stats, err := IndexRepo(ctx, w.db, w.writer, dir, DefaultMaxFilesPerRepo)
	if err != nil {
		return nil, err
	}
	if repo, ok, gErr := w.db.GetWatchedRepo(stats.RepoID); gErr == nil && ok {
		_ = w.addRepoWatches(repo)
	}
	return stats, nil
}

// UnwatchRepo removes dir/repoID from watched_repos and clears any ephemeral dirty drift warnings.
func (w *Watcher) UnwatchRepo(repoIDOrRoot string) error {
	abs := repoIDOrRoot
	if info, ok, _ := DiscoverRepo(repoIDOrRoot); ok {
		repoIDOrRoot = info.RepoID
		abs = info.RootPath
	}
	w.mu.Lock()
	for id, r := range w.repos {
		if id == repoIDOrRoot || strings.EqualFold(filepath.Clean(r.RootPath), filepath.Clean(abs)) {
			delete(w.repos, id)
			w.clearDirtyForRepoLocked(id)
		}
	}
	w.mu.Unlock()
	return w.db.DeleteWatchedRepo(repoIDOrRoot)
}

// DirtyDrift returns any ephemeral Tier-2 working-tree AST drift warnings for (shard, seq).
func (w *Watcher) DirtyDrift(shard string, seq int64) []DriftWarning {
	if w == nil {
		return nil
	}
	w.mu.RLock()
	defer w.mu.RUnlock()
	list := w.dirtyDrift[fragKey{shard: shard, seq: seq}]
	if len(list) == 0 {
		return nil
	}
	out := make([]DriftWarning, len(list))
	copy(out, list)
	return out
}

// CheckWorkingTreeFile runs a Tier-2 ephemeral working-tree AST check for a single file on disk,
// updating dirtyDrift in memory without touching SQLite fragments or the Merkle Automaton DAG.
func (w *Watcher) CheckWorkingTreeFile(repoID, relPath string) error {
	repo, ok := w.getRepo(repoID)
	if !ok {
		var err error
		repo, ok, err = w.db.GetWatchedRepo(repoID)
		if err != nil || !ok {
			return err
		}
	}
	relPath = filepath.ToSlash(strings.TrimSpace(relPath))
	pins, err := w.db.ListActiveASTPinsForRepo(repo.RepoID, relPath)
	if err != nil || len(pins) == 0 {
		return err
	}

	absPath := filepath.Join(repo.RootPath, filepath.FromSlash(relPath))
	raw, readErr := os.ReadFile(absPath)
	var symMap map[string]Symbol
	fileDeleted := os.IsNotExist(readErr)
	if readErr == nil && !isLikelyBinary(raw) {
		if syms, _, pErr := ParseFile(relPath, raw); pErr == nil {
			symMap = SymbolMap(syms)
		}
	}

	now := time.Now().Unix()
	w.mu.Lock()
	defer w.mu.Unlock()
	for _, pin := range pins {
		fk := fragKey{shard: pin.Shard, seq: pin.Seq}
		w.removeDirtyPinLocked(fk, pin.RepoID, pin.RelPath, pin.SymbolID)
		if fileDeleted {
			w.dirtyDrift[fk] = append(w.dirtyDrift[fk], DriftWarning{
				RepoID:           pin.RepoID,
				RelPath:          pin.RelPath,
				SymbolID:         pin.SymbolID,
				CommittedASTHash: pin.ASTHash,
				Reason:           "working_tree_deleted",
				DetectedAt:       now,
			})
			continue
		}
		if symMap == nil {
			continue
		}
		cur, exists := symMap[pin.SymbolID]
		if !exists {
			w.dirtyDrift[fk] = append(w.dirtyDrift[fk], DriftWarning{
				RepoID:           pin.RepoID,
				RelPath:          pin.RelPath,
				SymbolID:         pin.SymbolID,
				CommittedASTHash: pin.ASTHash,
				Reason:           "working_tree_deleted",
				DetectedAt:       now,
			})
		} else if !strings.EqualFold(cur.ASTHash, pin.ASTHash) {
			w.dirtyDrift[fk] = append(w.dirtyDrift[fk], DriftWarning{
				RepoID:           pin.RepoID,
				RelPath:          pin.RelPath,
				SymbolID:         pin.SymbolID,
				CommittedASTHash: pin.ASTHash,
				WorkingASTHash:   cur.ASTHash,
				Reason:           "working_tree_modified",
				DetectedAt:       now,
			})
		}
	}
	return nil
}

// SyncHead executes a Tier-1 Commit-Boundary Merkle Automaton transition for repoID:
// when Git HEAD advances to a new commit SHA, it diffs changed files, parses their committed ASTs,
// emits signed append-only RefinementSupersedes fragments for every drifted/deleted pinned symbol
// (triggering OnRevision -> "amber" receipts), indexes updated symbols, and clears stale dirty warnings.
func (w *Watcher) SyncHead(ctx context.Context, repoID string) (*SyncResult, error) {
	repo, ok, err := w.db.GetWatchedRepo(repoID)
	if err != nil {
		return nil, err
	}
	if !ok {
		return nil, fmt.Errorf("codeindex: watched repo %q not found", repoID)
	}
	info, discovered, err := DiscoverRepo(repo.RootPath)
	if err != nil || !discovered {
		return nil, fmt.Errorf("codeindex: rediscover repo %q: %w", repo.RootPath, err)
	}
	res := &SyncResult{
		RepoID:    repo.RepoID,
		OldCommit: repo.HeadCommit,
		NewCommit: info.HeadCommit,
	}
	if info.HeadCommit == "" || info.HeadCommit == repo.HeadCommit {
		return res, nil
	}

	changedFiles, err := DiffCommitsChangedFiles(repo.RootPath, repo.HeadCommit, info.HeadCommit)
	if err != nil {
		return nil, fmt.Errorf("codeindex: diff commits: %w", err)
	}
	res.ChangedFiles = len(changedFiles)

	var newPins []store.FragmentASTPin
	for _, relPath := range changedFiles {
		if ctx.Err() != nil {
			return res, ctx.Err()
		}
		newPins = w.syncChangedFileAtHead(ctx, repo, info.HeadCommit, relPath, res, newPins)
	}
	if len(newPins) > 0 {
		if err := w.db.UpsertFragmentASTPins(newPins); err != nil {
			log.Printf("codeindex: upsert %d AST pins for %s: %v", len(newPins), repo.RepoID, err)
		}
	}
	repo.HeadCommit = info.HeadCommit
	repo.LastIndexedAt = time.Now().Unix()
	if err := w.db.UpsertWatchedRepo(repo); err != nil {
		log.Printf("codeindex: update watched repo %s head %s: %v", repo.RepoID, info.HeadCommit, err)
	}
	w.mu.Lock()
	w.repos[repo.RepoID] = repo
	w.mu.Unlock()
	return res, nil
}

func (w *Watcher) syncChangedFileAtHead(
	ctx context.Context,
	repo store.WatchedRepo,
	headCommit, relPath string,
	res *SyncResult,
	newPins []store.FragmentASTPin,
) []store.FragmentASTPin {
	if isSensitiveFilename(filepath.Base(relPath)) {
		return newPins
	}
	raw, existsInCommit, rErr := ReadFileAtCommit(repo.RootPath, headCommit, relPath)
	if rErr != nil {
		return newPins
	}
	var symMap map[string]Symbol
	var syms []Symbol
	if existsInCommit && !isLikelyBinary(raw) {
		if scrub := policy.Scrub(string(raw)); scrub.Verdict != policy.ScrubBlocked {
			if parsed, _, pErr := ParseFile(relPath, raw); pErr == nil {
				syms = parsed
				symMap = SymbolMap(parsed)
			}
		}
	}

	activePins, pErr := w.db.ListActiveASTPinsForRepo(repo.RepoID, relPath)
	if pErr != nil {
		return newPins
	}
	handledSymbols := make(map[string]bool)
	for _, pin := range activePins {
		w.clearDirtyForPin(pin.Shard, pin.Seq, pin.RepoID, pin.RelPath, pin.SymbolID)
		cur, stillExists := symMap[pin.SymbolID]
		if stillExists && strings.EqualFold(cur.ASTHash, pin.ASTHash) {
			handledSymbols[pin.SymbolID] = true
			continue
		}
		added, updatedSym := w.emitPinDriftTransition(ctx, repo, headCommit, pin, cur, stillExists, res)
		if updatedSym {
			handledSymbols[pin.SymbolID] = true
		}
		if added != nil {
			newPins = append(newPins, *added)
		}
	}
	return w.indexAddedFileSymbols(ctx, repo, headCommit, syms, handledSymbols, res, newPins)
}

func (w *Watcher) emitPinDriftTransition(
	ctx context.Context,
	repo store.WatchedRepo,
	headCommit string,
	pin store.FragmentASTPin,
	cur Symbol,
	stillExists bool,
	res *SyncResult,
) (*store.FragmentASTPin, bool) {
	var (
		status     string
		text       string
		reason     string
		codePins   []core.CodePinRef
		updatedSym bool
		shortOld   = pin.ASTHash[:min(12, len(pin.ASTHash))]
		shortHead  = headCommit[:min(12, len(headCommit))]
	)
	if !stillExists {
		status = "deleted"
		reason = fmt.Sprintf("ast_deleted:%s:%s:%s@%s", pin.RelPath, pin.SymbolID, shortOld, shortHead)
		text = fmt.Sprintf("AST transition (commit %s): symbol %s in %s was deleted (previous AST %s).", shortHead, pin.SymbolID, pin.RelPath, shortOld)
		res.DeletedPins++
	} else {
		status = "drifted"
		shortNew := cur.ASTHash[:min(12, len(cur.ASTHash))]
		reason = fmt.Sprintf("ast_drift:%s:%s:%s->%s@%s", pin.RelPath, pin.SymbolID, shortOld, shortNew, shortHead)
		if pin.Shard == repo.Shard {
			text = formatSymbolFragmentText(cur, headCommit)
			codePins = []core.CodePinRef{{
				RepoID: repo.RepoID, CommitSHA: headCommit, RelPath: cur.RelPath,
				SymbolID: cur.QualifiedName, ASTHash: cur.ASTHash, Language: cur.Language,
			}}
			updatedSym = true
			res.UpdatedSymbols++
		} else {
			text = fmt.Sprintf("AST transition (commit %s): pinned symbol %s in %s changed (%s -> %s); prior memory %s#%d requires re-verification.",
				shortHead, pin.SymbolID, pin.RelPath, shortOld, shortNew, pin.Shard, pin.Seq)
		}
		res.DriftedPins++
	}
	pinLevel := 0
	if orig, gErr := w.db.GetFragment(pin.Shard, pin.Seq); gErr == nil {
		pinLevel = orig.Level
	}
	newSeq, _, _, wErr := w.writer.CommitCodeFragment(ctx, CodeFragmentRequest{
		Shard:         pin.Shard,
		Path:          fmt.Sprintf("transitions/%s/%s-%s.md", pin.RelPath, sanitizePathToken(pin.SymbolID), shortHead),
		Text:          text,
		Class:         "ast_transition",
		Source:        "codeindex:merkle-automaton",
		CommitMessage: reason,
		SupersedesSeq: pin.Seq,
		Level:         pinLevel,
		CodePins:      codePins,
	})
	if wErr != nil {
		return nil, updatedSym
	}
	if err := w.db.MarkASTPinDrifted(pin.Shard, pin.Seq, pin.RepoID, pin.RelPath, pin.SymbolID, status, newSeq); err != nil {
		log.Printf("codeindex: mark AST pin drifted %s#%d %s: %v", pin.Shard, pin.Seq, pin.SymbolID, err)
	}
	if len(codePins) == 0 {
		return nil, updatedSym
	}
	return &store.FragmentASTPin{
		Shard: pin.Shard, Seq: newSeq, RepoID: repo.RepoID, RelPath: cur.RelPath,
		SymbolID: cur.QualifiedName, Language: cur.Language, ASTHash: cur.ASTHash,
		CommitSHA: headCommit, Status: "active",
	}, updatedSym
}

func (w *Watcher) indexAddedFileSymbols(
	ctx context.Context,
	repo store.WatchedRepo,
	headCommit string,
	syms []Symbol,
	handledSymbols map[string]bool,
	res *SyncResult,
	newPins []store.FragmentASTPin,
) []store.FragmentASTPin {
	for _, sym := range syms {
		if handledSymbols[sym.QualifiedName] {
			continue
		}
		pin := core.CodePinRef{
			RepoID: repo.RepoID, CommitSHA: headCommit, RelPath: sym.RelPath,
			SymbolID: sym.QualifiedName, ASTHash: sym.ASTHash, Language: sym.Language,
		}
		seq, _, _, cErr := w.writer.CommitCodeFragment(ctx, CodeFragmentRequest{
			Shard:         repo.Shard,
			Path:          fmt.Sprintf("symbols/%s/%s.md", sym.RelPath, sanitizePathToken(sym.QualifiedName)),
			Text:          formatSymbolFragmentText(sym, headCommit),
			Class:         "code_symbol",
			Source:        "codeindex:gotreesitter",
			CommitMessage: fmt.Sprintf("codeindex: add %s:%s", sym.RelPath, sym.QualifiedName),
			CodePins:      []core.CodePinRef{pin},
		})
		if cErr != nil {
			continue
		}
		res.UpdatedSymbols++
		newPins = append(newPins, store.FragmentASTPin{
			Shard: repo.Shard, Seq: seq, RepoID: repo.RepoID, RelPath: sym.RelPath,
			SymbolID: sym.QualifiedName, Language: sym.Language, ASTHash: sym.ASTHash,
			CommitSHA: headCommit, Status: "active",
		})
	}
	return newPins
}

func (w *Watcher) addRepoWatches(r store.WatchedRepo) error {
	w.mu.Lock()
	w.repos[r.RepoID] = r
	fsw := w.fsWatcher
	w.mu.Unlock()
	if fsw == nil {
		return nil
	}
	// Watch .git/HEAD & .git/refs/heads for commit-boundary transitions (Tier 1).
	gitDir := filepath.Join(r.RootPath, ".git")
	_ = fsw.Add(gitDir)
	_ = fsw.Add(filepath.Join(gitDir, "refs", "heads"))

	// Watch source directories for ephemeral Tier-2 working-tree drift (capped to avoid exhausting OS handles).
	matcher := LoadGitIgnoreMatcher(r.RootPath)
	added := 0
	const maxWatchedDirs = 256
	_ = filepath.WalkDir(r.RootPath, func(path string, d fs.DirEntry, err error) error {
		if err != nil || !d.IsDir() {
			return nil //nolint:nilerr // skip unreadable paths while registering watches
		}
		if added >= maxWatchedDirs {
			return filepath.SkipAll
		}
		rel, rErr := filepath.Rel(r.RootPath, path)
		if rErr != nil {
			return nil //nolint:nilerr // skip unresolvable relative path
		}
		if rel != "." {
			if defaultExcludedDirs[d.Name()] || strings.HasPrefix(d.Name(), ".") {
				return filepath.SkipDir
			}
			if matcher != nil && matcher.Match(strings.Split(filepath.ToSlash(rel), "/"), true) {
				return filepath.SkipDir
			}
		}
		if fsw.Add(path) == nil {
			added++
		}
		return nil
	})
	return nil
}

func (w *Watcher) eventLoop() {
	defer w.wg.Done()
	const debounceDelay = 300 * time.Millisecond
	pendingFiles := make(map[string]struct{})
	pendingGitRepos := make(map[string]struct{})
	timer := time.NewTimer(time.Hour)
	if !timer.Stop() {
		select {
		case <-timer.C:
		default:
		}
	}
	defer timer.Stop()

	for {
		w.mu.RLock()
		fsw := w.fsWatcher
		ctx := w.ctx
		w.mu.RUnlock()
		if fsw == nil || ctx == nil {
			return
		}
		select {
		case <-ctx.Done():
			return
		case ev, ok := <-fsw.Events:
			if !ok {
				return
			}
			if ev.Op&(fsnotify.Write|fsnotify.Create|fsnotify.Remove|fsnotify.Rename) == 0 {
				continue
			}
			clean := filepath.Clean(ev.Name)
			repoID, rel, isGitMeta := w.matchEventToRepo(clean)
			if repoID == "" {
				continue
			}
			if isGitMeta {
				pendingGitRepos[repoID] = struct{}{}
			} else if rel != "" {
				pendingFiles[repoID+"\x00"+rel] = struct{}{}
			}
			timer.Reset(debounceDelay)
		case _, ok := <-fsw.Errors:
			if !ok {
				return
			}
			// Ignore transient OS watcher errors; next commit sync catches up cleanly.
		case <-timer.C:
			for repoID := range pendingGitRepos {
				_, _ = w.SyncHead(ctx, repoID)
				delete(pendingGitRepos, repoID)
			}
			for key := range pendingFiles {
				parts := strings.SplitN(key, "\x00", 2)
				if len(parts) == 2 {
					_ = w.CheckWorkingTreeFile(parts[0], parts[1])
				}
				delete(pendingFiles, key)
			}
		}
	}
}

func (w *Watcher) matchEventToRepo(absPath string) (repoID, relPath string, isGitMeta bool) {
	w.mu.RLock()
	defer w.mu.RUnlock()
	for id, r := range w.repos {
		rel, err := filepath.Rel(r.RootPath, absPath)
		if err != nil || strings.HasPrefix(rel, "..") {
			continue
		}
		slash := filepath.ToSlash(rel)
		if slash == ".git/HEAD" || strings.HasPrefix(slash, ".git/refs/") {
			return id, "", true
		}
		if strings.HasPrefix(slash, ".git/") || slash == ".git" {
			return "", "", false
		}
		return id, slash, false
	}
	return "", "", false
}

func (w *Watcher) getRepo(repoID string) (store.WatchedRepo, bool) {
	w.mu.RLock()
	defer w.mu.RUnlock()
	r, ok := w.repos[repoID]
	return r, ok
}

func (w *Watcher) clearDirtyForPin(shard string, seq int64, repoID, relPath, symbolID string) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.removeDirtyPinLocked(fragKey{shard: shard, seq: seq}, repoID, relPath, symbolID)
}

func (w *Watcher) removeDirtyPinLocked(fk fragKey, repoID, relPath, symbolID string) {
	list := w.dirtyDrift[fk]
	if len(list) == 0 {
		return
	}
	kept := list[:0]
	for _, d := range list {
		if d.RepoID == repoID && d.RelPath == relPath && d.SymbolID == symbolID {
			continue
		}
		kept = append(kept, d)
	}
	if len(kept) == 0 {
		delete(w.dirtyDrift, fk)
	} else {
		w.dirtyDrift[fk] = kept
	}
}

func (w *Watcher) clearDirtyForRepoLocked(repoID string) {
	for fk, list := range w.dirtyDrift {
		kept := list[:0]
		for _, d := range list {
			if d.RepoID != repoID {
				kept = append(kept, d)
			}
		}
		if len(kept) == 0 {
			delete(w.dirtyDrift, fk)
		} else {
			w.dirtyDrift[fk] = kept
		}
	}
}
