// Package transfer implements the copy engine for transports that move a
// file at a time: atomic temp-and-rename delivery, tree walking with
// deepest-first directory-mode restoration, symlink and special-file
// policy, per-file progress, and prompt cancellation. A provider plugs an
// [FS] into each side of [Copy] and inherits the semantics the invoketest
// transfer contracts specify, rather than re-implementing them per
// transport.
//
// local copies [HostFS] to [HostFS], ssh pairs [HostFS] with an SFTP
// adapter, and fake pairs it with an adapter over its virtual filesystem.
// docker does not use the engine: the daemon moves whole trees as tar
// archives, so there is no per-file write for an [FS] to perform. It
// decides each entry with the exported policy helpers in the invoke
// package instead — [invoke.ClassifyEntry], [invoke.EffectiveMode] and
// [invoke.CheckFollowTarget] — which this engine applies too, so the two
// reach the same answers.
package transfer

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"sort"
	"strings"
	"sync"

	"github.com/ruffel/invoke"
	"github.com/ruffel/invoke/internal/residue"
)

// ReadFile is an open source file. Stat re-checks the open handle, so a
// racing type replacement cannot stall the copy loop.
type ReadFile interface {
	io.ReadCloser
	Stat() (fs.FileInfo, error)
}

// LeftoverError is what [DataFS.CreateExclusive] fails with when it created
// the file and could then neither finish preparing it nor remove it.
type LeftoverError struct {
	// Path is the file left behind.
	Path string

	// Err is why the file could not be prepared.
	Err error
}

func (e *LeftoverError) Error() string { return e.Err.Error() }
func (e *LeftoverError) Unwrap() error { return e.Err }

// WriteFile is an exclusively created destination file being filled.
type WriteFile interface {
	io.WriteCloser
	Chmod(mode fs.FileMode) error
	Sync() error
}

// PathFS is the path algebra of one side of a transfer. Each side applies
// its own separator rules, so a transfer between unlike systems stays
// correct on both.
type PathFS interface {
	Abs(path string) (string, error)
	Join(elem ...string) string
	Dir(path string) string
	Base(path string) string

	// Contains reports whether path is root itself or lies under it.
	Contains(root, path string) bool

	// EndsInSeparator reports whether path ends in a separator, as a name
	// for the directory to put something in does, rather than a name for
	// the thing itself. The root, which is nothing but one, does not.
	EndsInSeparator(path string) bool
}

// MetaFS reads and writes file metadata.
type MetaFS interface {
	Lstat(path string) (fs.FileInfo, error)
	Stat(path string) (fs.FileInfo, error)
	ReadDir(path string) ([]fs.FileInfo, error)
	Mkdir(path string) error
	MkdirAll(path string) error
	Chmod(path string, mode fs.FileMode) error

	// SameFile reports whether two stat results name the same file, when
	// the filesystem can tell; a side that cannot may always report false.
	SameFile(a, b fs.FileInfo) bool
}

// DataFS moves file content and whole entries.
type DataFS interface {
	Open(path string) (ReadFile, error)

	// CreateExclusive creates path for writing, failing if it exists. A
	// failure that leaves the file behind is a [LeftoverError].
	CreateExclusive(path string) (WriteFile, error)

	// Rename moves oldPath over newPath, replacing any existing entry
	// atomically.
	Rename(oldPath, newPath string) error

	Remove(path string) error
}

// LinkFS reads and writes symbolic links.
type LinkFS interface {
	Symlink(target, link string) error
	Readlink(path string) (string, error)

	// Resolve canonicalizes path, following symbolic links.
	Resolve(path string) (string, error)
}

// FS is one side of a transfer. Implementations must be comparable: Copy
// compares its two sides to decide whether same-file overlap guards apply.
type FS interface {
	PathFS
	MetaFS
	DataFS
	LinkFS
}

