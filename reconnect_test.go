package invoke_test

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/ruffel/invoke"
	"github.com/ruffel/invoke/fake"
	"github.com/ruffel/invoke/invoketest"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// A reconnecting environment is an Environment like any other, so it is
// held to the same contracts as the target it stands in front of.
func TestReconnectingPassesContractSuite(t *testing.T) {
	t.Parallel()

	invoketest.Verify(t, func(t invoketest.T) invoke.Environment {
		env, err := invoke.Reconnecting(t.Context(), "node-1", func(context.Context) (invoke.Environment, error) {
			return fake.New(), nil
		})
		if err != nil {
			t.Fatalf("opening: %v", err)
		}

		return env
	})
}

// link is one connection a target hands out: an Environment that can be
// told to fail the way a broken connection does, and that records
// whether it was closed.
type link struct {
	id int

	mu       sync.Mutex
	startErr error         // returned from the next Start, once
	waitErr  error         // what a command reports, when it does
	hold     chan struct{} // when set, a command runs until it is closed
	closed   atomic.Bool
	starts   atomic.Int32

	closeGate chan struct{} // when set, Close waits for it
}

func (l *link) Start(ctx context.Context, _ invoke.Command, _ invoke.IO) (invoke.Process, error) {
	l.mu.Lock()
	defer l.mu.Unlock()

	l.starts.Add(1)

	if l.closed.Load() {
		return nil, fmt.Errorf("link %d: %w", l.id, invoke.ErrClosed)
	}

	if err := l.startErr; err != nil {
		l.startErr = nil

		return nil, err
	}

	return &linkProcess{ctx: ctx, hold: l.hold, err: l.waitErr}, nil
}

func (l *link) LookPath(context.Context, string) (string, error) {
	l.mu.Lock()
	defer l.mu.Unlock()

	if err := l.startErr; err != nil {
		l.startErr = nil

		return "", err
	}

	return fmt.Sprintf("/link/%d", l.id), nil
}

func (l *link) Upload(context.Context, string, string, ...invoke.TransferOption) error   { return nil }
func (l *link) Download(context.Context, string, string, ...invoke.TransferOption) error { return nil }
func (l *link) OS() invoke.TargetOS                                                      { return invoke.OSLinux }
func (l *link) Capabilities() invoke.Capabilities                                        { return invoke.Capabilities{Signals: true} }

func (l *link) Close() error {
	if l.closeGate != nil {
		<-l.closeGate
	}

	l.closed.Store(true)

	return nil
}

func (l *link) failNext(err error) {
	l.mu.Lock()
	defer l.mu.Unlock()

	l.startErr = err
}

type linkProcess struct {
	ctx  context.Context //nolint:containedctx // The process a context owns.
	hold chan struct{}
	err  error
}

func (p *linkProcess) Wait() (invoke.Result, error) {
	if p.hold != nil {
		select {
		case <-p.hold:
		case <-p.ctx.Done():
			return invoke.Result{ExitCode: -1}, fmt.Errorf("wait: %w", p.ctx.Err())
		}
	}

	return invoke.Result{}, p.err
}

func (p *linkProcess) Signal(invoke.Signal) error { return nil }
func (p *linkProcess) Close() error               { return nil }

// host is a target that hands out links, counting them.
type host struct {
	mu      sync.Mutex
	links   []*link
	openErr error             // returned from the next open, once
	gate    chan struct{}     // when set, an open waits for it
	prepare func(*link)       // applied to each new link
	ctxs    []context.Context // the context each open was given
}

