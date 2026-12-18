package invoke_test

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ruffel/invoke"
	"github.com/ruffel/invoke/fake"
	"github.com/ruffel/invoke/local"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// scriptEnv is a minimal Environment whose Start returns pre-scripted
// outcomes in order, so retry classification can be tested against
// TransportError — which the fake provider (a healthy target) cannot
// produce. Each script entry becomes one process whose Wait returns it.
type scriptEnv struct {
	mu      sync.Mutex
	starts  int
	outcome []scriptOutcome
}

type scriptOutcome struct {
	result   invoke.Result
	err      error
	startErr error  // returned from Start instead of a process
	onStdout string // written to the attempt's Stdout before Wait
	onStderr string // written to the attempt's Stderr before Wait
}

func (s *scriptEnv) Start(_ context.Context, _ invoke.Command, stdio invoke.IO) (invoke.Process, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	if s.starts >= len(s.outcome) {
		return nil, fmt.Errorf("scriptEnv: unexpected Start #%d", s.starts+1)
	}

	out := s.outcome[s.starts]
	s.starts++

	if out.onStdout != "" && stdio.Stdout != nil {
		_, _ = stdio.Stdout.Write([]byte(out.onStdout))
	}

	if out.onStderr != "" && stdio.Stderr != nil {
		_, _ = stdio.Stderr.Write([]byte(out.onStderr))
	}

	if out.startErr != nil {
		return nil, out.startErr
	}

	return &scriptProcess{result: out.result, err: out.err}, nil
}

func (s *scriptEnv) LookPath(_ context.Context, name string) (string, error) { return name, nil }

func (s *scriptEnv) Upload(_ context.Context, _, _ string, _ ...invoke.TransferOption) error {
	return nil
}

func (s *scriptEnv) Download(_ context.Context, _, _ string, _ ...invoke.TransferOption) error {
	return nil
}

func (s *scriptEnv) OS() invoke.TargetOS               { return invoke.OSLinux }
func (s *scriptEnv) Capabilities() invoke.Capabilities { return invoke.Capabilities{} }
func (s *scriptEnv) Close() error                      { return nil }

func (s *scriptEnv) startCount() int {
	s.mu.Lock()
	defer s.mu.Unlock()

	return s.starts
}

type scriptProcess struct {
	result invoke.Result
	err    error
}

func (p *scriptProcess) Wait() (invoke.Result, error) { return p.result, p.err }
func (p *scriptProcess) Signal(invoke.Signal) error   { return nil }
func (p *scriptProcess) Close() error                 { return nil }

func transportErr() error {
	return &invoke.TransportError{Op: "start", Err: errors.New("connection reset")}
}

// transportWriter refuses every write with a TransportError of its own,
// as a writer that is itself a transfer somewhere else may.
type transportWriter struct{}

func (transportWriter) Write([]byte) (int, error) { return 0, transportErr() }

func TestRunDoesNotRetryAnAttemptWhoseOutputWasRefused(t *testing.T) {
	t.Parallel()

	// The command exited 0, and the provider reports the caller's own
	// writer failing, wrapped as providers do. The chain holds a
	// TransportError, but nothing between here and the target failed.
	refused := fmt.Errorf("provider: writing the command's output: %w", transportErr())

	env := &scriptEnv{outcome: []scriptOutcome{
		{onStdout: "out", err: refused},
		{onStdout: "out", err: refused},
		{onStdout: "out", err: refused},
	}}

	exec := invoke.NewExecutor(env, invoke.WithRetry(3, nil))

	_, err := exec.Run(t.Context(), invoke.New("x"), invoke.IO{Stdout: transportWriter{}})
	require.Error(t, err)

	assert.Equal(t, 1, env.startCount(), "a command whose output the caller refused has run, and must not run again")
	require.ErrorAs(t, err, new(*invoke.TransportError), "the writer's own error must still be in the chain")
	assert.Equal(t, refused.Error(), err.Error(), "the marking must not change the message")
}

func TestRunNoRetryByDefault(t *testing.T) {
	t.Parallel()

	env := &scriptEnv{outcome: []scriptOutcome{
		{err: transportErr()},
	}}

	exec := invoke.NewExecutor(env)

	_, err := exec.Run(t.Context(), invoke.New("x"), invoke.IO{})
	require.ErrorAs(t, err, new(*invoke.TransportError))

	assert.Equal(t, 1, env.startCount(), "no retry by default")
}

