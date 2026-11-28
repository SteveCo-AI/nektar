package deals

import (
	"testing"

	"go.uber.org/goleak"
)

func TestMain(m *testing.M) {
	goleak.VerifyTestMain(m,
		// go-workflows coroutine scheduler parks workflow coroutines in coState.yield.
		goleak.IgnoreTopFunction("github.com/cschleiden/go-workflows/internal/sync.(*coState).yield"),
	)
}
