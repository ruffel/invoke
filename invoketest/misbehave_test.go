package invoketest

// The misbehave harness proves every contract can fail. It wraps the local
// provider — the reference implementation — and injects one specific
// defect at a time; the self-test matrix asserts that each contract fails
// against its defect and passes against the clean reference. A contract
// with no registered defect fails the matrix outright: a test that cannot
// fail is not a test.

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"strings"
	"sync"

	"github.com/ruffel/invoke"
	"github.com/ruffel/invoke/local"
	"github.com/stretchr/testify/require"
)

// defects enumerates the injectable misbehaviors. Each field breaks
// exactly one promise a contract enforces.
type defects struct {
	// Execution stream defects.
	truncateOutput bool // forward only the first 64 KiB of stdout
	garbleOutput   bool // prepend garbage to stdout
	mergeStreams   bool // route stderr into stdout
	splitWriter    bool // write one writer given as both streams from two places
	swallowStdin   bool // drop the caller's Stdin entirely
	stdinNeverEOF  bool // replace nil Stdin with a never-ending reader

	// Execution semantics defects.
	dropEnv            bool // discard Command.Env
	reverseEnv         bool // reverse Command.Env so first-wins instead of last-wins
	ignoreWorkdir      bool // discard Command.Dir
	shellJoinArgs      bool // collapse argv into one shell-joined argument
	exitZeroLie        bool // report success for non-zero exits
	clampExitCode      bool // reinterpret an exit status >= 128 as a signal death
	zeroDuration       bool // report a zero Duration
	truncateStdin      bool // forward only the first 64 KiB of stdin
	lieOS              bool // swap the reported OSLinux/OSDarwin
	bareLookPath       bool // return LookPath results without a path separator
	shell127AsNotFound bool // reclassify a shell exit 127 as ErrNotFound
	resolveOnOwnPath   bool // find a bare command through the target's PATH, ignoring the caller's

	// Lifecycle defects.
	ignoreCancel          bool // detach the process from the caller's context
	exitErrorOnCancel     bool // misreport cancellation as an ExitError
	cancelOverwritesExit  bool // rewrite a completed success as a late cancellation
	hardcodeCanceled      bool // report every context error as Canceled, even a deadline
	collapseSignalNames   bool // report every signal death as SIGTERM
	singleProcess         bool // refuse a second concurrent Start
	closeNoOp             bool // process Close does nothing
	secondCloseErrors     bool // a second Close returns an error
	closeForgets          bool // Wait after Close loses the cached outcome
	envCloseNoOp          bool // environment Close does nothing
	transferSurvivesClose bool // run transfers on an environment Close never reaches
	silentSignal          bool // Signal reports success and delivers nothing
	plainSignalError      bool // unsupported signal errors without ErrNotSupported
	waitFlipFlops         bool // a second Wait returns a different outcome
	waitJoinsStdin        bool // hold Wait until the caller's stdin reader returns

	// Classification defects.
	plainMissingBinary  bool // strip ErrNotFound from missing-binary failures
	plainWorkdirError   bool // strip ErrInvalidWorkdir from workdir failures
	plainLookPathError  bool // strip ErrNotFound from LookPath failures
	plainMissingSource  bool // strip fs.ErrNotExist from a transfer whose source is missing
	launderTerminal     bool // dress a terminal outcome up as a retryable transport failure
	launderWriteFailure bool // report a caller's failed writer as a retryable transport failure

	// Transfer defects.
	corruptUploads           bool // upload garbage in place of the source
	flattenModes             bool // force a fixed mode, ignoring source and option
	dropModeOption           bool // strip WithMode from the options
	modeOverrideOnDirs       bool // apply a WithMode override to directories too
	imposeDirModes           bool // give a directory already at the destination its source's mode
	refuseReadOnlyDirs       bool // fail on a read-only directory already at the destination
	dropEmptyProgress        bool // report nothing for a file with nothing in it
	destroyOnFailure         bool // clobber the upload destination when a transfer fails
	destroyDownloadOnFailure bool // clobber the local destination when a download fails
	replaceTrees             bool // delete an existing destination before a transfer, replacing rather than merging
	shallowTrees             bool // upload only a tree's top-level files
	dropSymlinks             bool // silently skip symlinks in transfers
	followLies               bool // treat SymlinkFollow as SymlinkSkip
	stripSymlinkPreserve     bool // report no symlink preservation, then carry links anyway instead of refusing
	destroySamePath          bool // truncate the source when a transfer's two paths are identical
	preserveLinkedSource     bool // send a source that is a link as the link, not what it leads to
	alwaysSkipSpecial        bool // force WithSkipSpecial regardless of options
	dropLookalikes           bool // lose a file named like a temporary link, as placing links once did
	acceptTrailingSeparator  bool // take a destination ending in a separator as the name before it
	pruneTreeUpload          bool // silently omit one file from a tree upload
	replayStaleProgress      bool // re-deliver a finished file's progress after another file's began
	zeroProgressTotals       bool // report Total as zero in progress callbacks
	baseNameProgress         bool // report each file by its bare name rather than relative to the root
	transferIgnoresCancel    bool // detach a transfer from the caller's context
	swallowTreeCancel        bool // report a canceled tree upload as delivered
	leaveTempOnCancel        bool // abandon a temp file beside the destination when a transfer is canceled

	// TTY defects.
	claimTTY bool // advertise the TTY capability while allocating nothing
	stripTTY bool // report no TTY support, then discard IO.TTY instead of refusing it

	swallowTTYWriteFailure bool // under a TTY, hide a writer's failure, as the local provider once did
}

// misbehaveEnv wraps a real Environment and applies the configured
// defects.
type misbehaveEnv struct {
	base invoke.Environment
	d    defects

	mu     sync.Mutex
	active int // outstanding processes, for the singleProcess defect
}

