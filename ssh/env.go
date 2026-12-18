package ssh

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/ruffel/invoke"
	"golang.org/x/crypto/ssh"
)

// How a command's environment reaches it.
//
// Variables go out of band first, where they never appear in the remote
// process table. A server accepts only those its AcceptEnv setting names,
// though, and the stock setting names none — so refusal is the ordinary
// case rather than the exception, and running the command without its
// environment is not an option.
//
// Refused variables are therefore written to a file only the login user
// can read, which the command line sources and deletes before running the
// command. The values never reach an argument vector. The file goes in
// the first directory the login user can write, found once per
// Environment; see scratchDir. A caller who cannot use a file — a
// read-only target, say — can opt into carrying them on the command line
// instead, where every account on the host can read them.

// envDeliveryFailed is the exit status the delivery guard ends the
// session with when the environment file cannot be read, so the command
// was not run.
//
// It shares the command's session, so a command that ran can exit 93 of
// its own accord. The guard therefore also leaves a marker beside the file
// before it exits, under a name the command never learns, and a 93 is read
// as the guard's only when the marker is there; see deliveryVerdict.
const envDeliveryFailed = 93

// undeliveredSuffix names the marker the delivery guard leaves beside the
// file it could not read.
const undeliveredSuffix = ".undelivered"

// deliveryVerdict is what the server said, after a session ended with
// envDeliveryFailed, about whether the delivery guard left its marker.
type deliveryVerdict int

const (
	// deliveryUnchecked is a session nobody has asked about yet. It is
	// read as deliveryUnknown.
	deliveryUnchecked deliveryVerdict = iota

	// deliveryMade means the marker is absent: the guard let the command
	// run, and the 93 is the command's own.
	deliveryMade

	// deliveryFailed means the marker is there: the guard ended the
	// session before the command ran.
	deliveryFailed

	// deliveryUnknown means the server could not be asked.
	deliveryUnknown
)

// askDelivery asks the server whether the delivery guard for path left
// its marker, and removes the marker if so. It is detached from any
// caller's context, as removeRemoteFile is: the outcome it decides has
// already happened.
//
// Only whether the marker is there decides the answer. Removing it is
// best effort, and a removal that fails says nothing about whether the
// guard fired.
func (e *Environment) askDelivery(path string) deliveryVerdict {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(context.Background()), cleanupTimeout)
	defer cancel()

	_, code, err := e.runRaw(ctx, deliveryCheckCommand(path))

	switch {
	case err != nil:
		return deliveryUnknown
	case code == 0:
		return deliveryFailed
	case code == 1:
		return deliveryMade
	default:
		return deliveryUnknown
	}
}

// deliveryCheckCommand is the command line askDelivery runs: it exits 0
// when the guard for path left its marker, removing it, and 1 when not.
//
// Anything at the marker's name counts, a link included, whether or not
// it leads anywhere: the guard makes the marker under set -C, which
// refuses a name already taken, and a link left dangling is no less
// taken. Only the guard could have known the name to put it there.
func deliveryCheckCommand(path string) string {
	marker := quoteArg(path + undeliveredSuffix)

	return "{ [ -e " + marker + " ] || [ -h " + marker + " ]; } || exit 1; rm -f " + marker + "; exit 0"
}

// envGuardOutcome decides what a status of envDeliveryFailed on the file
// route means, given the verdict on the guard's marker. It reports false
// when the status is the command's own, to be read as any other exit is.
func envGuardOutcome(verdict deliveryVerdict, duration time.Duration) (invoke.Result, error, bool) { //nolint:revive // The flag distinguishes "the command's own" from a decided outcome.
	switch verdict {
	case deliveryMade:
		return invoke.Result{}, nil, false

	case deliveryFailed:
		// The guard says the command was never started, which is
		// precisely what makes the failure safe to retry.
		return invoke.Result{ExitCode: -1, Duration: duration}, &invoke.TransportError{
			Op:  "env",
			Err: errors.New("the environment file could not be read before the command ran, so the command was not started"),
		}, true

	default:
		return invoke.Result{ExitCode: -1, Duration: duration}, fmt.Errorf(
			"ssh: wait: the session ended with status %d, which is both the command's to use and how the "+
				"environment file reports it could not be read, and the server could not be asked which, "+
				"so the command may or may not have run", envDeliveryFailed), true
	}
}

