package output_test

import (
	"bytes"
	"errors"
	"io"
	"sync"
	"testing"

	"github.com/ruffel/invoke/internal/output"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

var errRefused = errors.New("refused")

// refusingWriter takes one write and refuses every one after it.
type refusingWriter struct {
	taken bytes.Buffer
	calls int
}

func (w *refusingWriter) Write(p []byte) (int, error) {
	w.calls++
	if w.calls > 1 {
		return 0, errRefused
	}

	return w.taken.Write(p)
}

func TestSinkDrainsPastAFailingWriter(t *testing.T) {
	t.Parallel()

	w := &refusingWriter{}
	sink := output.NewSink(w)

	for _, chunk := range []string{"first ", "second ", "third"} {
		n, err := sink.Write([]byte(chunk))
		require.NoError(t, err, "a Sink never fails the copy delivering to it")
		assert.Len(t, chunk, n)
	}

	assert.Equal(t, "first ", w.taken.String(), "output stops reaching the writer at its first failure")
	assert.Equal(t, 2, w.calls, "a writer that failed is not asked again")
	require.ErrorIs(t, sink.Err(), errRefused, "the failure is kept for the outcome")
}

// shortWriter takes one byte fewer than it is given, and says nothing.
type shortWriter struct{}

func (shortWriter) Write(p []byte) (int, error) { return max(len(p)-1, 0), nil }

// TestSinkReadsAShortWriteAsAFailure checks a writer that drops part of its
// output without an error is remembered as having failed, as io.Copy would
// report it: the output did not all arrive.
func TestSinkReadsAShortWriteAsAFailure(t *testing.T) {
	t.Parallel()

	sink := output.NewSink(shortWriter{})

	n, err := sink.Write([]byte("lost a byte"))
	require.NoError(t, err, "a Sink never fails the copy delivering to it")
	assert.Equal(t, 11, n)
	require.ErrorIs(t, sink.Err(), io.ErrShortWrite)
}

func TestNilWriterDiscards(t *testing.T) {
	t.Parallel()

	sink := output.NewSink(nil)

	n, err := sink.Write([]byte("gone"))
	require.NoError(t, err)
	assert.Equal(t, 4, n)
	require.NoError(t, sink.Err())
}

func TestFirstErrIsOrdered(t *testing.T) {
	t.Parallel()

	fine := output.NewSink(&bytes.Buffer{})
	_, _ = fine.Write([]byte("ok"))

	failed := output.NewSink(&refusingWriter{calls: 1})
	_, _ = failed.Write([]byte("refused"))

	require.NoError(t, output.FirstErr(fine, fine))
	require.ErrorIs(t, output.FirstErr(fine, failed), errRefused)
	require.ErrorIs(t, output.FirstErr(failed, fine), errRefused)
}

func TestPairGivesOneWriterOneSink(t *testing.T) {
	t.Parallel()

	var buf, other bytes.Buffer

	stdout, stderr := output.Pair(&buf, &buf)
	assert.Same(t, stdout, stderr, "one writer given as both streams must get one sink")

	stdout, stderr = output.Pair(&buf, &other)
	assert.NotSame(t, stdout, stderr, "two writers must keep a sink each")

	stdout, stderr = output.Pair(nil, nil)
	assert.NotSame(t, stdout, stderr, "nothing is shared when nothing is given")
}

// TestPairedSinkTakesBothStreamsAtOnce writes the shared sink the way a
// transport with a copy per stream does. The race detector is the check
// that the buffer was written one write at a time; the length is the
// check that nothing was lost.
func TestPairedSinkTakesBothStreamsAtOnce(t *testing.T) {
	t.Parallel()

	const writes = 1000

	var buf bytes.Buffer

	stdout, stderr := output.Pair(&buf, &buf)

	var wg sync.WaitGroup

	for _, sink := range []*output.Sink{stdout, stderr} {
		wg.Go(func() {
			for range writes {
				_, _ = sink.Write([]byte("line\n"))
			}
		})
	}

	wg.Wait()

	require.NoError(t, output.FirstErr(stdout, stderr))
	assert.Equal(t, 2*writes*len("line\n"), buf.Len())
}

func TestSameToleratesTypesThatCannotBeCompared(t *testing.T) {
	t.Parallel()

	var buf bytes.Buffer

	assert.True(t, output.Same(&buf, &buf), "a writer is the same as itself")
	assert.False(t, output.Same(&buf, &bytes.Buffer{}), "two buffers are two writers")
	assert.False(t, output.Same(uncomparableWriter{}, uncomparableWriter{}),
		"comparing these panics; they are not the same")
}

type uncomparableWriter struct{ _ []byte }

func (uncomparableWriter) Write(p []byte) (int, error) { return len(p), nil }
