package docker

import (
	"context"
	"net"
	"sync"
	"testing"
	"time"

	"github.com/moby/moby/client"
	"github.com/ruffel/invoke"
	"github.com/ruffel/invoke/internal/lifetime"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// unkillableClient runs the caller's command until the test ends, and
// answers every kill as the kill script does when the wrapper never
// recorded a process id: exit 1.
type unkillableClient struct {
	client.APIClient

	// inspect is what the daemon says of the caller's command.
	inspect client.ExecInspectResult

	mu    sync.Mutex
	next  int
	cmds  map[string][]string
	ends  []net.Conn
	kills int
}

func (c *unkillableClient) ExecCreate(_ context.Context, _ string, opts client.ExecCreateOptions) (client.ExecCreateResult, error) {
	c.mu.Lock()
	defer c.mu.Unlock()

	c.next++
	id := "exec-" + string(rune('a'+c.next))
	c.cmds[id] = opts.Cmd

	return client.ExecCreateResult{ID: id}, nil
}

func (c *unkillableClient) ExecAttach(_ context.Context, id string, _ client.ExecAttachOptions) (client.ExecAttachResult, error) {
	server, clientSide := net.Pipe()

	if c.isCommand(id) {
		// Its output ends only when the test does: it is still running.
		c.mu.Lock()
		c.ends = append(c.ends, server)
		c.mu.Unlock()
	} else {
		_ = server.Close()
	}

	return client.ExecAttachResult{HijackedResponse: client.NewHijackedResponse(clientSide, "")}, nil
}

func (c *unkillableClient) ExecInspect(_ context.Context, id string, _ client.ExecInspectOptions) (client.ExecInspectResult, error) {
	if c.isCommand(id) {
		return c.inspect, nil
	}

	c.mu.Lock()
	defer c.mu.Unlock()

	if cmd := c.cmds[id]; len(cmd) > 2 && cmd[2] == killScript {
		c.kills++

		return client.ExecInspectResult{ExitCode: 1}, nil
	}

	return client.ExecInspectResult{}, nil
}

func (c *unkillableClient) Close() error { return nil }

// isCommand reports whether the exec is the caller's command, which the
// wrapper runs, rather than one of the provider's own.
func (c *unkillableClient) isCommand(id string) bool {
	c.mu.Lock()
	defer c.mu.Unlock()

	cmd := c.cmds[id]

	return len(cmd) > 2 && cmd[2] == wrapperScript
}

func (c *unkillableClient) killsSent() int {
	c.mu.Lock()
	defer c.mu.Unlock()

	return c.kills
}

func (c *unkillableClient) end() {
	c.mu.Lock()
	defer c.mu.Unlock()

	for _, conn := range c.ends {
		_ = conn.Close()
	}
}

// TestACommandTheKillCannotReachIsLetGo checks Close and cancellation
// return when the kill finds no process id, as it does when the wrapper
// could not write one.
//
// Waiting for such a command holds them for as long as it runs. It is let
// go instead, as a command in a container without a shell is, and the
// outcome says so.
//
// The daemon opens the stream before it starts the command, and until it
// has, it answers as it would for one that is over. That is a command
// still to be let go of: read as finished, it was waited for.
func TestACommandTheKillCannotReachIsLetGo(t *testing.T) {
	t.Parallel()

	closing := func(env *Environment, _ context.CancelFunc) { _ = env.Close() }
	canceling := func(_ *Environment, cancel context.CancelFunc) { cancel() }

	running := client.ExecInspectResult{Running: true, PID: 42}
	unstarted := client.ExecInspectResult{}

	tests := []struct {
		name    string
		stop    func(env *Environment, cancel context.CancelFunc)
		inspect client.ExecInspectResult
		want    error
	}{
		{name: "Close", stop: closing, inspect: running, want: invoke.ErrClosed},
		{name: "cancellation", stop: canceling, inspect: running, want: context.Canceled},
		{name: "Close before it starts", stop: closing, inspect: unstarted, want: invoke.ErrClosed},
		{name: "cancellation before it starts", stop: canceling, inspect: unstarted, want: context.Canceled},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			stub := &unkillableClient{inspect: tt.inspect, cmds: make(map[string][]string)}

			t.Cleanup(stub.end)

			env := &Environment{
				client:   stub,
				cfg:      &Config{Timeout: time.Second},
				life:     lifetime.New(),
				hasShell: true,
				shell:    "/bin/sh",
				scratch:  "/tmp",
			}

			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()

			proc, err := env.Start(ctx, invoke.New("sleep", "600"), invoke.IO{})
			require.NoError(t, err)

			waited := make(chan error, 1)

			go func() {
				tt.stop(env, cancel)

				_, waitErr := proc.Wait()
				waited <- waitErr
			}()

			select {
			case waitErr := <-waited:
				require.ErrorIs(t, waitErr, tt.want)
				assert.Contains(t, waitErr.Error(), "abandoned", "the outcome must not claim the command was ended")

				var exitErr *invoke.ExitError

				assert.NotErrorAs(t, waitErr, &exitErr, "no status arrived, so the error must not carry one")
			case <-time.After(5 * time.Second):
				t.Fatal("the command was waited for although nothing could stop it")
			}

			assert.Positive(t, stub.killsSent(), "a kill must have been tried before the command was let go")
		})
	}
}

// TestFinishedTellsACommandThatIsOverFromOneNotStarted pins what the
// daemon's answer is read as. Both are reported as not running, and only
// a command that is over has a process id or a failing status to show.
func TestFinishedTellsACommandThatIsOverFromOneNotStarted(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name    string
		inspect client.ExecInspectResult
		want    bool
	}{
		{name: "not started", inspect: client.ExecInspectResult{}, want: false},
		{name: "starting", inspect: client.ExecInspectResult{Running: true}, want: false},
		{name: "running", inspect: client.ExecInspectResult{Running: true, PID: 42}, want: false},
		{name: "succeeded", inspect: client.ExecInspectResult{PID: 42}, want: true},
		{name: "failed", inspect: client.ExecInspectResult{PID: 42, ExitCode: 1}, want: true},
		{name: "could not be started", inspect: client.ExecInspectResult{ExitCode: 127}, want: true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			stub := &inspectClient{inspect: tt.inspect}
			p := &process{env: &Environment{client: stub, cfg: &Config{Timeout: time.Second}}}

			assert.Equal(t, tt.want, p.finished())
		})
	}
}

// inspectClient answers every inspect the same way.
type inspectClient struct {
	client.APIClient

	inspect client.ExecInspectResult
}

func (c *inspectClient) ExecInspect(context.Context, string, client.ExecInspectOptions) (client.ExecInspectResult, error) {
	return c.inspect, nil
}