func TestRetryOnlyTransportErrors(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name       string
		err        error
		wantStarts int
	}{
		{name: "transport error retries then exhausts", err: transportErr(), wantStarts: 3},
		{name: "exit error is terminal", err: &invoke.ExitError{Code: 1}, wantStarts: 1},
		{name: "closed is terminal", err: fmt.Errorf("x: %w", invoke.ErrClosed), wantStarts: 1},
		{name: "canceled is terminal", err: fmt.Errorf("x: %w", context.Canceled), wantStarts: 1},
		{name: "not-found is terminal", err: fmt.Errorf("x: %w", invoke.ErrNotFound), wantStarts: 1},
		{name: "unsupported is terminal", err: fmt.Errorf("x: %w", invoke.ErrNotSupported), wantStarts: 1},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			outcomes := make([]scriptOutcome, 3)
			for i := range outcomes {
				outcomes[i] = scriptOutcome{err: tt.err}
			}

			env := &scriptEnv{outcome: outcomes}
			exec := invoke.NewExecutor(env, invoke.WithRetry(3, nil))

			_, err := exec.Run(t.Context(), invoke.New("x"), invoke.IO{})

			matched := errors.Is(err, tt.err) || errors.As(err, new(*invoke.TransportError))

			assert.True(t, matched, "Run err = %v", err)
			assert.Equal(t, tt.wantStarts, env.startCount())
		})
	}
}

// TestTerminalOutcomeWrappedInTransportIsNotRetried pins the rule that
// decides whether an arbitrary command may be run a second time.
//
// A TransportError unwraps, so one wrapping a terminal outcome satisfies
// every assertion about the outcome it carries while still answering to
// the retryable family. A provider that reports a command's own verdict in
// that shape would otherwise have it executed again.
func TestTerminalOutcomeWrappedInTransportIsNotRetried(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name  string
		inner error
	}{
		{name: "exit error", inner: &invoke.ExitError{Code: 1}},
		{name: "closed", inner: fmt.Errorf("x: %w", invoke.ErrClosed)},
		{name: "not found", inner: fmt.Errorf("x: %w", invoke.ErrNotFound)},
		{name: "unsupported", inner: fmt.Errorf("x: %w", invoke.ErrNotSupported)},
		{name: "invalid workdir", inner: fmt.Errorf("x: %w", invoke.ErrInvalidWorkdir)},
		{name: "connection lost", inner: fmt.Errorf("x: %w", invoke.ErrConnectionLost)},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			outcomes := make([]scriptOutcome, 3)
			for i := range outcomes {
				outcomes[i] = scriptOutcome{err: &invoke.TransportError{Op: "wait", Err: tt.inner}}
			}

			env := &scriptEnv{outcome: outcomes}
			exec := invoke.NewExecutor(env, invoke.WithRetry(3, nil))

			_, err := exec.Run(t.Context(), invoke.New("deploy", "--production"), invoke.IO{})
			require.Error(t, err)

			assert.Equal(t, 1, env.startCount(),
				"a command whose outcome was already decided was run again under retry")
		})
	}
}

// TestTransferCarryingATerminalOutcomeIsNotRetried covers the other path
// through the same classifier: transfers retry under their own loop.
func TestTransferCarryingATerminalOutcomeIsNotRetried(t *testing.T) {
	t.Parallel()

	env := &transferEnv{
		failFirst: 2,
		err:       &invoke.TransportError{Op: "upload", Err: fmt.Errorf("x: %w", invoke.ErrNotFound)},
	}
	exec := invoke.NewExecutor(env, invoke.WithRetry(3, nil))

	require.Error(t, exec.Upload(t.Context(), "src", "dst"))

	assert.Equal(t, 1, env.uploads, "a transfer whose failure was already decided was attempted again")
}

func TestRetrySucceedsAfterTransientFailure(t *testing.T) {
	t.Parallel()

	env := &scriptEnv{outcome: []scriptOutcome{
		{err: transportErr()},
		{result: invoke.Result{ExitCode: 0}},
	}}

	exec := invoke.NewExecutor(env, invoke.WithRetry(3, nil))

	res, err := exec.Run(t.Context(), invoke.New("x"), invoke.IO{})
	require.NoError(t, err, "Run must succeed on the second attempt")

	assert.Equal(t, 0, res.ExitCode)
	assert.Equal(t, 2, env.startCount(), "want exit 0 after 2 starts")
}

func TestExhaustedRetryReturnsProviderErrorNotDoubleWrapped(t *testing.T) {
	t.Parallel()

	original := transportErr()
	env := &scriptEnv{outcome: []scriptOutcome{{err: original}, {err: original}}}

	exec := invoke.NewExecutor(env, invoke.WithRetry(2, nil))

	_, err := exec.Run(t.Context(), invoke.New("x"), invoke.IO{})

	var te *invoke.TransportError

	require.ErrorAs(t, err, &te)

	// The provider's error is returned as-is; it is not wrapped in a
	// second transport layer.
	assert.Equal(t, 1, strings.Count(err.Error(), "transport failure"),
		"the error was double-wrapped: %q", err.Error())
}

