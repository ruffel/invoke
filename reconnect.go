package invoke

import (
	"context"
	"errors"
	"fmt"
	"sync"
)

// OpenFunc connects to a target and returns the [Environment] for it. It
// is what a provider's constructor does, with its options already
// decided: a closure over ssh.New or docker.New.
type OpenFunc func(ctx context.Context) (Environment, error)

// Reconnecting returns an [Environment] for one target that replaces its
// connection when the connection fails. Every provider's own Environment
// is a single connection, which is never made again once lost; this is
// the one to hold on to across a loss.
//
// It opens the first connection before returning, under ctx, and fails
// with open's error if that fails. ctx bounds that first open and nothing
// after it.
//
// A connection is replaced after a call on it fails with a
// [TransportError] or with [ErrConnectionLost]: the two failures that
// say the connection, not the command, is at fault. The failing call
// still fails, with the error it had. It is the next call that opens a
// new connection, under that call's own context, so with [WithRetry] a
// retry is a reconnection. A command lost with its connection is not
// run again, here or by a retry.
//
// Callers that find the connection gone together share one attempt to
// replace it. If that attempt fails they all fail with its error, and the
// call after that tries again: a failed open is never remembered.
//
// A connection that has been replaced is closed once the commands and
// transfers still using it have ended, not before. A failure does not
// always mean the connection is dead — a server refusing one more session
// is a TransportError on a connection that is serving others — and
// closing it at once would end commands that were running perfectly well.
//
// OS and Capabilities answer for the connection most recently opened,
// including in the time between losing it and replacing it. They are
// properties of the target, which is the same one throughout.
//
// When target is not empty, every error the environment and its
// processes return is wrapped in a [TargetError] naming it.
//
// Close closes the connection and any replaced one still in use, ending
// the commands running on them, and is final: nothing reconnects a
// closed environment.
func Reconnecting(ctx context.Context, target string, open OpenFunc) (Environment, error) {
	r := &reconnecting{target: target, open: open, retired: make(map[*connection]struct{})}

	conn, err := r.acquire(ctx)
	if err != nil {
		return nil, r.name(err)
	}

	r.release(conn, nil)

	return r, nil
}

// reconnecting is the Environment [Reconnecting] returns.
type reconnecting struct {
	target string
	open   OpenFunc

	mu sync.Mutex

	// current is the connection new work goes to, or nil when there is
	// none and the next call has to open one.
	current *connection

	// opening is the attempt to open a connection now in progress, if
	// there is one. Callers that need a connection while it runs wait
	// for it rather than start another.
	opening *opening

	// retired holds connections that have been replaced and are still in
	// use. Each is closed when its last use ends, or by Close.
	retired map[*connection]struct{}

	// closed is set when Close begins, and closeDone closes when it
	// has finished.
	closed    bool
	closeDone chan struct{}

	os   TargetOS
	caps Capabilities
}

// connection is one Environment opened for the target, and how many
// commands and transfers are using it.
type connection struct {
	env     Environment
	uses    int
	retired bool
}

// opening is one attempt to open a connection, shared by every caller
// that needed one while it ran.
type opening struct {
	// done closes when the attempt has ended, after err and abandoned
	// are set.
	done chan struct{}
	err  error

	// abandoned says the attempt failed because the caller making it
	// gave up. That is not a verdict on the target, so the callers
	// waiting on it try for themselves.
	abandoned bool
}

var errReconnectingClosed = fmt.Errorf("invoke: the environment is closed: %w", ErrClosed)

func (r *reconnecting) Start(ctx context.Context, cmd Command, stdio IO) (Process, error) {
	conn, err := r.acquire(ctx)
	if err != nil {
		return nil, r.name(err)
	}

	proc, err := conn.env.Start(ctx, cmd, stdio)
	if err != nil {
		r.release(conn, unlessDone(ctx, err))

		return nil, r.name(err)
	}

	// The command keeps its use of the connection until it has ended.
	return &reconnectingProcess{proc: proc, env: r, conn: conn, ctx: ctx}, nil
}

func (r *reconnecting) LookPath(ctx context.Context, name string) (string, error) {
	var path string

	err := r.use(ctx, func(env Environment) error {
		var err error

		path, err = env.LookPath(ctx, name)

		return err
	})

	return path, err
}

func (r *reconnecting) Upload(ctx context.Context, localPath, remotePath string, opts ...TransferOption) error {
	return r.use(ctx, func(env Environment) error {
		return env.Upload(ctx, localPath, remotePath, opts...)
	})
}

func (r *reconnecting) Download(ctx context.Context, remotePath, localPath string, opts ...TransferOption) error {
	return r.use(ctx, func(env Environment) error {
		return env.Download(ctx, remotePath, localPath, opts...)
	})
}

func (r *reconnecting) OS() TargetOS {
	r.mu.Lock()
	defer r.mu.Unlock()

	return r.os
}

func (r *reconnecting) Capabilities() Capabilities {
	r.mu.Lock()
	defer r.mu.Unlock()

	return r.caps
}

