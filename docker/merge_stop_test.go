package docker

import (
	"context"
	"net"
	"sync"
	"testing"
	"time"

	"github.com/moby/moby/client"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// mergingClient runs a merge that ends only once it has been asked to
// stop, or never when it is deaf to that.
type mergingClient struct {
	client.APIClient

	deaf    bool
	merging chan struct{}

	mu    sync.Mutex
	merge net.Conn
	ended bool
}

func (c *mergingClient) ExecCreate(_ context.Context, _ string, opts client.ExecCreateOptions) (client.ExecCreateResult, error) {
	if len(opts.Cmd) > 2 && opts.Cmd[2] == mergeScript {
		return client.ExecCreateResult{ID: "merge"}, nil
	}

	return client.ExecCreateResult{ID: opts.Cmd[0]}, nil
}

func (c *mergingClient) ExecAttach(_ context.Context, id string, _ client.ExecAttachOptions) (client.ExecAttachResult, error) {
	server, clientSide := net.Pipe()

	c.mu.Lock()
	defer c.mu.Unlock()

	switch id {
	case "merge":
		c.merge = server
		close(c.merging)
	case "mkdir":
		_ = server.Close()

		if !c.deaf {
			c.ended = true
			_ = c.merge.Close()
		}
	default:
		_ = server.Close()
	}

	return client.ExecAttachResult{HijackedResponse: client.NewHijackedResponse(clientSide, "")}, nil
}

func (c *mergingClient) ExecInspect(_ context.Context, id string, _ client.ExecInspectOptions) (client.ExecInspectResult, error) {
	if id == "merge" {
		return client.ExecInspectResult{PID: 1, ExitCode: 1}, nil
	}

	return client.ExecInspectResult{PID: 1}, nil
}

func (c *mergingClient) hasEnded() bool {
	c.mu.Lock()
	defer c.mu.Unlock()

	return c.ended
}

// TestACanceledMergeIsStoppedAndWaitedFor checks a canceled upload does not
// return while its merge is at work in the container with directories open,
// and that one it could not see end says so.
func TestACanceledMergeIsStoppedAndWaitedFor(t *testing.T) {
	t.Parallel()

	for _, deaf := range []bool{false, true} {
		stub := &mergingClient{deaf: deaf, merging: make(chan struct{})}
		env := &Environment{client: stub, cfg: &Config{Timeout: 200 * time.Millisecond}}

		ctx, cancel := context.WithCancel(t.Context())
		merged := make(chan error, 1)

		go func() { merged <- env.mergeRemote(ctx, "/srv/staging", "tree", "/srv/tree") }()

		<-stub.merging
		cancel()

		select {
		case err := <-merged:
			require.ErrorIs(t, err, context.Canceled)
			assert.Equal(t, !deaf, stub.hasEnded(), "the merge was let go of while it was still running")

			if deaf {
				assert.ErrorContains(t, err, "may still be running")
				assert.ErrorContains(t, err, "/srv/tree")
			} else {
				assert.NotContains(t, err.Error(), "may still be running", "the merge is known to have ended")
			}
		case <-time.After(5 * time.Second):
			require.Fail(t, "the wait for the merge is not bounded")
		}

		if stub.merge != nil {
			_ = stub.merge.Close()
		}
	}
}