func TestAttemptsBelowOneIsValidationError(t *testing.T) {
	t.Parallel()

	env := &scriptEnv{}
	exec := invoke.NewExecutor(env, invoke.WithRetry(0, nil))

	_, err := exec.Run(t.Context(), invoke.New("x"), invoke.IO{})
	require.Error(t, err, "Run with 0 attempts must return a validation error")

	assert.Equal(t, 0, env.startCount(), "validation must precede execution")
}

func TestRetryWithStdinRequiresFreshIO(t *testing.T) {
	t.Parallel()

	env := &scriptEnv{outcome: []scriptOutcome{{err: transportErr()}}}
	exec := invoke.NewExecutor(env, invoke.WithRetry(3, nil))

	_, err := exec.Run(t.Context(), invoke.New("cat"), invoke.IO{Stdin: strings.NewReader("data")})
	require.ErrorContains(t, err, "WithFreshIO", "Run must return an error demanding WithFreshIO")

	assert.Equal(t, 0, env.startCount(), "the reused-stdin guard must precede execution")
}

func TestOutputDoesNotAccumulateAcrossRetries(t *testing.T) {
	t.Parallel()

	// The first attempt writes partial output then fails at transport;
	// the retry writes the real output. Output must return only the
	// successful attempt's bytes — the legacy accumulation bug.
	env := &scriptEnv{outcome: []scriptOutcome{
		{onStdout: "PARTIAL-FROM-ATTEMPT-1", err: transportErr()},
		{onStdout: "clean-attempt-2", result: invoke.Result{ExitCode: 0}},
	}}

	exec := invoke.NewExecutor(env, invoke.WithRetry(3, nil))

	stdout, err := exec.Output(t.Context(), invoke.New("x"))
	require.NoError(t, err)

	assert.Equal(t, "clean-attempt-2", string(stdout), "Output must return only the successful attempt's output")
}

// TestCaptureLeavesTheCallersOptionsAlone checks Output and Text write
// nothing into the slice their options came from.
//
// They add an option of their own, and a slice with spare capacity has
// room for it in place. Calls sharing that slice would then share the
// option too, and with it the buffer it captures into: one command's
// output returned as another's, with no error. Looking at the spare
// element finds that every time, where racing two calls finds it sometimes.
func TestCaptureLeavesTheCallersOptionsAlone(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name string
		call func(ctx context.Context, exec *invoke.Executor, opts []invoke.Option) error
	}{
		{name: "Output", call: func(ctx context.Context, exec *invoke.Executor, opts []invoke.Option) error {
			_, err := exec.Output(ctx, invoke.New("x"), opts...)

			return err
		}},
		{name: "Text", call: func(ctx context.Context, exec *invoke.Executor, opts []invoke.Option) error {
			_, err := exec.Text(ctx, invoke.New("x"), opts...)

			return err
		}},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			// One option passed, with room behind it for another.
			backing := make([]invoke.Option, 2)
			backing[0] = invoke.WithRetry(1, nil)

			exec := invoke.NewExecutor(&scriptEnv{outcome: []scriptOutcome{{}}})
			require.NoError(t, tt.call(t.Context(), exec, backing[:1]))

			assert.Nil(t, backing[1], "the call wrote its own option into the caller's slice")
		})
	}
}

func TestBackoffIsCancelable(t *testing.T) {
	t.Parallel()

	env := &scriptEnv{outcome: []scriptOutcome{{err: transportErr()}, {err: transportErr()}}}
	exec := invoke.NewExecutor(env, invoke.WithRetry(3, invoke.ConstantBackoff(30*time.Second)))

	ctx, cancel := context.WithCancel(t.Context())

	go func() {
		time.Sleep(50 * time.Millisecond)
		cancel()
	}()

	begun := time.Now()

	_, err := exec.Run(ctx, invoke.New("x"), invoke.IO{})

	assert.ErrorIs(t, err, context.Canceled, "an interrupted backoff must surface the context's own error")

	assert.LessOrEqual(t, time.Since(begun), 5*time.Second, "cancellation must interrupt the backoff")
}

