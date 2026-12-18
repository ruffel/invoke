package ssh_test

import (
	"bytes"
	"context"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/ruffel/invoke"
	"github.com/ruffel/invoke/ssh"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// runOutput starts a command and returns its stdout and result.
func runOutput(t *testing.T, env *ssh.Environment, cmd invoke.Command) (string, invoke.Result, error) {
	t.Helper()

	var out bytes.Buffer

	proc, err := env.Start(t.Context(), cmd, invoke.IO{Stdout: &out})
	if err != nil {
		return "", invoke.Result{}, err
	}

	result, waitErr := proc.Wait()

	return out.String(), result, waitErr
}

// TestArgumentsSurviveVerbatim checks the shell-quoted command line
// delivers each argument exactly as given. The SSH protocol carries a
// command string rather than an argv, so every one of these is a chance
// for the remote shell to reinterpret the caller's data.
func TestArgumentsSurviveVerbatim(t *testing.T) {
	t.Parallel()

	args := map[string]string{
		"spaces":               "two words",
		"single quote":         "it's here",
		"quote adjacent":       `'quoted'`,
		"double quote":         `say "hi"`,
		"command substitution": "$(id)",
		"backticks":            "`id`",
		"variable":             "$HOME",
		"semicolon":            "a; echo pwned",
		"pipe":                 "a | echo pwned",
		"ampersand":            "a && echo pwned",
		"newline":              "line one\nline two",
		"tab":                  "a\tb",
		"backslash":            `back\slash`,
		"glob":                 "*",
		"tilde":                "~",
		"unicode":              "héllo→world",
		"empty":                "",
		"leading dash":         "--flag=value",
	}

	env := dialServer(t, startTestServer(t))

	for label, arg := range args {
		t.Run(label, func(t *testing.T) {
			t.Parallel()

			// printf %s writes the argument with no interpretation of
			// its own, so any difference is the transport's doing.
			out, result, err := runOutput(t, env, invoke.New("printf", "%s", arg))
			require.NoError(t, err)
			require.Equal(t, 0, result.ExitCode)

			assert.Equal(t, arg, out)
		})
	}
}

// TestWorkdirSurvivesMetacharacters checks a working directory carrying
// shell metacharacters is applied as a directory, not as script.
func TestWorkdirSurvivesMetacharacters(t *testing.T) {
	t.Parallel()

	base := t.TempDir()
	dir := filepath.Join(base, "od'd $(id) dir")

	require.NoError(t, os.Mkdir(dir, 0o750), "mkdir")

	env := dialServer(t, startTestServer(t))

	cmd := invoke.New("pwd")
	cmd.Dir = dir

	out, result, err := runOutput(t, env, cmd)
	require.NoError(t, err)
	require.Equal(t, 0, result.ExitCode)

	assert.Equal(t, dir, strings.TrimSpace(out))
}

// TestEnvIsNotVisibleInTheCommandLine checks environment variables are
// delivered out of band. Anything placed on the command line is visible
// in the remote process table to every user on the host, so a secret
// passed as an environment variable must never appear there.
func TestEnvIsNotVisibleInTheCommandLine(t *testing.T) {
	t.Parallel()

	const secret = "s3cr3t-value-not-in-argv"

	srv := startTestServer(t)
	env := dialServer(t, srv)

	cmd := invoke.New("printenv", "TOKEN")
	cmd.Env = []string{"TOKEN=" + secret}

	out, result, err := runOutput(t, env, cmd)
	require.NoError(t, err)
	require.Equal(t, 0, result.ExitCode, "the variable did not reach the command")
	require.Equal(t, secret, strings.TrimSpace(out), "the variable did not reach the command")

	for _, line := range srv.recordedExecs() {
		assert.NotContains(t, line, secret, "the secret appeared in the remote command line")
	}
}

// TestHostileEnvNameIsRefusedBeforeTheCommandRuns checks a name that would
// become script when rendered for the shell never reaches it.
//
// Variables the server declines are delivered by generating shell text, so
// a name carrying punctuation would stop being a name and start being
// commands. The refusal happens before anything is started.
func TestHostileEnvNameIsRefusedBeforeTheCommandRuns(t *testing.T) {
	t.Parallel()

	env := dialServer(t, startTestServer(t))

	for _, hostile := range []string{
		`X; touch /tmp/invoke-pwned; Y=1`,
		"A`touch /tmp/invoke-pwned`=1",
		"B$(touch /tmp/invoke-pwned)=1",
	} {
		cmd := invoke.New("true")
		cmd.Env = []string{hostile}

		_, err := env.Start(t.Context(), cmd, invoke.IO{})
		require.Error(t, err, "a hostile environment name must be refused: %q", hostile)
	}

	assert.NoFileExists(t, "/tmp/invoke-pwned", "the injected command ran")
}

// TestMalformedEnvEntryIsRefused checks an entry that is not KEY=VALUE
// fails the command rather than being dropped. No target consumes such an
// entry, so accepting it would only ever hide a mistake.
func TestMalformedEnvEntryIsRefused(t *testing.T) {
	t.Parallel()

	env := dialServer(t, startTestServer(t))

	cmd := invoke.New("printenv", "KEEP")
	cmd.Env = []string{"NO_EQUALS_SIGN", "KEEP=kept"}

	_, err := env.Start(t.Context(), cmd, invoke.IO{})
	require.ErrorContains(t, err, "NO_EQUALS_SIGN", "the error must name the offending entry")
}

// TestUnexecutableFileIsNotFound checks a file that exists but cannot be
// executed is reported as an unresolvable command rather than as a
// runtime exit code.
func TestUnexecutableFileIsNotFound(t *testing.T) {
	t.Parallel()

	path := filepath.Join(t.TempDir(), "not-executable")
	require.NoError(t, os.WriteFile(path, []byte("#!/bin/sh\necho hi\n"), 0o600), "writing fixture")

	env := dialServer(t, startTestServer(t))

	_, err := env.Start(t.Context(), invoke.New(path), invoke.IO{})
	assert.ErrorIs(t, err, invoke.ErrNotFound, "Start of a non-executable file")
}

// TestRelativePathResolvesAgainstWorkdir checks a relative executable is
// resolved against the command's working directory, which is where the
// command itself runs — the pre-flight check must agree with it.
func TestRelativePathResolvesAgainstWorkdir(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()

	script := filepath.Join(dir, "script.sh")
	require.NoError(t, os.WriteFile(script, []byte("#!/bin/sh\necho ran\n"), 0o700), "writing script")

	env := dialServer(t, startTestServer(t))

	cmd := invoke.New("./script.sh")
	cmd.Dir = dir

	out, result, err := runOutput(t, env, cmd)
	require.NoError(t, err)
	require.Equal(t, 0, result.ExitCode)

	assert.Equal(t, "ran", strings.TrimSpace(out))
}

// exitReportBound and exitReportPoll bound the wait for the server to put
// a command's exit status on the wire. The two margins cover the steps
// either side of the cancellation that nothing here can observe:
// statusDeliveryMargin is the client reading that status off the wire,
// and cancelObservationMargin is the provider noticing the cancellation
// before the drain lets go. Both are one in-process hop, so they are
// orders of magnitude wider than the step they cover.
const (
	exitReportBound         = 5 * time.Second
	exitReportPoll          = 5 * time.Millisecond
	statusDeliveryMargin    = 250 * time.Millisecond
	cancelObservationMargin = 250 * time.Millisecond
)

// TestNonZeroExitSurvivesConcurrentCancel covers the half of cancellation
// attribution the contract cannot reach: the contract pins a clean exit,
// and a status the server reported is authoritative whatever it says.
func TestNonZeroExitSurvivesConcurrentCancel(t *testing.T) {
	t.Parallel()

	srv := startTestServer(t)
	env := dialServer(t, srv)

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()

	release := make(chan struct{})
	written := make(chan struct{})

	stdout := writerFunc(func(p []byte) (int, error) {
		close(written)
		<-release

		return len(p), nil
	})

	proc, err := env.Start(ctx, invoke.Shell("echo out; exit 9"), invoke.IO{Stdout: stdout})
	require.NoError(t, err)

	<-written

	// The status has to reach the client before the cancellation, or the
	// test measures which of the two won the race rather than what the
	// provider does with a status it already holds.
	//
	// That is two steps, and only the first can be watched: the server
	// says when it has sent the status, and the client's reading of it
	// happens inside the ssh package where no test can see it. So the
	// send is waited for, and the read is given a margin — which is what
	// keeps the wait for the command to exit from being a margin too.
	require.Eventually(t, func() bool { return srv.exitsReported() > 0 },
		exitReportBound, exitReportPoll,
		"the server never reported the command's exit status")

	time.Sleep(statusDeliveryMargin)

	cancel()

	// A margin rather than a rendezvous: the provider offers no moment
	// at which it has observably noticed the cancellation, and the point
	// is that it had every chance to before the drain let go.
	time.Sleep(cancelObservationMargin)

	close(release)

	result, waitErr := proc.Wait()

	var exitErr *invoke.ExitError

	require.ErrorAs(t, waitErr, &exitErr,
		"the server reported exit 9 before the cancellation; that status must survive it")

	assert.Equal(t, 9, exitErr.Code, "the reported exit status was rewritten")
	assert.Equal(t, 9, result.ExitCode, "the reported exit code was rewritten")
}

// writerFunc adapts a function to io.Writer.
type writerFunc func([]byte) (int, error)

func (f writerFunc) Write(p []byte) (int, error) { return f(p) }

// deliveredEnvFile digs the delivery file's path out of the recorded
// execs, so a test can check what became of it on the host the test
// server runs commands on.
func deliveredEnvFile(t *testing.T, srv *testServer) string {
	t.Helper()

	for _, line := range srv.recordedExecs() {
		if files := envFilesNamedIn(line); len(files) > 0 {
			return files[0]
		}
	}

	t.Fatal("no delivery file appears in the recorded execs")

	return ""
}

// TestEnvFilesNamedInReadsQuotedPaths checks the helper the file-route
// tests rely on recovers a delivery file's path from its quoting whole,
// spaces and quotes included, and passes over the guard's marker.
func TestEnvFilesNamedInReadsQuotedPaths(t *testing.T) {
	t.Parallel()

	line := `[ -r '/tmp/it'\''s here/.invoke-env-ABC' ] || { true >'/tmp/it'\''s here/.invoke-env-ABC.undelivered'; }; ` +
		`printf '%s\n' x; exec 'printenv' 'TOKEN'`

	assert.Equal(t, []string{"/tmp/it's here/.invoke-env-ABC"}, envFilesNamedIn(line))
	assert.Empty(t, envFilesNamedIn("exec 'printenv' 'TOKEN'"))
}

// TestFileEnvRouteDeliversAndCleansUp runs the file-based delivery route
// end to end against a server that refuses env requests — the stock
// sshd posture — and holds it to both halves of its promise: the value
// arrives, and the file is gone before the command runs.
func TestFileEnvRouteDeliversAndCleansUp(t *testing.T) {
	t.Parallel()

	const secret = "file-route-value"

	srv := startTestServer(t, withRefusedEnv())
	env := dialServer(t, srv)

	cmd := invoke.New("printenv", "TOKEN")
	cmd.Env = []string{"TOKEN=" + secret}

	out, result, err := runOutput(t, env, cmd)
	require.NoError(t, err)
	require.Equal(t, 0, result.ExitCode, "the variable did not reach the command")
	assert.Equal(t, secret, strings.TrimSpace(out), "the variable did not reach the command")

	_, statErr := os.Stat(deliveredEnvFile(t, srv))
	assert.True(t, os.IsNotExist(statErr),
		"the delivery file must be gone before the command runs")

	for _, line := range srv.recordedExecs() {
		assert.NotContains(t, line, secret, "the secret appeared in a remote command line")
	}
}

// TestFileEnvRouteCleansUpWithoutRmOnTheCallersPath checks the delivery
// file is removed when the PATH the caller sets has no rm on it.
//
// The file is removed after it is sourced, so the removal runs with the
// caller's environment in force, PATH included. A PATH that carries only
// the caller's own tools is ordinary, and it left the file, secrets and
// all, in /tmp.
func TestFileEnvRouteCleansUpWithoutRmOnTheCallersPath(t *testing.T) {
	t.Parallel()

	const secret = "no-rm-value"

	printenv, err := exec.LookPath("printenv")
	require.NoError(t, err, "the host needs printenv for this test")

	bin := t.TempDir()
	require.NoError(t, os.Symlink(printenv, filepath.Join(bin, "printenv")), "linking the caller's one tool")

	srv := startTestServer(t, withRefusedEnv())
	env := dialServer(t, srv)

	cmd := invoke.New("printenv", "TOKEN")
	cmd.Env = []string{"PATH=" + bin, "TOKEN=" + secret}

	out, result, err := runOutput(t, env, cmd)
	require.NoError(t, err)
	require.Equal(t, 0, result.ExitCode, "the variable did not reach the command")
	assert.Equal(t, secret, strings.TrimSpace(out), "the variable did not reach the command")

	_, statErr := os.Stat(deliveredEnvFile(t, srv))
	assert.True(t, os.IsNotExist(statErr),
		"the delivery file must be gone even when the caller's PATH has no rm")

	// The removal borrows the session's PATH and hands the caller's back:
	// the command runs under the PATH the caller set, and none of the
	// bookkeeping reaches it.
	whole := invoke.New("printenv")
	whole.Env = cmd.Env

	out, _, err = runOutput(t, env, whole)
	require.NoError(t, err)
	assert.Contains(t, out, "PATH="+bin+"\n", "the command must run under the caller's PATH")
	assert.NotContains(t, out, "__invoke_", "the prologue's own variables leaked into the command")
}

// TestFileEnvGuardReportsAnUndeliveredEnvironment pins the route's
// failure half. When the delivery file cannot be read — a tmp cleaner
// got there first — the command must not run without its environment,
// and the caller must hear a delivery failure rather than a verdict
// from a command that never started.
func TestFileEnvGuardReportsAnUndeliveredEnvironment(t *testing.T) {
	t.Parallel()

	srv := startTestServer(t, withRefusedEnv(), withSabotagedEnvFile())
	env := dialServer(t, srv)

	marker := filepath.Join(t.TempDir(), "ran")

	cmd := invoke.New("touch", marker)
	cmd.Env = []string{"TOKEN=never-delivered"}

	_, _, err := runOutput(t, env, cmd)
	require.Error(t, err, "an undelivered environment must not read as success")

	var transportErr *invoke.TransportError

	assert.ErrorAs(t, err, &transportErr,
		"the command never ran, so the failure is retryable transport, not a verdict")

	var exitErr *invoke.ExitError

	assert.NotErrorAs(t, err, &exitErr,
		"a delivery failure must not be dressed as the command's own exit")

	_, statErr := os.Stat(marker)
	assert.True(t, os.IsNotExist(statErr),
		"the command ran without the environment it was promised")
}

// TestExitStatusReservedByTheGuardStaysAnExitElsewhere pins the
// reservation's scope: only the file route reads exit 93 as a delivery
// failure. A command exiting 93 without one is its own verdict.
func TestExitStatusReservedByTheGuardStaysAnExitElsewhere(t *testing.T) {
	t.Parallel()

	srv := startTestServer(t)
	env := dialServer(t, srv)

	_, result, err := runOutput(t, env, invoke.Shell("exit 93"))

	var exitErr *invoke.ExitError

	require.ErrorAs(t, err, &exitErr, "exit 93 without file delivery is the command's own")
	assert.Equal(t, 93, exitErr.Code)
	assert.Equal(t, 93, result.ExitCode)
}

// TestFileEnvRouteKeepsACommandsOwnExit93 checks a command that ran and
// exited 93 on the file route reports that exit, and is not mistaken for
// the delivery guard, which exits 93 too.
//
// The guard's exit means the command never ran, which is a TransportError
// and retried. Read into a command that did run, a retry runs it again.
func TestFileEnvRouteKeepsACommandsOwnExit93(t *testing.T) {
	t.Parallel()

	srv := startTestServer(t, withRefusedEnv())
	env := dialServer(t, srv)

	marker := filepath.Join(t.TempDir(), "ran")

	cmd := invoke.New("sh", "-c", `touch "$1"; exit 93`, "sh", marker)
	cmd.Env = []string{"TOKEN=delivered"}

	_, result, err := runOutput(t, env, cmd)

	var transportErr *invoke.TransportError

	require.NotErrorAs(t, err, &transportErr, "a command that ran must not be retryable")

	var exitErr *invoke.ExitError

	require.ErrorAs(t, err, &exitErr, "the command ran and exited 93, which is its own outcome")
	assert.Equal(t, 93, exitErr.Code)
	assert.Equal(t, 93, result.ExitCode)

	_, statErr := os.Stat(marker)
	assert.NoError(t, statErr, "the command was to have run")
}

// TestFileEnvIsRemovedWhenTheCommandCannotStart pins the orphan half:
// a delivery file written for a command whose exec the server then
// refuses must not outlive the failure.
func TestFileEnvIsRemovedWhenTheCommandCannotStart(t *testing.T) {
	t.Parallel()

	srv := startTestServer(t, withRefusedEnv(), withRefusedEnvCommandExec())
	env := dialServer(t, srv)

	cmd := invoke.New("true")
	cmd.Env = []string{"TOKEN=orphaned"}

	proc, err := env.Start(t.Context(), cmd, invoke.IO{})
	if err == nil {
		_ = proc.Close()

		require.Fail(t, "the server refused the exec; Start cannot have succeeded")
	}

	var transportErr *invoke.TransportError

	assert.ErrorAs(t, err, &transportErr, "a refused exec is the transport's failure")

	_, statErr := os.Stat(deliveredEnvFile(t, srv))
	assert.True(t, os.IsNotExist(statErr),
		"values the caller deemed too sensitive for an argv must not persist on disk")
}

// TestFileEnvIsRemovedWhenItsWriteFails checks a delivery file whose write
// was reported as failed is removed, whatever it got as far as writing.
// The values in it were meant to exist only for the instant before the
// command reads them, and no command will.
func TestFileEnvIsRemovedWhenItsWriteFails(t *testing.T) {
	t.Parallel()

	srv := startTestServer(t, withRefusedEnv(), withFailedEnvWrites())
	env := dialServer(t, srv)

	cmd := invoke.New("true")
	cmd.Env = []string{"TOKEN=partly-written"}

	proc, err := env.Start(t.Context(), cmd, invoke.IO{})
	if err == nil {
		_ = proc.Close()

		require.Fail(t, "the write of the delivery file failed; Start cannot have succeeded")
	}

	_, statErr := os.Stat(deliveredEnvFile(t, srv))
	assert.True(t, os.IsNotExist(statErr),
		"values the caller deemed too sensitive for an argv must not persist on disk")
}

// TestFileEnvRouteWritesInTheLoginsTMPDIR checks the delivery file goes
// where the login says temporary files go, rather than to a /tmp that is
// assumed, and that the directory is found once for every command. A
// TMPDIR whose name the shell would split or unquote is used as named.
func TestFileEnvRouteWritesInTheLoginsTMPDIR(t *testing.T) {
	t.Parallel()

	for name, dirName := range map[string]string{
		"plain":        "",
		"with a space": "with space",
		"with a quote": "it's",
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			tmpdir := t.TempDir()
			if dirName != "" {
				tmpdir = filepath.Join(tmpdir, dirName)
				require.NoError(t, os.Mkdir(tmpdir, 0o700))
			}

			srv := startTestServer(t, withRefusedEnv(), withLoginEnv("TMPDIR="+tmpdir))
			env := dialServer(t, srv)

			for _, secret := range []string{"first-value", "second-value"} {
				cmd := invoke.New("printenv", "TOKEN")
				cmd.Env = []string{"TOKEN=" + secret}

				out, result, err := runOutput(t, env, cmd)
				require.NoError(t, err)
				require.Equal(t, 0, result.ExitCode, "the variable did not reach the command")
				assert.Equal(t, secret, strings.TrimSpace(out), "the variable did not reach the command")
			}

			assert.Equal(t, tmpdir, filepath.Dir(deliveredEnvFile(t, srv)),
				"the delivery file was not written in TMPDIR")
			assert.Equal(t, 1, srv.probesRun(), "the directory must be found once, not for every command")

			entries, err := os.ReadDir(tmpdir)
			require.NoError(t, err)
			assert.Empty(t, entries, "the route left something behind in TMPDIR")
		})
	}
}

