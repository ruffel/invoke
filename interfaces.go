package invoke

import (
	"context"
	"io"
)

// Environment is a connection to an execution target: the local machine, a
// remote host, a container. Implementations are provided by subpackages;
// all of them satisfy the same behavioral contracts (verified by the
// invoketest suite), so swapping targets does not change semantics.
//
// Implementations outside this module are welcome: hold one to the same
// contracts with [github.com/ruffel/invoke/invoketest.Verify]. This
// interface, like [Process], gains no methods within v1, so an
// implementation that compiles against one v1 release compiles against
// every later one.
//
// Lifecycle: Close is idempotent. After Close, every method fails with an
// error wrapping [ErrClosed], and processes still running are terminated.
// A transfer in flight is stopped, and Close waits for it to unwind: it
// fails wrapping [ErrClosed], never as a [TransportError], and files it
// had already delivered stay whole.
type Environment interface {
	io.Closer

	// Start launches cmd on the target with stdio wiring its streams,
	// and returns a handle to the running process.
	//
	// The context owns the process: when ctx is canceled the provider
	// terminates the process promptly, and Wait returns an error
	// matching ctx.Err().
	Start(ctx context.Context, cmd Command, stdio IO) (Process, error)

	// LookPath resolves name to an executable path on the target,
	// searching the target's own lookup path. If the name cannot be
	// resolved, the error wraps [ErrNotFound].
	LookPath(ctx context.Context, name string) (string, error)

	// Upload copies a local file or directory tree to the target.
	// Writes are atomic per file (a failed transfer never corrupts an
	// existing destination), and missing parent directories at the
	// destination are created. A tree merges into a directory already at
	// the destination, as cp and rsync do: the files it carries replace
	// their namesakes, and nothing else there is removed. A directory
	// already there keeps its own mode, and one the transfer creates gets
	// its source's. Canceling ctx
	// stops the transfer and returns an error matching ctx.Err(): files
	// already delivered stay whole, and no partial file is left behind.
	//
	// A localPath that is a symbolic link is followed, whatever the
	// symlink policy: what it leads to is copied, under remotePath. The
	// policy is about links inside a tree.
	//
	// A remotePath ending in a separator is refused. It names a directory
	// to put the source in rather than the destination itself, and those
	// are different transfers; name the destination.
	//
	// A relative remotePath resolves against the target's own working
	// directory, as a command's relative paths do, so where it lands
	// depends on the target: the process's working directory locally, the
	// login directory over SSH, the container's working directory in a
	// container, and / in the fake. Name an absolute path for a transfer
	// that must land in the same place everywhere.
	Upload(ctx context.Context, localPath, remotePath string, opts ...TransferOption) error

	// Download copies a file or directory tree from the target to the
	// local filesystem, with the same atomicity and parent-creation
	// semantics as Upload. A remotePath that is a symbolic link is
	// followed, and a localPath ending in a separator is refused, in the
	// same way. A relative remotePath resolves as it does for Upload.
	Download(ctx context.Context, remotePath, localPath string, opts ...TransferOption) error

	// OS reports the target's operating system.
	OS() TargetOS

	// Capabilities reports which optional features this target supports.
	// A declared capability works; an undeclared one fails with an error
	// wrapping [ErrNotSupported]. There is no silent middle ground.
	Capabilities() Capabilities
}

// Process is a handle to a command started by [Environment.Start].
type Process interface {
	// Wait blocks until the process exits and returns its Result. It is
	// idempotent: repeated calls return the same outcome without
	// blocking again.
	//
	// The (Result, error) pair follows the package error taxonomy: nil
	// error means exit zero; an [ExitError] means the process ran and
	// terminated unsuccessfully; any other error means the process did
	// not run to completion. Cancellation and Close surface as errors
	// matching ctx.Err() or wrapping [ErrClosed] — never as ExitError.
	Wait() (Result, error)

	// Signal delivers sig to the process. It either delivers the signal
	// or returns an error (wrapping [ErrNotSupported] when the target
	// cannot deliver it); it never silently does nothing.
	//
	// What reaches the process is guaranteed. What reaches its children
	// is not, and targets differ: one that runs the command in a process
	// group of its own signals the whole group, which is what a terminal
	// does and what the local machine therefore does; one that can only
	// address a single process signals that one alone. Code that needs a
	// command's children to receive a signal should send it to them
	// rather than rely on which kind of target it is talking to.
	Signal(sig Signal) error

	// Close releases the handle, terminating the process if it is still
	// running. It is idempotent, and it unblocks any Wait in progress —
	// which then reports an error wrapping [ErrClosed], never an
	// ExitError, for a process killed by Close.
	io.Closer
}

// Capabilities declares the optional features an [Environment] supports.
//
// The contract is symmetric: a true field means the feature demonstrably
// works on this target; a false field means using it fails with an error
// wrapping [ErrNotSupported]. Providers never advertise a capability they
// cannot deliver, and never quietly ignore a request for one they lack.
type Capabilities struct {
	// TTY reports whether the target can allocate a pseudo-terminal for
	// a command (IO.TTY).
	TTY bool

	// Signals reports whether Process.Signal actually delivers signals
	// to the running process.
	Signals bool

	// SymlinkPreserve reports whether file transfers can recreate
	// symbolic links as links ([SymlinkPreserve]).
	SymlinkPreserve bool
}
