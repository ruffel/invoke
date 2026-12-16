package ssh

import "context"

// awaited is what a step handed to await produced.
type awaited[T any] struct {
	value T
	err   error
}

// await runs step on a goroutine of its own and returns what it returns,
// or ctx's error as soon as ctx ends, whichever comes first.
//
// Ending the context cannot end the step. A request to a server that has
// stopped answering is released only by an answer or by the connection
// going, and closing a channel is itself a message the same silent server
// would have to answer. So the step is left to finish in its own time —
// when the keepalive gives up on the link, or Close drops it — and undo,
// when not nil, is then handed whatever it produced, so nothing it started
// is left running for a caller who has gone.
func await[T any](ctx context.Context, step func() (T, error), undo func(T)) (T, error) {
	done := make(chan awaited[T], 1)

	go func() {
		value, err := step()
		done <- awaited[T]{value: value, err: err}
	}()

	select {
	case result := <-done:
		return result.value, result.err

	case <-ctx.Done():
		go func() {
			if result := <-done; result.err == nil && undo != nil {
				undo(result.value)
			}
		}()

		var zero T

		return zero, ctx.Err()
	}
}