// cleanupTimeout bounds the best-effort removal of a delivery file.
const cleanupTimeout = 10 * time.Second

// deliverEnv arranges for env to reach the command, returning any
// prologue the command line needs to carry and the path of the delivery
// file when the file route is in use.
func (e *Environment) deliverEnv(ctx context.Context, session *ssh.Session, env []string) (string, string, error) {
	var refused []string

	for _, pair := range env {
		key, value, ok := strings.Cut(pair, "=")
		if !ok {
			continue
		}

		if err := session.Setenv(key, value); err != nil {
			refused = append(refused, pair)
		}
	}

	if len(refused) == 0 {
		return "", "", nil
	}

	if e.cfg.CommandLineEnv {
		return exportPrologue(refused), "", nil
	}

	notDelivered := func(err error) error {
		return fmt.Errorf(
			"ssh: start: the server refused %s and they could not be delivered by file either; "+
				"pass WithCommandLineEnv to send them on the command line, where every account "+
				"on the host can read them: %w",
			strings.Join(refusedNames(refused), ", "), err)
	}

	dir, err := e.scratchDir(ctx)
	if err != nil {
		return "", "", notDelivered(err)
	}

	// A name no concurrent command, and no attacker, can predict: a
	// predictable name is one that can be created first, so the file
	// would be written to something somebody else owns.
	file := envFilePath(dir, rand.Text())

	if err := e.writeRemoteFile(ctx, file, exportScript(refused)); err != nil {
		return "", "", notDelivered(err)
	}

	return sourcePrologue(file), file, nil
}

// envFilePath names the delivery file called .invoke-env-name in dir.
//
// It is joined as written rather than cleaned: the probe checked the
// directory it was given, and cleaning away a .. that follows a link
// names a different one.
func envFilePath(dir, name string) string {
	return strings.TrimRight(dir, "/") + "/.invoke-env-" + name
}

// scratchCache remembers the directory the file route writes in, once a
// probe has found one; see scratchDir.
type scratchCache struct {
	mu  sync.Mutex
	dir string
}

// get returns the remembered directory, or asks probe for one and
// remembers what it finds.
//
// The lock is not held while probe runs, so a caller whose context ends
// is never kept waiting on someone else's round trip. Callers who arrive
// together before anything is remembered may each probe; every probe
// names its own entry, so they cannot trip over one another, and the
// first answer stored is the one every later caller gets. A failure is
// not remembered: it may be the caller's context ending, or a full disk
// that will not stay full, and the next command asks again.
func (c *scratchCache) get(ctx context.Context, probe func(context.Context) (string, error)) (string, error) {
	c.mu.Lock()
	dir := c.dir
	c.mu.Unlock()

	if dir != "" {
		return dir, nil
	}

	found, err := probe(ctx)
	if err != nil {
		return "", err
	}

	c.mu.Lock()
	defer c.mu.Unlock()

	if c.dir == "" {
		c.dir = found
	}

	return c.dir, nil
}

// errNoScratch reports that no candidate directory could be written.
var errNoScratch = errors.New(
	"no directory the login user can write, and nobody else can replace a file in, " +
		"was found among $TMPDIR, /tmp, /var/tmp, /dev/shm, /run and $HOME")

// scratchDir returns a directory the login user can create files in,
// for the delivery file, probing the server the first time it is needed.
//
// A fixed /tmp is not always writable: a read-only root filesystem takes
// it with it, and some hosts give each login a TMPDIR of its own instead.
// When no candidate can be written the route fails, rather than run the
// command without the variables it was given.
func (e *Environment) scratchDir(ctx context.Context) (string, error) {
	return e.scratch.get(ctx, func(ctx context.Context) (string, error) {
		out, code, err := e.runRaw(ctx, scratchProbeScript(rand.Text()))

		return pickScratch(out, code, err)
	})
}