func TestSudoArgvConstruction(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name string
		opts []invoke.SudoOption
		cmd  invoke.Command
		want []string
	}{
		{
			name: "bare sudo",
			cmd:  invoke.New("ls", "/root"),
			want: []string{"-n", "--", "ls", "/root"},
		},
		{
			name: "user and group",
			opts: []invoke.SudoOption{invoke.WithSudoUser("deploy"), invoke.WithSudoGroup("web")},
			cmd:  invoke.New("systemctl", "restart", "app"),
			want: []string{"-n", "-u", "deploy", "-g", "web", "--", "systemctl", "restart", "app"},
		},
		{
			name: "preserve env",
			opts: []invoke.SudoOption{invoke.WithSudoPreserveEnv()},
			cmd:  invoke.New("env"),
			want: []string{"-n", "-E", "--", "env"},
		},
		{
			name: "command starting with a dash stays after the separator",
			cmd:  invoke.New("-rf", "/"),
			want: []string{"-n", "--", "-rf", "/"},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			var seen invoke.Command

			env := &captureEnv{onStart: func(c invoke.Command) { seen = c }}
			exec := invoke.NewExecutor(env)

			_, err := exec.Run(t.Context(), tt.cmd, invoke.IO{}, invoke.WithSudo(tt.opts...))
			require.NoError(t, err)

			assert.Equal(t, "sudo", seen.Path)
			assert.Equal(t, tt.want, seen.Args)
		})
	}
}

func TestOutputAgainstFakeProvider(t *testing.T) {
	t.Parallel()

	env := fake.New()

	t.Cleanup(func() { _ = env.Close() })

	exec := invoke.NewExecutor(env)

	stdout, err := exec.Output(t.Context(), invoke.Shell("echo out; echo err 1>&2"))
	require.NoError(t, err)

	assert.Equal(t, "out\n", string(stdout), "stderr must not leak into the captured stdout")
}

func TestOutputAttachesStderrToExitError(t *testing.T) {
	t.Parallel()

	env := fake.New()

	t.Cleanup(func() { _ = env.Close() })

	exec := invoke.NewExecutor(env)

	_, err := exec.Output(t.Context(), invoke.Shell("echo boom 1>&2; exit 2"))

	var exitErr *invoke.ExitError

	require.ErrorAs(t, err, &exitErr)

	assert.Contains(t, string(exitErr.Stderr), "boom", "ExitError.Stderr must carry the captured stderr")
}

func TestTextTrimsTrailingNewlinesOnly(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name   string
		stdout string
		want   string
	}{
		{name: "trailing newline", stdout: "answer\n", want: "answer"},
		{name: "trailing crlf", stdout: "answer\r\n", want: "answer"},
		{name: "several trailing newlines", stdout: "answer\n\n\n", want: "answer"},
		{name: "leading whitespace is data", stdout: "  indented\n", want: "  indented"},
		{name: "interior newlines are data", stdout: "a\nb\n", want: "a\nb"},
		{name: "trailing spaces are data", stdout: "answer \n", want: "answer "},
		{name: "empty output", stdout: "", want: ""},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			env := &scriptEnv{outcome: []scriptOutcome{{onStdout: tt.stdout}}}
			exec := invoke.NewExecutor(env)

			got, err := exec.Text(t.Context(), invoke.New("x"))
			require.NoError(t, err)

			assert.Equal(t, tt.want, got)
		})
	}
}

func TestTextReturnsPartialOutputAndTailOnExitError(t *testing.T) {
	t.Parallel()

	env := fake.New()

	t.Cleanup(func() { _ = env.Close() })

	exec := invoke.NewExecutor(env)

	out, err := exec.Text(t.Context(), invoke.Shell("echo partial; echo boom 1>&2; exit 3"))

	var exitErr *invoke.ExitError

	require.ErrorAs(t, err, &exitErr)

	assert.Equal(t, "partial", out, "stdout captured before the failure must be returned")
	assert.Contains(t, string(exitErr.Stderr), "boom")
}

func TestTextIsRetrySafe(t *testing.T) {
	t.Parallel()

	// The first attempt writes partial output then dies at transport;
	// the retry writes the real answer. Per-call options must reach the
	// underlying capture, and its buffer must be fresh per attempt.
	env := &scriptEnv{outcome: []scriptOutcome{
		{onStdout: "PARTIAL-FROM-ATTEMPT-1", err: transportErr()},
		{onStdout: "clean-attempt-2\n"},
	}}

	exec := invoke.NewExecutor(env)

	got, err := exec.Text(t.Context(), invoke.New("x"), invoke.WithRetry(3, nil))
	require.NoError(t, err)

	assert.Equal(t, "clean-attempt-2", got)
}

func TestOneShotRunAppliesOptions(t *testing.T) {
	t.Parallel()

	env := &scriptEnv{outcome: []scriptOutcome{
		{err: transportErr()},
		{result: invoke.Result{ExitCode: 0}},
	}}

	res, err := invoke.Run(t.Context(), env, invoke.New("x"), invoke.IO{}, invoke.WithRetry(3, nil))
	require.NoError(t, err)

	assert.Equal(t, 0, res.ExitCode)
	assert.Equal(t, 2, env.startCount(), "options must reach the underlying executor")
}

