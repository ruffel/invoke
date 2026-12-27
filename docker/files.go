package docker

import (
	"archive/tar"
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"strings"

	"github.com/moby/moby/client"
	"github.com/ruffel/invoke"
	"github.com/ruffel/invoke/internal/lifetime"
)

// Upload copies a local file or directory tree into the container. See
// upload; Close stops it, and it then fails wrapping invoke.ErrClosed.
func (e *Environment) Upload(ctx context.Context, localPath, remotePath string, opts ...invoke.TransferOption) error {
	return e.transfer(ctx, "upload", func(ctx context.Context) error {
		return e.upload(ctx, localPath, remotePath, opts...)
	})
}

// Download copies a path out of the container. See download; Close stops
// it as it does an Upload.
func (e *Environment) Download(ctx context.Context, remotePath, localPath string, opts ...invoke.TransferOption) error {
	return e.transfer(ctx, "download", func(ctx context.Context) error {
		return e.download(ctx, remotePath, localPath, opts...)
	})
}

// transfer runs one transfer for the life of the Environment. Close
// cancels it and waits for it, staging cleanup included, before the
// client goes, so nothing it started reaches the daemon after Close has
// returned.
func (e *Environment) transfer(ctx context.Context, op string, run func(context.Context) error) error {
	if err := e.life.Err(); err != nil {
		return fmt.Errorf("docker: %s: %w", op, err)
	}

	if err := ctx.Err(); err != nil {
		return fmt.Errorf("docker: %s: %w", op, err)
	}

	opCtx, end, err := e.life.Enter(ctx)
	if err != nil {
		return fmt.Errorf("docker: %s: %w", op, err)
	}

	defer end()

	err = run(opCtx)

	// Asked even of a copy that finished: Close stopped it, whether or
	// not its last bytes had already been written.
	if lifetime.Ended(opCtx) {
		return carryResidue(fmt.Errorf("docker: %s: stopped by Close: %w", op, invoke.ErrClosed), err)
	}

	return err
}

// upload copies a local file or directory tree into the container.
//
// The archive is unpacked into a staging directory and merged into place
// only once it has arrived whole, so a transfer that fails or is canceled
// while the archive is in flight leaves an existing destination exactly as
// it was. The daemon's own unpacking offers no such guarantee: it writes
// as the bytes arrive. The merge itself renames one entry at a time, as
// the engine's does.
func (e *Environment) upload(ctx context.Context, localPath, remotePath string, opts ...invoke.TransferOption) error {
	cfg := invoke.NewTransferConfig(opts...)

	// Staging and the move into place run in the container, through its
	// shell. Download needs neither: the archive is unpacked and placed
	// on this side.
	if !e.hasShell {
		return fmt.Errorf("docker: upload: container has no shell to stage the transfer: %w", invoke.ErrNotSupported)
	}

	dst, err := normalizeRemote(remotePath, e.workdir)
	if err != nil {
		return fmt.Errorf("docker: upload: %w", err)
	}

	if _, err := os.Lstat(localPath); err != nil {
		return fmt.Errorf("docker: upload: %w", err)
	}

	// Stage inside the destination's own directory rather than a fixed
	// path like /tmp, so the move into place is a rename on one filesystem
	// — atomic, and never a copy across a boundary that could fail with
	// the destination already gone.
	dstDir := path.Dir(dst)
	if err := e.makeRemoteDir(ctx, dstDir); err != nil {
		return fmt.Errorf("docker: upload: %w", err)
	}

	staging := path.Join(dstDir, ".invoke-xfer-"+rand.Text())
	if err := e.makeRemoteDir(ctx, staging); err != nil {
		return fmt.Errorf("docker: upload: %w", err)
	}

	//nolint:contextcheck // Cleanup detaches by design; see removeRemote.
	defer e.removeRemote(staging)

	name := path.Base(dst)

	if err := e.sendArchive(ctx, staging, localPath, name, cfg); err != nil {
		return fmt.Errorf("docker: upload: %w", err)
	}

	if err := e.mergeRemote(ctx, staging, name, dst); err != nil {
		return fmt.Errorf("docker: upload: %w", err)
	}

	return nil
}

