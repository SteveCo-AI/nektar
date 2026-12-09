package server

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"regexp"
	"sort"
	"strconv"
	"strings"

	"github.com/kryptokrates/nektar/internal/memory"
	"github.com/kryptokrates/nektar/internal/memrepo"
	"github.com/kryptokrates/nektar/internal/policy"
	"github.com/kryptokrates/nektar/internal/store"
)

// FragmentDiffLine represents one unified diff line between consecutive memory revisions.
type FragmentDiffLine struct {
	Op   string `json:"op"`
	Text string `json:"text"`
}

// FragmentRevisionEntry represents one Git-backed revision node on the MemoryTree rail.
type FragmentRevisionEntry struct {
	Rev         int                `json:"rev"`
	Branch      string             `json:"branch,omitempty"`
	CommitHash  string             `json:"commitHash"`
	ParentHash  string             `json:"parentHash,omitempty"`
	Text        string             `json:"text"`
	Message     string             `json:"message"`
	Author      string             `json:"author"`
	Timestamp   int64              `json:"timestamp"`
	AnchorTxID  string             `json:"anchorTxid,omitempty"`
	BlockHeight int64              `json:"blockHeight,omitempty"`
	Settled     bool               `json:"settled"`
	Diff        []FragmentDiffLine `json:"diff"`
}

const activeBranchKVPrefix = "repo_active_branch_v1:"

var branchSlugRe = regexp.MustCompile(`[^a-z0-9._/-]+`)

func readActiveBranchKV(db *store.DB, shard string) string {
	if db == nil || strings.TrimSpace(shard) == "" {
		return memrepo.DefaultBranch
	}
	var br string
	if ok, err := db.GetJSON(activeBranchKVPrefix+shard, &br); err == nil && ok && strings.TrimSpace(br) != "" {
		return strings.TrimSpace(br)
	}
	return memrepo.DefaultBranch
}

func writeActiveBranchKV(db *store.DB, shard, branch string) {
	if db == nil || strings.TrimSpace(shard) == "" || strings.TrimSpace(branch) == "" {
		return
	}
	_ = db.SetJSON(activeBranchKVPrefix+shard, strings.TrimSpace(branch))
}

func normalizeBranchName(raw string) string {
	clean := strings.ToLower(strings.TrimSpace(raw))
	clean = branchSlugRe.ReplaceAllString(clean, "-")
	clean = strings.Trim(clean, "-/")
	return clean
}

func computeSimpleLineDiff(prevText, nextText string) []FragmentDiffLine {
	splitUnits := func(s string) []string {
		s = strings.TrimSpace(s)
		if s == "" {
			return nil
		}
		if strings.Contains(s, "\n") {
			return strings.Split(s, "\n")
		}
		return []string{s}
	}
	a := splitUnits(prevText)
	b := splitUnits(nextText)
	if len(a) == 0 {
		out := make([]FragmentDiffLine, 0, len(b))
		for _, line := range b {
			out = append(out, FragmentDiffLine{Op: "+", Text: line})
		}
		return out
	}
	if len(b) == 0 {
		out := make([]FragmentDiffLine, 0, len(a))
		for _, line := range a {
			out = append(out, FragmentDiffLine{Op: "-", Text: line})
		}
		return out
	}
	if len(a) > 80 || len(b) > 80 {
		return []FragmentDiffLine{
			{Op: "-", Text: shortStr(prevText, 240)},
			{Op: "+", Text: shortStr(nextText, 240)},
		}
	}
	m, n := len(a), len(b)
	dp := make([][]int, m+1)
	for i := range dp {
		dp[i] = make([]int, n+1)
	}
	for i := m - 1; i >= 0; i-- {
		for j := n - 1; j >= 0; j-- {
			if a[i] == b[j] {
				dp[i][j] = dp[i+1][j+1] + 1
			} else {
				dp[i][j] = max(dp[i+1][j], dp[i][j+1])
			}
		}
	}
	out := make([]FragmentDiffLine, 0, m+n)
	i, j := 0, 0
	for i < m && j < n {
		switch {
		case a[i] == b[j]:
			out = append(out, FragmentDiffLine{Op: " ", Text: a[i]})
			i++
			j++
		case dp[i+1][j] >= dp[i][j+1]:
			out = append(out, FragmentDiffLine{Op: "-", Text: a[i]})
			i++
		default:
			out = append(out, FragmentDiffLine{Op: "+", Text: b[j]})
			j++
		}
	}
	for i < m {
		out = append(out, FragmentDiffLine{Op: "-", Text: a[i]})
		i++
	}
	for j < n {
		out = append(out, FragmentDiffLine{Op: "+", Text: b[j]})
		j++
	}
	return out
}

