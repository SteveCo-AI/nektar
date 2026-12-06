package main

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	gogit "github.com/go-git/go-git/v5"

	"github.com/kryptokrates/nektar/internal/memrepo"
	"github.com/kryptokrates/nektar/internal/server"
)

func captureCLIStdout(t *testing.T, fn func() error) (string, error) {
	t.Helper()
	orig := os.Stdout
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatalf("os.Pipe: %v", err)
	}
	os.Stdout = w
	var buf bytes.Buffer
	done := make(chan struct{})
	go func() {
		_, _ = io.Copy(&buf, r)
		close(done)
	}()
	runErr := fn()
	_ = w.Close()
	os.Stdout = orig
	<-done
	_ = r.Close()
	return buf.String(), runErr
}

func runGitCLIMatrix(t *testing.T, dir string, isLiveDaemon bool) {
	t.Helper()
	baseFlags := []string{"-data-dir", dir, "-network", "memory"}

	run := func(name string, fn func([]string) error, extra ...string) string {
		t.Helper()
		args := append(append([]string{}, extra...), baseFlags...)
		out, err := captureCLIStdout(t, func() error { return fn(args) })
		if err != nil {
			t.Fatalf("[%s] nektar %s %v failed: %v\nstdout:\n%s", map[bool]string{true: "daemon", false: "offline"}[isLiveDaemon], name, extra, err, out)
		}
		return out
	}
	runExpectErr := func(name string, fn func([]string) error, extra ...string) (string, error) {
		t.Helper()
		args := append(append([]string{}, extra...), baseFlags...)
		out, err := captureCLIStdout(t, func() error { return fn(args) })
		if err == nil {
			t.Fatalf("[%s] expected nektar %s %v to fail, but succeeded:\n%s", map[bool]string{true: "daemon", false: "offline"}[isLiveDaemon], name, extra, out)
		}
		return out, err
	}

	// 1. `switch` 0-arg inspect + switch to active memory "ops".
	sw0 := run("switch(0)", cmdSwitch)
	if !strings.Contains(sw0, `"default"`) {
		t.Fatalf("expected default active memory, got %q", sw0)
	}
	run("switch(ops)", cmdSwitch, "ops")
	if head := readActiveHead(dir); head.Memory != "ops" || head.Branch != "main" {
		t.Fatalf("unexpected HEAD after switch ops: %+v", head)
	}

	// 2. `commit` (private-by-default CLKA blob + public blob + `-file` blob + `remember` alias) & `anchor`.
	c1Out := run("commit(v1-public)", cmdCommit, "-m", "init ops policy", "-path", "policy.md",
		"-text", "line 1: cap spend 100 sats\nline 2: keep logs clean\nline 3: protocol v1\nline 4: notes\nline 5: footer v1\n", "-public")
	var c1 struct {
		CommitHash string `json:"commitHash"`
		Seq        int64  `json:"seq"`
	}
	if err := json.Unmarshal([]byte(c1Out), &c1); err != nil || c1.CommitHash == "" {
		t.Fatalf("decode c1 commit output: err=%v out=%s", err, c1Out)
	}

	// Private-by-default CLKA commit (no -public flag) via `remember` alias.
	cPrivOut := run("remember(private-clka)", cmdRemember, "-m", "add private secret note", "-path", "private/secret.md",
		"-text", "PRIVATE_CLKA_SECRET_LINE=alpha-99\n")
	var cPriv struct {
		CommitHash string `json:"commitHash"`
		Seq        int64  `json:"seq"`
		Encrypted  bool   `json:"encrypted"`
	}
	if err := json.Unmarshal([]byte(cPrivOut), &cPriv); err != nil || cPriv.CommitHash == "" || !cPriv.Encrypted {
		t.Fatalf("expected private CLKA commit to be encrypted=true, err=%v out=%s", err, cPrivOut)
	}

	// Commit from disk `-file`.
	diskFile := filepath.Join(t.TempDir(), "runbook.txt")
	if err := os.WriteFile(diskFile, []byte("disk-blob-line-1\ndisk-blob-line-2\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	run("commit(-file)", cmdCommit, "-m", "import runbook file", "-path", "docs/runbook.txt", "-file", diskFile, "-public")

	run("anchor(0)", cmdAnchor)

	// 3. `memories` / `ls` alias, `log`, `tree` (human & -json).
	lsOut := run("ls", cmdMemories)
	if !strings.Contains(lsOut, "* ops") {
		t.Fatalf("expected active marker `* ops` in `nektar ls`, got:\n%s", lsOut)
	}
	run("memories(-json)", cmdMemories, "-json")
	logOut := run("log", cmdLog, "-n", "10")
	if !strings.Contains(logOut, "init ops policy") || !strings.Contains(logOut, "import runbook file") {
		t.Fatalf("log missing expected commit messages:\n%s", logOut)
	}
	treeOut := run("tree", cmdTree)
	if !strings.Contains(treeOut, "policy.md") || !strings.Contains(treeOut, "private/secret.md") || !strings.Contains(treeOut, "docs/runbook.txt") {
		t.Fatalf("tree missing expected files:\n%s", treeOut)
	}

	// 4. `switch -c <branch>` (1-arg standard `git switch -c` ergonomics on active memory!).
	run("switch(-c-1arg)", cmdSwitch, "-c", "working/exp")
	if head := readActiveHead(dir); head.Memory != "ops" || head.Branch != "working/exp" {
		t.Fatalf("`switch -c working/exp` must keep active memory `ops` and switch to `working/exp`, got %+v", head)
	}

	// Edit line 5 on working/exp (disjoint from line 1 edit we'll make on main).
	cExpOut := run("commit(exp-edit)", cmdCommit, "-m", "update footer on exp", "-path", "policy.md",
		"-text", "line 1: cap spend 100 sats\nline 2: keep logs clean\nline 3: protocol v1\nline 4: notes\nline 5: footer v2-exp\n", "-public")
	var cExp struct {
		CommitHash string `json:"commitHash"`
	}
	_ = json.Unmarshal([]byte(cExpOut), &cExp)

	// `branch` from non-main active branch (`working/exp`) MUST branch from `working/exp` HEAD (Bug #4 fix!).
	brSubOut := run("branch(from-active)", cmdBranch, "working/sub")
	if !strings.Contains(brSubOut, cExp.CommitHash) {
		t.Fatalf("expected `nektar branch working/sub` while on `working/exp` to branch from %s, got:\n%s", cExp.CommitHash, brSubOut)
	}
	// Explicit invalid `-from` MUST fail closed (Bug #5 fix!).
	_, _ = runExpectErr("branch(bad-from)", cmdBranch, "working/bad", "-from", "nonexistent-ref-xyz")

	// `tag` while on non-main branch `working/exp` MUST tag `working/exp` HEAD (Bug #6 fix!).
	tagExpOut := run("tag(on-exp)", cmdTag, "exp-v1", "-m", "checkpoint on exp")
	if !strings.Contains(tagExpOut, cExp.CommitHash) {
		t.Fatalf("expected `nektar tag exp-v1` while on `working/exp` to pin %s, got:\n%s", cExp.CommitHash, tagExpOut)
	}
	// Duplicate immutable tag MUST fail closed.
	_, _ = runExpectErr("tag(dup)", cmdTag, "exp-v1", "-m", "overwrite attempt")
	tagListOut := run("tag(list)", cmdTag)
	if !strings.Contains(tagListOut, "exp-v1") {
		t.Fatalf("expected exp-v1 in tag list, got:\n%s", tagListOut)
	}

	// `show <tag>` & `diff <tag>` & `diff anchor/0..working/exp` (Bug #2 & #3 fixes — tested in BOTH offline & live-daemon!).
	showTagOut := run("show(exp-v1)", cmdShow, "exp-v1")
	if !strings.Contains(showTagOut, "update footer on exp") || !strings.Contains(showTagOut, "footer v2-exp") {
		t.Fatalf("`nektar show exp-v1` did not render tag commit & unified patch:\n%s", showTagOut)
	}
	showShortOut := run("show(short-hash)", cmdShow, cExp.CommitHash[:8], "-json")
	if !strings.Contains(showShortOut, cExp.CommitHash) {
		t.Fatalf("`nektar show <short-hash>` failed to resolve commit:\n%s", showShortOut)
	}
	diffSingleRefOut := run("diff(single-ref)", cmdDiff, "exp-v1")
	if !strings.Contains(diffSingleRefOut, "footer v2-exp") {
		t.Fatalf("`nektar diff exp-v1` failed to diff single ref:\n%s", diffSingleRefOut)
	}
	diffRangeOut := run("diff(range)", cmdDiff, "anchor/0..working/exp")
	if !strings.Contains(diffRangeOut, "footer v2-exp") {
		t.Fatalf("`nektar diff anchor/0..working/exp` missing expected diff:\n%s", diffRangeOut)
	}

	// 5. Switch back to `main`, edit disjoint line 1, then clean 3-way `merge` of `working/exp`!
	run("switch(main)", cmdSwitch, "ops", "main")
	brListOut := run("branch(list)", cmdBranch)
	if !strings.Contains(brListOut, "* main") || !strings.Contains(brListOut, "working/exp") {
		t.Fatalf("unexpected `nektar branch` list output:\n%s", brListOut)
	}
	run("commit(main-disjoint)", cmdCommit, "-m", "raise cap on main", "-path", "policy.md",
		"-text", "line 1: cap spend 250 sats\nline 2: keep logs clean\nline 3: protocol v1\nline 4: notes\nline 5: footer v1\n", "-public")

	mergeCleanOut := run("merge(clean-3way)", cmdMerge, "working/exp", "-m", "merge working/exp cleanly")
	if !strings.Contains(mergeCleanOut, "policy.md") {
		t.Fatalf("expected clean 3-way auto-merge on policy.md, got:\n%s", mergeCleanOut)
	}

	// 6. Overlapping 3-way merge CONFLICT + structured conflict output (Bug #7 fix!) + `-strategy theirs` resolution!
	run("switch(-c-conflict)", cmdSwitch, "-c", "working/conflict")
	run("commit(conflict-branch)", cmdCommit, "-m", "branch protocol v2", "-path", "policy.md",
		"-text", "line 1: cap spend 250 sats\nline 2: keep logs clean\nline 3: protocol v2-BRANCH\nline 4: notes\nline 5: footer v2-exp\n", "-public")
	run("switch(main-2)", cmdSwitch, "ops", "main")
	run("commit(conflict-main)", cmdCommit, "-m", "main protocol v2", "-path", "policy.md",
		"-text", "line 1: cap spend 250 sats\nline 2: keep logs clean\nline 3: protocol v2-MAIN\nline 4: notes\nline 5: footer v2-exp\n", "-public")

	confOut, _ := runExpectErr("merge(conflict)", cmdMerge, "working/conflict", "-m", "should conflict")
	if !strings.Contains(confOut, `"conflict": true`) || !strings.Contains(confOut, "policy.md") {
		t.Fatalf("expected structured conflict JSON mentioning policy.md on merge conflict, got:\n%s", confOut)
	}
	run("merge(strategy-theirs)", cmdMerge, "working/conflict", "-strategy", "theirs", "-m", "resolve with theirs")
	showMerged := run("show(HEAD)", cmdShow, "HEAD")
	if !strings.Contains(showMerged, "protocol v2-BRANCH") {
		t.Fatalf("expected `-strategy theirs` merge to adopt protocol v2-BRANCH, got:\n%s", showMerged)
	}

	// 7. `blame` on both public AND private CLKA files!
	blamePub := run("blame(public)", cmdBlame, "policy.md")
	if !strings.Contains(blamePub, "cap spend 250 sats") || !strings.Contains(blamePub, "protocol v2-BRANCH") {
		t.Fatalf("unexpected public blame output:\n%s", blamePub)
	}
	blamePriv := run("blame(private-clka)", cmdBlame, "private/secret.md")
	if !strings.Contains(blamePriv, "PRIVATE_CLKA_SECRET_LINE=alpha-99") {
		t.Fatalf("expected owner blame on private CLKA file to show decrypted line, got:\n%s", blamePriv)
	}

	// 8. `rm` (non-destructive delete) + `tree` check + `revert` restoring deleted file!
	rmOut := run("rm", cmdRm, "docs/runbook.txt", "-m", "retire runbook")
	var rmC struct {
		CommitHash string `json:"commitHash"`
	}
	if err := json.Unmarshal([]byte(rmOut), &rmC); err != nil || rmC.CommitHash == "" {
		t.Fatalf("decode rm commit: err=%v out=%s", err, rmOut)
	}
	treeAfterRm := run("tree(after-rm)", cmdTree)
	if strings.Contains(treeAfterRm, "docs/runbook.txt") {
		t.Fatalf("expected docs/runbook.txt absent after `nektar rm`, got:\n%s", treeAfterRm)
	}
	// Historical tree at anchor/0 MUST still contain docs/runbook.txt!
	treeHist := run("tree(at-anchor0)", cmdTree, "-at", "anchor/0")
	if !strings.Contains(treeHist, "docs/runbook.txt") {
		t.Fatalf("expected docs/runbook.txt preserved at anchor/0, got:\n%s", treeHist)
	}
	run("revert(rm)", cmdRevert, rmC.CommitHash)
	treeRestored := run("tree(after-revert)", cmdTree)
	if !strings.Contains(treeRestored, "docs/runbook.txt") {
		t.Fatalf("expected `nektar revert` to restore docs/runbook.txt, got:\n%s", treeRestored)
	}

	// 9. `cherry-pick` single commit from a 2-commit feature branch onto `main`!
	run("switch(-c-cp)", cmdSwitch, "-c", "working/cp")
	run("commit(cp-skip)", cmdCommit, "-m", "cp commit 1 skip", "-path", "notes/skip.md", "-text", "DO_NOT_CHERRY_PICK\n", "-public")
	cpOut := run("commit(cp-pick)", cmdCommit, "-m", "cp commit 2 pick", "-path", "notes/picked.md", "-text", "CHERRY_PICKED_OK\n", "-public")
	var cpC struct {
		CommitHash string `json:"commitHash"`
	}
	if err := json.Unmarshal([]byte(cpOut), &cpC); err != nil || cpC.CommitHash == "" {
		t.Fatalf("decode cp commit: err=%v out=%s", err, cpOut)
	}
	run("switch(main-3)", cmdSwitch, "ops", "main")
	run("cherry-pick", cmdCherryPick, cpC.CommitHash)
	treeAfterCP := run("tree(after-cherry-pick)", cmdTree)
	if !strings.Contains(treeAfterCP, "notes/picked.md") || strings.Contains(treeAfterCP, "notes/skip.md") {
		t.Fatalf("expected ONLY notes/picked.md on main after cherry-pick, got:\n%s", treeAfterCP)
	}

	// 10. `bisect` asserting EXACT first-bad commit across multi-commit history!
	run("commit(bisect-clean-1)", cmdCommit, "-m", "clean step 1", "-path", "notes/log.md", "-text", "ok-1\n", "-public")
	badOut := run("commit(bisect-bad)", cmdCommit, "-m", "introduce regression marker", "-path", "notes/log.md", "-text", "ok-1\nREGRESSION_TOKEN_Z99\n", "-public")
	var badC struct {
		CommitHash string `json:"commitHash"`
	}
	if err := json.Unmarshal([]byte(badOut), &badC); err != nil || badC.CommitHash == "" {
		t.Fatalf("decode bisect bad commit: err=%v out=%s", err, badOut)
	}
	run("commit(bisect-after-1)", cmdCommit, "-m", "after regression 1", "-path", "notes/other.md", "-text", "unrelated\n", "-public")
	bisectOut := run("bisect", cmdBisect, "-good", "anchor/0", "-query", "REGRESSION_TOKEN_Z99")
	var bisectRes struct {
		Found          bool `json:"found"`
		FirstBadCommit *struct {
			CommitHash string `json:"commitHash"`
		} `json:"firstBadCommit"`
	}
	if err := json.Unmarshal([]byte(bisectOut), &bisectRes); err != nil || !bisectRes.Found || bisectRes.FirstBadCommit == nil || bisectRes.FirstBadCommit.CommitHash != badC.CommitHash {
		t.Fatalf("bisect failed to pinpoint exact bad commit %s: err=%v out=%s", badC.CommitHash, err, bisectOut)
	}

	// 11. `recall -at` time-travel recall (must NOT leak future facts!).
	ttFuture := run("recall(at-anchor0-future)", cmdRecall, "-memory", "ops", "-at", "anchor/0", "-query", "REGRESSION_TOKEN_Z99")
	if strings.Contains(ttFuture, "REGRESSION_TOKEN_Z99") {
		t.Fatalf("time-travel `recall -at anchor/0` leaked future claim:\n%s", ttFuture)
	}
	ttPast := run("recall(at-anchor0-past)", cmdRecall, "-memory", "ops", "-at", "anchor/0", "-query", "cap spend 100")
	if !strings.Contains(ttPast, "cap spend 100") {
		t.Fatalf("time-travel `recall -at anchor/0` missed historical claim:\n%s", ttPast)
	}

	// 12. `checkout` materializing a real `.git` workspace with decrypted CLKA file (Bug #8 fix!).
	checkoutDir := filepath.Join(t.TempDir(), "ops-git-worktree")
	run("checkout", cmdCheckout, "-dir", checkoutDir)
	repo, err := gogit.PlainOpen(checkoutDir)
	if err != nil {
		t.Fatalf("go-git PlainOpen(%s) failed on checked-out workspace: %v", checkoutDir, err)
	}
	headRef, err := repo.Head()
	if err != nil || headRef.Hash().IsZero() {
		t.Fatalf("checked-out .git HEAD invalid: ref=%v err=%v", headRef, err)
	}
	privCheckedOut, err := os.ReadFile(filepath.Join(checkoutDir, "private", "secret.md"))
	if err != nil || !strings.Contains(string(privCheckedOut), "PRIVATE_CLKA_SECRET_LINE=alpha-99") {
		t.Fatalf("checked-out private CLKA file missing decrypted content: err=%v content=%q", err, string(privCheckedOut))
	}
	if _, err := os.Stat(filepath.Join(checkoutDir, "MEMORY.md")); err != nil {
		t.Fatalf("checked-out workspace missing MEMORY.md: %v", err)
	}
	if _, err := os.Stat(filepath.Join(checkoutDir, ".nektar", "lineage.json")); err != nil {
		t.Fatalf("checked-out workspace missing .nektar/lineage.json: %v", err)
	}

	// 13. `forget` (crypto-shredding private fragment), verify recall hides it & chain stays intact & capsule omits plaintext!
	run("forget", cmdForget, "ops", "2") // seq 2 = private/secret.md
	afterForgetRecall := run("recall(after-forget)", cmdRecall, "-memory", "ops", "-query", "PRIVATE_CLKA_SECRET_LINE")
	if strings.Contains(afterForgetRecall, "PRIVATE_CLKA_SECRET_LINE") {
		t.Fatalf("crypto-shredded fragment leaked in recall after `nektar forget`:\n%s", afterForgetRecall)
	}
	run("verify(memory-after-forget)", cmdVerify, "ops")

	// 14. `export` (full & incremental `-since anchor/0`), `verify` (valid + fail-closed tampered!), and `import`!
	if isLiveDaemon {
		// Multi-anchor NektarAnchor.Append() requires a persistent chain tracker across commands (live daemon or real testnet/main).
		run("anchor(1)", cmdAnchor)
	}
	capPath := filepath.Join(t.TempDir(), "ops-full.nkt")
	run("export(full)", cmdExport, "-out", capPath)
	rawCap, err := os.ReadFile(capPath)
	if err != nil || len(rawCap) == 0 {
		t.Fatalf("read exported capsule: err=%v len=%d", err, len(rawCap))
	}
	if bytes.Contains(rawCap, []byte("PRIVATE_CLKA_SECRET_LINE")) {
		t.Fatal("exported capsule leaked crypto-shredded plaintext!")
	}
	run("verify(capsule-valid)", cmdVerify, capPath)

	// Tampered `.nkt` capsule MUST fail closed in `nektar verify`!
	capObj, err := memrepo.DecodeCapsule(rawCap)
	if err != nil {
		t.Fatalf("DecodeCapsule: %v", err)
	}
	capObj.Commits[0].Message = "FORGED_TAMPERED_MESSAGE"
	badRaw, err := memrepo.EncodeCapsule(capObj)
	if err != nil {
		t.Fatalf("EncodeCapsule(tampered): %v", err)
	}
	badCapPath := filepath.Join(t.TempDir(), "ops-tampered.nkt")
	if err := os.WriteFile(badCapPath, badRaw, 0o600); err != nil {
		t.Fatal(err)
	}
	_, _ = runExpectErr("verify(capsule-tampered)", cmdVerify, badCapPath)

	// Incremental delta capsule export (`-since anchor/0`).
	deltaCapPath := filepath.Join(t.TempDir(), "ops-delta.nkt")
	run("export(since)", cmdExport, "-since", "anchor/0", "-out", deltaCapPath)
	if st, err := os.Stat(deltaCapPath); err != nil || st.Size() == 0 {
		t.Fatalf("incremental -since export failed: err=%v", err)
	}

	// Import full capsule into a new memory "ops-copy", then verify it has `notes/picked.md`!
	run("import(ops-copy)", cmdImport, capPath, "-memory", "ops-copy")
	copyTree := run("tree(ops-copy)", cmdTree, "ops-copy")
	if !strings.Contains(copyTree, "notes/picked.md") || !strings.Contains(copyTree, "policy.md") {
		t.Fatalf("imported memory `ops-copy` missing expected files:\n%s", copyTree)
	}
}

func TestGitStyleMemoryCLIEndToEnd(t *testing.T) {
	t.Setenv("NEKTAR_ISOLATED_DAEMON", "1")
	dir := t.TempDir()

	// Ensure canonical `mem` and `verify` commands exist in canonicalCLICommands.
	for _, wantCmd := range []string{"mem", "verify"} {
		if _, ok := canonicalCLICommands[wantCmd]; !ok {
			t.Fatalf("missing canonical command %q in canonicalCLICommands", wantCmd)
		}
	}
	// Ensure `mem` usage documents all Git-mirrored memory subcommands.
	memHelp := captureOutput(t, printMemUsage)
	for _, wantSub := range []string{
		"list", "switch", "commit", "remember", "log", "show", "diff",
		"blame", "tree", "rm", "forget", "branch", "merge", "tag", "revert",
		"cherry-pick", "bisect", "checkout", "export", "import", "recall", "anchor",
	} {
		if !strings.Contains(memHelp, wantSub) {
			t.Fatalf("missing Git memory subcommand %q in printMemUsage()", wantSub)
		}
	}

	runGitCLIMatrix(t, dir, false)
}

func TestGitStyleMemoryCLILiveDaemonParity(t *testing.T) {
	t.Setenv("NEKTAR_ISOLATED_DAEMON", "1")
	dir := t.TempDir()
	ctx := context.Background()

	rt, err := openRuntime(ctx, "memory", dir, "0")
	if err != nil {
		t.Fatalf("openRuntime: %v", err)
	}
	defer rt.closeFn()

	const apiTok = "test-api-tok-git-cli"
	const opTok = "test-op-tok-git-cli"
	app, err := server.NewApp(rt.mem, rt.mkt, server.Config{
		DataDir:       dir,
		APIToken:      apiTok,
		OperatorToken: opTok,
		ToolProfile:   "operator",
		Discovery:     rt.disc,
	})
	if err != nil {
		t.Fatalf("server.NewApp: %v", err)
	}
	ts := httptest.NewServer(app.Handler())
	defer ts.Close()

	if err := os.WriteFile(filepath.Join(dir, "operator-token"), []byte(opTok), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := server.WriteDaemonInfo(dir, server.DaemonInfo{
		URL:       ts.URL,
		DataDir:   dir,
		Network:   "memory",
		PID:       os.Getpid(),
		AuthToken: apiTok,
		Token:     apiTok,
	}); err != nil {
		t.Fatalf("WriteDaemonInfo: %v", err)
	}
	if _, ok := detectDaemon(dir, "memory"); !ok {
		t.Fatal("expected detectDaemon to find in-process live test daemon")
	}

	runGitCLIMatrix(t, dir, true)
}