// download copies a path out of the container to the local filesystem,
// with the same staging guarantee as Upload.
func (e *Environment) download(ctx context.Context, remotePath, localPath string, opts ...invoke.TransferOption) error {
	cfg := invoke.NewTransferConfig(opts...)

	src, err := normalizeRemote(remotePath, e.workdir)
	if err != nil {
		return fmt.Errorf("docker: download: %w", err)
	}

	// A path that is itself a link is followed whatever the symlink
	// policy, as the other providers follow one, before anything is
	// copied: the daemon resolves it, and what is copied is what it leads
	// to, as docker cp -L does. Links inside a tree are settled once it
	// has arrived. A failure to ask is left for the copy to report, which
	// names a missing path as the other providers do.
	if stat, err := e.client.ContainerStatPath(ctx, e.id, client.ContainerStatPathOptions{Path: src}); err == nil &&
		stat.Stat.Mode&os.ModeSymlink != 0 && stat.Stat.LinkTarget != "" {
		src = linkDestination(src, stat.Stat.LinkTarget)
	}

	if localPath != "" && os.IsPathSeparator(localPath[len(localPath)-1]) && filepath.Clean(localPath) != localPath {
		return fmt.Errorf("docker: download: destination %q must not end in a separator: "+
			"name the destination itself, not the directory to place it in", localPath)
	}

	dst, err := filepath.Abs(localPath)
	if err != nil {
		return fmt.Errorf("docker: download: %w", err)
	}

	if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
		return fmt.Errorf("docker: download: %w", err)
	}

	staging, err := os.MkdirTemp(filepath.Dir(dst), ".invoke-xfer-")
	if err != nil {
		return fmt.Errorf("docker: download: %w", err)
	}

	defer removeStaging(staging)

	if err := e.receiveArchive(ctx, src, staging, cfg); err != nil {
		return fmt.Errorf("docker: download: %w", err)
	}

	// The archive names its top entry after the remote path's own base,
	// which need not match what the caller asked the copy to be called.
	arrived := filepath.Join(staging, path.Base(src))

	// Nothing reaches the destination for a download that was canceled
	// while it was being settled.
	if err := ctx.Err(); err != nil {
		return fmt.Errorf("docker: download: %w", err)
	}

	if err := placeArrival(ctx, arrived, dst); err != nil {
		return fmt.Errorf("docker: download: %w", err)
	}

	return nil
}

// linkDestination is the path a link at link leads to, given its target.
//
// Docker's daemon reports the target resolved, as an absolute path. A
// daemon that reports it as the link holds it may give a relative one,
// which leads from the link's own directory, not from the root.
func linkDestination(link, target string) string {
	if path.IsAbs(target) {
		return path.Clean(target)
	}

	return path.Join(path.Dir(link), target)
}

// removeStaging removes a download's staging directory and whatever is
// still in it.
//
// A download that was placed has left it empty. One that failed or was
// canceled after its archive was extracted has left the tree there, with
// the modes the container gave it, and a directory its owner cannot
// write cannot have its entries removed. So every directory is opened
// to its owner first.
func removeStaging(staging string) {
	_ = filepath.WalkDir(staging, func(p string, d fs.DirEntry, err error) error {
		// Opened before it is read, so the walk can go on into it.
		if err == nil && d.IsDir() {
			_ = os.Chmod(p, 0o700) //nolint:gosec // A directory, which needs its execute bit to be emptied.
		}

		return nil
	})

	_ = os.RemoveAll(staging)
}