// TestFileEnvRouteSkipsATMPDIRItCannotUse checks a TMPDIR the file cannot
// go in is passed over for the next candidate, rather than failing the
// command or writing somewhere a command elsewhere would not look.
func TestFileEnvRouteSkipsATMPDIRItCannotUse(t *testing.T) {
	t.Parallel()

	for name, tmpdir := range map[string]string{
		"missing":  filepath.Join(t.TempDir(), "missing"),
		"relative": "relative-tmp",
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			srv := startTestServer(t, withRefusedEnv(), withLoginEnv("TMPDIR="+tmpdir))
			env := dialServer(t, srv)

			cmd := invoke.New("printenv", "TOKEN")
			cmd.Env = []string{"TOKEN=delivered"}

			out, _, err := runOutput(t, env, cmd)
			require.NoError(t, err)
			assert.Equal(t, "delivered", strings.TrimSpace(out), "the variable did not reach the command")

			file := deliveredEnvFile(t, srv)
			assert.True(t, filepath.IsAbs(file), "the delivery file %q is not at an absolute path", file)
			assert.NotEqual(t, tmpdir, filepath.Dir(file), "the delivery file went in a TMPDIR it cannot use")
		})
	}
}

// TestFileEnvRouteFailsWithoutAWritableDirectory checks a host with
// nowhere to write the delivery file refuses the command, rather than run
// it without the variables it was given, and says what to do instead.
func TestFileEnvRouteFailsWithoutAWritableDirectory(t *testing.T) {
	t.Parallel()

	srv := startTestServer(t, withRefusedEnv(), withNoScratch())
	env := dialServer(t, srv)

	ran := filepath.Join(t.TempDir(), "ran")

	cmd := invoke.New("touch", ran)
	cmd.Env = []string{"TOKEN=undeliverable"}

	for range 2 {
		proc, err := env.Start(t.Context(), cmd, invoke.IO{})
		if err == nil {
			_ = proc.Close()

			require.Fail(t, "there is nowhere to deliver the variables; Start cannot have succeeded")
		}

		assert.ErrorContains(t, err, "TOKEN", "the error must name the variables left undelivered")
		assert.ErrorContains(t, err, "WithCommandLineEnv", "the error must say what to do instead")

		var transportErr *invoke.TransportError

		assert.NotErrorAs(t, err, &transportErr, "a host with nowhere to write will not have somewhere on a retry")
	}

	_, statErr := os.Stat(ran)
	assert.True(t, os.IsNotExist(statErr), "the command ran without its environment")

	for _, line := range srv.recordedExecs() {
		assert.NotContains(t, line, "cat > '", "a delivery file was written with nowhere to write it")
	}

	assert.Equal(t, 2, srv.probesRun(), "a failed probe must not be remembered")
}

