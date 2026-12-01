package chaos_test

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/kryptokrates/nektar/internal/autonomy"
	"github.com/kryptokrates/nektar/internal/chain"
	"github.com/kryptokrates/nektar/internal/eventbus"
	"github.com/kryptokrates/nektar/internal/memory"
)

func TestEventBusOverflowCatchUpAndConsensusWatchdogBreakerE2E(t *testing.T) {
	ctx := context.Background()

	t.Run("EventBusSlowConsumerOverflowCoalescedWakeupAndDBCatchUp", func(t *testing.T) {
		shared := chain.NewSharedMemoryChain()
		dir := t.TempDir()
		db, port, _, mem := openDiskNode(t, ctx, dir, shared)
		defer func() {
			_ = mem.Close()
			_ = port.Close()
			_ = db.Close()
		}()

		bus := eventbus.New()
		sub := bus.Subscribe([]string{"shard:*"}, 64)
		defer sub.Close()

		// Persist 300 real fragments while publishing 300 events without draining `sub` -> forces buffer overflow!
		for i := range 300 {
			res, err := mem.Remember(ctx, memory.RememberInput{
				Shard:  "ops",
				Text:   fmt.Sprintf("burst event #%d for cursor catch-up", i+1),
				Public: true,
			})
			if err != nil {
				t.Fatalf("Remember %d: %v", i, err)
			}
			bus.Publish("shard:ops", "fragment_remembered", map[string]any{"seq": res.Seq})
		}

		// Slow consumer wakes up, observes TakeGap() == true, and catches up lossless from SQLite!
		if !sub.TakeGap() {
			t.Fatal("expected slow consumer buffer saturation to flag TakeGap() == true")
		}
		select {
		case <-sub.Wake():
		default:
			t.Fatal("expected coalesced non-blocking wakeup on sub.Wake()")
		}
		frags, err := db.ListFragments("ops")
		if err != nil || len(frags) != 300 {
			t.Fatalf("expected SQLite catch-up after gap to recover all 300 fragments, got len=%d err=%v", len(frags), err)
		}
	})

	t.Run("ConsensusWatchdogClockSkewBreakerHaltsAndRecoversAutonomousSpend", func(t *testing.T) {
		shared := chain.NewSharedMemoryChain()
		dir := t.TempDir()
		db, port, _, mem := openDiskNode(t, ctx, dir, shared)
		defer func() {
			_ = mem.Close()
			_ = port.Close()
			_ = db.Close()
		}()

		var simulatedNowUnix atomic.Int64
		baseUnix := time.Now().UTC().Unix()
		simulatedNowUnix.Store(baseUnix)

		// Live HTTPS Date peer returning authoritative UTC Date header.
		dateSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Date", time.Unix(baseUnix, 0).UTC().Format(http.TimeFormat))
			w.WriteHeader(http.StatusOK)
		}))
		defer dateSrv.Close()

		var mtpUnix atomic.Uint32
		mtpUnix.Store(uint32(baseUnix - 600))
		var tipUnix atomic.Uint32
		tipUnix.Store(uint32(baseUnix - 60))

		wd := autonomy.NewWatchdog(autonomy.Config{
			TripSkew:           25 * time.Second,
			RecoverConsecutive: 2,
			HTTPDateURLs:       []string{dateSrv.URL},
			HTTPClient:         dateSrv.Client(),
			Now:                func() time.Time { return time.Unix(simulatedNowUnix.Load(), 0) },
			ConsensusTipProbe:  func(_ context.Context) (uint32, uint32, error) { return tipUnix.Load(), mtpUnix.Load(), nil },
		})
		port.SpendGuard().SetPreCheck(wd.AllowAutonomousSpend)

		// 1. Healthy baseline: AnchorShard succeeds cleanly.
		if _, err := mem.Remember(ctx, memory.RememberInput{Shard: "ops", Text: "baseline note 1", Public: true}); err != nil {
			t.Fatal(err)
		}
		if _, err := wd.CheckClockNow(ctx); err != nil {
			t.Fatalf("baseline CheckClockNow: %v", err)
		}
		if _, err := mem.AnchorShard(ctx, "ops"); err != nil {
			t.Fatalf("expected healthy baseline AnchorShard to succeed, got %v", err)
		}

		// 2. Backward clock lag behind BSV PoW MedianTimePast (-40s behind MTP): MUST trip breaker fail-closed!
		mtpUnix.Store(uint32(baseUnix + 40))
		if _, err := wd.CheckClockNow(ctx); err != nil {
			t.Fatalf("lag CheckClockNow: %v", err)
		}
		if _, err := mem.Remember(ctx, memory.RememberInput{Shard: "ops", Text: "halted note 2", Public: true}); err != nil {
			t.Fatal(err)
		}
		if _, err := mem.AnchorShard(ctx, "ops"); !errors.Is(err, autonomy.ErrClockSkewTripped) {
			t.Fatalf("expected AnchorShard to fail closed with ErrClockSkewTripped on MTP lag, got %v", err)
		}

		// 3. Recovery hysteresis: 1 healthy poll stays paused; 2nd consecutive healthy poll re-arms spending!
		mtpUnix.Store(uint32(baseUnix - 600))
		_, _ = wd.CheckClockNow(ctx)
		if err := wd.AllowAutonomousSpend(); !errors.Is(err, autonomy.ErrClockSkewTripped) {
			t.Fatalf("expected 1st healthy poll to remain in hysteresis pause, got %v", err)
		}
		_, _ = wd.CheckClockNow(ctx)
		if err := wd.AllowAutonomousSpend(); err != nil {
			t.Fatalf("expected 2nd healthy poll to clear clock-skew trip, got %v", err)
		}

		// 4. Forward clock jump (+90s ahead of real HTTPS Date): MUST also trip breaker before +-60s Hub auth fails!
		simulatedNowUnix.Store(baseUnix + 90)
		_, _ = wd.CheckClockNow(ctx)
		if _, err := mem.AnchorShard(ctx, "ops"); !errors.Is(err, autonomy.ErrClockSkewTripped) {
			t.Fatalf("expected +90s forward clock jump to trip Watchdog breaker, got %v", err)
		}

		// Restore aligned clock and verify AnchorShard resumes cleanly!
		simulatedNowUnix.Store(baseUnix)
		_, _ = wd.CheckClockNow(ctx)
		_, _ = wd.CheckClockNow(ctx)
		if _, err := mem.AnchorShard(ctx, "ops"); err != nil {
			t.Fatalf("expected AnchorShard to succeed after clock recovery, got %v", err)
		}
	})
}
