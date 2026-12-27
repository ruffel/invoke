package residue_test

import (
	"context"
	"errors"
	"fmt"
	"testing"

	"github.com/ruffel/invoke/internal/residue"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

var (
	errCause = errors.New("connection lost")
	errDir   = errors.New("directory left open")
	errFile  = errors.New("file left behind")
)

func TestAnErrorMatchesBothItsParts(t *testing.T) {
	t.Parallel()

	err := &residue.Error{Err: errCause, Left: errDir}
	require.ErrorIs(t, err, errCause)
	require.ErrorIs(t, err, errDir)
	assert.EqualError(t, err, "connection lost (directory left open)")

	alone := &residue.Error{Left: errDir}
	require.ErrorIs(t, alone, errDir)
	assert.EqualError(t, alone, "directory left open")
}

// TestCarryKeepsWhatWasLeftBehindAndNothingElse checks a stopped transfer
// says everything that was left behind, however deep, and matches only the
// reason it was stopped.
func TestCarryKeepsWhatWasLeftBehindAndNothingElse(t *testing.T) {
	t.Parallel()

	inner := fmt.Errorf("copying: %w", &residue.Error{Err: errCause, Left: errDir})
	err := residue.Carry(context.Canceled, fmt.Errorf("upload: %w", &residue.Error{Err: inner, Left: errFile}))

	require.ErrorIs(t, err, context.Canceled)
	require.NotErrorIs(t, err, errCause, "a stopped transfer must not match a failure a caller would retry")
	assert.EqualError(t, err, "context canceled (directory left open; file left behind)")
}

func TestCarryAddsNothingToACleanStop(t *testing.T) {
	t.Parallel()

	assert.Equal(t, context.Canceled, residue.Carry(context.Canceled, errCause))
	assert.Equal(t, context.Canceled, residue.Carry(context.Canceled, nil))
}
