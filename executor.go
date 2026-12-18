package invoke

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"runtime"
	"slices"
	"strings"
	"time"
)

const (
	// lineScannerStart and lineScannerMax bound the line buffer used by
	// Lines: a line longer than the max fails the stream rather than
	// growing without limit.
	lineScannerStart = 64 * 1024
	lineScannerMax   = 1024 * 1024

	// maxStderrTail bounds the stderr tail attached to an ExitError, for
	// diagnostics without unbounded memory.
	maxStderrTail = 8 * 1024
)

// Executor adds invocation policy — retry, sudo, and output capture — on
// top of an [Environment]. The Environment is the mechanism (start a
// process, move a file); the Executor is the policy layer over it.
//
// Failure diagnostics survive by default: an [ExitError] returned by any
// of its methods carries a bounded tail of the command's standard error
// unless the caller claimed the stream — by wiring a Stderr writer of
// their own, by requesting a TTY (which merges standard error into
// standard output), or by passing [io.Discard] to discard deliberately.
// It also names the command in its Path, and so in its message: the
// caller's [Command.Name], or the executable where there is none. The
// message carries nothing else of the command.
//
// Only the operations that carry policy are exposed here (Run, Output,
// Text, Lines, Upload, Download). For LookPath, OS, Capabilities, or
// Close, use the Environment directly; if you need no policy at all, you
// need no Executor.
type Executor struct {
	env  Environment
	base execConfig
}

// NewExecutor returns an Executor over env. The options set defaults that
// every call inherits and may override.
func NewExecutor(env Environment, opts ...Option) *Executor {
	cfg := defaultExecConfig()
	for _, opt := range opts {
		opt(&cfg)
	}

	return &Executor{env: env, base: cfg}
}

// Run starts cmd with the given IO, waits for it, and returns the outcome,
// applying the configured retry and sudo policy.
//
// When stdio carries no Stderr writer and no TTY, Run retains a bounded
// tail of standard error and attaches it to an [ExitError], so a failed
// fire-and-forget command still reports why. Pass [io.Discard] as the
// Stderr to discard standard error unconditionally.
//
// When retries are configured and stdio carries a non-nil Stdin, a
// [WithFreshIO] provider is required: a consumed reader cannot be replayed
// across attempts. Stdout and Stderr writers are reused across attempts as
// given unless WithFreshIO replaces them, so a caller capturing into a
// shared buffer under retry should prefer [Executor.Output].
func (e *Executor) Run(ctx context.Context, cmd Command, stdio IO, opts ...Option) (Result, error) {
	cfg, err := e.configFor(opts)
	if err != nil {
		return Result{}, err
	}

	if cfg.attempts > 1 && cfg.freshIO == nil && stdio.Stdin != nil {
		return Result{}, errors.New(
			"invoke: retrying a command with a non-nil Stdin requires WithFreshIO; a consumed reader cannot be replayed")
	}

	// What the caller calls the command, taken before sudo wraps it:
	// sudo is the process that ran, but the command the caller asked for
	// is the one worth naming.
	name := displayName(cmd)
	cmd = applySudo(cfg, cmd)

	res, err := e.runWithRetry(ctx, cfg, func(attempt int) (Result, error) {
		attemptIO := stdio
		if cfg.freshIO != nil {
			attemptIO = cfg.freshIO(attempt)
		}

		attemptIO = cfg.serialIO(attemptIO)

		// A fresh tail per attempt: a retried command's ExitError must
		// carry the failing attempt's stderr, not its predecessors'.
		var tw *tailWriter
		if attemptIO.Stderr == nil && attemptIO.TTY == nil {
			tw = &tailWriter{max: maxStderrTail}
			attemptIO.Stderr = tw
		}

		var watch *refusalWatch
		if cfg.attempts > 1 {
			watch = &refusalWatch{}
			attemptIO.Stdout, attemptIO.Stderr = watch.wrapBoth(attemptIO.Stdout, attemptIO.Stderr)
		}

		// Redaction goes on last, so it is the first thing the command's
		// output meets: the tail and the caller's writers see only what
		// it lets through.
		attemptIO, flush := cfg.redactIO(attemptIO)

		res, err := limited(ctx, cfg.timeout, name, func(ctx context.Context) (Result, error) {
			return e.once(ctx, cmd, attemptIO)
		})

		// A writer that fails here is one that failed: a command that
		// succeeded reports it, and one that failed keeps its own error.
		if ferr := flush(); err == nil {
			err = ferr
		}

		attachStderrTail(err, tw)

		if err != nil && watch.refused() {
			err = &refusedOutputError{err: err}
		}

		return res, err
	})

	return res, nameCommand(err, name)
}