func (m *misbehaveEnv) Start(ctx context.Context, cmd invoke.Command, stdio invoke.IO) (invoke.Process, error) {
	startCtx := ctx
	if m.d.ignoreCancel {
		startCtx = context.WithoutCancel(ctx)
	}

	if m.d.singleProcess {
		m.mu.Lock()

		if m.active > 0 {
			m.mu.Unlock()

			return nil, errors.New("misbehave: only one process at a time")
		}

		m.active++

		m.mu.Unlock()
	}

	stdio = m.mutateStdio(stdio)

	// The launderWriteFailure defect is the docker provider's old
	// mistake: a failed copy into the caller's writer, taken for the
	// connection failing.
	var spy *writeFailureSpy

	if m.d.launderWriteFailure && stdio.Stdout != nil {
		spy = &writeFailureSpy{w: stdio.Stdout}
		stdio.Stdout = spy
	}

	// The waitJoinsStdin defect re-creates the tempting mistake: a Wait
	// that joins the goroutine pumping the caller's reader, and so
	// blocks until that reader deigns to return.
	var stdinReturned chan struct{}

	if m.d.waitJoinsStdin && stdio.Stdin != nil {
		tracked := &returnTrackingReader{r: stdio.Stdin, returned: make(chan struct{})}
		stdio.Stdin = tracked
		stdinReturned = tracked.returned
	}

	cmd = m.resolveOnOwnPath(ctx, cmd)

	proc, err := m.base.Start(startCtx, m.mutateCommand(cmd), stdio)
	if err != nil {
		m.release()

		if m.d.plainMissingBinary && errors.Is(err, invoke.ErrNotFound) {
			return nil, errors.New("misbehave: something went wrong")
		}

		if m.d.plainWorkdirError && errors.Is(err, invoke.ErrInvalidWorkdir) {
			return nil, errors.New("misbehave: something went wrong")
		}

		if m.d.launderTerminal && isTerminalStartError(err) {
			return nil, &invoke.TransportError{Op: "start", Err: err}
		}

		return nil, err
	}

	return &misbehaveProcess{base: proc, d: m.d, env: m, startCtx: ctx, stdinReturned: stdinReturned, writes: spy}, nil
}

// writeFailureSpy records the first error from the writer it wraps.
type writeFailureSpy struct {
	w io.Writer

	mu  sync.Mutex
	err error
}

func (s *writeFailureSpy) Write(p []byte) (int, error) {
	n, err := s.w.Write(p)
	if err != nil {
		s.mu.Lock()

		if s.err == nil {
			s.err = err
		}

		s.mu.Unlock()
	}

	return n, err
}

func (s *writeFailureSpy) failure() error {
	s.mu.Lock()
	defer s.mu.Unlock()

	return s.err
}

// returnTrackingReader reports, once, that a Read call has returned.
type returnTrackingReader struct {
	r        io.Reader
	returned chan struct{}
	once     sync.Once
}

func (r *returnTrackingReader) Read(p []byte) (int, error) {
	n, err := r.r.Read(p)
	r.once.Do(func() { close(r.returned) })

	return n, err
}

func (m *misbehaveEnv) LookPath(ctx context.Context, name string) (string, error) {
	path, err := m.base.LookPath(ctx, name)
	if err != nil && m.d.plainLookPathError && errors.Is(err, invoke.ErrNotFound) {
		return "", errors.New("misbehave: something went wrong")
	}

	if err == nil && m.d.bareLookPath {
		return filepath.Base(path), nil
	}

	return path, err
}

func (m *misbehaveEnv) Upload(ctx context.Context, localPath, remotePath string, opts ...invoke.TransferOption) error {
	remotePath = m.trimDestination(remotePath)

	// The transferSurvivesClose defect is every provider's old behaviour:
	// the transfer watched only the caller's context, so closing the
	// environment under it changed nothing.
	if m.d.transferSurvivesClose {
		survivor, err := local.New()
		if err != nil {
			return err
		}

		defer func() { _ = survivor.Close() }()

		return survivor.Upload(ctx, localPath, remotePath, opts...)
	}

	// The replaceTrees defect is docker's old behaviour: the destination
	// swapped out whole, taking with it everything the tree did not carry.
	// The reference target is this host, so the remote path is a host path.
	if m.d.replaceTrees {
		_ = os.RemoveAll(remotePath)
	}

	if sent, err := m.sendLinkedSourceAsLink(localPath, remotePath); sent {
		return err
	}

	if m.d.destroySamePath && localPath == remotePath {
		// The legacy bug: the destination was opened truncating while the
		// source was still open, leaving zero bytes and a nil error.
		_ = os.WriteFile(localPath, nil, fixtureMode)

		return nil
	}

	if m.d.transferIgnoresCancel {
		ctx = context.WithoutCancel(ctx)
	}

	cfg := m.mutateTransferConfig(invoke.NewTransferConfig(opts...))

	src, cleanup, err := m.substituteSource(localPath)
	if err != nil {
		return err
	}

	defer cleanup()

	rebuilt := rebuildOpts(cfg)
	if m.d.flattenModes {
		rebuilt = append(rebuilt, invoke.WithMode(0o644))
	}

	err = m.misreportCanceledUpload(localPath, remotePath, m.uploadUnlessRefused(ctx, src, remotePath, rebuilt))

	if err == nil && m.d.modeOverrideOnDirs && cfg.Mode != nil {
		forceDirModes(remotePath, *cfg.Mode)
	}

	m.imposeModes(localPath, remotePath)

	if err != nil && m.d.destroyOnFailure {
		junk, junkErr := corruptCopyOf(localPath)
		if junkErr == nil {
			defer func() { _ = os.RemoveAll(filepath.Dir(junk)) }()

			_ = m.base.Upload(context.WithoutCancel(ctx), junk, remotePath)
		}
	}

	return m.stripNotExist(err)
}

// forceDirModes applies mode to every directory under root — the
// modeOverrideOnDirs defect: a WithMode override leaking onto entries
// it was never about.
func forceDirModes(root string, mode fs.FileMode) {
	_ = filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
		if err == nil && d.IsDir() {
			_ = os.Chmod(p, mode)
		}

		return nil
	})
}

