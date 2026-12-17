package invoke

import (
	"errors"
	"fmt"
	"strings"
)

// Command specifies a process to run: the executable, its arguments, its
// environment, and its working directory. It is a pure value — a Command
// carries no per-invocation state, so the same value can be started any
// number of times, sequentially or concurrently.
//
// Everything that belongs to a single invocation — streams and TTY
// allocation — lives in [IO] instead.
type Command struct {
	// Path is the executable to run: a bare name resolved by the target
	// (via its PATH or equivalent), or a path on the target.
	Path string

	// Args are passed to the executable exactly as given, with no shell
	// interpretation. Use [Shell] to run a shell script.
	Args []string

	// Env lists additional environment variables in "KEY=VALUE" form,
	// applied over the target's base environment.
	//
	// A PATH here is the one a bare Path is resolved against, as well as
	// the one the command runs with: a name it does not list is not
	// found, whatever the target's own PATH holds.
	Env []string

	// Dir is the working directory on the target. Empty means the
	// provider's default for the target.
	Dir string

	// Name is what the command is called when it fails: the [Executor]
	// puts it where an [ExitError] would otherwise name the executable.
	// Empty means Path. Set it where the executable says nothing about
	// the work, as sh does for a script run with [Shell]. It changes
	// nothing about how the command runs, and providers ignore it.
	//
	// A name travels wherever the error does, so keep out of it anything
	// the command line holds that should not be logged.
	Name string
}

// New returns a Command that runs path with args.
func New(path string, args ...string) Command {
	return Command{Path: path, Args: args}
}

// Shell returns a Command that runs script with the target's POSIX shell,
// equivalent to: sh -c script.
//
// The script is passed to the shell verbatim: it is code, and callers are
// responsible for quoting anything interpolated into it.
//
// A script that fails is reported under the shell's name, sh, which is
// the executable that ran. Set [Command.Name] to say what the script was
// for.
func Shell(script string) Command {
	return Command{Path: "sh", Args: []string{"-c", script}}
}

// LookupEnv returns the value name carries in Env, and whether Env names
// it at all. The last entry naming it wins, as it does in the environment
// the command receives: this is the PATH a bare Path is resolved against,
// and the value any variable has when the command starts. Providers use it
// to resolve a command the way its own environment would; callers may use
// it to inspect a Command they were handed.
func (c Command) LookupEnv(name string) (string, bool) {
	value, found := "", false

	for _, entry := range c.Env {
		if key, v, ok := strings.Cut(entry, "="); ok && key == name {
			value, found = v, true
		}
	}

	return value, found
}

// Validate returns an error if the Command cannot be started as specified.
// Providers call it before starting; callers may use it for early checks.
func (c Command) Validate() error {
	if strings.TrimSpace(c.Path) == "" {
		return errors.New("invoke: command path is empty")
	}

	for _, entry := range c.Env {
		if err := validateEnvEntry(entry); err != nil {
			return err
		}
	}

	return nil
}

// validateEnvEntry rejects an environment entry that cannot be delivered
// faithfully to every target.
//
// A name outside the portable set is refused rather than passed on. Some
// targets hand the environment to the kernel, which would accept it; one
// has to render it as shell text, where a name carrying punctuation stops
// being a name and becomes script. Accepting it where it is harmless and
// executing it where it is not is the worst of both, so the same names are
// refused everywhere.
//
// An entry with no separator is refused for a plainer reason: nothing
// consumes it. Every target discards it, so it can only ever be a mistake.
func validateEnvEntry(entry string) error {
	name, _, ok := strings.Cut(entry, "=")
	if !ok {
		return fmt.Errorf("invoke: environment entry %q is not KEY=VALUE", entry)
	}

	if name == "" {
		return fmt.Errorf("invoke: environment entry %q has an empty name", entry)
	}

	for i, r := range name {
		alpha := r == '_' || (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z')
		if alpha || (i > 0 && r >= '0' && r <= '9') {
			continue
		}

		return fmt.Errorf(
			"invoke: environment name %q may contain only letters, digits and underscore, "+
				"and may not start with a digit", name)
	}

	return nil
}
