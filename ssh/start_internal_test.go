package ssh

import (
	"fmt"
	"io"
	"testing"

	"github.com/ruffel/invoke"
	"github.com/stretchr/testify/assert"
)

// TestClassifyStartFailure pins how a failed request to run a command is
// sorted. A refusal means the command did not start, so it stays
// retryable; a failure that left the server's answer unknown never is. The
// library names the whole command line in a refusal, which can carry
// environment values, so none of it may reach the error.
func TestClassifyStartFailure(t *testing.T) {
	t.Parallel()

	const secret = "s3cret"

	refused := classifyStartFailure(fmt.Errorf("ssh: command %v failed", "export TOKEN='"+secret+"'; exec 'true'"))

	var transportErr *invoke.TransportError

	assert.ErrorAs(t, refused, &transportErr, "a refused command did not run, so asking again is safe")
	assert.NotContains(t, refused.Error(), secret, "the command line must not reach the error")

	lost := classifyStartFailure(io.EOF)

	assert.NotErrorAs(t, lost, &transportErr, "a command whose start was never confirmed may be running")
	assert.ErrorIs(t, lost, io.EOF, "the cause must stay available")
	assert.ErrorContains(t, lost, "may or may not")
	assert.ErrorIs(t, lost, invoke.ErrConnectionLost, "a lost connection must be matchable")
	assert.NotErrorIs(t, refused, invoke.ErrConnectionLost, "a refusal is not one: the connection answered")
}
