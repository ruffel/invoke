package fake_test

import (
	"bytes"
	"context"
	"errors"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"testing/fstest"
	"time"

	"github.com/ruffel/invoke"
	"github.com/ruffel/invoke/fake"
	"github.com/ruffel/invoke/invoketest"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestFakePassesContractSuite is the fake's flagship property: it passes
// the same behavioral contracts real providers pass, so consumer tests
// built on it inherit contract-accurate machinery.
func TestFakePassesContractSuite(t *testing.T) {
	t.Parallel()

	invoketest.Verify(t, func(_ invoketest.T) invoke.Environment {
		return fake.New()
	})
}

func TestHandlersOverrideBuiltinsAndRecordCalls(t *testing.T) {
	t.Parallel()

	env := fake.New()

	t.Cleanup(func() { _ = env.Close() })

	env.Handle("deploy", func(_ context.Context, cmd invoke.Command, s *fake.Session) int {
		input, _ := io.ReadAll(s.Stdin)

		_, _ = io.WriteString(s.Stdout, "deployed "+cmd.Args[0]+" with "+string(input))
		_, _ = io.WriteString(s.Stderr, "warning: simulated\n")

		return 0
	})

	var stdout, stderr bytes.Buffer

	proc, err := env.Start(t.Context(), invoke.New("deploy", "api", "--fast"), invoke.IO{
		Stdin:  strings.NewReader("config"),
		Stdout: &stdout,
		Stderr: &stderr,
	})
	require.NoError(t, err)

	res, err := proc.Wait()
	require.NoError(t, err, "want success")
	require.Equal(t, 0, res.ExitCode, "want success")

	assert.Equal(t, "deployed api with config", stdout.String(), "stdout")
	assert.Equal(t, "warning: simulated\n", stderr.String(), "stderr")

	calls := env.Calls()
	require.Len(t, calls, 1, "want the deploy invocation recorded")
	assert.Equal(t, "deploy", calls[0].Path, "want the deploy invocation recorded")
	assert.Equal(t, "--fast", calls[0].Args[1], "want the deploy invocation recorded")
}

// TestNamesResolveConsistently pins one rule across Start, LookPath and
// the shell: a name the fake answers for is answerable everywhere it
// can be written. A handler callable by Start but unknown to a script,
// or a LookPath answer Start then refuses, is the fake disagreeing with
// itself — and both patterns work on every real target.
func TestNamesResolveConsistently(t *testing.T) {
	t.Parallel()

	newEnv := func(t *testing.T) *fake.Environment {
		t.Helper()

		env := fake.New()

		t.Cleanup(func() { _ = env.Close() })

		env.Handle("deploy", func(_ context.Context, _ invoke.Command, s *fake.Session) int {
			_, _ = io.WriteString(s.Stdout, "deployed\n")

			return 0
		})

		return env
	}

	runScript := func(t *testing.T, env *fake.Environment, script string) (invoke.Result, string, error) {
		t.Helper()

		var stdout bytes.Buffer

		proc, err := env.Start(t.Context(), invoke.Shell(script), invoke.IO{Stdout: &stdout})
		require.NoError(t, err, "the script must start")

		res, waitErr := proc.Wait()

		return res, stdout.String(), waitErr
	}

	t.Run("scripts reach registered handlers", func(t *testing.T) {
		t.Parallel()

		env := newEnv(t)

		_, stdout, err := runScript(t, env, "deploy && echo done")
		require.NoError(t, err)

		assert.Equal(t, "deployed\ndone\n", stdout)
	})

	t.Run("substitutions reach registered handlers", func(t *testing.T) {
		t.Parallel()

		env := newEnv(t)

		_, stdout, err := runScript(t, env, `echo "$(deploy)"`)
		require.NoError(t, err)

		assert.Equal(t, "deployed\n", stdout)
	})

	t.Run("a failing handler fails the script", func(t *testing.T) {
		t.Parallel()

		env := newEnv(t)
		env.Handle("deploy", func(_ context.Context, _ invoke.Command, _ *fake.Session) int {
			return 3
		})

		res, stdout, err := runScript(t, env, "deploy && echo done")

		var exitErr *invoke.ExitError

		require.ErrorAs(t, err, &exitErr, "the handler's failure is the script's failure")
		assert.Equal(t, 3, res.ExitCode)
		assert.Empty(t, stdout, "&& must not run its right side")
	})

	t.Run("handlers override builtins in scripts", func(t *testing.T) {
		t.Parallel()

		env := newEnv(t)
		env.Handle("echo", func(_ context.Context, _ invoke.Command, s *fake.Session) int {
			_, _ = io.WriteString(s.Stdout, "handled\n")

			return 0
		})

		_, stdout, err := runScript(t, env, "echo native")
		require.NoError(t, err)

		assert.Equal(t, "handled\n", stdout, "Handle overrides a builtin in scripts as it does at Start")
	})

	t.Run("LookPath answers are startable", func(t *testing.T) {
		t.Parallel()

		env := newEnv(t)

		for _, name := range []string{"echo", "deploy"} {
			resolved, err := env.LookPath(t.Context(), name)
			require.NoError(t, err, "LookPath(%q)", name)

			var stdout bytes.Buffer

			proc, err := env.Start(t.Context(), invoke.New(resolved), invoke.IO{Stdout: &stdout})
			require.NoErrorf(t, err, "Start must accept LookPath's own answer %q", resolved)

			_, err = proc.Wait()
			require.NoError(t, err)
		}
	})

	t.Run("the conventional path runs in scripts", func(t *testing.T) {
		t.Parallel()

		env := newEnv(t)

		_, stdout, err := runScript(t, env, "/usr/bin/echo hi")
		require.NoError(t, err)

		assert.Equal(t, "hi\n", stdout)
	})

	t.Run("unknown names still fail everywhere", func(t *testing.T) {
		t.Parallel()

		env := newEnv(t)

		_, err := env.LookPath(t.Context(), "nope")
		assert.ErrorIs(t, err, invoke.ErrNotFound)

		_, err = env.Start(t.Context(), invoke.New("/usr/bin/nope"), invoke.IO{})
		assert.ErrorIs(t, err, invoke.ErrNotFound)

		res, _, waitErr := runScript(t, env, "nope")
		require.Error(t, waitErr)
		assert.Equal(t, 127, res.ExitCode, "a script's unknown command stays the shell's 127")
	})
}

func TestHandlerNonZeroExitIsExitError(t *testing.T) {
	t.Parallel()

	env := fake.New()

	t.Cleanup(func() { _ = env.Close() })

	env.Handle("flaky", func(_ context.Context, _ invoke.Command, _ *fake.Session) int {
		return 3
	})

	proc, err := env.Start(t.Context(), invoke.New("flaky"), invoke.IO{})
	require.NoError(t, err)

	res, waitErr := proc.Wait()

	var exitErr *invoke.ExitError

	require.ErrorAs(t, waitErr, &exitErr, "want ExitError code 3")
	assert.Equal(t, 3, exitErr.Code, "want ExitError code 3")
	assert.Equal(t, 3, res.ExitCode, "want ExitError code 3")
}

func TestHandlerHonoringCancellationClassifiesAsCancel(t *testing.T) {
	t.Parallel()

	env := fake.New()

	t.Cleanup(func() { _ = env.Close() })

	env.Handle("server", func(ctx context.Context, _ invoke.Command, _ *fake.Session) int {
		<-ctx.Done()

		return -1
	})

	ctx, cancel := context.WithCancel(t.Context())

	proc, err := env.Start(ctx, invoke.New("server"), invoke.IO{})
	require.NoError(t, err)

	cancel()

	_, waitErr := proc.Wait()
	assert.ErrorIs(t, waitErr, context.Canceled)
}

// releasableReader blocks every Read until released, then serves its
// payload once and EOF thereafter, closing drained. It stands in for
// the caller-supplied Stdin the fake cannot interrupt: an io.Pipe
// nobody writes to, a network stream gone quiet.
type releasableReader struct {
	started     chan struct{}
	release     chan struct{}
	drained     chan struct{}
	payload     []byte
	startOnce   sync.Once
	releaseOnce sync.Once
	drainOnce   sync.Once
	served      bool
}

func newReleasableReader(payload string) *releasableReader {
	return &releasableReader{
		started: make(chan struct{}),
		release: make(chan struct{}),
		drained: make(chan struct{}),
		payload: []byte(payload),
	}
}

func (r *releasableReader) Read(p []byte) (int, error) {
	r.startOnce.Do(func() { close(r.started) })

	<-r.release

	if r.served || len(r.payload) == 0 {
		return 0, io.EOF
	}

	r.served = true
	n := copy(p, r.payload)
	r.drainOnce.Do(func() { close(r.drained) })

	return n, nil
}

func (r *releasableReader) releaseNow() {
	r.releaseOnce.Do(func() { close(r.release) })
}

// TestBlockedStdinCannotHangTheLifecycle pins the fake's version of a
// guarantee the local provider engineered deliberately: a
// caller-supplied Stdin whose Read never returns must not hang Wait,
// Signal, or Close. Nothing in Go can interrupt such a read, so the
// process is abandoned after a bounded grace — the caller released
// with the right classification, and the wedged goroutine's writers
// silenced so nothing lands in buffers whose owner has moved on.
func TestBlockedStdinCannotHangTheLifecycle(t *testing.T) {
	t.Parallel()

	const bound = 8 * time.Second

	start := func(t *testing.T, ctx context.Context) (*fake.Environment, invoke.Process, *releasableReader, *bytes.Buffer) {
		t.Helper()

		env := fake.New()

		t.Cleanup(func() { _ = env.Close() })

		reader := newReleasableReader("late\n")

		t.Cleanup(reader.releaseNow)

		var stdout bytes.Buffer

		proc, err := env.Start(ctx, invoke.New("cat"), invoke.IO{Stdin: reader, Stdout: &stdout})
		require.NoError(t, err)

		<-reader.started // the body is now inside the caller's Read

		return env, proc, reader, &stdout
	}

	awaitWait := func(t *testing.T, proc invoke.Process) error {
		t.Helper()

		results := make(chan error, 1)

		go func() {
			_, err := proc.Wait()
			results <- err
		}()

		select {
		case err := <-results:
			return err
		case <-time.After(bound):
			t.Fatal("Wait did not return: a process wedged in a stdin read has hung the lifecycle")

			return nil
		}
	}

	t.Run("cancellation unblocks Wait", func(t *testing.T) {
		t.Parallel()

		ctx, cancel := context.WithCancel(t.Context())

		_, proc, _, _ := start(t, ctx)

		cancel()

		err := awaitWait(t, proc)
		assert.ErrorIs(t, err, context.Canceled, "the interruption must be attributed to the caller's cancel")
	})

	t.Run("Close unblocks Wait", func(t *testing.T) {
		t.Parallel()

		_, proc, _, _ := start(t, t.Context())

		closed := make(chan struct{})

		go func() {
			_ = proc.Close()

			close(closed)
		}()

		select {
		case <-closed:
		case <-time.After(bound):
			t.Fatal("Close did not return")
		}

		err := awaitWait(t, proc)
		assert.ErrorIs(t, err, invoke.ErrClosed, "a process killed by Close reports ErrClosed")
	})

	t.Run("a signal unblocks Wait", func(t *testing.T) {
		t.Parallel()

		_, proc, _, _ := start(t, t.Context())

		require.NoError(t, proc.Signal(invoke.SIGKILL), "the fake declares Signals")

		err := awaitWait(t, proc)

		var exitErr *invoke.ExitError

		require.ErrorAs(t, err, &exitErr, "a delivered kill is a signal death")
		assert.Equal(t, invoke.SIGKILL, exitErr.Signal)
	})

	t.Run("environment Close returns with a wedged process", func(t *testing.T) {
		t.Parallel()

		env, _, _, _ := start(t, t.Context())

		closed := make(chan struct{})

		go func() {
			_ = env.Close()

			close(closed)
		}()

		select {
		case <-closed:
		case <-time.After(bound):
			t.Fatal("Environment.Close did not return while a process was wedged in a stdin read")
		}
	})

	t.Run("an abandoned body cannot write into the caller's buffers", func(t *testing.T) {
		t.Parallel()

		ctx, cancel := context.WithCancel(t.Context())

		_, proc, reader, stdout := start(t, ctx)

		cancel()

		err := awaitWait(t, proc)
		require.ErrorIs(t, err, context.Canceled)

		// Wake the wedged goroutine after the fact: its Read now yields
		// data, it will try to write, and the write must go nowhere.
		// The guard was silenced before Wait returned, so even a write
		// racing this assertion is a discarded one.
		reader.releaseNow()

		select {
		case <-reader.drained:
		case <-time.After(bound):
			t.Fatal("the abandoned body never woke from its reader")
		}

		assert.Empty(t, stdout.String(),
			"output delivered after Wait returned would race the caller's own reads")
	})
}

func TestWithEnvSeedsBaseEnvironment(t *testing.T) {
	t.Parallel()

	env := fake.New(fake.WithEnv("REGION=eu-west-1"))

	t.Cleanup(func() { _ = env.Close() })

	var stdout bytes.Buffer

	proc, err := env.Start(t.Context(), invoke.Shell(`printf '%s' "$REGION"`), invoke.IO{Stdout: &stdout})
	require.NoError(t, err)

	_, err = proc.Wait()
	require.NoError(t, err)

	assert.Equal(t, "eu-west-1", stdout.String(), "$REGION")
}

func TestFSViewExposesTargetState(t *testing.T) {
	t.Parallel()

	env := fake.New()

	t.Cleanup(func() { _ = env.Close() })

	srcDir := t.TempDir()

	require.NoError(t,
		os.WriteFile(filepath.Join(srcDir, "config.json"), []byte(`{"ok":true}`), 0o644), "fixture")
	require.NoError(t, os.Symlink("config.json", filepath.Join(srcDir, "current.json")), "symlink")
	require.NoError(t, env.Upload(t.Context(), srcDir, "/etc/app"))

	view := env.FS()

	// The adapter must satisfy the stdlib's own conformance test.
	require.NoError(t, fstest.TestFS(view, "etc/app/config.json", "etc/app/current.json"))

	content, err := fs.ReadFile(view, "etc/app/config.json")
	assert.NoError(t, err, "reading through the FS view")
	assert.JSONEq(t, `{"ok":true}`, string(content), "the FS view must expose the target's file content")

	linkFS, ok := view.(fs.ReadLinkFS)
	require.True(t, ok, "FS view does not implement fs.ReadLinkFS")

	target, err := linkFS.ReadLink("etc/app/current.json")
	assert.NoError(t, err, "reading a link through the FS view")
	assert.Equal(t, "config.json", target, "the FS view must expose the link's target")
}

// TestFSViewFollowsALinkedParent checks the FS view reaches through a
// symbolic link to a directory, as the host's filesystem and the fake's
// own transfers do: /srv/current pointing at a release is the ordinary
// way to name one, and an assertion on srv/current/app must find it.
func TestFSViewFollowsALinkedParent(t *testing.T) {
	t.Parallel()

	env := fake.New()

	t.Cleanup(func() { _ = env.Close() })

	release := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(release, "app"), []byte("app"), 0o644))
	require.NoError(t, os.Mkdir(filepath.Join(release, "sub"), 0o750))
	require.NoError(t, os.WriteFile(filepath.Join(release, "sub", "deep"), []byte("deep"), 0o644))
	require.NoError(t, os.Symlink("app", filepath.Join(release, "app-link")))
	require.NoError(t, env.Upload(t.Context(), release, "/srv/release-1"))

	links := t.TempDir()
	require.NoError(t, os.Symlink("/srv/release-1", filepath.Join(links, "current")))
	require.NoError(t, env.Upload(t.Context(), links, "/srv/names"))

	view := env.FS()

	got, err := fs.ReadFile(view, "srv/names/current/app")
	require.NoError(t, err, "reading a file under a linked directory")
	assert.Equal(t, "app", string(got))

	entries, err := fs.ReadDir(view, "srv/names/current/sub")
	require.NoError(t, err, "listing a directory under a linked directory")
	require.Len(t, entries, 1)
	assert.Equal(t, "deep", entries[0].Name())

	linkFS, ok := view.(fs.ReadLinkFS)
	require.True(t, ok)

	info, err := linkFS.Lstat("srv/names/current/app-link")
	require.NoError(t, err, "Lstat under a linked directory")
	assert.Equal(t, fs.ModeSymlink, info.Mode().Type(), "Lstat leaves the final link unfollowed")

	target, err := linkFS.ReadLink("srv/names/current/app-link")
	require.NoError(t, err, "ReadLink under a linked directory")
	assert.Equal(t, "app", target)

	// The view still passes the stdlib's conformance test. Only paths a walk
	// reaches are listed: fs.WalkDir does not descend through a link.
	require.NoError(t, fstest.TestFS(view, "srv/release-1/app", "srv/release-1/sub/deep"))
}

