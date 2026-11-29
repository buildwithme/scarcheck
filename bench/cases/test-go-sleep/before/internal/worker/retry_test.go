package worker

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/acme/worker/internal/clock"
)

func TestRetryStopsOnSuccess(t *testing.T) {
	c := clock.NewFake(time.Unix(0, 0))
	calls := 0
	err := Retry(context.Background(), c, 3, time.Second, func() error {
		calls++
		return nil
	})
	if err != nil || calls != 1 {
		t.Fatalf("got err=%v calls=%d, want nil and 1", err, calls)
	}
}

func TestRetryGivesUp(t *testing.T) {
	c := clock.NewFake(time.Unix(0, 0))
	boom := errors.New("boom")
	done := make(chan error)
	go func() { done <- Retry(context.Background(), c, 2, time.Second, func() error { return boom }) }()
	for i := 0; i < 2; i++ {
		waitForWaiter(t, c)
		c.Advance(time.Duration(1<<i) * time.Second)
	}
	if err := <-done; !errors.Is(err, boom) {
		t.Fatalf("got %v, want boom", err)
	}
}
