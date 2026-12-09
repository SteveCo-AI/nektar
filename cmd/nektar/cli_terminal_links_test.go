package main

import (
	"bytes"
	"strings"
	"testing"

	"github.com/kryptokrates/nektar/internal/memory"
)

func TestRenderTerminalGroundedAnswerOSC8AndPlain(t *testing.T) {
	ans := "Refund cap is $500 under policy v2.3 (guess: maybe $45)."
	start1 := strings.Index(ans, "$500")
	start2 := strings.Index(ans, "policy v2.3")
	spans := []memory.VerifiedSpan{
		{Text: "$500", Start: start1, End: start1 + len("$500"), SourceIndex: 1},
		{Text: "policy v2.3", Start: start2, End: start2 + len("policy v2.3"), SourceIndex: 2},
	}
	pathURL := "http://127.0.0.1:18420/v1/verify/nektarr1.abc123"

	// 1. Plain mode (piped / NO_COLOR) -> zero ANSI escape bytes.
	plain := RenderTerminalGroundedAnswer(ans, spans, pathURL, false)
	if plain != ans || strings.Contains(plain, "\x1b") {
		t.Fatalf("plain mode must emit zero ANSI escapes, got %q", plain)
	}

	// 2. Styled TTY mode -> wraps ONLY verified phrases in OSC 8 + amber underline, leaving "$45" unstyled.
	styled := RenderTerminalGroundedAnswer(ans, spans, pathURL, true)
	want1 := "\x1b]8;;" + pathURL + "#cite-1\x1b\\\x1b[4;33m$500\x1b[0m\x1b]8;;\x1b\\"
	want2 := "\x1b]8;;" + pathURL + "#cite-2\x1b\\\x1b[4;33mpolicy v2.3\x1b[0m\x1b]8;;\x1b\\"
	if !strings.Contains(styled, want1) || !strings.Contains(styled, want2) {
		t.Fatalf("expected OSC 8 + underline spans in styled output, got %q", styled)
	}
	if strings.Contains(styled, "\x1b[4;33m$45") {
		t.Fatalf("unverified phrase '$45' must never be underlined/linked: %q", styled)
	}

	// 3. Fragment-preserving verify URL uses ?cite=N#token without double-hash.
	fragURL := "https://verify.nektar.run/#nektarr1.abc123"
	fragStyled := RenderTerminalGroundedAnswer(ans, spans[:1], fragURL, true)
	if !strings.Contains(fragStyled, "\x1b]8;;https://verify.nektar.run/?cite=1#nektarr1.abc123\x1b\\") {
		t.Fatalf("expected single-hash ?cite=1#token OSC 8 link, got %q", fragStyled)
	}

	// 4. Control bytes in URL are stripped before OSC 8 framing.
	dirty := RenderTerminalHyperlink("verify", "http://127.0.0.1:18420/v1/verify/tok\x1b[31m\x07", true)
	if strings.Contains(dirty, "\x07") || strings.Contains(dirty, "\x1b[31m") {
		t.Fatalf("control bytes were not stripped from OSC 8 URL: %q", dirty)
	}

	// 5. ShouldUseTerminalLinks honors NO_COLOR and non-TTY buffers.
	var buf bytes.Buffer
	t.Setenv("NEKTAR_CLI_LINKS", "")
	t.Setenv("NO_COLOR", "")
	if ShouldUseTerminalLinks(&buf) {
		t.Fatal("non-TTY bytes.Buffer should not enable terminal links")
	}
	t.Setenv("NEKTAR_CLI_LINKS", "1")
	if !ShouldUseTerminalLinks(&buf) {
		t.Fatal("NEKTAR_CLI_LINKS=1 should force-enable terminal links")
	}
	t.Setenv("NEKTAR_CLI_LINKS", "0")
	if ShouldUseTerminalLinks(&buf) {
		t.Fatal("NEKTAR_CLI_LINKS=0 should disable terminal links")
	}

	// 6. Dual-Link OSC 8: local origins link directly to cs.MemoryURL while remote public origins stay on verify host.
	localMemURL := "http://127.0.0.1:18420/m/policy/1?cite=1&receipt=nektarr1.abc123"
	srcs := []memory.CitedSource{
		{Index: 1, Shard: "policy", Seq: 1, MemoryURL: localMemURL, VerifyAnchor: pathURL + "#cite-1"},
	}
	dualLocal := RenderTerminalGroundedAnswerWithSources(ans, spans[:1], srcs, pathURL, true)
	if !strings.Contains(dualLocal, "\x1b]8;;"+localMemURL+"\x1b\\\x1b[4;33m$500\x1b[0m\x1b]8;;\x1b\\") {
		t.Fatalf("expected local OSC 8 span to jump to MemoryURL, got %q", dualLocal)
	}
	dualRemote := RenderTerminalGroundedAnswerWithSources(ans, spans[:1], srcs, fragURL, true)
	if strings.Contains(dualRemote, "127.0.0.1") || !strings.Contains(dualRemote, "https://verify.nektar.run/?cite=1#nektarr1.abc123") {
		t.Fatalf("remote public verifyURL must stay on verify host without leaking 127.0.0.1: %q", dualRemote)
	}
}