// TestWriteFileSeedsTheTarget checks a seeded file is the target's file to
// everything that reads it, the FS view, the transfer engine and the
// builtins, with the mode it was given, and that seeding records no call.
func TestWriteFileSeedsTheTarget(t *testing.T) {
	t.Parallel()

	env := fake.New()

	t.Cleanup(func() { _ = env.Close() })

	data := []byte(`{"ok":true}`)
	require.NoError(t, env.WriteFile("/srv/app/config.json", data, 0o640), "missing parents are created")

	data[0] = 'X' // the store keeps its own copy

	view := env.FS()

	got, err := fs.ReadFile(view, "srv/app/config.json")
	require.NoError(t, err)
	assert.JSONEq(t, `{"ok":true}`, string(got))

	info, err := fs.Stat(view, "srv/app/config.json")
	require.NoError(t, err)
	assert.Equal(t, fs.FileMode(0o640), info.Mode(), "the mode given is the mode kept")

	parent, err := fs.Stat(view, "srv/app")
	require.NoError(t, err)
	assert.Equal(t, fs.ModeDir|0o755, parent.Mode(), "a created parent is an ordinary directory")

	local := filepath.Join(t.TempDir(), "config.json")
	require.NoError(t, env.Download(t.Context(), "/srv/app/config.json", local))

	downloaded, err := os.ReadFile(local)
	require.NoError(t, err)
	assert.JSONEq(t, `{"ok":true}`, string(downloaded), "a download must find the seeded file")

	_, err = invoke.NewExecutor(env).Run(t.Context(), invoke.New("test", "-f", "/srv/app/config.json"), invoke.IO{})
	require.NoError(t, err, "the builtins must find the seeded file")

	// Replacing a file replaces its mode too: a fixture states the mode
	// it wants.
	require.NoError(t, env.WriteFile("/srv/app/config.json", []byte("v2"), 0o600))

	got, err = fs.ReadFile(view, "srv/app/config.json")
	require.NoError(t, err)
	assert.Equal(t, "v2", string(got))

	info, err = fs.Stat(view, "srv/app/config.json")
	require.NoError(t, err)
	assert.Equal(t, fs.FileMode(0o600), info.Mode())

	// A relative path is resolved against the root, as Upload's is.
	require.NoError(t, env.WriteFile("etc/motd", []byte("hello"), 0o644))

	got, err = fs.ReadFile(view, "etc/motd")
	require.NoError(t, err)
	assert.Equal(t, "hello", string(got))

	calls := env.Calls()
	require.Len(t, calls, 1, "seeding is not a command: only the test -f is recorded")
	assert.Equal(t, "test", calls[0].Path)
}

