package docker

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestNormalizeRemoteResolvesARelativePathAgainstTheWorkingDirectory
// checks a relative container path is made absolute against the
// container's working directory, and against / when none is configured,
// as the daemon starts commands there. The other providers accept a
// relative path, so refusing one here made the same transfer pass on one
// provider and fail on another.
func TestNormalizeRemoteResolvesARelativePathAgainstTheWorkingDirectory(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name, path, workdir, want string
	}{
		{"absolute path ignores the working directory", "/etc/app.conf", "/srv", "/etc/app.conf"},
		{"absolute path is cleaned", "/etc//./app/../app.conf", "/srv", "/etc/app.conf"},
		{"bare name", "app", "/srv", "/srv/app"},
		{"dot-relative", "./app", "/srv", "/srv/app"},
		{"nested", "bin/app", "/srv", "/srv/bin/app"},
		{"parent", "../app", "/srv/www", "/srv/app"},
		{"dot is the working directory", ".", "/srv", "/srv"},
		{"no working directory means /", "./app", "", "/app"},
		{"cannot climb above /", "../../app", "/srv", "/app"},
		{"a relative working directory stays under /", "app", "srv", "/srv/app"},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			got, err := normalizeRemote(tc.path, tc.workdir)
			require.NoError(t, err)
			assert.Equal(t, tc.want, got)
		})
	}
}

// TestNormalizeRemoteStillRefusesAmbiguousPaths checks resolving relative
// paths did not loosen the two refusals: an empty path, and one ending in
// a separator, relative or not.
func TestNormalizeRemoteStillRefusesAmbiguousPaths(t *testing.T) {
	t.Parallel()

	for _, p := range []string{"", "  ", "dir/", "./dir/", "/srv/dir/"} {
		_, err := normalizeRemote(p, "/srv")
		require.Error(t, err, "path %q must be refused", p)
	}
}
