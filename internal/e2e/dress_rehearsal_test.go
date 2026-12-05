package e2e

import (
	"context"
	"testing"
	"time"
)

func TestOperationMainnetDressRehearsal(t *testing.T) {
	RunCrashAfterBroadcastChildIfRequested()

	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	defer cancel()

	rep, err := RunDressRehearsal(ctx, DressRehearsalConfig{
		WorkDir:    t.TempDir(),
		SwarmWidth: 50,
	})
	if rep != nil {
		t.Log("\n" + rep.FormatMarkdown())
	}
	if err != nil {
		t.Fatalf("Operation Mainnet Dress Rehearsal failed: %v", err)
	}
	if !rep.Conservation.ExactMatch || rep.Conservation.DiscrepancySats != 0 {
		t.Fatalf("Satoshi conservation violation: %+v", rep.Conservation)
	}
}
