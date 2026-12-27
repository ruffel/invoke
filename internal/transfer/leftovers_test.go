package transfer_test

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/ruffel/invoke"
	"github.com/ruffel/invoke/internal/transfer"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// lostFS fails every write and removal, as a remote side does once its
// connection has gone.
type lostFS struct {
	transfer.HostFS
}

var errLost = errors.New("connection lost")

type lostFile struct {
	transfer.WriteFile
}

func (lostFile) Write([]byte) (int, error) { return 0, errLost }

func (f lostFS) CreateExclusive(p string) (transfer.WriteFile, error) {
	file, err := f.HostFS.CreateExclusive(p)

	return lostFile{WriteFile: file}, err
}

func (lostFS) Remove(string) error { return errLost }

// TestALostCopyNamesWhatItLeftBehind checks a temporary file that could not
// be removed is named by the error, which still matches its cause.
func TestALostCopyNamesWhatItLeftBehind(t *testing.T) {
	t.Parallel()

	base := t.TempDir()
	src := filepath.Join(base, "src")
	dstDir := filepath.Join(base, "out")

	require.NoError(t, os.WriteFile(src, []byte("payload"), 0o600))

	err := transfer.Copy(t.Context(), transfer.HostFS{}, src, lostFS{}, filepath.Join(dstDir, "f"), invoke.TransferConfig{})
	require.ErrorIs(t, err, errLost)

	entries, readErr := os.ReadDir(dstDir)
	require.NoError(t, readErr)
	require.Len(t, entries, 1, "the copy should have left its temporary file")
	assert.True(t, strings.HasPrefix(entries[0].Name(), ".invoke-"))
	assert.ErrorContains(t, err, filepath.Join(dstDir, entries[0].Name()), "the error does not name the file left behind")
}

// halfCreatedFS creates a file and then loses the connection before it is
// ready to be written.
type halfCreatedFS struct {
	transfer.HostFS
}

func (halfCreatedFS) CreateExclusive(p string) (transfer.WriteFile, error) {
	return nil, &transfer.LeftoverError{Path: p, Err: errLost}
}

// TestAFileLostWhileBeingCreatedIsNamed checks a temporary file the
// destination created but never handed over is named as any other is.
func TestAFileLostWhileBeingCreatedIsNamed(t *testing.T) {
	t.Parallel()

	base := t.TempDir()
	src := filepath.Join(base, "src")

	require.NoError(t, os.WriteFile(src, []byte("payload"), 0o600))

	err := transfer.Copy(t.Context(), transfer.HostFS{}, src, halfCreatedFS{}, filepath.Join(base, "f"), invoke.TransferConfig{})
	require.ErrorIs(t, err, errLost)
	assert.ErrorContains(t, err, filepath.Join(base, ".invoke-"), "the error does not name the file left behind")
}
