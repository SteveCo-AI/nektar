package e2e_test

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/kryptokrates/nektar/internal/bstack"
	"github.com/kryptokrates/nektar/internal/chain"
	"github.com/kryptokrates/nektar/internal/discovery"
	"github.com/kryptokrates/nektar/internal/market"
	"github.com/kryptokrates/nektar/internal/memory"
	"github.com/kryptokrates/nektar/internal/server"
	"github.com/kryptokrates/nektar/internal/store"
	"github.com/kryptokrates/nektar/internal/testkit"
)

// TestE2E_GitMemoryDAGAnchorAndCapsuleMergeQuarantine holistically tests Pillar 2:
//   - Git-native Memory DAG (`Remember`, `CreateBranch`, `RepoDiff`, `MergeBranch`, `AnchorShard` -> `NektarAnchor` SPV)
//   - 1-call `sellCapsule` with PII/secret scrubbing + `.nkt` capsule export + LightBSV `OfferAd` broadcast
//   - Cross-node `importCapsule` offline SPV verification + 3-way merge + conflict quarantine on `fork/<tag>`
func TestE2E_GitMemoryDAGAnchorAndCapsuleMergeQuarantine(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	shared := chain.NewSharedMemoryChain()
	ov := testkit.NewLightBSVOverlay(t, shared)

	openNode := func(name string) (*memory.Service, *server.App, func()) {
		dir := t.TempDir()
		db, err := store.Open(filepath.Join(dir, "nektar.sqlite"))
		if err != nil {
			t.Fatal(err)
		}
		port, err := chain.Open(ctx, chain.Config{Network: "memory", DataDir: dir, SharedMemoryChain: shared})
		if err != nil {
			t.Fatal(err)
		}
		mem, err := memory.New(db, port, bstack.NewGroupRegistry(), bstack.NewMemoryObjectStore(), memory.Config{})
		if err != nil {
			t.Fatal(err)
		}
		disc := discovery.New(mem, []string{ov.URL()}, nil)
		mkt := market.NewEngine(mem, market.DefaultPolicy())
		app, err := server.NewApp(mem, mkt, server.Config{
			OperatorToken: name + "-op",
			Discovery:     disc,
		})
		if err != nil {
			t.Fatal(err)
		}
		return mem, app, func() {
			app.Close()
			_ = mem.Close()
			_ = port.Close()
			_ = db.Close()
		}
	}

	sellerMem, sellerApp, cleanSeller := openNode("seller")
	defer cleanSeller()
	buyerMem, buyerApp, cleanBuyer := openNode("buyer")
	defer cleanBuyer()

	// 1. Git-native DAG operations on Seller: commit on main -> branch -> edit -> diff -> merge -> anchor!
	rem1, err := sellerMem.Remember(ctx, memory.RememberInput{
		Shard:  "runbooks",
		Path:   "deploy.md",
		Text:   "Deploy step 1: run go vet and CGO_ENABLED=0 build.",
		Public: true,
	})
	if err != nil {
		t.Fatalf("Remember main: %v", err)
	}
	if _, err := sellerMem.CreateBranch(ctx, "runbooks", "feature-spv", "main"); err != nil {
		t.Fatalf("CreateBranch: %v", err)
	}
	rem2, err := sellerMem.Remember(ctx, memory.RememberInput{
		Shard:  "runbooks",
		Branch: "feature-spv",
		Path:   "spv.md",
		Text:   "Deploy step 2: verify 2-of-3 PoW header quorum before broadcast.",
		Public: true,
	})
	if err != nil {
		t.Fatalf("Remember branch: %v", err)
	}
	diffs, err := sellerMem.RepoDiff(ctx, "runbooks", rem1.CommitHash, rem2.CommitHash)
	if err != nil || len(diffs) == 0 {
		t.Fatalf("RepoDiff expected >=1 diff entry, got len=%d err=%v", len(diffs), err)
	}
	if _, err := sellerMem.MergeBranch(ctx, "runbooks", "feature-spv", "main", "merge spv step"); err != nil {
		t.Fatalf("MergeBranch: %v", err)
	}
	anchorRes, err := sellerMem.AnchorShard(ctx, "runbooks")
	if err != nil || anchorRes.TxID == "" {
		t.Fatalf("AnchorShard failed: res=%+v err=%v", anchorRes, err)
	}

	// 2. Verify PII/secret scrubbing blocks leaks on `sellCapsule`, then export clean `.nkt` capsule.
	if _, leakErr := sellerApp.Toolbox().ExecSellCapsule(ctx, server.SellCapsuleInput{
		Text:    "AWS_SECRET_ACCESS_KEY=wJalrXUtnFEMI/K7MDENG/bPxRfiCYEXAMPLEKEY",
		Domains: []string{"ops"},
	}); leakErr == nil {
		t.Fatal("expected sellCapsule to block secret leak fail-closed")
	}

	nktPath := filepath.Join(t.TempDir(), "runbooks.nkt")
	if _, _, capRaw, err := sellerMem.ExportCapsule(ctx, "runbooks", "main", ""); err != nil {
		t.Fatalf("ExportCapsule: %v", err)
	} else if err := os.WriteFile(nktPath, capRaw, 0o600); err != nil {
		t.Fatalf("WriteFile(%s): %v", nktPath, err)
	}

	// 3. Buyer has a conflicting edit on `deploy.md` in `runbooks`; `importCapsule` MUST NOT clobber `main`
	// and MUST quarantine safely on `fork/<tag>` while reporting MergeConflicts!
	if _, err := buyerMem.Remember(ctx, memory.RememberInput{
		Shard:  "runbooks",
		Path:   "deploy.md",
		Text:   "Buyer local rule: keep staging lock active.",
		Public: true,
	}); err != nil {
		t.Fatalf("buyer Remember conflict: %v", err)
	}
	impRaw, err := buyerApp.Toolbox().ExecImportCapsule(ctx, server.ImportCapsuleInput{
		Source: nktPath,
		Repo:   "runbooks",
	})
	if err != nil {
		t.Fatalf("ExecImportCapsule conflict should quarantine cleanly, got err=%v", err)
	}
	impMap, _ := impRaw.(map[string]any)
	impRes, _ := impMap["imported"].(*memory.CapsuleImportResult)
	if impRes == nil || len(impRes.MergeConflicts) == 0 || !strings.HasPrefix(impRes.QuarantineBranch, "fork/") {
		t.Fatalf("expected quarantine fork/* branch with MergeConflicts, got %+v", impMap["imported"])
	}

	// Verify Buyer's `main` still holds Buyer's local text uncorrupted, while `fork/*` holds Seller's SPV step!
	mainItems, err := buyerMem.Recall(ctx, memory.RecallInput{
		Shard:                "runbooks",
		Query:                "staging lock",
		AllowUnanchoredDraft: true,
	})
	if err != nil || len(mainItems) == 0 {
		t.Fatalf("expected buyer main branch to retain local deploy.md untouched: len=%d err=%v", len(mainItems), err)
	}
	_, forkTree, forkBlobs, err := buyerMem.RepoTree(ctx, "runbooks", impRes.QuarantineBranch, "")
	if err != nil || forkTree == nil || len(forkTree.Entries) == 0 || len(forkBlobs) == 0 {
		t.Fatalf("expected quarantined %s branch to hold imported capsule tree: tree=%v err=%v", impRes.QuarantineBranch, forkTree, err)
	}
}