// sendArchive streams a tree into the container as an archive.
//
// The archive is produced on a pipe the daemon reads from, so a failure
// while building it has to be handed to the reader. Every such error is
// wrapped before it crosses: the daemon's transport compares what it
// receives, and a bare error value that does not support comparison
// brings the process down rather than failing the call.
func (e *Environment) sendArchive(
	ctx context.Context,
	dstDir, localPath, name string,
	cfg invoke.TransferConfig,
) error {
	reader, writer := io.Pipe()
	built := make(chan error, 1)

	go func() {
		tw := tar.NewWriter(writer)

		err := writeTree(ctx, tw, localPath, name, cfg)
		if err == nil {
			err = tw.Close()
		}

		if err != nil {
			_ = writer.CloseWithError(fmt.Errorf("building the archive: %w", err))
		} else {
			_ = writer.Close()
		}

		built <- err
	}()

	_, copyErr := e.client.CopyToContainer(ctx, e.id, client.CopyToContainerOptions{DestinationPath: dstDir, Content: reader})

	// Unblock the builder if the daemon stopped reading early.
	_ = reader.CloseWithError(errClosedEarly)

	buildErr := <-built

	// The two failures are usually one: a source the archive cannot carry
	// ends the stream, and the daemon then reports a truncated archive.
	// The builder's reason is the useful one — unless it is only the
	// closing above, which means the daemon failed on its own account.
	if buildErr != nil && !errors.Is(buildErr, io.ErrClosedPipe) && !errors.Is(buildErr, errClosedEarly) {
		return buildErr
	}

	if copyErr != nil {
		return classifyTransfer(copyErr)
	}

	if buildErr != nil {
		return buildErr
	}

	return nil
}

// errClosedEarly marks the pipe being closed because the daemon stopped
// reading, which is a consequence of some other failure rather than one.
var errClosedEarly = errors.New("archive no longer needed")

// receiveArchive streams a path out of the container and unpacks it.
func (e *Environment) receiveArchive(ctx context.Context, src, dst string, cfg invoke.TransferConfig) error {
	res, err := e.client.CopyFromContainer(ctx, e.id, client.CopyFromContainerOptions{SourcePath: src})
	if err != nil {
		return classifyTransfer(err)
	}

	defer func() { _ = res.Content.Close() }()

	return extractTree(ctx, tar.NewReader(res.Content), dst, cfg,
		linkSettler(filepath.Join(dst, path.Base(src)), src, cfg))
}

// normalizeRemote renders a container path in a single form: absolute
// and clean.
//
// A relative path resolves against workdir, the container's working
// directory, where a command started without a directory of its own
// runs; the other providers resolve one against theirs in the same way.
// An empty workdir is the daemon's default, /.
//
// A trailing separator makes a destination ambiguous — "into this
// directory" or "as this name" — so it is rejected rather than guessed
// at, which is how a transfer ends up somewhere the caller did not mean.
func normalizeRemote(p, workdir string) (string, error) {
	if strings.TrimSpace(p) == "" {
		return "", errors.New("remote path is empty")
	}

	if len(p) > 1 && strings.HasSuffix(p, "/") {
		return "", fmt.Errorf("remote path %q must not end in a separator: "+
			"name the destination itself, not the directory to place it in", p)
	}

	if path.IsAbs(p) {
		return path.Clean(p), nil
	}

	// Joining under / keeps the result absolute even if the configured
	// directory is not, which the daemon does not allow but costs nothing
	// to survive.
	return path.Join("/", workdir, p), nil
}

// makeRemoteDir creates a directory and its parents in the container.
func (e *Environment) makeRemoteDir(ctx context.Context, dir string) error {
	_, code, err := e.runRaw(ctx, []string{"mkdir", "-p", dir})
	if err != nil {
		return err
	}

	if code != 0 {
		return fmt.Errorf("creating %q in the container failed", dir)
	}

	return nil
}