func TestOneShotTextAppliesOptions(t *testing.T) {
	t.Parallel()

	env := &scriptEnv{outcome: []scriptOutcome{
		{err: transportErr()},
		{onStdout: "ok\n"},
	}}

	got, err := invoke.Text(t.Context(), env, invoke.New("x"), invoke.WithRetry(3, nil))
	require.NoError(t, err)

	assert.Equal(t, "ok", got)
	assert.Equal(t, 2, env.startCount(), "options must reach the underlying executor")
}

func TestRunAttachesStderrTailWhenStderrIsDiscarded(t *testing.T) {
	t.Parallel()

	env := fake.New()

	t.Cleanup(func() { _ = env.Close() })

	exec := invoke.NewExecutor(env)

	_, err := exec.Run(t.Context(), invoke.Shell("echo boom 1>&2; exit 3"), invoke.IO{})

	var exitErr *invoke.ExitError

	require.ErrorAs(t, err, &exitErr)

	assert.Contains(t, string(exitErr.Stderr), "boom",
		"a fire-and-forget failure must still say why")
}

func TestRunStderrTailNotAttachedWhenCallerClaimsStream(t *testing.T) {
	t.Parallel()

	env := fake.New()

	t.Cleanup(func() { _ = env.Close() })

	exec := invoke.NewExecutor(env)

	t.Run("caller's own writer", func(t *testing.T) {
		t.Parallel()

		var stderr strings.Builder

		_, err := exec.Run(t.Context(), invoke.Shell("echo boom 1>&2; exit 3"), invoke.IO{Stderr: &stderr})

		var exitErr *invoke.ExitError

		require.ErrorAs(t, err, &exitErr)

		assert.Empty(t, exitErr.Stderr, "stderr went to the caller's writer; the error must not duplicate it")
		assert.Equal(t, "boom\n", stderr.String())
	})

	t.Run("explicit discard", func(t *testing.T) {
		t.Parallel()

		_, err := exec.Run(t.Context(), invoke.Shell("echo boom 1>&2; exit 3"), invoke.IO{Stderr: io.Discard})

		var exitErr *invoke.ExitError

		require.ErrorAs(t, err, &exitErr)

		assert.Empty(t, exitErr.Stderr, "io.Discard is the opt-out; nothing may be retained")
	})
}

func TestRunStderrTailIsPerAttempt(t *testing.T) {
	t.Parallel()

	// The first attempt writes stderr and dies at transport; the retry
	// writes its own stderr and exits non-zero. The tail must carry the
	// failing attempt's stderr alone, not an accumulation.
	env := &scriptEnv{outcome: []scriptOutcome{
		{onStderr: "stale-from-attempt-1", err: transportErr()},
		{onStderr: "fresh-from-attempt-2", err: &invoke.ExitError{Code: 7}},
	}}

	exec := invoke.NewExecutor(env, invoke.WithRetry(3, nil))

	_, err := exec.Run(t.Context(), invoke.New("x"), invoke.IO{})

	var exitErr *invoke.ExitError

	require.ErrorAs(t, err, &exitErr)

	assert.Equal(t, "fresh-from-attempt-2", string(exitErr.Stderr))
}

func TestRunStderrTailIsBounded(t *testing.T) {
	t.Parallel()

	// The bound is 8 KiB, and the newest bytes must be the ones kept.
	noise := strings.Repeat("x", 9*1024)
	env := &scriptEnv{outcome: []scriptOutcome{
		{onStderr: noise + "END-OF-STDERR", err: &invoke.ExitError{Code: 1}},
	}}

	exec := invoke.NewExecutor(env)

	_, err := exec.Run(t.Context(), invoke.New("x"), invoke.IO{})

	var exitErr *invoke.ExitError

	require.ErrorAs(t, err, &exitErr)

	assert.Len(t, exitErr.Stderr, 8*1024)
	assert.True(t, strings.HasSuffix(string(exitErr.Stderr), "END-OF-STDERR"),
		"the tail must keep the newest bytes")
}

// TestRunStderrAtTheEnvironmentBoundary pins what the environment
// receives: a tail writer in place of nil, except under a TTY, where
// there is no separate stderr stream to retain.
func TestRunStderrAtTheEnvironmentBoundary(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name       string
		stdio      invoke.IO
		wantStderr bool
	}{
		{name: "nil stderr becomes the tail writer", stdio: invoke.IO{}, wantStderr: true},
		{name: "tty leaves stderr alone", stdio: invoke.IO{TTY: &invoke.TTY{}}, wantStderr: false},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			var seen invoke.IO

			env := &captureEnv{onIO: func(stdio invoke.IO) { seen = stdio }}
			exec := invoke.NewExecutor(env)

			_, err := exec.Run(t.Context(), invoke.New("x"), tt.stdio)
			require.NoError(t, err)

			assert.Equal(t, tt.wantStderr, seen.Stderr != nil)
		})
	}
}

