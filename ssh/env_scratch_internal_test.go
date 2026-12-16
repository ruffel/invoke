package ssh

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/ruffel/invoke"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// runShell runs script with the host's own sh, standing in for the login
// shell on the far side, and returns its output and exit status.
func runShell(t *testing.T, script, stdin string, env ...string) (string, int) {
	t.Helper()

	if runtime.GOOS == "windows" {
		t.Skip("the remote side is a POSIX shell, which this host does not have")
	}

	cmd := exec.CommandContext(t.Context(), "/bin/sh", "-c", script)

	cmd.Env = append([]string{"PATH=" + os.Getenv("PATH")}, env...)
	cmd.Stdin = strings.NewReader(stdin)

	out, err := cmd.Output()

	var exitErr *exec.ExitError
	if errors.As(err, &exitErr) {
		return string(out), exitErr.ExitCode()
	}

	require.NoError(t, err, "running the host's sh")

	return string(out), 0
}

// TestScratchProbeChoosesAWritableDirectory runs the probe for the
// delivery file's directory against directories of known kinds. $HOME is
// always a writable directory of the test's own, so the probe has
// somewhere to land whatever the host's /tmp is like.
func TestScratchProbeChoosesAWritableDirectory(t *testing.T) {
	t.Parallel()

	readOnly := t.TempDir()
	require.NoError(t, os.Chmod(readOnly, 0o500))

	t.Cleanup(func() { _ = os.Chmod(readOnly, 0o700) })

	notADir := filepath.Join(t.TempDir(), "file")
	require.NoError(t, os.WriteFile(notADir, nil, 0o600))

	// A link is judged by the directory it leads to, not by its own mode,
	// which some systems report as 0755 and others as 0777.
	shared := t.TempDir()
	require.NoError(t, os.Chmod(shared, 0o777))

	linkToShared := filepath.Join(t.TempDir(), "link")
	require.NoError(t, os.Symlink(shared, linkToShared))

	tests := []struct {
		name   string
		tmpdir string
		mode   os.FileMode // applied to tmpdir when set
		chosen bool        // whether TMPDIR itself must be the answer
		skip   bool
	}{
		{name: "a writable TMPDIR comes first", tmpdir: t.TempDir(), chosen: true},
		{name: "a TMPDIR only its owner can write", tmpdir: t.TempDir(), mode: 0o700, chosen: true},
		{name: "a sticky TMPDIR anyone can write", tmpdir: t.TempDir(), mode: 0o777 | os.ModeSticky, chosen: true},
		{name: "a TMPDIR anyone can write without the sticky bit is refused", tmpdir: t.TempDir(), mode: 0o777},
		{name: "a TMPDIR its group can write without the sticky bit is refused", tmpdir: t.TempDir(), mode: 0o770},
		{name: "a TMPDIR linking to a directory anyone can write without the sticky bit is refused", tmpdir: linkToShared},
		{name: "a TMPDIR that does not exist is skipped", tmpdir: filepath.Join(t.TempDir(), "missing")},
		{name: "a relative TMPDIR is skipped", tmpdir: "relative-tmp"},
		{name: "a TMPDIR that is a file is skipped", tmpdir: notADir},
		{name: "a TMPDIR that cannot be written is skipped", tmpdir: readOnly, skip: os.Geteuid() == 0},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			if tt.skip {
				t.Skip("root writes a read-only directory regardless")
			}

			if tt.mode != 0 {
				require.NoError(t, os.Chmod(tt.tmpdir, tt.mode))
			}

			home := t.TempDir()

			out, code := runShell(t, scratchProbeScript("probetest"), "", "TMPDIR="+tt.tmpdir, "HOME="+home)
			dir, err := pickScratch(out, code, nil)
			require.NoError(t, err, "the probe found nothing, though $HOME is writable")

			if tt.chosen {
				assert.Equal(t, tt.tmpdir, dir, "a writable TMPDIR is the login's own choice and comes first")
			} else {
				assert.NotEqual(t, tt.tmpdir, dir, "a TMPDIR the file cannot go in was chosen")
				assert.True(t, filepath.IsAbs(dir), "the answer %q is not absolute", dir)
			}

			for _, d := range []string{tt.tmpdir, home} {
				entries, _ := os.ReadDir(d)
				for _, entry := range entries {
					assert.NotContains(t, entry.Name(), ".invoke-probe-", "the probe left its entry behind in %s", d)
				}
			}
		})
	}
}