// pickScratch reads the scratch probe's answer. A login whose shell
// start-up files print something can put text ahead of it, so the
// answer is the last line, and it must be an absolute path.
func pickScratch(out string, code int, err error) (string, error) {
	if err != nil {
		return "", err
	}

	if code != 0 {
		return "", errNoScratch
	}

	lines := strings.Split(strings.TrimRight(out, "\n"), "\n")

	dir := lines[len(lines)-1]
	if !strings.HasPrefix(dir, "/") {
		return "", fmt.Errorf("the probe for a writable directory answered %q, which is not an absolute path", dir)
	}

	return dir, nil
}

// scratchProbeScript prints the first directory the login user can create
// an entry in, and that nobody else can take an entry away from, and exits
// 1 when there is none. name is a name no one else can predict, of letters
// and digits only.
//
// The file is sourced as the login user, so whoever can replace it after
// it is written can run what they like as that user. set -C and an
// unpredictable name guard its creation, not its replacement: in a
// directory others can write, any of them can rename it away and put
// their own in its place, unless the sticky bit limits that to the
// entry's owner and the directory's. So a directory that its group or
// everyone can write is refused without the sticky bit, and one owned by
// anybody but root or the login user is refused outright, its owner
// being able to replace entries whatever the mode. A failure to tell
// refuses the directory too. Owner and mode come from ls -ldnL, whose
// long format POSIX fixes and BusyBox shares, rather than find, whose
// options differ between GNU, BSD and BusyBox, or test -O, which POSIX
// lacks; -L judges a link by the directory it leads to.
//
// Writability is found by creating an entry, because a directory can be
// marked writable on a filesystem mounted read-only. The entry is a
// directory, because mkdir never follows a link: another user of a shared
// directory cannot plant one at the name and have the probe write through
// it. A relative directory is skipped, because a command run in another
// working directory would look for the file somewhere else.
func scratchProbeScript(name string) string {
	entry := `"$d/.invoke-probe-` + name + `"`

	return `u=$(id -u) || exit 1; ` +
		`for d in "${TMPDIR:-}" /tmp /var/tmp /dev/shm /run "${HOME:-}"; do ` +
		`case "$d" in /*) ;; *) continue ;; esac; ` +
		`[ -d "$d" ] || continue; ` +
		`m=$(ls -ldnL "$d" 2>/dev/null) || continue; set -f; set -- $m; set +f; ` +
		`[ "${3:-}" = 0 ] || [ "${3:-}" = "$u" ] || continue; ` +
		`case "${1:-}" in ?????w*|????????w*) case "$1" in ?????????[tT]*) ;; *) continue ;; esac ;; esac; ` +
		`if mkdir ` + entry + ` 2>/dev/null; then rmdir ` + entry + `; printf '%s\n' "$d"; exit 0; fi; ` +
		`done; exit 1`
}

// writeRemoteFile creates a file readable only by the login user, with
// its content carried on the command's input rather than its arguments.
//
// It returns as soon as ctx ends. A write the server completes after that
// is removed once it does, so a caller who stopped waiting leaves no file
// behind; see await. A write that fails is removed too, however far it
// got, unless the connection has gone with it and nothing can be asked of
// the server any more.
func (e *Environment) writeRemoteFile(ctx context.Context, path, content string) error {
	_, err := await(ctx, func() (struct{}, error) {
		session, err := e.client.NewSession()
		if err != nil {
			return struct{}{}, &invoke.TransportError{Op: "session", Err: err}
		}

		defer func() { _ = session.Close() }()

		stop := context.AfterFunc(ctx, func() { _ = session.Close() })
		defer stop()

		session.Stdin = strings.NewReader(content)

		if err := session.Run(loginLine(writeFileCommand(path))); err != nil {
			e.removeRemoteFile(path) //nolint:contextcheck // Cleanup is detached by design; see removeRemoteFile.

			return struct{}{}, &invoke.TransportError{Op: "write", Err: err}
		}

		return struct{}{}, nil
	}, func(struct{}) { //nolint:contextcheck // Cleanup is detached by design; see removeRemoteFile.
		e.removeRemoteFile(path)
	})
	// A failure after ctx ended is the cancellation's doing. A write that
	// succeeded stands, so its path reaches the caller, who removes it.
	if err != nil {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return ctxErr
		}
	}

	return err
}