// Copy copies srcPath on src to dstPath on dst after validating the
// transfer is safe: on a shared filesystem the paths must not alias each
// other, and a directory may not be copied into its own subtree.
//
// The overlap guard applies only when both sides are the same filesystem,
// which is the only case where a path on one side means anything on the
// other. Two endpoints that happen to reach the same machine by different
// routes — an upload to the host the caller is running on, say — cannot be
// recognized as overlapping, and copying a directory into its own subtree
// that way will recurse into what it is writing.
//
// A failed copy removes its temporary files. One it could not remove,
// because the connection it would have used is what failed, is named in
// the error: nothing else will ever clean it up.
func Copy(ctx context.Context, src FS, srcPath string, dst FS, dstPath string, cfg invoke.TransferConfig) error {
	// Checked before anything is created, so a caller whose deadline has
	// already expired never sees success and never leaves a destination
	// root behind.
	if err := ctx.Err(); err != nil {
		return err
	}

	// "Into this directory" and "as this name" are different transfers,
	// and taking the one for the other puts the caller's data somewhere
	// they did not ask for. The docker provider refuses it too.
	if dst.EndsInSeparator(dstPath) {
		return fmt.Errorf("destination %q must not end in a separator: "+
			"name the destination itself, not the directory to place it in", dstPath)
	}

	e := endpoints{src: src, dst: dst, left: &leftovers{}}

	return e.left.name(e.copy(ctx, srcPath, dstPath, cfg))
}

// copy is Copy once the destination's name has been accepted.
func (e endpoints) copy(ctx context.Context, srcPath, dstPath string, cfg invoke.TransferConfig) error {
	src, dst := e.src, e.dst

	absSrc, err := src.Abs(srcPath)
	if err != nil {
		return err
	}

	absDst, err := dst.Abs(dstPath)
	if err != nil {
		return err
	}

	// The name the caller gave the source, which progress reports a file
	// under, whatever the source turns out to lead to.
	name := src.Base(absSrc)

	absSrc, srcInfo, err := followSource(src, absSrc)
	if err != nil {
		return err
	}

	if src == dst {
		if err := e.guardOverlap(absSrc, absDst, srcInfo); err != nil {
			return err
		}
	}

	if err := dst.MkdirAll(dst.Dir(absDst)); err != nil {
		return err
	}

	if srcInfo.IsDir() {
		return e.copyTree(ctx, absSrc, absDst, cfg)
	}

	return e.copyEntry(ctx, absSrc, absDst, name, srcInfo, treeContext{cfg: cfg})
}

// followSource resolves a source that is a symbolic link to what it leads
// to, and returns that path and its information.
//
// The symlink policy is about links found inside a tree, which nobody
// named. A link given as the source is the caller's choice of what to
// send, as cp and scp read it, and the destination root is followed for
// the same reason. Sending the link itself recreated it at the far end,
// where it usually points at nothing.
func followSource(fsys FS, path string) (string, fs.FileInfo, error) {
	info, err := fsys.Lstat(path)
	if err != nil || info.Mode()&fs.ModeSymlink == 0 {
		return path, info, err
	}

	resolved, err := fsys.Resolve(path)
	if err != nil {
		return "", nil, fmt.Errorf("following the source %q: %w", path, err)
	}

	info, err = fsys.Lstat(resolved)
	if err != nil {
		return "", nil, err
	}

	return resolved, info, nil
}

// endpoints carries the two sides of one transfer through the copy.
type endpoints struct {
	src, dst FS

	// left collects the temporary files the transfer could not remove.
	left *leftovers
}

// leftovers records temporary files a failed transfer could not remove,
// from however many workers were writing one.
type leftovers struct {
	mu    sync.Mutex
	paths []string
}

func (l *leftovers) add(path string) {
	l.mu.Lock()
	defer l.mu.Unlock()

	l.paths = append(l.paths, path)
}