func (h *host) open(ctx context.Context) (invoke.Environment, error) {
	h.mu.Lock()
	gate := h.gate
	h.ctxs = append(h.ctxs, ctx)
	h.mu.Unlock()

	if gate != nil {
		select {
		case <-gate:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}

	h.mu.Lock()
	defer h.mu.Unlock()

	if err := h.openErr; err != nil {
		h.openErr = nil

		return nil, err
	}

	l := &link{id: len(h.links) + 1}
	if h.prepare != nil {
		h.prepare(l)
	}

	h.links = append(h.links, l)

	return l, nil
}

func (h *host) opened() int {
	h.mu.Lock()
	defer h.mu.Unlock()

	return len(h.links)
}

func (h *host) link(n int) *link {
	h.mu.Lock()
	defer h.mu.Unlock()

	return h.links[n-1]
}

func reconnecting(t *testing.T, h *host) invoke.Environment {
	t.Helper()

	env, err := invoke.Reconnecting(t.Context(), "node-3", h.open)
	require.NoError(t, err)

	t.Cleanup(func() { _ = env.Close() })

	return env
}

func TestReconnectingOpensOnceAndKeepsItsConnection(t *testing.T) {
	t.Parallel()

	h := &host{}
	env := reconnecting(t, h)

	assert.Equal(t, 1, h.opened(), "the first connection is open before Reconnecting returns")

	for range 3 {
		_, err := invoke.Run(t.Context(), env, invoke.New("true"), invoke.IO{})
		require.NoError(t, err)
	}

	assert.Equal(t, 1, h.opened(), "a healthy connection is used again, not replaced")
	assert.Equal(t, invoke.OSLinux, env.OS())
	assert.True(t, env.Capabilities().Signals)
}

func TestReconnectingFailsWhenTheFirstOpenDoes(t *testing.T) {
	t.Parallel()

	h := &host{openErr: &invoke.TransportError{Op: "dial", Err: errors.New("no route to host")}}

	env, err := invoke.Reconnecting(t.Context(), "node-3", h.open)
	require.Nil(t, env)

	var transportErr *invoke.TransportError

	require.ErrorAs(t, err, &transportErr)
	assert.EqualError(t, err, "node-3: transport failure during dial: no route to host")
}

func TestReconnectingReplacesAConnectionThatFailed(t *testing.T) {
	t.Parallel()

	lost := fmt.Errorf("wait: no status came back: %w", invoke.ErrConnectionLost)

	tests := []struct {
		name    string
		fail    func(*link)
		matches func(*testing.T, error)
	}{
		{
			name: "a transport failure before the command started",
			fail: func(l *link) { l.failNext(transportErr()) },
			matches: func(t *testing.T, err error) {
				t.Helper()

				var transport *invoke.TransportError

				require.ErrorAs(t, err, &transport)
			},
		},
		{
			name: "a connection lost under the command",
			fail: func(l *link) { l.waitErr = lost },
			matches: func(t *testing.T, err error) {
				t.Helper()

				require.ErrorIs(t, err, invoke.ErrConnectionLost)
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			h := &host{}
			env := reconnecting(t, h)

			tt.fail(h.link(1))

			_, err := invoke.Run(t.Context(), env, invoke.New("deploy"), invoke.IO{})
			tt.matches(t, err)

			assert.Equal(t, 1, h.opened(), "the call that failed is not what reconnects")
			assert.True(t, h.link(1).closed.Load(), "a replaced connection nothing is using is closed")

			_, err = invoke.Run(t.Context(), env, invoke.New("deploy"), invoke.IO{})
			require.NoError(t, err, "the next call runs on a new connection")

			assert.Equal(t, 2, h.opened())
			assert.Equal(t, int32(1), h.link(2).starts.Load())
		})
	}
}

func TestReconnectingKeepsAConnectionWhoseCommandFailed(t *testing.T) {
	t.Parallel()

	h := &host{prepare: func(l *link) { l.waitErr = &invoke.ExitError{Code: 2} }}
	env := reconnecting(t, h)

	for range 2 {
		_, err := invoke.Run(t.Context(), env, invoke.New("false"), invoke.IO{})

		var exitErr *invoke.ExitError

		require.ErrorAs(t, err, &exitErr)
	}

	_, err := env.LookPath(t.Context(), "missing")
	require.NoError(t, err)

	assert.Equal(t, 1, h.opened(), "a command that ran and failed is no fault of the connection")
	assert.False(t, h.link(1).closed.Load())
}

func TestReconnectingKeepsAConnectionTheCallerGaveUpOn(t *testing.T) {
	t.Parallel()

	h := &host{prepare: func(l *link) { l.hold = make(chan struct{}) }}
	env := reconnecting(t, h)

	// The provider reports the cancellation as a transport failure, as
	// one stopped part way through setting up may.
	h.link(1).failNext(&invoke.TransportError{Op: "session", Err: context.Canceled})

	ctx, cancel := context.WithCancel(t.Context())
	cancel()

	_, err := env.LookPath(ctx, "sh")
	require.Error(t, err)

	assert.Equal(t, 1, h.opened())
	assert.False(t, h.link(1).closed.Load(), "a failure the caller's context caused is not the connection's")
}

func TestRetryReconnects(t *testing.T) {
	t.Parallel()

	h := &host{}
	env := reconnecting(t, h)

	h.link(1).failNext(transportErr())

	_, err := invoke.Run(t.Context(), env, invoke.New("deploy"), invoke.IO{}, invoke.WithRetry(2, nil))
	require.NoError(t, err, "the second attempt gets a connection of its own")

	assert.Equal(t, 2, h.opened())
	assert.Equal(t, int32(1), h.link(1).starts.Load())
	assert.Equal(t, int32(1), h.link(2).starts.Load())
}

func TestRetryDoesNotRerunACommandLostWithItsConnection(t *testing.T) {
	t.Parallel()

	h := &host{}
	env := reconnecting(t, h)

	h.link(1).waitErr = fmt.Errorf("wait: %w", invoke.ErrConnectionLost)

	_, err := invoke.Run(t.Context(), env, invoke.New("deploy"), invoke.IO{}, invoke.WithRetry(3, nil))
	require.ErrorIs(t, err, invoke.ErrConnectionLost)

	assert.Equal(t, 1, h.opened(), "the command may have run, so nothing runs it again")
}

func TestReconnectingOpensOnceForCallersThatMeetALossTogether(t *testing.T) {
	t.Parallel()

	const callers = 16

	synctest.Test(t, func(t *testing.T) {
		h := &host{}
		env := reconnecting(t, h)

		// Lose the connection, then hold the reopen until every caller
		// has arrived and is waiting on it.
		h.link(1).failNext(transportErr())

		_, err := env.LookPath(t.Context(), "sh")
		require.Error(t, err)

		gate := make(chan struct{})

		h.mu.Lock()
		h.gate = gate
		h.mu.Unlock()

		var wg sync.WaitGroup

		paths := make([]string, callers)

		for i := range callers {
			wg.Go(func() {
				path, err := env.LookPath(t.Context(), "sh")
				assert.NoError(t, err)

				paths[i] = path
			})
		}

		synctest.Wait()
		close(gate)
		wg.Wait()

		assert.Equal(t, 2, h.opened(), "one reopen serves every caller that was waiting for it")

		for _, path := range paths {
			assert.Equal(t, "/link/2", path)
		}
	})
}

func TestReconnectingSharesAFailedReopenAndForgetsIt(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		h := &host{}
		env := reconnecting(t, h)

		h.link(1).failNext(transportErr())

		_, err := env.LookPath(t.Context(), "sh")
		require.Error(t, err)

		// The next open fails, once. Only callers that share that one
		// attempt can all fail with its error.
		down := &invoke.TransportError{Op: "dial", Err: errors.New("connection refused")}
		gate := make(chan struct{})

		h.mu.Lock()
		h.openErr, h.gate = down, gate
		h.mu.Unlock()

		var wg sync.WaitGroup

		errs := make([]error, 4)

		for i := range errs {
			wg.Go(func() { _, errs[i] = env.LookPath(t.Context(), "sh") })
		}

		// Every caller is now either opening or waiting on the one that is.
		synctest.Wait()
		close(gate)
		wg.Wait()

		for _, err := range errs {
			require.ErrorIs(t, err, down, "callers waiting on a reopen that failed fail with its error")
		}

		path, err := env.LookPath(t.Context(), "sh")
		require.NoError(t, err, "a failed reopen is not remembered: the next call tries again")
		assert.Equal(t, "/link/2", path)
	})
}