// writeFileCommand is the command line that writes its input to path,
// readable by the login user alone.
//
// set -C makes the redirection create the file or fail: it never opens
// one that is already there, nor follows a link planted at the name to a
// file somebody else chose.
func writeFileCommand(path string) string {
	return "set -C; umask 077; cat > " + quoteArg(path)
}

// removeRemoteFile deletes a file this package created, best effort and
// detached from any caller context: the outcome the file supported has
// already been decided, and a secret left on disk is worth one more
// round trip.
func (e *Environment) removeRemoteFile(path string) {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(context.Background()), cleanupTimeout)
	defer cancel()

	if _, _, err := e.runRaw(ctx, "rm -f "+quoteArg(path)); err != nil {
		return // Best effort: the outcome the file supported is already decided.
	}
}

// refusedNames lists the variable names from KEY=VALUE pairs, so an error
// can name them without quoting their values.
func refusedNames(pairs []string) []string {
	names := make([]string, 0, len(pairs))

	for _, pair := range pairs {
		key, _, _ := strings.Cut(pair, "=")
		names = append(names, key)
	}

	return names
}

// exportScript renders KEY=VALUE pairs as a shell script that exports
// them, for a file the command line sources.
func exportScript(pairs []string) string {
	var script strings.Builder

	for _, pair := range pairs {
		if key, value, ok := strings.Cut(pair, "="); ok {
			script.WriteString("export " + key + "=" + quoteArg(value) + "\n")
		}
	}

	return script.String()
}

// exportPrologue renders the pairs directly onto the command line, where
// they are visible to every account on the remote host.
func exportPrologue(pairs []string) string {
	var prologue strings.Builder

	for _, pair := range pairs {
		if key, value, ok := strings.Cut(pair, "="); ok {
			prologue.WriteString("export " + key + "=" + quoteArg(value) + "; ")
		}
	}

	return prologue.String()
}

// sourcePrologue reads the environment from a file and removes it before
// the command runs, so it exists only for the moment in between.
//
// Failing to read it exits rather than running the command without its
// environment, which is the outcome this whole route exists to avoid. It
// leaves a marker first, which is what tells that exit apart from the
// command's own; see envDeliveryFailed. The marker is made by true, an
// ordinary built-in: a redirection that fails on a special one, such as
// colon, would end the shell with some other status.
// The marker is made under set -C, as the file is, so it never writes
// through a link planted at its name. That can only refuse a name that
// is already taken, and then the shell still exits 93 and something is
// at the name for askDelivery to find, so the verdict stands. The option
// is set only on the way out, where the command never sees it.
// The readability test stands on its own ahead of the source: dot is a
// special built-in, and a POSIX shell aborts outright when one fails,
// skipping any || that was waiting to catch it — the guard would never
// fire from where it looks like it belongs.
//
// The file is removed under the session's own PATH rather than the one
// it just set. A caller's PATH that names only their own tools has no rm
// on it, and the file, secrets and all, stayed where it was. Saving and
// restoring PATH costs no process, unlike asking where rm is, and
// unlike command -p it finds rm wherever this host keeps it.
func sourcePrologue(path string) string {
	quoted := quoteArg(path)

	return "[ -r " + quoted + " ] || { set -C; true 2>/dev/null >" + quoteArg(path+undeliveredSuffix) +
		"; exit " + strconv.Itoa(envDeliveryFailed) + "; }; " +
		"__invoke_path=$PATH; . " + quoted + "; " +
		"__invoke_caller_path=$PATH; PATH=$__invoke_path; rm -f " + quoted + "; " +
		"PATH=$__invoke_caller_path; unset __invoke_path __invoke_caller_path; "
}
