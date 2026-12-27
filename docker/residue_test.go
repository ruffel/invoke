package docker

import (
	"context"
	"errors"
	"fmt"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestAStoppedTransferSaysWhatItLeftBehind checks a stopped transfer says
// everything that was left behind, however deep, and matches only the
// reason it was stopped.
func TestAStoppedTransferSaysWhatItLeftBehind(t *testing.T) {
	t.Parallel()

	cause := errors.New("connection lost")
	inner := &residueError{err: cause, left: errors.New("b left open")}
	outer := fmt.Errorf("download: %w", &residueError{err: inner, left: errors.New("a left open")})

	require.ErrorIs(t, outer, cause)

	err := carryResidue(context.Canceled, outer)
	require.ErrorIs(t, err, context.Canceled)
	require.NotErrorIs(t, err, cause, "a stopped transfer must not match a failure a caller would retry")
	require.EqualError(t, err, "context canceled (b left open; a left open)")

	assert.Equal(t, context.Canceled, carryResidue(context.Canceled, cause), "a clean stop has nothing to add")
	assert.EqualError(t, &residueError{left: cause}, "connection lost")
}
