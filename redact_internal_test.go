package invoke

import (
	"bytes"
	"errors"
	"io"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// redactIn passes input through a redactor in the given pieces and
// returns what came out.
func redactIn(t *testing.T, secrets []string, pieces ...string) string {
	t.Helper()

	var (
		out bytes.Buffer
		cfg execConfig
	)

	WithRedact(secrets...)(&cfg)

	r := newRedactor(&out, cfg.secrets)

	for _, piece := range pieces {
		n, err := r.Write([]byte(piece))
		require.NoError(t, err)
		require.Equal(t, len(piece), n)

		assert.Less(t, len(r.pending), max(r.longest, 1), "what is held stays shorter than the longest secret")
	}

	require.NoError(t, r.Flush())

	return out.String()
}

func TestRedactorHidesSecretsHoweverTheStreamIsCut(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name    string
		secrets []string
		input   string
		want    string
	}{
		{
			name:    "one secret",
			secrets: []string{"hunter2"},
			input:   "password hunter2 rejected\n",
			want:    "password [redacted] rejected\n",
		},
		{
			name:    "nothing to hide",
			secrets: []string{"hunter2"},
			input:   "all quiet\n",
			want:    "all quiet\n",
		},
		{
			name:    "a false start is written as it was",
			secrets: []string{"hunter2"},
			input:   "hunter gatherer hunt",
			want:    "hunter gatherer hunt",
		},
		{
			name:    "every occurrence",
			secrets: []string{"key"},
			input:   "key=key; key",
			want:    "[redacted]=[redacted]; [redacted]",
		},
		{
			name:    "a secret containing another is hidden whole",
			secrets: []string{"abc", "xxabcxx"},
			input:   "is xxabcxx or abc",
			want:    "is [redacted] or [redacted]",
		},
		{
			name:    "secrets that run into each other leave nothing between them",
			secrets: []string{"abcd", "cdef"},
			input:   "<abcdef>",
			want:    "<[redacted]>",
		},
		{
			name:    "a secret that overlaps itself",
			secrets: []string{"aXa"},
			input:   "<aXaXa> <aXa> <aXaa>",
			want:    "<[redacted]> <[redacted]> <[redacted]a>",
		},
		{
			name:    "a secret across lines",
			secrets: []string{"-----BEGIN-----\nMIIB\n-----END-----"},
			input:   "key:\n-----BEGIN-----\nMIIB\n-----END-----\ndone\n",
			want:    "key:\n[redacted]\ndone\n",
		},
		{
			name:    "an empty secret matches nothing",
			secrets: []string{"", "s"},
			input:   "as is",
			want:    "a[redacted] i[redacted]",
		},
		{
			name:    "no secrets at all",
			secrets: nil,
			input:   "as is",
			want:    "as is",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			assert.Equal(t, tt.want, redactIn(t, tt.secrets, tt.input), "in one write")

			bytewise := make([]string, 0, len(tt.input))
			for i := range len(tt.input) {
				bytewise = append(bytewise, tt.input[i:i+1])
			}

			assert.Equal(t, tt.want, redactIn(t, tt.secrets, bytewise...), "a byte at a time")

			for i := 1; i < len(tt.input); i++ {
				for j := i; j < len(tt.input); j++ {
					got := redactIn(t, tt.secrets, tt.input[:i], tt.input[i:j], tt.input[j:])
					require.Equalf(t, tt.want, got, "cut at %d and %d", i, j)
				}
			}
		})
	}
}

func TestRedactorReportsTheWritersError(t *testing.T) {
	t.Parallel()

	refused := errors.New("refused")

	var cfg execConfig

	WithRedact("secret")(&cfg)

	r := newRedactor(failingWriter{refused}, cfg.secrets)

	_, err := r.Write([]byte("plain text"))
	require.ErrorIs(t, err, refused)

	held := newRedactor(failingWriter{refused}, cfg.secrets)

	_, err = held.Write([]byte("sec"))
	require.NoError(t, err, "a held write has reached no writer yet")
	require.ErrorIs(t, held.Flush(), refused)
}

func TestRedactorReportsAShortWrite(t *testing.T) {
	t.Parallel()

	var cfg execConfig

	WithRedact("secret")(&cfg)

	r := newRedactor(shortWriter{}, cfg.secrets)

	_, err := r.Write([]byte("plain text"))
	require.ErrorIs(t, err, io.ErrShortWrite, "output a writer dropped without saying so must not pass for written")
}

// shortWriter takes one byte less than it is given, and says nothing.
type shortWriter struct{}

func (shortWriter) Write(p []byte) (int, error) { return len(p) - 1, nil }

func TestSameWriterToleratesTypesThatCannotBeCompared(t *testing.T) {
	t.Parallel()

	var buf bytes.Buffer

	assert.True(t, sameWriter(&buf, &buf))
	assert.False(t, sameWriter(&buf, &bytes.Buffer{}))
	assert.False(t, sameWriter(uncomparableWriter{}, uncomparableWriter{}), "comparing these panics; they are not the same")
}

type uncomparableWriter struct{ _ []byte }

func (uncomparableWriter) Write(p []byte) (int, error) { return len(p), nil }

type failingWriter struct{ err error }

func (w failingWriter) Write([]byte) (int, error) { return 0, w.err }

func TestWithRedactAddsToTheSecretsAlreadySet(t *testing.T) {
	t.Parallel()

	var base execConfig

	WithRedact("one")(&base)

	first, second := base, base

	WithRedact("two")(&first)
	WithRedact("three")(&second)

	assert.Equal(t, [][]byte{[]byte("one"), []byte("two")}, first.secrets)
	assert.Equal(t, [][]byte{[]byte("one"), []byte("three")}, second.secrets,
		"two calls sharing an executor's secrets must not write into each other's")
	assert.Equal(t, [][]byte{[]byte("one")}, base.secrets)
}