type fragmentRevisionBuildCtx struct {
	isOperator    bool
	activeBranch  string
	unsettledKeys map[string]bool
	anchorHeight  map[string]int64
	commitMeta    map[string]memrepo.CommitObject
}

// buildFragmentRevisions constructs the chronological revision chain for one fragment from real
// supersession edges and repo commits (bounded to at most 24 revisions for fast /state serialization).
func (a *App) buildFragmentRevisions(
	ctx context.Context,
	f store.FragmentRecord,
	rc fragmentRevisionBuildCtx,
) []FragmentRevisionEntry {
	chain := a.collectSupersessionChain(f)
	commitMeta := rc.commitMeta
	if commitMeta == nil {
		commitMeta = a.loadCommitMetaMap(ctx, f.Shard)
	}
	revs := make([]FragmentRevisionEntry, 0, len(chain))
	prevText := ""
	prevHash := ""
	for idx, rec := range chain {
		restricted := !rc.isOperator && (rec.Level > 0 || strings.HasPrefix(rec.Shard, "repo-") || strings.HasPrefix(rec.Shard, "code-"))
		txt := a.dashboardFeedText(ctx, rc.isOperator, restricted, rec)
		bKey := fmt.Sprintf("%s#%d", rec.Shard, rec.BatchN)
		settled := rec.BatchN >= 0 && rec.AnchorTxID != "" && !rc.unsettledKeys[bKey]
		hash := rec.CommitHash
		if hash == "" {
			hash = rec.HDP
		}
		branch := rc.activeBranch
		msg := fmt.Sprintf("Revision v%d", idx+1)
		if idx == 0 {
			msg = "Initial memory"
		}
		author := "local"
		if cm, ok := commitMeta[rec.CommitHash]; ok {
			if cm.Branch != "" {
				branch = cm.Branch
			}
			if strings.TrimSpace(cm.Message) != "" {
				msg = strings.TrimSpace(cm.Message)
			}
			if strings.TrimSpace(cm.ModelID) != "" {
				author = cm.ModelID
			}
		}
		revs = append(revs, FragmentRevisionEntry{
			Rev:         idx + 1,
			Branch:      branch,
			CommitHash:  hash,
			ParentHash:  prevHash,
			Text:        txt,
			Message:     msg,
			Author:      author,
			Timestamp:   rec.CreatedAt,
			AnchorTxID:  rec.AnchorTxID,
			BlockHeight: rc.anchorHeight[bKey],
			Settled:     settled,
			Diff:        computeSimpleLineDiff(prevText, txt),
		})
		prevText = txt
		prevHash = hash
	}
	return revs
}

func (a *App) collectSupersessionChain(f store.FragmentRecord) []store.FragmentRecord {
	if a.mem == nil || a.mem.DB() == nil {
		return []store.FragmentRecord{f}
	}
	db := a.mem.DB()
	chain := []store.FragmentRecord{f}
	seen := map[int64]bool{f.Seq: true}
	cur := f
	for len(chain) < 24 && cur.Supersedes > 0 && !seen[cur.Supersedes] {
		prev, err := db.GetFragment(cur.Shard, cur.Supersedes)
		if err != nil || prev.Forgotten {
			break
		}
		seen[prev.Seq] = true
		chain = append(chain, prev)
		cur = prev
	}
	// Reverse so chronological oldest -> newest (v1 -> vN).
	for i, j := 0, len(chain)-1; i < j; i, j = i+1, j-1 {
		chain[i], chain[j] = chain[j], chain[i]
	}
	return chain
}