func TestReconnectingReopensUnderTheCallThatNeedsIt(t *testing.T) {
	t.Parallel()

	h := &host{}

	first, endFirst := context.WithCancel(t.Context())

	env, err := invoke.Reconnecting(first, "node-3", h.open)
	require.NoError(t, err)

	t.Cleanup(func() { _ = env.Close() })

	// The step that first needed the node is over, and its context with it.
	endFirst()

	h.link(1).failNext(transportErr())

	_, err = env.LookPath(t.Context(), "sh")
	require.Error(t, err)

	type key struct{}

	later := context.WithValue(t.Context(), key{}, "the later call")

	path, err := env.LookPath(later, "sh")
	require.NoError(t, err, "a reopen must not run under the context the first open was given")
	assert.Equal(t, "/link/2", path)

	h.mu.Lock()
	defer h.mu.Unlock()

	require.Len(t, h.ctxs, 2)
	assert.Equal(t, "the later call", h.ctxs[1].Value(key{}), "the reopen is bounded by the call that triggered it")
}

func TestReconnectingLetsWaitersTryWhenTheOpenerGivesUp(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		h := &host{}
		env := reconnecting(t, h)

		h.link(1).failNext(transportErr())

		_, err := env.LookPath(t.Context(), "sh")
		require.Error(t, err)

		gate := make(chan struct{})

		h.mu.Lock()
		h.gate = gate
		h.mu.Unlock()

		impatient, giveUp := context.WithCancel(t.Context())

		var wg sync.WaitGroup

		wg.Go(func() {
			_, err := env.LookPath(impatient, "sh")
			assert.ErrorIs(t, err, context.Canceled)
		})

		synctest.Wait() // the impatient caller is the one opening

		var path string

		wg.Go(func() {
			var err error

			path, err = env.LookPath(t.Context(), "sh")
			assert.NoError(t, err, "one caller giving up is no verdict on the target")
		})

		synctest.Wait() // the patient caller is waiting on it
		giveUp()
		synctest.Wait() // and is now opening for itself
		close(gate)
		wg.Wait()

		assert.Equal(t, "/link/2", path)
	})
}

