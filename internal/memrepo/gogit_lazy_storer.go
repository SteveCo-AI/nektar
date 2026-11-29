package memrepo

import (
	"fmt"
	"strings"
	"sync/atomic"

	git "github.com/go-git/go-git/v5"
	"github.com/go-git/go-git/v5/plumbing"
	"github.com/go-git/go-git/v5/plumbing/object"
	"github.com/go-git/go-git/v5/storage/memory"
)

// LazyObjectSource supplies Nektar DAG objects on demand for a single authorized request.
// Implementations enforce Cedar read authorization and lazy CLKA/Borg decryption per blob,
// ensuring zero plaintext is retained in shared heap caches across requests.
type LazyObjectSource interface {
	LoadCommit(commitHash string) (CommitObject, bool, error)
	LoadTreeEntries(treeHash string) ([]TreeEntry, error)
	ResolveAuthorizedBlob(commitHash string, entry TreeEntry) (data []byte, allowed bool, err error)
}

// LazyLoadStats records exact object loads performed by a lazy go-git projection.
type LazyLoadStats struct {
	CommitsLoaded atomic.Int64
	TreesLoaded   atomic.Int64
	BlobsLoaded   atomic.Int64
}

// BuildLazyDiffProjection constructs a minimal go-git projection containing ONLY fromHash and toHash
// (O(1) commits regardless of repository history length) for ComputeUnifiedDiff.
func BuildLazyDiffProjection(src LazyObjectSource, fromHash, toHash string, stats *LazyLoadStats) (*GoGitProjection, error) {
	st := memory.NewStorage()
	repo, err := git.Init(st, nil)
	if err != nil {
		return nil, fmt.Errorf("memrepo: init lazy diff repo: %w", err)
	}
	proj := &GoGitProjection{
		Repo:        repo,
		Storer:      st,
		GitByNektar: make(map[string]plumbing.Hash, 2),
		NektarByGit: make(map[plumbing.Hash]CommitObject, 2),
	}
	blobOIDCache := make(map[string]plumbing.Hash)
	treeOIDCache := make(map[string]plumbing.Hash)

	targets := make([]string, 0, 2)
	if strings.TrimSpace(fromHash) != "" {
		targets = append(targets, fromHash)
	}
	if strings.TrimSpace(toHash) != "" && toHash != fromHash {
		targets = append(targets, toHash)
	}

	for _, h := range targets {
		c, ok, err := src.LoadCommit(h)
		if err != nil {
			return nil, err
		}
		if !ok {
			return nil, fmt.Errorf("memrepo: commit %s not found", h)
		}
		if stats != nil {
			stats.CommitsLoaded.Add(1)
		}
		rootTreeOID, err := materializeLazyTree(st, src, c, "", blobOIDCache, treeOIDCache, stats)
		if err != nil {
			return nil, err
		}
		gitOID, err := encodeLazyCommit(st, c, rootTreeOID, nil)
		if err != nil {
			return nil, err
		}
		proj.GitByNektar[c.CommitHash] = gitOID
		proj.NektarByGit[gitOID] = c
		proj.HeadGitHash = gitOID
	}
	return proj, nil
}