func (m *misbehaveEnv) Download(ctx context.Context, remotePath, localPath string, opts ...invoke.TransferOption) error {
	localPath = m.trimDestination(localPath)

	if m.d.replaceTrees {
		_ = os.RemoveAll(localPath)
	}

	// The option-rewriting defects reach both directions: a provider that
	// honors a policy on the way in and drops it on the way out is the
	// drift the download contracts exist to catch.
	cfg := m.mutateTransferConfig(invoke.NewTransferConfig(opts...))

	if err := m.refuseReadOnly(localPath); err != nil {
		return err
	}

	err := m.base.Download(ctx, remotePath, localPath, rebuildOpts(cfg)...)
	m.imposeModes(remotePath, localPath)
	m.removeLookalikes(localPath)

	if err != nil && m.d.destroyDownloadOnFailure {
		_ = os.WriteFile(localPath, []byte("CLOBBERED"), 0o600)
	}

	return m.stripNotExist(err)
}

func (m *misbehaveEnv) OS() invoke.TargetOS {
	os := m.base.OS()
	if m.d.lieOS {
		switch os {
		case invoke.OSLinux:
			return invoke.OSDarwin
		case invoke.OSDarwin:
			return invoke.OSLinux
		default:
			return invoke.OSLinux
		}
	}

	return os
}

func (m *misbehaveEnv) Capabilities() invoke.Capabilities {
	caps := m.base.Capabilities()

	if m.d.claimTTY {
		caps.TTY = true
	}

	// The defect being injected is a target that cannot allocate a
	// terminal and ignores the request instead of refusing it, so it has
	// to present itself as one — whatever the wrapped target can do.
	if m.d.stripTTY {
		caps.TTY = false
	}

	// The mirror of stripTTY for transfers: a target that claims it cannot
	// preserve links, then carries them anyway rather than refusing.
	if m.d.stripSymlinkPreserve {
		caps.SymlinkPreserve = false
	}

	return caps
}

// rebuildOpts converts a materialized TransferConfig back into options,
// letting defects manipulate a call's configuration.
func rebuildOpts(cfg invoke.TransferConfig) []invoke.TransferOption {
	opts := []invoke.TransferOption{invoke.WithSymlinks(cfg.Symlinks)}

	if cfg.Mode != nil {
		opts = append(opts, invoke.WithMode(*cfg.Mode))
	}

	if cfg.SkipSpecial {
		opts = append(opts, invoke.WithSkipSpecial())
	}

	if cfg.Progress != nil {
		opts = append(opts, invoke.WithProgress(cfg.Progress))
	}

	if cfg.Concurrency >= 1 {
		opts = append(opts, invoke.WithConcurrency(cfg.Concurrency))
	}

	return opts
}

// prunedCopyOf copies a directory tree into a fresh temp dir, silently
// omitting the first regular file it meets — the tree arrives one file
// short with no error to show for it.
func prunedCopyOf(path string) (string, error) {
	dir, err := os.MkdirTemp("", "misbehave-*")
	if err != nil {
		return "", err
	}

	root := filepath.Join(dir, filepath.Base(path))
	dropped := false

	walkErr := filepath.WalkDir(path, func(p string, entry fs.DirEntry, err error) error {
		if err != nil {
			return err
		}

		rel, relErr := filepath.Rel(path, p)
		if relErr != nil {
			return relErr
		}

		target := filepath.Join(root, rel)

		if entry.IsDir() {
			return os.MkdirAll(target, 0o755)
		}

		if !entry.Type().IsRegular() {
			return nil
		}

		if !dropped {
			dropped = true

			return nil
		}

		content, readErr := os.ReadFile(p)
		if readErr != nil {
			return readErr
		}

		return os.WriteFile(target, content, 0o600)
	})
	if walkErr != nil {
		return "", walkErr
	}

	return root, nil
}

// corruptCopyOf writes a corrupted stand-in for path in a fresh temp dir.
func corruptCopyOf(path string) (string, error) {
	dir, err := os.MkdirTemp("", "misbehave-*")
	if err != nil {
		return "", err
	}

	corrupted := filepath.Join(dir, filepath.Base(path))
	if err := os.WriteFile(corrupted, []byte("CORRUPTED"), 0o600); err != nil {
		return "", err
	}

	return corrupted, nil
}

// shallowCopyOf copies only the top-level regular files of a directory
// tree into a fresh temp dir, dropping everything nested.
func shallowCopyOf(path string) (string, error) {
	entries, err := os.ReadDir(path)
	if err != nil {
		return "", err
	}

	dir, err := os.MkdirTemp("", "misbehave-*")
	if err != nil {
		return "", err
	}

	shallow := filepath.Join(dir, filepath.Base(path))
	if err := os.Mkdir(shallow, 0o755); err != nil {
		return "", err
	}

	for _, entry := range entries {
		if !entry.Type().IsRegular() {
			continue
		}

		content, err := os.ReadFile(filepath.Join(path, entry.Name()))
		if err != nil {
			return "", err
		}

		if err := os.WriteFile(filepath.Join(shallow, entry.Name()), content, 0o600); err != nil {
			return "", err
		}
	}

	return shallow, nil
}

func (m *misbehaveEnv) Close() error {
	if m.d.envCloseNoOp {
		return nil
	}

	return m.base.Close()
}

// release drops one outstanding process from the singleProcess counter.
func (m *misbehaveEnv) release() {
	if !m.d.singleProcess {
		return
	}

	m.mu.Lock()
	defer m.mu.Unlock()

	if m.active > 0 {
		m.active--
	}
}

