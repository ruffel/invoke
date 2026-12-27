package docker

import (
	"bytes"
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"io"
	"path"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/moby/moby/api/pkg/stdcopy"
	"github.com/moby/moby/client"
	"github.com/ruffel/invoke"
	"github.com/ruffel/invoke/internal/output"
)

// process implements invoke.Process for a command running in a container.
type process struct {
	env     *Environment
	execID  string
	pidFile string
	started time.Time

	// attach is the command's stream. doWait closes it once the outcome
	// is in; stop closes it early to abandon a command it cannot end, and
	// discard to tear down one never handed back.
	attach client.ExecAttachResult

	// copied closes when pumpOutput has read the stream to its end, which
	// is the daemon's signal that the command finished, or when stop has
	// let the stream go. copyErr, and the sinks' errors, are written by
	// pumpOutput before copied closes and read only after it has, inside
	// doWait, which is why no lock guards them.
	copied  chan struct{}
	copyErr error

	// stdout and stderr deliver to the caller's writers. A failure of
	// theirs is kept apart from copyErr because it says nothing about
	// the transport: the stream was fine, the destination was not.
	stdout, stderr *output.Sink

	// tty records that a terminal was allocated, which changes both the
	// framing of the daemon's stream and where stderr goes.
	tty bool

	closedByUser atomic.Bool
	ctxErr       func() error

	// abandoned records that this side let go of a command it had no way
	// to stop, which only a container without a shell leaves it.
	abandoned atomic.Bool

	// sentSignal records a signal this process actually delivered, which
	// is the only evidence available that an exit was a signal death.
	sentSignal atomic.Value

	waitReturned atomic.Bool
	waitOnce     sync.Once
	result       invoke.Result
	waitErr      error

	closeOnce sync.Once

	// done is closed by doWait once the outcome is settled, and releases
	// monitorContext.
	done chan struct{}
}

// Start runs cmd in the container and returns a handle to it.
func (e *Environment) Start(ctx context.Context, cmd invoke.Command, stdio invoke.IO) (invoke.Process, error) {
	if err := e.life.Err(); err != nil {
		return nil, fmt.Errorf("docker: start: %w", err)
	}

	if err := cmd.Validate(); err != nil {
		return nil, fmt.Errorf("docker: start: %w", err)
	}

	if err := ctx.Err(); err != nil {
		return nil, fmt.Errorf("docker: start: %w", err)
	}

	if err := e.preCheck(ctx, cmd); err != nil {
		return nil, err
	}

	argv, pidFile := e.wrapCommand(cmd)

	execID, err := e.createExec(ctx, cmd, argv, stdio.TTY)
	if err != nil {
		return nil, err
	}

	attach, err := e.client.ExecAttach(ctx, execID, client.ExecAttachOptions{TTY: stdio.TTY != nil})
	if err != nil {
		return nil, classifyAttach(err)
	}

	p := &process{
		env:     e,
		execID:  execID,
		pidFile: pidFile,
		started: time.Now(),
		attach:  attach,
		tty:     stdio.TTY != nil,
		copied:  make(chan struct{}),
		ctxErr:  ctx.Err,
		done:    make(chan struct{}),
	}

	if err := e.life.Track(p); err != nil {
		// The environment closed while the exec was being created; tear it
		// down rather than leak it, detaching from ctx exactly as the other
		// kill paths do.
		//nolint:contextcheck // discard's kill detaches by design; see kill's comment.
		p.discard()

		return nil, fmt.Errorf("docker: start: %w", err)
	}

	// pumpStdin is not waited for. Closing the stream ends a copy blocked
	// writing to it, but nothing ends one blocked in the caller's own
	// Reader, so such a copy is abandoned rather than allowed to hold Wait.
	go p.pumpStdin(stdio.Stdin)
	go p.pumpOutput(stdio)
	go p.monitorContext(ctx)

	return p, nil
}

