package invoke

import (
	"bytes"
	"io"
	"slices"
	"sync"
)

// redactedMark stands in a command's output for a secret that was there.
const redactedMark = "[redacted]"

// WithRedact hides the given secrets in everything a command writes
// through the [Executor]: each occurrence in its standard output and
// standard error is replaced with "[redacted]" before it reaches the
// caller's writers, the result of [Executor.Output] and [Executor.Text],
// the lines of [Executor.Lines], or the tail an [ExitError] carries.
//
// It is for a command given a secret — on standard input, say — that may
// quote it back when it fails. The standard-error tail is kept by the
// Executor for diagnostics and travels wherever the error does, so the
// secret is replaced before the tail is cut: one that straddles the cut
// does not survive in part. A secret split across two of the command's
// writes is found too, which costs a short delay: output that might be
// the start of a secret is held until the next write settles it, or the
// command ends.
//
// Secrets add up: the ones given to a call are hidden as well as the
// ones its executor was built with, never instead of them. An empty
// secret is ignored. Where secrets overlap or one contains another, the
// whole stretch is replaced once.
//
// Only the exact bytes are matched. A command that prints a secret
// encoded, escaped or wrapped across lines has printed something else.
//
// Output goes through the Executor to be read, so a Stdout or Stderr that
// is an *os.File is no longer handed to the command directly.
func WithRedact(secrets ...string) Option {
	return func(c *execConfig) {
		// Clipped, so the append copies: an executor's own list is
		// shared by every call made through it.
		c.secrets = slices.Clip(c.secrets)

		for _, secret := range secrets {
			if secret != "" {
				c.secrets = append(c.secrets, []byte(secret))
			}
		}
	}
}

// serialIO returns stdio with one writer given as both streams made
// safe to write from two places, when redaction is going to do that.
//
// A provider handed the same writer twice can tell, and writes it from
// one place. Through a redactor per stream it cannot, and the two would
// write the destination at once. So the destination takes its writes in
// turn. It is applied to the caller's own writers, before anything else
// wraps them and hides that they are one.
func (c execConfig) serialIO(stdio IO) IO {
	if len(c.secrets) == 0 || stdio.Stdout == nil || !sameWriter(stdio.Stdout, stdio.Stderr) {
		return stdio
	}

	shared := &serialWriter{w: stdio.Stdout}
	stdio.Stdout, stdio.Stderr = shared, shared

	return stdio
}

// redactIO returns stdio with its writers redacting the configured
// secrets, and a function that writes out whatever they still hold. It
// must be called once the command has finished and before anything reads
// what was written. With no secrets it returns stdio as given.
func (c execConfig) redactIO(stdio IO) (IO, func() error) {
	if len(c.secrets) == 0 {
		return stdio, func() error { return nil }
	}

	var flushes []func() error

	wrap := func(w io.Writer) io.Writer {
		if w == nil {
			return nil
		}

		r := newRedactor(w, c.secrets)
		flushes = append(flushes, r.Flush)

		return r
	}

	stdio.Stdout = wrap(stdio.Stdout)
	stdio.Stderr = wrap(stdio.Stderr)

	return stdio, func() error {
		var first error

		for _, flush := range flushes {
			if err := flush(); err != nil && first == nil {
				first = err
			}
		}

		return first
	}
}

// redactor is a writer that replaces every occurrence of its secrets in
// the stream passing through it.
//
// A stream arrives in writes of any size, so a secret may be split
// between two. The redactor therefore holds back any tail of what it has
// seen that could be the beginning of a secret, and decides it once more
// arrives. What it holds is always shorter than the longest secret, so
// its memory is bounded however the command writes.
//
// One stream has one writer, so it does not synchronize.
type redactor struct {
	w       io.Writer
	secrets [][]byte
	longest int

	// pending is what has been seen and not yet written on.
	pending []byte

	// covered counts the leading bytes of pending that belong to a
	// secret whose mark has already been written. They are held only
	// because a second, overlapping occurrence may begin inside them,
	// and are dropped rather than written if none does.
	covered int
}

