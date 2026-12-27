package transfer

import (
	"context"
	"errors"
	"sync"

	"github.com/ruffel/invoke"
)

// Concurrency is how much of a tree copy runs at once.
type Concurrency struct {
	// Entries is how many files and links are copied at once, and how many
	// directories are created or listed at once beside them. What a small
	// entry costs is waiting for answers, so these are worth overlapping
	// for as long as the link takes to answer.
	Entries int

	// Large is how many of those may be large files. A large file keeps
	// the link busy by itself, and buffers what it has in flight, so more
	// of them cost memory and gain nothing.
	Large int
}

// largeFile is the size past which a file counts as large: 64 files of up
// to this size have as much in flight as 8 of any size over SFTP.
const largeFile = 256 << 10

// unknownSize is given for a file whose size has not been asked for, which
// is counted as large.
const unknownSize = largeFile + 1

// ConcurrencyHinter is implemented by an FS that benefits from copying
// several entries at once — a request-response transport whose per-file
// cost is round trips. CopyConcurrency is what it prefers for tree copies
// touching this side.
type ConcurrencyHinter interface {
	CopyConcurrency() Concurrency
}

// treeConcurrency resolves how much of a tree copy runs at once: the
// caller's explicit choice when one was made, and otherwise the larger
// preference of the two sides — so a transfer overlaps round trips when
// either endpoint is bound by them, and stays sequential when neither
// is.
func treeConcurrency(cfg invoke.TransferConfig, src, dst FS) Concurrency {
	if cfg.Concurrency >= 1 {
		return Concurrency{Entries: cfg.Concurrency, Large: cfg.Concurrency}
	}

	resolved := Concurrency{Entries: 1, Large: 1}

	for _, side := range []FS{src, dst} {
		if hinter, ok := side.(ConcurrencyHinter); ok {
			hint := hinter.CopyConcurrency()
			resolved.Entries = max(resolved.Entries, hint.Entries)
			resolved.Large = max(resolved.Large, hint.Large)
		}
	}

	return resolved
}

// copyPool runs file copies on a bounded set of workers, and the walk that
// finds them on a bounded set of its own, canceling everything in flight
// after the first failure.
//
// The two are apart so that they cannot wait for each other: a walk blocks
// until a worker is free to take what it found, and a worker never waits
// for a walk.
type copyPool struct {
	ctx    context.Context //nolint:containedctx // The pool is one tree copy's scope, not a stored object.
	cancel context.CancelFunc
	tasks  chan func(context.Context) error
	wg     sync.WaitGroup

	// large and walks hold a token for each large file being copied and
	// each directory being walked on a goroutine of its own. The walk from
	// the root needs no token, so walks has room for one fewer than may be
	// under way at once.
	large   chan struct{}
	walks   chan struct{}
	walking sync.WaitGroup

	mu    sync.Mutex
	first error
}

// newCopyPool starts the workers serving submitted copies under a context
// the first failure cancels.
func newCopyPool(ctx context.Context, width Concurrency) *copyPool {
	poolCtx, cancel := context.WithCancel(ctx)

	p := &copyPool{
		ctx:    poolCtx,
		cancel: cancel,
		tasks:  make(chan func(context.Context) error),
		large:  make(chan struct{}, width.Large),
		walks:  make(chan struct{}, width.Entries-1),
	}

	p.wg.Add(width.Entries)

	for range width.Entries {
		go func() {
			defer p.wg.Done()

			for task := range p.tasks {
				// A copy already failed: drain without running rather
				// than starting work whose transfer is decided.
				if p.ctx.Err() != nil {
					continue
				}

				if err := task(p.ctx); err != nil {
					p.fail(err)
				}
			}
		}()
	}

	return p
}

// fail cancels the copy and records err as the transfer's outcome —
// unless err is only the cancellation's own echo. A copy interrupted
// because something else failed reports the context error it was
// stopped with, and recording that would let an echo outrace the cause
// it echoes.
func (p *copyPool) fail(err error) {
	p.cancel()

	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return
	}

	p.mu.Lock()
	defer p.mu.Unlock()

	if p.first == nil {
		p.first = err
	}
}

// submit queues the copy of one entry of the given size. It blocks while
// every worker is busy, or as many large files as are allowed are being
// copied — the backpressure that keeps the walk from racing ahead of the
// copies — and drops the task once the copy is canceled, where running it
// could only fail.
func (p *copyPool) submit(size int64, task func(context.Context) error) {
	if size > largeFile {
		select {
		case p.large <- struct{}{}:
		case <-p.ctx.Done():
			return
		}

		copyLarge := task
		task = func(ctx context.Context) error {
			defer func() { <-p.large }()

			return copyLarge(ctx)
		}
	}

	select {
	case p.tasks <- task:
	case <-p.ctx.Done():
	}
}

// fork walks one directory beside the caller's own walk, or as part of it
// when as many as are allowed are being walked already. The failure of one
// walked beside it is the pool's to report, not this return value.
func (p *copyPool) fork(walk func() error) error {
	select {
	case p.walks <- struct{}{}:
	default:
		return walk()
	}

	p.walking.Go(func() {
		defer func() { <-p.walks }()

		if err := walk(); err != nil {
			p.fail(err)
		}
	})

	return nil
}

// wait drains the pool, once the walk that was started from the root has
// returned, and returns the first recorded failure, if any.
func (p *copyPool) wait() error {
	p.walking.Wait()
	close(p.tasks)
	p.wg.Wait()
	p.cancel()

	p.mu.Lock()
	defer p.mu.Unlock()

	return p.first
}