// TestScratchProbeRefusesADirectoryAnotherAccountOwns checks a directory
// owned by an account other than root or the login user is passed over,
// since its owner can replace any entry in it whatever its mode. Making
// such a directory needs root, so the probe is told it runs as another
// account instead, through an id earlier on PATH.
func TestScratchProbeRefusesADirectoryAnotherAccountOwns(t *testing.T) {
	t.Parallel()

	if os.Geteuid() == 0 {
		t.Skip("the test's directories are root's, which the probe accepts from anyone")
	}

	bin := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(bin, "id"), []byte("#!/bin/sh\necho 99999\n"), 0o700))

	tmpdir := t.TempDir()

	out, code := runShell(t, scratchProbeScript("probetest"), "",
		"TMPDIR="+tmpdir, "HOME="+t.TempDir(), "PATH="+bin+":"+os.Getenv("PATH"))

	assert.NotEqual(t, tmpdir+"\n", out, "a directory another account owns was chosen (exit %d)", code)
}

// TestPickScratchReadsTheProbesAnswer pins how the probe's answer is read,
// including the failures that must stop the route rather than send the
// file somewhere it cannot be found.
func TestPickScratchReadsTheProbesAnswer(t *testing.T) {
	t.Parallel()

	transport := &invoke.TransportError{Op: "run", Err: errors.New("connection lost")}

	tests := []struct {
		name string
		out  string
		code int
		err  error
		want string
		is   error
	}{
		{name: "a directory", out: "/var/tmp\n", want: "/var/tmp"},
		{name: "after start-up noise", out: "Welcome!\n/home/deploy\n", want: "/home/deploy"},
		{name: "a name with spaces", out: "/tmp/with space\n", want: "/tmp/with space"},
		{name: "no candidate writable", out: "", code: 1, is: errNoScratch},
		{name: "the server could not be asked", code: -1, err: transport, is: transport},
		{name: "a relative answer", out: "tmp\n"},
		{name: "no answer", out: ""},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			dir, err := pickScratch(tt.out, tt.code, tt.err)

			if tt.want != "" {
				require.NoError(t, err)
				assert.Equal(t, tt.want, dir)

				return
			}

			require.Error(t, err, "an unusable answer was taken: %q", dir)

			if tt.is != nil {
				assert.ErrorIs(t, err, tt.is)
			}
		})
	}
}

// TestScratchCacheProbesOnceAndForgetsFailures pins what is remembered:
// the first directory found, for every later command, and never a failure,
// which may be one caller's context ending.
func TestScratchCacheProbesOnceAndForgetsFailures(t *testing.T) {
	t.Parallel()

	var (
		cache  scratchCache
		probes atomic.Int32
		fail   atomic.Bool
	)

	probe := func(context.Context) (string, error) {
		n := probes.Add(1)

		if fail.Load() {
			return "", errNoScratch
		}

		return fmt.Sprintf("/scratch-%d", n), nil
	}

	fail.Store(true)

	_, err := cache.get(t.Context(), probe)
	require.ErrorIs(t, err, errNoScratch)

	fail.Store(false)

	dir, err := cache.get(t.Context(), probe)
	require.NoError(t, err, "a failure was remembered")
	assert.Equal(t, "/scratch-2", dir)

	dir, err = cache.get(t.Context(), probe)
	require.NoError(t, err)
	assert.Equal(t, "/scratch-2", dir, "the remembered directory changed")
	assert.Equal(t, int32(2), probes.Load(), "a remembered directory was probed for again")
}

