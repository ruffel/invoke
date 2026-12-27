package lifetime_test

import (
	"context"
	"testing"

	"github.com/ruffel/invoke"
	"github.com/ruffel/invoke/internal/lifetime"
	"github.com/stretchr/testify/require"
)

// TestAnOperationEndingAsCloseBeginsReportsClose checks an operation that
// finishes once the Environment has begun refusing calls is reported as
// stopped by Close, even though its context may not have been canceled yet.
// Close gets to that in moments, so the window is tried many times.
func TestAnOperationEndingAsCloseBeginsReportsClose(t *testing.T) {
	t.Parallel()

	for range 500 {
		life := lifetime.New()
		started := make(chan struct{})
		result := make(chan error, 1)

		go func() {
			result <- life.Run(t.Context(), func(context.Context) error {
				close(started)

				for life.Err() == nil { //nolint:revive // Spins so as to end as soon as Close begins.
				}

				return nil
			})
		}()

		<-started
		life.Close()

		require.ErrorIs(t, <-result, invoke.ErrClosed)
	}
}