// TestTeardownKillSurvivesADroppedSignal checks that Close and
// cancellation still end the remote command when the server drops the
// first kill. OpenSSH does that to a kill that arrives before the
// session's child has made itself a process group, and then holds the
// channel open until the command exits on its own.
func TestTeardownKillSurvivesADroppedSignal(t *testing.T) {
	t.Parallel()

	teardowns := map[string]func(proc invoke.Process, cancel context.CancelFunc){
		"close":  func(proc invoke.Process, _ context.CancelFunc) { _ = proc.Close() },
		"cancel": func(_ invoke.Process, cancel context.CancelFunc) { cancel() },
	}

	for name, teardown := range teardowns {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			srv := startTestServer(t, withDroppedSignals(1))
			env := dialServer(t, srv)

			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()

			proc, err := env.Start(ctx, invoke.New("sleep", "30"), invoke.IO{})
			require.NoError(t, err)

			before := srv.exitsReported()

			teardown(proc, cancel)

			require.Eventually(t, func() bool { return srv.exitsReported() > before },
				exitReportBound, exitReportPoll,
				"the command outlived its teardown; the dropped kill was never repeated")

			assert.Equal(t, int32(1), srv.signalsDropped.Load(), "the server must have dropped the first kill")

			_ = proc.Close()
		})
	}
}