// preCheck validates the command's working directory and executable
// before running it, by running preCheckScript.
//
// The daemon accepts both without complaint and reports the failure only
// once the command is under way: as a diagnostic on the command's own
// stderr, under exit status 127. That status is indistinguishable from a
// shell reporting its own command-not-found, and the diagnostic would
// reach the caller as though the command had written it. Checking first
// keeps both out of the caller's way and names the problem at Start.
//
// The check needs a shell; without one the daemon's own behaviour stands,
// and the condition surfaces as exit status 127.
func (e *Environment) preCheck(ctx context.Context, cmd invoke.Command) error {
	if !e.hasShell {
		return nil
	}

	callerPath, hasPath := cmd.LookupEnv("PATH")

	set := ""
	if hasPath {
		set = "1"
	}

	_, code, err := e.runRaw(ctx, []string{"sh", "-c", preCheckScript(), "sh", cmd.Dir, cmd.Path, set, callerPath})
	if err != nil {
		return fmt.Errorf("docker: start: %w", err)
	}

	switch code {
	case preCheckBadDir:
		return fmt.Errorf("docker: start: workdir %q: %w", cmd.Dir, invoke.ErrInvalidWorkdir)
	case preCheckNotFound:
		return fmt.Errorf("docker: start %q: %w", cmd.Path, invoke.ErrNotFound)
	default:
		return nil
	}
}

// createExec registers the command with the daemon.
//
// A terminal merges the command's two output streams into one, so stderr
// is not attached separately when one is requested; there is nothing left
// on it to carry.
func (e *Environment) createExec(ctx context.Context, cmd invoke.Command, argv []string, tty *invoke.TTY) (string, error) {
	opts := client.ExecCreateOptions{
		User:         e.cfg.User,
		Privileged:   e.cfg.Privileged,
		AttachStdin:  true,
		AttachStdout: true,
		AttachStderr: tty == nil,
		Env:          cmd.Env,
		WorkingDir:   cmd.Dir,
		Cmd:          argv,
	}

	if tty != nil {
		cols, rows := tty.Size()
		opts.TTY = true
		opts.ConsoleSize = client.ConsoleSize{Height: uint(rows), Width: uint(cols)} //nolint:gosec // Terminal dimensions are small positives.
	}

	resp, err := e.client.ExecCreate(ctx, e.id, opts)
	if err != nil {
		return "", classifyStart(err)
	}

	return resp.ID, nil
}

// wrapCommand renders the argument vector to execute, and the path of the
// file the wrapper writes its process id to.
//
// Signals need the id of the process as the container sees it. The
// daemon reports the host's view, which names a different process inside
// the container's namespace — the classic way to signal the wrong thing.
// A shell records its own id and then replaces itself with the command,
// so the recorded id is the command's own.
func (e *Environment) wrapCommand(cmd invoke.Command) ([]string, string) {
	if !e.canSignal() {
		return append([]string{cmd.Path}, cmd.Args...), ""
	}

	pidFile := path.Join(e.scratch, ".invoke-pid-"+rand.Text())

	// The shell by its own path, not by name: the exec runs with the
	// caller's environment, whose PATH need not list it.
	argv := append([]string{e.shell, "-c", wrapperScript, "sh", pidFile, cmd.Path}, cmd.Args...)

	return argv, pidFile
}

// Wait blocks until the command completes and returns its outcome.
func (p *process) Wait() (invoke.Result, error) {
	p.waitOnce.Do(p.doWait)

	return p.result, p.waitErr
}

// Signal delivers sig to the command inside the container.
func (p *process) Signal(sig invoke.Signal) error {
	if p.closedByUser.Load() {
		return fmt.Errorf("docker: signal: %w", invoke.ErrClosed)
	}

	if p.waitReturned.Load() {
		return errors.New("docker: signal: process has exited")
	}

	if p.pidFile == "" {
		return fmt.Errorf("docker: signal %s: %s: %w", sig, p.env.noSignalReason(), invoke.ErrNotSupported)
	}

	if !supportedSignal(sig) {
		return fmt.Errorf("docker: signal %s: %w", sig, invoke.ErrNotSupported)
	}

	if err := p.kill(sig); err != nil {
		return fmt.Errorf("docker: signal %s: %w", sig, err)
	}

	return nil
}

