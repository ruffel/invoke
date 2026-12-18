package invoke_test

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/ruffel/invoke"
	"github.com/ruffel/invoke/fake"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestTimeoutStopsTheCommandAndCarriesTheLimit(t *testing.T) {
	t.Parallel()

	const limit = 50 * time.Millisecond

	env := fake.New()
	exec := invoke.NewExecutor(env, invoke.WithTimeout(limit))

	calls := map[string]func() error{
		"run": func() error {
			_, err := exec.Run(t.Context(), invoke.New("sleep", "60"), invoke.IO{})

			return err
		},
		"text": func() error {
			_, err := exec.Text(t.Context(), invoke.New("sleep", "60"))

			return err
		},
		"lines": func() error {
			_, err := exec.Lines(t.Context(), invoke.New("sleep", "60"), func(string) {})

			return err
		},
	}

	for name, call := range calls {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			begun := time.Now()
			err := call()

			var timeout *invoke.TimeoutError

			require.ErrorAs(t, err, &timeout)
			assert.Equal(t, limit, timeout.Limit, "the error carries the limit it was given")
			assert.EqualError(t, err, "sleep: timed out after 50ms")
			assert.ErrorIs(t, err, context.DeadlineExceeded, "a timeout reads as a deadline to code that asks")
			assert.NotErrorIs(t, err, context.Canceled)
			assert.Less(t, time.Since(begun), 30*time.Second, "the command must be stopped, not waited for")
		})
	}
}

func TestTimeoutIsToldFromTheCallersContext(t *testing.T) {
	t.Parallel()

	env := fake.New()

	var timeout *invoke.TimeoutError

	t.Run("canceled", func(t *testing.T) {
		t.Parallel()

		ctx, cancel := context.WithCancel(t.Context())
		time.AfterFunc(20*time.Millisecond, cancel)

		_, err := invoke.Run(ctx, env, invoke.New("sleep", "60"), invoke.IO{}, invoke.WithTimeout(time.Minute))

		require.ErrorIs(t, err, context.Canceled)
		assert.NotErrorAs(t, err, &timeout, "the caller stopped it; the limit did not")
	})

	t.Run("the caller's own deadline", func(t *testing.T) {
		t.Parallel()

		ctx, cancel := context.WithTimeout(t.Context(), 20*time.Millisecond)
		defer cancel()

		_, err := invoke.Run(ctx, env, invoke.New("sleep", "60"), invoke.IO{}, invoke.WithTimeout(time.Minute))

		require.ErrorIs(t, err, context.DeadlineExceeded)
		assert.NotErrorAs(t, err, &timeout, "a deadline on the caller's context is the context's error")
	})
}

func TestTimeoutLeavesACommandThatFinishedAlone(t *testing.T) {
	t.Parallel()

	env := fake.New()

	out, err := invoke.Text(t.Context(), env, invoke.New("echo", "done"), invoke.WithTimeout(time.Minute))
	require.NoError(t, err)
	assert.Equal(t, "done", out)

	_, err = invoke.Run(t.Context(), env, invoke.Shell("exit 3"), invoke.IO{}, invoke.WithTimeout(time.Minute))

	var exitErr *invoke.ExitError

	require.ErrorAs(t, err, &exitErr, "a command that failed inside its limit reports its exit status")
	assert.Equal(t, 3, exitErr.Code)
}

func TestTimeoutIsPerAttemptAndNeverRetried(t *testing.T) {
	t.Parallel()

	// Two attempts fail to start, each inside its limit, and the third
	// runs out of time. Were the limit on the call it would have passed
	// during the backoff; were a timeout retryable there would be a
	// fourth start.
	const limit = 150 * time.Millisecond

	env := &hangingEnv{failStarts: 2}
	exec := invoke.NewExecutor(env,
		invoke.WithRetry(5, invoke.ConstantBackoff(limit)),
		invoke.WithTimeout(limit))

	_, err := exec.Run(t.Context(), invoke.New("deploy"), invoke.IO{})

	var timeout *invoke.TimeoutError

	require.ErrorAs(t, err, &timeout)
	assert.Equal(t, 3, env.starts, "an attempt that timed out is not run again")
}

func TestTimeoutPerCallOverridesTheExecutors(t *testing.T) {
	t.Parallel()

	exec := invoke.NewExecutor(fake.New(), invoke.WithTimeout(time.Nanosecond))

	out, err := exec.Text(t.Context(), invoke.New("echo", "unhurried"), invoke.WithTimeout(0))
	require.NoError(t, err, "a zero limit lifts the executor's")
	assert.Equal(t, "unhurried", out)

	_, err = exec.Text(t.Context(), invoke.New("echo"), invoke.WithTimeout(-time.Second))
	require.Error(t, err)
	assert.Contains(t, err.Error(), "negative")
}

// hangingEnv fails its first failStarts starts with a TransportError and
// then starts a process that ends only when its context does.
type hangingEnv struct {
	scriptEnv

	failStarts int
	starts     int
}

func (e *hangingEnv) Start(ctx context.Context, _ invoke.Command, _ invoke.IO) (invoke.Process, error) {
	e.starts++
	if e.starts <= e.failStarts {
		return nil, transportErr()
	}

	return &hangingProcess{ctx: ctx}, nil
}

type hangingProcess struct{ ctx context.Context } //nolint:containedctx // The process a context owns.

func (p *hangingProcess) Wait() (invoke.Result, error) {
	<-p.ctx.Done()

	return invoke.Result{ExitCode: -1}, errors.Join(errors.New("wait"), p.ctx.Err())
}

func (p *hangingProcess) Signal(invoke.Signal) error { return nil }
func (p *hangingProcess) Close() error               { return nil }