// Output runs cmd and returns its captured standard output — the exact
// bytes, trailing newline included; [Executor.Text] is the form shaped
// for reading the output as an answer. It is retry-safe by construction:
// each attempt writes into a fresh buffer, so a failed attempt's partial
// output never accumulates into the result. On a non-nil error the
// returned bytes hold whatever standard output was captured, and an
// [ExitError] carries a tail of standard error.
func (e *Executor) Output(ctx context.Context, cmd Command, opts ...Option) ([]byte, error) {
	var stdout bytes.Buffer

	fresh := func(int) IO {
		stdout.Reset()

		return IO{Stdout: &stdout}
	}

	// Output owns the streams, so it forces its own fresh-IO provider
	// after the caller's options (retry safety is not negotiable here).
	// The IO it supplies carries no Stderr, so Run retains the tail an
	// ExitError travels with.
	//
	// Clipped, so the append copies. A caller passing a slice with
	// opts... shares its spare capacity with every other call given it,
	// and two running at once would capture into each other's buffers.
	_, err := e.Run(ctx, cmd, IO{}, append(slices.Clip(opts), WithFreshIO(fresh))...)

	return stdout.Bytes(), err
}

// Text runs cmd and returns its standard output as a string with
// trailing carriage returns and newlines removed — the shape wanted when
// the output is an answer rather than data. Leading and interior
// whitespace survive; use [Executor.Output] for the exact bytes.
//
// On a non-nil error the string holds whatever standard output was
// captured, and an [ExitError] carries a tail of standard error.
func (e *Executor) Text(ctx context.Context, cmd Command, opts ...Option) (string, error) {
	out, err := e.Output(ctx, cmd, opts...)

	return strings.TrimRight(string(out), "\r\n"), err
}

// Lines runs cmd and calls onLine for each line of its standard output.
// Stderr goes nowhere, though an [ExitError] still carries a bounded tail
// of it. Lines applies the same retry and sudo policy as Run;
// note that a failed-then-retried attempt may have already delivered some
// lines before failing.
//
// onLine is called serially, from a goroutine Lines starts, and every call
// has returned before Lines does. The command's output is not read while
// onLine runs, so it must not block indefinitely.
//
// A panic in onLine stops the command and is raised again from Lines, on
// the caller's goroutine, where it can be recovered. A test that ends
// itself from onLine, as require does, ends the goroutine that called
// Lines.
//
// A single line longer than 1 MiB fails the stream: the command is
// stopped, and the error wraps [bufio.ErrTooLong].
func (e *Executor) Lines(ctx context.Context, cmd Command, onLine func(string), opts ...Option) (Result, error) {
	cfg, err := e.configFor(opts)
	if err != nil {
		return Result{}, err
	}

	name := displayName(cmd)
	cmd = applySudo(cfg, cmd)

	res, err := e.runWithRetry(ctx, cfg, func(int) (Result, error) {
		return limited(ctx, cfg.timeout, name, func(ctx context.Context) (Result, error) {
			return e.streamOnce(ctx, cfg, cmd, onLine)
		})
	})

	return res, nameCommand(err, name)
}

// Upload copies a local path to the target, retrying on transport
// failures per the executor's default policy. Transfers are path-based
// and every file lands by rename, so a retry re-reads the source,
// finishes what a failed attempt started, and never corrupts the
// destination. As [WithRetry] says, it does not reconnect a provider's
// Environment whose connection is lost.
func (e *Executor) Upload(ctx context.Context, localPath, remotePath string, opts ...TransferOption) error {
	return e.retryTransfer(ctx, func() error {
		return e.env.Upload(ctx, localPath, remotePath, opts...)
	})
}

// Download copies a target path to the local filesystem, with the same
// retry policy as Upload.
func (e *Executor) Download(ctx context.Context, remotePath, localPath string, opts ...TransferOption) error {
	return e.retryTransfer(ctx, func() error {
		return e.env.Download(ctx, remotePath, localPath, opts...)
	})
}

