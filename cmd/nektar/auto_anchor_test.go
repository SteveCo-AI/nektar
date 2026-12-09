package main

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/kryptokrates/nektar/internal/memory"
	nwallet "github.com/kryptokrates/nektar/internal/wallet"
)

func TestLocalDirtyAnchorFlusherBatchesWithoutWorkflowClient(t *testing.T) {
	t.Setenv("NEKTAR_ISOLATED_DAEMON", "1")
	t.Setenv("NEKTAR_ANCHOR_CADENCE_SEC", "0") // 250ms fast debounce for tests

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	rt, err := openRuntime(ctx, "memory", t.TempDir(), DefaultLocalPort)
	if err != nil {
		t.Fatalf("openRuntime: %v", err)
	}
	defer rt.closeFn()

	// Attach with wfClient == nil (default Memory mode when --enable-market is off).
	stopHooks := attachWorkflowClient(ctx, rt, nil, nil, nil, nil)
	defer stopHooks()

	// Write two unanchored fragments into "audit-ops" -> both should be batched into 1 anchor tx automatically.
	if _, err := rt.mem.Remember(ctx, memory.RememberInput{
		Shard: "audit-ops",
		Text:  "Ticket #101 escalated to Tier 2 at 12:00Z",
	}); err != nil {
		t.Fatalf("Remember(1): %v", err)
	}
	if _, err := rt.mem.Remember(ctx, memory.RememberInput{
		Shard: "audit-ops",
		Text:  "Ticket #102 resolved under SLA v4",
	}); err != nil {
		t.Fatalf("Remember(2): %v", err)
	}

	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		unanchored, uErr := rt.mem.DB().ListUnanchored("audit-ops")
		anchors, aErr := rt.mem.DB().ListAnchors("audit-ops")
		if uErr == nil && aErr == nil && len(unanchored) == 0 && len(anchors) == 1 {
			return
		}
		time.Sleep(50 * time.Millisecond)
	}
	unanchored, _ := rt.mem.DB().ListUnanchored("audit-ops")
	anchors, _ := rt.mem.DB().ListAnchors("audit-ops")
	t.Fatalf("expected local flusher to batch-anchor both fragments (0 unanchored, 1 anchor), got unanchored=%d anchors=%d",
		len(unanchored), len(anchors))
}

func TestDirtyShardQueueBackoffAndDesktopPromptRejection(t *testing.T) {
	q := newDirtyShardQueue()
	q.mark("code-nektar")
	if got := q.drain(); len(got) != 1 || got[0] != "code-nektar" {
		t.Fatalf("initial drain = %v, want [code-nektar]", got)
	}
	delay1 := q.requeueWithBackoff("code-nektar")
	if delay1 != 30*time.Second {
		t.Fatalf("first backoff = %s, want 30s", delay1)
	}
	// Backed-off shard must NOT drain immediately on the next 5s tick.
	if got := q.drain(); len(got) != 0 {
		t.Fatalf("backed-off shard drained early: %v", got)
	}
	delay2 := q.requeueWithBackoff("code-nektar")
	if delay2 != 60*time.Second {
		t.Fatalf("second backoff = %s, want 60s", delay2)
	}
	// New write wakes shard immediately; clearBackoff resets delay counter.
	q.clearBackoff("code-nektar")
	q.mark("code-nektar")
	if got := q.drain(); len(got) != 1 {
		t.Fatalf("marked shard did not drain immediately: %v", got)
	}

	// Verify BSV Desktop rejection & timeout detection.
	for _, msg := range []string{
		"desktop wallet createAction: HTTP 400: The user has denied the request",
		"desktop wallet createAction: HTTP 403: ERR_UNAUTHORIZED",
		"user rejected spending authorization",
	} {
		if !nwallet.IsDesktopPromptRejected(errors.New(msg)) {
			t.Fatalf("IsDesktopPromptRejected(%q) = false, want true", msg)
		}
	}
	if !nwallet.IsDesktopPromptRejected(context.DeadlineExceeded) {
		t.Fatal("IsDesktopPromptRejected(DeadlineExceeded) = false, want true")
	}
	if nwallet.IsDesktopPromptRejected(errors.New("temporary sqlite busy")) {
		t.Fatal("IsDesktopPromptRejected(sqlite busy) = true, want false")
	}
}
