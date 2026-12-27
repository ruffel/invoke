# invoke

[![Go Reference](https://pkg.go.dev/badge/github.com/ruffel/invoke.svg)](https://pkg.go.dev/github.com/ruffel/invoke)
[![CI](https://github.com/ruffel/invoke/actions/workflows/ci.yml/badge.svg?branch=main)](https://github.com/ruffel/invoke/actions/workflows/ci.yml?query=branch%3Amain)

Run commands and transfer files on the local machine, remote SSH hosts, and
containers through one provider-agnostic Go interface.

## Features

- **One interface, four targets.** `local`, `ssh`, `docker`, and an
  in-memory `fake` all satisfy the same `Environment` contract; the
  constructor is the only line that changes.
- **Contract-verified behavior.** An executable suite enforces the
  semantics against every provider — cancellation really terminates,
  signals really deliver, every transferred file lands whole — including
  against a real OpenSSH server and a real container on every change. The
  suite tests itself: a contract that cannot be made to fail does not
  merge.
- **Retry-safe by construction.** The error taxonomy separates "ran and
  failed" from "could not run" from "the caller stopped it", and only
  transport failures are ever retried. A command that ran, or was cut off
  while it ran, is not run again.
- **A test double that cannot drift.** The fake passes the same contract
  suite as the real providers, so tests written against it cannot come to
  rely on behavior no real target has.

## Installation

```sh
go get github.com/ruffel/invoke
go get github.com/ruffel/invoke/docker   # only if you need containers
```

Docker is a separate module, so its SDK dependency tree stays out of the
graph of anyone who does not use it.

## Quick start

```go
package main

import (
	"context"
	"fmt"
	"log"

	"github.com/ruffel/invoke"
	"github.com/ruffel/invoke/local"
)

func main() {
	env, err := local.New()
	if err != nil {
		log.Fatal(err)
	}
	defer env.Close()

	out, err := invoke.Text(context.Background(), env, invoke.New("uname", "-s"))
	if err != nil {
		log.Fatal(err)
	}

	fmt.Println(out)
}
```

An `Environment` is a connection to a target; `invoke.Text` and
`invoke.Run` execute one command on it. An `Executor` wraps an
environment when several calls share policy — retries, sudo — so the
defaults are stated once and every call inherits them. A `Command` is a
plain value with no streams and no state, so the same one runs
repeatedly or against several targets; where output goes belongs to the
invocation, not the command. Transfers ride the same environment:
`env.Upload(ctx, "./dist", "/srv/app")` copies a file or a whole tree.

To run the same command elsewhere, construct a different target. A remote
host authenticates with a key file, keys already in memory
(`ssh.WithSigners`, for a key from a secrets manager, a certificate or a
hardware key), an agent (`ssh.WithAgent`, or `ssh.WithAgentSocket` for
one `SSH_AUTH_SOCK` does not name), a password, or several of them, and
verifies the host key against the file you name — there is no
trust-on-first-use. Credentials are offered in OpenSSH's order whatever
order the options are given in: the key file, then the in-memory keys,
then the agent's keys, then the password, sent only if no key was
accepted:

```go
env, err := ssh.New(ctx, "build-3.example.net",
	ssh.WithUser("deploy"),
	ssh.WithPrivateKey(home+"/.ssh/id_ed25519"),
	ssh.WithKnownHosts(home+"/.ssh/known_hosts"),
)
```

A host on a private network is reached through one that isn't, the way
`ssh -J` does it. The jump host is a connection in its own right, with its
own user, credentials, and host-key check — nothing is inherited in either
direction, and neither hop will connect without verifying the host it
reached:

```go
env, err := ssh.New(ctx, "10.0.17.11",
	ssh.WithUser("deploy"),
	ssh.WithPrivateKey(home+"/.ssh/id_ed25519"),
	ssh.WithKnownHosts(home+"/.ssh/known_hosts"),
	ssh.WithJumpHost("bastion.example.net",
		ssh.WithUser("jump"),
		ssh.WithPrivateKey(home+"/.ssh/id_bastion"),
		ssh.WithKnownHosts(home+"/.ssh/known_hosts"),
	),
)
```

Options are read as the hops are dialed, so a second `WithJumpHost` adds a
second hop beyond the first, as `-J a,b` does. Configuration comes from
these options alone: `ssh_config` is never read, so a `ProxyJump` recorded
there has no effect here.

A container is named by name or ID, and the daemon is found the way the
`docker` command finds it — `WithHost`, a named context, `DOCKER_HOST`,
then the current context:

```go
env, err := docker.New(ctx, "build-cache")
```

## Recipes

Every recipe below runs against any `Environment`: build `env` with
`local.New`, `ssh.New`, `docker.New` or `fake.New` and the rest is the
same.

### Set the working directory and environment

A `Command` is a plain struct; `invoke.New` and `invoke.Shell` only fill
in `Path` and `Args`.

```go
cmd := invoke.Command{
	Path: "make",
	Args: []string{"release"},
	Dir:  "/srv/app",
	Env:  []string{"GOFLAGS=-trimpath"},
}

out, err := invoke.Text(ctx, env, cmd)
```

`Env` is added over the target's own environment, and a `PATH` there is
the one a bare `Path` is looked up in. A `Dir` that does not exist fails
with `ErrInvalidWorkdir` before the command runs. A container without a
shell reports exit status 127 instead; see [Caveats](#caveats).

### Stream output as it arrives

```go
// line by line
_, err := invoke.NewExecutor(env).Lines(ctx, invoke.New("make", "test"), func(line string) {
	log.Print(line)
})

// or into writers of your own
_, err = invoke.Run(ctx, env, invoke.New("make", "test"),
	invoke.IO{Stdout: os.Stdout, Stderr: os.Stderr})
```

The command's output is not read while the `Lines` callback runs, so keep
it quick. A writer that fails is reported, and never hangs the command.

### Feed standard input

```go
_, err := invoke.Run(ctx, env, invoke.New("psql", "-v", "ON_ERROR_STOP=1", "app"),
	invoke.IO{Stdin: strings.NewReader(migration)})
```

A reader is used up by the attempt it is given to, so a command that may
be retried takes a fresh one each time:

```go
exec := invoke.NewExecutor(env, invoke.WithRetry(3, invoke.ExponentialBackoff(time.Second)))

_, err := exec.Run(ctx, cmd, invoke.IO{}, invoke.WithFreshIO(func(int) invoke.IO {
	return invoke.IO{Stdin: strings.NewReader(migration)}
}))
```

A command given a secret may quote it back, most often when it fails.
`invoke.WithRedact` replaces it with `[redacted]` in everything the
command writes: the output returned or streamed, your own writers, and
the standard-error tail an `ExitError` carries.

```go
_, err := invoke.Run(ctx, env, invoke.New("load-key"),
	invoke.IO{Stdin: strings.NewReader(key)}, invoke.WithRedact(key))
```

A secret split across two writes is still found, and one in the tail is
replaced before the tail is cut.

### Run as root, or as another user

```go
root := invoke.NewExecutor(env, invoke.WithSudo())
_, err := root.Run(ctx, invoke.New("systemctl", "restart", "app"), invoke.IO{})

postgres := invoke.NewExecutor(env, invoke.WithSudo(invoke.WithSudoUser("postgres")))
_, err = postgres.Run(ctx, invoke.New("psql", "-c", "VACUUM"), invoke.IO{})
```

sudo is run with `-n`, so it never waits at a password prompt: a password
it would have asked for is an `ExitError` carrying sudo's own message. Use
one `Executor` per identity; they can share an environment. sudo resets
the environment, so `Env` reaches the command only where the sudoers
policy keeps it, or with `invoke.WithSudoPreserveEnv()` where permitted.

### Stop a command

The context owns the process: cancel it, or let it time out, and the
command is stopped and the error matches the context's. The exception is
a container with no shell, or nowhere its user can write: nothing can
stop a command there, so it is abandoned and runs on until it ends; see
[Caveats](#caveats).

```go
ctx, cancel := context.WithTimeout(ctx, 5*time.Minute)
defer cancel()

_, err := invoke.Run(ctx, env, invoke.New("./migrate"), invoke.IO{})
if errors.Is(err, context.DeadlineExceeded) {
	// it ran out of time
}
```

`invoke.WithTimeout` is a limit on the command instead of the context, and
its error says so. It carries the limit, and is never what a canceled
context or a deadline of the context's own produces:

```go
_, err := invoke.Run(ctx, env, invoke.New("./migrate"), invoke.IO{},
	invoke.WithTimeout(5*time.Minute))

var timeout *invoke.TimeoutError

switch {
case errors.As(err, &timeout):
	// ./migrate: timed out after 5m0s
case errors.Is(err, context.Canceled):
	// the operator pressed Ctrl-C
}
```

Under `WithRetry` each attempt gets the whole limit, which a context
deadline cannot express, and an attempt that runs out of time is not
retried. Transfers are not limited by it.

To signal a command and let it shut down by itself, start it and keep the
handle:

```go
proc, err := env.Start(ctx, invoke.New("./server"), invoke.IO{Stdout: os.Stdout})
if err != nil {
	return err
}
defer proc.Close()

// later
if err := proc.Signal(invoke.SIGTERM); err != nil {
	return err // ErrNotSupported where the target cannot deliver it
}

res, err := proc.Wait()
```

A command that dies of the signal is an `ExitError` whose `Signal` names
it. `env.Capabilities().Signals` says up front whether a target can
signal at all.

### Copy files

```go
// a whole tree, with progress
err := env.Upload(ctx, "./dist", "/srv/app/releases/42",
	invoke.WithProgress(func(p invoke.TransferProgress) {
		log.Printf("%s: %d of %d bytes", p.Path, p.Current, p.Total)
	}))

// one file back
err = env.Download(ctx, "/var/log/app.log", "./app.log")
```

Name the destination itself: a path ending in `/` is refused rather than
guessed at. Each file lands whole or not at all. A tree merges into a
directory already there, which keeps its own mode; directories the
transfer creates get their source's. `Total` is
`invoke.UnknownTotal` when the size is not known in advance. `WithMode`,
`WithSymlinks`, `WithSkipSpecial` and `WithConcurrency` cover the rest.

### Check that a tool is there

```go
path, err := env.LookPath(ctx, "rsync")
if errors.Is(err, invoke.ErrNotFound) {
	// fall back, or tell the user what to install
}
```

### Keep a connection across a failure

A provider's `Environment` is one connection, and is not made again once
lost. `invoke.Reconnecting` wraps the call that opens one, and opens
another when a call fails in a way that blames the connection:

```go
env, err := invoke.Reconnecting(ctx, "build-3", func(ctx context.Context) (invoke.Environment, error) {
	return ssh.New(ctx, "build-3.example.net", ssh.WithUser("deploy") /* ... */)
})
if err != nil {
	return err // the first connection is opened here, under ctx
}
defer env.Close()

exec := invoke.NewExecutor(env, invoke.WithRetry(3, invoke.ExponentialBackoff(time.Second)))
```

The call that failed still fails; the next one reconnects, under its own
context, so with `WithRetry` a retry is a reconnection. Calls that find
the connection gone at the same moment share one attempt to replace it. A
command that was running when the connection went is not run again: its
error matches `invoke.ErrConnectionLost`, and whether it finished is not
known.

The name is put on every error the environment returns, the caller's own
cancellation included, so that among the failures of many hosts each says
where it happened. An error the `Executor` makes for itself does not carry
it: an option it rejects, a line too long for `Lines`, or redacted output
it could not deliver after the command succeeded.

```go
var on *invoke.TargetError
if errors.As(err, &on) {
	log.Printf("failed on %s: %v", on.Target, on.Err)
}
```

Runnable examples, for the core package and for each provider, are on
[pkg.go.dev](https://pkg.go.dev/github.com/ruffel/invoke#pkg-examples).

## Handling failure

Every failure answers one question first: did the command run? Branch on
the kind, never the message:

```go
_, err := invoke.Run(ctx, env, invoke.Shell("systemctl restart app"), invoke.IO{})

var exitErr *invoke.ExitError

switch {
case err == nil: // ran and exited zero
case errors.As(err, &exitErr): // ran and failed; the exit status is trustworthy
	// Stderr holds a tail of the command's own diagnostics, kept
	// whenever the caller did not claim the stream.
	log.Printf("restart failed with exit %d: %s", exitErr.Code, exitErr.Stderr)
case errors.Is(err, invoke.ErrNotFound): // could not start: no such executable
default: // everything else, including transport — the only family retries re-run
	log.Print(err)
}
```

An `ExitError`'s message leads with the executable: `git: process exited
with code 1`. For a script that is `sh`, which says nothing, so give the
command a `Name` and the error uses it instead. `Status()` is the message
without any name, for composing one of your own:

```go
cmd := invoke.Shell("systemctl is-active app || systemctl start app")
cmd.Name = "ensure app is running"

_, err := invoke.Run(ctx, env, cmd, invoke.IO{})
// ensure app is running: process exited with code 3

if errors.As(err, &exitErr) {
	log.Printf("could not start app (%s)", exitErr.Status())
	// could not start app (process exited with code 3)
}
```

`invoke.WithRetry(3, invoke.ExponentialBackoff(time.Second))` re-runs
transport failures and nothing else; the reasoning is under
[Caveats](#caveats).

## Providers

| Provider | Package | Verified against |
|----------|---------|------------------|
| Local | `local` | the host, in the unit lane |
| Fake (for testing) | `fake` | the same suite as the real providers |
| SSH | `ssh` | an in-process server, and a real OpenSSH server, each reached directly and through a jump host |
| Docker | `docker` (submodule) | a real container |

### Capabilities

Targets differ in what they can do and say so through `Capabilities()`.
The rule is symmetric and the suite enforces both halves: a declared
capability must work, and an undeclared one must fail with
`ErrNotSupported` rather than being quietly ignored.

| Capability | local | ssh | docker | fake |
|-------------------|:-----:|:---:|:------:|:----:|
| `TTY`             | yes   | yes | yes    | no   |
| `Signals`         | yes   | yes² | yes¹   | yes  |
| `SymlinkPreserve` | yes   | yes | yes    | yes  |

¹ A container must have a shell, and a directory its user can write, for
a signal to reach the right process. Without both the capability is not
declared.

² SSH carries the signal and the server confirms it, so a refusal is
reported as `ErrNotSupported`; but a server that confirms a signal and
then discards it cannot be told from one that acted. The servers this is
tested against — a real OpenSSH server, and the in-process one — honor
it. For any other, run `invoketest` against it and the signal contracts
will answer.

A signal always reaches the process. Whether it reaches that process's
children depends on the target: local runs commands in their own process
group and signals the group, as a terminal does; ssh and docker address
the single process.

## Testing your own code

`fake` is a working target that keeps its filesystem in memory. It is not a
mock: it passes the same contract suite the real providers do, so a test
written against it cannot come to rely on behavior no real target has.

Its shell interprets a subset — sequencing with `;` and `&&`, quoting,
`$NAME` and `${NAME}`, `$(...)` substitution, redirection to `/dev/null`
and between the output streams, and its own `cd`, `exit` and `exec` — and
refuses what it cannot run, naming it, rather than running it wrongly. A
pipeline, a `||` list, a glob, a comment: each fails with `ErrNotSupported`
instead of quietly meaning something else, and the builtins answer
truthfully or refuse loudly. Script anything beyond the subset with
`Handle`, or run it against a real target. Fixtures go straight into its
filesystem with `WriteFile` and `Symlink`, and `FS` reads the result back
as an `io/fs.FS`.

```go
env := fake.New()
env.Handle("systemctl", func(_ context.Context, cmd invoke.Command, s *fake.Session) int {
    return 0
})

// arrange what your code will find on the target
_ = env.WriteFile("/etc/app/config.json", []byte(`{"ok":true}`), 0o644)

// ... exercise your code against env ...

for _, call := range env.Calls() {
    // assert on what your code asked to run
}

// read back what it left; io/fs paths are unrooted
written, err := fs.ReadFile(env.FS(), "etc/app/output.json")
```

Any `Environment` implementation outside this repository can be held to
the same contracts:

```go
func TestMyProvider(t *testing.T) {
    invoketest.Verify(t, func(t invoketest.T) invoke.Environment {
        return myprovider.New()
    })
}
```

## Caveats

Each of these comes from the target, or from how it is reached, and is
better known in advance than discovered.

**Retries only re-run transport failures.** A connection dying under a
running command is a transport failure by any ordinary reading, but the
command may already have taken effect and nothing on this side can tell.
Retrying would run an arbitrary command a second time, so it is terminal
and the error says so. File transfers are the exception, and only because
they are built to be: every file lands by rename, whole or not at all, so
repeating a transfer finishes what an interrupted one started and corrupts
nothing. A tree is not delivered as one unit, though. One that fails part
way leaves the files it had already delivered, so a caller that needs the
whole tree or none of it has to transfer it somewhere else and move it
into place itself.

A file that was being written when an SSH connection was lost leaves a
temporary file, named `.invoke-` and a random suffix, beside its
destination: the connection that would have removed it is the one that
went. The error names each one. Nothing removes them later, and a retry
that succeeds does not report them. A read-only directory that was open
for writing stays writable in the same way, and a later transfer keeps
the mode it finds.

**A retry does not reconnect by itself.** An SSH `Environment` is one
connection, made by `ssh.New` and never redialed. Once it is lost, every
later call on it fails, and so does every retry, of a transfer as much as
of a command. Make a new `Environment` to carry on, or have
`invoke.Reconnecting` make it. A transfer is safe to repeat on it; a
command that was starting or running when the connection went may already
have taken effect, and its error says so and matches
`invoke.ErrConnectionLost`. What a retry
can get past over SSH is a failure the connection survived, such as a
server refusing one more session. Docker's calls each reach the daemon for
themselves, so a retry there can outlast a daemon that went away and came
back. Connecting is not retried for either; `ssh.New` and `docker.New` run
before there is an `Executor` to do it.

**SSH environment variables need somewhere to go.** A server accepts only
the variables its `AcceptEnv` setting names, and the stock setting names
none. Refused variables travel in a file only the login user can read,
which the command line sources and deletes before the command runs, so
values never appear in a remote process table. The file goes in the first
of `$TMPDIR`, `/tmp`, `/var/tmp`, `/dev/shm`, `/run` or the login user's
home that the user can write and nobody else can replace a file in (owned
by root or the user, and sticky if others can write it); with none of them,
the command fails rather than run without its variables. `WithCommandLineEnv` puts
them on the command line instead, where every account on the host can read
them.

**Docker needs a shell in the container** for signal delivery, path
lookup and staging uploads, and signals need somewhere the container's
user can write too: `/tmp`, or failing that `/var/tmp`, `/dev/shm`, `/run`
or the user's home. Without one, those report `ErrNotSupported`
rather than misbehaving; commands still run and downloads still arrive.
`Start` cannot check a command before running it, so a missing
executable or working directory shows as exit status 127 rather than as
`ErrNotFound` or `ErrInvalidWorkdir`.
Nothing can stop a command without them either, so `Close` and
cancellation let it go rather than wait for it: `Wait` returns at once,
says the command was abandoned, and the command runs on in the container
until it ends.

**Docker needs Engine 19.03 or newer.** The provider talks to the daemon
through Docker's own client library, which goes no lower than API version
1.40 — the version 19.03 introduced. An older daemon is refused when the
environment is created.

**SSH uploads need OpenSSH's atomic rename.** Every file lands by rename
over its destination, and the standard SFTP rename refuses to replace a
file, so uploads use the `posix-rename@openssh.com` extension. OpenSSH's
SFTP server has it. One without it fails an upload with `ErrNotSupported`
naming the extension, rather than overwrite in a way that could leave no
file behind. Downloads rename on the local side and are unaffected.

**A command can outlive its own exit.** Something it left running may still
hold its output open, so `Wait` gives up after a grace period rather than
blocking forever. `local.WithTerminationGrace` sets how long that is; the
default is two seconds, which is short enough to lose the last output of a
command that flushes something substantial on the way out.

## Stability

The Go API follows semantic versioning. A change that would stop a
caller's code compiling needs a new major version, and with it a new
module path; none is planned. Minor releases add to the API, and can
raise a requirement a caller has to act on, such as the Go version or the
Docker Engine version; each of those is listed under breaking changes in
the [release notes](https://github.com/ruffel/invoke/releases). Behaviour
that contradicts the documentation or the contract suite is a bug, and
its fix ships in any release, even where a caller came to depend on it.
The two modules are released together, at one version.

The interfaces are closed for v1. `Environment`, `Process` and
`invoketest.T` will not gain a method in a v1 release, because a new
method stops every implementation outside this repository compiling: a
provider of your own, or a test double. Anything new arrives as a
function, an option, or a separate interface a provider may also satisfy
and callers check for. Changes to the interfaces themselves wait for v2.
New contracts can still be added to `invoketest` in a minor release, since
each one checks behaviour the documentation already promises; a provider
that starts failing one was already not doing what the interface says.

POSIX targets: Linux and macOS hosts, Linux containers.
Everything compiles on Windows, but execution semantics are out of scope
for now. Go 1.26 or newer.

## Contributing

```
just check              # format, lint, tidy, cross-build, race tests
just test-integration   # everything needing a container runtime
```

The integration lanes run the suite against a real OpenSSH server and a
real container, and compare the providers against each other. Conventions
for commits, pull requests, and behavioral changes are in
[CONTRIBUTING.md](CONTRIBUTING.md).

## License

MIT — see [LICENSE](LICENSE).
