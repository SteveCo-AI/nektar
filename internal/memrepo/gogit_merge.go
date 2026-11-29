package memrepo

import (
	"bytes"
	"sort"
	"strings"

	"github.com/sergi/go-diff/diffmatchpatch"

	"github.com/kryptokrates/nektar/internal/bstack"
)

// MergeConflict describes an overlapping 3-way text or binary conflict on one file path.
type MergeConflict struct {
	Path       string `json:"path"`
	BaseText   string `json:"baseText,omitempty"`
	OursText   string `json:"oursText,omitempty"`
	TheirsText string `json:"theirsText,omitempty"`
	Binary     bool   `json:"binary,omitempty"`
}

// ThreeWayMergeResult holds either the cleanly merged file contents or the exact conflict set.
type ThreeWayMergeResult struct {
	BaseCommitHash     string               `json:"baseCommitHash,omitempty"`
	MergedFiles        map[string][]byte    `json:"-"`
	PreservedEncrypted map[string]TreeEntry `json:"-"`
	Conflicts          []MergeConflict      `json:"conflicts,omitempty"`
	AutoMerged         []string             `json:"autoMerged,omitempty"`
}

// ThreeWayMergeTrees performs a true LCA 3-way merge using go-git/v5's Commit.MergeBase()
// and line-level 3-way merging (diffmatchpatch). Non-overlapping edits auto-merge cleanly;
// overlapping edits return structured MergeConflicts unless resolved via resolutions or strategy.
//
//nolint:revive // exported API signature
func ThreeWayMergeTrees(
	proj *GoGitProjection,
	dstCommitHash, srcCommitHash string,
	trees map[string]TreeObject,
	blobs map[string]BlobObject,
	objects bstack.ObjectStore,
	resolutions map[string]string,
	strategy string,
) (*ThreeWayMergeResult, error) {
	// 1. Find exact Lowest Common Ancestor (MergeBase) via go-git!
	baseCommitHash := findMergeBaseCommitHash(proj, dstCommitHash, srcCommitHash)
	return ThreeWayMergeWithBase(proj, baseCommitHash, dstCommitHash, srcCommitHash, trees, blobs, objects, resolutions, strategy)
}

func findMergeBaseCommitHash(proj *GoGitProjection, dstCommitHash, srcCommitHash string) string {
	if proj == nil || proj.Repo == nil || dstCommitHash == "" || srcCommitHash == "" {
		return ""
	}
	dstOID, okD := proj.GitByNektar[dstCommitHash]
	srcOID, okS := proj.GitByNektar[srcCommitHash]
	if !okD || !okS {
		return ""
	}
	dstGC, errD := proj.Repo.CommitObject(dstOID)
	srcGC, errS := proj.Repo.CommitObject(srcOID)
	if errD != nil || errS != nil {
		return ""
	}
	bases, bErr := srcGC.MergeBase(dstGC)
	if bErr != nil || len(bases) == 0 {
		return ""
	}
	if nc, ok := proj.NektarByGit[bases[0].Hash]; ok {
		return nc.CommitHash
	}
	return ""
}

type mergeTreeSnapshot struct {
	files   map[string][]byte
	entries map[string]TreeEntry
}

func loadMergeTreeSnapshot(
	proj *GoGitProjection,
	commitHash string,
	trees map[string]TreeObject,
	blobs map[string]BlobObject,
	objects bstack.ObjectStore,
) mergeTreeSnapshot {
	snap := mergeTreeSnapshot{
		files:   make(map[string][]byte),
		entries: make(map[string]TreeEntry),
	}
	if commitHash == "" {
		return snap
	}
	var treeHash string
	if proj != nil {
		if oid, ok := proj.GitByNektar[commitHash]; ok {
			if nc, ok2 := proj.NektarByGit[oid]; ok2 {
				treeHash = nc.TreeHash
			}
		}
	}
	entries, err := FlattenTreeFromMap(treeHash, trees)
	if err != nil {
		return snap
	}
	for _, e := range entries {
		snap.entries[e.Path] = e
		b, bOK := blobs[e.BlobHash]
		if !bOK {
			continue
		}
		if b.Forgotten {
			delete(snap.entries, e.Path)
			continue
		}
		if b.Encrypted || b.Redacted || e.Encrypted {
			e.Encrypted = true
			snap.entries[e.Path] = e
			// Keep encrypted/redacted entry metadata only; do NOT synthesize plaintext bytes.
			continue
		}
		snap.files[e.Path] = ResolveBlobBytes(b, objects)
	}
	return snap
}

func collectSortedMergePaths(base, ours, theirs map[string]TreeEntry) []string {
	allPaths := make(map[string]bool, len(base)+len(ours)+len(theirs))
	for p := range base {
		allPaths[p] = true
	}
	for p := range ours {
		allPaths[p] = true
	}
	for p := range theirs {
		allPaths[p] = true
	}
	sortedPaths := make([]string, 0, len(allPaths))
	for p := range allPaths {
		sortedPaths = append(sortedPaths, p)
	}
	sort.Strings(sortedPaths)
	return sortedPaths
}

