// Package docker executes commands and transfers files inside a running
// container. It implements [invoke.Environment], verified against the
// invoketest contract suite.
//
// The daemon is found the way the docker command finds it: an endpoint
// passed to [WithHost], then a context named by [WithContext] or
// DOCKER_CONTEXT, then DOCKER_HOST, then the endpoint recorded by the
// current context — which is where installations that do not use the
// conventional socket, such as Colima and Rancher Desktop, put theirs.
//
// The daemon must serve Engine API version 1.40 or newer, which Docker
// 19.03 was the first to do. That is the oldest version Docker's client
// library speaks, and an older daemon is refused when the Environment is
// created — as is a DOCKER_API_VERSION naming an older version.
//
// Commands are delivered to the daemon as a real argument vector, so
// nothing is reinterpreted by a shell, and environment variables travel
// over the API rather than on a command line. Signal delivery needs a
// shell in the container, and a directory it can write, to record the
// in-container process id; a container without both reports the
// capability as unavailable rather than accepting signals and dropping
// them. Without them, Close and cancellation cannot stop a command either:
// they end its input and let it go, returning at once with an outcome that
// says it was abandoned, while the command runs on in the container until
// it ends. They do the same for a command whose process id was not
// recorded after all, rather than wait for it to end. Path lookup,
// uploads and the check Start makes before running a command need the
// shell too; downloads do not. Without that check, a missing executable
// or working directory is reported the way the daemon reports it, as exit
// status 127.
package docker

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"strings"

	cerrdefs "github.com/containerd/errdefs"
	"github.com/moby/moby/client"
	"github.com/moby/moby/client/pkg/versions"
	"github.com/ruffel/invoke"
	"github.com/ruffel/invoke/internal/lifetime"
)

// Environment is a connection to a running container.
type Environment struct {
	cfg    *Config
	client client.APIClient
	id     string
	os     invoke.TargetOS

	// hasShell records whether the container has a shell, and shell is
	// where it lives. Without one, Signal, LookPath and Upload fail with
	// invoke.ErrNotSupported, Start skips its pre-flight check, and Close
	// and cancellation abandon a command rather than end it. Download and
	// running a command need no shell.
	hasShell bool
	shell    string

	// scratch is a directory the container's user can write, where the
	// wrapper records each command's process id. Empty means there is
	// none, and then signals are not declared and commands cannot be
	// stopped, as without a shell.
	scratch string

	// workdir is the container's configured working directory, against
	// which a relative transfer path resolves, as a command's relative
	// paths do. Empty means none was configured, and then the daemon
	// starts commands in /, so that is the base.
	workdir string

	// life is what Close ends: the commands still running and the
	// transfers in flight.
	life *lifetime.Lifetime
}

var _ invoke.Environment = (*Environment)(nil)

// New connects to the daemon and returns an Environment for the named
// container, which must already be running.
//
// ctx bounds establishing the connection only — which is several round
// trips to the daemon, not one. It does not govern the Environment
// afterwards, which lives until Close.
func New(ctx context.Context, container string, opts ...Option) (*Environment, error) {
	cfg := &Config{Container: container}
	for _, opt := range opts {
		opt(cfg)
	}

	return NewFromConfig(ctx, cfg)
}

// NewFromConfig connects using a Config assembled directly. ctx bounds
// establishing the connection, as in [New].
func NewFromConfig(ctx context.Context, cfg *Config) (*Environment, error) {
	if strings.TrimSpace(cfg.Container) == "" {
		return nil, errors.New("docker: container is required")
	}

	host, err := resolveHost(cfg)
	if err != nil {
		return nil, err
	}

	opts := []client.Opt{client.FromEnv}
	if host != "" {
		opts = append(opts, client.WithHost(host))
	}

	cli, err := client.New(opts...)
	if err != nil {
		return nil, &invoke.TransportError{Op: "connect", Err: err}
	}

	if err := checkAPIVersion(cli); err != nil {
		_ = cli.Close()

		return nil, err
	}

	env := &Environment{
		cfg:    cfg,
		client: cli,
		life:   lifetime.New(),
	}

	if err := env.inspectContainer(ctx); err != nil {
		_ = cli.Close()

		return nil, err
	}

	env.os = env.detectOS(ctx)
	env.shell, env.hasShell = env.detectShell(ctx)

	if env.hasShell {
		env.scratch = env.detectScratch(ctx)
	}

	return env, nil
}

// OS reports the container's operating system, detected once at connect
// time.
func (e *Environment) OS() invoke.TargetOS {
	return e.os
}

// Capabilities reports the container's optional features.
//
// Signal delivery requires a shell, and a directory it can write, to
// record the in-container process id; without both the capability is not
// declared, so signal requests fail rather than being silently dropped.
//
// Terminal allocation is available: the daemon's exec API takes a
// terminal flag and an initial size.
func (e *Environment) Capabilities() invoke.Capabilities {
	return invoke.Capabilities{
		TTY:             true,
		Signals:         e.canSignal(),
		SymlinkPreserve: true,
	}
}

// LookPath resolves name inside the container.
func (e *Environment) LookPath(ctx context.Context, name string) (string, error) {
	if !e.hasShell {
		if err := e.life.Err(); err != nil {
			return "", fmt.Errorf("docker: lookpath: %w", err)
		}

		return "", fmt.Errorf("docker: lookpath %q: container has no shell: %w", name, invoke.ErrNotSupported)
	}

	var path string

	// Run for the life of the Environment, so Close stops a lookup it
	// lands in the middle of and waits for it, rather than returning
	// while the lookup goes on reaching the daemon.
	err := e.life.Run(ctx, func(ctx context.Context) error {
		out, code, err := e.runRaw(ctx, []string{"sh", "-c", lookPathScript(), "sh", name})
		if err != nil {
			return fmt.Errorf("docker: lookpath %q: %w", name, err)
		}

		if code != 0 {
			return fmt.Errorf("docker: lookpath %q: %w", name, invoke.ErrNotFound)
		}

		path = strings.TrimSpace(out)

		return nil
	})
	if errors.Is(err, invoke.ErrClosed) {
		return "", fmt.Errorf("docker: lookpath: %w", err)
	}

	return path, err
}