// name adds the files left behind to err, which it still wraps, or
// returns err as it is when there are none.
func (l *leftovers) name(err error) error {
	l.mu.Lock()
	defer l.mu.Unlock()

	if err == nil || len(l.paths) == 0 {
		return err
	}

	sort.Strings(l.paths)

	return &residue.Error{
		Err:  err,
		Left: fmt.Errorf("temporary files left at the destination: %s", strings.Join(l.paths, ", ")),
	}
}

// discard removes a temporary entry of a copy that failed, recording one
// that would not go.
func (e endpoints) discard(tmp string) {
	if err := e.dst.Remove(tmp); err != nil && !errors.Is(err, fs.ErrNotExist) {
		e.left.add(tmp)
	}
}

// treeContext carries per-transfer state through the walk.
type treeContext struct {
	cfg invoke.TransferConfig

	// realRoot is the symlink-resolved transfer root, the containment
	// boundary for SymlinkFollow.
	realRoot string

	// pool, when non-nil, runs copies and walks concurrently; nil keeps
	// the transfer strictly sequential.
	pool *copyPool
}

// walkContext is the context the walk runs under: the pool's when
// copies are concurrent — so the first failed copy also stops the walk —
// and the caller's own otherwise.
func (t treeContext) walkContext(ctx context.Context) context.Context {
	if t.pool == nil {
		return ctx
	}

	return t.pool.ctx
}

// dispatch runs the copy of one entry of the given size: inline when the
// transfer is sequential, on the worker pool when it is not. A pooled
// copy's failure surfaces through the walk's context and the pool's own
// error, not through this return value.
func (t treeContext) dispatch(ctx context.Context, size int64, task func(context.Context) error) error {
	if t.pool == nil {
		return task(ctx)
	}

	t.pool.submit(size, task)

	return nil
}

// fork walks one directory: inline when the transfer is sequential, and
// beside its siblings when it is not. See [copyPool.fork].
func (t treeContext) fork(walk func() error) error {
	if t.pool == nil {
		return walk()
	}

	return t.pool.fork(walk)
}

// dirMode records the mode a directory is to be left with, for one that
// has to be more open than that while its contents are written.
type dirMode struct {
	path string
	mode fs.FileMode
}

// closingDirs collects the directories to be closed, from however many are
// being walked. A directory is added before anything beneath it is, since
// it is walked only once it is ready to be, so going backward through dirs
// always meets a child before its parent.
type closingDirs struct {
	mu   sync.Mutex
	dirs []dirMode
}

func (c *closingDirs) add(dir dirMode) {
	c.mu.Lock()
	defer c.mu.Unlock()

	c.dirs = append(c.dirs, dir)
}

const (
	// ownerAccess is what a directory has to allow its owner for entries
	// to be put in it.
	ownerAccess fs.FileMode = 0o700

	// modeBits is every bit chmod sets: the permissions, and the special
	// bits a directory may carry.
	modeBits = fs.ModePerm | fs.ModeSetuid | fs.ModeSetgid | fs.ModeSticky
)

// guardOverlap rejects transfers that would destroy their own source: the
// same path (or same file through different names), and a directory
// destination inside the source tree.
func (e endpoints) guardOverlap(absSrc, absDst string, srcInfo fs.FileInfo) error {
	if absSrc == absDst {
		return fmt.Errorf("source and destination are the same path %q", absSrc)
	}

	if dstInfo, err := e.dst.Lstat(absDst); err == nil {
		if e.src.SameFile(srcInfo, dstInfo) {
			return fmt.Errorf("source %q and destination %q are the same file", absSrc, absDst)
		}
	}

	// A symlink on the way to the destination can point back into the
	// source, which a check on the paths as written would miss: the walk
	// then copies the tree into itself and recurses until the names grow
	// too long to create. Resolve both sides through the components that
	// exist, so where the destination truly lands is what the guard sees
	// rather than how the caller happened to spell it.
	realSrc := resolveExisting(e.src, absSrc)
	realDst := resolveExisting(e.dst, absDst)

	if realSrc == realDst {
		return fmt.Errorf("source %q and destination %q resolve to the same path %q", absSrc, absDst, realSrc)
	}

	if srcInfo.IsDir() && e.src.Contains(realSrc, realDst) {
		return fmt.Errorf("destination %q is inside the source tree %q", absDst, absSrc)
	}

	return nil
}

