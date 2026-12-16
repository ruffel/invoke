package docker

import (
	"archive/tar"
	"bytes"
	"os"
	"path/filepath"
	"testing"

	"github.com/ruffel/invoke"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestExtractKeepsAFileNamedLikeATemporaryLink checks an archive's file
// arrives whatever it is called. A link was once put in place through a
// temporary named after it, and whatever already had that name was
// removed to clear the way, though the archive had just delivered it.
func TestExtractKeepsAFileNamedLikeATemporaryLink(t *testing.T) {
	t.Parallel()

	var archive bytes.Buffer

	tw := tar.NewWriter(&archive)

	content := []byte("the caller's own")

	require.NoError(t, tw.WriteHeader(&tar.Header{Name: "root/", Typeflag: tar.TypeDir, Mode: 0o755}))
	require.NoError(t, tw.WriteHeader(&tar.Header{
		Name: "root/.invoke-link-link.txt.tmp", Typeflag: tar.TypeReg, Mode: 0o644, Size: int64(len(content)),
	}))
	_, err := tw.Write(content)
	require.NoError(t, err)
	require.NoError(t, tw.WriteHeader(&tar.Header{Name: "root/link.txt", Typeflag: tar.TypeSymlink, Linkname: "real.txt"}))
	require.NoError(t, tw.Close())

	dst := t.TempDir()

	require.NoError(t, extractTree(t.Context(), tar.NewReader(&archive), dst, invoke.TransferConfig{}, nil))

	got, err := os.ReadFile(filepath.Join(dst, "root", ".invoke-link-link.txt.tmp"))
	require.NoError(t, err, "a file named like a temporary link was lost")
	assert.Equal(t, content, got)

	target, err := os.Readlink(filepath.Join(dst, "root", "link.txt"))
	require.NoError(t, err)
	assert.Equal(t, "real.txt", target)
}
