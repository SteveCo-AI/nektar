package main

import (
	"context"
	"testing"
	"time"

	"github.com/kryptokrates/nektar/internal/memory"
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
