package docker

import (
	"context"
	"errors"
	"net"
	"sync/atomic"
	"testing"
	"time"

	"github.com/moby/moby/client"
	"github.com/ruffel/invoke"
	"github.com/ruffel/invoke/internal/lifetime"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// faultyClient serves a command whose output ends at once, failing the
// daemon calls it is told to and counting the requests that start one.
type faultyClient struct {
	client.APIClient

	createErr, attachErr, inspectErr error

	// running has every inspect call the command still running.
	running bool

	created, attached atomic.Int32
}

func (c *faultyClient) ExecCreate(context.Context, string, client.ExecCreateOptions) (client.ExecCreateResult, error) {
	c.created.Add(1)

	return client.ExecCreateResult{ID: "exec-under-test"}, c.createErr
}

func (c *faultyClient) ExecAttach(context.Context, string, client.ExecAttachOptions) (client.ExecAttachResult, error) {
	c.attached.Add(1)

	if c.attachErr != nil {
		return client.ExecAttachResult{}, c.attachErr
	}

	server, clientSide := net.Pipe()
	_ = server.Close()

	return client.ExecAttachResult{HijackedResponse: client.NewHijackedResponse(clientSide, "")}, nil
}

func (c *faultyClient) ExecInspect(context.Context, string, client.ExecInspectOptions) (client.ExecInspectResult, error) {
	return client.ExecInspectResult{Running: c.running}, c.inspectErr
}

// TestACommandThatMayHaveRunIsNotRetried checks a failure after the daemon
// was asked to start a command never has the command run again.
//
// Attaching is the request that starts it, so from there on a failed call
// says nothing about what the command did. The last case is the other
// half: until that request nothing has run, and the retry is wanted.
//
// The environment has no shell, so the provider runs no commands of its
// own and every request counted is the caller's.
func TestACommandThatMayHaveRunIsNotRetried(t *testing.T) {
	t.Parallel()

	const attempts = 3

	errDaemonGone := errors.New("the daemon went away")

	tests := []struct {
		name      string
		client    *faultyClient
		creates   int32
		attaches  int32
		retryable bool
		// cause is the daemon's failure the error must still carry.
		cause error
	}{
		{
			name:     "the reply to the start request is lost",
			client:   &faultyClient{attachErr: errDaemonGone},
			creates:  1,
			attaches: 1,
			cause:    errDaemonGone,
		},
		{
			name:     "the exit status cannot be fetched",
			client:   &faultyClient{inspectErr: errDaemonGone},
			creates:  1,
			attaches: 1,
			cause:    errDaemonGone,
		},
		{
			name:     "the exit status never settles",
			client:   &faultyClient{running: true},
			creates:  1,
			attaches: 1,
		},
		{
			name:      "the command is never created",
			client:    &faultyClient{createErr: errDaemonGone},
			creates:   attempts,
			attaches:  0,
			retryable: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			env := &Environment{
				client: tt.client,
				cfg:    &Config{Timeout: 100 * time.Millisecond},
				life:   lifetime.New(),
			}

			_, err := invoke.Run(t.Context(), env, invoke.New("deploy"), invoke.IO{}, invoke.WithRetry(attempts, nil))
			require.Error(t, err, "an outcome nobody reported must not read as a success")

			var transportErr *invoke.TransportError

			assert.Equal(t, tt.retryable, errors.As(err, &transportErr), "classified as retryable: %v", err)
			assert.Equal(t, tt.creates, tt.client.created.Load(), "commands created")
			assert.Equal(t, tt.attaches, tt.client.attached.Load(), "commands started")

			var exitErr *invoke.ExitError

			assert.NotErrorAs(t, err, &exitErr, "no status arrived, so the error must not carry one")

			// The two answers are one question: a command that may have
			// run is named as such, and one that never started is not.
			assert.Equal(t, !tt.retryable, errors.Is(err, invoke.ErrConnectionLost), "named as an unknown outcome: %v", err)

			if tt.cause != nil {
				assert.ErrorIs(t, err, tt.cause, "the daemon's own failure must stay matchable")
			}
		})
	}
}