// Close terminates the command if it is still running and waits for the
// outcome to settle. In a container without a shell it abandons the
// command instead, as stop describes. It is idempotent.
func (p *process) Close() error {
	p.closeOnce.Do(func() {
		p.closedByUser.Store(true)

		if !p.waitReturned.Load() {
			p.stop()
		}

		_, _ = p.Wait()
	})

	return nil
}

// stop ends the command, or lets go of it when it cannot be ended.
//
// Without a recorded process id there is no signalling it: the wrapper
// needs a shell and a writable directory to record one, and the kill needs
// the id. A wrapper can also fail to write it after all, say on a full
// disk, and then the kill finds nothing. Waiting for it to finish on its own
// would hold Close, and cancellation, for the whole life of the command.
// So the command is abandoned instead: its input is ended, which is all
// it takes for one reading to EOF, and the stream is let go, which is
// what ends the wait. Whatever else it was doing, it goes on doing in the
// container, and the outcome says so.
//
// A command that has already finished is not abandoned: there is nothing
// to let go of, and its own outcome stands. That is asked before the
// stream is released, not after, because releasing it is not neutral:
// under a terminal it hangs the terminal up, which can end the command,
// and an answer read afterwards would report that ending as its own.
func (p *process) stop() {
	if p.pidFile != "" && p.kill(invoke.SIGKILL) == nil {
		return
	}

	if p.finished() {
		return
	}

	p.abandoned.Store(true)

	if !p.tty {
		_ = p.attach.CloseWrite()
	}

	p.attach.Close()
}

// finished reports whether the daemon has the command as over. An inspect
// that fails says nothing either way, and is taken as still running:
// abandoning a command that had finished costs only its outcome, where
// waiting on one that had not is the hang stop exists to avoid.
//
// Not running is not enough to go by. The daemon opens the stream before
// it starts the command, and until then it calls the command not running
// too, with no process id and an exit code of zero. A command that is over
// kept its process id, and one that could not be started has a failing
// status.
func (p *process) finished() bool {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(context.Background()), p.env.cfg.timeout())
	defer cancel()

	inspect, err := p.env.client.ExecInspect(ctx, p.execID, client.ExecInspectOptions{})

	return err == nil && !inspect.Running && (inspect.PID != 0 || inspect.ExitCode != 0)
}

// discard tears down an exec that was created but never handed back,
// because the environment closed before it could be tracked. The stdin
// and output pumps have not started, so there is nothing to unblock;
// killing the process and closing the stream is the whole of it.
func (p *process) discard() {
	if !p.tty {
		_ = p.attach.CloseWrite()
	}

	// Best effort, exactly as Close's own kill is: a shell-less container
	// cannot be signalled, and the exec then runs to its own end whether
	// this is reached or not.
	_ = p.kill(invoke.SIGKILL)

	p.attach.Close()
}

// kill signals the command by the id its wrapper recorded.
//
// The kill runs on a context detached from the caller's: it is most
// needed exactly when the caller's context has just been canceled, and a
// canceled context would make the daemon refuse the request that performs
// the termination.
func (p *process) kill(sig invoke.Signal) error {
	if p.pidFile == "" {
		return fmt.Errorf("signal delivery: %w", invoke.ErrNotSupported)
	}

	ctx, cancel := context.WithTimeout(context.WithoutCancel(context.Background()), p.env.cfg.timeout())
	defer cancel()

	// Recorded before the kill is delivered, not after it is confirmed.
	// The command dies the instant the signal lands, which can be well
	// before the request that sent it returns, and the wait that reads
	// this is racing the same event. Recording the intent up front means
	// the death is recognizable as this side's doing however that race
	// falls; a signal that never arrived stays harmless, because an exit
	// is only credited to it when the status matches the signal too.
	p.sentSignal.Store(sig)

	_, code, err := p.env.runRaw(ctx, []string{"sh", "-c", killScript, "sh", string(sig), p.pidFile})
	if err != nil {
		return err
	}

	if code != 0 {
		return errors.New("the command's process id was never recorded")
	}

	return nil
}

