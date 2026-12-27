package invoketest

import (
	"context"
	"crypto/rand"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"

	"github.com/ruffel/invoke"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const (
	fixtureMode  = fs.FileMode(0o640)
	overrideMode = fs.FileMode(0o600)

	// concurrentCopyWorkers is the worker count the concurrency
	// contracts request: enough that interleaving has room to happen.
	concurrentCopyWorkers = 4

	// concurrentTreeDirs and concurrentTreeFiles shape the concurrency
	// contract's source tree; concurrentSizeStep spreads the file sizes
	// so every file's content and length are distinct.
	concurrentTreeDirs  = 3
	concurrentTreeFiles = 8
	concurrentSizeStep  = 128

	// sequentialFileBytes makes each file big enough to report progress
	// more than once, so interleaving has room to show if it happens.
	sequentialFileBytes = 96 << 10

	// bigFileBytes is large enough that a canceled transfer is provably
	// mid-flight when its progress callback fires.
	bigFileBytes = 1 << 20
)

// binaryTail returns bytes appended after the 0-255 ramp in the
// binary-fidelity fixture: a NUL, a high byte, a newline, and a trailing
// NUL.
func binaryTail() []byte {
	return []byte{0x00, 0xFF, '\n', 0x00}
}

func transferContracts() []TestCase {
	return []TestCase{
		transferRoundTrip(),
		transferBinaryContentSurvives(),
		transferModeOverride(),
		transferModeOverrideIsFilesOnly(),
		transferFailurePreservesDestination(),
		transferCancelPreservesDestination(),
		transferCancelPreservesTreeDestination(),
		transferDownloadCancelPreservesDestination(),
		transferTreeCreatesParents(),
		transferTreeMergesIntoExisting(),
		existingDirectoriesKeepTheirModes(),
		readOnlyDirectoriesAreMergedInto(),
		transferEmptyFilesAndDirs(),
		transferSymlinksPreserve(),
		linkedSourceIsFollowed(),
		danglingLinkedSourceDoesNotExist(),
		lookalikeNamesSurvive(),
		transferSymlinkUnsupportedErrors(),
		transferSymlinkFollowCopiesContent(),
		transferFollowRejectsEscapes(),
		transferSpecialFiles(),
		transferProgressTotals(),
		emptyFilesReportProgress(),
		transferConcurrentCopiesDeliverTheTree(),
		transferConcurrencyOneIsSequential(),
		transferSamePathPreservesSource(),
		transferCanceledBeforeStartDoesNothing(),
		destinationEndingInSeparatorIsRefused(),
	}
}

// transferSamePathPreservesSource pins the closing half of the atomicity
// promise: a transfer whose source and destination are one file must not
// destroy the source it is reading.
//
// Where the two sides share a filesystem — the local target, the fake —
// the overlap guard refuses it. Where they cannot alias, the atomic
// temp-and-rename delivery keeps the source intact regardless. Either way
// the file must survive, which is the legacy failure this forbids: the
// destination was opened truncating while the source was still open,
// leaving zero bytes and no error.
func transferSamePathPreservesSource() TestCase {
	return TestCase{
		Category:    CategoryTransfer,
		Name:        "same-path-preserves-source",
		Description: "A transfer whose source and destination are the same file preserves the source rather than truncating it",
		Run: func(t T, env invoke.Environment) {
			src := writeHostFixture(t, t.TempDir(), "precious.txt", "PRECIOUS DATA")

			// Rejected or delivered, it must not destroy what it reads.
			_ = env.Upload(t.Context(), src, src)

			assert.Equal(t, "PRECIOUS DATA", readHostFile(t, src),
				"a same-path transfer destroyed the source it was reading")
		},
	}
}

// transferSymlinkUnsupportedErrors is the undeclared half of the symlink
// capability, the mirror of tty/unsupported-errors: a target that does not
// declare link preservation must refuse a tree that carries one, wrapping
// ErrNotSupported, rather than dropping the link and reporting success.
func transferSymlinkUnsupportedErrors() TestCase {
	return TestCase{
		Category:    CategoryTransfer,
		Name:        "symlink-unsupported-errors",
		Description: "Without the SymlinkPreserve capability, a transfer carrying a symlink fails wrapping ErrNotSupported instead of dropping it",
		Gate: func(caps invoke.Capabilities) (bool, string) {
			return !caps.SymlinkPreserve, "target declares symlink preservation; transfer/symlinks-preserve covers it"
		},
		Run: func(t T, env invoke.Environment) {
			srcDir := t.TempDir()
			writeHostFixture(t, srcDir, "real.txt", "real")
			require.NoError(t, os.Symlink("real.txt", filepath.Join(srcDir, "link.txt")), "symlink")

			remote := "/tmp/invoke-xfer-" + rand.Text()
			defer cleanupTargetPath(t, env, remote)

			err := env.Upload(t.Context(), srcDir, remote)
			require.Error(t, err,
				"a transfer carrying a symlink to a target that cannot preserve links reported success")

			assert.ErrorIs(t, err, invoke.ErrNotSupported)
		},
	}
}

func transferCanceledBeforeStartDoesNothing() TestCase {
	return TestCase{
		Category:    CategoryTransfer,
		Name:        "canceled-before-start-does-nothing",
		Description: "A transfer whose context is already canceled fails without creating anything, even for an empty source",
		Run: func(t T, env invoke.Environment) {
			// An empty directory is the case that slips through a
			// per-entry cancellation check: there are no entries.
			srcDir := t.TempDir()

			ctx, cancel := context.WithCancel(t.Context())
			cancel()

			remote := "/tmp/invoke-xfer-" + rand.Text()
			defer cleanupTargetPath(t, env, remote)

			assert.ErrorIs(t, env.Upload(ctx, srcDir, remote), context.Canceled,
				"an already-canceled transfer must fail with the context's own error")

			assert.Falsef(t, targetProbe(t, env, "test -e "+shellQuote(remote)),
				"a canceled transfer created %q; it must not touch the destination", remote)
		},
	}
}

func transferBinaryContentSurvives() TestCase {
	return TestCase{
		Category:    CategoryTransfer,
		Name:        "binary-content-survives",
		Description: "Arbitrary bytes, including NUL and high bytes, round-trip through a transfer unchanged",
		Run: func(t T, env invoke.Environment) {
			// A spread of bytes that trips text-mode or C-string
			// assumptions: a full 0-255 ramp, then a NUL-bracketed tail.
			const rampSize = 256

			payload := make([]byte, 0, rampSize+len(binaryTail()))
			for b := range rampSize {
				payload = append(payload, byte(b))
			}

			payload = append(payload, binaryTail()...)

			src := filepath.Join(t.TempDir(), "blob.bin")
			require.NoError(t, os.WriteFile(src, payload, 0o600), "writing binary fixture")

			remote := "/tmp/invoke-xfer-" + rand.Text()
			defer cleanupTargetPath(t, env, remote)

			require.NoError(t, env.Upload(t.Context(), src, remote), "Upload")

			back := filepath.Join(t.TempDir(), "back.bin")
			require.NoError(t, env.Download(t.Context(), remote, back), "Download")

			got, err := os.ReadFile(back)
			require.NoError(t, err, "reading round-tripped blob")

			assert.Equal(t, payload, got, "binary content changed in transit")
		},
	}
}

func transferDownloadCancelPreservesDestination() TestCase {
	return TestCase{
		Category:    CategoryTransfer,
		Name:        "download-cancel-preserves-destination",
		Description: "A download canceled mid-flight errors and leaves an existing local destination intact",
		Run: func(t T, env invoke.Environment) {
			// Seed a large file on the target, and a precious local
			// destination the canceled download must not corrupt.
			srcDir := t.TempDir()
			big := writeHostFixture(t, srcDir, "big.bin", strings.Repeat("y", bigFileBytes))
			remote := "/tmp/invoke-xfer-" + rand.Text()

			defer cleanupTargetPath(t, env, remote)

			require.NoError(t, env.Upload(t.Context(), big, remote), "seeding Upload")

			dstDir := t.TempDir()
			dst := writeHostFixture(t, dstDir, "dst.bin", "precious local destination")

			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()

			err := env.Download(ctx, remote, dst, invoke.WithProgress(func(_ invoke.TransferProgress) {
				cancel()
			}))
			require.Error(t, err, "canceled Download reported success")

			assert.ErrorIs(t, err, context.Canceled)

			assert.Equal(t, "precious local destination", readHostFile(t, dst),
				"the local destination changed after a canceled download; atomicity was violated")
		},
	}
}

func transferEmptyFilesAndDirs() TestCase {
	return TestCase{
		Category:    CategoryTransfer,
		Name:        "empty-files-and-dirs",
		Description: "Zero-byte files and empty directories survive a directory transfer",
		Run: func(t T, env invoke.Environment) {
			srcDir := t.TempDir()
			writeHostFixture(t, srcDir, "empty.txt", "")

			emptyDir := filepath.Join(srcDir, "hollow")
			require.NoError(t, os.Mkdir(emptyDir, 0o750), "mkdir")

			remote := "/tmp/invoke-xfer-" + rand.Text()
			defer cleanupTargetPath(t, env, remote)

			require.NoError(t, env.Upload(t.Context(), srcDir, remote), "Upload")

			assert.True(t, targetProbe(t, env, "test -d "+shellQuote(remote+"/hollow")),
				"empty directory did not survive the transfer")

			local := downloadBack(t, env, remote)
			assert.Empty(t, readHostFile(t, filepath.Join(local, "empty.txt")),
				"a zero-byte file must round-trip as empty")
		},
	}
}

func transferSymlinkFollowCopiesContent() TestCase {
	return TestCase{
		Category:    CategoryTransfer,
		Name:        "symlink-follow-copies-content",
		Description: "SymlinkFollow replaces an in-root link with its target's content, not a link and not nothing",
		Run: func(t T, env invoke.Environment) {
			srcDir := t.TempDir()
			writeHostFixture(t, srcDir, "real.txt", "followed content")

			require.NoError(t, os.Symlink("real.txt", filepath.Join(srcDir, "link.txt")), "symlink")

			remote := "/tmp/invoke-xfer-" + rand.Text()
			defer cleanupTargetPath(t, env, remote)

			require.NoError(t,
				env.Upload(t.Context(), srcDir, remote, invoke.WithSymlinks(invoke.SymlinkFollow)), "Upload")

			// On the target, the link path must be a regular file whose
			// content matches the target — not a symlink, not missing.
			linkPath := shellQuote(remote + "/link.txt")
			assert.True(t, targetProbe(t, env, "test -f "+linkPath+" && test ! -L "+linkPath),
				"followed link is not a regular file on the target")

			local := downloadBack(t, env, remote)
			assert.Equal(t, "followed content", readHostFile(t, filepath.Join(local, "link.txt")),
				"a followed link must carry the target's content")
		},
	}
}

// writeHostFixture creates a host-side file with content at fixtureMode,
// applied explicitly so umask cannot interfere.
func writeHostFixture(t T, dir, name, content string) string {
	t.Helper()

	path := filepath.Join(dir, name)
	require.NoErrorf(t, os.WriteFile(path, []byte(content), fixtureMode), "writing fixture %q", path)
	require.NoErrorf(t, os.Chmod(path, fixtureMode), "chmod fixture %q", path)

	return path
}

// downloadBack fetches a target path into a fresh host location and
// returns that location.
func downloadBack(t T, env invoke.Environment, remote string) string {
	t.Helper()

	local := filepath.Join(t.TempDir(), "downloaded")
	require.NoErrorf(t, env.Download(t.Context(), remote, local), "Download(%q)", remote)

	return local
}

// readHostFile reads a host-side file or fails the contract.
func readHostFile(t T, path string) string {
	t.Helper()

	content, err := os.ReadFile(path)
	require.NoErrorf(t, err, "reading %q", path)

	return string(content)
}

// probeTargetMode checks a target path's permission bits via the target's
// own tools, so upload modes are verified independently of download
// behavior.
func probeTargetMode(t T, env invoke.Environment, path string, mode fs.FileMode) bool {
	t.Helper()

	probe := "test -n \"$(find " + shellQuote(path) + " -maxdepth 0 -perm " + octal(mode) + ")\""

	return targetProbe(t, env, probe)
}

// octal renders a file mode as a four-digit octal literal for find -perm.
func octal(mode fs.FileMode) string {
	const octalBase = 8

	s := "0000" + strconv.FormatInt(int64(mode.Perm()), octalBase)

	return s[len(s)-4:]
}

func transferRoundTrip() TestCase {
	return TestCase{
		Category:    CategoryTransfer,
		Name:        "roundtrip-preserves-content-and-mode",
		Description: "An uploaded file arrives intact with its mode preserved, verified on the target and by download",
		Run: func(t T, env invoke.Environment) {
			src := writeHostFixture(t, t.TempDir(), "src.txt", "payload")
			remote := "/tmp/invoke-xfer-" + rand.Text()

			defer cleanupTargetPath(t, env, remote)

			require.NoError(t, env.Upload(t.Context(), src, remote), "Upload")

			assert.Truef(t, probeTargetMode(t, env, remote, fixtureMode),
				"target mode is not %v; upload must preserve the source mode umask-proof", fixtureMode)

			local := downloadBack(t, env, remote)
			assert.Equal(t, "payload", readHostFile(t, local))
		},
	}
}

func transferModeOverride() TestCase {
	return TestCase{
		Category:    CategoryTransfer,
		Name:        "mode-override-applies-on-overwrite",
		Description: "WithMode forces the destination mode even when the destination already exists",
		Run: func(t T, env invoke.Environment) {
			dir := t.TempDir()
			first := writeHostFixture(t, dir, "first.txt", "old content")
			second := writeHostFixture(t, dir, "second.txt", "new content")
			remote := "/tmp/invoke-xfer-" + rand.Text()

			defer cleanupTargetPath(t, env, remote)

			require.NoError(t, env.Upload(t.Context(), first, remote), "first Upload")
			require.NoError(t,
				env.Upload(t.Context(), second, remote, invoke.WithMode(overrideMode)), "second Upload")

			assert.Truef(t, probeTargetMode(t, env, remote, overrideMode),
				"target mode is not %v; WithMode must apply on overwrite", overrideMode)

			assert.Equal(t, "new content", readHostFile(t, downloadBack(t, env, remote)),
				"the overwriting upload's content must win")
		},
	}
}

// transferModeOverrideIsFilesOnly pins which entries a mode override
// touches. WithMode's contract is about files; a directory keeps its
// own permissions. A provider that forces directories too produces a
// different tree from the same call as every other provider — a
// difference invisible until something permission-sensitive meets it.
func transferModeOverrideIsFilesOnly() TestCase {
	return TestCase{
		Category:    CategoryTransfer,
		Name:        "mode-override-is-files-only",
		Description: "WithMode forces file modes and leaves directory modes alone, in both transfer directions",
		Run: func(t T, env invoke.Environment) {
			const dirMode = fs.FileMode(0o750)

			src := t.TempDir()
			sub := filepath.Join(src, "sub")
			require.NoError(t, os.Mkdir(sub, dirMode), "fixture dir")
			require.NoError(t, os.Chmod(sub, dirMode), "fixture dir mode, umask-proof")
			writeHostFixture(t, sub, "leaf.txt", "content")

			remote := "/tmp/invoke-xfer-" + rand.Text()

			defer cleanupTargetPath(t, env, remote)

			require.NoError(t, env.Upload(t.Context(), src, remote, invoke.WithMode(overrideMode)), "Upload")

			assert.Truef(t, probeTargetMode(t, env, remote+"/sub/leaf.txt", overrideMode),
				"uploaded file mode is not %v; WithMode must force file modes", overrideMode)
			assert.Truef(t, probeTargetMode(t, env, remote+"/sub", dirMode),
				"uploaded directory mode is not %v; WithMode must leave directory modes alone", dirMode)

			back := filepath.Join(t.TempDir(), "back")
			require.NoError(t, env.Download(t.Context(), remote, back, invoke.WithMode(overrideMode)), "Download")

			leaf, err := os.Stat(filepath.Join(back, "sub", "leaf.txt"))
			require.NoError(t, err, "downloaded file")
			assert.Equal(t, overrideMode, leaf.Mode().Perm(),
				"downloaded file mode; WithMode must force file modes")

			subInfo, err := os.Stat(filepath.Join(back, "sub"))
			require.NoError(t, err, "downloaded directory")
			assert.Equal(t, dirMode, subInfo.Mode().Perm(),
				"downloaded directory mode; WithMode must leave directory modes alone")
		},
	}
}

func transferFailurePreservesDestination() TestCase {
	return TestCase{
		Category:    CategoryTransfer,
		Name:        "failure-preserves-destination",
		Description: "A failed transfer leaves an existing destination byte-for-byte intact",
		Run: func(t T, env invoke.Environment) {
			dir := t.TempDir()
			good := writeHostFixture(t, dir, "good.txt", "precious destination")
			unreadable := writeHostFixture(t, dir, "unreadable.txt", "never seen")
			remote := "/tmp/invoke-xfer-" + rand.Text()

			defer cleanupTargetPath(t, env, remote)

			require.NoError(t, env.Upload(t.Context(), good, remote), "seeding Upload")
			require.NoError(t, os.Chmod(unreadable, 0), "chmod")

			require.Error(t, env.Upload(t.Context(), unreadable, remote),
				"uploading an unreadable source succeeded, want an error")

			assert.Equal(t, "precious destination", readHostFile(t, downloadBack(t, env, remote)),
				"the destination changed after a failed transfer; atomicity was violated")
		},
	}
}

func transferCancelPreservesDestination() TestCase {
	return TestCase{
		Category:    CategoryTransfer,
		Name:        "cancel-preserves-destination",
		Description: "A transfer canceled mid-flight errors with ctx.Err(), leaves the destination intact, and leaves nothing else behind",
		Run: func(t T, env invoke.Environment) {
			dir := t.TempDir()
			good := writeHostFixture(t, dir, "good.txt", "precious destination")
			big := writeHostFixture(t, dir, "big.bin", strings.Repeat("x", bigFileBytes))

			// The destination gets a directory of its own, so whatever a
			// canceled transfer leaves beside it can be listed.
			remoteDir := "/tmp/invoke-xfer-" + rand.Text()
			remote := remoteDir + "/dst.bin"

			defer cleanupTargetPath(t, env, remoteDir)

			require.NoError(t, env.Upload(t.Context(), good, remote), "seeding Upload")

			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()

			err := env.Upload(ctx, big, remote, invoke.WithProgress(func(_ invoke.TransferProgress) {
				cancel()
			}))
			require.Error(t, err, "canceled Upload reported success")

			assert.ErrorIs(t, err, context.Canceled)

			back := downloadBack(t, env, remoteDir)

			assert.Equal(t, "precious destination", readHostFile(t, filepath.Join(back, "dst.bin")),
				"the destination changed after a canceled transfer; atomicity was violated")

			entries, err := os.ReadDir(back)
			require.NoError(t, err, "listing the destination's directory")

			for _, entry := range entries {
				assert.Equalf(t, "dst.bin", entry.Name(),
					"%q: a canceled transfer left a file beside its destination; a temp file, most likely", entry.Name())
			}
		},
	}
}

// transferCancelPreservesTreeDestination is the tree-shaped twin of
// cancel-preserves-destination, run on a worker pool: several files are
// in flight when the cancel lands, and the transfer must report it even
// though the walk itself had already finished.
func transferCancelPreservesTreeDestination() TestCase {
	return TestCase{
		Category:    CategoryTransfer,
		Name:        "cancel-preserves-tree-destination",
		Description: "A concurrent tree upload canceled mid-flight errors with ctx.Err() and leaves only whole files behind",
		Run: func(t T, env invoke.Environment) {
			srcDir := t.TempDir()
			want := map[string]string{}

			for i := range concurrentCopyWorkers {
				name := fmt.Sprintf("f%d.bin", i)
				content := strings.Repeat(string(rune('a'+i)), bigFileBytes)

				writeHostFixture(t, srcDir, name, content)

				want[name] = content
			}

			remote := "/tmp/invoke-xfer-" + rand.Text()
			defer cleanupTargetPath(t, env, remote)

			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()

			// Cancel only once every file has reported progress. On a
			// provider that copies files concurrently that means the
			// last one has been handed to a worker, so the walk has
			// nothing left to submit and cannot report the
			// cancellation on the transfer's behalf: reporting it is
			// left to the machinery that owns the in-flight copies,
			// which is what this contract is here to check. Canceling
			// on the first event instead leaves that to timing.
			var (
				mu    sync.Mutex
				begun = map[string]bool{}
			)

			err := env.Upload(ctx, srcDir, remote,
				invoke.WithConcurrency(concurrentCopyWorkers),
				invoke.WithProgress(func(p invoke.TransferProgress) {
					mu.Lock()

					begun[p.Path] = true
					all := len(begun) == len(want)

					mu.Unlock()

					if all {
						cancel()
					}
				}))
			require.Error(t, err, "canceled tree Upload reported success")

			assert.ErrorIs(t, err, context.Canceled)

			// A provider may land a whole file before it observes the
			// cancel, so the destination need not be empty; but nothing
			// there may be torn, and no temp file may be left behind.
			if !targetProbe(t, env, "test -d "+shellQuote(remote)) {
				return
			}

			back := filepath.Join(t.TempDir(), "back")
			require.NoError(t, env.Download(t.Context(), remote, back), "reading the destination back")

			entries, err := os.ReadDir(back)
			require.NoError(t, err, "listing the destination")

			for _, entry := range entries {
				name := entry.Name()

				content, known := want[name]
				require.Truef(t, known,
					"%q: a canceled transfer left a file the source does not have; a temp file, most likely", name)

				assert.Equalf(t, content, readHostFile(t, filepath.Join(back, name)),
					"%q: a file at the destination must be whole, not torn", name)
			}
		},
	}
}

func transferTreeCreatesParents() TestCase {
	return TestCase{
		Category:    CategoryTransfer,
		Name:        "tree-roundtrip-creates-parents",
		Description: "Directory trees transfer whole, creating missing destination parents",
		Run: func(t T, env invoke.Environment) {
			srcDir := t.TempDir()
			writeHostFixture(t, srcDir, "top.txt", "top")

			nested := filepath.Join(srcDir, "nested")
			require.NoError(t, os.Mkdir(nested, 0o700), "mkdir")

			// os.Mkdir is umask-subject; pin the intended dir mode.
			require.NoError(t, os.Chmod(nested, 0o700), "chmod")

			writeHostFixture(t, nested, "deep.txt", "deep")

			base := "/tmp/invoke-xfer-" + rand.Text()
			remote := base + "/made/parents/tree"

			defer cleanupTargetPath(t, env, base)

			require.NoError(t, env.Upload(t.Context(), srcDir, remote), "Upload")

			// The nested directory's own mode must survive the upload,
			// verified on the target rather than through a download.
			assert.True(t, probeTargetMode(t, env, remote+"/nested", 0o700),
				"nested directory mode was not preserved on the target")

			local := downloadBack(t, env, remote)

			assert.Equal(t, "top", readHostFile(t, filepath.Join(local, "top.txt")))
			assert.Equal(t, "deep", readHostFile(t, filepath.Join(local, "nested", "deep.txt")),
				"nested content must survive the round trip")
		},
	}
}

// linkPolicies is every symlink policy, for a contract that must hold
// whichever is in force.
//
//nolint:gochecknoglobals // A fixed table of the exported policies.
var linkPolicies = map[string]invoke.SymlinkPolicy{
	"preserve": invoke.SymlinkPreserve,
	"follow":   invoke.SymlinkFollow,
	"skip":     invoke.SymlinkSkip,
}

func linkedSourceIsFollowed() TestCase {
	return TestCase{
		Category: CategoryTransfer,
		Name:     "linked-source-is-followed",
		Description: "A transfer's source that is itself a symbolic link sends what it leads to, a file or a tree, " +
			"in both directions and whatever the symlink policy",
		Gate: func(caps invoke.Capabilities) (bool, string) {
			return caps.SymlinkPreserve, seedingNeedsSymlinks
		},
		Run: func(t T, env invoke.Environment) {
			srcDir := t.TempDir()
			require.NoError(t, os.Mkdir(filepath.Join(srcDir, "release-7"), 0o755), "mkdir")
			writeHostFixture(t, filepath.Join(srcDir, "release-7"), "app.txt", "release 7")
			writeHostFixture(t, srcDir, "app-7.txt", "file 7")
			require.NoError(t, os.Symlink("release-7", filepath.Join(srcDir, "current")), "symlink")
			require.NoError(t, os.Symlink("app-7.txt", filepath.Join(srcDir, "app.txt")), "symlink")

			remote := "/tmp/invoke-xfer-" + rand.Text()
			defer cleanupTargetPath(t, env, remote)

			// The links travel as links, so the target has them to be named.
			require.NoError(t, env.Upload(t.Context(), srcDir, remote+"/seed"), "seeding Upload")

			for name, policy := range linkPolicies {
				opt := invoke.WithSymlinks(policy)

				require.NoErrorf(t, env.Upload(t.Context(), filepath.Join(srcDir, "current"), remote+"/up-tree-"+name, opt),
					"uploading a linked tree under %s", name)
				require.NoErrorf(t, env.Upload(t.Context(), filepath.Join(srcDir, "app.txt"), remote+"/up-file-"+name, opt),
					"uploading a linked file under %s", name)

				local := t.TempDir()

				require.NoErrorf(t, env.Download(t.Context(), remote+"/up-tree-"+name, filepath.Join(local, "up-tree")),
					"reading back the uploaded tree under %s", name)
				require.NoErrorf(t, env.Download(t.Context(), remote+"/up-file-"+name, filepath.Join(local, "up-file")),
					"reading back the uploaded file under %s", name)
				require.NoErrorf(t, env.Download(t.Context(), remote+"/seed/current", filepath.Join(local, "down-tree"), opt),
					"downloading a linked tree under %s", name)
				require.NoErrorf(t, env.Download(t.Context(), remote+"/seed/app.txt", filepath.Join(local, "down-file"), opt),
					"downloading a linked file under %s", name)

				for _, arrived := range []struct{ path, want string }{
					{"up-tree/app.txt", "release 7"},
					{"up-file", "file 7"},
					{"down-tree/app.txt", "release 7"},
					{"down-file", "file 7"},
				} {
					assertArrivedWhole(t, local, arrived.path, arrived.want, name)
				}
			}
		},
	}
}

func danglingLinkedSourceDoesNotExist() TestCase {
	return TestCase{
		Category: CategoryTransfer,
		Name:     "dangling-linked-source-does-not-exist",
		Description: "A transfer's source that is a link to nothing fails matching fs.ErrNotExist, in both directions " +
			"and whatever the symlink policy, and leaves an existing destination as it was",
		Gate: func(caps invoke.Capabilities) (bool, string) {
			return caps.SymlinkPreserve, seedingNeedsSymlinks
		},
		Run: func(t T, env invoke.Environment) {
			srcDir := t.TempDir()
			require.NoError(t, os.Symlink("nowhere", filepath.Join(srcDir, "gone")), "symlink")

			remote := "/tmp/invoke-xfer-" + rand.Text()
			defer cleanupTargetPath(t, env, remote)

			// The link travels as a link, so the target has one to be named.
			require.NoError(t, env.Upload(t.Context(), srcDir, remote+"/seed"), "seeding Upload")

			existing := writeHostFixture(t, t.TempDir(), "existing.txt", "untouched")

			for name, policy := range linkPolicies {
				opt := invoke.WithSymlinks(policy)
				up := remote + "/up-" + name

				require.NoErrorf(t, env.Upload(t.Context(), existing, up), "seeding the destination under %s", name)

				err := env.Upload(t.Context(), filepath.Join(srcDir, "gone"), up, opt)
				assert.ErrorIsf(t, err, fs.ErrNotExist, "uploading a link to nothing under %s", name)

				local := filepath.Join(t.TempDir(), "readback")
				if assert.NoErrorf(t, env.Download(t.Context(), up, local), "reading back the destination under %s", name) {
					assert.Equalf(t, "untouched", readHostFile(t, local), "the Upload destination changed under %s", name)
				}

				err = env.Download(t.Context(), remote+"/seed/gone", existing, opt)
				assert.ErrorIsf(t, err, fs.ErrNotExist, "downloading a link to nothing under %s", name)
				assert.Equalf(t, "untouched", readHostFile(t, existing), "the Download destination changed under %s", name)
			}
		},
	}
}

func lookalikeNamesSurvive() TestCase {
	return TestCase{
		Category: CategoryTransfer,
		Name:     "lookalike-names-survive",
		Description: "A tree's files arrive whatever they are called, in both directions, " +
			"including names like the ones a transfer gives its own temporary entries",
		Gate: func(caps invoke.Capabilities) (bool, string) {
			return caps.SymlinkPreserve, "the tree carries a link, which needs symlink preservation"
		},
		Run: func(t T, env invoke.Environment) {
			srcDir := t.TempDir()
			writeHostFixture(t, srcDir, "real.txt", "real")
			require.NoError(t, os.Symlink("real.txt", filepath.Join(srcDir, "link.txt")), "symlink")

			// Named as a transfer once named the temporary link it put
			// link.txt in place through, and removed whatever it found there.
			writeHostFixture(t, srcDir, ".invoke-link-link.txt.tmp", "the caller's own")

			remote := "/tmp/invoke-xfer-" + rand.Text()
			defer cleanupTargetPath(t, env, remote)

			require.NoError(t, env.Upload(t.Context(), srcDir, remote), "Upload")

			local := filepath.Join(t.TempDir(), "downloaded")
			require.NoError(t, env.Download(t.Context(), remote, local), "Download")

			if content, err := os.ReadFile(filepath.Join(local, ".invoke-link-link.txt.tmp")); assert.NoError(t, err,
				"a file named like a temporary link was lost in transit") {
				assert.Equal(t, "the caller's own", string(content))
			}

			linkTarget, err := os.Readlink(filepath.Join(local, "link.txt"))
			assert.NoError(t, err, "link.txt must arrive as a link")
			assert.Equal(t, "real.txt", linkTarget)
		},
	}
}

// assertArrivedWhole checks rel arrived under local as content rather than
// as a link, at the top of what was transferred and at rel itself.
func assertArrivedWhole(t T, local, rel, want, policy string) {
	t.Helper()

	top := filepath.Join(local, strings.Split(rel, "/")[0])

	if info, err := os.Lstat(top); assert.NoErrorf(t, err, "%s under %s did not arrive", rel, policy) {
		assert.Zerof(t, info.Mode()&os.ModeSymlink, "%s under %s arrived as a link, not what the link leads to", rel, policy)
	}

	if content, err := os.ReadFile(filepath.Join(local, rel)); assert.NoErrorf(t, err, "%s under %s did not arrive", rel, policy) {
		assert.Equalf(t, want, string(content), "%s under %s", rel, policy)
	}
}

func destinationEndingInSeparatorIsRefused() TestCase {
	return TestCase{
		Category: CategoryTransfer,
		Name:     "destination-ending-in-separator-is-refused",
		Description: "A destination ending in a separator is refused in both directions, and nothing is created: " +
			"\"into this directory\" and \"as this name\" are different transfers",
		Run: func(t T, env invoke.Environment) {
			src := writeHostFixture(t, t.TempDir(), "payload.txt", "payload")

			remote := "/tmp/invoke-xfer-" + rand.Text()
			defer cleanupTargetPath(t, env, remote)

			require.NoError(t, env.Upload(t.Context(), src, remote+"/payload.txt"), "seeding Upload")

			assert.Error(t, env.Upload(t.Context(), src, remote+"/uploads/"),
				"an Upload to a destination ending in a separator succeeded")
			assert.ErrorIs(t, env.Download(t.Context(), remote+"/uploads", filepath.Join(t.TempDir(), "probe")), fs.ErrNotExist,
				"a refused Upload created something at the destination")

			local := t.TempDir()

			assert.Error(t, env.Download(t.Context(), remote+"/payload.txt", filepath.Join(local, "downloads")+"/"),
				"a Download to a destination ending in a separator succeeded")
			assert.NoFileExists(t, filepath.Join(local, "downloads"), "a refused Download created something at the destination")
		},
	}
}

func transferSymlinksPreserve() TestCase {
	return TestCase{
		Category:    CategoryTransfer,
		Name:        "symlinks-preserve",
		Description: "Symbolic links, dangling ones included, survive transfers as links by default",
		Gate: func(caps invoke.Capabilities) (bool, string) {
			return caps.SymlinkPreserve, "target does not declare symlink preservation"
		},
		Run: func(t T, env invoke.Environment) {
			srcDir := t.TempDir()
			writeHostFixture(t, srcDir, "real.txt", "real")

			require.NoError(t, os.Symlink("real.txt", filepath.Join(srcDir, "link.txt")), "symlink")
			require.NoError(t, os.Symlink("gone", filepath.Join(srcDir, "dangling.txt")), "symlink")

			remote := "/tmp/invoke-xfer-" + rand.Text()
			defer cleanupTargetPath(t, env, remote)

			require.NoError(t, env.Upload(t.Context(), srcDir, remote), "Upload")

			local := downloadBack(t, env, remote)

			linkTarget, linkErr := os.Readlink(filepath.Join(local, "link.txt"))
			assert.NoError(t, linkErr, "link.txt must survive as a link")
			assert.Equal(t, "real.txt", linkTarget, "link.txt must be preserved as a link to real.txt")

			danglingTarget, danglingErr := os.Readlink(filepath.Join(local, "dangling.txt"))
			assert.NoError(t, danglingErr, "dangling.txt must survive as a link")
			assert.Equal(t, "gone", danglingTarget, "the dangling link must be preserved as-is")
		},
	}
}

func transferFollowRejectsEscapes() TestCase {
	return TestCase{
		Category:    CategoryTransfer,
		Name:        "follow-rejects-escapes",
		Description: "SymlinkFollow never copies content from outside the transfer root; escaping links fail by name",
		Run: func(t T, env invoke.Environment) {
			outside := writeHostFixture(t, t.TempDir(), "secret.txt", "outside data")

			srcDir := t.TempDir()
			require.NoError(t, os.Symlink(outside, filepath.Join(srcDir, "escape.txt")), "symlink")

			remote := "/tmp/invoke-xfer-" + rand.Text()
			defer cleanupTargetPath(t, env, remote)

			err := env.Upload(t.Context(), srcDir, remote, invoke.WithSymlinks(invoke.SymlinkFollow))
			require.Error(t, err,
				"following a link out of the transfer root succeeded; it must be rejected")

			assert.ErrorContains(t, err, "escape.txt", "the error must name the offending link")
		},
	}
}

func transferSpecialFiles() TestCase {
	return TestCase{
		Category:    CategoryTransfer,
		Name:        "special-files-error-by-default",
		Description: "FIFOs and friends fail transfers by name unless WithSkipSpecial omits them",
		Run: func(t T, env invoke.Environment) {
			srcDir := t.TempDir()
			writeHostFixture(t, srcDir, "normal.txt", "normal")

			if !makeFIFO(t, filepath.Join(srcDir, "pipe.fifo")) {
				t.Skipf("FIFO creation unavailable on this host")
			}

			remote := "/tmp/invoke-xfer-" + rand.Text()
			defer cleanupTargetPath(t, env, remote)

			err := env.Upload(t.Context(), srcDir, remote)
			require.Error(t, err,
				"uploading a tree with a FIFO succeeded; special files must error by default")

			assert.ErrorContains(t, err, "pipe.fifo", "the error must name the special file")

			require.NoError(t,
				env.Upload(t.Context(), srcDir, remote, invoke.WithSkipSpecial()), "Upload with WithSkipSpecial")

			assert.True(t, targetProbe(t, env, "test ! -e "+shellQuote(remote+"/pipe.fifo")),
				"FIFO was transferred despite WithSkipSpecial")
		},
	}
}

func transferProgressTotals() TestCase {
	return TestCase{
		Category:    CategoryTransfer,
		Name:        "progress-reports-totals",
		Description: "Progress callbacks carry per-file relative paths with real totals reached by Current",
		Run: func(t T, env invoke.Environment) {
			srcDir := t.TempDir()
			writeHostFixture(t, srcDir, "a.txt", strings.Repeat("a", 100))
			writeHostFixture(t, srcDir, "b.txt", strings.Repeat("b", 500))

			// Nested, so a path reported as the bare file name rather than
			// relative to the root shows.
			require.NoError(t, os.Mkdir(filepath.Join(srcDir, "nested"), 0o750), "mkdir")
			writeHostFixture(t, filepath.Join(srcDir, "nested"), "c.txt", strings.Repeat("c", 100))

			remote := "/tmp/invoke-xfer-" + rand.Text()
			defer cleanupTargetPath(t, env, remote)

			// Guarded: progress callbacks may arrive concurrently when a
			// provider copies files in parallel.
			var mu sync.Mutex

			finals := make(map[string]invoke.TransferProgress)

			err := env.Upload(t.Context(), srcDir, remote,
				invoke.WithProgress(func(p invoke.TransferProgress) {
					mu.Lock()
					defer mu.Unlock()

					finals[p.Path] = p
				}))
			require.NoError(t, err, "Upload")

			wantSizes := map[string]int64{"a.txt": 100, "b.txt": 500, "nested/c.txt": 100}

			for path, want := range wantSizes {
				final, ok := finals[path]
				if !ok {
					assert.Failf(t, "missing progress", "no progress reported for %q", path)

					continue
				}

				assert.Equalf(t, want, final.Total, "%q: Total must be the file's real size", path)
				assert.Equalf(t, want, final.Current, "%q: Current must reach the total", path)
			}
		},
	}
}

// transferConcurrentCopiesDeliverTheTree pins what WithConcurrency may
// never change: every file arrives intact, and each file's own progress
// stays ordered and complete. The option is a scheduling hint — a
// provider that copies files in parallel and one that streams the tree
// whole must be indistinguishable here.
func transferConcurrentCopiesDeliverTheTree() TestCase {
	return TestCase{
		Category:    CategoryTransfer,
		Name:        "concurrent-copies-deliver-the-tree",
		Description: "WithConcurrency(4) delivers every file intact with per-file progress ordered and complete",
		Run: func(t T, env invoke.Environment) {
			srcDir := t.TempDir()
			want := map[string]string{}

			for dir := range concurrentTreeDirs {
				sub := fmt.Sprintf("d%d", dir)
				require.NoError(t, os.Mkdir(filepath.Join(srcDir, sub), 0o755), "building the source tree")

				for file := range concurrentTreeFiles {
					rel := sub + "/" + fmt.Sprintf("f%d.txt", file)
					content := strings.Repeat(fmt.Sprintf("%d:%d;", dir, file), concurrentSizeStep*(dir*concurrentTreeFiles+file))

					writeHostFixture(t, srcDir, filepath.FromSlash(rel), content)

					want[rel] = content
				}
			}

			var (
				mu     sync.Mutex
				events []invoke.TransferProgress
			)

			remote := "/tmp/invoke-xfer-" + rand.Text()
			defer cleanupTargetPath(t, env, remote)

			require.NoError(t,
				env.Upload(t.Context(), srcDir, remote,
					invoke.WithConcurrency(concurrentCopyWorkers),
					invoke.WithProgress(func(p invoke.TransferProgress) {
						mu.Lock()
						defer mu.Unlock()

						events = append(events, p)
					})),
				"concurrent Upload")

			// Per-file progress must stay ordered and reach the file's
			// size, however the events of different files interleave.
			current := map[string]int64{}

			for _, p := range events {
				assert.GreaterOrEqualf(t, p.Current, current[p.Path],
					"%q: Current went backwards; one file's events must stay ordered", p.Path)

				current[p.Path] = p.Current
			}

			for rel, content := range want {
				if content == "" {
					continue // empty-files-report-progress covers these.
				}

				assert.Equalf(t, int64(len(content)), current[rel],
					"%q: progress must reach the file's full size", rel)
			}

			back := filepath.Join(t.TempDir(), "back")

			require.NoError(t,
				env.Download(t.Context(), remote, back, invoke.WithConcurrency(concurrentCopyWorkers)),
				"concurrent Download")

			for rel, content := range want {
				got, err := os.ReadFile(filepath.Join(back, filepath.FromSlash(rel)))
				require.NoErrorf(t, err, "reading %q after the round trip", rel)
				assert.Equalf(t, content, string(got), "%q: content must survive the concurrent round trip", rel)
			}
		},
	}
}

// transferConcurrencyOneIsSequential pins the option's one hard
// guarantee: WithConcurrency(1) copies strictly sequentially, so
// progress for one file never interleaves with another's. This is the
// documented opt-out for callers whose progress consumers need ordering,
// and it must hold on every provider — the ones that never parallelize
// satisfy it by standing still.
func transferConcurrencyOneIsSequential() TestCase {
	return TestCase{
		Category:    CategoryTransfer,
		Name:        "concurrency-one-is-sequential",
		Description: "WithConcurrency(1) never interleaves progress across files",
		Run: func(t T, env invoke.Environment) {
			srcDir := t.TempDir()

			// Several files big enough to report progress more than once
			// each, so interleaving has room to show if it happens.
			for file := range 6 {
				writeHostFixture(t, srcDir, fmt.Sprintf("f%d.bin", file), strings.Repeat("x", sequentialFileBytes))
			}

			var (
				mu    sync.Mutex
				order []string
			)

			remote := "/tmp/invoke-xfer-" + rand.Text()
			defer cleanupTargetPath(t, env, remote)

			require.NoError(t,
				env.Upload(t.Context(), srcDir, remote,
					invoke.WithConcurrency(1),
					invoke.WithProgress(func(p invoke.TransferProgress) {
						mu.Lock()
						defer mu.Unlock()

						order = append(order, p.Path)
					})),
				"sequential Upload")

			require.NotEmpty(t, order, "the transfer reported no progress at all")

			seen := map[string]bool{}
			last := ""

			for _, path := range order {
				if path == last {
					continue
				}

				assert.Falsef(t, seen[path],
					"progress for %q resumed after another file's began; WithConcurrency(1) must be strictly sequential",
					path)

				seen[path] = true
				last = path
			}
		},
	}
}

// transferTreeMergesIntoExisting pins what a tree transfer does to a
// destination directory that already exists: it merges, as cp, scp and
// rsync do. Files the tree carries replace their namesakes, each by its
// own atomic rename; files only the destination holds are left alone.
// Nothing is deleted that the caller did not name.
func transferTreeMergesIntoExisting() TestCase {
	return TestCase{
		Category:    CategoryTransfer,
		Name:        "tree-upload-merges-into-existing",
		Description: "Uploading a tree onto an existing directory merges: namesakes are replaced, everything else survives",
		Run: func(t T, env invoke.Environment) {
			remote := "/tmp/invoke-xfer-" + rand.Text()
			defer cleanupTargetPath(t, env, remote)

			first := t.TempDir()
			writeHostFixture(t, first, "keep.txt", "kept")
			writeHostFixture(t, first, "shared.txt", "old")
			require.NoError(t, os.Mkdir(filepath.Join(first, "sub"), 0o750), "mkdir")
			writeHostFixture(t, filepath.Join(first, "sub"), "keep.txt", "kept deep")

			require.NoError(t, env.Upload(t.Context(), first, remote), "seeding Upload")

			second := t.TempDir()
			writeHostFixture(t, second, "shared.txt", "new")
			writeHostFixture(t, second, "added.txt", "added")
			require.NoError(t, os.Mkdir(filepath.Join(second, "sub"), 0o750), "mkdir")
			writeHostFixture(t, filepath.Join(second, "sub"), "added.txt", "added deep")

			require.NoError(t, env.Upload(t.Context(), second, remote), "Upload onto the existing tree")

			local := downloadBack(t, env, remote)

			assert.Equal(t, "kept", readHostFile(t, filepath.Join(local, "keep.txt")),
				"a file only the destination held must survive the merge")
			assert.Equal(t, "kept deep", readHostFile(t, filepath.Join(local, "sub", "keep.txt")),
				"a nested file only the destination held must survive the merge")
			assert.Equal(t, "new", readHostFile(t, filepath.Join(local, "shared.txt")),
				"a file the tree carries must replace its namesake")
			assert.Equal(t, "added", readHostFile(t, filepath.Join(local, "added.txt")))
			assert.Equal(t, "added deep", readHostFile(t, filepath.Join(local, "sub", "added.txt")))
		},
	}
}

// existingDirectoriesKeepTheirModes pins the other half of merging: a
// directory already at the destination is not the transfer's to change, as
// it is not cp's. A tree built in a private temporary directory would
// otherwise lock everyone else out of the shared one it is deployed to.
func existingDirectoriesKeepTheirModes() TestCase {
	return TestCase{
		Category: CategoryTransfer,
		Name:     "existing-directories-keep-their-modes",
		Description: "A tree merged into existing directories leaves their modes alone, " +
			"and gives the directories it creates their source's, in both directions",
		Run: func(t T, env invoke.Environment) {
			const (
				existingMode = fs.FileMode(0o755)
				sourceMode   = fs.FileMode(0o700)
			)

			// tree makes a directory holding a file, and one below it the
			// same, all at mode.
			tree := func(mode fs.FileMode, subs ...string) string {
				root := filepath.Join(t.TempDir(), "tree")

				for _, dir := range append([]string{"."}, subs...) {
					path := filepath.Join(root, dir)
					require.NoError(t, os.Mkdir(path, mode), "mkdir")
					require.NoError(t, os.Chmod(path, mode), "chmod, umask-proof")
					writeHostFixture(t, path, "f.txt", "content")
				}

				return root
			}

			remote := "/tmp/invoke-xfer-" + rand.Text()
			defer cleanupTargetPath(t, env, remote)

			source := tree(sourceMode, "sub", "added")

			require.NoError(t, env.Upload(t.Context(), tree(existingMode, "sub"), remote), "seeding Upload")
			require.NoError(t, env.Upload(t.Context(), source, remote), "Upload onto the existing tree")

			assert.True(t, probeTargetMode(t, env, remote, existingMode), "Upload changed the existing root's mode")
			assert.True(t, probeTargetMode(t, env, remote+"/sub", existingMode), "Upload changed an existing directory's mode")
			assert.True(t, probeTargetMode(t, env, remote+"/added", sourceMode), "a directory Upload created must get its source's mode")

			from := "/tmp/invoke-xfer-" + rand.Text()
			defer cleanupTargetPath(t, env, from)

			require.NoError(t, env.Upload(t.Context(), source, from), "seeding the Download's source")

			local := tree(existingMode, "sub")
			require.NoError(t, env.Download(t.Context(), from, local), "Download onto the existing tree")

			for dir, want := range map[string]fs.FileMode{".": existingMode, "sub": existingMode, "added": sourceMode} {
				info, err := os.Stat(filepath.Join(local, dir))
				require.NoErrorf(t, err, "stat %q after the Download", dir)
				assert.Equalf(t, want, info.Mode().Perm(), "mode of %q after the Download", dir)
			}
		},
	}
}

// readOnlyDirectoriesAreMergedInto pins that a transfer can be repeated. A
// tree holding a read-only directory leaves one behind it, and the second
// transfer of the same tree has to be able to deliver into that.
func readOnlyDirectoriesAreMergedInto() TestCase {
	return TestCase{
		Category:    CategoryTransfer,
		Name:        "read-only-directories-are-merged-into",
		Description: "A tree holding a read-only directory can be transferred onto itself again, in both directions",
		Run: func(t T, env invoke.Environment) {
			const readOnly = fs.FileMode(0o555)

			srcDir := t.TempDir()
			locked := filepath.Join(srcDir, "locked")
			require.NoError(t, os.Mkdir(locked, 0o755), "mkdir")

			// fill replaces the read-only directory's file.
			fill := func(content string) {
				require.NoError(t, os.Chmod(locked, 0o755), "opening the source directory")
				writeHostFixture(t, locked, "f.txt", content)
				require.NoError(t, os.Chmod(locked, readOnly), "locking the source directory")
			}

			remote := "/tmp/invoke-xfer-" + rand.Text()
			local := filepath.Join(t.TempDir(), "downloaded")

			// Nothing can be removed from a read-only directory, so each
			// is opened again for whatever cleans up after the contract.
			defer cleanupTargetPath(t, env, remote)
			defer runBestEffort(t, env, "chmod -R u+rwx "+shellQuote(remote))
			defer func() {
				_ = os.Chmod(locked, 0o755)
				_ = os.Chmod(filepath.Join(local, "locked"), 0o755)
			}()

			for _, content := range []string{"first", "second"} {
				fill(content)

				require.NoErrorf(t, env.Upload(t.Context(), srcDir, remote), "%s Upload", content)
				require.NoErrorf(t, env.Download(t.Context(), remote, local), "%s Download", content)

				assert.Equal(t, content, readHostFile(t, filepath.Join(local, "locked", "f.txt")))
			}

			assert.True(t, probeTargetMode(t, env, remote+"/locked", readOnly),
				"the target's directory must be read-only again after the merge")

			info, err := os.Stat(filepath.Join(local, "locked"))
			require.NoError(t, err, "stat the downloaded directory")
			assert.Equal(t, readOnly, info.Mode().Perm(), "the local directory must be read-only again after the merge")
		},
	}
}

// emptyFilesReportProgress pins that progress accounts for every file. A
// file with nothing in it moves no bytes, and a caller counting the files
// that have reported would otherwise never reach the end of the tree.
func emptyFilesReportProgress() TestCase {
	return TestCase{
		Category:    CategoryTransfer,
		Name:        "empty-files-report-progress",
		Description: "A zero-byte file reports progress once, with zero for both Current and Total, in both directions",
		Run: func(t T, env invoke.Environment) {
			srcDir := t.TempDir()
			writeHostFixture(t, srcDir, "empty.txt", "")
			writeHostFixture(t, srcDir, "full.txt", "content")

			var (
				mu     sync.Mutex
				events []invoke.TransferProgress
			)

			record := invoke.WithProgress(func(p invoke.TransferProgress) {
				mu.Lock()
				defer mu.Unlock()

				if p.Path == "empty.txt" {
					events = append(events, p)
				}
			})

			want := []invoke.TransferProgress{{Path: "empty.txt"}}

			remote := "/tmp/invoke-xfer-" + rand.Text()
			defer cleanupTargetPath(t, env, remote)

			require.NoError(t, env.Upload(t.Context(), srcDir, remote, record), "Upload")
			assert.Equal(t, want, events, "an empty file's progress on Upload")

			events = nil

			local := filepath.Join(t.TempDir(), "downloaded")
			require.NoError(t, env.Download(t.Context(), remote, local, record), "Download")
			assert.Equal(t, want, events, "an empty file's progress on Download")
		},
	}
}