// TestScratchCacheAgreesUnderConcurrentFirstUse checks callers arriving
// together before anything is remembered all leave with the same
// directory, though each may have probed for its own.
func TestScratchCacheAgreesUnderConcurrentFirstUse(t *testing.T) {
	t.Parallel()

	var (
		cache  scratchCache
		probes atomic.Int32
		wg     sync.WaitGroup
	)

	probe := func(context.Context) (string, error) { //nolint:unparam // The cache decides the probe's signature.
		return fmt.Sprintf("/scratch-%d", probes.Add(1)), nil
	}

	const callers = 16

	got := make([]string, callers)

	for i := range callers {
		wg.Go(func() {
			dir, err := cache.get(t.Context(), probe)
			assert.NoError(t, err)

			got[i] = dir
		})
	}

	wg.Wait()

	for _, dir := range got {
		assert.Equal(t, got[0], dir, "concurrent first callers were given different directories")
	}
}

// TestWriteFileCommandNeverWritesThroughAnExistingName runs the delivery
// file's write against a name somebody else got to first. It must fail
// rather than write the values into a file of their choosing, or truncate
// one of the login user's own through a link.
func TestWriteFileCommandNeverWritesThroughAnExistingName(t *testing.T) {
	t.Parallel()

	assert.True(t, strings.HasPrefix(writeFileCommand("/x"), "set -C; "),
		"the write must refuse an existing name")

	t.Run("a fresh name is written for the login user alone", func(t *testing.T) {
		t.Parallel()

		file := filepath.Join(t.TempDir(), ".invoke-env-fresh")

		_, code := runShell(t, writeFileCommand(file), "export A='1'\n")
		require.Equal(t, 0, code)

		content, err := os.ReadFile(file)
		require.NoError(t, err)
		assert.Equal(t, "export A='1'\n", string(content))

		info, err := os.Stat(file)
		require.NoError(t, err)
		assert.Equal(t, os.FileMode(0o600), info.Mode().Perm(), "the file must be readable by its owner alone")
	})

	t.Run("a link to an existing file", func(t *testing.T) {
		t.Parallel()

		dir := t.TempDir()
		victim := filepath.Join(dir, "victim")
		require.NoError(t, os.WriteFile(victim, []byte("keep"), 0o600))

		link := filepath.Join(dir, ".invoke-env-planted")
		require.NoError(t, os.Symlink(victim, link))

		_, code := runShell(t, writeFileCommand(link), "export A='1'\n")
		assert.NotEqual(t, 0, code, "the write went through a planted link")

		content, err := os.ReadFile(victim)
		require.NoError(t, err)
		assert.Equal(t, "keep", string(content), "the link's target was overwritten")
	})

	t.Run("a link to a name not yet taken", func(t *testing.T) {
		t.Parallel()

		dir := t.TempDir()
		target := filepath.Join(dir, "chosen-by-someone-else")

		link := filepath.Join(dir, ".invoke-env-dangling")
		require.NoError(t, os.Symlink(target, link))

		_, code := runShell(t, writeFileCommand(link), "export A='1'\n")
		assert.NotEqual(t, 0, code, "the write went through a planted link")

		_, err := os.Lstat(target)
		assert.ErrorIs(t, err, os.ErrNotExist, "the values were written where the link pointed")
	})
}