// pumpStdin forwards the caller's input and then closes the write side,
// so a command reading to EOF is not left waiting.
func (p *process) pumpStdin(stdin io.Reader) {
	if stdin != nil {
		_, _ = io.Copy(p.attach.Conn, stdin)
	}

	// Half-closing signals end-of-input on a multiplexed stream, but a
	// terminal is one bidirectional stream: closing its write half tears
	// the whole connection down, and the command's output with it. Under a
	// TTY the write side is left to close with the rest of the connection
	// when the process exits.
	if !p.tty {
		_ = p.attach.CloseWrite()
	}
}

// pumpOutput demultiplexes the attached stream into the caller's writers.
// Without a terminal the daemon frames stdout and stderr on one
// connection; stdcopy separates them.
//
// The stream is read to its end even once a caller's writer has failed.
// It ends only when the command exits, and a command whose output nobody
// reads blocks on its next write instead.
func (p *process) pumpOutput(stdio invoke.IO) {
	defer close(p.copied)

	p.stdout = output.NewSink(stdio.Stdout)
	p.stderr = output.NewSink(stdio.Stderr)

	// Under a terminal the daemon sends the command's bytes as they are,
	// with stderr already merged into them; without one it frames the two
	// streams together and stdcopy separates them again.
	if p.tty {
		if _, err := io.Copy(p.stdout, p.attach.Reader); err != nil && !errors.Is(err, io.EOF) && !p.abandoned.Load() {
			p.copyErr = err
		}

		return
	}

	_, err := stdcopy.StdCopy(p.stdout, p.stderr, p.attach.Reader)
	if err != nil && !errors.Is(err, io.EOF) && !p.abandoned.Load() {
		p.copyErr = err
	}
}

// writeErr is the first failure of the caller's writers, stdout's first.
func (p *process) writeErr() error {
	return output.FirstErr(p.stdout, p.stderr)
}

// doWait collects the outcome once the output stream has ended, which is
// the daemon's signal that the command finished.
func (p *process) doWait() {
	defer close(p.done)
	defer p.env.life.Untrack(p)
	defer p.attach.Close()

	// The attached stream ends when the command exits, so waiting on the
	// copy is the wait; polling would only add latency and a cap to
	// exceed.
	<-p.copied

	duration := time.Since(p.started)
	p.result, p.waitErr = p.outcome(duration)
	p.waitReturned.Store(true)

	p.cleanupPIDFile()
}

// outcome asks the daemon for the exit status and folds it into the
// package taxonomy.
//
// The status is asked for before the attribution flags are read.
// Cancellation and Close are things this side did, and neither unruns a
// command the daemon already has a status for: the command finished,
// whatever this side went on to want. Reading the flags first turned a
// completed command into a cancellation whenever the two raced — and a
// caller who retries on cancellation would then run it again.
//
// What the flags may claim is a death this side could have caused: an
// exit that matches a signal sent from here, or no status to be had. The
// inspect deliberately outlives the caller's context so that asking is
// still possible once it has been canceled.
func (p *process) outcome(duration time.Duration) (invoke.Result, error) {
	if p.abandoned.Load() {
		return p.abandonedOutcome(duration)
	}

	inspect, inspectErr := p.inspect()
	if inspectErr == nil {
		if res, out, settled := p.reportedExit(inspect.ExitCode, duration); settled {
			return res, out
		}
	}

	if p.closedByUser.Load() {
		return invoke.Result{ExitCode: -1, Duration: duration},
			fmt.Errorf("docker: wait: process terminated by Close: %w", invoke.ErrClosed)
	}

	if ctxErr := p.ctxErr(); ctxErr != nil {
		return invoke.Result{ExitCode: -1, Duration: duration}, fmt.Errorf("docker: wait: %w", ctxErr)
	}

	// Deliberately not a TransportError, though the transport is what
	// failed: that is the family a retry acts on, and this command was
	// started. Whatever it did, running it again would do twice.
	if inspectErr != nil {
		return invoke.Result{ExitCode: -1, Duration: duration}, &lostError{
			msg: "docker: wait: the daemon did not report an exit status, " +
				"so the command may or may not have run to completion",
			err: inspectErr,
		}
	}

	// A kill matching a signal sent from here, which nobody here has
	// claimed: the command's own death by the caller's own Signal.
	sig, _ := p.signalDeath(inspect.ExitCode)

	return invoke.Result{ExitCode: -1, Duration: duration}, &invoke.ExitError{Code: -1, Signal: sig}
}

