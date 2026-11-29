package codeindex

import (
	"context"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	git "github.com/go-git/go-git/v5"
	"github.com/go-git/go-git/v5/plumbing/object"
	"github.com/stretchr/testify/require"

	"github.com/kryptokrates/nektar/internal/store"
)

type stubWriter struct {
	mu      sync.Mutex
	seqBySh map[string]int64
	reqs    []CodeFragmentRequest
}

func newStubWriter() *stubWriter {
	return &stubWriter{seqBySh: make(map[string]int64)}
}

func (w *stubWriter) CommitCodeFragment(_ context.Context, req CodeFragmentRequest) (int64, string, string, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.seqBySh[req.Shard]++
	seq := w.seqBySh[req.Shard]
	w.reqs = append(w.reqs, req)
	return seq, "0000000000000000000000000000000000000000000000000000000000000001", "0000000000000000000000000000000000000000000000000000000000000002", nil
}

func TestParseFileMultiLanguageAndCommentInvariance(t *testing.T) {
	goV1 := []byte(`package auth

// AuthMiddleware verifies bearer tokens.
func AuthMiddleware(token string) bool {
	return len(token) > 10
}

type Session struct {
	ID string
}

func (s *Session) Valid() bool {
	return s.ID != ""
}
`)
	goV1CommentOnly := []byte(`package auth

// Completely rewritten documentation comment with extra explanation!
// Still identical AST logic.
func AuthMiddleware(token string) bool {
	// inline comment
	return len(token) > 10
}
`)
	goV2LogicChange := []byte(`package auth

func AuthMiddleware(token string) bool {
	return len(token) > 32
}
`)

	syms1, lang1, err := ParseFile("auth/middleware.go", goV1)
	require.NoError(t, err)
	require.Equal(t, "go", lang1)
	m1 := SymbolMap(syms1)
	require.Contains(t, m1, "AuthMiddleware")
	require.Contains(t, m1, "Session")
	require.Contains(t, m1, "Session.Valid")

	symsComment, _, err := ParseFile("auth/middleware.go", goV1CommentOnly)
	require.NoError(t, err)
	mComment := SymbolMap(symsComment)
	require.Equal(t, m1["AuthMiddleware"].ASTHash, mComment["AuthMiddleware"].ASTHash, "comment-only edits must NOT trigger false AST drift")

	syms2, _, err := ParseFile("auth/middleware.go", goV2LogicChange)
	require.NoError(t, err)
	m2 := SymbolMap(syms2)
	require.NotEqual(t, m1["AuthMiddleware"].ASTHash, m2["AuthMiddleware"].ASTHash, "logic changes MUST change ASTHash")

	// TypeScript + Python + Rust smoke checks
	tsSyms, tsLang, err := ParseFile("web/app.ts", []byte(`export interface User { id: string } export function greet(u: User) { return u.id }`))
	require.NoError(t, err)
	require.Equal(t, "typescript", tsLang)
	require.Contains(t, SymbolMap(tsSyms), "User")
	require.Contains(t, SymbolMap(tsSyms), "greet")

	pySyms, pyLang, err := ParseFile("ml/rank.py", []byte("class Ranker:\n    def score(self, q):\n        return len(q)\n"))
	require.NoError(t, err)
	require.Equal(t, "python", pyLang)
	require.Contains(t, SymbolMap(pySyms), "Ranker")
	require.Contains(t, SymbolMap(pySyms), "Ranker.score")

	rsSyms, rsLang, err := ParseFile("core/lib.rs", []byte("pub struct Vault { pub cap: u64 }\npub fn check_cap(v: &Vault) -> bool { v.cap > 0 }\n"))
	require.NoError(t, err)
	require.Equal(t, "rust", rsLang)
	require.Contains(t, SymbolMap(rsSyms), "Vault")
	require.Contains(t, SymbolMap(rsSyms), "check_cap")
}

func TestTwoTierMerkleAutomatonIndexDirtyAndCommitDrift(t *testing.T) {
	dir := t.TempDir()
	repo, err := git.PlainInit(dir, false)
	require.NoError(t, err)
	wt, err := repo.Worktree()
	require.NoError(t, err)

	// Write a normal Go file + a secret file that MUST be blocked fail-closed.
	authPath := filepath.Join(dir, "auth.go")
	require.NoError(t, os.WriteFile(authPath, []byte("package app\nfunc CheckPort() int { return 8080 }\n"), 0o600))
	secretPath := filepath.Join(dir, "leak.go")
	require.NoError(t, os.WriteFile(secretPath, []byte("package app\nconst k = \"sk-proj-1234567890abcdefghijklmnop\"\n"), 0o600))
	require.NoError(t, os.WriteFile(filepath.Join(dir, ".gitignore"), []byte("ignored.go\n"), 0o600))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "ignored.go"), []byte("package app\nfunc Ignored() {}\n"), 0o600))

	_, err = wt.Add("auth.go")
	require.NoError(t, err)
	_, err = wt.Commit("initial auth port", &git.CommitOptions{
		Author: &object.Signature{Name: "Dev", Email: "dev@example.com", When: time.Now()},
	})
	require.NoError(t, err)

	db, err := store.Open(":memory:")
	require.NoError(t, err)
	defer db.Close()

	writer := newStubWriter()
	w := NewWatcher(db, writer)

	stats, err := w.WatchRepo(context.Background(), dir)
	require.NoError(t, err)
	require.Equal(t, 1, stats.SecretsBlocked, "file with OpenAI secret must be blocked fail-closed")
	require.GreaterOrEqual(t, stats.SymbolsIndexed, 1)
	require.Equal(t, 1, stats.CommitsIndexed)

	pins, err := db.ListActiveASTPinsForRepo(stats.RepoID, "auth.go")
	require.NoError(t, err)
	require.Len(t, pins, 1)
	require.Equal(t, "CheckPort", pins[0].SymbolID)
	beforeReqCount := len(writer.reqs)

	// Tier 2: Uncommitted working-tree edit surfaces ephemeral drift warning WITHOUT writing to DAG.
	require.NoError(t, os.WriteFile(authPath, []byte("package app\nfunc CheckPort() int { return 9090 }\n"), 0o600))
	require.NoError(t, w.CheckWorkingTreeFile(stats.RepoID, "auth.go"))
	warnings := w.DirtyDrift(pins[0].Shard, pins[0].Seq)
	require.Len(t, warnings, 1)
	require.Equal(t, "working_tree_modified", warnings[0].Reason)
	require.Equal(t, beforeReqCount, len(writer.reqs), "Tier-2 working-tree edit must NOT mutate append-only DAG")

	// Tier 1: Commit the change -> SyncHead emits a signed RefinementSupersedes transition & clears dirty warning.
	_, err = wt.Add("auth.go")
	require.NoError(t, err)
	_, err = wt.Commit("move port to 9090", &git.CommitOptions{
		Author: &object.Signature{Name: "Dev", Email: "dev@example.com", When: time.Now()},
	})
	require.NoError(t, err)

	syncRes, err := w.SyncHead(context.Background(), stats.RepoID)
	require.NoError(t, err)
	require.Equal(t, 1, syncRes.DriftedPins)
	require.Empty(t, w.DirtyDrift(pins[0].Shard, pins[0].Seq), "commit boundary clears ephemeral dirty warning")

	// Verify a supersession fragment was emitted referencing the old pin seq.
	foundSupersede := false
	for _, r := range writer.reqs[beforeReqCount:] {
		if r.SupersedesSeq == pins[0].Seq {
			foundSupersede = true
		}
	}
	require.True(t, foundSupersede, "commit-boundary drift must emit append-only supersession fragment")
}
