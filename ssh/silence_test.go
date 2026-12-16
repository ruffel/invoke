package ssh_test

import (
	"context"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/ruffel/invoke"
	"github.com/ruffel/invoke/ssh"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	xssh "golang.org/x/crypto/ssh"
)

// silenceBound is how long a call may take to return once its context
// has ended. It is generous next to the context's own deadline, so only a
// call that waits on the server can exceed it.
const silenceBound = 5 * time.Second

// returnsWithin runs call and fails the test if it has not returned within
// silenceBound, rather than letting it hang the suite.
func returnsWithin(t *testing.T, call func() error) error {
	t.Helper()

	done := make(chan error, 1)

	go func() { done <- call() }()

	select {
	case err := <-done:
		return err
	case <-time.After(silenceBound):
		t.Fatal("the call waited on a server that will never answer, past the end of its context")

		return nil
	}
}

// dialWithoutProbing connects to srv with the keepalive disabled, so
// nothing but a call's own context can end its wait on a silent server.
func dialWithoutProbing(t *testing.T, srv *testServer) *ssh.Environment {
	t.Helper()

	env, err := ssh.New(t.Context(), srv.host(),
		ssh.WithPort(srv.port()),
		ssh.WithUser("tester"),
		ssh.WithPassword(testPassword),
		ssh.WithHostKeyCallback(xssh.FixedHostKey(srv.hostKey)),
		ssh.WithKeepAlive(-1))
	require.NoError(t, err)

	t.Cleanup(func() { _ = env.Close() })

	return env
}

// startGivenUp starts cmd on env with a deadline the server will outlast,
// and checks Start returns the deadline's error in good time.
func startGivenUp(t *testing.T, env *ssh.Environment, cmd invoke.Command) {
	t.Helper()

	ctx, cancel := context.WithTimeout(t.Context(), time.Second)
	defer cancel()

	requireEndedByTheContext(t, returnsWithin(t, func() error {
		proc, err := env.Start(ctx, cmd, invoke.IO{})
		if err == nil {
			_ = proc.Close()
		}

		return err
	}))
}

// requireEndedByTheContext checks err is the context's own, and not a
// TransportError: the caller stopped waiting, which says nothing about the
// connection, and retrying it would only wait again.
func requireEndedByTheContext(t *testing.T, err error) {
	t.Helper()

	require.ErrorIs(t, err, context.DeadlineExceeded)

	var transportErr *invoke.TransportError

	assert.NotErrorAs(t, err, &transportErr, "a call the caller stopped is not a transport failure")
}

// The two ways a server can stop answering once it has let the client in:
// leaving a request to open a session unanswered, or opening the session
// and answering nothing asked of it.
//
//nolint:gochecknoglobals // A fixed table shared by the tests below.
var silences = []struct {
	name   string
	option serverOption
}{
	{name: "no session opens", option: withSilenceAfterLogin()},
	{name: "sessions answer nothing", option: withSilentSessions()},
}

// TestNewReturnsWhenTheServerFallsSilentAfterLogin checks New gives up when
// its context ends, though the server let the client in and then stopped
// answering.
//
// The connection is established by then; what is still running is the
// probe for the remote operating system. Without a bound, New waited for
// a session the server would never open.
func TestNewReturnsWhenTheServerFallsSilentAfterLogin(t *testing.T) {
	t.Parallel()

	for _, silence := range silences {
		t.Run(silence.name, func(t *testing.T) {
			t.Parallel()

			srv := startTestServer(t, silence.option)

			ctx, cancel := context.WithTimeout(t.Context(), 300*time.Millisecond)
			defer cancel()

			err := returnsWithin(t, func() error {
				env, err := ssh.New(ctx, srv.host(),
					ssh.WithPort(srv.port()),
					ssh.WithUser("tester"),
					ssh.WithPassword(testPassword),
					ssh.WithHostKeyCallback(xssh.FixedHostKey(srv.hostKey)),
					ssh.WithKeepAlive(-1))
				if err == nil {
					_ = env.Close()
				}

				return err
			})

			requireEndedByTheContext(t, err)
		})
	}
}

// TestCallsReturnWhenTheServerFallsSilent checks Start, LookPath and the
// transfers give up when their context ends, on a connection whose server
// has stopped answering. Probing is disabled, so nothing but the context
// can end the wait.
func TestCallsReturnWhenTheServerFallsSilent(t *testing.T) {
	t.Parallel()

	calls := []struct {
		name string
		call func(ctx context.Context, env *ssh.Environment) error
	}{
		{name: "Start", call: func(ctx context.Context, env *ssh.Environment) error {
			proc, err := env.Start(ctx, invoke.New("true"), invoke.IO{})
			if err == nil {
				_ = proc.Close()
			}

			return err
		}},
		{name: "LookPath", call: func(ctx context.Context, env *ssh.Environment) error {
			_, err := env.LookPath(ctx, "true")

			return err
		}},
		{name: "Upload", call: func(ctx context.Context, env *ssh.Environment) error {
			src := filepath.Join(t.TempDir(), "file.txt")
			if err := os.WriteFile(src, []byte("payload"), 0o600); err != nil {
				return err
			}

			return env.Upload(ctx, src, "file.txt")
		}},
		{name: "Download", call: func(ctx context.Context, env *ssh.Environment) error {
			return env.Download(ctx, "file.txt", filepath.Join(t.TempDir(), "file.txt"))
		}},
	}

	for _, call := range calls {
		t.Run(call.name, func(t *testing.T) {
			t.Parallel()

			srv := startTestServer(t)

			env := dialWithoutProbing(t, srv)

			srv.silenceNow()

			ctx, cancel := context.WithTimeout(t.Context(), 300*time.Millisecond)
			defer cancel()

			requireEndedByTheContext(t, returnsWithin(t, func() error { return call.call(ctx, env) }))
		})
	}
}