func (a *App) loadCommitMetaMap(ctx context.Context, shard string) map[string]memrepo.CommitObject {
	out := make(map[string]memrepo.CommitObject)
	if a.mem == nil || strings.TrimSpace(shard) == "" {
		return out
	}
	commits, err := a.mem.RepoLogAuthorized(ctx, shard, "", 30, policy.Principal{Type: "Agent", ID: "owner", Level: 100})
	if err != nil {
		return out
	}
	for _, c := range commits {
		if c.CommitHash != "" {
			out[c.CommitHash] = c
		}
	}
	return out
}

func (a *App) registerFragmentVCSRoutes(mux *http.ServeMux) {
	mux.Handle("PUT /v1/memories/{repo}/fragment/{seq}", a.withAuth(http.HandlerFunc(a.handleFragmentEdit)))
	mux.Handle("POST /v1/memories/{repo}/fragment/{seq}/branch", a.withOperatorAuth(http.HandlerFunc(a.handleFragmentBranch)))
	mux.Handle("POST /v1/memories/{repo}/fragment/{seq}/checkout", a.withOperatorAuth(http.HandlerFunc(a.handleFragmentCheckout)))
	mux.Handle("POST /v1/memories/{repo}/fragment/{seq}/restore", a.withAuth(http.HandlerFunc(a.handleFragmentRestore)))
}

func (a *App) handleFragmentEdit(w http.ResponseWriter, r *http.Request) {
	repo := strings.TrimSpace(r.PathValue("repo"))
	seq, err := strconv.ParseInt(strings.TrimSpace(r.PathValue("seq")), 10, 64)
	if err != nil || seq <= 0 {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "valid seq is required"})
		return
	}
	var in struct {
		Text    string `json:"text"`
		Message string `json:"message,omitempty"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 2<<20)).Decode(&in); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	cleanText := strings.TrimSpace(in.Text)
	if cleanText == "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "text is required"})
		return
	}
	orig, err := a.mem.DB().GetFragment(repo, seq)
	if err != nil || orig.Forgotten {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "memory entry not found"})
		return
	}
	activeBranch := readActiveBranchKV(a.mem.DB(), repo)
	msg := strings.TrimSpace(in.Message)
	if msg == "" {
		msg = fmt.Sprintf("Update %s#%d", repo, seq)
	}
	remIn := memory.RememberInput{
		Shard:         repo,
		Branch:        activeBranch,
		Path:          orig.Path,
		Text:          cleanText,
		CommitMessage: msg,
		Supersedes:    seq,
		Level:         orig.Level,
		Class:         orig.Class,
		Public:        orig.LatticeEpoch == 0 && orig.BorgGroup == "",
		BorgGroup:     orig.BorgGroup,
	}
	cc := CallerContextFor(r.Context(), policy.Principal{})
	if cc.FromHTTP {
		p := cc.Principal
		remIn.Principal = &p
	}
	res, err := a.mem.Remember(r.Context(), remIn)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	a.BroadcastDashboardEvent("remember")
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":         true,
		"shard":      res.Shard,
		"seq":        res.Seq,
		"commitHash": res.CommitHash,
		"branch":     activeBranch,
	})
}

func (a *App) handleFragmentBranch(w http.ResponseWriter, r *http.Request) {
	repo := strings.TrimSpace(r.PathValue("repo"))
	var in struct {
		Name string `json:"name"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 4096)).Decode(&in); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	branchName := normalizeBranchName(in.Name)
	if branchName == "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "valid branch name is required"})
		return
	}
	fromBranch := readActiveBranchKV(a.mem.DB(), repo)
	cc := CallerContextFor(r.Context(), policy.Principal{})
	var pPtr *policy.Principal
	if cc.FromHTTP {
		p := cc.Principal
		pPtr = &p
	}
	br, err := a.mem.CreateBranchAuthorized(r.Context(), repo, branchName, fromBranch, pPtr)
	if err != nil {
		// If branch already exists, switch directly to it cleanly.
		if !strings.Contains(strings.ToLower(err.Error()), "already exists") {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
			return
		}
	}
	writeActiveBranchKV(a.mem.DB(), repo, branchName)
	a.BroadcastDashboardEvent("repo_branch")
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":     true,
		"repo":   repo,
		"branch": branchName,
		"ref":    br,
	})
}

