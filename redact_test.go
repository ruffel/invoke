package invoke_test

import (
	"bytes"
	"strings"
	"testing"

	"github.com/ruffel/invoke"
	"github.com/ruffel/invoke/local"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const redactSecret = "correct-horse-battery-staple"

func TestRedactHidesSecretsInCapturedOutput(t *testing.T) {
	t.Parallel()

	env := &scriptEnv{outcome: []scriptOutcome{
		{onStdout: "key is " + redactSecret + "\n"},
		{onStdout: "key is " + redactSecret + "\n"},
	}}
	exec := invoke.NewExecutor(env, invoke.WithRedact(redactSecret))

	out, err := exec.Output(t.Context(), invoke.New("show"))
	require.NoError(t, err)
	assert.Equal(t, "key is [redacted]\n", string(out))

	text, err := exec.Text(t.Context(), invoke.New("show"))
	require.NoError(t, err)
	assert.Equal(t, "key is [redacted]", text)
}

func TestRedactHidesSecretsInTheCallersWriters(t *testing.T) {
	t.Parallel()

	env := &scriptEnv{outcome: []scriptOutcome{{
		onStdout: "out " + redactSecret,
		onStderr: "err " + redactSecret,
	}}}

	var stdout, stderr bytes.Buffer

	_, err := invoke.Run(t.Context(), env, invoke.New("show"),
		invoke.IO{Stdout: &stdout, Stderr: &stderr}, invoke.WithRedact(redactSecret))
	require.NoError(t, err)

	assert.Equal(t, "out [redacted]", stdout.String())
	assert.Equal(t, "err [redacted]", stderr.String())
}

func TestRedactHidesSecretsInTheStderrTail(t *testing.T) {
	t.Parallel()

	failed := &invoke.ExitError{Code: 1}
	env := &scriptEnv{outcome: []scriptOutcome{{err: failed, onStderr: "bad key: " + redactSecret + "\n"}}}

	_, err := invoke.Run(t.Context(), env, invoke.New("load-key"), invoke.IO{}, invoke.WithRedact(redactSecret))

	var exitErr *invoke.ExitError

	require.ErrorAs(t, err, &exitErr)
	assert.Equal(t, "bad key: [redacted]\n", string(exitErr.Stderr))
}

func TestRedactComesBeforeTheStderrTailIsCut(t *testing.T) {
	t.Parallel()

	// The tail keeps the last 8 KiB. Enough follows the secret to put
	// the cut just short of its end, where a tail cut first and redacted
	// afterwards would still hold the secret's last few bytes.
	const (
		tailSize = 8 * 1024
		survive  = 5
	)

	stderr := redactSecret + strings.Repeat(".", tailSize-survive)

	for name, call := range map[string]func(*invoke.Executor) error{
		"run": func(exec *invoke.Executor) error {
			_, err := exec.Run(t.Context(), invoke.New("load-key"), invoke.IO{})

			return err
		},
		"lines": func(exec *invoke.Executor) error {
			_, err := exec.Lines(t.Context(), invoke.New("load-key"), func(string) {})

			return err
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			env := &scriptEnv{outcome: []scriptOutcome{{err: &invoke.ExitError{Code: 1}, onStderr: stderr}}}

			err := call(invoke.NewExecutor(env, invoke.WithRedact(redactSecret)))

			var exitErr *invoke.ExitError

			require.ErrorAs(t, err, &exitErr)
			require.Len(t, exitErr.Stderr, tailSize, "the tail is still the last 8 KiB")

			leaked := bytes.Contains(exitErr.Stderr, []byte(redactSecret[len(redactSecret)-survive:]))
			assert.False(t, leaked, "no part of the secret may survive the cut")
		})
	}
}