// resolveExisting resolves the longest existing prefix of path through any
// symlinks and re-appends the components that do not exist yet, so a
// destination that has not been created can still be placed relative to
// where its existing parents actually lead. A path that cannot be resolved
// at all is returned unchanged, leaving the caller no worse off than a
// purely lexical check.
func resolveExisting(fsys FS, path string) string {
	remainder := ""
	current := path

	for {
		if resolved, err := fsys.Resolve(current); err == nil {
			if remainder == "" {
				return resolved
			}

			return fsys.Join(resolved, remainder)
		}

		parent := fsys.Dir(current)
		if parent == current {
			return path
		}

		if remainder == "" {
			remainder = fsys.Base(current)
		} else {
			remainder = fsys.Join(fsys.Base(current), remainder)
		}

		current = parent
	}
}

// copyTree copies the directory tree rooted at absSrc to absDst.
//
// A directory it creates is given its source's mode at once, and one that
// was already there keeps its own, as cp leaves it: the caller asked for a
// tree to be merged into it, not for it to be changed. Creating with the
// final mode is what lets that be repeated, since a directory an
// interrupted transfer made already has the mode a second one leaves.
//
// Either kind may deny its owner the access that writing into it needs.
// That one is opened while the tree is copied, and given its own mode back
// afterward, deepest first, whether the copy succeeded or not. Losing the
// connection first leaves it open, which the error says: a later transfer
// cannot tell that from a mode somebody chose, and will keep it.
func (e endpoints) copyTree(ctx context.Context, absSrc, absDst string, cfg invoke.TransferConfig) error {
	realRoot, err := e.src.Resolve(absSrc)
	if err != nil {
		return err
	}

	rootInfo, err := e.src.Stat(absSrc)
	if err != nil {
		return err
	}

	var closing closingDirs

	copyErr := e.makeRoot(absDst, rootInfo.Mode().Perm(), &closing)
	if copyErr == nil {
		copyErr = e.copyChildren(ctx, absSrc, absDst, realRoot, cfg, &closing)
	}

	if closeErr := e.closeDirs(closing.dirs); closeErr != nil {
		return &residue.Error{Err: copyErr, Left: closeErr}
	}

	return copyErr
}

// closeDirs gives the directories opened for writing the modes they are to
// be left with. Every one is tried, whatever becomes of the others. The
// first failure is reported, with how many more there were: a transport's
// own error need not name the directory, and one lost connection fails
// them all alike.
func (e endpoints) closeDirs(closing []dirMode) error {
	var (
		first  error
		path   string
		failed int
	)

	// Deepest entries first, so restoring a read-only mode on a parent
	// cannot break a child's chmod.
	for i := len(closing) - 1; i >= 0; i-- {
		if err := e.dst.Chmod(closing[i].path, closing[i].mode); err != nil {
			if failed == 0 {
				first, path = err, closing[i].path
			}

			failed++
		}
	}

	switch failed {
	case 0:
		return nil
	case 1:
		return fmt.Errorf("restoring the mode of directory %q: %w", path, first)
	default:
		return fmt.Errorf("restoring the mode of directory %q and %d more: %w", path, failed-1, first)
	}
}

