package main

import (
	"path/filepath"
	"strings"
	"testing"
)

func TestGitStyleMemoryCLIEndToEnd(t *testing.T) {
	t.Setenv("NEKTAR_ISOLATED_DAEMON", "1")
	dir := t.TempDir()
	baseFlags := []string{"-data-dir", dir, "-network", "memory"}

	run := func(name string, fn func([]string) error, extra ...string) {
		t.Helper()
		args := append(append([]string{}, extra...), baseFlags...)
		if err := fn(args); err != nil {
			t.Fatalf("nektar %s %v failed: %v", name, extra, err)
		}
	}

	// 1. Switch active HEAD to memory "ops" without ever passing -repo or -shard on subsequent commands!
	run("switch", cmdSwitch, "ops")
	head := readActiveHead(dir)
	if head.Memory != "ops" || head.Branch != "main" {
		t.Fatalf("unexpected HEAD after switch: %+v", head)
	}

	// 2. Commit v1 to active memory "ops", anchor (-> auto anchor/0 tag), list memories & log.
	run("commit(v1)", cmdCommit, "-m", "init ops policy", "-path", "policy.md", "-text", "Cap spend at 100 sats\nKeep logs clean\n", "-public")
	run("anchor(0)", cmdAnchor)
	run("memories", cmdMemories, "-json")
	run("log", cmdLog, "-n", "5")
	run("tree", cmdTree)

	// 3. Create working branch via `switch ops working/exp -c`, commit a change, diff main..working/exp, then switch back & merge!
	run("switch(-c)", cmdSwitch, "ops", "working/exp", "-c")
	run("commit(exp)", cmdCommit, "-m", "raise spend cap", "-path", "policy.md", "-text", "Cap spend at 250 sats\nKeep logs clean\nEnable alert\n", "-public")
	run("diff", cmdDiff, "anchor/0..working/exp")

	run("switch(main)", cmdSwitch, "ops", "main")
	run("merge", cmdMerge, "working/exp", "-m", "merge working/exp")

	// 4. Tag, blame, show, bisect!
	run("tag(create)", cmdTag, "v1.0", "-m", "release v1.0")
	run("tag(list)", cmdTag)
	run("blame", cmdBlame, "policy.md")
	run("show", cmdShow, "v1.0")
	run("bisect", cmdBisect, "-good", "anchor/0", "-query", "250 sats")

	// 5. Export .nkt capsule, verify .nkt capsule AND verify local memory chain via unified `nektar verify`, then import into "ops-copy"!
	capPath := filepath.Join(t.TempDir(), "ops.nkt")
	run("export", cmdExport, "-out", capPath)
	run("verify(capsule)", cmdVerify, capPath)
	run("verify(memory)", cmdVerify, "ops")
	run("import", cmdImport, capPath, "-memory", "ops-copy")

	// 6. Ensure `repo` subcommand is completely removed from cliCommands!
	if _, exists := cliCommands["repo"]; exists {
		t.Fatal("legacy `nektar repo` command must not exist in cliCommands")
	}
	for _, wantCmd := range []string{"memories", "switch", "commit", "log", "show", "diff", "blame", "tree", "rm", "forget", "branch", "merge", "tag", "revert", "cherry-pick", "bisect", "checkout", "export"} {
		if _, ok := cliCommands[wantCmd]; !ok {
			t.Fatalf("missing top-level Git memory command %q in cliCommands", wantCmd)
		}
	}
	_ = strings.TrimSpace
}
