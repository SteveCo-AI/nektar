package memory

import (
	"context"
	"strings"
	"testing"

	"github.com/kryptokrates/nektar/internal/bstack"
	"github.com/kryptokrates/nektar/internal/chain"
	"github.com/kryptokrates/nektar/internal/policy"
	"github.com/kryptokrates/nektar/internal/reasoning"
	"github.com/kryptokrates/nektar/internal/store"
)

func newTestProvenanceService(t *testing.T) *Service {
	t.Helper()
	ctx := context.Background()
	db, err := store.Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	port, err := chain.Open(ctx, chain.Config{Network: "memory", DataDir: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = port.Close() })
	svc, err := New(db, port, bstack.NewGroupRegistry(), bstack.NewMemoryObjectStore(), Config{
		VerifyBaseURL: "http://127.0.0.1:18420/v1/verify",
	})
	if err != nil {
		t.Fatal(err)
	}
	return svc
}

func TestProvenanceSpansStrictWordsOnly(t *testing.T) {
	ctx := context.Background()
	svc := newTestProvenanceService(t)

	f1, err := svc.Remember(ctx, RememberInput{
		Shard: "trip",
		Path:  "notes/family.md",
		Text:  "Mom is strictly allergic to peanuts.",
	})
	if err != nil {
		t.Fatal(err)
	}
	f2, err := svc.Remember(ctx, RememberInput{
		Shard: "trip",
		Path:  "notes/budget.md",
		Text:  "Total budget for the Japan trip is $2,000.",
	})
	if err != nil {
		t.Fatal(err)
	}
	f3, err := svc.Remember(ctx, RememberInput{
		Shard: "trip",
		Path:  "notes/flights.md",
		Text:  "Flight NH204 lands in Tokyo on May 10.",
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := svc.AnchorShard(ctx, "trip"); err != nil {
		t.Fatal(err)
	}

	ga, err := svc.GroundedAnswer(ctx, GroundedAnswerInput{
		Claims: []reasoning.Claim{
			{
				Text: "In Tokyo on May 10, avoid peanuts for Mom and stay under the Japan trip budget $2,000 (around $45).",
				Cites: []reasoning.FragmentRef{
					{Shard: "trip", Seq: f1.Seq},
					{Shard: "trip", Seq: f2.Seq},
					{Shard: "trip", Seq: f3.Seq},
				},
				Quotes: []reasoning.QuoteCite{
					{Quote: "Mom is strictly allergic to peanuts", Shard: "trip", Seq: f1.Seq},
					{Quote: "Total budget for the Japan trip is $2,000", Shard: "trip", Seq: f2.Seq},
					{Quote: "lands in Tokyo on May 10", Shard: "trip", Seq: f3.Seq},
				},
			},
		},
	})
	if err != nil {
		t.Fatalf("GroundedAnswer: %v", err)
	}
	if ga.Ungrounded {
		t.Fatalf("expected grounded answer, got ungrounded: %s", ga.UngroundedReason)
	}
	if len(ga.Sources) != 3 {
		t.Fatalf("expected 3 cited sources, got %d", len(ga.Sources))
	}
	if ga.Sources[0].Label != "family" || ga.Sources[1].Label != "budget" || ga.Sources[2].Label != "flights" {
		t.Fatalf("unexpected source labels: %+v", ga.Sources)
	}

	// Verify strict spans include ONLY verified memory words and NEVER AI guesses like "$45" or "ramen".
	for _, sp := range ga.VerifiedSpans {
		lower := strings.ToLower(sp.Text)
		if strings.Contains(lower, "45") || strings.Contains(lower, "ramen") || strings.Contains(lower, "around") {
			t.Fatalf("AI unverified guess was erroneously marked as strict verified word: %+v", sp)
		}
	}
	wantMem1 := FormatMemoryURL("http://127.0.0.1:18420", f1.Shard, f1.Seq, ga.ReceiptToken, 1, "")
	wantMem2 := FormatMemoryURL("http://127.0.0.1:18420", f2.Shard, f2.Seq, ga.ReceiptToken, 2, "")
	wantMem3 := FormatMemoryURL("http://127.0.0.1:18420", f3.Shard, f3.Seq, ga.ReceiptToken, 3, "")
	if ga.Sources[0].MemoryURL != wantMem1 || ga.Sources[0].VerifyAnchor != ga.VerifyURL+"#cite-1" {
		t.Fatalf("unexpected MemoryURL/VerifyAnchor on source 0: %+v", ga.Sources[0])
	}
	if !strings.Contains(ga.LinkedAnswer, "[peanuts]("+wantMem1+")") {
		t.Fatalf("expected peanuts linked to local MemoryURL %s, got: %s", wantMem1, ga.LinkedAnswer)
	}
	if !strings.Contains(ga.LinkedAnswer, "$2,000]("+wantMem2+")") {
		t.Fatalf("expected $2,000 phrase linked to local MemoryURL %s, got: %s", wantMem2, ga.LinkedAnswer)
	}
	if !strings.Contains(ga.LinkedAnswer, "[Tokyo on May 10]("+wantMem3+")") {
		t.Fatalf("expected Tokyo on May 10 linked to local MemoryURL %s, got: %s", wantMem3, ga.LinkedAnswer)
	}
	if strings.Contains(ga.Sources[0].Snippet, "consensus_time(") {
		t.Fatalf("internal consensus_time atom leaked into Snippet: %q", ga.Sources[0].Snippet)
	}
	if strings.Contains(ga.LinkedAnswer, "[$45]") || strings.Contains(ga.LinkedAnswer, "[around $45]") {
		t.Fatalf("unverified AI guess '$45' MUST NOT be hyperlinked: %s", ga.LinkedAnswer)
	}
	if !strings.Contains(ga.RefLinkedAnswer, "[peanuts][1]") || !strings.Contains(ga.RefLinkedAnswer, "[1]: "+wantMem1) {
		t.Fatalf("expected reference-style Markdown link to MemoryURL for peanuts, got: %s", ga.RefLinkedAnswer)
	}
	if strings.Contains(ga.RefLinkedAnswer, "[$45]") {
		t.Fatalf("unverified AI guess '$45' MUST NOT be reference-linked: %s", ga.RefLinkedAnswer)
	}
	// Public remote verifier URL MUST never leak 127.0.0.1 Memory Hyperlinks.
	pubLinked := BuildLinkedAnswerWithSources(ga.Answer, ga.VerifiedSpans, ga.Sources, "https://verify.nektar.run/#"+ga.ReceiptToken)
	if !strings.Contains(pubLinked, "https://verify.nektar.run/?cite=1#"+ga.ReceiptToken) || strings.Contains(pubLinked, "127.0.0.1") {
		t.Fatalf("remote public verifyURL must stay on verify host without leaking loopback: %s", pubLinked)
	}
	// Nested shard names must escape cleanly while preserving `/` separators.
	if got := FormatMemoryURL("http://127.0.0.1:18420", "bought/mainnet-v1", 4, "nektarr1.abc", 2, ""); got != "http://127.0.0.1:18420/m/bought/mainnet-v1/4?cite=2&receipt=nektarr1.abc" {
		t.Fatalf("FormatMemoryURL nested shard = %q", got)
	}
	if got := FormatCiteURL("https://verify.nektar.run/#nektarr1.abc", 2); got != "https://verify.nektar.run/?cite=2#nektarr1.abc" {
		t.Fatalf("FormatCiteURL fragment URL = %q, want ?cite=2#nektarr1.abc", got)
	}
	if got := FormatCiteURL("http://127.0.0.1:18420/v1/verify/nektarr1.abc", 2); got != "http://127.0.0.1:18420/v1/verify/nektarr1.abc#cite-2" {
		t.Fatalf("FormatCiteURL path URL = %q, want #cite-2", got)
	}
	if !strings.Contains(ga.TraceText, "Nektar verified memory trace (3 sources):") {
		t.Fatalf("expected concise TraceText, got: %s", ga.TraceText)
	}

	// VerifyReceipt should also carry Sources and VerifiedSpans.
	ver, err := svc.VerifyReceipt(ctx, ga.ReceiptToken)
	if err != nil || !ver.OK {
		t.Fatalf("VerifyReceipt: err=%v ver=%+v", err, ver)
	}
	if len(ver.Sources) != 3 || len(ver.VerifiedSpans) == 0 {
		t.Fatalf("expected VerifyReceipt to populate sources (%d) and spans (%d)", len(ver.Sources), len(ver.VerifiedSpans))
	}
}

func TestLineageWithTextAuthorizedHistoryChain(t *testing.T) {
	ctx := context.Background()
	svc := newTestProvenanceService(t)

	v1, err := svc.Remember(ctx, RememberInput{
		Shard: "trip",
		Path:  "notes/budget.md",
		Text:  "Total budget is $1,500.",
	})
	if err != nil {
		t.Fatal(err)
	}
	v2, err := svc.Remember(ctx, RememberInput{
		Shard:      "trip",
		Path:       "notes/budget.md",
		Text:       "Total budget is $2,000.",
		Supersedes: v1.Seq,
	})
	if err != nil {
		t.Fatal(err)
	}
	v3, err := svc.Remember(ctx, RememberInput{
		Shard:      "trip",
		Path:       "notes/budget.md",
		Text:       "Total budget is $3,000 and Dad wants sushi.",
		Supersedes: v2.Seq,
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := svc.AnchorShard(ctx, "trip"); err != nil {
		t.Fatal(err)
	}

	rep, err := svc.LineageWithTextAuthorized(ctx, "trip", v2.Seq, ownerPrincipal(), true)
	if err != nil {
		t.Fatalf("LineageWithTextAuthorized: %v", err)
	}
	if rep.Root.Seq != v2.Seq || rep.Root.Snippet != "Total budget is $2,000." {
		t.Fatalf("unexpected root node: %+v", rep.Root)
	}
	if len(rep.Ancestors) != 1 || rep.Ancestors[0].Seq != v1.Seq || rep.Ancestors[0].Snippet != "Total budget is $1,500." {
		t.Fatalf("expected v1 ancestor with text, got: %+v", rep.Ancestors)
	}
	if len(rep.Descendants) != 1 || rep.Descendants[0].Seq != v3.Seq || !strings.Contains(rep.Descendants[0].Snippet, "$3,000") {
		t.Fatalf("expected v3 descendant with text, got: %+v", rep.Descendants)
	}
	if !rep.Root.Settled {
		t.Fatalf("expected anchored memory node Settled=true")
	}

	// Verify includeText=false omits snippets cleanly.
	repNoText, err := svc.LineageWithTextAuthorized(ctx, "trip", v2.Seq, policy.Principal{Type: "Agent", ID: "owner", Level: 100}, false)
	if err != nil {
		t.Fatal(err)
	}
	if repNoText.Root.Snippet != "" {
		t.Fatalf("expected empty snippet when includeText=false, got %q", repNoText.Root.Snippet)
	}
}