// abandonedOutcome reports a command this side let go of. It was still
// running when it was let go of, as stop established, so whatever became
// of it afterwards was Close's or the cancellation's doing, not the
// command's: it is reported as such, never as an exit of its own.
func (p *process) abandonedOutcome(duration time.Duration) (invoke.Result, error) {
	const why = "nothing in the container could stop it, so it was abandoned and may still be running"

	if p.closedByUser.Load() {
		return invoke.Result{ExitCode: -1, Duration: duration},
			fmt.Errorf("docker: wait: released by Close; %s: %w", why, invoke.ErrClosed)
	}

	return invoke.Result{ExitCode: -1, Duration: duration},
		fmt.Errorf("docker: wait: released by cancellation; %s: %w", why, p.ctxErr())
}

// reportedExit returns the outcome for a status that settles the command
// on its own, and whether the status was one.
//
// An exit matching a signal sent from here is not: this side may have
// ended the command, so who ended it is decided by the attribution flags
// rather than here.
//
// A status settles the command even when its output did not all arrive.
// The daemon saw it run to an exit, so a failure to deliver the output is
// reported, but never as a transport failure: that is the one family a
// retry acts on, and running a command again because its output went
// astray is what retrying must not do.
func (p *process) reportedExit(exitCode int, duration time.Duration) (invoke.Result, error, bool) { //nolint:revive // The flag distinguishes "not settled here" from a nil outcome.
	if _, ok := p.signalDeath(exitCode); ok {
		return invoke.Result{}, nil, false
	}

	res := invoke.Result{ExitCode: exitCode, Duration: duration}

	switch {
	case exitCode != 0:
		return res, &invoke.ExitError{Code: exitCode}, true
	case p.writeErr() != nil:
		return res, fmt.Errorf("docker: wait: writing the command's output: %w", p.writeErr()), true
	case p.copyErr != nil:
		return res, fmt.Errorf("docker: wait: reading the command's output: %w", p.copyErr), true
	default:
		return res, nil, true
	}
}

// inspect reports the finished command's status, allowing for the daemon
// briefly still calling it running after the stream has closed.
func (p *process) inspect() (client.ExecInspectResult, error) {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(context.Background()), p.env.cfg.timeout())
	defer cancel()

	return p.env.settleInspect(ctx, p.execID)
}

// settleInspect reports an exec's status once the daemon agrees it has
// stopped, allowing for the window where the stream has ended but the
// daemon still calls the command running. An inspect answered inside
// that window carries exit code zero, so trusting one mistakes an
// unfinished command for a successful one.
//
// A failure is returned unclassified, because what it means is the
// caller's to say: a probe of this package's own can be repeated, and a
// command of the caller's cannot.
func (e *Environment) settleInspect(ctx context.Context, execID string) (client.ExecInspectResult, error) {
	const settleInterval = 5 * time.Millisecond

	for {
		inspect, err := e.client.ExecInspect(ctx, execID, client.ExecInspectOptions{})
		if err != nil {
			return client.ExecInspectResult{}, fmt.Errorf("inspecting the command: %w", err)
		}

		if !inspect.Running {
			return inspect, nil
		}

		select {
		case <-ctx.Done():
			// Report the wait as unresolved rather than inventing a
			// status: an exit code of zero beside an error is how a
			// failure gets mistaken for success.
			return client.ExecInspectResult{}, errors.New("the daemon still reports the command running after its output ended")
		case <-time.After(settleInterval):
		}
	}
}