func TestLinesAttachesStderrTailToExitError(t *testing.T) {
	t.Parallel()

	env := fake.New()

	t.Cleanup(func() { _ = env.Close() })

	exec := invoke.NewExecutor(env)

	_, err := exec.Lines(t.Context(), invoke.Shell("echo boom 1>&2; exit 3"), func(string) {})

	var exitErr *invoke.ExitError

	require.ErrorAs(t, err, &exitErr)

	assert.Contains(t, string(exitErr.Stderr), "boom",
		"Lines discards stderr from delivery, not from diagnostics")
}

func TestExitErrorNamesOnlyTheExecutable(t *testing.T) {
	t.Parallel()

	const secret = "s3cret"

	// Everything but the executable carries the secret, standard error
	// included: none of it may reach the message.
	cmd := invoke.Command{
		Path: "git",
		Args: []string{"push", "--token=" + secret},
		Env:  []string{"TOKEN=" + secret},
	}

	type call func(*invoke.Executor) error

	run := func(opts ...invoke.Option) call {
		return func(exec *invoke.Executor) error {
			_, err := exec.Run(context.Background(), cmd, invoke.IO{}, opts...)

			return err
		}
	}

	tests := []struct {
		name string
		call call
		err  *invoke.ExitError
		wrap func(error) error // how the provider hands the error back
		want string
	}{
		{
			name: "run",
			call: run(),
			err:  &invoke.ExitError{Code: 1},
			want: "git: process exited with code 1",
		},
		{
			name: "signal",
			call: run(),
			err:  &invoke.ExitError{Code: -1, Signal: invoke.SIGKILL},
			want: "git: process terminated by signal KILL",
		},
		{
			name: "sudo names the wrapped command",
			call: run(invoke.WithSudo()),
			err:  &invoke.ExitError{Code: 1},
			want: "git: process exited with code 1",
		},
		{
			name: "output",
			call: func(exec *invoke.Executor) error {
				_, err := exec.Output(context.Background(), cmd)

				return err
			},
			err:  &invoke.ExitError{Code: 1},
			want: "git: process exited with code 1",
		},
		{
			name: "lines",
			call: func(exec *invoke.Executor) error {
				_, err := exec.Lines(context.Background(), cmd, func(string) {})

				return err
			},
			err:  &invoke.ExitError{Code: 1},
			want: "git: process exited with code 1",
		},
		{
			name: "a wrapped exit error is named once",
			call: run(),
			err:  &invoke.ExitError{Code: 1},
			wrap: func(err error) error { return fmt.Errorf("wait: %w", err) },
			want: "git: wait: process exited with code 1",
		},
		{
			name: "a wrapper that defers to the exit error is not named twice",
			call: run(),
			err:  &invoke.ExitError{Code: 1},
			wrap: func(err error) error { return deferringError{err} },
			want: "git: process exited with code 1",
		},
		{
			name: "a provider's own name stands",
			call: run(),
			err:  &invoke.ExitError{Code: 1, Path: "/usr/bin/git"},
			want: "/usr/bin/git: process exited with code 1",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			var provided error = tt.err
			if tt.wrap != nil {
				provided = tt.wrap(tt.err)
			}

			env := &scriptEnv{outcome: []scriptOutcome{{err: provided, onStderr: "denied for " + secret}}}

			err := tt.call(invoke.NewExecutor(env))

			var exitErr *invoke.ExitError

			require.ErrorAs(t, err, &exitErr)
			assert.Equal(t, tt.want, err.Error())
			assert.NotContains(t, err.Error(), secret, "the message must name the executable only")
		})
	}
}

