package main

import (
	"bytes"
	"io"
	"os"
	"strings"
	"testing"

	"github.com/kryptokrates/nektar/internal/ingest"
)

func TestIngestCLI_FlagsAfterPositionalAndPendingRichTerminalOutput(t *testing.T) {
	// 1. Verify `nektar ingest ./vault --dry-run -repo demo` parses flags even after positional path.
	flags, pos := splitFlagsAndPositional([]string{"./vault", "--dry-run", "-repo", "demo"}, ingestValueFlags)
	if len(pos) != 1 || pos[0] != "./vault" {
		t.Fatalf("expected positional [./vault], got %v", pos)
	}
	if strings.Join(flags, " ") != "--dry-run -repo demo" {
		t.Fatalf("unexpected flags slice: %v", flags)
	}

	// 2. Verify terminal-only CLI prints clear PendingRichFiles guidance & docked-AI prompt (Watchout #1).
	oldStdout := os.Stdout
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	os.Stdout = w

	printHumanIngestSummary(&ingest.Result{
		OK:               true,
		Repo:             "research",
		Branch:           "main",
		Source:           "./vault",
		CommittedFiles:   2,
		CreatedFragments: 4,
		PendingRichFiles: []ingest.PendingRichFile{
			{
				Path:         "papers/whitepaper.pdf",
				MediaType:    "application/pdf",
				Size:         1048576,
				SourceSHA256: "abcdef0123456789abcdef0123456789abcdef0123456789abcdef0123456789",
			},
		},
	}, nil)

	_ = w.Close()
	os.Stdout = oldStdout
	var buf bytes.Buffer
	_, _ = io.Copy(&buf, r)
	out := buf.String()

	if !strings.Contains(out, "papers/whitepaper.pdf") || !strings.Contains(out, "sha256:abcdef012345") {
		t.Fatalf("expected pending rich file listed in terminal output, got:\n%s", out)
	}
	if !strings.Contains(out, "Extract and ingest the pending rich files for Nektar repo research") {
		t.Fatalf("expected actionable docked-AI tip in terminal output, got:\n%s", out)
	}
}