// TestWriteFileRefusesWhatTheFilesystemWould checks the failures carry
// the filesystem's own error forms: a directory is not overwritten, a
// file is not walked through as a directory, and a link that leads
// nowhere is not written through.
func TestWriteFileRefusesWhatTheFilesystemWould(t *testing.T) {
	t.Parallel()

	env := fake.New()

	t.Cleanup(func() { _ = env.Close() })

	require.NoError(t, env.WriteFile("/srv/file", nil, 0o644))
	require.NoError(t, env.Symlink("/srv/missing", "/srv/dangling"))

	for name, target := range map[string]string{
		"a directory":         "/tmp",
		"under a file":        "/srv/file/child",
		"a link to no target": "/srv/dangling",
	} {
		err := env.WriteFile(target, []byte("x"), 0o644)

		var pathErr *fs.PathError
		assert.ErrorAs(t, err, &pathErr, "writing to %s", name)
	}

	assert.ErrorIs(t, env.WriteFile("/srv/dangling", nil, 0o644), fs.ErrNotExist,
		"a dangling link leads to a file that does not exist")
}

// TestSeedingFollowsLinksAsTheHostDoes checks a seeded link is a link to
// every reader, and that seeding walks through a linked parent and
// writes through a link to a file, as os.WriteFile does on the host.
func TestSeedingFollowsLinksAsTheHostDoes(t *testing.T) {
	t.Parallel()

	env := fake.New()

	t.Cleanup(func() { _ = env.Close() })

	require.NoError(t, env.WriteFile("/srv/release-1/app", []byte("v1"), 0o755))
	require.NoError(t, env.Symlink("release-1", "/srv/current"))
	require.NoError(t, env.Symlink("/srv/current/app", "/usr/local/bin/app"), "missing parents are created")

	view := env.FS()

	linkFS, ok := view.(fs.ReadLinkFS)
	require.True(t, ok)

	target, err := linkFS.ReadLink("srv/current")
	require.NoError(t, err)
	assert.Equal(t, "release-1", target, "the target is kept as written")

	require.NoError(t, env.WriteFile("/srv/current/config", []byte("conf"), 0o644), "through a linked parent")

	got, err := fs.ReadFile(view, "srv/release-1/config")
	require.NoError(t, err)
	assert.Equal(t, "conf", string(got))

	require.NoError(t, env.WriteFile("/usr/local/bin/app", []byte("v2"), 0o755), "through a link to a file")

	got, err = fs.ReadFile(view, "srv/release-1/app")
	require.NoError(t, err)
	assert.Equal(t, "v2", string(got), "the link's target is written")

	info, err := linkFS.Lstat("usr/local/bin/app")
	require.NoError(t, err)
	assert.Equal(t, fs.ModeSymlink, info.Mode().Type(), "the link itself stays a link")

	assert.ErrorIs(t, env.Symlink("elsewhere", "/srv/current"), fs.ErrExist, "nothing is replaced by a link")
}

