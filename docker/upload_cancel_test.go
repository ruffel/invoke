//go:build docker

package docker_test

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestACanceledUploadLeavesNothingRunning checks an upload canceled while
// it is being merged into a read-only directory has finished with that
// directory by the time it returns: closed again, and changing no more.
func TestACanceledUploadLeavesNothingRunning(t *testing.T) {
	t.Parallel()

	// Enough entries that the merge is still under way when it is seen.
	const files = 1500

	env := dialContainer(t)
	remote := remotePath(t)
	src := filepath.Join(t.TempDir(), "tree")

	require.NoError(t, os.Mkdir(src, 0o755), "fixture")

	for i := range files {
		require.NoError(t, os.WriteFile(filepath.Join(src, fmt.Sprintf("%04d", i)), nil, 0o600), "fixture")
	}

	look := func() string {
		out, err := runInContainer(t, env, "sh", "-c", `stat -c %a "$1"; ls "$1" | wc -l`, "sh", remote)
		require.NoError(t, err, "looking at the destination")

		return strings.Join(strings.Fields(out), " ")
	}

	_, err := runInContainer(t, env, "mkdir", "-m", "555", "-p", remote)
	require.NoError(t, err, "creating the read-only destination")

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()

	uploaded := make(chan error, 1)

	go func() { uploaded <- env.Upload(ctx, src, remote) }()

	require.Eventually(t, func() bool { return strings.HasPrefix(look(), "755 ") },
		time.Minute, 5*time.Millisecond, "the merge was never seen at work")

	cancel()

	require.ErrorIs(t, <-uploaded, context.Canceled)

	returned := look()
	assert.True(t, strings.HasPrefix(returned, "555 "), "the directory was left open: %s", returned)
	assert.NotEqual(t, fmt.Sprintf("555 %d", files), returned, "the merge was not stopped, only waited out")

	time.Sleep(500 * time.Millisecond)
	assert.Equal(t, returned, look(), "the merge went on after the upload returned")
}