// copyChildren copies everything beneath a tree's root, returning once
// every copy it started has finished or unwound.
func (e endpoints) copyChildren(ctx context.Context, absSrc, absDst, realRoot string, cfg invoke.TransferConfig, closing *closingDirs) error {
	tctx := treeContext{cfg: cfg, realRoot: realRoot}

	if width := treeConcurrency(cfg, e.src, e.dst); width.Entries > 1 {
		tctx.pool = newCopyPool(ctx, width)
	}

	walkErr := e.walk(tctx.walkContext(ctx), absSrc, absDst, "", closing, tctx)

	if tctx.pool != nil {
		if walkErr != nil {
			// The transfer is already failed; stop in-flight copies
			// rather than letting them finish for nothing.
			tctx.pool.cancel()
		}

		// Every copy has finished or unwound past this point, which is
		// what makes the mode restoration below safe.
		if poolErr := tctx.pool.wait(); poolErr != nil {
			return poolErr
		}
	}

	if walkErr != nil {
		return walkErr
	}

	// The caller's own cancellation is the one failure nothing above
	// carries: a copy it interrupts fails with a context error, which
	// the pool discards as an echo, and once the walk has submitted its
	// last file there is no walk error either. Report it here, or a
	// transfer with files cut short returns nil.
	return ctx.Err()
}

// walk copies the children of srcDir into dstDir, recording in closing
// each directory it had to open for writing.
func (e endpoints) walk(ctx context.Context, srcDir, dstDir, rel string, closing *closingDirs, tctx treeContext) error {
	entries, err := e.src.ReadDir(srcDir)
	if err != nil {
		return err
	}

	sort.Slice(entries, func(i, j int) bool { return entries[i].Name() < entries[j].Name() })

	for _, info := range entries {
		if err := ctx.Err(); err != nil {
			return err
		}

		srcPath := e.src.Join(srcDir, info.Name())
		dstPath := e.dst.Join(dstDir, info.Name())
		entryRel := e.src.Join(rel, info.Name())

		if err := e.checkContained(srcDir, srcPath, dstDir, dstPath, info.Name()); err != nil {
			return err
		}

		if info.IsDir() {
			if err := tctx.fork(func() error {
				if err := e.makeChildDir(dstPath, info.Mode().Perm(), closing); err != nil {
					return err
				}

				return e.walk(ctx, srcPath, dstPath, entryRel, closing, tctx)
			}); err != nil {
				return err
			}

			continue
		}

		if err := e.copyEntry(ctx, srcPath, dstPath, entryRel, info, tctx); err != nil {
			return err
		}
	}

	return nil
}

// checkContained rejects a directory entry whose name does not stay inside
// the directory it was listed from, on either side of the transfer.
//
// The two sides can disagree about what separates a path: a name that is
// an ordinary filename to the source — "a\b" on a POSIX host — is a
// directory traversal to a Windows destination. Each side is asked with
// its own path algebra rather than screening the name against a fixed set
// of characters, so legitimate names are not rejected and hostile ones
// cannot slip through on a technicality.
func (e endpoints) checkContained(srcDir, srcPath, dstDir, dstPath, name string) error {
	if name == "" || name == "." || name == ".." {
		return fmt.Errorf("directory entry %q in %q is not a usable name", name, srcDir)
	}

	if !e.src.Contains(srcDir, srcPath) || srcPath == srcDir {
		return fmt.Errorf("directory entry %q escapes its source directory %q", name, srcDir)
	}

	if !e.dst.Contains(dstDir, dstPath) || dstPath == dstDir {
		return fmt.Errorf("directory entry %q escapes the destination directory %q", name, dstDir)
	}

	return nil
}

// createdDir gives a directory just made its source's mode, by chmod so
// that no umask narrows it. What its owner needs to fill it is allowed
// until the tree has been copied.
func (e endpoints) createdDir(target string, mode fs.FileMode, closing *closingDirs) error {
	if mode&ownerAccess != ownerAccess {
		closing.add(dirMode{path: target, mode: mode})
	}

	return e.dst.Chmod(target, mode|ownerAccess)
}

// existingDir readies a directory already at the destination to be merged
// into, which changes nothing unless its owner cannot write there.
//
// Being refused the change means the directory is someone else's. Its
// owner's access is then not what decides whether this user can write to
// it, so the writes are left to answer that. Any other failure may be an
// answer that was lost on the way back from a change that was made, so the
// directory is still to be closed.
func (e endpoints) existingDir(target string, info fs.FileInfo, closing *closingDirs) error {
	mode := info.Mode() & modeBits
	if mode&ownerAccess == ownerAccess {
		return nil
	}

	err := e.dst.Chmod(target, mode|ownerAccess)
	if errors.Is(err, fs.ErrPermission) {
		return nil
	}

	closing.add(dirMode{path: target, mode: mode})

	return err
}