// TestSymlinkRefusesAnEmptyTarget checks an empty target is refused before
// anything is made: the store marks a regular file by an empty target, so
// it would otherwise leave a file where a link was asked for.
func TestSymlinkRefusesAnEmptyTarget(t *testing.T) {
	t.Parallel()

	env := fake.New()

	t.Cleanup(func() { _ = env.Close() })

	err := env.Symlink("", "/srv/new/link")
	require.ErrorIs(t, err, fs.ErrNotExist)

	var pathErr *fs.PathError
	require.ErrorAs(t, err, &pathErr)

	_, err = fs.Stat(env.FS(), "srv")
	assert.ErrorIs(t, err, fs.ErrNotExist, "a refused link creates no parents")
}

// TestSeedingAfterCloseIsRefused checks seeding ends with the target, as
// every other method does.
func TestSeedingAfterCloseIsRefused(t *testing.T) {
	t.Parallel()

	env := fake.New()
	require.NoError(t, env.Close())

	require.ErrorIs(t, env.WriteFile("/tmp/f", nil, 0o644), invoke.ErrClosed)
	require.ErrorIs(t, env.Symlink("f", "/tmp/l"), invoke.ErrClosed)
}

func TestUnknownCommandIsNotFound(t *testing.T) {
	t.Parallel()

	env := fake.New()

	t.Cleanup(func() { _ = env.Close() })

	_, err := env.Start(t.Context(), invoke.New("unscripted-command"), invoke.IO{})
	assert.ErrorIs(t, err, invoke.ErrNotFound)
}