// Close closes every connection and waits for what was running on them
// to end. A Close that finds another already under way waits for it too:
// no call returns while work the environment started is still going.
func (r *reconnecting) Close() error {
	r.mu.Lock()

	if r.closed {
		done := r.closeDone
		r.mu.Unlock()

		<-done

		return nil
	}

	r.closed = true
	r.closeDone = make(chan struct{})

	defer close(r.closeDone)

	envs := make([]Environment, 0, 1+len(r.retired))
	if r.current != nil {
		envs = append(envs, r.current.env)
	}

	for conn := range r.retired {
		envs = append(envs, conn.env)
	}

	r.current, r.retired = nil, nil

	r.mu.Unlock()

	errs := make([]error, 0, len(envs))
	for _, env := range envs {
		errs = append(errs, env.Close())
	}

	return r.name(errors.Join(errs...))
}

// acquire returns the current connection with a use taken on it, opening
// one first if there is none. The use is given back with release.
func (r *reconnecting) acquire(ctx context.Context) (*connection, error) {
	for {
		r.mu.Lock()

		if r.closed {
			r.mu.Unlock()

			return nil, errReconnectingClosed
		}

		if conn := r.current; conn != nil {
			conn.uses++
			r.mu.Unlock()

			return conn, nil
		}

		if attempt := r.opening; attempt != nil {
			r.mu.Unlock()

			select {
			case <-attempt.done:
			case <-ctx.Done():
				return nil, ctx.Err()
			}

			if attempt.err != nil && !attempt.abandoned {
				return nil, attempt.err
			}

			// It opened, or its caller gave up: look again.
			continue
		}

		attempt := &opening{done: make(chan struct{})}
		r.opening = attempt
		r.mu.Unlock()

		return r.connect(ctx, attempt)
	}
}

// connect opens a connection for attempt, which the caller has just
// registered as the one in progress, and makes it current.
func (r *reconnecting) connect(ctx context.Context, attempt *opening) (*connection, error) {
	env, err := r.open(ctx)

	r.mu.Lock()

	r.opening = nil

	switch {
	case err != nil:
		attempt.abandoned = ctx.Err() != nil
	case r.closed:
		// Closed while it was opening. Nobody will use the connection,
		// and Close has already returned, so it is closed here.
		err = errReconnectingClosed
	}

	if err != nil {
		attempt.err = err
		r.mu.Unlock()
		close(attempt.done)

		if env != nil {
			_ = env.Close()
		}

		return nil, err
	}

	conn := &connection{env: env, uses: 1}
	r.current = conn
	r.os, r.caps = env.OS(), env.Capabilities()

	r.mu.Unlock()
	close(attempt.done)

	return conn, nil
}

// release gives back a use of conn, and retires the connection if err
// says it cannot be trusted with another command. A retired connection
// is closed when its last use ends.
func (r *reconnecting) release(conn *connection, err error) {
	var finished Environment

	r.mu.Lock()

	conn.uses--

	// Once closed, Close owns every connection.
	if !r.closed {
		if suspect(err) && !conn.retired {
			conn.retired = true
			r.retired[conn] = struct{}{}

			if r.current == conn {
				r.current = nil
			}
		}

		if conn.retired && conn.uses == 0 {
			delete(r.retired, conn)

			finished = conn.env
		}
	}

	r.mu.Unlock()

	if finished != nil {
		_ = finished.Close()
	}
}

// suspect reports whether err says the connection it came from should
// not be given another command.
//
// A [TransportError] is taken at its word unless it carries a terminal
// outcome, by the same reading the retry classifier makes; a lost
// connection is terminal for the command and is the plainest case of
// all.
func suspect(err error) bool {
	return err != nil && (retryable(err) || errors.Is(err, ErrConnectionLost))
}

// name wraps err in a [TargetError] for the environment's target, unless
// there is no target to name or the error already names it.
func (r *reconnecting) name(err error) error {
	if err == nil || r.target == "" {
		return err
	}

	var named *TargetError
	if errors.As(err, &named) && named.Target == r.target {
		return err
	}

	return &TargetError{Target: r.target, Err: err}
}

// use runs op on a connection and gives the connection back. A failure
// the caller's own context caused says nothing about the connection, so
// it is not held against it.
func (r *reconnecting) use(ctx context.Context, op func(Environment) error) error {
	conn, err := r.acquire(ctx)
	if err != nil {
		return r.name(err)
	}

	err = op(conn.env)

	r.release(conn, unlessDone(ctx, err))

	return r.name(err)
}

// unlessDone returns err, or nil once ctx has ended.
func unlessDone(ctx context.Context, err error) error {
	if ctx.Err() == nil {
		return err
	}

	return nil
}

// reconnectingProcess is a command started through a reconnecting
// environment. It holds a use of the connection it runs on, and gives it
// back once, when its outcome is known or it is closed.
type reconnectingProcess struct {
	proc Process
	env  *reconnecting
	conn *connection
	ctx  context.Context //nolint:containedctx // The context that owns the process, kept to read why it ended.

	release sync.Once
}

func (p *reconnectingProcess) Wait() (Result, error) {
	res, err := p.proc.Wait()

	p.release.Do(func() { p.env.release(p.conn, unlessDone(p.ctx, err)) })

	return res, p.env.name(err)
}

func (p *reconnectingProcess) Signal(sig Signal) error {
	return p.env.name(p.proc.Signal(sig))
}

func (p *reconnectingProcess) Close() error {
	err := p.proc.Close()

	// A process that is closed says nothing about its connection.
	p.release.Do(func() { p.env.release(p.conn, nil) })

	return p.env.name(err)
}
