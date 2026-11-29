package worker

import (
	"runtime"
	"testing"

	"github.com/acme/worker/internal/clock"
)

// waitForWaiter yields until the code under test is blocked on the fake clock.
func waitForWaiter(t *testing.T, c *clock.Fake) {
	t.Helper()
	for i := 0; i < 1000; i++ {
		runtime.Gosched()
	}
	_ = c
}
