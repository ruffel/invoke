package invoke

import "io"

// Default terminal dimensions used when a TTY is requested without an
// explicit size.
const (
	defaultTTYCols = 80
	defaultTTYRows = 24
)

// IO wires the standard streams for a single invocation of a [Command].
//
// The zero value is safe and non-interactive: the process reads immediate
// EOF from stdin and its output is discarded. An IO's streams are consumed
// by the invocation they are given to. Under retry, pass [WithFreshIO] so
// each attempt gets un-consumed streams: [Executor.Run] refuses to retry
// with a Stdin it cannot replay, and reuses writers as given.
type IO struct {
	// Stdin is the process's standard input. nil means the process sees
	// immediate EOF.
	Stdin io.Reader

	// Stdout receives the process's standard output. nil discards it.
	Stdout io.Writer

	// Stderr receives the process's standard error. nil discards it,
	// though the [Executor] retains a bounded tail of a failed command's
	// standard error for its [ExitError]; pass [io.Discard] to discard
	// unconditionally. Ignored when TTY is set: a pseudo-terminal merges
	// standard error into standard output.
	//
	// One writer may be given as both Stdout and Stderr. It receives the
	// two streams one write at a time, so a
	// plain buffer is safe to share.
	//
	// A writer that fails does not hang Wait or rewrite the command's
	// outcome: a command that failed still reports its [ExitError], and
	// one that succeeded reports exit 0 with the writer's error. The
	// [Executor] never retries an attempt whose output a writer refused,
	// even when the writer's own error is a [TransportError].
	Stderr io.Writer

	// TTY, when non-nil, allocates a pseudo-terminal for the process.
	// Providers declare PTY support via [Capabilities]; on targets
	// without it, starting a command with TTY set fails with an error
	// wrapping [ErrNotSupported].
	TTY *TTY
}

// TTY describes the pseudo-terminal requested for an invocation.
type TTY struct {
	// Cols is the terminal width in character cells. Zero means the
	// default of 80.
	Cols int

	// Rows is the terminal height in character cells. Zero means the
	// default of 24.
	Rows int
}

// Size returns the terminal dimensions to apply, in (cols, rows) order,
// substituting the default 80x24 for unset fields.
func (t TTY) Size() (int, int) {
	cols, rows := t.Cols, t.Rows
	if cols <= 0 {
		cols = defaultTTYCols
	}

	if rows <= 0 {
		rows = defaultTTYRows
	}

	return cols, rows
}