// makeRoot creates the transfer's destination root, merging with whatever
// is already there.
//
// A root reached through a symbolic link is followed: the caller named
// this path, so where it leads is the caller's own choice — pointing a
// stable name at the current release directory is the ordinary way to
// deploy, and refusing it would break that.
func (e endpoints) makeRoot(target string, mode fs.FileMode, closing *closingDirs) error {
	if err := e.dst.Mkdir(target); err != nil {
		if info, statErr := e.dst.Stat(target); statErr == nil && info.IsDir() {
			return e.existingDir(target, info, closing)
		}

		return err
	}

	return e.createdDir(target, mode, closing)
}

// makeChildDir creates a directory the walk discovered inside the tree,
// merging with a directory already there but refusing a symbolic link.
//
// Nobody named this path. It exists because the source tree has a
// directory at it, and the destination is only asked whether something is
// there already. Merging into a link would send the rest of the tree
// wherever the link points, outside the root the caller chose, while every
// path this engine forms still reads as contained — the containment check
// compares names, and the name never leaves the root. So the link is
// refused here, where it is still a name rather than a destination.
//
// This closes the entry already at the destination. It does not defend
// against one substituted between this check and the write that follows;
// that needs the resolution and the write to be one operation, which the
// FS abstraction does not currently express.
func (e endpoints) makeChildDir(target string, mode fs.FileMode, closing *closingDirs) error {
	mkdirErr := e.dst.Mkdir(target)
	if mkdirErr == nil {
		return e.createdDir(target, mode, closing)
	}

	info, err := e.dst.Lstat(target)
	if err != nil {
		return mkdirErr
	}

	if info.Mode()&fs.ModeSymlink != 0 {
		return fmt.Errorf(
			"destination %q is a symbolic link; refusing to write the transferred tree through it", target)
	}

	if info.IsDir() {
		return e.existingDir(target, info, closing)
	}

	return mkdirErr
}

// copyEntry copies one non-directory entry according to the shared
// classification of its type and the transfer's options.
func (e endpoints) copyEntry(ctx context.Context, src, dst, rel string, info fs.FileInfo, tctx treeContext) error {
	action, err := invoke.ClassifyEntry(src, info.Mode(), tctx.cfg)
	if err != nil {
		return err
	}

	switch action {
	case invoke.CopyContent:
		mode := info.Mode().Perm()

		return tctx.dispatch(ctx, info.Size(), func(taskCtx context.Context) error {
			return e.copyFile(taskCtx, src, dst, rel, mode, tctx.cfg)
		})

	case invoke.PreserveLink:
		return tctx.dispatch(ctx, 0, func(context.Context) error {
			linkTarget, err := e.src.Readlink(src)
			if err != nil {
				return err
			}

			return e.replaceWithSymlink(linkTarget, dst)
		})

	case invoke.FollowLink:
		return tctx.dispatch(ctx, unknownSize, func(taskCtx context.Context) error {
			return e.followSymlink(taskCtx, src, dst, rel, tctx)
		})

	case invoke.SkipEntry:
		return nil

	default:
		return fmt.Errorf("unknown transfer action %d", action)
	}
}

// followSymlink copies a link's target content in place of the link,
// refusing targets outside the transfer root.
func (e endpoints) followSymlink(ctx context.Context, src, dst, rel string, tctx treeContext) error {
	resolved, err := e.src.Resolve(src)
	if err != nil {
		return fmt.Errorf("following symlink %q: %w", src, err)
	}

	if err := invoke.CheckFollowTarget(src, resolved, tctx.realRoot, e.src.Contains); err != nil {
		return err
	}

	info, err := e.src.Stat(resolved)
	if err != nil {
		return err
	}

	if !info.Mode().IsRegular() {
		return fmt.Errorf("following symlink %q: target %q is not a regular file", src, resolved)
	}

	return e.copyFile(ctx, resolved, dst, rel, info.Mode().Perm(), tctx.cfg)
}