func TestReconnectingClosesAReplacedConnectionOnlyWhenItIsIdle(t *testing.T) {
	t.Parallel()

	h := &host{prepare: func(l *link) { l.hold = make(chan struct{}) }}
	env := reconnecting(t, h)

	// A command is running on the connection when another is refused.
	running, err := env.Start(t.Context(), invoke.New("long"), invoke.IO{})
	require.NoError(t, err)

	h.link(1).failNext(transportErr())

	_, err = env.Start(t.Context(), invoke.New("one-too-many"), invoke.IO{})
	require.Error(t, err)

	next, err := env.Start(t.Context(), invoke.New("next"), invoke.IO{})
	require.NoError(t, err)

	defer func() { _ = next.Close() }()

	assert.Equal(t, 2, h.opened(), "new work goes to a new connection")
	assert.False(t, h.link(1).closed.Load(), "the old one is still running a command, and is left to")

	// OS and Capabilities kept answering throughout.
	assert.Equal(t, invoke.OSLinux, env.OS())

	close(h.link(1).hold)

	_, err = running.Wait()
	require.NoError(t, err, "the command on the replaced connection finished undisturbed")

	assert.True(t, h.link(1).closed.Load(), "and the connection closed once it had")
	assert.False(t, h.link(2).closed.Load())
}