func TestRedactHidesASecretThatSpansLines(t *testing.T) {
	t.Parallel()

	const key = "-----BEGIN-----\nMIIB\n-----END-----"

	env := &scriptEnv{outcome: []scriptOutcome{{onStdout: "key:\n" + key + "\nloaded\n"}}}

	var lines []string

	_, err := invoke.NewExecutor(env).Lines(t.Context(), invoke.New("show"),
		func(line string) { lines = append(lines, line) }, invoke.WithRedact(key))
	require.NoError(t, err)

	assert.Equal(t, []string{"key:", "[redacted]", "loaded"}, lines)
}

func TestRedactDeliversWhatItHeldWhenTheCommandEnds(t *testing.T) {
	t.Parallel()

	// The output ends on the first half of the secret, which is held in
	// case the rest follows. It does not, so it is output like any other.
	half := redactSecret[:len(redactSecret)/2]

	env := &scriptEnv{outcome: []scriptOutcome{{onStdout: "prefix " + half}, {onStdout: "prefix " + half}}}
	exec := invoke.NewExecutor(env, invoke.WithRedact(redactSecret))

	text, err := exec.Text(t.Context(), invoke.New("show"))
	require.NoError(t, err)
	assert.Equal(t, "prefix "+half, text)

	var lines []string

	_, err = exec.Lines(t.Context(), invoke.New("show"), func(line string) { lines = append(lines, line) })
	require.NoError(t, err)
	assert.Equal(t, []string{"prefix " + half}, lines)
}

func TestRedactPerCallAddsToTheExecutors(t *testing.T) {
	t.Parallel()

	env := &scriptEnv{outcome: []scriptOutcome{{onStdout: "alpha beta gamma"}, {onStdout: "alpha beta gamma"}}}
	exec := invoke.NewExecutor(env, invoke.WithRedact("alpha"))

	text, err := exec.Text(t.Context(), invoke.New("show"), invoke.WithRedact("gamma"))
	require.NoError(t, err)
	assert.Equal(t, "[redacted] beta [redacted]", text, "a call's secrets are hidden as well as the executor's")

	text, err = exec.Text(t.Context(), invoke.New("show"))
	require.NoError(t, err)
	assert.Equal(t, "[redacted] beta gamma", text, "and stay with that call")
}

func TestRedactIsPerAttempt(t *testing.T) {
	t.Parallel()

	// The first attempt ends holding the start of the secret. What it
	// held must not run into the second attempt's output.
	half := redactSecret[:len(redactSecret)/2]

	env := &scriptEnv{outcome: []scriptOutcome{
		{onStdout: half, startErr: transportErr()},
		{onStdout: redactSecret[len(half):] + " ok"},
	}}

	text, err := invoke.Text(t.Context(), env, invoke.New("show"),
		invoke.WithRetry(2, nil), invoke.WithRedact(redactSecret))
	require.NoError(t, err)
	assert.Equal(t, redactSecret[len(half):]+" ok", text)
}

func TestRedactKeepsOneWriterSafeForBothStreams(t *testing.T) {
	t.Parallel()

	// A buffer given as both streams is written from one place by a
	// provider that can see it is one writer. Redaction puts a wrapper
	// on each stream, so it has to keep the buffer safe itself: under
	// the race detector, two unguarded writers fail this test.
	env, err := local.New()
	require.NoError(t, err)

	t.Cleanup(func() { _ = env.Close() })

	script := `i=0; while [ $i -lt 200 ]; do echo out-` + redactSecret + `; echo err-` + redactSecret + ` >&2; i=$((i+1)); done`

	for name, opts := range map[string][]invoke.Option{
		"alone":      {invoke.WithRedact(redactSecret)},
		"with retry": {invoke.WithRedact(redactSecret), invoke.WithRetry(2, nil)},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			var both bytes.Buffer

			_, err := invoke.Run(t.Context(), env, invoke.Shell(script), invoke.IO{Stdout: &both, Stderr: &both}, opts...)
			require.NoError(t, err)

			assert.Equal(t, 200, strings.Count(both.String(), "out-[redacted]\n"), "every line of standard output arrives whole")
			assert.Equal(t, 200, strings.Count(both.String(), "err-[redacted]\n"), "and every line of standard error")
			assert.NotContains(t, both.String(), redactSecret)
		})
	}
}