// replaceWithSymlink atomically installs a symlink at dst via a temporary
// name and rename.
//
// The temporary name is one nothing else can have. A name built from dst
// was one a file of the caller's could carry too, and clearing the way for
// the link removed that file, which was then reported as delivered.
func (e endpoints) replaceWithSymlink(linkTarget, dst string) error {
	tmp := e.dst.Join(e.dst.Dir(dst), ".invoke-link-"+rand.Text()+".tmp")

	if err := e.dst.Symlink(linkTarget, tmp); err != nil {
		return err
	}

	if err := e.dst.Rename(tmp, dst); err != nil {
		e.discard(tmp)

		return err
	}

	return nil
}

// copyFile copies one regular file atomically: the content lands in an
// exclusively created temporary file in the destination directory, is
// flushed and given its final mode, and only then renamed over dst. A
// failed or canceled copy never corrupts an existing destination.
func (e endpoints) copyFile(ctx context.Context, src, dst, rel string, srcMode fs.FileMode, cfg invoke.TransferConfig) error {
	in, err := e.src.Open(src)
	if err != nil {
		return err
	}

	defer func() {
		_ = in.Close()
	}()

	info, err := in.Stat()
	if err != nil {
		return err
	}

	// The entry was a regular file at walk time; re-check on the open
	// handle so a racing replacement (a FIFO, say) cannot stall the
	// copy loop.
	if !info.Mode().IsRegular() {
		return fmt.Errorf("%q changed type during transfer", src)
	}

	tmpPath, tmp, err := e.tempFile(dst)
	if err != nil {
		return err
	}

	if err := writeFile(ctx, tmp, in, rel, info.Size(), srcMode, cfg); err != nil {
		_ = tmp.Close()

		e.discard(tmpPath)

		return err
	}

	if err := e.dst.Rename(tmpPath, dst); err != nil {
		e.discard(tmpPath)

		return err
	}

	return nil
}

// tempFile exclusively creates a temporary file alongside dst, under a
// name no concurrent copy can collide with, returning its path and open
// handle.
func (e endpoints) tempFile(dst string) (string, WriteFile, error) {
	name := e.dst.Join(e.dst.Dir(dst), ".invoke-"+rand.Text()+".tmp")

	f, err := e.dst.CreateExclusive(name)
	if err != nil {
		var left *LeftoverError
		if errors.As(err, &left) {
			e.left.add(left.Path)
		}

		return "", nil, err
	}

	return name, f, nil
}

// writeFile streams src into the temporary file and finalizes its mode.
func writeFile(ctx context.Context, tmp WriteFile, src io.Reader, rel string, total int64, srcMode fs.FileMode, cfg invoke.TransferConfig) error {
	if err := copyContent(ctx, tmp, src, rel, total, cfg); err != nil {
		return err
	}

	mode := invoke.EffectiveMode(srcMode, cfg)

	// Chmod on the handle after creation: umask cannot mask it, and it
	// applies to overwrites via the rename that follows.
	if err := tmp.Chmod(mode); err != nil {
		return err
	}

	if err := tmp.Sync(); err != nil {
		return err
	}

	return tmp.Close()
}

