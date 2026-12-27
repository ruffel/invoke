package transfer_test

import (
	"io/fs"
	"os"
	"path/filepath"
	"strconv"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ruffel/invoke"
	"github.com/ruffel/invoke/internal/transfer"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// meetingFS holds each Mkdir and Symlink until as many as party have been
// under way at once, or patience runs out, and records the most that were.
type meetingFS struct {
	transfer.HostFS

	// root is the transfer's own directory, which has nothing to meet.
	root     string
	party    int32
	patience time.Duration
	inside   atomic.Int32
	most     atomic.Int32
}

func (f *meetingFS) Mkdir(p string) error {
	if p != f.root {
		defer f.meet()()
	}

	return f.HostFS.Mkdir(p)
}

func (f *meetingFS) Symlink(target, link string) error {
	defer f.meet()()

	return f.HostFS.Symlink(target, link)
}

func (f *meetingFS) meet() func() {
	f.inside.Add(1)

	for deadline := time.Now().Add(f.patience); ; time.Sleep(time.Millisecond) {
		here := f.inside.Load()

		for most := f.most.Load(); here > most && !f.most.CompareAndSwap(most, here); {
			most = f.most.Load()
		}

		if f.most.Load() >= f.party || time.Now().After(deadline) {
			return func() { f.inside.Add(-1) }
		}
	}
}

// TestDirectoriesAndLinksAreCopiedConcurrently checks the entries that
// carry no bytes overlap as files do, since over a slow link they cost the
// same round trips, and that a transfer asked to be sequential is.
func TestDirectoriesAndLinksAreCopiedConcurrently(t *testing.T) {
	t.Parallel()

	fixtures := map[string]func(p string) error{
		"directories": func(p string) error { return os.Mkdir(p, 0o755) },
		"links":       func(p string) error { return os.Symlink("nowhere", p) },
	}

	for name, create := range fixtures {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			src := t.TempDir()
			for i := range 4 {
				require.NoError(t, create(filepath.Join(src, strconv.Itoa(i))), "fixture")
			}

			overlapping := &meetingFS{root: t.TempDir(), party: 2, patience: 5 * time.Second}
			require.NoError(t, transfer.Copy(t.Context(), transfer.HostFS{}, src, overlapping, overlapping.root,
				invoke.NewTransferConfig(invoke.WithConcurrency(2))))
			assert.Greater(t, overlapping.most.Load(), int32(1), "they were copied one at a time")

			sequential := &meetingFS{root: t.TempDir(), party: 2, patience: 5 * time.Millisecond}
			require.NoError(t, transfer.Copy(t.Context(), transfer.HostFS{}, src, sequential, sequential.root,
				invoke.NewTransferConfig(invoke.WithConcurrency(1))))
			assert.Equal(t, int32(1), sequential.most.Load(), "WithConcurrency(1) must be sequential")
		})
	}
}

// TestDirectoriesKeepToTheLimit checks no more directories are walked at
// once than were asked for, counting the walk that starts from the root:
// the limit may be there to stay within what a server allows.
func TestDirectoriesKeepToTheLimit(t *testing.T) {
	t.Parallel()

	const limit = 3

	src := t.TempDir()
	for i := range 4 * limit {
		require.NoError(t, os.MkdirAll(filepath.Join(src, strconv.Itoa(i), "sub"), 0o755), "fixture")
	}

	dst := &meetingFS{root: t.TempDir(), party: limit + 1, patience: 20 * time.Millisecond}
	require.NoError(t, transfer.Copy(t.Context(), transfer.HostFS{}, src, dst, dst.root,
		invoke.NewTransferConfig(invoke.WithConcurrency(limit))))
	assert.Equal(t, int32(limit), dst.most.Load())
}

// TestAWideAndDeepTreeArrivesWhole checks a tree with far more directories
// than can be walked at once neither stalls nor loses anything, and that
// read-only directories at every level are closed after what is in them.
func TestAWideAndDeepTreeArrivesWhole(t *testing.T) {
	t.Parallel()

	const width, depth = 4, 4

	src, dst := t.TempDir(), filepath.Join(t.TempDir(), "out")

	unlock := func(root string) {
		_ = filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
			if err == nil && d.IsDir() {
				_ = os.Chmod(p, 0o700)
			}

			return nil
		})
	}

	t.Cleanup(func() { unlock(src); unlock(dst) })

	var plant func(dir string, level int)

	plant = func(dir string, level int) {
		require.NoError(t, os.WriteFile(filepath.Join(dir, "f"), []byte(dir), 0o600), "fixture")

		for i := range width {
			if level < depth {
				sub := filepath.Join(dir, strconv.Itoa(i))
				require.NoError(t, os.Mkdir(sub, 0o755), "fixture")
				plant(sub, level+1)
				require.NoError(t, os.Chmod(sub, 0o555), "fixture")
			}
		}
	}

	plant(src, 0)

	// Twice, since the second merges into the read-only directories the
	// first left.
	for range 2 {
		require.NoError(t, transfer.Copy(t.Context(), transfer.HostFS{}, src, transfer.HostFS{}, dst,
			invoke.NewTransferConfig(invoke.WithConcurrency(3))))
	}

	require.NoError(t, filepath.WalkDir(src, func(p string, d fs.DirEntry, err error) error {
		require.NoError(t, err)

		rel, err := filepath.Rel(src, p)
		require.NoError(t, err)

		if rel == "." {
			return nil
		}

		info, err := os.Stat(filepath.Join(dst, rel))
		require.NoErrorf(t, err, "%s did not arrive", rel)

		if d.IsDir() {
			assert.Equalf(t, fs.FileMode(0o555), info.Mode().Perm(), "%s was left open", rel)

			return nil
		}

		got, err := os.ReadFile(filepath.Join(dst, rel))
		require.NoError(t, err)
		assert.Equalf(t, filepath.Dir(p), string(got), "%s has another file's content", rel)

		return nil
	}))
}

// TestAFailureInADirectoryWalkedBesideOthersIsReported checks a failure
// met away from the root's own walk still fails the transfer, as itself.
func TestAFailureInADirectoryWalkedBesideOthersIsReported(t *testing.T) {
	t.Parallel()

	src, dst := t.TempDir(), t.TempDir()

	for i := range 6 {
		require.NoError(t, os.MkdirAll(filepath.Join(src, strconv.Itoa(i), "sub"), 0o755), "fixture")
	}

	// A file stands where the tree has a directory.
	require.NoError(t, os.Mkdir(filepath.Join(dst, "3"), 0o755), "fixture")
	require.NoError(t, os.WriteFile(filepath.Join(dst, "3", "sub"), nil, 0o600), "fixture")

	err := transfer.Copy(t.Context(), transfer.HostFS{}, src, transfer.HostFS{}, dst,
		invoke.NewTransferConfig(invoke.WithConcurrency(4)))
	require.ErrorIs(t, err, fs.ErrExist)
	assert.ErrorContains(t, err, filepath.Join(dst, "3", "sub"))
}