func newRedactor(w io.Writer, secrets [][]byte) *redactor {
	r := &redactor{w: w, secrets: secrets}
	for _, secret := range secrets {
		r.longest = max(r.longest, len(secret))
	}

	return r
}

// Write implements io.Writer. It reports p as written once it is either
// passed on or held; an error is the underlying writer's.
func (r *redactor) Write(p []byte) (int, error) {
	r.pending = append(r.pending, p...)

	if err := r.emit(false); err != nil {
		return 0, err
	}

	return len(p), nil
}

// Flush writes out what is held. Nothing more is coming, so a held tail
// that began like a secret was not one.
func (r *redactor) Flush() error {
	return r.emit(true)
}

// emit writes on everything in pending that can be decided, with each
// secret in it replaced, and keeps the rest.
func (r *redactor) emit(final bool) error {
	data := r.pending

	// Bytes from keep on stay behind for the next write.
	keep := len(data)
	if !final {
		keep = r.undecidedFrom(data)
	}

	var out []byte

	// done is how far into data the output accounts for. The covered
	// bytes are accounted for already: their mark is written.
	done := r.covered

	for _, span := range r.spans(data) {
		if span.start >= keep {
			break
		}

		if span.start > done {
			out = append(out, data[done:span.start]...)
		}

		// A span that begins inside what an earlier mark covers
		// continues that secret's stretch, and one mark stands for
		// the whole of it.
		if span.start >= done {
			out = append(out, redactedMark...)
		}

		done = max(done, span.end)
	}

	if done < keep {
		out = append(out, data[done:keep]...)
		done = keep
	}

	r.covered = max(0, done-keep)
	r.pending = append(r.pending[:0], data[keep:]...)

	if len(out) == 0 {
		return nil
	}

	// A writer that takes less than it was given without saying why
	// has lost output, as io.Copy reads it and as a provider reports
	// for a writer it is handed directly.
	n, err := r.w.Write(out)
	if err == nil && n < len(out) {
		return io.ErrShortWrite
	}

	return err
}

// undecidedFrom returns the index in data from which the bytes could be
// the beginning of a secret that the next write completes, or len(data)
// when no tail of it could be.
func (r *redactor) undecidedFrom(data []byte) int {
	for i := max(0, len(data)-(r.longest-1)); i < len(data); i++ {
		tail := data[i:]

		for _, secret := range r.secrets {
			if len(tail) < len(secret) && bytes.HasPrefix(secret, tail) {
				return i
			}
		}
	}

	return len(data)
}

// span is a stretch of a stream to replace: [start, end).
type span struct{ start, end int }

// spans returns every stretch of data that a secret occupies, in order,
// with stretches that overlap joined into one. Occurrences are found
// where they overlap each other as well, so a secret that contains
// another, or runs into one, is hidden whole rather than up to wherever
// the first replacement happened to end.
func (r *redactor) spans(data []byte) []span {
	var found []span

	for _, secret := range r.secrets {
		for from := 0; ; {
			i := bytes.Index(data[from:], secret)
			if i < 0 {
				break
			}

			found = append(found, span{start: from + i, end: from + i + len(secret)})
			from += i + 1
		}
	}

	slices.SortFunc(found, func(a, b span) int { return a.start - b.start })

	merged := found[:0]

	for _, s := range found {
		if n := len(merged); n > 0 && s.start < merged[n-1].end {
			merged[n-1].end = max(merged[n-1].end, s.end)

			continue
		}

		merged = append(merged, s)
	}

	return merged
}

// sameWriter reports whether a and b are the same writer. Writers of a
// type that cannot be compared are never the same.
func sameWriter(a, b io.Writer) bool {
	same := false

	func() {
		// Comparing two values of one uncomparable type panics.
		defer func() { _ = recover() }()

		same = a == b
	}()

	return same
}

// serialWriter lets one write through at a time.
type serialWriter struct {
	mu sync.Mutex
	w  io.Writer
}

func (s *serialWriter) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	return s.w.Write(p)
}