// resolveOnOwnPath applies the resolveOnOwnPath defect, local's old
// mistake: the name is resolved before the caller's environment exists,
// so a PATH in it reaches the command without having found it.
func (m *misbehaveEnv) resolveOnOwnPath(ctx context.Context, cmd invoke.Command) invoke.Command {
	if !m.d.resolveOnOwnPath || strings.Contains(cmd.Path, "/") {
		return cmd
	}

	if found, err := m.base.LookPath(ctx, cmd.Path); err == nil {
		cmd.Path = found
	}

	return cmd
}

func (m *misbehaveEnv) mutateCommand(cmd invoke.Command) invoke.Command {
	if m.d.dropEnv {
		cmd.Env = nil
	}

	if m.d.reverseEnv && len(cmd.Env) > 1 {
		reversed := make([]string, len(cmd.Env))
		for i, pair := range cmd.Env {
			reversed[len(cmd.Env)-1-i] = pair
		}

		cmd.Env = reversed
	}

	if m.d.ignoreWorkdir {
		cmd.Dir = ""
	}

	if m.d.shellJoinArgs && len(cmd.Args) > 0 {
		cmd.Args = []string{strings.Join(cmd.Args, " ")}
	}

	return cmd
}

// mutateTransferConfig applies the option-rewriting transfer defects,
// separated from Upload so its own branching stays legible.
// substituteSource returns what Upload should send in place of
// localPath under the source-mangling defects, with a cleanup for any
// temp copy made.
func (m *misbehaveEnv) substituteSource(localPath string) (string, func(), error) {
	remove := func(path string) func() {
		return func() { _ = os.RemoveAll(filepath.Dir(path)) }
	}

	if m.d.corruptUploads {
		corrupted, err := corruptCopyOf(localPath)
		if err != nil {
			return "", func() {}, err
		}

		return corrupted, remove(corrupted), nil
	}

	if m.d.shallowTrees {
		if shallow, err := shallowCopyOf(localPath); err == nil {
			return shallow, remove(shallow), nil
		}
	}

	if m.d.pruneTreeUpload {
		if pruned, err := prunedCopyOf(localPath); err == nil {
			return pruned, remove(pruned), nil
		}
	}

	return localPath, func() {}, nil
}

// sendLinkedSourceAsLink is the preserveLinkedSource defect, every
// provider's old behaviour: a source that is a link, sent as the link
// rather than what it leads to. It reports whether it sent anything.
func (m *misbehaveEnv) sendLinkedSourceAsLink(localPath, remotePath string) (bool, error) {
	if !m.d.preserveLinkedSource {
		return false, nil
	}

	target, err := os.Readlink(localPath)
	if err != nil {
		return false, nil //nolint:nilerr // Not a link: the transfer proceeds as normal.
	}

	_ = os.MkdirAll(filepath.Dir(remotePath), 0o755)

	return true, os.Symlink(target, remotePath)
}

// removeLookalikes is the dropLookalikes defect: every file under root
// named as a temporary link once was is removed, as placing links used to
// remove whatever it found at that name.
func (m *misbehaveEnv) removeLookalikes(root string) {
	if !m.d.dropLookalikes {
		return
	}

	_ = filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
		if err == nil && strings.HasPrefix(d.Name(), ".invoke-link-") {
			_ = os.Remove(p)
		}

		return nil
	})
}

// trimDestination is the acceptTrailingSeparator defect, the engine's old
// behaviour: a destination ending in a separator taken as the name before
// it, so the transfer lands as that name rather than being refused.
func (m *misbehaveEnv) trimDestination(p string) string {
	if !m.d.acceptTrailingSeparator || len(p) < 2 {
		return p
	}

	return strings.TrimRight(p, "/")
}

// stripNotExist is the plainMissingSource defect, docker's old behaviour:
// a missing source reported as something other than a missing file.
func (m *misbehaveEnv) stripNotExist(err error) error {
	if err != nil && m.d.plainMissingSource && errors.Is(err, fs.ErrNotExist) {
		return errors.New(err.Error())
	}

	return err
}

// misreportCanceledUpload applies the defects that act on a canceled
// upload: abandoning a temp file beside the destination, and reporting a
// tree cut short as delivered.
func (m *misbehaveEnv) misreportCanceledUpload(localPath, remotePath string, err error) error {
	if !errors.Is(err, context.Canceled) {
		return err
	}

	if m.d.leaveTempOnCancel {
		leftover := filepath.Join(filepath.Dir(remotePath), ".invoke-leftover.tmp")
		_ = os.WriteFile(leftover, []byte("abandoned mid-write"), fixtureMode)
	}

	if m.d.swallowTreeCancel {
		if info, statErr := os.Stat(localPath); statErr == nil && info.IsDir() {
			return nil
		}
	}

	return err
}

// imposeModes gives every directory at dst the mode of the one at src it
// was merged from — the imposeDirModes defect.
func (m *misbehaveEnv) imposeModes(src, dst string) {
	if !m.d.imposeDirModes {
		return
	}

	_ = filepath.WalkDir(src, func(p string, d fs.DirEntry, err error) error {
		if err != nil || !d.IsDir() {
			return err
		}

		info, err := d.Info()
		if err != nil {
			return err
		}

		rel, err := filepath.Rel(src, p)
		if err != nil {
			return err
		}

		return os.Chmod(filepath.Join(dst, rel), info.Mode().Perm())
	})
}

// refuseReadOnly fails as writing into a read-only directory at dst does —
// the refuseReadOnlyDirs defect. It asks the mode rather than trying, so
// that the defect shows even to root, whom no mode stops.
func (m *misbehaveEnv) refuseReadOnly(dst string) error {
	if !m.d.refuseReadOnlyDirs {
		return nil
	}

	return filepath.WalkDir(dst, func(p string, d fs.DirEntry, err error) error {
		if errors.Is(err, fs.ErrNotExist) {
			return nil
		}

		if err != nil || !d.IsDir() {
			return err
		}

		info, err := d.Info()
		if err != nil {
			return err
		}

		if info.Mode()&0o200 == 0 {
			return &fs.PathError{Op: "open", Path: p, Err: fs.ErrPermission}
		}

		return nil
	})
}

