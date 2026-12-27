package docker

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// writePlaceFixture creates path's parents and writes content there.
func writePlaceFixture(t *testing.T, path, content string) {
	t.Helper()

	require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o755))
	require.NoError(t, os.WriteFile(path, []byte(content), 0o644))
}

func readPlaced(t *testing.T, path string) string {
	t.Helper()

	got, err := os.ReadFile(path)
	require.NoError(t, err)

	return string(got)
}

func TestPlaceArrivalMergesATreeIntoAnExistingDirectory(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	src := filepath.Join(dir, "staging", "arrived")
	writePlaceFixture(t, filepath.Join(src, "shared.txt"), "new")
	writePlaceFixture(t, filepath.Join(src, "sub", "added.txt"), "added")

	dst := filepath.Join(dir, "dest")
	writePlaceFixture(t, filepath.Join(dst, "shared.txt"), "old")
	writePlaceFixture(t, filepath.Join(dst, "keep.txt"), "kept")
	writePlaceFixture(t, filepath.Join(dst, "sub", "keep.txt"), "kept deep")

	require.NoError(t, placeArrival(t.Context(), src, dst))

	assert.Equal(t, "new", readPlaced(t, filepath.Join(dst, "shared.txt")), "a namesake is replaced")
	assert.Equal(t, "kept", readPlaced(t, filepath.Join(dst, "keep.txt")), "what only the destination held stays")
	assert.Equal(t, "kept deep", readPlaced(t, filepath.Join(dst, "sub", "keep.txt")), "and stays at depth")
	assert.Equal(t, "added", readPlaced(t, filepath.Join(dst, "sub", "added.txt")))
}

func TestPlaceArrivalReplacesAFileOrMovesIntoNothing(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()

	src := filepath.Join(dir, "staging", "file")
	writePlaceFixture(t, src, "new")

	dst := filepath.Join(dir, "file")
	writePlaceFixture(t, dst, "old")

	require.NoError(t, placeArrival(t.Context(), src, dst))
	assert.Equal(t, "new", readPlaced(t, dst), "a file replaces its namesake")

	tree := filepath.Join(dir, "staging", "tree")
	writePlaceFixture(t, filepath.Join(tree, "a.txt"), "a")

	require.NoError(t, placeArrival(t.Context(), tree, filepath.Join(dir, "fresh")))
	assert.Equal(t, "a", readPlaced(t, filepath.Join(dir, "fresh", "a.txt")), "a tree moves into a missing destination")
}

// TestPlaceArrivalRefusesToDeleteWhatStandsInTheWay checks a mismatch
// between what arrived and what is there is an error, never a deletion.
func TestPlaceArrivalRefusesToDeleteWhatStandsInTheWay(t *testing.T) {
	t.Parallel()

	t.Run("tree onto a file", func(t *testing.T) {
		t.Parallel()

		dir := t.TempDir()
		src := filepath.Join(dir, "staging", "tree")
		writePlaceFixture(t, filepath.Join(src, "a.txt"), "a")

		dst := filepath.Join(dir, "dest")
		writePlaceFixture(t, dst, "precious")

		require.Error(t, placeArrival(t.Context(), src, dst))
		assert.Equal(t, "precious", readPlaced(t, dst))
	})

	t.Run("file onto a directory", func(t *testing.T) {
		t.Parallel()

		dir := t.TempDir()
		src := filepath.Join(dir, "staging", "file")
		writePlaceFixture(t, src, "new")

		dst := filepath.Join(dir, "dest")
		writePlaceFixture(t, filepath.Join(dst, "keep.txt"), "precious")

		require.Error(t, placeArrival(t.Context(), src, dst))
		assert.Equal(t, "precious", readPlaced(t, filepath.Join(dst, "keep.txt")))
	})

	t.Run("tree through a linked child directory", func(t *testing.T) {
		t.Parallel()

		dir := t.TempDir()
		src := filepath.Join(dir, "staging", "tree")
		writePlaceFixture(t, filepath.Join(src, "sub", "a.txt"), "a")

		elsewhere := filepath.Join(dir, "elsewhere")
		require.NoError(t, os.Mkdir(elsewhere, 0o755))

		dst := filepath.Join(dir, "dest")
		require.NoError(t, os.Mkdir(dst, 0o755))
		require.NoError(t, os.Symlink(elsewhere, filepath.Join(dst, "sub")))

		require.ErrorContains(t, placeArrival(t.Context(), src, dst), "symbolic link")

		_, err := os.Stat(filepath.Join(elsewhere, "a.txt"))
		assert.True(t, os.IsNotExist(err), "nothing may be written through the link")
	})
}