// monitorContext terminates the command when the start context is
// canceled, so cancellation stops work in the container rather than
// merely unblocking the local Wait. In a container without a shell it can
// only abandon the command, which goes on running there.
func (p *process) monitorContext(ctx context.Context) {
	select {
	case <-ctx.Done():
		if !p.waitReturned.Load() {
			// Deliberately not this ctx: it has just been canceled, and
			// the kill is what makes the cancellation mean anything.
			//nolint:contextcheck // kill detaches by design; see its comment.
			p.stop()
		}
	case <-p.done:
	}
}

// cleanupPIDFile removes the wrapper's bookkeeping from the container.
func (p *process) cleanupPIDFile() {
	if p.pidFile == "" {
		return
	}

	ctx, cancel := context.WithTimeout(context.WithoutCancel(context.Background()), p.env.cfg.timeout())
	defer cancel()

	// Best effort: the container may already be gone, and a stale file
	// in a scratch directory is harmless next to failing a completed
	// command.
	if _, _, err := p.env.runRaw(ctx, []string{"rm", "-f", p.pidFile}); err != nil {
		return
	}
}

// runRaw runs one command the provider needs for itself on an exec of its
// own, and returns its stdout and exit status; stderr is discarded. Every
// such command, from the probes at connect time to the kill and the
// staging around an upload, goes through it.
//
// It deliberately does not refuse once the environment has closed: Close
// marks it closed first and then tears down through here, killing
// commands and removing their pid files, while stopped uploads remove
// their staging the same way.
func (e *Environment) runRaw(ctx context.Context, argv []string) (string, int, error) {
	resp, err := e.client.ExecCreate(ctx, e.id, client.ExecCreateOptions{
		AttachStdout: true,
		AttachStderr: true,
		User:         e.cfg.User,
		Cmd:          argv,
	})
	if err != nil {
		return "", -1, &invoke.TransportError{Op: "exec", Err: err}
	}

	attach, err := e.client.ExecAttach(ctx, resp.ID, client.ExecAttachOptions{})
	if err != nil {
		return "", -1, &invoke.TransportError{Op: "exec", Err: err}
	}

	defer attach.Close()

	// The attached stream is a hijacked connection that ctx no longer
	// governs, so a daemon that stalls mid-stream would hold the read
	// below past ctx, and Close with it. Closing the stream when ctx ends
	// is what releases the read.
	stop := context.AfterFunc(ctx, attach.Close)
	defer stop()

	var stdout, stderr bytes.Buffer

	if _, err := stdcopy.StdCopy(&stdout, &stderr, attach.Reader); err != nil {
		return "", -1, &invoke.TransportError{Op: "exec", Err: err}
	}

	// Bounded independently of the caller's context, which may carry no
	// deadline: a status that never settles must surface as an error
	// rather than a spin.
	settleCtx, cancel := context.WithTimeout(ctx, e.cfg.timeout())
	defer cancel()

	inspect, err := e.settleInspect(settleCtx, resp.ID)
	if err != nil {
		return stdout.String(), -1, &invoke.TransportError{Op: "inspect", Err: err}
	}

	return stdout.String(), inspect.ExitCode, nil
}

// classifyStart folds a failure to create an exec into the package
// taxonomy. Creating one runs nothing, so a failure the daemon did not
// explain is the transport's, and safe to retry.
func classifyStart(err error) error {
	if refusal := startRefusal(err); refusal != nil {
		return refusal
	}

	return &invoke.TransportError{Op: "start", Err: err}
}

