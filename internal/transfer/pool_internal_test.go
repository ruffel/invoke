package transfer

import (
	"context"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestCopyPoolDropsWorkOnceCanceled pins the two ways a task can meet a
// canceled pool, both of which must end without the task running: one
// submitted while the workers are busy, which the pool must refuse
// rather than queue; and one a worker receives after the cancellation,
// which it must drain rather than start.
func TestCopyPoolDropsWorkOnceCanceled(t *testing.T) {
	t.Parallel()

	pool := newCopyPool(t.Context(), Concurrency{Entries: 1, Large: 1})

	started := make(chan struct{})
	release := make(chan struct{})

	pool.submit(0, func(context.Context) error {
		close(started)
		<-release

		return nil
	})

	<-started // The only worker is now busy.

	pool.cancel()

	var ran atomic.Bool

	late := func(context.Context) error {
		ran.Store(true)

		return nil
	}

	// Refused: the worker cannot receive, and the pool is canceled, so
	// submit must return rather than wait for a worker that would only
	// discard the task anyway.
	pool.submit(0, late)

	close(release)

	// Delivered anyway, bypassing submit's guard: what a task that won
	// the race against the cancellation looks like from the worker's
	// side.
	pool.tasks <- late

	require.NoError(t, pool.wait(), "no task failed; the pool must report nothing")
	assert.False(t, ran.Load(), "a task reaching a canceled pool must not run")
}

// TestLargeFilesAreHeldToTheirOwnLimit checks large files, which buffer
// what they have in flight, never run wider than their limit, and that
// waiting for their turn leaves the other workers to small ones.
func TestLargeFilesAreHeldToTheirOwnLimit(t *testing.T) {
	t.Parallel()

	const limit = 2

	pool := newCopyPool(t.Context(), Concurrency{Entries: 8, Large: limit})

	var running, most, small atomic.Int32

	release := make(chan struct{})
	submitted := make(chan struct{})

	go func() {
		defer close(submitted)

		for range 6 {
			pool.submit(largeFile+1, func(context.Context) error {
				here := running.Add(1)
				defer running.Add(-1)

				for seen := most.Load(); here > seen && !most.CompareAndSwap(seen, here); {
					seen = most.Load()
				}

				<-release

				return nil
			})
		}
	}()

	// While the large ones hold their places, small ones go on.
	for range 20 {
		pool.submit(largeFile, func(context.Context) error {
			small.Add(1)

			return nil
		})
	}

	assert.Eventually(t, func() bool { return small.Load() == 20 && running.Load() == limit },
		5*time.Second, time.Millisecond, "small files waited for large ones")

	close(release)
	<-submitted
	require.NoError(t, pool.wait())
	assert.Equal(t, int32(limit), most.Load())
}