// configFor overlays per-call options on the executor's defaults.
func (e *Executor) configFor(opts []Option) (execConfig, error) {
	cfg := e.base
	for _, opt := range opts {
		opt(&cfg)
	}

	if err := cfg.validate(); err != nil {
		return cfg, err
	}

	return cfg, nil
}

// limited runs one attempt under the time limit [WithTimeout] set, and
// reports an attempt the limit stopped as a [TimeoutError] naming the
// command. With no limit it runs the attempt under ctx as given.
//
// The limit is told from the caller's own context by its cause. Both end
// an attempt with an error matching [context.DeadlineExceeded], but only
// a context the limit ended has this attempt's TimeoutError as its cause.
// A caller's deadline that fires first leaves its own cause there, and
// the attempt's error is returned as it came.
//
// An attempt that failed some other way is left alone even when the limit
// has since passed: a command that exited just inside it has an exit
// status, and that is the outcome to report.
func limited(
	ctx context.Context, limit time.Duration, name string, attempt func(context.Context) (Result, error),
) (Result, error) {
	if limit <= 0 {
		return attempt(ctx)
	}

	timeout := &TimeoutError{Limit: limit, Path: name}

	ctx, cancel := context.WithTimeoutCause(ctx, limit, timeout)
	defer cancel()

	res, err := attempt(ctx)
	if err != nil && errors.Is(err, context.DeadlineExceeded) && errors.Is(context.Cause(ctx), timeout) {
		// The timeout stands in for the error the environment gave, so
		// it takes over the one thing that error said which it cannot:
		// where the command was.
		var on *TargetError
		if errors.As(err, &on) {
			return res, &TargetError{Target: on.Target, Err: timeout}
		}

		return res, timeout
	}

	return res, err
}

// once starts cmd, waits for it, and releases the process handle.
func (e *Executor) once(ctx context.Context, cmd Command, stdio IO) (Result, error) {
	proc, err := e.env.Start(ctx, cmd, stdio)
	if err != nil {
		return Result{}, err
	}

	defer func() { _ = proc.Close() }()

	return proc.Wait()
}

// streamOnce runs cmd once, delivering each stdout line to onLine.
func (e *Executor) streamOnce(ctx context.Context, cfg execConfig, cmd Command, onLine func(string)) (Result, error) {
	// The stream can fail while the command is still writing. Nothing
	// reads the pipe after that, so the command has to be stopped, or it
	// blocks on its next write and Wait never returns.
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()

	pr, pw := io.Pipe()

	scanned := scanLines(pr, onLine, cancel)

	tw := &tailWriter{max: maxStderrTail}

	// Redacted as a stream, ahead of the scanner, so a secret that
	// spans lines is hidden as surely as one within a line.
	stdio, flush := cfg.redactIO(IO{Stdout: pw, Stderr: tw})

	proc, err := e.env.Start(ctx, cmd, stdio)
	if err != nil {
		_ = pw.Close()
		_ = pr.Close()

		(<-scanned).broke.resume()

		return Result{}, err
	}

	defer func() { _ = proc.Close() }()

	res, waitErr := proc.Wait()

	// What redaction still holds goes to the scanner and the tail first.
	// A pipe the scanner has already failed refuses it, and the scanner's
	// error below says why.
	_ = flush()

	// Closing the write end signals EOF to the scanner; then drain it.
	_ = pw.Close()
	end := <-scanned
	_ = pr.Close()

	// The command has been stopped and waited for, so nothing is left
	// running behind a caller who is about to unwind.
	end.broke.resume()

	sErr := end.err

	// A failed stream comes first: it is why the command was stopped, so
	// whatever Wait reports after that is its consequence.
	switch {
	case sErr != nil:
		return res, fmt.Errorf("invoke: streaming output: %w", sErr)
	case waitErr != nil:
		attachStderrTail(waitErr, tw)

		return res, waitErr
	default:
		return res, nil
	}
}

// scanEnd is how reading a command's lines ended.
type scanEnd struct {
	// err is the stream's failure, or nil when it was read to its end.
	err error

	// broke is set when onLine did not return: it panicked, or ended
	// its goroutine as a failing test's FailNow does. The caller is owed
	// the same ending.
	broke *brokenCallback
}