func TestExitErrorTakesTheCommandsName(t *testing.T) {
	t.Parallel()

	script := invoke.Shell("rpm -q cloudian-redis")
	script.Name = "rpm -q cloudian-redis"

	tests := []struct {
		name string
		cmd  invoke.Command
		opts []invoke.Option
		err  *invoke.ExitError
		want string
	}{
		{
			name: "a script is called what the caller calls it, not sh",
			cmd:  script,
			err:  &invoke.ExitError{Code: 1},
			want: "rpm -q cloudian-redis: process exited with code 1",
		},
		{
			name: "an unnamed script is still called sh",
			cmd:  invoke.Shell("exit 3"),
			err:  &invoke.ExitError{Code: 3},
			want: "sh: process exited with code 3",
		},
		{
			name: "the name survives sudo",
			cmd:  script,
			opts: []invoke.Option{invoke.WithSudo()},
			err:  &invoke.ExitError{Code: 1},
			want: "rpm -q cloudian-redis: process exited with code 1",
		},
		{
			name: "a provider's own name stands",
			cmd:  script,
			err:  &invoke.ExitError{Code: 1, Path: "/bin/sh"},
			want: "/bin/sh: process exited with code 1",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			env := &scriptEnv{outcome: []scriptOutcome{{err: tt.err}, {err: tt.err}}}
			exec := invoke.NewExecutor(env)

			_, err := exec.Run(t.Context(), tt.cmd, invoke.IO{}, tt.opts...)
			assert.EqualError(t, err, tt.want)

			_, err = exec.Lines(t.Context(), tt.cmd, func(string) {}, tt.opts...)
			assert.EqualError(t, err, tt.want, "Lines names the command as Run does")

			var exitErr *invoke.ExitError

			require.ErrorAs(t, err, &exitErr)
			assert.Equal(t, strings.TrimPrefix(tt.want, exitErr.Path+": "), exitErr.Status(),
				"Status is the message without the name")
		})
	}
}

func TestANameChangesNothingAboutTheCommandThatRuns(t *testing.T) {
	t.Parallel()

	named := invoke.Command{Path: "ls", Args: []string{"/root"}, Name: "list root's home"}

	var seen invoke.Command

	env := &captureEnv{onStart: func(c invoke.Command) { seen = c }}

	_, err := invoke.Run(t.Context(), env, named, invoke.IO{}, invoke.WithSudo())
	require.NoError(t, err)

	assert.Equal(t, "sudo", seen.Path)
	assert.Equal(t, []string{"-n", "--", "ls", "/root"}, seen.Args, "the name is no part of the command line")
	assert.Equal(t, named.Name, seen.Name, "the command sudo wraps keeps its name")
}

// deferringError wraps an error and reports its message as its own,
// read at the time Error is called.
type deferringError struct{ err error }

func (w deferringError) Error() string { return w.err.Error() }
func (w deferringError) Unwrap() error { return w.err }

func TestLinesDeliversEachLine(t *testing.T) {
	t.Parallel()

	env := fake.New()

	t.Cleanup(func() { _ = env.Close() })

	exec := invoke.NewExecutor(env)

	var lines []string

	res, err := exec.Lines(t.Context(), invoke.Shell("printf 'a\\nb\\nc\\n'"), func(line string) {
		lines = append(lines, line)
	})
	require.NoError(t, err)

	assert.Equal(t, 0, res.ExitCode)
	assert.Equal(t, []string{"a", "b", "c"}, lines)
}

// TestLinesHandsACallbackThatDidNotReturnToItsCaller checks the two ways
// onLine can end without returning both reach the goroutine that called
// Lines, and that the command is stopped first.
//
// The command prints a line and then sleeps for longer than the test may
// take, so Lines returning at all shows it was stopped.
func TestLinesHandsACallbackThatDidNotReturnToItsCaller(t *testing.T) {
	t.Parallel()

	cmd := invoke.Shell("echo ready; sleep 300")

	t.Run("a panic is raised again from Lines", func(t *testing.T) {
		t.Parallel()

		env, err := local.New()
		require.NoError(t, err)

		t.Cleanup(func() { _ = env.Close() })

		exec := invoke.NewExecutor(env)

		assert.PanicsWithValue(t, "the callback gave up", func() {
			_, _ = exec.Lines(t.Context(), cmd, func(string) { panic("the callback gave up") })
		})
	})

	t.Run("ending the goroutine ends the caller's", func(t *testing.T) {
		t.Parallel()

		env, err := local.New()
		require.NoError(t, err)

		t.Cleanup(func() { _ = env.Close() })

		exec := invoke.NewExecutor(env)

		ended := make(chan struct{})
		returned := false

		go func() {
			defer close(ended)

			// What a failing test's FailNow does, from onLine.
			_, _ = exec.Lines(t.Context(), cmd, func(string) { runtime.Goexit() })

			returned = true
		}()

		select {
		case <-ended:
		case <-time.After(30 * time.Second):
			t.Fatal("Lines never came back after its callback ended the goroutine it ran on")
		}

		assert.False(t, returned, "Lines returned, so its caller carried on past a test that had ended")
	})
}

