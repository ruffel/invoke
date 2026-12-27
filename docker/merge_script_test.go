package docker

import (
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// runMergeScript runs the container-side merge with a shell of this host's.
func runMergeScript(t *testing.T, shell []string, src, dst string) (string, error) {
	t.Helper()

	args := slices.Concat(shell[1:], []string{"-c", mergeScript, "sh", src, dst, "suffix"})
	out, err := exec.CommandContext(t.Context(), shell[0], args...).CombinedOutput() //nolint:gosec // A shell this file names.

	return string(out), err
}

// mergeShells returns the shells here that a container is likely to have.
// The script leans on GNU or busybox mv and stat, which only Linux is sure
// to provide.
func mergeShells(t *testing.T) map[string][]string {
	t.Helper()

	if runtime.GOOS != "linux" {
		t.Skip("the merge script runs in a Linux container")
	}

	shells := map[string][]string{}

	for name, argv := range map[string][]string{
		"sh": {"sh"}, "dash": {"dash"}, "bash": {"bash"}, "busybox": {"busybox", "sh"},
	} {
		if _, err := exec.LookPath(argv[0]); err == nil {
			shells[name] = argv
		}
	}

	return shells
}

// TestMergeScriptLeavesExistingModesAlone checks the merge changes no
// directory that was already there, opens one its owner cannot write to
// for no longer than it needs, and closes it again when the merge fails.
func TestMergeScriptLeavesExistingModesAlone(t *testing.T) {
	t.Parallel()

	for name, shell := range mergeShells(t) {
		for _, fails := range []bool{false, true} {
			dir := t.TempDir()
			src, dst := filepath.Join(dir, "staged"), filepath.Join(dir, "dest")
			shared, locked := filepath.Join(dst, "shared"), filepath.Join(dst, "shared", "locked")

			writePlaceFixture(t, filepath.Join(src, "shared", "locked", "a.txt"), "new")
			writePlaceFixture(t, filepath.Join(src, "shared", "z.txt"), "after")
			writePlaceFixture(t, filepath.Join(locked, "a.txt"), "old")

			if fails {
				writePlaceFixture(t, filepath.Join(src, "shared", "locked", "b"), "b")
				require.NoError(t, os.Mkdir(filepath.Join(locked, "b"), 0o755))
			}

			require.NoError(t, os.Chmod(filepath.Join(src, "shared"), 0o700))
			require.NoError(t, os.Chmod(locked, 0o555))
			require.NoError(t, os.Chmod(shared, 0o775|os.ModeSetgid))
			t.Cleanup(func() { _ = os.Chmod(locked, 0o755) })

			before, err := os.Stat(shared)
			require.NoError(t, err)

			out, err := runMergeScript(t, shell, src, dst)
			assert.Equalf(t, fails, err != nil, "%s: merge error %v: %s", name, err, out)
			assert.Equalf(t, "new", readPlaced(t, filepath.Join(locked, "a.txt")), "%s: %s", name, out)

			if fails {
				assert.Containsf(t, out, "is a directory", "%s: the refusal must still be reported", name)
			} else {
				assert.Equalf(t, "after", readPlaced(t, filepath.Join(shared, "z.txt")), "%s", name)
			}

			after, err := os.Stat(shared)
			require.NoError(t, err)
			assert.Equalf(t, before.Mode(), after.Mode(), "%s: the shared directory's mode changed", name)

			info, err := os.Stat(locked)
			require.NoError(t, err)
			assert.Equalf(t, os.FileMode(0o555), info.Mode().Perm(), "%s: the read-only directory was left open", name)
		}
	}
}