func mergeEncryptedPath(res *ThreeWayMergeResult, p, normStrategy string, base, ours, theirs mergeTreeSnapshot) {
	bEntry, hasB := base.entries[p]
	oEntry, hasO := ours.entries[p]
	tEntry, hasT := theirs.entries[p]
	keep := func(has bool, e TreeEntry, raw []byte) {
		if !has {
			return
		}
		if e.Encrypted {
			res.PreservedEncrypted[p] = e
		} else {
			res.MergedFiles[p] = raw
		}
	}
	switch {
	case hasO == hasT && (!hasO || oEntry.BlobHash == tEntry.BlobHash):
		keep(hasO, oEntry, ours.files[p])
	case hasO == hasB && (!hasO || oEntry.BlobHash == bEntry.BlobHash):
		keep(hasT, tEntry, theirs.files[p])
	case hasT == hasB && (!hasT || tEntry.BlobHash == bEntry.BlobHash):
		keep(hasO, oEntry, ours.files[p])
	case normStrategy == "ours":
		keep(hasO, oEntry, ours.files[p])
	case normStrategy == "theirs":
		keep(hasT, tEntry, theirs.files[p])
	default:
		res.Conflicts = append(res.Conflicts, MergeConflict{Path: p, Binary: true})
	}
}

func mergePlaintextPath(res *ThreeWayMergeResult, p, normStrategy string, base, ours, theirs mergeTreeSnapshot) {
	_, hasB := base.entries[p]
	_, hasO := ours.entries[p]
	_, hasT := theirs.entries[p]
	bVal, oVal, tVal := base.files[p], ours.files[p], theirs.files[p]

	// Identical in ours and theirs (including both deleted).
	if hasO == hasT && bytes.Equal(oVal, tVal) {
		if hasO {
			res.MergedFiles[p] = oVal
		}
		return
	}
	// Only theirs changed relative to base -> take theirs.
	if hasO == hasB && bytes.Equal(oVal, bVal) {
		if hasT {
			res.MergedFiles[p] = tVal
		}
		return
	}
	// Only ours changed relative to base -> take ours.
	if hasT == hasB && bytes.Equal(tVal, bVal) {
		if hasO {
			res.MergedFiles[p] = oVal
		}
		return
	}
	// Both sides diverged relative to base!
	if normStrategy == "ours" {
		if hasO {
			res.MergedFiles[p] = oVal
		}
		return
	}
	if normStrategy == "theirs" {
		if hasT {
			res.MergedFiles[p] = tVal
		}
		return
	}
	// Attempt clean non-overlapping line-level 3-way merge for UTF-8 text files.
	isBin := isBinaryBytes(bVal) || isBinaryBytes(oVal) || isBinaryBytes(tVal)
	if hasO && hasT && !isBin {
		if merged, ok := mergeTextThreeWay(string(bVal), string(oVal), string(tVal)); ok {
			res.MergedFiles[p] = []byte(merged)
			res.AutoMerged = append(res.AutoMerged, p)
			return
		}
	}
	res.Conflicts = append(res.Conflicts, MergeConflict{
		Path:       p,
		BaseText:   string(bVal),
		OursText:   string(oVal),
		TheirsText: string(tVal),
		Binary:     isBin,
	})
}

// ThreeWayMergeWithBase performs a line-level 3-way merge given an explicit base commit hash.
// Shared by ThreeWayMergeTrees (LCA merge), RevertCommit (base=target, ours=head, theirs=parent),
// and CherryPickCommit (base=parent, ours=head, theirs=target).
// Encrypted files are preserved by TreeEntry (BlobHash + KeyedMeta) and never replaced with
// ResolveBlobBytes placeholder JSON.
//
//nolint:revive // exported API signature
func ThreeWayMergeWithBase(
	proj *GoGitProjection,
	baseCommitHash, oursCommitHash, theirsCommitHash string,
	trees map[string]TreeObject,
	blobs map[string]BlobObject,
	objects bstack.ObjectStore,
	resolutions map[string]string,
	strategy string,
) (*ThreeWayMergeResult, error) {
	res := &ThreeWayMergeResult{
		BaseCommitHash:     baseCommitHash,
		MergedFiles:        make(map[string][]byte),
		PreservedEncrypted: make(map[string]TreeEntry),
	}
	base := loadMergeTreeSnapshot(proj, baseCommitHash, trees, blobs, objects)
	ours := loadMergeTreeSnapshot(proj, oursCommitHash, trees, blobs, objects)
	theirs := loadMergeTreeSnapshot(proj, theirsCommitHash, trees, blobs, objects)

	sortedPaths := collectSortedMergePaths(base.entries, ours.entries, theirs.entries)
	normStrategy := strings.ToLower(strings.TrimSpace(strategy))
	for _, p := range sortedPaths {
		if resolved, hasRes := resolutions[p]; hasRes {
			res.MergedFiles[p] = []byte(resolved)
			continue
		}
		if base.entries[p].Encrypted || ours.entries[p].Encrypted || theirs.entries[p].Encrypted {
			mergeEncryptedPath(res, p, normStrategy, base, ours, theirs)
			continue
		}
		mergePlaintextPath(res, p, normStrategy, base, ours, theirs)
	}
	return res, nil
}