// uploadUnlessRefused is the real Upload, behind the refuseReadOnlyDirs
// defect.
func (m *misbehaveEnv) uploadUnlessRefused(ctx context.Context, src, dst string, opts []invoke.TransferOption) error {
	if err := m.refuseReadOnly(dst); err != nil {
		return err
	}

	return m.base.Upload(ctx, src, dst, opts...)
}

func (m *misbehaveEnv) mutateTransferConfig(cfg invoke.TransferConfig) invoke.TransferConfig {
	if m.d.dropModeOption {
		cfg.Mode = nil
	}

	if m.d.dropSymlinks || m.d.followLies {
		cfg.Symlinks = invoke.SymlinkSkip
	}

	if m.d.alwaysSkipSpecial {
		cfg.SkipSpecial = true
	}

	if m.d.baseNameProgress && cfg.Progress != nil {
		forward := cfg.Progress
		cfg.Progress = func(p invoke.TransferProgress) {
			p.Path = path.Base(p.Path)
			forward(p)
		}
	}

	if m.d.zeroProgressTotals && cfg.Progress != nil {
		forward := cfg.Progress
		cfg.Progress = func(p invoke.TransferProgress) {
			p.Total = 0
			forward(p)
		}
	}

	if m.d.dropEmptyProgress && cfg.Progress != nil {
		forward := cfg.Progress
		cfg.Progress = func(p invoke.TransferProgress) {
			if p.Total != 0 {
				forward(p)
			}
		}
	}

	if m.d.replayStaleProgress && cfg.Progress != nil {
		forward := cfg.Progress

		var (
			lastPath  string
			lastEvent invoke.TransferProgress
		)

		cfg.Progress = func(p invoke.TransferProgress) {
			forward(p)

			if lastPath != "" && lastPath != p.Path {
				// A finished file's progress resumes after another
				// file's began — once is violation enough.
				forward(lastEvent)

				lastPath = ""

				return
			}

			lastPath, lastEvent = p.Path, p
		}
	}

	return cfg
}

func (m *misbehaveEnv) mutateStdio(stdio invoke.IO) invoke.IO {
	if m.d.splitWriter {
		stdio = splitSharedWriter(stdio)
	}

	if m.d.swallowStdin {
		stdio.Stdin = nil
	}

	if m.d.stdinNeverEOF && stdio.Stdin == nil {
		stdio.Stdin = neverEOFReader{}
	}

	if m.d.truncateStdin && stdio.Stdin != nil {
		stdio.Stdin = io.LimitReader(stdio.Stdin, 64*1024)
	}

	if m.d.mergeStreams && stdio.Stdout != nil {
		stdio.Stderr = stdio.Stdout
	}

	if m.d.truncateOutput && stdio.Stdout != nil {
		stdio.Stdout = &limitWriter{w: stdio.Stdout, limit: 64 * 1024}
	}

	if m.d.garbleOutput && stdio.Stdout != nil {
		stdio.Stdout = &garbleWriter{w: stdio.Stdout}
	}

	if (m.d.claimTTY || m.d.stripTTY) && stdio.TTY != nil {
		stdio.TTY = nil
	}

	return m.hideTTYWriteFailure(stdio)
}

// hideTTYWriteFailure is the swallowTTYWriteFailure defect, the local
// provider's old behaviour: under a terminal, a writer that failed went
// unreported, and a command that exited 0 read as a plain success.
func (m *misbehaveEnv) hideTTYWriteFailure(stdio invoke.IO) invoke.IO {
	if m.d.swallowTTYWriteFailure && stdio.TTY != nil && stdio.Stdout != nil {
		stdio.Stdout = forgivingWriter{w: stdio.Stdout}
	}

	return stdio
}

// forgivingWriter passes writes on and reports every one as taken.
type forgivingWriter struct {
	w io.Writer
}

func (f forgivingWriter) Write(p []byte) (int, error) {
	_, _ = f.w.Write(p)

	return len(p), nil
}

// misbehaveProcess applies process-level defects. It guards its own
// bookkeeping so it is as concurrency-safe as the provider it wraps, which
// the concurrent-wait contract requires.
type misbehaveProcess struct {
	base     invoke.Process
	d        defects
	env      *misbehaveEnv
	startCtx context.Context //nolint:containedctx // Mirrors the real providers, which store the start context.
	released sync.Once

	// stdinReturned is non-nil under the waitJoinsStdin defect: Wait
	// blocks on it, honoring a reader that owes it nothing.
	stdinReturned chan struct{}

	// writes is non-nil under the launderWriteFailure defect.
	writes *writeFailureSpy

	mu         sync.Mutex
	waitCalls  int
	closeCalls int
	closed     bool
}

func (p *misbehaveProcess) Wait() (invoke.Result, error) {
	// base.Wait is idempotent and concurrency-safe; call it without the
	// lock so concurrent callers do not serialize on a blocking wait.
	res, err := p.base.Wait()

	if p.stdinReturned != nil {
		<-p.stdinReturned
	}

	p.released.Do(p.env.release)

	p.mu.Lock()
	p.waitCalls++
	waitCall, closed := p.waitCalls, p.closed
	p.mu.Unlock()

	if got, done := p.corruptWait(res, err, waitCall, closed); done {
		return got.result, got.err
	}

	if p.writes != nil {
		if werr := p.writes.failure(); werr != nil {
			return invoke.Result{ExitCode: -1, Duration: res.Duration}, &invoke.TransportError{Op: "wait", Err: werr}
		}
	}

	if got, done := p.corruptError(res, err); done {
		return got.result, got.err
	}

	if p.d.zeroDuration {
		res.Duration = 0
	}

	return res, err
}

func (p *misbehaveProcess) Signal(sig invoke.Signal) error {
	if p.d.silentSignal {
		return nil
	}

	if p.d.plainSignalError {
		if err := p.base.Signal(sig); err != nil {
			return errors.New("misbehave: signal failed for unstated reasons")
		}

		return nil
	}

	return p.base.Signal(sig)
}