// Close marks the environment closed, stops transfers in flight and
// waits for them, then terminates commands still running and waits for
// each outcome to settle. It is idempotent.
//
// A command that cannot be terminated — in a container without a shell
// or a writable directory, or whose process id was not recorded — is let
// go instead: its Wait returns at once saying it was abandoned, and it
// runs on in the container until it ends.
//
// The daemon client closes only its idle connections, so a call Close
// does not own and that is already under way, such as a LookPath, runs
// to its end; one begun afterwards fails with invoke.ErrClosed.
//
// A Close racing another returns only once the first has finished, client
// included.
func (e *Environment) Close() error {
	return e.life.CloseWith(e.client.Close)
}

// inspectContainer verifies the target exists and is running, so a
// mistyped name fails at construction rather than on first use.
func (e *Environment) inspectContainer(ctx context.Context) error {
	probeCtx, cancel := context.WithTimeout(ctx, e.cfg.timeout())
	defer cancel()

	info, err := e.client.ContainerInspect(probeCtx, e.cfg.Container, client.ContainerInspectOptions{})
	if err != nil {
		if cerrdefs.IsNotFound(err) {
			return fmt.Errorf("docker: container %q: %w", e.cfg.Container, invoke.ErrNotFound)
		}

		return &invoke.TransportError{Op: "inspect", Err: err}
	}

	if info.Container.State == nil || !info.Container.State.Running {
		return fmt.Errorf("docker: container %q is not running", e.cfg.Container)
	}

	e.id = info.Container.ID

	// The working directory is fixed when the container is created, so
	// one look serves every transfer.
	if info.Container.Config != nil {
		e.workdir = info.Container.Config.WorkingDir
	}

	return nil
}

// checkAPIVersion refuses an API version below the oldest this provider
// supports.
//
// Only DOCKER_API_VERSION can set one. The client uses a version set that
// way as given — it neither negotiates it nor checks it against its own
// floor — so a version below the floor would carry the provider to a
// daemon it does not support, and the mismatch would surface part-way
// through a command rather than here. Without the variable the client
// starts from its newest version and negotiates down no further than the
// floor, which this never refuses.
func checkAPIVersion(cli *client.Client) error {
	version := cli.ClientVersion()
	if !versions.LessThan(version, client.MinAPIVersion) {
		return nil
	}

	return fmt.Errorf("docker: API version %s, set by %s, is older than the oldest this provider supports (%s): %w",
		version, client.EnvOverrideAPIVersion, client.MinAPIVersion, invoke.ErrNotSupported)
}

// detectOS classifies the container's operating system by asking it,
// rather than trusting the daemon's platform label, so the answer matches
// what commands actually run against.
//
// A container that cannot answer, such as an image without uname, and an
// answer it does not recognize are both taken as Linux: the provider
// supports Linux containers, as the README's stability section says.
// The ssh provider, whose hosts vary, reports invoke.OSUnknown instead.
func (e *Environment) detectOS(ctx context.Context) invoke.TargetOS {
	probeCtx, cancel := context.WithTimeout(ctx, e.cfg.timeout())
	defer cancel()

	out, code, err := e.runRaw(probeCtx, []string{"uname", "-s"})
	if err != nil || code != 0 {
		return invoke.OSLinux
	}

	switch strings.TrimSpace(out) {
	case "Darwin":
		return invoke.OSDarwin
	case "Linux":
		return invoke.OSLinux
	default:
		return invoke.OSLinux
	}
}

// detectShell reports where the container's shell is, and whether it has
// one; the hasShell field lists what depends on it.
//
// The path is found under the container's own PATH, once, because the
// wrapper every command runs under is started with the caller's
// environment, and so with the caller's PATH. A PATH naming only the
// caller's own tools has no sh on it, and the wrapper could not start.
// A shell that ran but cannot be found on its own PATH is still a shell,
// and is named as it was found.
func (e *Environment) detectShell(ctx context.Context) (string, bool) {
	probeCtx, cancel := context.WithTimeout(ctx, e.cfg.timeout())
	defer cancel()

	out, code, err := e.runRaw(probeCtx, []string{"sh", "-c", shellProbeScript(), "sh", "sh"})
	if err != nil || code != 0 {
		return "", false
	}

	if found := strings.TrimSpace(out); found != "" {
		return found, true
	}

	return "sh", true
}

// detectScratch finds a directory the container's user can write, for the
// wrapper's process-id files, or returns "" when there is none.
func (e *Environment) detectScratch(ctx context.Context) string {
	probeCtx, cancel := context.WithTimeout(ctx, e.cfg.timeout())
	defer cancel()

	out, code, err := e.runRaw(probeCtx, []string{"sh", "-c", scratchProbeScript, "sh", rand.Text()})
	if err != nil || code != 0 {
		return ""
	}

	return strings.TrimSpace(out)
}

// canSignal reports whether a command can be signalled: the wrapper needs
// a shell to record its process id, and somewhere to write it.
func (e *Environment) canSignal() bool {
	return e.hasShell && e.scratch != ""
}

// noSignalReason says why a command cannot be signalled here.
func (e *Environment) noSignalReason() string {
	if !e.hasShell {
		return "the container has no shell"
	}

	return "the container has no directory its user can write, to record the command's process id"
}
