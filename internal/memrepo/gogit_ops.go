package memrepo

import (
	"errors"
	"fmt"
	"sort"
	"strings"

	git "github.com/go-git/go-git/v5"
	"github.com/go-git/go-git/v5/plumbing/format/diff"
	"github.com/go-git/go-git/v5/plumbing/object"
)

// UnifiedDiffLine represents one line in a Myers unified diff patch.
type UnifiedDiffLine struct {
	Op   string `json:"op"` // " " (context) | "+" (add) | "-" (del)
	Text string `json:"text"`
}

// UnifiedFileDiff represents the Myers line-by-line diff for one file between two commits.
type UnifiedFileDiff struct {
	Status    string            `json:"status"` // added | modified | deleted
	Path      string            `json:"path"`
	Binary    bool              `json:"binary,omitempty"`
	Additions int               `json:"additions"`
	Deletions int               `json:"deletions"`
	Lines     []UnifiedDiffLine `json:"lines,omitempty"`
}

// BlameLine traces a single line of a memory file back to its originating Commit, ModelID, and BSV UTXO.
type BlameLine struct {
	LineNo     int    `json:"lineNo"`
	Text       string `json:"text"`
	CommitHash string `json:"commitHash"`
	AuthorPub  string `json:"authorPub,omitempty"`
	ModelID    string `json:"modelId,omitempty"`
	Timestamp  int64  `json:"timestamp"`
	AnchorTxID string `json:"anchorTxid,omitempty"`
	AnchorN    int64  `json:"anchorN"`
}

// ComputeUnifiedDiff computes Myers unified diffs between fromNektarHash (may be empty for root commit)
// and toNektarHash using go-git/v5's native Tree.Patch engine.
func ComputeUnifiedDiff(proj *GoGitProjection, fromNektarHash, toNektarHash string) ([]UnifiedFileDiff, error) {
	if proj == nil || proj.Repo == nil {
		return nil, errors.New("memrepo: nil go-git projection")
	}
	toOID, ok := proj.GitByNektar[toNektarHash]
	if !ok {
		return nil, fmt.Errorf("memrepo: target commit %s not in go-git projection", toNektarHash)
	}
	toCommit, err := proj.Repo.CommitObject(toOID)
	if err != nil {
		return nil, err
	}
	toTree, err := toCommit.Tree()
	if err != nil {
		return nil, err
	}

	var fromTree *object.Tree
	if fromNektarHash != "" {
		if fromOID, ok := proj.GitByNektar[fromNektarHash]; ok {
			if fromCommit, cErr := proj.Repo.CommitObject(fromOID); cErr == nil {
				fromTree, _ = fromCommit.Tree()
			}
		}
	}
	if fromTree == nil {
		// Root commit: compare against an empty tree so every file renders cleanly as added lines.
		fromTree = &object.Tree{}
	}

	patch, err := fromTree.Patch(toTree)
	if err != nil {
		return nil, fmt.Errorf("memrepo: go-git tree patch: %w", err)
	}

	fps := patch.FilePatches()
	out := make([]UnifiedFileDiff, 0, len(fps))
	for _, fp := range fps {
		if fd, ok := buildUnifiedFileDiff(fp); ok {
			out = append(out, fd)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Path < out[j].Path })
	return out, nil
}

func buildUnifiedFileDiff(fp diff.FilePatch) (UnifiedFileDiff, bool) {
	fromFile, toFile := fp.Files()
	var status, p string
	switch {
	case fromFile == nil && toFile != nil:
		status = "added"
		p = toFile.Path()
	case fromFile != nil && toFile == nil:
		status = "deleted"
		p = fromFile.Path()
	case fromFile != nil && toFile != nil:
		status = "modified"
		p = toFile.Path()
	default:
		return UnifiedFileDiff{}, false
	}
	fd := UnifiedFileDiff{
		Status: status,
		Path:   p,
		Binary: fp.IsBinary(),
	}
	if !fp.IsBinary() {
		appendFilePatchChunks(&fd, fp.Chunks())
	}
	return fd, true
}

func appendFilePatchChunks(fd *UnifiedFileDiff, chunks []diff.Chunk) {
	for _, ch := range chunks {
		var op string
		switch ch.Type() {
		case diff.Add:
			op = "+"
		case diff.Delete:
			op = "-"
		default:
			op = " "
		}
		content := ch.Content()
		if content == "" {
			continue
		}
		// Split preserving lines without duplicating trailing empty line after final \n.
		for ln := range strings.SplitSeq(strings.TrimSuffix(content, "\n"), "\n") {
			fd.Lines = append(fd.Lines, UnifiedDiffLine{Op: op, Text: ln})
			switch op {
			case "+":
				fd.Additions++
			case "-":
				fd.Deletions++
			}
		}
	}
}

// ComputeCommitBlame runs go-git's native git.Blame over relPath at nektarCommitHash and enriches
// every single line with Nektar's commit hash, AuthorPub, ModelID, and BSV NektarAnchor UTXO.
func ComputeCommitBlame(proj *GoGitProjection, nektarCommitHash, relPath string) ([]BlameLine, error) {
	if proj == nil || proj.Repo == nil {
		return nil, errors.New("memrepo: nil go-git projection")
	}
	normPath, err := NormalizePath(relPath)
	if err != nil {
		return nil, err
	}
	gitOID, ok := proj.GitByNektar[nektarCommitHash]
	if !ok {
		return nil, fmt.Errorf("memrepo: commit %s not found in go-git projection", nektarCommitHash)
	}
	gc, err := proj.Repo.CommitObject(gitOID)
	if err != nil {
		return nil, err
	}
	res, err := git.Blame(gc, normPath)
	if err != nil {
		return nil, fmt.Errorf("memrepo: go-git blame %s: %w", normPath, err)
	}
	out := make([]BlameLine, 0, len(res.Lines))
	for i, ln := range res.Lines {
		bl := BlameLine{
			LineNo:    i + 1,
			Text:      ln.Text,
			Timestamp: ln.Date.Unix(),
			AnchorN:   -1,
		}
		if nc, ok := proj.NektarByGit[ln.Hash]; ok {
			bl.CommitHash = nc.CommitHash
			bl.AuthorPub = nc.AuthorPub
			bl.ModelID = nc.ModelID
			bl.Timestamp = nc.Timestamp
			bl.AnchorTxID = nc.AnchorTxID
			bl.AnchorN = nc.AnchorN
		} else {
			bl.CommitHash = ln.Hash.String()
		}
		out = append(out, bl)
	}
	return out, nil
}
