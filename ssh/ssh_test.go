package ssh_test

import (
	"context"
	"os/exec"
	"testing"

	"github.com/ruffel/invoke"
	"github.com/ruffel/invoke/invoketest"
	"github.com/ruffel/invoke/ssh"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	xssh "golang.org/x/crypto/ssh"
)

// dialTestServer connects a provider Environment to a fresh in-process
// server, verifying its host key and authenticating by password.
func dialTestServer(t *testing.T) *ssh.Environment {
	t.Helper()

	srv := startTestServer(t)

	env, err := ssh.New(t.Context(), srv.host(),
		ssh.WithPort(srv.port()),
		ssh.WithUser("tester"),
		ssh.WithPassword(testPassword),
		ssh.WithHostKeyCallback(xssh.FixedHostKey(srv.hostKey)),
	)
	require.NoError(t, err)

	t.Cleanup(func() { _ = env.Close() })

	return env
}

// asTestingT recovers the *testing.T the contract runs under. Verify passes
// each contract its subtest's own *testing.T, whose Cleanup fires when the
// contract ends — exactly the scope for tearing down a per-contract server.
func asTestingT(it invoketest.T) *testing.T {
	tt, ok := it.(*testing.T)
	if !ok {
		panic("ssh contract tests require the standard *testing.T")
	}

	return tt
}

// TestSSHContractSuite runs the shared behavioral contracts against the SSH
// provider talking to the embedded server.
func TestSSHContractSuite(t *testing.T) {
	t.Parallel()

	invoketest.Verify(t, func(it invoketest.T) invoke.Environment {
		return dialTestServer(asTestingT(it))
	})
}

// TestContractSuiteWithAZshLoginShell runs the contracts against an
// account whose login shell is zsh, as every macOS account's is.
//
// zsh reads sh nearly as sh does, and the difference is in what the
// provider leans on: it does not split an unquoted variable into words.
// Unprepared, the walk of PATH finds no bare command and the probe for a
// scratch directory accepts none. The second run refuses the variables a
// session carries, as a stock sshd does, so they travel by the file the
// probe finds a place for.
func TestContractSuiteWithAZshLoginShell(t *testing.T) {
	t.Parallel()

	zsh, err := exec.LookPath("zsh")
	if err != nil {
		t.Skip("zsh is not installed")
	}

	tests := []struct {
		name string
		opts []serverOption
	}{
		{name: "variables accepted", opts: []serverOption{withLoginShell(zsh)}},
		{name: "variables refused", opts: []serverOption{withLoginShell(zsh), withRefusedEnv()}},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			invoketest.Verify(t, func(it invoketest.T) invoke.Environment {
				inner := asTestingT(it)

				return dialServer(inner, startTestServer(inner, tt.opts...))
			})
		})
	}
}

func TestConnectionRejectsWrongPassword(t *testing.T) {
	t.Parallel()

	srv := startTestServer(t)

	_, err := ssh.New(t.Context(), srv.host(),
		ssh.WithPort(srv.port()),
		ssh.WithPassword("wrong"),
		ssh.WithHostKeyCallback(xssh.FixedHostKey(srv.hostKey)),
	)
	require.Error(t, err, "New with a wrong password succeeded, want an auth failure")
}

func TestConnectionRequiresHostKeyVerification(t *testing.T) {
	t.Parallel()

	srv := startTestServer(t)

	// No known_hosts, no callback, no insecure override: fail closed.
	_, err := ssh.New(t.Context(), srv.host(),
		ssh.WithPort(srv.port()),
		ssh.WithPassword(testPassword),
	)
	require.Error(t, err, "New without host-key verification succeeded; it must fail closed")
}

func TestWrongHostKeyIsRejected(t *testing.T) {
	t.Parallel()

	srv := startTestServer(t)
	other := startTestServer(t)

	// Verify against a different server's key: the handshake must fail.
	_, err := ssh.New(t.Context(), srv.host(),
		ssh.WithPort(srv.port()),
		ssh.WithPassword(testPassword),
		ssh.WithHostKeyCallback(xssh.FixedHostKey(other.hostKey)),
	)
	require.Error(t, err, "New accepted a mismatched host key")
}

func TestClosedEnvironmentRefusesEverything(t *testing.T) {
	t.Parallel()

	env := dialTestServer(t)
	_ = env.Close()

	ctx := context.Background()

	_, err := env.Start(ctx, invoke.New("true"), invoke.IO{})
	assert.ErrorIs(t, err, invoke.ErrClosed, "Start after Close")

	_, err = env.LookPath(ctx, "sh")
	assert.ErrorIs(t, err, invoke.ErrClosed, "LookPath after Close")
}
