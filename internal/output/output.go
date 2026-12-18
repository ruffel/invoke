// Package output holds what a provider puts between a command's output
// and the caller's writers.
package output

import (
	"io"
	"sync"
)

// Sink hands a command's output to a caller's writer until that writer
// fails, then discards the rest.
//
// A transport's copy stops at the first write error, and once nothing
// reads the stream the command blocks on its next write and Wait never
// returns. Draining keeps the command able to finish, so its exit status
// is still there to report, and the writer's failure is kept to be
// reported beside it. A nil writer discards everything.
//
// A Sink may be written from more than one place at once. A transport
// that copies each stream on a goroutine of its own writes one Sink from
// two when the caller gave a single writer as both streams; see [Pair].
type Sink struct {
	mu  sync.Mutex
	w   io.Writer
	err error
}

// NewSink returns a Sink delivering to w, or discarding everything when w
// is nil.
func NewSink(w io.Writer) *Sink {
	return &Sink{w: w}
}

// Write delivers b while the writer is still taking output. It never
// fails: a writer that does is remembered, and the rest is discarded.
//
// A writer that takes less than it was given without saying why has
// failed too, as io.Copy reads it: output went missing, and the outcome
// has to say so.
func (s *Sink) Write(b []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	if s.w != nil && s.err == nil {
		n, err := s.w.Write(b)

		switch {
		case err != nil:
			s.err = err
		case n < len(b):
			s.err = io.ErrShortWrite
		}
	}

	return len(b), nil
}

// Err reports the writer's first failure, or nil.
func (s *Sink) Err() error {
	s.mu.Lock()
	defer s.mu.Unlock()

	return s.err
}

// Pair returns the sinks for a command's two output streams. One writer
// given as both gets one Sink, returned twice, so the two streams reach
// it one write at a time.
//
// A caller who gives a single buffer as both streams is asking for the
// output interleaved as it arrives, and a buffer is not safe to write
// from two goroutines. A transport that copies both streams on one
// goroutine never needs this; one that copies each on its own does.
func Pair(stdout, stderr io.Writer) (*Sink, *Sink) {
	if stdout != nil && Same(stdout, stderr) {
		shared := NewSink(stdout)

		return shared, shared
	}

	return NewSink(stdout), NewSink(stderr)
}

// Same reports whether a and b are the same writer. Writers of a type
// that cannot be compared are never the same.
func Same(a, b io.Writer) bool {
	same := false

	func() {
		// Comparing two values of one uncomparable type panics.
		defer func() { _ = recover() }()

		same = a == b
	}()

	return same
}

// FirstErr reports the first failure among sinks, in the order given.
func FirstErr(sinks ...*Sink) error {
	for _, s := range sinks {
		if err := s.Err(); err != nil {
			return err
		}
	}

	return nil
}
