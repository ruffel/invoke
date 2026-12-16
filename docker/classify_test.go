package docker

import (
	"errors"
	"io/fs"
	"testing"

	"github.com/ruffel/invoke"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestClassifyStartReadsTheRightPattern pins classification against the
// daemon's real message shapes. The hazard is order: runc's workdir
// failure ends in "no such file or directory", so a classifier that
// checks the missing-binary patterns first blames the executable for a
// directory that does not exist.
func TestClassifyStartReadsTheRightPattern(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name     string
		message  string
		sentinel error
	}{
		{
			name: "a missing workdir is the workdir's fault",
			message: `OCI runtime create failed: runc create failed: unable to start container process: ` +
				`chdir to cwd ("/missing") set in config.json failed: no such file or directory: unknown`,
			sentinel: invoke.ErrInvalidWorkdir,
		},
		{
			name: "a workdir that is a file is the workdir's fault",
			message: `OCI runtime create failed: runc create failed: unable to start container process: ` +
				`chdir to cwd ("/etc/hosts") set in config.json failed: not a directory: unknown`,
			sentinel: invoke.ErrInvalidWorkdir,
		},
		{
			name: "a missing executable is the executable's fault",
			message: `OCI runtime exec failed: exec failed: unable to start container process: ` +
				`exec: "no-such-tool": executable file not found in $PATH: unknown`,
			sentinel: invoke.ErrNotFound,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			err := classifyStart(errors.New(tt.message))

			assert.ErrorIs(t, err, tt.sentinel, "daemon message: %s", tt.message)
		})
	}

	t.Run("an unrecognized failure stays a transport error", func(t *testing.T) {
		t.Parallel()

		err := classifyStart(errors.New("the daemon fell over"))

		var transportErr *invoke.TransportError

		require.ErrorAs(t, err, &transportErr,
			"an unclassified start failure is the transport's to explain")
	})
}

// TestClassifyTransferReportsAMissingPath pins how a path the daemon
// cannot find is reported: as a missing file, which every other provider
// reports, and still as ErrNotFound, which this one used to.
func TestClassifyTransferReportsAMissingPath(t *testing.T) {
	t.Parallel()

	for _, message := range []string{
		`Error response from daemon: Could not find the file /tmp/missing in container 3f2a`,
		`Error response from daemon: lstat /var/lib/docker/overlay2/3f2a/merged/tmp/missing: no such file or directory`,
	} {
		err := classifyTransfer(errors.New(message))

		require.ErrorIs(t, err, fs.ErrNotExist, "daemon message: %s", message)
		require.ErrorIs(t, err, invoke.ErrNotFound, "callers checking the old sentinel must still find it")
		assert.NotContains(t, err.Error(), "executable", "a missing file is not a missing executable")

		var transportErr *invoke.TransportError

		assert.NotErrorAs(t, err, &transportErr, "a missing path is not worth retrying")
	}
}