func TestReconnectingCloseIsFinal(t *testing.T) {
	t.Parallel()

	h := &host{prepare: func(l *link) { l.hold = make(chan struct{}) }}

	env, err := invoke.Reconnecting(t.Context(), "node-3", h.open)
	require.NoError(t, err)

	// One connection replaced and still busy, one current.
	busy, err := env.Start(t.Context(), invoke.New("long"), invoke.IO{})
	require.NoError(t, err)

	defer func() { _ = busy.Close() }()

	h.link(1).failNext(transportErr())

	_, err = env.LookPath(t.Context(), "sh")
	require.Error(t, err)

	_, err = env.LookPath(t.Context(), "sh")
	require.NoError(t, err)
	require.Equal(t, 2, h.opened())

	require.NoError(t, env.Close())
	require.NoError(t, env.Close(), "Close is idempotent")

	assert.True(t, h.link(1).closed.Load(), "Close closes a replaced connection still in use")
	assert.True(t, h.link(2).closed.Load())

	_, err = env.Start(t.Context(), invoke.New("true"), invoke.IO{})
	require.ErrorIs(t, err, invoke.ErrClosed)

	_, err = env.LookPath(t.Context(), "sh")
	require.ErrorIs(t, err, invoke.ErrClosed)

	assert.Equal(t, 2, h.opened(), "nothing reconnects a closed environment")
}

func TestReconnectingCloseStopsAnOpenInProgress(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		h := &host{}

		env, err := invoke.Reconnecting(t.Context(), "node-3", h.open)
		require.NoError(t, err)

		h.link(1).failNext(transportErr())

		_, err = env.LookPath(t.Context(), "sh")
		require.Error(t, err)

		// The reopen hangs, as a dial to a host that does not answer does.
		h.mu.Lock()
		h.gate = make(chan struct{})
		h.mu.Unlock()

		var wg sync.WaitGroup

		errs := make([]error, 3)

		for i := range errs {
			wg.Go(func() { errs[i] = env.Upload(t.Context(), "src", "dst") })
		}

		synctest.Wait() // one is opening, the others wait on it

		require.NoError(t, env.Close())
		wg.Wait()

		for _, err := range errs {
			require.ErrorIs(t, err, invoke.ErrClosed, "a caller waiting for a connection is let go by Close")
		}

		assert.Equal(t, 1, h.opened())
	})
}

func TestReconnectingCloseWaitsForAReplacedConnectionBeingClosed(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		h := &host{prepare: func(l *link) { l.closeGate = make(chan struct{}) }}

		env, err := invoke.Reconnecting(t.Context(), "node-3", h.open)
		require.NoError(t, err)

		h.link(1).failNext(transportErr())

		var wg sync.WaitGroup

		// The failing call ends the connection's last use, and is the
		// one that closes it. That close is slow.
		wg.Go(func() {
			_, err := env.LookPath(t.Context(), "sh")
			assert.Error(t, err)
		})

		synctest.Wait()

		var closed atomic.Bool

		wg.Go(func() {
			assert.NoError(t, env.Close())
			closed.Store(true)
		})

		synctest.Wait()

		assert.False(t, closed.Load(), "Close returned while a connection it owned was still being closed")

		close(h.link(1).closeGate)
		wg.Wait()

		assert.True(t, h.link(1).closed.Load())
	})
}

func TestReconnectingHoldsALossAgainstTheConnectionHoweverItIsLearned(t *testing.T) {
	t.Parallel()

	lost := fmt.Errorf("wait: no status came back: %w", invoke.ErrConnectionLost)

	tests := []struct {
		name string
		run  func(*testing.T, invoke.Environment)
	}{
		{
			name: "after the caller's context ended",
			run: func(t *testing.T, env invoke.Environment) {
				t.Helper()

				ctx, cancel := context.WithCancel(t.Context())

				proc, err := env.Start(ctx, invoke.New("deploy"), invoke.IO{})
				require.NoError(t, err)

				cancel()

				_, err = proc.Wait()
				require.ErrorIs(t, err, invoke.ErrConnectionLost)
			},
		},
		{
			name: "after the process was closed",
			run: func(t *testing.T, env invoke.Environment) {
				t.Helper()

				proc, err := env.Start(t.Context(), invoke.New("deploy"), invoke.IO{})
				require.NoError(t, err)

				require.NoError(t, proc.Close())

				_, err = proc.Wait()
				require.ErrorIs(t, err, invoke.ErrConnectionLost)
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			h := &host{}
			env := reconnecting(t, h)

			h.link(1).waitErr = lost

			tt.run(t, env)

			assert.True(t, h.link(1).closed.Load(), "a connection reported lost is not kept")

			_, err := env.LookPath(t.Context(), "sh")
			require.NoError(t, err, "the next call must not be sent down the lost connection")
			assert.Equal(t, 2, h.opened())
		})
	}
}