func TestLinesFailsALineTooLongRatherThanHanging(t *testing.T) {
	t.Parallel()

	// A line past the 1 MiB limit, with more output after it, so the
	// provider still has bytes to write once the scanner has given up.
	long := strings.Repeat("a", 2<<20) + "\nafter\n"

	tests := map[string]func(t *testing.T) invoke.Environment{
		// Writes from inside Start and ignores the context, so only the
		// stream's read end giving way can unblock it.
		"writer-ignores-context": func(*testing.T) invoke.Environment {
			return &scriptEnv{outcome: []scriptOutcome{{onStdout: long}}}
		},
		// A real pipe and a real process, still writing when the line
		// fails.
		"local": func(t *testing.T) invoke.Environment {
			t.Helper()

			env, err := local.New()
			require.NoError(t, err)

			return env
		},
	}

	for name, newEnv := range tests {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			env := newEnv(t)

			t.Cleanup(func() { _ = env.Close() })

			exec := invoke.NewExecutor(env)
			cmd := invoke.Shell("head -c 2097152 /dev/zero | tr '\\0' a; echo; echo after")

			done := make(chan error, 1)

			go func() {
				_, err := exec.Lines(t.Context(), cmd, func(string) {})
				done <- err
			}()

			select {
			case err := <-done:
				require.ErrorIs(t, err, bufio.ErrTooLong)
			case <-time.After(30 * time.Second):
				t.Fatal("Lines did not return after a line over its limit")
			}
		})
	}
}

func TestExecutorUploadRetriesTransportErrors(t *testing.T) {
	t.Parallel()

	env := &transferEnv{failFirst: 2, err: transportErr()}
	exec := invoke.NewExecutor(env, invoke.WithRetry(3, nil))

	err := exec.Upload(t.Context(), "src", "dst")
	require.NoError(t, err, "Upload must succeed after transient transport failures")

	assert.Equal(t, 3, env.uploads)
}

// captureEnv records what Start was asked for and returns success.
type captureEnv struct {
	onStart func(invoke.Command)
	onIO    func(invoke.IO)
}

func (c *captureEnv) Start(_ context.Context, cmd invoke.Command, stdio invoke.IO) (invoke.Process, error) {
	if c.onStart != nil {
		c.onStart(cmd)
	}

	if c.onIO != nil {
		c.onIO(stdio)
	}

	return &scriptProcess{result: invoke.Result{ExitCode: 0}}, nil
}

func (c *captureEnv) LookPath(_ context.Context, name string) (string, error) { return name, nil }

func (c *captureEnv) Upload(_ context.Context, _, _ string, _ ...invoke.TransferOption) error {
	return nil
}

func (c *captureEnv) Download(_ context.Context, _, _ string, _ ...invoke.TransferOption) error {
	return nil
}

func (c *captureEnv) OS() invoke.TargetOS               { return invoke.OSLinux }
func (c *captureEnv) Capabilities() invoke.Capabilities { return invoke.Capabilities{} }
func (c *captureEnv) Close() error                      { return nil }

// transferEnv fails the first failFirst uploads with err, then succeeds.
type transferEnv struct {
	failFirst int
	err       error
	uploads   int
}

func (e *transferEnv) Start(context.Context, invoke.Command, invoke.IO) (invoke.Process, error) {
	return nil, errors.New("unused")
}

func (e *transferEnv) LookPath(context.Context, string) (string, error) { return "", nil }

func (e *transferEnv) Upload(context.Context, string, string, ...invoke.TransferOption) error {
	e.uploads++
	if e.uploads <= e.failFirst {
		return e.err
	}

	return nil
}

func (e *transferEnv) Download(context.Context, string, string, ...invoke.TransferOption) error {
	return nil
}

func (e *transferEnv) OS() invoke.TargetOS               { return invoke.OSLinux }
func (e *transferEnv) Capabilities() invoke.Capabilities { return invoke.Capabilities{} }
func (e *transferEnv) Close() error                      { return nil }

func TestRetryKeepsOneWriterSafeForBothStreams(t *testing.T) {
	t.Parallel()

	// A buffer given as both streams is written from one place by a
	// provider that can see it is one writer. Under retry each stream
	// is watched for a refused write, and a watcher per stream hid that
	// from the provider: under the race detector, two unguarded writers
	// fail this test.
	env, err := local.New()
	require.NoError(t, err)

	t.Cleanup(func() { _ = env.Close() })

	script := `i=0; while [ $i -lt 200 ]; do echo out; echo err >&2; i=$((i+1)); done`

	var both bytes.Buffer

	_, err = invoke.Run(t.Context(), env, invoke.Shell(script),
		invoke.IO{Stdout: &both, Stderr: &both}, invoke.WithRetry(2, nil))
	require.NoError(t, err)

	assert.Equal(t, 200, strings.Count(both.String(), "out\n"), "every line of standard output arrives whole")
	assert.Equal(t, 200, strings.Count(both.String(), "err\n"), "and every line of standard error")
}