func (a *App) handleFragmentCheckout(w http.ResponseWriter, r *http.Request) {
	repo := strings.TrimSpace(r.PathValue("repo"))
	var in struct {
		Branch string `json:"branch"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 4096)).Decode(&in); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	branchName := strings.TrimSpace(in.Branch)
	if branchName == "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "branch name is required"})
		return
	}
	cc := CallerContextFor(r.Context(), policy.Principal{})
	sum, err := a.mem.GetRepoSummaryAuthorized(r.Context(), repo, cc.Principal)
	if err == nil && sum != nil && len(sum.Branches) > 0 {
		found := branchName == memrepo.DefaultBranch
		for _, b := range sum.Branches {
			if b == branchName {
				found = true
				break
			}
		}
		if !found {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": fmt.Sprintf("branch %q not found on %s", branchName, repo)})
			return
		}
	}
	writeActiveBranchKV(a.mem.DB(), repo, branchName)
	a.BroadcastDashboardEvent("repo_branch")
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "repo": repo, "branch": branchName})
}

func (a *App) handleFragmentRestore(w http.ResponseWriter, r *http.Request) {
	repo := strings.TrimSpace(r.PathValue("repo"))
	seq, err := strconv.ParseInt(strings.TrimSpace(r.PathValue("seq")), 10, 64)
	if err != nil || seq <= 0 {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "valid seq is required"})
		return
	}
	var in struct {
		Rev int `json:"rev"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 4096)).Decode(&in); err != nil || in.Rev < 1 {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "valid revision number is required"})
		return
	}
	orig, err := a.mem.DB().GetFragment(repo, seq)
	if err != nil || orig.Forgotten {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "memory entry not found"})
		return
	}
	chain := a.collectSupersessionChain(orig)
	if in.Rev > len(chain) {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": fmt.Sprintf("revision v%d not found", in.Rev)})
		return
	}
	targetRec := chain[in.Rev-1]
	cc := CallerContextFor(r.Context(), policy.Principal{})
	isOp := !cc.FromHTTP || cc.IsOperator
	restoredText := a.dashboardFeedText(r.Context(), isOp, false, targetRec)
	activeBranch := readActiveBranchKV(a.mem.DB(), repo)
	remIn := memory.RememberInput{
		Shard:         repo,
		Branch:        activeBranch,
		Path:          orig.Path,
		Text:          restoredText,
		CommitMessage: fmt.Sprintf("Restore v%d on %s", in.Rev, activeBranch),
		Supersedes:    seq,
		Level:         orig.Level,
		Class:         orig.Class,
		Public:        orig.LatticeEpoch == 0 && orig.BorgGroup == "",
		BorgGroup:     orig.BorgGroup,
	}
	if cc.FromHTTP {
		p := cc.Principal
		remIn.Principal = &p
	}
	res, err := a.mem.Remember(r.Context(), remIn)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	a.BroadcastDashboardEvent("remember")
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":         true,
		"shard":      res.Shard,
		"seq":        res.Seq,
		"commitHash": res.CommitHash,
		"branch":     activeBranch,
	})
}

func sortedUniqueStrings(in []string) []string {
	seen := make(map[string]bool, len(in))
	out := make([]string, 0, len(in))
	for _, s := range in {
		clean := strings.TrimSpace(s)
		if clean == "" || seen[clean] {
			continue
		}
		seen[clean] = true
		out = append(out, clean)
	}
	sort.Strings(out)
	return out
}
