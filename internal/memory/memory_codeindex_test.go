package memory

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"

	git "github.com/go-git/go-git/v5"
	"github.com/go-git/go-git/v5/plumbing/object"
	"github.com/stretchr/testify/require"

	"github.com/kryptokrates/nektar/internal/bstack"
	"github.com/kryptokrates/nektar/internal/chain"
	"github.com/kryptokrates/nektar/internal/policy"
	"github.com/kryptokrates/nektar/internal/reasoning"
	"github.com/kryptokrates/nektar/internal/store"
)

func TestWorkspaceTwoTierMerkleAutomatonAndReceiptDowngrade(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	repo, err := git.PlainInit(dir, false)
	require.NoError(t, err)
	wt, err := repo.Worktree()
	require.NoError(t, err)

	srcFile := filepath.Join(dir, "gateway.go")
	require.NoError(t, os.WriteFile(srcFile, []byte("package gw\nfunc EdgePort() int { return 8080 }\n"), 0o600))
	_, err = wt.Add("gateway.go")
	require.NoError(t, err)
	_, err = wt.Commit("initial gateway port", &git.CommitOptions{
		Author: &object.Signature{Name: "Dev", Email: "dev@example.com", When: time.Now()},
	})
	require.NoError(t, err)

	db, err := store.Open(":memory:")
	require.NoError(t, err)
	defer db.Close()
	port, err := chain.Open(ctx, chain.Config{Network: "memory", DataDir: t.TempDir()})
	require.NoError(t, err)
	svc, err := New(db, port, bstack.NewGroupRegistry(), bstack.NewMemoryObjectStore(), Config{})
	require.NoError(t, err)
	defer svc.Close()

	// 1. Auto-index git repo into private local-only code-* memory.
	stats, err := svc.WatchWorkspace(ctx, dir)
	require.NoError(t, err)
	require.GreaterOrEqual(t, stats.SymbolsIndexed, 1)
	require.True(t, len(stats.Shard) > 5 && stats.Shard[:5] == "code-")

	// Cedar DefaultPolicySet must forbid selling local-only code-* memories without override.
	dec, err := svc.AuthorizeAction(policy.Principal{Type: "Agent", ID: "owner", Level: 100}, "sell", policy.Resource{
		Type:      "Fragment",
		ID:        stats.Shard + "#1",
		Level:     0,
		Shard:     stats.Shard,
		Class:     "code_symbol",
		Distilled: true,
	})
	require.NoError(t, err)
	require.False(t, dec.Allow, "local-only code-* memory must be forbidden from Action::sell by default")

	// 2. Commit a memory note in `ops`, anchor it, pin it to gateway.go:EdgePort, and issue a grounded receipt.
	note, err := svc.Remember(ctx, RememberInput{
		Shard: "ops",
		Text:  "Edge gateway listens on port 8080.",
	})
	require.NoError(t, err)
	ancOps, err := svc.AnchorShard(ctx, "ops")
	require.NoError(t, err)

	pin, err := svc.PinMemoryToSymbol(ctx, "ops", note.Seq, dir, "gateway.go", "EdgePort")
	require.NoError(t, err)
	require.Equal(t, "EdgePort", pin.SymbolID)

	ga, err := svc.GroundedAnswer(ctx, GroundedAnswerInput{
		Claims: []reasoning.Claim{{
			Text:  "Edge gateway listens on port 8080.",
			Cites: []reasoning.FragmentRef{{Shard: "ops", Seq: note.Seq}},
		}},
		AutoAnchor: true,
	})
	require.NoError(t, err)
	require.NotEmpty(t, ga.ReceiptToken)

	vrBefore, err := svc.VerifyReceipt(ctx, ga.ReceiptToken)
	require.NoError(t, err)
	require.Equal(t, "green", vrBefore.Verdict)

	// 3. Tier 2: Uncommitted edit shows WorkingTreeDrift in Recall without mutating DAG or downgrading committed receipt.
	require.NoError(t, os.WriteFile(srcFile, []byte("package gw\nfunc EdgePort() int { return 9443 }\n"), 0o600))
	require.NoError(t, svc.ensureCodeWatcher().CheckWorkingTreeFile(stats.RepoID, "gateway.go"))
	recalled, err := svc.Recall(ctx, RecallInput{Shard: "ops", Query: "port 8080"})
	require.NoError(t, err)
	require.Len(t, recalled, 1)
	require.Len(t, recalled[0].WorkingTreeDrift, 1)
	require.Equal(t, "working_tree_modified", recalled[0].WorkingTreeDrift[0].Reason)

	// 4. Tier 1: Commit the refactor -> SyncWorkspaceHead emits signed append-only supersession -> VerifyReceipt turns AMBER!
	_, err = wt.Add("gateway.go")
	require.NoError(t, err)
	_, err = wt.Commit("switch EdgePort to 9443", &git.CommitOptions{
		Author: &object.Signature{Name: "Dev", Email: "dev@example.com", When: time.Now()},
	})
	require.NoError(t, err)

	syncRes, err := svc.SyncWorkspaceHead(ctx, stats.RepoID)
	require.NoError(t, err)
	require.GreaterOrEqual(t, syncRes.DriftedPins, 2) // both repo-* symbol fragment and ops memory pin

	vrAfter, err := svc.VerifyReceipt(ctx, ga.ReceiptToken)
	require.NoError(t, err)
	require.False(t, vrAfter.OK, "commit-boundary AST drift supersession must invalidate current-tip receipt (§8/§15)")
	require.Equal(t, "red", vrAfter.Verdict)
	require.GreaterOrEqual(t, vrAfter.CitationsSuperseded, 1)

	// Historical consensus-height verification at ancOps.BlockHeight remains green (§8/§15)!
	vrHist, err := svc.VerifyReceiptAtHeight(ctx, ga.ReceiptToken, ancOps.BlockHeight)
	require.NoError(t, err)
	require.True(t, vrHist.OK)
	require.Equal(t, "green", vrHist.Verdict)
	require.Equal(t, 0, vrHist.CitationsSuperseded)
}
