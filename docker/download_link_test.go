package docker

import (
	"archive/tar"
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/moby/moby/api/types/container"
	"github.com/moby/moby/client"
	"github.com/ruffel/invoke/internal/lifetime"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// linkClient reports the path asked about as a link to target, and
// records the path a copy is asked for.
type linkClient struct {
	archiveClient

	target string
	copied string
}

func (c *linkClient) ContainerStatPath(
	context.Context, string, client.ContainerStatPathOptions,
) (client.ContainerStatPathResult, error) {
	return client.ContainerStatPathResult{
		Stat: container.PathStat{Mode: os.ModeSymlink, LinkTarget: c.target},
	}, nil
}

func (c *linkClient) CopyFromContainer(
	ctx context.Context, id string, opts client.CopyFromContainerOptions,
) (client.CopyFromContainerResult, error) {
	c.copied = opts.SourcePath

	return c.archiveClient.CopyFromContainer(ctx, id, opts)
}

// TestDownloadFollowsALinkFromItsOwnDirectory checks a downloaded link is
// followed to where it leads, whether the daemon reports its target
// resolved or as the link holds it. A relative target leads from the
// link's directory; read from the root it names another file.
func TestDownloadFollowsALinkFromItsOwnDirectory(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name   string
		target string
		want   string
	}{
		{name: "an absolute target", target: "/srv/releases/v2/app.conf", want: "/srv/releases/v2/app.conf"},
		{name: "a relative target", target: "releases/v2/app.conf", want: "/srv/releases/v2/app.conf"},
		{name: "a target above the link", target: "../shared/app.conf", want: "/shared/app.conf"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			stub := &linkClient{
				archiveClient: archiveClient{archive: archiveBytes(t, []tarEntry{
					{name: "app.conf", typeflag: tar.TypeReg, body: "content"},
				})},
				target: tt.target,
			}

			env := &Environment{client: stub, cfg: &Config{Timeout: time.Second}, life: lifetime.New()}

			dst := filepath.Join(t.TempDir(), "app.conf")
			require.NoError(t, env.Download(t.Context(), "/srv/app.conf", dst))

			assert.Equal(t, tt.want, stub.copied, "the copy asked for the wrong path")
		})
	}
}