// TestDeliveryGuardMarkerSurvivesNoclobber runs the delivery guard with
// the file gone, and with its marker's name already taken. The marker is
// made under set -C, and a refusal there must not change the outcome:
// the shell still exits 93 before the command, and something is still at
// the marker's name, which is all askDelivery asks.
func TestDeliveryGuardMarkerSurvivesNoclobber(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name  string
		taken func(t *testing.T, marker string) string // returns a file that must be left alone
	}{
		{name: "a fresh marker"},
		{name: "a marker already there", taken: func(t *testing.T, marker string) string {
			t.Helper()
			require.NoError(t, os.WriteFile(marker, []byte("keep"), 0o600))

			return marker
		}},
		{name: "a link at the marker's name", taken: func(t *testing.T, marker string) string {
			t.Helper()

			victim := filepath.Join(filepath.Dir(marker), "victim")
			require.NoError(t, os.WriteFile(victim, []byte("keep"), 0o600))
			require.NoError(t, os.Symlink(victim, marker))

			return victim
		}},
		{name: "a dangling link at the marker's name", taken: func(t *testing.T, marker string) string {
			t.Helper()
			require.NoError(t, os.Symlink(filepath.Join(filepath.Dir(marker), "nowhere"), marker))

			return ""
		}},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			dir := t.TempDir()
			file := filepath.Join(dir, ".invoke-env-gone")
			marker := file + undeliveredSuffix
			ran := filepath.Join(dir, "ran")

			var spared string
			if tt.taken != nil {
				spared = tt.taken(t, marker)
			}

			_, code := runShell(t, sourcePrologue(file)+"touch "+quoteArg(ran), "")
			assert.Equal(t, envDeliveryFailed, code, "the guard must end the session with its own status")

			_, err := os.Stat(ran)
			require.ErrorIs(t, err, os.ErrNotExist, "the command ran without its environment")

			if spared != "" {
				content, err := os.ReadFile(spared)
				require.NoError(t, err)
				assert.Equal(t, "keep", string(content), "the marker was written through an existing name")
			}

			_, code = runShell(t, deliveryCheckCommand(file), "")
			require.Equal(t, 0, code, "askDelivery finds no marker, so the 93 would read as the command's own")

			_, err = os.Lstat(marker)
			assert.ErrorIs(t, err, os.ErrNotExist, "askDelivery must remove the marker it found")

			_, err = os.Stat(filepath.Join(dir, "nowhere"))
			assert.ErrorIs(t, err, os.ErrNotExist, "the marker was written through a dangling link")
		})
	}

	t.Run("the command never sees the option", func(t *testing.T) {
		t.Parallel()

		dir := t.TempDir()
		file := filepath.Join(dir, ".invoke-env-present")
		require.NoError(t, os.WriteFile(file, []byte("export A='1'\n"), 0o600))

		existing := filepath.Join(dir, "existing")
		require.NoError(t, os.WriteFile(existing, []byte("old"), 0o600))

		out, code := runShell(t, sourcePrologue(file)+"echo \"$A\" > "+quoteArg(existing)+"; cat "+quoteArg(existing), "")
		require.Equal(t, 0, code, "the command could not overwrite its own file: noclobber leaked into it")
		assert.Equal(t, "1\n", out)

		_, err := os.Stat(file)
		assert.ErrorIs(t, err, os.ErrNotExist, "the delivery file must be gone once read")

		_, code = runShell(t, deliveryCheckCommand(file), "")
		assert.Equal(t, 1, code, "askDelivery found a marker a delivered command never left")
	})
}

// TestEnvFilePathKeepsTheProbedDirectory checks the delivery file is
// named inside the directory the probe checked, as written: cleaning away
// a .. that follows a link would name another directory.
func TestEnvFilePathKeepsTheProbedDirectory(t *testing.T) {
	t.Parallel()

	for dir, want := range map[string]string{
		"/tmp":            "/tmp/.invoke-env-X",
		"/tmp/":           "/tmp/.invoke-env-X",
		"/":               "/.invoke-env-X",
		"/home/link/..":   "/home/link/../.invoke-env-X",
		"/tmp/with space": "/tmp/with space/.invoke-env-X",
	} {
		assert.Equal(t, want, envFilePath(dir, "X"), "dir %q", dir)
	}
}