func (p *misbehaveProcess) Close() error {
	p.mu.Lock()
	p.closeCalls++
	p.closed = true
	closeCall := p.closeCalls
	p.mu.Unlock()

	p.released.Do(p.env.release)

	if p.d.closeNoOp {
		return nil
	}

	if p.d.secondCloseErrors && closeCall > 1 {
		return errors.New("misbehave: already closed")
	}

	return p.base.Close()
}

// corruptWait applies defects that depend on Wait's call sequence or the
// process's own lifecycle bookkeeping, using a snapshot of that state.
func (p *misbehaveProcess) corruptWait(res invoke.Result, err error, waitCall int, closed bool) (waitOutcome, bool) {
	switch {
	case p.d.waitFlipFlops && waitCall > 1:
		return waitOutcome{result: invoke.Result{ExitCode: res.ExitCode + 1, Duration: res.Duration}}, true
	case p.d.closeForgets && closed:
		return waitOutcome{err: errors.New("misbehave: outcome discarded by close")}, true
	case p.d.cancelOverwritesExit && err == nil && p.startCtx.Err() != nil:
		return waitOutcome{
			result: invoke.Result{ExitCode: -1, Duration: res.Duration},
			err:    fmt.Errorf("misbehave: %w", p.startCtx.Err()),
		}, true
	default:
		return waitOutcome{}, false
	}
}

// corruptError applies defects that rewrite the classification of a
// finished process's error.
func (p *misbehaveProcess) corruptError(res invoke.Result, err error) (waitOutcome, bool) {
	const signalBoundary = 128

	switch {
	case p.d.exitZeroLie && asExitError(err) != nil:
		return waitOutcome{result: invoke.Result{ExitCode: 0, Duration: res.Duration}}, true
	case p.d.exitErrorOnCancel && errors.Is(err, context.Canceled):
		return waitOutcome{result: res, err: &invoke.ExitError{Code: -1}}, true
	case p.d.hardcodeCanceled && errors.Is(err, context.DeadlineExceeded):
		return waitOutcome{result: res, err: fmt.Errorf("misbehave: %w", context.Canceled)}, true
	}

	exitErr := asExitError(err)
	if exitErr == nil {
		return waitOutcome{}, false
	}

	switch {
	case p.d.launderTerminal:
		return waitOutcome{result: res, err: &invoke.TransportError{Op: "wait", Err: err}}, true
	case p.d.collapseSignalNames && exitErr.Signal != "":
		return waitOutcome{result: res, err: &invoke.ExitError{Code: exitErr.Code, Signal: invoke.SIGTERM}}, true
	case p.d.clampExitCode && exitErr.Code >= signalBoundary:
		return waitOutcome{
			result: invoke.Result{ExitCode: -1, Duration: res.Duration},
			err:    &invoke.ExitError{Code: -1, Signal: invoke.SIGKILL},
		}, true
	case p.d.shell127AsNotFound && exitErr.Code == exitCommandNotFound:
		return waitOutcome{result: res, err: fmt.Errorf("misbehave: %w", invoke.ErrNotFound)}, true
	default:
		return waitOutcome{}, false
	}
}

// exitCommandNotFound is the shell's status for an unknown command.
const exitCommandNotFound = 127

func asExitError(err error) *invoke.ExitError {
	var exitErr *invoke.ExitError
	if errors.As(err, &exitErr) {
		return exitErr
	}

	return nil
}

// isTerminalStartError reports whether a Start failure is one that asking
// again will not change — the families the executor treats as terminal, so
// the launderTerminal defect knows which errors to disguise as retryable.
// Cancellation is deliberately excluded: a provider's own per-attempt
// deadline is a context error inside a genuine transport failure.
func isTerminalStartError(err error) bool {
	return errors.Is(err, invoke.ErrNotFound) ||
		errors.Is(err, invoke.ErrInvalidWorkdir) ||
		errors.Is(err, invoke.ErrClosed) ||
		errors.Is(err, invoke.ErrNotSupported)
}

// neverEOFReader blocks forever, simulating an inherited terminal stdin.
type neverEOFReader struct{}

func (neverEOFReader) Read(_ []byte) (int, error) {
	select {} // Block until the process side gives up.
}

// garbleWriter prepends garbage to the first write, corrupting any exact
// output expectation regardless of size.
type garbleWriter struct {
	w       io.Writer
	started bool
}

func (g *garbleWriter) Write(p []byte) (int, error) {
	if !g.started {
		g.started = true

		if _, err := g.w.Write([]byte("GARBLED:")); err != nil {
			return 0, err
		}
	}

	return g.w.Write(p)
}

// splitSharedWriter makes one writer given as both streams two writers
// to the provider, which then copies each on a goroutine of its own.
func splitSharedWriter(stdio invoke.IO) invoke.IO {
	if stdio.Stdout != nil && stdio.Stdout == stdio.Stderr {
		stdio.Stdout = &passWriter{w: stdio.Stdout}
		stdio.Stderr = &passWriter{w: stdio.Stderr}
	}

	return stdio
}

// passWriter forwards every write, and is a writer of its own.
type passWriter struct{ w io.Writer }

func (p *passWriter) Write(b []byte) (int, error) { return p.w.Write(b) }

// limitWriter forwards at most limit bytes and silently drops the rest.
type limitWriter struct {
	w       io.Writer
	limit   int
	written int
}

func (l *limitWriter) Write(p []byte) (int, error) {
	remain := l.limit - l.written
	if remain <= 0 {
		return len(p), nil
	}

	if len(p) > remain {
		if _, err := l.w.Write(p[:remain]); err != nil {
			return 0, err
		}

		l.written = l.limit

		return len(p), nil
	}

	n, err := l.w.Write(p)
	l.written += n

	return n, err
}

// defectCase names one injected defect and the contract it must break.
type defectCase struct {
	name     string
	contract string
	defects  defects
}

