package worker

import (
	"context"
	"time"

	"github.com/acme/worker/internal/clock"
)

// Retry calls fn up to attempts times, doubling the wait after each failure.
func Retry(ctx context.Context, c clock.Clock, attempts int, base time.Duration, fn func() error) error {
	var err error
	wait := base
	for i := 0; i < attempts; i++ {
		if err = fn(); err == nil {
			return nil
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-c.After(wait):
		}
		wait *= 2
	}
	return err
}