// TestStartReturnsWhenASessionAnswersNothing checks Start gives up when its
// context ends on a session the server opened and then stopped answering:
// the check Start makes before the command runs is waiting on it.
func TestStartReturnsWhenASessionAnswersNothing(t *testing.T) {
	t.Parallel()

	srv := startTestServer(t)

	env := dialWithoutProbing(t, srv)

	srv.silentSessions.Store(true)

	ctx, cancel := context.WithTimeout(t.Context(), 300*time.Millisecond)
	defer cancel()

	requireEndedByTheContext(t, returnsWithin(t, func() error {
		proc, err := env.Start(ctx, invoke.New("true"), invoke.IO{})
		if err == nil {
			_ = proc.Close()
		}

		return err
	}))
}

// TestACommandStartedAfterTheCallerGaveUpIsUndone checks what Start leaves
// behind when the server answers its request to run the command only after
// the caller stopped waiting. The check before the command and the setup
// all go through; only the reply to the command itself is held.
//
// The server may then run the command, which nobody is waiting for, so it
// has to be killed. And a delivery file written for it is removed by the
// command's own prologue only if the command runs, so it has to be removed
// for the case where it does not.
func TestACommandStartedAfterTheCallerGaveUpIsUndone(t *testing.T) {
	t.Parallel()

	t.Run("the command is ended", func(t *testing.T) {
		t.Parallel()

		srv := startTestServer(t, withHeldCommands())
		env := dialWithoutProbing(t, srv)

		startGivenUp(t, env, invoke.New("sleep", "600"))

		close(srv.release)

		select {
		case <-srv.heldEnded:
		case <-time.After(silenceBound):
			t.Fatal("a command the server started after its caller gave up was left running")
		}
	})

	t.Run("its delivery file is removed", func(t *testing.T) {
		t.Parallel()

		srv := startTestServer(t, withHeldCommandsNeverRun(), withRefusedEnv())
		env := dialWithoutProbing(t, srv)

		startGivenUp(t, env, invoke.Command{Path: "sleep", Args: []string{"600"}, Env: []string{"INVOKE_SECRET=s3cret"}})

		path := deliveryFileWritten(t, srv)

		_, err := os.Stat(path)
		require.NoError(t, err, "the delivery file must exist while the command is held")

		close(srv.release)

		require.Eventually(t, func() bool {
			_, err := os.Stat(path)

			return errors.Is(err, fs.ErrNotExist)
		}, silenceBound, 20*time.Millisecond, "the delivery file of a command started after its caller gave up was left behind")
	})
}

// deliveryFileWritten returns the path of the delivery file the server was
// asked to write.
func deliveryFileWritten(t *testing.T, srv *testServer) string {
	t.Helper()

	for _, line := range srv.recordedExecs() {
		if _, rest, ok := strings.Cut(line, "cat > '"+envFilePrefix); ok {
			name, _, _ := strings.Cut(rest, "'")

			return envFilePrefix + name
		}
	}

	t.Fatal("no delivery file was written")

	return ""
}

// TestLookPathStoppedByCloseReportsClosed checks a LookPath that Close
// lands in the middle of fails wrapping ErrClosed. The lookup's session
// is open and unanswered when Close drops the connection under it; that
// read as a TransportError once, which a retry acts on, though nothing a
// retry does can get past a closed Environment.
func TestLookPathStoppedByCloseReportsClosed(t *testing.T) {
	t.Parallel()

	srv := startTestServer(t)
	env := dialWithoutProbing(t, srv)

	// The probe New ran is gone, so the session counted below is the
	// lookup's.
	require.Eventually(t, func() bool { return srv.openSessions() == 0 }, silenceBound, 10*time.Millisecond,
		"the probe's session never closed")
	srv.silentSessions.Store(true)

	done := make(chan error, 1)

	go func() {
		_, err := env.LookPath(t.Context(), "true")
		done <- err
	}()

	require.Eventually(t, func() bool { return srv.openSessions() > 0 }, silenceBound, 10*time.Millisecond,
		"LookPath never opened its session")

	require.NoError(t, returnsWithin(t, env.Close))

	err := returnsWithin(t, func() error { return <-done })
	require.ErrorIs(t, err, invoke.ErrClosed)

	var transportErr *invoke.TransportError

	assert.NotErrorAs(t, err, &transportErr, "a lookup Close stopped is not a transport failure")
}
