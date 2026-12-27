package transfer_test

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"testing"

	"github.com/ruffel/invoke"
	"github.com/ruffel/invoke/internal/transfer"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// lockedTree returns a source and a destination that both hold a read-only
// directory, with one file for the source's.
func lockedTree(t *testing.T) (string, string) {
	t.Helper()

	base := t.TempDir()
	src, dst := filepath.Join(base, "src"), filepath.Join(base, "dst")

	for _, root := range []string{src, dst} {
		locked := filepath.Join(root, "locked")
		require.NoError(t, os.MkdirAll(locked, 0o755), "tree")
		t.Cleanup(func() { _ = os.Chmod(locked, 0o700) })
	}

	require.NoError(t, os.WriteFile(filepath.Join(src, "locked", "f.txt"), []byte("payload"), 0o600), "fixture")
	require.NoError(t, os.Chmod(filepath.Join(src, "locked"), 0o500), "locking the source")
	require.NoError(t, os.Chmod(filepath.Join(dst, "locked"), 0o555), "locking the destination")

	return src, dst
}

// TestAFailedMergeClosesTheDirectoriesItOpened checks a read-only
// directory opened for a merge is read-only again when the merge fails,
// not only when it succeeds.
func TestAFailedMergeClosesTheDirectoriesItOpened(t *testing.T) {
	t.Parallel()

	srcDir, dstDir := lockedTree(t)
	src := failingOpenFS{failPath: filepath.Join(srcDir, "locked", "f.txt")}

	err := transfer.Copy(t.Context(), src, srcDir, transfer.HostFS{}, dstDir, invoke.TransferConfig{})
	require.ErrorIs(t, err, errPlanted)

	info, err := os.Stat(filepath.Join(dstDir, "locked"))
	require.NoError(t, err)
	assert.Equal(t, fs.FileMode(0o555), info.Mode().Perm(), "the failed merge left the directory open")
}

// TestAMergeKeepsSpecialBits checks an existing directory's setgid bit,
// which is how a shared directory keeps its group, outlives a merge that
// has to open the directory and one that does not.
func TestAMergeKeepsSpecialBits(t *testing.T) {
	t.Parallel()

	for _, mode := range []fs.FileMode{0o775 | fs.ModeSetgid, 0o575 | fs.ModeSetgid} {
		srcDir, dstDir := lockedTree(t)
		shared := filepath.Join(dstDir, "locked")
		require.NoError(t, os.Chmod(shared, mode))

		if info, err := os.Stat(shared); err != nil || info.Mode()&fs.ModeSetgid == 0 {
			t.Skip("this filesystem does not keep a setgid bit")
		}

		require.NoError(t,
			transfer.Copy(t.Context(), transfer.HostFS{}, srcDir, transfer.HostFS{}, dstDir, invoke.TransferConfig{}))

		info, err := os.Stat(shared)
		require.NoError(t, err)
		assert.Equal(t, mode, info.Mode()&^fs.ModeDir, "the merge changed an existing directory's mode")
	}
}

// foreignDirFS refuses to change the mode of a directory, as a filesystem
// does for a user who may write to one they do not own.
type foreignDirFS struct {
	transfer.HostFS

	foreign string
}

func (f foreignDirFS) Chmod(p string, mode fs.FileMode) error {
	if p == f.foreign {
		return &fs.PathError{Op: "chmod", Path: p, Err: fs.ErrPermission}
	}

	return f.HostFS.Chmod(p, mode)
}

// TestAMergeIntoSomeoneElsesDirectorySucceeds checks a destination the
// user may write to but not chmod is merged into. Group-writable with an
// owner who has no write access of their own is the hardest such mode: it
// is the one the merge would open if it could.
func TestAMergeIntoSomeoneElsesDirectorySucceeds(t *testing.T) {
	t.Parallel()

	for _, mode := range []fs.FileMode{0o777, 0o577} {
		base := t.TempDir()
		srcDir, dstDir := filepath.Join(base, "src"), filepath.Join(base, "dst")
		require.NoError(t, os.Mkdir(srcDir, 0o700))
		require.NoError(t, os.Mkdir(dstDir, 0o700))
		require.NoError(t, os.WriteFile(filepath.Join(srcDir, "f.txt"), []byte("payload"), 0o600))

		dst := &reportedModeFS{foreignDirFS: foreignDirFS{foreign: dstDir}, mode: mode}

		require.NoErrorf(t, transfer.Copy(t.Context(), transfer.HostFS{}, srcDir, dst, dstDir, invoke.TransferConfig{}),
			"merging into a directory of mode %v owned by someone else", mode)
		assert.FileExists(t, filepath.Join(dstDir, "f.txt"))
	}
}

// reportedModeFS reports mode for the foreign directory, whose real one
// has to let the test write to it.
type reportedModeFS struct {
	foreignDirFS

	mode fs.FileMode
}

type modeInfo struct {
	fs.FileInfo

	mode fs.FileMode
}

func (m modeInfo) Mode() fs.FileMode { return m.mode }

func (f *reportedModeFS) Stat(p string) (fs.FileInfo, error) {
	info, err := f.HostFS.Stat(p)
	if err != nil || p != f.foreign {
		return info, err
	}

	return modeInfo{FileInfo: info, mode: fs.ModeDir | f.mode}, nil
}

// stuckOpenFS lets a directory be opened and then refuses to close it, as
// a side whose connection went in between does.
type stuckOpenFS struct {
	transfer.HostFS
}

var errStuck = errors.New("planted chmod failure")

func (f stuckOpenFS) Chmod(p string, mode fs.FileMode) error {
	if mode&0o200 == 0 {
		return errStuck
	}

	return f.HostFS.Chmod(p, mode)
}

// TestADirectoryLeftOpenIsReportedBesideTheFailure checks a failed merge
// that could not close a directory either says both: what went wrong, and
// which directory is now more open than it was.
func TestADirectoryLeftOpenIsReportedBesideTheFailure(t *testing.T) {
	t.Parallel()

	srcDir, dstDir := lockedTree(t)
	src := failingOpenFS{failPath: filepath.Join(srcDir, "locked", "f.txt")}

	err := transfer.Copy(t.Context(), src, srcDir, stuckOpenFS{}, dstDir, invoke.TransferConfig{})
	require.ErrorIs(t, err, errPlanted, "the cause must survive")
	require.ErrorIs(t, err, errStuck, "the directory left open must be reported")
	assert.ErrorContains(t, err, filepath.Join(dstDir, "locked"), "and named")
}
