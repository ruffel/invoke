package docker

import (
	"archive/tar"
	"bytes"
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/moby/moby/client"
	"github.com/ruffel/invoke/internal/lifetime"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// archiveClient answers a copy out of the container with a fixed archive.
type archiveClient struct {
	client.APIClient

	archive []byte
}

func (c *archiveClient) ContainerStatPath(
	context.Context, string, client.ContainerStatPathOptions,
) (client.ContainerStatPathResult, error) {
	// Not a link, so the path is copied as asked.
	return client.ContainerStatPathResult{}, errors.New("no stat in this test")
}

func (c *archiveClient) CopyFromContainer(
	context.Context, string, client.CopyFromContainerOptions,
) (client.CopyFromContainerResult, error) {
	return client.CopyFromContainerResult{Content: io.NopCloser(bytes.NewReader(c.archive))}, nil
}

// TestAFailedDownloadLeavesNoStagingBehind checks a download that fails
// after its archive was extracted removes its staging directory, whatever
// modes the archive gave the directories in it.
//
// The destination is a file and the arrival a directory, so placing it
// fails once the tree is in staging. A directory its owner cannot write
// cannot have its entries removed; root can do it regardless, so the
// cases only prove anything when the tests run as another user.
func TestAFailedDownloadLeavesNoStagingBehind(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name    string
		entries []tarEntry
	}{
		{
			name: "a read-only directory in the tree",
			entries: []tarEntry{
				{name: "tree/", typeflag: tar.TypeDir, mode: 0o555},
				{name: "tree/file.txt", typeflag: tar.TypeReg, body: "content"},
			},
		},
		{
			name: "an entry naming the staging directory itself",
			entries: []tarEntry{
				{name: "./", typeflag: tar.TypeDir, mode: 0o500},
				{name: "tree/", typeflag: tar.TypeDir, mode: 0o755},
				{name: "tree/file.txt", typeflag: tar.TypeReg, body: "content"},
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			env := &Environment{
				client: &archiveClient{archive: archiveBytes(t, tt.entries)},
				cfg:    &Config{Timeout: time.Second},
				life:   lifetime.New(),
			}

			parent := t.TempDir()
			t.Cleanup(func() { makeRemovable(parent) })

			dst := filepath.Join(parent, "tree")
			require.NoError(t, os.WriteFile(dst, []byte("in the way"), 0o600))

			require.Error(t, env.Download(t.Context(), "/srv/tree", dst),
				"a directory cannot replace a file, so the download must fail")

			left, err := os.ReadDir(parent)
			require.NoError(t, err)

			names := make([]string, 0, len(left))
			for _, entry := range left {
				names = append(names, entry.Name())
			}

			assert.Equal(t, []string{"tree"}, names, "the download left its staging directory behind")
		})
	}
}
