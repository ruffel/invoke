// Package invoke runs commands and transfers files on execution targets —
// the local machine, remote hosts over SSH, and containers — through one
// provider-agnostic interface.
//
// The Docker provider lives in a separate module,
// github.com/ruffel/invoke/docker, so its dependency tree stays out of the
// graph of anyone who does not use it.
//
// # Getting started
//
// An [Environment] is a target; constructing it is the only line that
// changes between local, ssh and docker. The package-level [Text] and
// [Run] execute one command on it. An [Executor] wraps an environment
// when several calls share policy — retry, sudo — so the defaults are
// stated once.
//
//	env, err := local.New()          // or ssh.New(ctx, host, ...), docker.New(ctx, container, ...)
//	if err != nil {
//	    return err
//	}
//	defer env.Close()
//
//	out, err := invoke.Text(ctx, env, invoke.New("uname", "-s"))
//
// [Command] is a plain value describing what to run. It carries no
// streams and no state, so one can be run repeatedly, or against several
// targets, without being rebuilt. Where the output goes is a property of
// the invocation rather than the command, and lives in [IO].
//
// # Knowing what happened
//
// Every failure answers one question first: did the command run?
//
//   - [ExitError] — it ran and failed. The exit status is trustworthy.
//   - [TransportError] — the connection to the target failed before the
//     command started.
//   - [ErrNotFound], [ErrInvalidWorkdir] — it could not be started.
//   - [ErrConnectionLost] — the connection failed under it, and whether
//     it finished is not known.
//   - [ErrClosed] — the process or environment was closed.
//   - The context's own error, matching ctx.Err() — the caller canceled
//     it.
//   - [TimeoutError] — it outlasted the limit [WithTimeout] set, and was
//     stopped.
//   - [ErrNotSupported] — the target cannot do what was asked.
//
// Anything a provider cannot classify stays an ordinary error, and
// ordinary errors are never retried. Retrying is something a provider has
// to earn by naming a failure as transient. A connection lost while the
// command was running is named, as [ErrConnectionLost], and is not
// retried either, for the reason given below.
//
// # Retries
//
// [WithRetry] re-runs only [TransportError], because it is the only
// family that says the command did not run.
//
// That distinction is sharper than it first looks. A connection dying
// under a running command is a transport failure by any ordinary reading,
// but the command may already have taken effect and nothing on this side
// can tell whether it did. Retrying would run an arbitrary command a
// second time, so such a failure is terminal and the error says so.
//
// A retry runs on the same [Environment], and a provider's Environment
// does not reconnect. An ssh Environment is a single connection, so once
// that is lost no retry on it can succeed. [Reconnecting] is the
// Environment that does: it opens a new connection for the call after
// one that failed, so a retry through it gets one.
//
// File transfers are the exception, and only because they are built to
// be: every file lands by rename, whole or not at all, so repeating a
// transfer is safe. A tree is not one unit: one that fails part way
// leaves the files it had already delivered.
//
// # Many targets
//
// A tool that works on many hosts keeps their connections, and has two
// things to get right that a single command does not. A connection that
// fails has to be replaced, which only [TransportError] and
// [ErrConnectionLost] can tell it; and a failure has to say which host it
// was on. [Reconnecting] does both for one target, naming it in a
// [TargetError] around every error. Keeping one per host, by name, is
// left to the caller.
//
// # Optional features
//
// Targets differ in what they can do, and say so through [Capabilities].
// The rule is symmetric, and the contract suite enforces both halves: a
// declared capability must work, and an undeclared one must fail with
// [ErrNotSupported] rather than being quietly ignored.
//
//   - TTY — allocated by every target that runs real processes.
//   - Signals — delivered by every target, though a container must have a
//     shell, and a directory it can write, for one to reach the right
//     process; without them the capability is not declared. The docker package documents why, and
//     the ssh package documents the one thing its protocol will not
//     confirm. A signal always reaches the process it names; whether it
//     also reaches that process's children is a property of the target,
//     described on [Process.Signal].
//   - SymlinkPreserve — honored by every target.
//
// # Testing
//
// The fake package is a working target that keeps its filesystem in
// memory. It is not a mock: it passes the same contract suite the real
// providers do, so a test written against it cannot come to rely on
// behavior no real target has.
//
// The invoketest package is that suite. Any Environment implementation,
// in this module or outside it, can be run against it.
package invoke
