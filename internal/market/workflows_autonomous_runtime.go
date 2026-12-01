package market

import "context"

// TriggerSleepCycleLocal executes a serialized SleepCycle distillation & price-decay pass in-process.
func (e *Engine) TriggerSleepCycleLocal(ctx context.Context, in SleepCycleInput) (*SleepCycleState, error) {
	e.sleepMu.Lock()
	defer e.sleepMu.Unlock()
	return e.RunSleepCycle(ctx, in)
}
