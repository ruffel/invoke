package invoke

import (
	"context"
	"errors"
	"fmt"
	"time"
)

// The error taxonomy distinguishes three families of failure, and every
// provider classifies into it:
//
//   - The command ran and failed: [ExitError]. Terminal — never retried,
//     because the command may have had side effects.
//   - The command could not run because the transport failed (connection
//     lost, daemon unreachable): [TransportError]. The only retryable
//     family.
//   - The command could not run for a deterministic reason, or the caller
//     stopped it: errors wrapping the sentinels below, the context's own
//     error, or a [TimeoutError] for a limit the caller set. Terminal.
//
// Anything unclassified is treated as terminal: retrying is the behavior
// that must be earned by explicit classification, not the default.
var (
	// ErrClosed reports an operation on an environment or process that
	// has been closed.
	ErrClosed = errors.New("invoke: closed")

	// ErrNotSupported reports a feature the target cannot provide, such
	// as TTY allocation or signal delivery. Providers return it (wrapped,
	// with context) rather than silently ignoring the request.
	ErrNotSupported = errors.New("invoke: not supported")

	// ErrNotFound reports that the executable could not be resolved on
	// the target.
	ErrNotFound = errors.New("invoke: executable not found")

	// ErrConnectionLost reports that the connection to the target failed
	// under a command that had started, or may have: no exit status came
	// back, so whether the command ran to completion is not known.
	//
	// It is terminal, and never retried: running the command again would
	// run it twice if the first did take effect. That is what sets it
	// apart from a [TransportError], which says the command did not
	// start. What the two share is that the connection is not to be
	// trusted with the next command; an environment made by
	// [Reconnecting] replaces its connection after either.
	//
	// The ssh and docker providers return it. A local command has no
	// connection to lose, so the local provider does not.
	ErrConnectionLost = errors.New("invoke: connection lost")

	// ErrInvalidWorkdir reports that the requested working directory does
	// not exist or cannot be entered on the target.
	ErrInvalidWorkdir = errors.New("invoke: invalid working directory")
)

// ExitError reports that a command ran and terminated unsuccessfully —
// either by exiting non-zero or by being killed by a signal.
//
// It is always terminal: the command executed, so retrying is never safe
// to assume. Extract it with errors.As:
//
//	var exitErr *invoke.ExitError
//	if errors.As(err, &exitErr) {
//	    log.Printf("exited %d", exitErr.Code)
//	}
type ExitError struct {
	// Code is the exit status. It is -1 when the process was terminated
	// by a signal.
	Code int

	// Signal is set when the process was terminated by a signal instead
	// of exiting.
	Signal Signal

	// Stderr optionally holds a tail of the process's standard error,
	// attached by the [Executor] for diagnostics whenever the caller did
	// not claim the stream. Providers leave it empty.
	Stderr []byte

	// Path names the command that failed, so an error in a log of many
	// commands can be told apart: the caller's [Command.Name] where it
	// set one, and otherwise the executable as [Command.Path] gave it.
	// Nothing else of the command is put here: arguments, environment and
	// standard error may carry secrets, and an error message travels
	// further than the command did. Under [WithSudo] it is the wrapped
	// command, not sudo. The [Executor] sets it; providers leave it
	// empty, and the message then reads as before.
	Path string
}

// Error returns a description of how the process terminated, led by Path
// when it is set. [ExitError.Status] is the description alone.
func (e *ExitError) Error() string {
	if e.Path != "" {
		return e.Path + ": " + e.Status()
	}

	return e.Status()
}

// Status describes how the process terminated and nothing else: "process
// exited with code 1", or "process terminated by signal KILL". It is the
// text of Error without Path in front, for a caller composing a message
// that names the command in its own words.
func (e *ExitError) Status() string {
	if e.Signal != "" {
		return fmt.Sprintf("process terminated by signal %s", e.Signal)
	}

	return fmt.Sprintf("process exited with code %d", e.Code)
}

// TimeoutError reports that a command was stopped because it outlasted
// the limit [WithTimeout] gave it.
//
// It is terminal, like [ExitError]: the command started and may have
// taken effect. It matches [context.DeadlineExceeded] under errors.Is, as
// a context that timed out would, but is only ever the limit's doing. A
// deadline or a cancellation on the caller's own context is reported as
// the context's error and is never a TimeoutError.
type TimeoutError struct {
	// Limit is the time the command was allowed.
	Limit time.Duration

	// Path names the command, as [ExitError.Path] does.
	Path string
}

// Error says how long the command was given, led by Path when it is set.
func (e *TimeoutError) Error() string {
	msg := fmt.Sprintf("timed out after %s", e.Limit)
	if e.Path != "" {
		return e.Path + ": " + msg
	}

	return msg
}

// Is reports that a TimeoutError matches [context.DeadlineExceeded].
func (e *TimeoutError) Is(target error) bool {
	return target == context.DeadlineExceeded
}

// TransportError reports that the transport to the target failed, leaving
// the operation safe to repeat: a connection lost, a daemon unreachable or
// a session broken before the command started, or during a file transfer.
//
// It is the only retryable family in the taxonomy: the failure is
// environmental, not a verdict about the command.
//
// So a provider returns one for a command only when the command did not
// start. Once it may have, a transport that fails says nothing about what
// the command did, and the failure is an ordinary error, which is never
// retried.
//
// It is not a wrapper for one. Because it unwraps, a TransportError
// carrying an [ExitError] or one of the sentinels above belongs to both
// families at once, and the outcome it carries is the one that decides:
// such an error is terminal and is never retried. A provider with a
// verdict about the command should return that verdict rather than dress
// it as a transport failure.
type TransportError struct {
	// Op is a short label, chosen by the provider, for the operation that
	// failed ("start", "session", "inspect", "archive", ...). It is for
	// diagnostics, not dispatch: the set is not closed and differs between
	// providers, so classify on the error's family and the sentinels it
	// wraps rather than on Op.
	Op string

	// Err is the underlying transport failure.
	Err error
}

// Error describes the failed operation and its cause.
func (e *TransportError) Error() string {
	return fmt.Sprintf("transport failure during %s: %v", e.Op, e.Err)
}

// Unwrap returns the underlying transport failure.
func (e *TransportError) Unwrap() error {
	return e.Err
}

// TargetError says which target a failure happened on. An [Environment]
// made by [Reconnecting] with a target name wraps every error it returns
// in one, so that among the failures of many targets each can be traced
// to its own:
//
//	var on *invoke.TargetError
//	if errors.As(err, &on) {
//	    log.Printf("failed on %s", on.Target)
//	}
//
// An error an [Executor] makes for itself, rather than receiving from the
// environment, carries no TargetError: an option it rejects, a line too
// long for [Executor.Lines], or redacted output it could not deliver.
//
// It adds the name and nothing else. The error it carries is reached by
// errors.Is and errors.As as before, so it belongs to whichever family
// that error does.
type TargetError struct {
	// Target is the name the environment was given for its target.
	Target string

	// Err is the failure.
	Err error
}

// Error returns the failure's own message, led by the target.
func (e *TargetError) Error() string {
	return e.Target + ": " + e.Err.Error()
}

// Unwrap returns the failure.
func (e *TargetError) Unwrap() error {
	return e.Err
}