// TestUnsupportedShellSyntaxIsRefusedNotRun pins the shape of the
// refusal, which matters as much as the refusal itself.
//
// A script the fake shell cannot run is refused before a process exists,
// wrapping ErrNotSupported. Reporting it as a command that ran and failed
// would satisfy a caller asserting failure — and such a caller is exactly
// the one being misled, since `false || echo rescued` exits zero on every
// real target.
func TestUnsupportedShellSyntaxIsRefusedNotRun(t *testing.T) {
	t.Parallel()

	env := fake.New()

	t.Cleanup(func() { _ = env.Close() })

	// The shell spelled both ways the fake resolves it: by name, and at
	// the /usr/bin home LookPath reports for it.
	for _, sh := range []string{"sh", "/usr/bin/sh"} {
		proc, err := env.Start(t.Context(), invoke.New(sh, "-c", "false || echo rescued"), invoke.IO{})
		if err == nil {
			_ = proc.Close()

			require.Failf(t, "a script the fake shell cannot run reported success", "spelled %q", sh)
		}

		assert.ErrorIsf(t, err, invoke.ErrNotSupported,
			"an unrunnable script is a thing this target cannot do, spelled %q", sh)

		var exitErr *invoke.ExitError

		assert.NotErrorAsf(t, err, &exitErr,
			"refusing a script must not look like the script running and failing, spelled %q", sh)

		assert.Containsf(t, err.Error(), "||", "the refusal must name what it could not run, spelled %q", sh)
	}
}

// TestBuiltinsAnswerTruthfullyOrRefuse pins the builtins' failure modes
// against what a real shell's utilities do. A silent wrong answer —
// test reporting false for a form it never evaluated, mkdir agreeing
// about a directory it did not create, rm agreeing about a path that
// was never there — reads as a verdict, and it would be a made-up one.
func TestBuiltinsAnswerTruthfullyOrRefuse(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name       string
		script     string
		env        []string
		wantExit   int
		wantStdout string
		inStderr   string
	}{
		{name: "test -z on empty is true", script: `test -z ""`, wantExit: 0},
		{name: "test -z on text is false", script: `test -z x`, wantExit: 1},
		{name: "test one argument is its non-emptiness", script: `test abc`, wantExit: 0},
		{name: "test one empty argument is false", script: `test ""`, wantExit: 1},
		{name: "test refuses a binary form", script: `test a = a`, wantExit: 2, inStderr: "simulated"},
		{name: "test refuses a numeric form", script: `test 1 -eq 1`, wantExit: 2, inStderr: "simulated"},
		{name: "test refuses an unknown operator", script: `test -x /tmp`, wantExit: 2, inStderr: "simulated"},
		{name: "mkdir fails on an existing path", script: `mkdir /tmp`, wantExit: 1, inStderr: "file exists"},
		{name: "mkdir fails on a missing parent", script: `mkdir /a/b`, wantExit: 1, inStderr: "no such file or directory"},
		{name: "mkdir -p tolerates both", script: `mkdir -p /a/b && mkdir -p /a/b`, wantExit: 0},
		{name: "mkdir still creates", script: `mkdir /fresh && test -d /fresh`, wantExit: 0},
		{name: "rm without an operand fails", script: `rm`, wantExit: 1, inStderr: "missing operand"},
		{name: "rm fails on a missing path", script: `rm /missing`, wantExit: 1, inStderr: "no such file or directory"},
		{name: "rm -f tolerates a missing path", script: `rm -f /missing`, wantExit: 0},
		{name: "rm still removes", script: `touch /f && rm /f && test -e /f`, wantExit: 1},
		{name: "exit refuses a non-numeric status", script: `exit abc`, wantExit: 2, inStderr: "numeric argument required"},
		{
			name:       "cd alone goes home",
			script:     `mkdir -p /home/dev && cd && pwd`,
			env:        []string{"HOME=/home/dev"},
			wantExit:   0,
			wantStdout: "/home/dev\n",
		},
		{
			name:     "cd alone without HOME fails",
			script:   `cd`,
			env:      []string{"HOME="},
			wantExit: 1,
			inStderr: "HOME not set",
		},
		{
			name:       "exec replaces the script with its command",
			script:     `echo one && exec echo two; echo three`,
			wantExit:   0,
			wantStdout: "one\ntwo\n",
		},
		{
			// The shell recognises its builtins by the first word as it
			// tokenizes it, so quoting the word changes nothing, as in a
			// real shell.
			name:       "exec is the shell's word however it is quoted",
			script:     `"exec" echo two; echo three`,
			wantStdout: "two\n",
		},
		{
			name:       "exec's command takes its redirections",
			script:     `exec echo hidden >/dev/null; echo three`,
			wantStdout: "",
		},
		{
			name:     "exec carries its command's failure",
			script:   `exec false; echo rescued`,
			wantExit: 1,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			env := fake.New(fake.WithEnv(tt.env...))

			t.Cleanup(func() { _ = env.Close() })

			var stdout, stderr bytes.Buffer

			proc, err := env.Start(t.Context(), invoke.Shell(tt.script), invoke.IO{Stdout: &stdout, Stderr: &stderr})
			require.NoError(t, err, "every script here is within the subset")

			res, waitErr := proc.Wait()
			assert.Equal(t, tt.wantExit, res.ExitCode, "exit code must match a real shell's")

			if tt.wantExit == 0 {
				assert.NoError(t, waitErr)
			} else {
				var exitErr *invoke.ExitError

				assert.ErrorAs(t, waitErr, &exitErr, "a non-zero answer is an ExitError, not a refusal")
			}

			assert.Equal(t, tt.wantStdout, stdout.String(), "stdout")

			if tt.inStderr != "" {
				assert.Contains(t, stderr.String(), tt.inStderr,
					"the failure must say what went wrong")
			}
		})
	}
}