// classifyAttach folds a failure to attach to an exec into the package
// taxonomy.
//
// Attaching is the request that starts the command. When it fails without
// the daemon saying why, the reply may be all that was lost, and the
// command may be running. So it is never a TransportError, which a retry
// would act on by running the command a second time.
func classifyAttach(err error) error {
	if refusal := startRefusal(err); refusal != nil {
		return refusal
	}

	return &lostError{
		msg: "docker: start: the daemon did not confirm the command started, " +
			"so it may or may not be running",
		err: err,
	}
}

// lostError reports a daemon that stopped answering under a command whose
// outcome is therefore unknown. Its message is the provider's own, which
// says what is and is not known; it matches [invoke.ErrConnectionLost] as
// well as the failure it carries, so a caller can tell this from every
// other terminal error without reading the message.
type lostError struct {
	msg string
	err error
}

func (e *lostError) Error() string { return e.msg + ": " + e.err.Error() }

func (e *lostError) Unwrap() []error { return []error{e.err, invoke.ErrConnectionLost} }

// startRefusal returns the sentinel for a rejection the daemon explained,
// or nil when it did not. The daemon reports both a missing executable and
// an unusable working directory as opaque runtime failures, so they are
// recognized by what they say.
func startRefusal(err error) error {
	msg := err.Error()

	switch {
	// The workdir patterns are read first: runc's chdir failure ends in
	// "no such file or directory", and reading the missing-binary
	// patterns before it blamed the executable for a directory that
	// does not exist.
	case strings.Contains(msg, "no such directory"),
		strings.Contains(msg, "not a directory"),
		strings.Contains(msg, "chdir"):
		return fmt.Errorf("docker: start: workdir: %w", invoke.ErrInvalidWorkdir)

	case strings.Contains(msg, "executable file not found"),
		strings.Contains(msg, "no such file or directory"),
		strings.Contains(msg, "starting container process caused: exec"):
		return fmt.Errorf("docker: start: %w", invoke.ErrNotFound)

	default:
		return nil
	}
}

// signalDeath reports whether an exit status is the death of a process
// this one signalled.
//
// The daemon reports a signalled command the same way it reports a
// command that chose to exit with the same number, so the status alone
// cannot distinguish them: a command exiting 143 of its own accord must
// stay an exit code. Attribution therefore rests on evidence — a signal
// this process delivered, whose number the status corroborates — rather
// than on reading any status of 128 or more as a signal.
func (p *process) signalDeath(exitCode int) (invoke.Signal, bool) {
	sent, ok := p.sentSignal.Load().(invoke.Signal)
	if !ok {
		return "", false
	}

	number, known := signalNumber(sent)
	if !known {
		return "", false
	}

	const signalExitBase = 128

	if exitCode != signalExitBase+number {
		return "", false
	}

	return sent, true
}

// linuxSignalNumbers gives each portable signal its number on Linux,
// which is what containers run.
//
//nolint:gochecknoglobals,mnd // A fixed lookup table of the kernel's own numbers.
var linuxSignalNumbers = map[invoke.Signal]int{
	invoke.SIGHUP:  1,
	invoke.SIGINT:  2,
	invoke.SIGQUIT: 3,
	invoke.SIGKILL: 9,
	invoke.SIGUSR1: 10,
	invoke.SIGUSR2: 12,
	invoke.SIGTERM: 15,
}

// signalNumber maps a portable signal name to its number on Linux, which
// is what containers run.
func signalNumber(sig invoke.Signal) (int, bool) {
	number, ok := linuxSignalNumbers[sig]

	return number, ok
}

// supportedSignal reports whether sig is in the portable signal set the
// provider delivers: exactly the names it can number for kill, so the
// two cannot drift apart.
func supportedSignal(sig invoke.Signal) bool {
	_, ok := linuxSignalNumbers[sig]

	return ok
}