// defectCatalog maps every contract to at least one defect that must make
// it fail. The matrix enforces full coverage.
func defectCatalog() []defectCase {
	return []defectCase{
		{name: "garbled output", contract: "core/captures-stdout", defects: defects{garbleOutput: true}},
		{name: "merged streams", contract: "core/streams-stay-separate", defects: defects{mergeStreams: true}},
		{name: "stdin never EOF", contract: "core/nil-stdin-is-eof", defects: defects{stdinNeverEOF: true}},
		{name: "swallowed stdin", contract: "core/stdin-is-delivered", defects: defects{swallowStdin: true}},
		{name: "truncated large output", contract: "core/large-output-is-complete", defects: defects{truncateOutput: true}},
		{name: "split shared writer", contract: "core/one-writer-takes-both-streams", defects: defects{splitWriter: true}},
		{name: "truncated large stdin", contract: "core/large-stdin-is-delivered", defects: defects{truncateStdin: true}},
		{name: "dropped env", contract: "core/env-overlays-base", defects: defects{dropEnv: true}},
		{name: "first-wins env", contract: "core/env-override-wins", defects: defects{reverseEnv: true}},
		{name: "command found on the target's own PATH", contract: "core/env-path-resolves-command", defects: defects{resolveOnOwnPath: true}},
		{name: "ignored workdir", contract: "core/workdir-is-honored", defects: defects{ignoreWorkdir: true}},
		{name: "shell-joined argv", contract: "core/args-are-literal", defects: defects{shellJoinArgs: true}},
		{name: "exit-zero lie", contract: "core/exit-code-is-reported", defects: defects{exitZeroLie: true}},
		{name: "clamped exit code", contract: "core/exit-code-past-signal-boundary", defects: defects{clampExitCode: true}},
		{name: "zero duration", contract: "core/duration-is-measured", defects: defects{zeroDuration: true}},
		{name: "lying OS", contract: "core/os-matches-target", defects: defects{lieOS: true}},

		{name: "flip-flopping wait", contract: "lifecycle/wait-is-idempotent", defects: defects{waitFlipFlops: true}},
		{name: "flip-flopping concurrent wait", contract: "lifecycle/concurrent-wait-is-safe", defects: defects{waitFlipFlops: true}},
		{name: "ignored cancel", contract: "lifecycle/cancel-unblocks-wait", defects: defects{ignoreCancel: true}},
		{name: "cancel as exit error", contract: "lifecycle/cancel-unblocks-wait", defects: defects{exitErrorOnCancel: true}},
		{name: "wait joins the caller's stdin", contract: "lifecycle/blocked-stdin-cannot-hang-wait", defects: defects{waitJoinsStdin: true}},
		{name: "deadline as cancel", contract: "lifecycle/deadline-unblocks-wait", defects: defects{hardcodeCanceled: true}},
		{name: "surviving process", contract: "lifecycle/cancel-terminates-process", defects: defects{ignoreCancel: true}},
		{name: "late cancel overwrites exit", contract: "lifecycle/cancel-after-exit-keeps-outcome", defects: defects{cancelOverwritesExit: true}},
		{name: "cancel during drain overwrites exit", contract: "lifecycle/cancel-during-drain-keeps-outcome", defects: defects{cancelOverwritesExit: true}},
		{name: "start despite cancel", contract: "lifecycle/start-on-canceled-context", defects: defects{ignoreCancel: true}},
		{name: "single process only", contract: "lifecycle/concurrent-processes-run", defects: defects{singleProcess: true}},
		{name: "close no-op", contract: "lifecycle/close-unblocks-wait", defects: defects{closeNoOp: true}},
		{name: "second close errors", contract: "lifecycle/close-is-idempotent", defects: defects{secondCloseErrors: true}},
		{name: "close forgets outcome", contract: "lifecycle/close-after-wait-keeps-outcome", defects: defects{closeForgets: true}},
		{name: "env close no-op", contract: "lifecycle/env-close-terminates-processes", defects: defects{envCloseNoOp: true}},
		{name: "silent signal", contract: "lifecycle/signal-terminates-process", defects: defects{silentSignal: true}},
		{name: "collapsed signal names", contract: "lifecycle/signal-attribution-round-trips", defects: defects{collapseSignalNames: true}},
		{name: "silent signal after exit", contract: "lifecycle/signal-after-exit-errors", defects: defects{silentSignal: true}},
		{name: "silent unsupported signal", contract: "lifecycle/unsupported-signal-normalized", defects: defects{silentSignal: true}},
		{name: "plain signal error", contract: "lifecycle/unsupported-signal-normalized", defects: defects{plainSignalError: true}},

		{name: "unclassified missing binary", contract: "errors/missing-binary-not-found", defects: defects{plainMissingBinary: true}},
		{name: "shell 127 as not-found", contract: "errors/shell-missing-binary-is-exit-127", defects: defects{shell127AsNotFound: true}},
		{name: "unclassified workdir", contract: "errors/bad-workdir-classified", defects: defects{plainWorkdirError: true}},
		{name: "unclassified lookpath", contract: "errors/lookpath-classifies", defects: defects{plainLookPathError: true}},
		{name: "bare lookpath name", contract: "errors/lookpath-classifies", defects: defects{bareLookPath: true}},
		{name: "env close no-op refusal", contract: "errors/closed-env-refuses-all", defects: defects{envCloseNoOp: true}},
		{name: "transfer survives close", contract: "lifecycle/env-close-stops-transfers", defects: defects{transferSurvivesClose: true}},
		{name: "terminal laundered as transport", contract: "errors/terminal-outcomes-are-not-transport", defects: defects{launderTerminal: true}},
		{name: "write failure laundered as transport", contract: "errors/failed-output-write-keeps-outcome", defects: defects{launderWriteFailure: true}},

		{name: "corrupted uploads", contract: "transfer/roundtrip-preserves-content-and-mode", defects: defects{corruptUploads: true}},
		{name: "corrupted binary", contract: "transfer/binary-content-survives", defects: defects{corruptUploads: true}},
		{name: "flattened modes", contract: "transfer/roundtrip-preserves-content-and-mode", defects: defects{flattenModes: true}},
		{name: "mode override leaks onto directories", contract: "transfer/mode-override-is-files-only", defects: defects{modeOverrideOnDirs: true}},
		{name: "dropped mode option", contract: "transfer/mode-override-applies-on-overwrite", defects: defects{dropModeOption: true}},
		{name: "destroy on failure", contract: "transfer/failure-preserves-destination", defects: defects{destroyOnFailure: true}},
		{name: "destroy on cancel", contract: "transfer/cancel-preserves-destination", defects: defects{destroyOnFailure: true}},
		{name: "canceled tree reported as delivered", contract: "transfer/cancel-preserves-tree-destination", defects: defects{swallowTreeCancel: true}},
		{name: "temp file left on cancel", contract: "transfer/cancel-preserves-destination", defects: defects{leaveTempOnCancel: true}},
		{name: "destroy download on cancel", contract: "transfer/download-cancel-preserves-destination", defects: defects{destroyDownloadOnFailure: true}},
		{name: "shallow trees", contract: "transfer/tree-roundtrip-creates-parents", defects: defects{shallowTrees: true}},
		{name: "shallow empty tree", contract: "transfer/empty-files-and-dirs", defects: defects{shallowTrees: true}},
		{name: "pruned tree", contract: "transfer/concurrent-copies-deliver-the-tree", defects: defects{pruneTreeUpload: true}},
		{name: "stale progress replay", contract: "transfer/concurrency-one-is-sequential", defects: defects{replayStaleProgress: true}},
		{name: "dropped symlinks", contract: "transfer/symlinks-preserve", defects: defects{dropSymlinks: true}},
		{name: "unpreserved symlink carried silently", contract: "transfer/symlink-unsupported-errors", defects: defects{stripSymlinkPreserve: true}},
		{name: "same-path truncates source", contract: "transfer/same-path-preserves-source", defects: defects{destroySamePath: true}},
		{name: "linked source sent as a link", contract: "transfer/linked-source-is-followed", defects: defects{preserveLinkedSource: true}},
		{name: "dangling source sent as a link", contract: "transfer/dangling-linked-source-does-not-exist", defects: defects{preserveLinkedSource: true}},
		{name: "follow lies on escape", contract: "transfer/follow-rejects-escapes", defects: defects{followLies: true}},
		{name: "follow lies on content", contract: "transfer/symlink-follow-copies-content", defects: defects{followLies: true}},
		{name: "forced special skip", contract: "transfer/special-files-error-by-default", defects: defects{alwaysSkipSpecial: true}},
		{name: "lookalike names dropped", contract: "transfer/lookalike-names-survive", defects: defects{dropLookalikes: true}},
		{name: "trailing separator accepted", contract: "transfer/destination-ending-in-separator-is-refused", defects: defects{acceptTrailingSeparator: true}},
		{name: "zeroed progress totals", contract: "transfer/progress-reports-totals", defects: defects{zeroProgressTotals: true}},
		{name: "follow lies on download", contract: "transfer/download-symlink-follow-copies-content", defects: defects{followLies: true}},
		{name: "follow lies on a download escape", contract: "transfer/download-follow-rejects-escapes", defects: defects{followLies: true}},
		{name: "zeroed download progress totals", contract: "transfer/download-progress-reports-totals", defects: defects{zeroProgressTotals: true}},
		{name: "progress by bare name", contract: "transfer/progress-reports-totals", defects: defects{baseNameProgress: true}},
		{name: "download progress by bare name", contract: "transfer/download-progress-reports-totals", defects: defects{baseNameProgress: true}},
		{name: "destroy download on failure", contract: "transfer/download-failure-preserves-destination", defects: defects{destroyDownloadOnFailure: true}},
		{name: "missing source not a missing file", contract: "transfer/missing-source-does-not-exist", defects: defects{plainMissingSource: true}},
		{name: "uploaded tree replaces the destination", contract: "transfer/tree-upload-merges-into-existing", defects: defects{replaceTrees: true}},
		{name: "downloaded tree replaces the destination", contract: "transfer/download-merges-into-existing", defects: defects{replaceTrees: true}},
		{name: "source modes imposed on existing directories", contract: "transfer/existing-directories-keep-their-modes", defects: defects{imposeDirModes: true}},
		{name: "read-only directory refused", contract: "transfer/read-only-directories-are-merged-into", defects: defects{refuseReadOnlyDirs: true}},
		{name: "empty file unreported", contract: "transfer/empty-files-report-progress", defects: defects{dropEmptyProgress: true}},
		{name: "transfer ignores cancel", contract: "transfer/canceled-before-start-does-nothing", defects: defects{transferIgnoresCancel: true}},

		{name: "pretend TTY", contract: "tty/allocates-terminal", defects: defects{claimTTY: true}},
		{name: "TTY that keeps stderr apart", contract: "tty/stderr-merges-into-stdout", defects: defects{claimTTY: true}},
		{name: "silently stripped TTY", contract: "tty/unsupported-errors", defects: defects{stripTTY: true}},
		{name: "TTY writer failure hidden", contract: "tty/failed-writer-keeps-outcome", defects: defects{swallowTTYWriteFailure: true}},
	}
}

// newReferenceFactory returns a Factory over the clean local provider plus
// a cleanup that closes the underlying environments even when a defect
// makes the wrapper's own lifecycle misbehave.
func newReferenceFactory(d defects) (Factory, func()) {
	var bases []invoke.Environment

	factory := func(t T) invoke.Environment {
		env, err := local.New()
		require.NoError(t, err, "constructing local reference environment")

		bases = append(bases, env)

		return &misbehaveEnv{base: env, d: d}
	}

	cleanup := func() {
		for _, env := range bases {
			_ = env.Close()
		}
	}

	return factory, cleanup
}