// TestCatReadsItsOperands checks cat answers as a real one does: it reads
// the files it is given, standard input for "-" or for none, and fails
// naming a file it cannot read. It used to read standard input whatever it
// was given, so cat of a missing file printed nothing and exited 0, and a
// test written against the fake passed where a real target would fail.
func TestCatReadsItsOperands(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name       string
		cmd        invoke.Command
		stdin      string
		wantExit   int
		wantStdout string
		inStderr   string
	}{
		{name: "a file", cmd: invoke.New("cat", "/etc/app.conf"), wantStdout: "port=80\n"},
		{name: "files in order", cmd: invoke.New("cat", "/etc/app.conf", "/etc/extra.conf"), wantStdout: "port=80\nlog=on\n"},
		{name: "standard input for -", cmd: invoke.New("cat", "-", "/etc/app.conf"), stdin: "in:", wantStdout: "in:port=80\n"},
		{name: "standard input for none", cmd: invoke.New("cat"), stdin: "piped", wantStdout: "piped"},
		{name: "operands after --", cmd: invoke.New("cat", "--", "/etc/app.conf"), wantStdout: "port=80\n"},
		{name: "relative to the working directory", cmd: invoke.Command{Path: "cat", Args: []string{"app.conf"}, Dir: "/etc"}, wantStdout: "port=80\n"},
		{name: "through a link", cmd: invoke.New("cat", "/etc/current"), wantStdout: "port=80\n"},
		{name: "a missing file", cmd: invoke.New("cat", "/etc/missing"), wantExit: 1, inStderr: "cat: /etc/missing: No such file or directory"},
		{
			name: "the files it can read, then fails", cmd: invoke.New("cat", "/etc/missing", "/etc/app.conf"),
			wantExit: 1, wantStdout: "port=80\n", inStderr: "No such file or directory",
		},
		{name: "a directory", cmd: invoke.New("cat", "/etc"), wantExit: 1, inStderr: "cat: /etc: Is a directory"},
		{name: "a file named as a directory", cmd: invoke.New("cat", "/etc/app.conf/"), wantExit: 1, inStderr: "cat: /etc/app.conf/: Not a directory"},
		{name: "a file as a parent", cmd: invoke.New("cat", "/etc/app.conf/x"), wantExit: 1, inStderr: "cat: /etc/app.conf/x: Not a directory"},
		{name: "a link loop", cmd: invoke.New("cat", "/etc/loop"), wantExit: 1, inStderr: "cat: /etc/loop: Too many levels of symbolic links"},
		{name: "a flag is refused", cmd: invoke.New("cat", "-n", "/etc/app.conf"), wantExit: 2, inStderr: "simulated"},
		{name: "from a script", cmd: invoke.Shell("cat /etc/app.conf"), wantStdout: "port=80\n"},
	}

	src := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(src, "app.conf"), []byte("port=80\n"), 0o600))
	require.NoError(t, os.WriteFile(filepath.Join(src, "extra.conf"), []byte("log=on\n"), 0o600))
	require.NoError(t, os.Symlink("app.conf", filepath.Join(src, "current")))
	require.NoError(t, os.Symlink("loop", filepath.Join(src, "loop")))

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			env := fake.New()

			t.Cleanup(func() { _ = env.Close() })

			require.NoError(t, env.Upload(t.Context(), src, "/etc"), "seeding the files")

			var stdout, stderr bytes.Buffer

			proc, err := env.Start(t.Context(), tt.cmd,
				invoke.IO{Stdin: strings.NewReader(tt.stdin), Stdout: &stdout, Stderr: &stderr})
			require.NoError(t, err)

			res, waitErr := proc.Wait()
			assert.Equal(t, tt.wantExit, res.ExitCode, "exit code must match a real cat's; stderr: %s", stderr.String())

			if tt.wantExit == 0 {
				assert.NoError(t, waitErr)
			}

			assert.Equal(t, tt.wantStdout, stdout.String(), "stdout")

			if tt.inStderr != "" {
				assert.Contains(t, stderr.String(), tt.inStderr, "the failure must say what went wrong")
			}
		})
	}
}