// scanLines reads pr on a goroutine of its own, calling onLine for each
// line, and reports how that ended. A stream that fails, or a callback
// that does not return, fails the writer and calls stop.
func scanLines(pr *io.PipeReader, onLine func(string), stop func()) <-chan scanEnd {
	ended := make(chan scanEnd, 1)

	go func() {
		returned := false

		defer func() {
			if returned {
				return
			}

			broke := &brokenCallback{panicked: recover()}

			// Nothing reads the stream now. Fail the writer and stop
			// the command, as for a stream that failed, and let the
			// caller go.
			_ = pr.CloseWithError(errCallbackBroke)

			stop()

			ended <- scanEnd{err: errCallbackBroke, broke: broke}
		}()

		scanner := bufio.NewScanner(pr)
		scanner.Buffer(make([]byte, lineScannerStart), lineScannerMax)

		for scanner.Scan() {
			onLine(scanner.Text())
		}

		if err := scanner.Err(); err != nil {
			// Fail the writer rather than block it, for a provider that
			// is writing from somewhere cancellation does not reach,
			// then stop the command for one that is not.
			_ = pr.CloseWithError(err)

			stop()
		}

		returned = true

		ended <- scanEnd{err: scanner.Err()}
	}()

	return ended
}

// errCallbackBroke fails the stream when onLine did not return. It is
// never returned: the caller gets what onLine did instead.
var errCallbackBroke = errors.New("invoke: the line callback did not return")

// brokenCallback records how a call to onLine ended without returning.
type brokenCallback struct {
	// panicked is the value it panicked with, or nil when it ended its
	// goroutine instead.
	panicked any
}

// resume ends the calling goroutine the way onLine ended the one it ran
// on. A nil receiver, for a callback that always returned, does nothing.
//
// onLine runs on a goroutine of its own, so that a provider writing
// output before Start returns has somewhere to write it. Left there, a
// panic in it would bring the program down past any recover of the
// caller's, and a test ending itself from it would end the wrong
// goroutine and leave Lines waiting for ever.
func (b *brokenCallback) resume() {
	if b == nil {
		return
	}

	if b.panicked != nil {
		panic(b.panicked)
	}

	runtime.Goexit()
}

// attachStderrTail copies the retained stderr tail onto an [ExitError]
// that does not already carry one. Any other error, an empty tail, or a
// nil writer (the caller claimed the stream) leaves err untouched.
func attachStderrTail(err error, tw *tailWriter) {
	if tw == nil || len(tw.buf) == 0 {
		return
	}

	var exitErr *ExitError
	if errors.As(err, &exitErr) && len(exitErr.Stderr) == 0 {
		exitErr.Stderr = tw.buf
	}
}

// displayName is what an error calls cmd: the name the caller gave it,
// or its executable.
func displayName(cmd Command) string {
	if cmd.Name != "" {
		return cmd.Name
	}

	return cmd.Path
}

// nameCommand records what the caller calls the command on an
// [ExitError] that does not already name one, and returns the error to
// report. Any other error is returned untouched. Nothing else of the
// command is recorded: the arguments and environment stay out of an error
// message, which may be logged far from where the command ran.
//
// A provider may hand back the ExitError wrapped, and a wrapper that
// formatted its message up front ("wait: %w") does not see the new
// Path. When the message still does not carry the named form, the error
// is wrapped once more with the name in front, keeping the chain for
// errors.As. A wrapper that defers to the ExitError's own message
// already names it, and is left alone rather than named twice.
func nameCommand(err error, name string) error {
	var exitErr *ExitError
	if !errors.As(err, &exitErr) || exitErr.Path != "" {
		return err
	}

	exitErr.Path = name

	if strings.Contains(err.Error(), exitErr.Error()) {
		return err
	}

	return fmt.Errorf("%s: %w", name, err)
}

// tailWriter retains the last max bytes written through it, so a failing
// command's stderr can travel on its [ExitError] without unbounded
// memory. An invocation's stderr has a single writer, so it does not
// synchronize.
type tailWriter struct {
	max int
	buf []byte
}

// Write implements io.Writer; it never fails.
func (w *tailWriter) Write(p []byte) (int, error) {
	if len(p) >= w.max {
		w.buf = append(w.buf[:0], p[len(p)-w.max:]...)

		return len(p), nil
	}

	if overflow := len(w.buf) + len(p) - w.max; overflow > 0 {
		n := copy(w.buf, w.buf[overflow:])
		w.buf = w.buf[:n]
	}

	w.buf = append(w.buf, p...)

	return len(p), nil
}