// TestPlaceArrivalMergesIntoALinkedRoot checks the root itself may be a
// link to a directory, the ordinary way to point a stable name at a
// release, and is merged through.
func TestPlaceArrivalMergesIntoALinkedRoot(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	src := filepath.Join(dir, "staging", "tree")
	writePlaceFixture(t, filepath.Join(src, "a.txt"), "a")

	release := filepath.Join(dir, "release-1")
	writePlaceFixture(t, filepath.Join(release, "keep.txt"), "kept")

	current := filepath.Join(dir, "current")
	require.NoError(t, os.Symlink(release, current))

	require.NoError(t, placeArrival(t.Context(), src, current))
	assert.Equal(t, "a", readPlaced(t, filepath.Join(release, "a.txt")))
	assert.Equal(t, "kept", readPlaced(t, filepath.Join(release, "keep.txt")))
}

// TestPlaceArrivalMovesOutOfReadOnlyStaging checks a staged directory
// whose archive mode is read-only can still be emptied into place, and
// that the existing destination keeps a mode of its own.
func TestPlaceArrivalMovesOutOfReadOnlyStaging(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	src := filepath.Join(dir, "staging", "tree")
	writePlaceFixture(t, filepath.Join(src, "a.txt"), "a")
	require.NoError(t, os.Chmod(src, 0o555))

	dst := filepath.Join(dir, "dest")
	writePlaceFixture(t, filepath.Join(dst, "keep.txt"), "kept")

	t.Cleanup(func() {
		_ = os.Chmod(src, 0o755)
		_ = os.Chmod(dst, 0o755)
	})

	require.NoError(t, placeArrival(t.Context(), src, dst))
	assert.Equal(t, "a", readPlaced(t, filepath.Join(dst, "a.txt")))

	info, err := os.Stat(dst)
	require.NoError(t, err)
	assert.Equal(t, os.FileMode(0o755), info.Mode().Perm(), "the destination keeps its own mode")
}

// TestPlaceArrivalOpensAReadOnlyDestination checks an existing directory
// its owner cannot write to is merged into and closed again, whether the
// merge succeeds or fails part way.
func TestPlaceArrivalOpensAReadOnlyDestination(t *testing.T) {
	t.Parallel()

	for _, fails := range []bool{false, true} {
		dir := t.TempDir()
		src := filepath.Join(dir, "staging", "tree")
		writePlaceFixture(t, filepath.Join(src, "locked", "a.txt"), "new")

		locked := filepath.Join(dir, "dest", "locked")
		writePlaceFixture(t, filepath.Join(locked, "a.txt"), "old")

		if fails {
			// A directory where the tree has a file is refused.
			writePlaceFixture(t, filepath.Join(src, "locked", "b"), "b")
			require.NoError(t, os.Mkdir(filepath.Join(locked, "b"), 0o755))
		}

		require.NoError(t, os.Chmod(locked, 0o555))
		t.Cleanup(func() { _ = os.Chmod(locked, 0o755) })

		err := placeArrival(t.Context(), src, filepath.Join(dir, "dest"))
		assert.Equalf(t, fails, err != nil, "merge error: %v", err)
		assert.Equal(t, "new", readPlaced(t, filepath.Join(locked, "a.txt")))

		info, err := os.Stat(locked)
		require.NoError(t, err)
		assert.Equal(t, os.FileMode(0o555), info.Mode().Perm(), "the destination must be read-only again")
	}
}

