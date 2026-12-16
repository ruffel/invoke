package fake

import (
	"context"
	"fmt"
	"io/fs"
	"path"
)

// Seeding puts a fixture straight into the target's filesystem, for a
// test to arrange what its code will find there. It is not part of
// [invoke.Environment]: a real target has no such door, so code under
// test cannot come to rely on it. Without it a fixture had to be written
// to the host and uploaded, or made by a command that Calls then records
// beside the calls the test is about.
//
// A path is resolved as Upload and Download resolve theirs: a relative
// one against /, and a symbolic link in a parent component is a
// directory to walk through. Missing parent directories are created with
// mode 0755, as mkdir -p creates them, and stay if the entry itself is
// then refused. The entry commits in one step under the store's lock, so
// seeding is safe beside running commands and transfers, which see it
// absent or whole. After Close every call fails wrapping
// [invoke.ErrClosed], as the other methods do.

// WriteFile writes data to the file at name, creating it and any missing
// parent directories, or replacing a file already there. The file gets
// mode's permission bits whether it is new or replaced, unlike
// os.WriteFile, which leaves a replaced file's mode alone: a fixture
// states the mode it wants. A symbolic link at name is followed, as
// os.WriteFile follows it, and one that leads nowhere is an error. A
// directory at name is an error. Errors are *fs.PathError where the
// filesystem refused.
func (e *Environment) WriteFile(name string, data []byte, mode fs.FileMode) error {
	return e.seed("write file", name, func(view vfsFS) error {
		target, err := view.inParent(name)
		if err != nil {
			return err
		}

		if node, _, ok := e.fs.meta(target); ok && node.link != "" {
			if target, err = view.Resolve(target); err != nil {
				return err
			}
		}

		return e.fs.writeFile(target, data, mode.Perm())
	})
}

// Symlink creates newname as a symbolic link to oldname, creating any
// missing parent directories. oldname is stored as written, relative or
// absolute, and need not exist, as os.Symlink allows. Anything already
// at newname is an error wrapping [fs.ErrExist], as with os.Symlink.
func (e *Environment) Symlink(oldname, newname string) error {
	return e.seed("symlink", newname, func(view vfsFS) error {
		return view.Symlink(oldname, newname)
	})
}

// seed runs one seeding step for the life of the Environment, after
// creating the missing parents of name: Close waits for it, and once
// Close has begun it is refused.
func (e *Environment) seed(op, name string, commit func(vfsFS) error) error {
	_, end, err := e.life.Enter(context.Background())
	if err != nil {
		return fmt.Errorf("fake: %s: %w", op, err)
	}

	defer end()

	view := vfsFS{e.fs}

	if err := view.MkdirAll(path.Dir(vfsClean("/", name))); err != nil {
		return fmt.Errorf("fake: %s: %w", op, err)
	}

	if err := commit(view); err != nil {
		return fmt.Errorf("fake: %s: %w", op, err)
	}

	return nil
}