// copyContent moves the bytes, keeping the side that can schedule its
// own transfer in charge of it.
//
// A source that implements io.WriterTo is the transport side — host
// files deliberately do not advertise it — and is handed the
// destination directly, so its own delivery stays engaged: pkg/sftp's
// WriteTo pipelines read requests, where reading it from here would pay
// one request per round trip. Cancellation and progress attach to the
// writer, which WriteTo calls strictly in order, so both keep their
// per-chunk granularity. Every other source is read from here, and the
// reader chain restates the source's size where a destination that
// schedules its writes looks for it.
//
// A file with nothing in it moves no bytes to report, so its one event is
// sent here: a caller counting files by their progress counts it too.
func copyContent(ctx context.Context, tmp WriteFile, src io.Reader, rel string, total int64, cfg invoke.TransferConfig) error {
	if streaming, ok := src.(io.WriterTo); ok {
		writer := io.Writer(&ctxWriter{ctx: ctx, inner: tmp})

		if cfg.Progress != nil {
			writer = &progressWriter{
				inner: writer,
				path:  rel,
				total: total,
				fn:    cfg.Progress,
			}
		}

		n, err := streaming.WriteTo(writer)

		reportEmpty(n, err, rel, total, cfg)

		return err
	}

	reader := io.Reader(&ctxReader{ctx: ctx, inner: src})

	if cfg.Progress != nil {
		reader = &progressReader{
			inner: reader,
			path:  rel,
			total: total,
			fn:    cfg.Progress,
		}
	}

	n, err := io.Copy(tmp, &sizedReader{inner: reader, size: total})

	reportEmpty(n, err, rel, total, cfg)

	return err
}

// reportEmpty reports a file that was copied without a byte moving.
func reportEmpty(copied int64, err error, rel string, total int64, cfg invoke.TransferConfig) {
	if cfg.Progress != nil && err == nil && copied == 0 {
		cfg.Progress(invoke.TransferProgress{Path: rel, Total: total})
	}
}

// ctxReader fails the next Read once the context is done, so a transfer
// stops promptly on cancellation.
type ctxReader struct {
	ctx   context.Context //nolint:containedctx // Adapter binding one copy loop to its call's context.
	inner io.Reader
}

func (r *ctxReader) Read(p []byte) (int, error) {
	if err := r.ctx.Err(); err != nil {
		return 0, err
	}

	return r.inner.Read(p)
}

// progressReader reports per-file transfer progress as bytes move.
type progressReader struct {
	inner   io.Reader
	path    string
	current int64
	total   int64
	fn      func(invoke.TransferProgress)
}

func (r *progressReader) Read(p []byte) (int, error) {
	n, err := r.inner.Read(p)
	if n > 0 {
		r.current += int64(n)
		r.fn(invoke.TransferProgress{Path: r.path, Current: r.current, Total: r.total})
	}

	return n, err
}

// ctxWriter fails the next Write once the context is done, so a
// transfer driven from the source side stops promptly on cancellation.
type ctxWriter struct {
	ctx   context.Context //nolint:containedctx // Adapter binding one copy loop to its call's context.
	inner io.Writer
}

func (w *ctxWriter) Write(p []byte) (int, error) {
	if err := w.ctx.Err(); err != nil {
		return 0, err
	}

	return w.inner.Write(p)
}

// progressWriter reports per-file transfer progress as bytes land.
type progressWriter struct {
	inner   io.Writer
	path    string
	current int64
	total   int64
	fn      func(invoke.TransferProgress)
}

func (w *progressWriter) Write(p []byte) (int, error) {
	n, err := w.inner.Write(p)
	if n > 0 {
		w.current += int64(n)
		w.fn(invoke.TransferProgress{Path: w.path, Current: w.current, Total: w.total})
	}

	return n, err
}

// sizedReader restates the source's stat'ed size on the outside of the
// wrapping above, where the destination can see it: a destination that
// schedules its writes by the reader's size — pkg/sftp pipelines its
// requests only for a reader whose size it can discover — would
// otherwise meet an opaque reader and quietly fall back to one request
// per round trip.
//
// The size is advisory and picks scheduling only; Read still runs to
// EOF, so a source that grew after its stat is copied whole.
type sizedReader struct {
	inner io.Reader
	size  int64
}

func (r *sizedReader) Read(p []byte) (int, error) {
	return r.inner.Read(p)
}

// Size reports how many bytes Read is expected to deliver.
func (r *sizedReader) Size() int64 {
	return r.size
}