func TestReconnectingNamesItsTargetInEveryError(t *testing.T) {
	t.Parallel()

	target := func(t *testing.T, err error) {
		t.Helper()

		var on *invoke.TargetError

		require.ErrorAs(t, err, &on)
		assert.Equal(t, "node-3", on.Target)
	}

	t.Run("a command that failed", func(t *testing.T) {
		t.Parallel()

		env := reconnecting(t, &host{prepare: func(l *link) { l.waitErr = &invoke.ExitError{Code: 1} }})

		_, err := invoke.Run(t.Context(), env, invoke.New("rpm", "-q", "redis"), invoke.IO{})

		target(t, err)
		assert.EqualError(t, err, "node-3: rpm: process exited with code 1")

		var exitErr *invoke.ExitError

		require.ErrorAs(t, err, &exitErr, "the failure is still what it was")
	})

	t.Run("a command the caller stopped", func(t *testing.T) {
		t.Parallel()

		env := reconnecting(t, &host{prepare: func(l *link) { l.hold = make(chan struct{}) }})

		ctx, cancel := context.WithCancel(t.Context())
		time.AfterFunc(20*time.Millisecond, cancel)

		_, err := invoke.Run(ctx, env, invoke.New("sleep", "60"), invoke.IO{})

		require.ErrorIs(t, err, context.Canceled)
		target(t, err)
	})

	t.Run("a command that timed out", func(t *testing.T) {
		t.Parallel()

		env := reconnecting(t, &host{prepare: func(l *link) { l.hold = make(chan struct{}) }})

		_, err := invoke.Run(t.Context(), env, invoke.New("sleep", "60"), invoke.IO{},
			invoke.WithTimeout(20*time.Millisecond))

		var timeout *invoke.TimeoutError

		require.ErrorAs(t, err, &timeout)
		target(t, err)
		assert.EqualError(t, err, "node-3: sleep: timed out after 20ms")
	})

	t.Run("a transport failure", func(t *testing.T) {
		t.Parallel()

		h := &host{}
		env := reconnecting(t, h)

		h.link(1).failNext(transportErr())

		_, err := env.LookPath(t.Context(), "sh")

		var transport *invoke.TransportError

		require.ErrorAs(t, err, &transport)
		target(t, err)
	})

	t.Run("a closed environment", func(t *testing.T) {
		t.Parallel()

		env := reconnecting(t, &host{})
		require.NoError(t, env.Close())

		_, err := env.LookPath(t.Context(), "sh")

		require.ErrorIs(t, err, invoke.ErrClosed)
		target(t, err)
	})
}

func TestReconnectingWithoutATargetLeavesErrorsAsTheyCame(t *testing.T) {
	t.Parallel()

	h := &host{prepare: func(l *link) { l.waitErr = &invoke.ExitError{Code: 1} }}

	env, err := invoke.Reconnecting(t.Context(), "", h.open)
	require.NoError(t, err)

	t.Cleanup(func() { _ = env.Close() })

	_, err = invoke.Run(t.Context(), env, invoke.New("rpm"), invoke.IO{})

	var on *invoke.TargetError

	require.NotErrorAs(t, err, &on)
	assert.EqualError(t, err, "rpm: process exited with code 1")
}