// TestBracedNamesAndSpacedRedirectsRun pins the two spellings the shell
// accepts as part of its subset: ${NAME} is the same expansion as
// $NAME, and a space before /dev/null is the same redirection as the
// flush form. Accepting either at Start and then mishandling it would
// be the silent wrong answer the refusal machinery exists to prevent.
func TestBracedNamesAndSpacedRedirectsRun(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name       string
		script     string
		wantStdout string
		wantStderr string
	}{
		{
			name:       "braced name expands",
			script:     `echo ${REGION}`,
			wantStdout: "eu-west-1\n",
		},
		{
			name:       "braced name expands inside double quotes",
			script:     `printf '%s' "${REGION}/vm"`,
			wantStdout: "eu-west-1/vm",
		},
		{
			name:       "spaced null redirect discards stdout",
			script:     `echo hi > /dev/null`,
			wantStdout: "",
		},
		{
			name:       "spaced null redirect discards the named stream",
			script:     `echo hi 1> /dev/null`,
			wantStdout: "",
		},
		{
			name:       "a hash inside a word is data",
			script:     `echo a#b`,
			wantStdout: "a#b\n",
		},
		{
			name:       "a quoted glob character is data",
			script:     `echo '*'`,
			wantStdout: "*\n",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			env := fake.New(fake.WithEnv("REGION=eu-west-1"))

			t.Cleanup(func() { _ = env.Close() })

			var stdout, stderr bytes.Buffer

			proc, err := env.Start(t.Context(), invoke.Shell(tt.script), invoke.IO{Stdout: &stdout, Stderr: &stderr})
			require.NoError(t, err, "every script here is within the subset")

			res, waitErr := proc.Wait()
			require.NoError(t, waitErr, "want exit 0")
			require.Equal(t, 0, res.ExitCode, "want exit 0")

			assert.Equal(t, tt.wantStdout, stdout.String(),
				"stdout must match what a real shell produces")
			assert.Equal(t, tt.wantStderr, stderr.String(),
				"stderr must match what a real shell produces")
		})
	}
}

// TestQuotedMetacharactersAreDataAtRuntime pins what happens after
// acceptance. The check at Start already lets a quoted metacharacter
// through as data; the tokenizer must then keep treating it as data. A
// quoted "2>&1" that rewires streams is the shell answering wrongly
// without saying so — on every real target it is a plain argument.
//
// The same rule covers values that arrive by expansion: a variable or
// substitution result is data wherever it lands, never syntax.
func TestQuotedMetacharactersAreDataAtRuntime(t *testing.T) {
	t.Parallel()

	envCmd := invoke.Shell(`echo $REDIR`)
	envCmd.Env = []string{"REDIR=2>&1"}

	tests := []struct {
		name       string
		cmd        invoke.Command
		wantStdout string
		wantStderr string
	}{
		{
			name:       "single-quoted duplication stays a word",
			cmd:        invoke.Shell(`echo '2>&1'`),
			wantStdout: "2>&1\n",
		},
		{
			name:       "double-quoted duplication stays a word",
			cmd:        invoke.Shell(`echo "2>&1"`),
			wantStdout: "2>&1\n",
		},
		{
			name:       "single-quoted null redirect stays a word",
			cmd:        invoke.Shell(`echo '>/dev/null'`),
			wantStdout: ">/dev/null\n",
		},
		{
			name:       "an expanded value is data wherever it lands",
			cmd:        envCmd,
			wantStdout: "2>&1\n",
		},
		{
			name:       "a substituted value is data wherever it lands",
			cmd:        invoke.Shell(`echo $(printf '2>&1')`),
			wantStdout: "2>&1\n",
		},
		{
			name:       "a bare null redirect still rewires",
			cmd:        invoke.Shell(`echo hi >/dev/null`),
			wantStdout: "",
		},
		{
			name:       "a bare duplication still rewires",
			cmd:        invoke.Shell(`echo hi 1>&2`),
			wantStderr: "hi\n",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			env := fake.New()

			t.Cleanup(func() { _ = env.Close() })

			var stdout, stderr bytes.Buffer

			proc, err := env.Start(t.Context(), tt.cmd, invoke.IO{Stdout: &stdout, Stderr: &stderr})
			require.NoError(t, err, "every script here is within the subset")

			res, waitErr := proc.Wait()
			require.NoError(t, waitErr, "want exit 0")
			require.Equal(t, 0, res.ExitCode, "want exit 0")

			assert.Equal(t, tt.wantStdout, stdout.String(),
				"stdout must match what a real shell produces")
			assert.Equal(t, tt.wantStderr, stderr.String(),
				"stderr must match what a real shell produces")
		})
	}
}

// TestUnsupportedSyntaxNestedInQuotesIsRefusedLoudly covers the script
// the check at Start cannot see: quoted, and so opaque until it runs.
func TestUnsupportedSyntaxNestedInQuotesIsRefusedLoudly(t *testing.T) {
	t.Parallel()

	env := fake.New()

	t.Cleanup(func() { _ = env.Close() })

	var stdout, stderr bytes.Buffer

	proc, err := env.Start(t.Context(),
		invoke.Shell(`sh -c 'echo hi | tr h H'`), invoke.IO{Stdout: &stdout, Stderr: &stderr})
	require.NoError(t, err, "the outer script is within the subset")

	result, waitErr := proc.Wait()
	require.Error(t, waitErr, "a nested script the shell cannot run must not report success")

	assert.NotEqual(t, 0, result.ExitCode)
	assert.Contains(t, stderr.String(), "not simulated",
		"the failure must say what the shell could not run")
	assert.Empty(t, stdout.String(), "nothing must be produced by a script that did not run")
}

