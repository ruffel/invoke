package docker

import (
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// probeScratch runs the scratch probe with the host's sh, with TMPDIR and
// HOME as given and dirs prepended to PATH, and returns the directory it
// chose, or "" when it found none.
func probeScratch(t *testing.T, tmpdir, home string, dirs ...string) string {
	t.Helper()

	if runtime.GOOS == "windows" {
		t.Skip("the probe is a POSIX shell script")
	}

	cmd := exec.CommandContext(t.Context(), "sh", "-c", scratchProbeScript, "sh", "probetest")

	cmd.Env = append(
		os.Environ(),
		"TMPDIR="+tmpdir,
		"HOME="+home,
		"PATH="+strings.Join(append(dirs, os.Getenv("PATH")), string(os.PathListSeparator)),
	)

	out, err := cmd.Output()
	if err != nil {
		var exitErr *exec.ExitError

		require.ErrorAs(t, err, &exitErr, "the probe could not be run")

		if exitErr.ExitCode() != 1 {
			t.Fatalf("the probe ended with status %d, not 1: %s", exitErr.ExitCode(), exitErr.Stderr)
		}

		return ""
	}

	return strings.TrimSpace(string(out))
}

// TestScratchProbeRefusesADirectoryOthersCanReplaceIn checks the probe
// passes over a directory where another account could replace the
// process-id file Signal reads, judging a link by where it leads.
func TestScratchProbeRefusesADirectoryOthersCanReplaceIn(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name   string
		mode   os.FileMode
		link   bool
		chosen bool
	}{
		{name: "one only its owner can write", mode: 0o700, chosen: true},
		{name: "a sticky one anyone can write", mode: 0o777 | os.ModeSticky, chosen: true},
		{name: "one anyone can write without the sticky bit", mode: 0o777},
		{name: "one its group can write without the sticky bit", mode: 0o770},
		{name: "a link to one anyone can write without the sticky bit", mode: 0o777, link: true},
		{name: "a link to one only its owner can write", mode: 0o700, link: true, chosen: true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			dir := t.TempDir()
			require.NoError(t, os.Chmod(dir, tt.mode))

			tmpdir := dir
			if tt.link {
				tmpdir = filepath.Join(t.TempDir(), "link")
				require.NoError(t, os.Symlink(dir, tmpdir))
			}

			home := t.TempDir()

			got := probeScratch(t, tmpdir, home)
			if tt.chosen {
				assert.Equal(t, tmpdir, got)
			} else {
				assert.NotEqual(t, tmpdir, got, "a directory another account could replace the file in was chosen")
			}

			for _, d := range []string{dir, home} {
				entries, err := os.ReadDir(d)
				require.NoError(t, err)

				for _, entry := range entries {
					assert.NotContains(t, entry.Name(), ".invoke-probe-", "the probe left its entry in %s", d)
				}
			}
		})
	}
}

// TestScratchProbeRefusesADirectoryAnotherAccountOwns checks a directory
// owned by an account other than root or the container's user is passed
// over. Making one needs root, so the probe is told it runs as another
// account instead, by an id earlier on PATH.
func TestScratchProbeRefusesADirectoryAnotherAccountOwns(t *testing.T) {
	t.Parallel()

	if os.Geteuid() == 0 {
		t.Skip("the test's directories belong to root, which the probe accepts")
	}

	bin := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(bin, "id"), []byte("#!/bin/sh\necho 99999\n"), 0o700)) //nolint:gosec // The stand-in must be executable.

	tmpdir := t.TempDir()

	assert.NotEqual(t, tmpdir, probeScratch(t, tmpdir, t.TempDir(), bin))
	assert.Equal(t, tmpdir, probeScratch(t, tmpdir, t.TempDir()), "without the stand-in the directory is the user's own")
}