// mergeRemote moves the arrival called name in staging into place inside
// the container, by the rules mergeScript sets out, and reports the refusal
// it prints.
//
// The merge may have a read-only directory open, and closes it on its way
// out. So one that is canceled is asked to stop and waited for, rather than
// let go of while it is still at work. The wait is bounded, and running out
// is reported, since what the merge had open is then not known to be closed.
func (e *Environment) mergeRemote(ctx context.Context, staging, name, dst string) error {
	if err := ctx.Err(); err != nil {
		return err
	}

	suffix := rand.Text()
	stop := path.Join(staging, ".invoke-stop-"+suffix)

	detached := context.WithoutCancel(ctx)

	mergeCtx, abandon := context.WithCancel(detached)
	defer abandon()

	merged := make(chan error, 1)

	go func() { merged <- e.runMerge(mergeCtx, path.Join(staging, name), dst, suffix, stop) }()

	select {
	case err := <-merged:
		return err
	case <-ctx.Done():
	}

	graceCtx, cancel := context.WithTimeout(detached, e.cfg.timeout())
	defer cancel()

	// Not checked: a merge that never hears of it runs to its end, or to
	// the end of the wait, and either way that is what gets reported.
	_ = e.makeRemoteDir(graceCtx, stop)

	select {
	case err := <-merged:
		return carryResidue(ctx.Err(), err)
	case <-graceCtx.Done():
		return &residueError{err: ctx.Err(), left: unconfirmedMerge(dst)}
	}
}

// runMerge runs mergeScript. A merge that did not say how it ended, and one
// that says it could not close a directory, leave something behind.
func (e *Environment) runMerge(ctx context.Context, src, dst, suffix, stop string) error {
	out, code, err := e.runRaw(ctx, []string{"sh", "-c", mergeScript, "sh", src, dst, suffix, stop})
	if err != nil {
		return &residueError{err: err, left: unconfirmedMerge(dst)}
	}

	if code == 0 {
		return nil
	}

	msg := strings.TrimSpace(out)
	if msg == "" {
		return fmt.Errorf("moving the transfer into place at %q failed", dst)
	}

	failed := fmt.Errorf("moving the transfer into place at %q failed: %s", dst, msg)
	if strings.Contains(msg, mergeLeftOpen) {
		return &residueError{left: failed}
	}

	return failed
}

// unconfirmedMerge is what is known of a merge that was never heard from
// again.
func unconfirmedMerge(dst string) error {
	return fmt.Errorf("the move into place at %q may still be running, and read-only directories there may be left writable", dst)
}

// removeRemote deletes a staging directory, best effort and detached from
// any caller context: the transfer has already succeeded or failed on its
// own terms, and a leftover directory is not worth reporting in its
// place.
func (e *Environment) removeRemote(dir string) {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(context.Background()), e.cfg.timeout())
	defer cancel()

	if _, _, err := e.runRaw(ctx, []string{"rm", "-rf", "--", dir}); err != nil {
		return
	}
}

// classifyTransfer folds a daemon failure into the package taxonomy.
//
// A path the daemon cannot find is reported as fs.ErrNotExist, as every
// other provider reports a missing file. It matches invoke.ErrNotFound
// too, which is what this provider used to report, so a caller that
// checks for that still finds it.
func classifyTransfer(err error) error {
	msg := err.Error()

	switch {
	case strings.Contains(msg, "no such file or directory"),
		strings.Contains(msg, "Could not find the file"):
		return &notExistError{err: err}

	default:
		return &invoke.TransportError{Op: "archive", Err: err}
	}
}

// notExistError reports a path the daemon could not find. Its message is
// the daemon's own, which names the path; it matches fs.ErrNotExist and,
// for callers written against earlier releases, invoke.ErrNotFound.
type notExistError struct {
	err error
}

func (e *notExistError) Error() string {
	return e.err.Error()
}

func (e *notExistError) Unwrap() []error {
	return []error{e.err, fs.ErrNotExist, invoke.ErrNotFound}
}