// TestSignalSurvivesADroppedDelivery checks that a signal sent straight
// after Start reaches the command even when the server drops the first
// attempt, as OpenSSH does before the session's child has made itself a
// process group.
func TestSignalSurvivesADroppedDelivery(t *testing.T) {
	t.Parallel()

	srv := startTestServer(t, withDroppedSignals(1))
	env := dialServer(t, srv)

	proc, err := env.Start(t.Context(), invoke.New("sleep", "30"), invoke.IO{})
	require.NoError(t, err)

	defer func() { _ = proc.Close() }()

	before := srv.exitsReported()

	require.NoError(t, proc.Signal(invoke.SIGTERM))

	require.Eventually(t, func() bool { return srv.exitsReported() > before },
		exitReportBound, exitReportPoll,
		"Signal reported success, but the command never received it")

	_, waitErr := proc.Wait()

	var exitErr *invoke.ExitError

	require.ErrorAs(t, waitErr, &exitErr)
	assert.Equal(t, invoke.SIGTERM, exitErr.Signal)
	assert.Equal(t, int32(1), srv.signalsDropped.Load(), "the server must have dropped the first attempt")
}

// TestUndeliveredSignalIsNotSupported checks that a signal the server
// keeps refusing is reported, never passed off as delivered.
func TestUndeliveredSignalIsNotSupported(t *testing.T) {
	t.Parallel()

	srv := startTestServer(t, withDroppedSignals(math.MaxInt32))
	env := dialServer(t, srv)

	proc, err := env.Start(t.Context(), invoke.New("sleep", "30"), invoke.IO{})
	require.NoError(t, err)

	defer func() { _ = proc.Close() }()

	assert.ErrorIs(t, proc.Signal(invoke.SIGTERM), invoke.ErrNotSupported)
}

