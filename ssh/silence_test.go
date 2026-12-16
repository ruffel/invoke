package ssh_test

import (
	"context"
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

// TestCallsReturnWhenTheServerFallsSilent checks Start and LookPath give up
// when their context ends, on a connection whose server has stopped
// answering. Probing is disabled, so nothing but the context can end the
// wait.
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
	}

	for _, call := range calls {
		t.Run(call.name, func(t *testing.T) {
			t.Parallel()

			srv := startTestServer(t)

			env, err := ssh.New(t.Context(), srv.host(),
				ssh.WithPort(srv.port()),
				ssh.WithUser("tester"),
				ssh.WithPassword(testPassword),
				ssh.WithHostKeyCallback(xssh.FixedHostKey(srv.hostKey)),
				ssh.WithKeepAlive(-1))
			require.NoError(t, err)

			t.Cleanup(func() { _ = env.Close() })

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

	env, err := ssh.New(t.Context(), srv.host(),
		ssh.WithPort(srv.port()),
		ssh.WithUser("tester"),
		ssh.WithPassword(testPassword),
		ssh.WithHostKeyCallback(xssh.FixedHostKey(srv.hostKey)),
		ssh.WithKeepAlive(-1))
	require.NoError(t, err)

	t.Cleanup(func() { _ = env.Close() })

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