// crossingRename stands in for a filesystem boundary: a rename out of
// the staging tree fails as one onto another filesystem does.
func crossingRename(staging string) func(from, to string) error {
	return func(from, to string) error {
		if strings.HasPrefix(from, staging) {
			return &os.LinkError{Op: "rename", Old: from, New: to, Err: syscall.EXDEV}
		}

		return os.Rename(from, to)
	}
}

// TestPlaceArrivalCrossesAFilesystemBoundary checks a merge that cannot
// rename out of staging copies instead, and leaves no temporary names
// behind it.
func TestPlaceArrivalCrossesAFilesystemBoundary(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	staging := filepath.Join(dir, "staging")
	src := filepath.Join(staging, "tree")
	writePlaceFixture(t, filepath.Join(src, "shared.txt"), "new")
	writePlaceFixture(t, filepath.Join(src, "fresh", "deep.txt"), "deep")
	require.NoError(t, os.Symlink("shared.txt", filepath.Join(src, "link.txt")))

	dst := filepath.Join(dir, "dest")
	writePlaceFixture(t, filepath.Join(dst, "shared.txt"), "old")
	writePlaceFixture(t, filepath.Join(dst, "keep.txt"), "kept")

	require.NoError(t, placer{rename: crossingRename(staging)}.arrive(t.Context(), src, dst))

	assert.Equal(t, "new", readPlaced(t, filepath.Join(dst, "shared.txt")))
	assert.Equal(t, "kept", readPlaced(t, filepath.Join(dst, "keep.txt")))
	assert.Equal(t, "deep", readPlaced(t, filepath.Join(dst, "fresh", "deep.txt")))

	link, err := os.Readlink(filepath.Join(dst, "link.txt"))
	require.NoError(t, err)
	assert.Equal(t, "shared.txt", link, "a link is copied as a link")

	entries, err := os.ReadDir(dst)
	require.NoError(t, err)

	for _, entry := range entries {
		assert.NotContains(t, entry.Name(), ".invoke-", "a temporary name was left behind")
	}
}

func TestPlaceArrivalStopsWhenCanceled(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	src := filepath.Join(dir, "staging", "tree")
	writePlaceFixture(t, filepath.Join(src, "a.txt"), "a")

	dst := filepath.Join(dir, "dest")
	writePlaceFixture(t, filepath.Join(dst, "keep.txt"), "kept")

	ctx, cancel := context.WithCancel(t.Context())
	cancel()

	require.ErrorIs(t, placeArrival(ctx, src, dst), context.Canceled)

	_, err := os.Stat(filepath.Join(dst, "a.txt"))
	assert.True(t, os.IsNotExist(err), "nothing lands once the merge is canceled")
}

// TestPlaceArrivalReportsADirectoryItCouldNotClose checks a merge that
// failed and then could not put a directory's mode back reports both.
func TestPlaceArrivalReportsADirectoryItCouldNotClose(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	src := filepath.Join(dir, "staging", "tree")
	writePlaceFixture(t, filepath.Join(src, "a.txt"), "a")

	dst := filepath.Join(dir, "dest")
	require.NoError(t, os.Mkdir(dst, 0o755))
	require.NoError(t, os.Chmod(dst, 0o555))

	planted := errors.New("planted rename failure")

	// The directory goes as the move into it fails, so there is nothing
	// left to put a mode on.
	err := placer{rename: func(string, string) error {
		require.NoError(t, os.Remove(dst))

		return planted
	}}.arrive(t.Context(), src, dst)

	require.ErrorIs(t, err, planted, "the cause must survive")
	require.ErrorIs(t, err, os.ErrNotExist, "the failure to restore the mode must be reported")
	assert.ErrorContains(t, err, dst)
}