// TestALostStartReplyIsNotRetryable checks a connection lost while Start
// waits for the server to confirm the command is not reported as a
// TransportError, the one failure a retry acts on.
//
// The server has the request by then and may have started the command,
// and nothing on this side can tell whether it did. Retrying would run it
// a second time. The server here holds the reply, so the connection is
// certain to go while Start is waiting for it.
func TestALostStartReplyIsNotRetryable(t *testing.T) {
	t.Parallel()

	// Never run once released: the connection is gone by then, and a
	// command started for nobody would outlive the test.
	srv := startTestServer(t, withHeldCommandsNeverRun())
	t.Cleanup(func() { close(srv.release) })

	env := dialServer(t, srv)

	started := make(chan error, 1)

	go func() {
		proc, err := env.Start(t.Context(), invoke.New("sleep", "30"), invoke.IO{})
		if err == nil {
			_ = proc.Close()
		}

		started <- err
	}()

	require.Eventually(t, func() bool { return srv.commandHeld() }, 5*time.Second, 5*time.Millisecond,
		"the server never received the request to run the command")

	srv.sever()

	var err error

	select {
	case err = <-started:
	case <-time.After(5 * time.Second):
		t.Fatal("Start did not return after the connection was lost")
	}

	require.Error(t, err, "Start cannot succeed on a connection lost before the command was confirmed")

	var transportErr *invoke.TransportError

	assert.NotErrorAs(t, err, &transportErr, "the command may have started, so the failure must not be retryable")
	assert.ErrorContains(t, err, "may or may not", "the error must say the outcome is unknown")
	assert.ErrorIs(t, err, invoke.ErrConnectionLost, "and name itself as a lost connection")
}