type lineEdit struct {
	start int // inclusive base line index
	end   int // exclusive base line index (start==end => pure insertion before start)
	lines []string
}

func computeLineEdits(a, b []string) []lineEdit {
	dmp := diffmatchpatch.New()
	c1, c2, lineArray := dmp.DiffLinesToChars(strings.Join(a, ""), strings.Join(b, ""))
	diffs := dmp.DiffMain(c1, c2, false)
	diffs = dmp.DiffCharsToLines(diffs, lineArray)

	var edits []lineEdit
	basePos := 0
	var cur *lineEdit
	flush := func() {
		if cur != nil {
			edits = append(edits, *cur)
			cur = nil
		}
	}
	for _, d := range diffs {
		seg := splitLinesPreserve(d.Text)
		switch d.Type {
		case diffmatchpatch.DiffEqual:
			flush()
			basePos += len(seg)
		case diffmatchpatch.DiffDelete:
			if cur == nil {
				cur = &lineEdit{start: basePos, end: basePos}
			}
			cur.end += len(seg)
			basePos += len(seg)
		case diffmatchpatch.DiffInsert:
			if cur == nil {
				cur = &lineEdit{start: basePos, end: basePos}
			}
			cur.lines = append(cur.lines, seg...)
		}
	}
	flush()
	return edits
}

func editStrictlyBefore(a, b lineEdit) bool {
	return a.end < b.start || (a.end == b.start && a.start < a.end && b.start < b.end)
}

// mergeTextThreeWay performs a true LINE-LEVEL 3-way merge (diff3 semantics).
// Same-line concurrent edits (e.g. "price: 1000" -> "price: 2000" vs "price: 1050") ALWAYS
// return ("", false) conflict instead of silently splicing characters into fabricated values!
// Returns (merged, true) ONLY when ours and theirs modify strictly disjoint line ranges.
func mergeTextThreeWay(baseText, oursText, theirsText string) (string, bool) {
	if oursText == theirsText {
		return oursText, true
	}
	if baseText == "" {
		// Both added a brand-new file with different contents -> genuine conflict.
		return "", false
	}
	baseLines := splitLinesPreserve(baseText)
	oursEdits := computeLineEdits(baseLines, splitLinesPreserve(oursText))
	theirsEdits := computeLineEdits(baseLines, splitLinesPreserve(theirsText))
	if len(theirsEdits) == 0 {
		return oursText, true
	}
	if len(oursEdits) == 0 {
		return theirsText, true
	}

	// Reject any overlapping or co-located line edits (unless both sides made the exact same edit).
	var mergedEdits []lineEdit
	i, j := 0, 0
	for i < len(oursEdits) && j < len(theirsEdits) {
		oe, te := oursEdits[i], theirsEdits[j]
		switch {
		case oe.start == te.start && oe.end == te.end && equalStringSlices(oe.lines, te.lines):
			mergedEdits = append(mergedEdits, oe)
			i++
			j++
		case editStrictlyBefore(oe, te):
			mergedEdits = append(mergedEdits, oe)
			i++
		case editStrictlyBefore(te, oe):
			mergedEdits = append(mergedEdits, te)
			j++
		default:
			// Overlapping or adjacent insertion/modification conflict on the same line region.
			return "", false
		}
	}
	mergedEdits = append(mergedEdits, oursEdits[i:]...)
	mergedEdits = append(mergedEdits, theirsEdits[j:]...)

	var out strings.Builder
	pos := 0
	for _, ed := range mergedEdits {
		for pos < ed.start {
			out.WriteString(baseLines[pos])
			pos++
		}
		for _, ln := range ed.lines {
			out.WriteString(ln)
		}
		pos = ed.end
	}
	for pos < len(baseLines) {
		out.WriteString(baseLines[pos])
		pos++
	}
	return out.String(), true
}

func splitLinesPreserve(s string) []string {
	if s == "" {
		return nil
	}
	var out []string
	start := 0
	for i := 0; i < len(s); i++ {
		if s[i] == '\n' {
			out = append(out, s[start:i+1])
			start = i + 1
		}
	}
	if start < len(s) {
		out = append(out, s[start:])
	}
	return out
}

func equalStringSlices(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

func isBinaryBytes(b []byte) bool {
	limit := min(len(b), 4096)
	for i := 0; i < limit; i++ {
		if b[i] == 0 {
			return true
		}
	}
	return false
}