// BuildLazyAncestryProjection walks ONLY the commits reachable from tipHashes and builds a
// request-scoped go-git projection.
//   - pathFilter == "" : materialize all authorized blobs in reachable trees.
//   - pathFilter == "__mergebase__" : commit-graph only (zero tree/blob loads) for Commit.MergeBase().
//   - any other pathFilter : materialize ONLY the single matching path (ideal for git.Blame).
func BuildLazyAncestryProjection(
	src LazyObjectSource,
	tipHashes []string,
	pathFilter string,
	stats *LazyLoadStats,
) (*GoGitProjection, error) {
	st := memory.NewStorage()
	repo, err := git.Init(st, nil)
	if err != nil {
		return nil, fmt.Errorf("memrepo: init lazy ancestry repo: %w", err)
	}
	proj := &GoGitProjection{
		Repo:        repo,
		Storer:      st,
		GitByNektar: make(map[string]plumbing.Hash),
		NektarByGit: make(map[plumbing.Hash]CommitObject),
	}

	normFilter := ""
	mergeBaseOnly := pathFilter == "__mergebase__"
	if !mergeBaseOnly && strings.TrimSpace(pathFilter) != "" {
		var nErr error
		normFilter, nErr = NormalizePath(pathFilter)
		if nErr != nil {
			return nil, nErr
		}
	}

	// Collect reachable commits via iterative DFS from tipHashes.
	loaded := make(map[string]CommitObject)
	stack := make([]string, 0, len(tipHashes))
	for _, tip := range tipHashes {
		if strings.TrimSpace(tip) != "" {
			stack = append(stack, tip)
		}
	}
	for len(stack) > 0 {
		h := stack[len(stack)-1]
		stack = stack[:len(stack)-1]
		if _, seen := loaded[h]; seen {
			continue
		}
		c, ok, err := src.LoadCommit(h)
		if err != nil {
			return nil, err
		}
		if !ok {
			continue
		}
		if stats != nil {
			stats.CommitsLoaded.Add(1)
		}
		loaded[h] = c
		for _, p := range c.Parents {
			if p.CommitHash != "" {
				if _, seen := loaded[p.CommitHash]; !seen {
					stack = append(stack, p.CommitHash)
				}
			}
		}
	}

	commits := make([]CommitObject, 0, len(loaded))
	for _, c := range loaded {
		commits = append(commits, c)
	}
	ordered := topoSortCommits(commits)

	var emptyTreeOID plumbing.Hash
	if mergeBaseOnly {
		var tErr error
		emptyTreeOID, tErr = storeGoGitTreeOIDs(st, nil)
		if tErr != nil {
			return nil, tErr
		}
	}

	blobOIDCache := make(map[string]plumbing.Hash)
	treeOIDCache := make(map[string]plumbing.Hash)

	for _, c := range ordered {
		var rootTreeOID plumbing.Hash
		if mergeBaseOnly {
			rootTreeOID = emptyTreeOID
		} else {
			var tErr error
			rootTreeOID, tErr = materializeLazyTree(st, src, c, normFilter, blobOIDCache, treeOIDCache, stats)
			if tErr != nil {
				return nil, tErr
			}
		}
		var parentHashes []plumbing.Hash
		for _, p := range c.Parents {
			if pOID, ok := proj.GitByNektar[p.CommitHash]; ok {
				parentHashes = append(parentHashes, pOID)
			}
		}
		gitOID, err := encodeLazyCommit(st, c, rootTreeOID, parentHashes)
		if err != nil {
			return nil, err
		}
		proj.GitByNektar[c.CommitHash] = gitOID
		proj.NektarByGit[gitOID] = c
		proj.HeadGitHash = gitOID
	}

	return proj, nil
}

func materializeLazyTree(
	st *memory.Storage,
	src LazyObjectSource,
	c CommitObject,
	normFilter string,
	blobOIDCache map[string]plumbing.Hash,
	treeOIDCache map[string]plumbing.Hash,
	stats *LazyLoadStats,
) (plumbing.Hash, error) {
	treeCacheKey := c.TreeHash + "\x00" + normFilter
	if c.TreeHash != "" {
		if oid, ok := treeOIDCache[treeCacheKey]; ok {
			return oid, nil
		}
	}
	entries, err := src.LoadTreeEntries(c.TreeHash)
	if err != nil {
		return plumbing.ZeroHash, err
	}
	if stats != nil {
		stats.TreesLoaded.Add(1)
	}
	fileOIDs := make(map[string]plumbing.Hash, len(entries))
	for _, e := range entries {
		if normFilter != "" && e.Path != normFilter {
			continue
		}
		oid, ok := blobOIDCache[e.BlobHash]
		if !ok {
			data, allowed, bErr := src.ResolveAuthorizedBlob(c.CommitHash, e)
			if bErr != nil {
				return plumbing.ZeroHash, bErr
			}
			if !allowed {
				continue
			}
			if stats != nil {
				stats.BlobsLoaded.Add(1)
			}
			var sErr error
			oid, sErr = storeGoGitBlob(st, data)
			if sErr != nil {
				return plumbing.ZeroHash, fmt.Errorf("memrepo: store lazy blob %s: %w", e.BlobHash, sErr)
			}
			blobOIDCache[e.BlobHash] = oid
		}
		fileOIDs[e.Path] = oid
	}
	rootTreeOID, err := storeGoGitTreeOIDs(st, fileOIDs)
	if err != nil {
		return plumbing.ZeroHash, fmt.Errorf("memrepo: store lazy tree %s: %w", c.TreeHash, err)
	}
	if c.TreeHash != "" {
		treeOIDCache[treeCacheKey] = rootTreeOID
	}
	return rootTreeOID, nil
}

func encodeLazyCommit(
	st *memory.Storage,
	c CommitObject,
	rootTreeOID plumbing.Hash,
	parentHashes []plumbing.Hash,
) (plumbing.Hash, error) {
	authorSig, committerSig, commitMsg := buildGoGitCommitMeta(c)
	gc := &object.Commit{
		Author:       authorSig,
		Committer:    committerSig,
		Message:      commitMsg,
		TreeHash:     rootTreeOID,
		ParentHashes: parentHashes,
	}
	encObj := st.NewEncodedObject()
	if err := gc.Encode(encObj); err != nil {
		return plumbing.ZeroHash, fmt.Errorf("memrepo: encode lazy commit: %w", err)
	}
	gitOID, err := st.SetEncodedObject(encObj)
	if err != nil {
		return plumbing.ZeroHash, fmt.Errorf("memrepo: store lazy commit: %w", err)
	}
	return gitOID, nil
}