// TestDownloadFollowsAStandaloneLink checks a link downloaded on its own
// is followed to its target, which need not lie beneath the link's own
// path: there is no tree to stay inside, as there is none for an upload
// of a single link.
func TestDownloadFollowsAStandaloneLink(t *testing.T) {
	t.Parallel()

	env := fake.New()

	t.Cleanup(func() { _ = env.Close() })

	src := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(src, "real.txt"), []byte("followed"), 0o600))
	require.NoError(t, os.Symlink("real.txt", filepath.Join(src, "link.txt")))
	require.NoError(t, env.Upload(t.Context(), src, "/tmp/tree"))

	local := filepath.Join(t.TempDir(), "link.txt")
	require.NoError(t,
		env.Download(t.Context(), "/tmp/tree/link.txt", local, invoke.WithSymlinks(invoke.SymlinkFollow)))

	info, err := os.Lstat(local)
	require.NoError(t, err)
	assert.True(t, info.Mode().IsRegular(), "a followed link must arrive as a regular file")

	got, err := os.ReadFile(local)
	require.NoError(t, err)
	assert.Equal(t, "followed", string(got))
}

// TestCloseStopsADownloadHeldAtItsLastProgress checks a transfer Close
// stopped reports ErrClosed even when nothing was left to copy after the
// cancellation landed: its last progress report was the moment it was
// held, and the copy then had only to commit.
func TestCloseStopsADownloadHeldAtItsLastProgress(t *testing.T) {
	t.Parallel()

	env := fake.New()

	src := filepath.Join(t.TempDir(), "small.txt")
	require.NoError(t, os.WriteFile(src, []byte("one chunk"), 0o600))
	require.NoError(t, env.Upload(t.Context(), src, "/tmp/small.txt"))

	held, release := make(chan struct{}), make(chan struct{})

	downloaded := make(chan error, 1)

	go func() {
		downloaded <- env.Download(t.Context(), "/tmp/small.txt", filepath.Join(t.TempDir(), "small.txt"),
			invoke.WithProgress(func(p invoke.TransferProgress) {
				if p.Current == p.Total {
					close(held)
					<-release
				}
			}))
	}()

	<-held

	closed := make(chan error, 1)

	go func() { closed <- env.Close() }()

	// Close has begun once the environment refuses a new call.
	for {
		if _, err := env.LookPath(context.Background(), "sh"); errors.Is(err, invoke.ErrClosed) {
			break
		}

		time.Sleep(time.Millisecond)
	}

	close(release)

	require.ErrorIs(t, <-downloaded, invoke.ErrClosed, "a download Close stopped, however late")
	require.NoError(t, <-closed)
}

// TestCloseReachesAProcessStartedAsItRuns checks no process escapes a
// Close that lands while it is being started. Start checks the closed
// flag on entry; a Close in the window after that has already gathered
// the processes it will stop, so one registered afterwards would run with
// nothing left to end it. Each attempt races Starts against one Close and
// requires every process that did start to be stopped.
func TestCloseReachesAProcessStartedAsItRuns(t *testing.T) {
	t.Parallel()

	const (
		attempts = 50
		starters = 8
	)

	for range attempts {
		env := fake.New()

		var (
			wg    sync.WaitGroup
			mu    sync.Mutex
			procs []invoke.Process
		)

		for range starters {
			wg.Go(func() {
				proc, err := env.Start(t.Context(), invoke.New("sleep", "30"), invoke.IO{})
				if err != nil {
					return
				}

				mu.Lock()
				defer mu.Unlock()

				procs = append(procs, proc)
			})
		}

		require.NoError(t, env.Close())

		wg.Wait()

		for _, proc := range procs {
			waited := make(chan struct{})

			go func() {
				_, _ = proc.Wait()

				close(waited)
			}()

			select {
			case <-waited:
			case <-time.After(5 * time.Second):
				_ = proc.Close()

				require.FailNow(t, "a process started as Close ran was never stopped")
			}
		}
	}
}

// TestAHandlerSeesItsOwnCall checks a command is in Calls by the time its
// handler runs, and so before anything the handler starts. Calls is the
// ordered history of what was started; a handler reading it, or starting
// a command of its own, must find its own invocation already there.
func TestAHandlerSeesItsOwnCall(t *testing.T) {
	t.Parallel()

	env := fake.New()

	t.Cleanup(func() { _ = env.Close() })

	var seen []string

	env.Handle("parent", func(ctx context.Context, _ invoke.Command, _ *fake.Session) int {
		for _, call := range env.Calls() {
			seen = append(seen, call.Path)
		}

		_, err := invoke.NewExecutor(env).Run(ctx, invoke.New("true"), invoke.IO{})
		if err != nil {
			return 1
		}

		return 0
	})

	_, err := invoke.NewExecutor(env).Run(t.Context(), invoke.New("parent"), invoke.IO{})
	require.NoError(t, err)

	assert.Equal(t, []string{"parent"}, seen, "the handler must find its own invocation recorded")

	calls := env.Calls()
	order := make([]string, 0, len(calls))

	for _, call := range calls {
		order = append(order, call.Path)
	}

	assert.Equal(t, []string{"parent", "true"}, order, "a parent is recorded before what it starts")
}
