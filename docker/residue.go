package docker

import (
	"errors"
	"fmt"
	"strings"
)

// residueError is a failure that left something behind at its
// destination, a directory whose mode it could not restore say. It wraps
// both parts.
//
// The core module's internal/residue is the same thing, for the providers
// that are part of it. This module names a released core version, so it
// cannot use a package that version does not have.
type residueError struct {
	// err is why the transfer failed, or nil if what was left behind is
	// the whole of it.
	err error

	// left says what was left behind, and where.
	left error
}

func (e *residueError) Error() string {
	if e.err == nil {
		return e.left.Error()
	}

	return fmt.Sprintf("%v (%v)", e.err, e.left)
}

// Unwrap returns both parts, so the error matches either.
func (e *residueError) Unwrap() []error {
	if e.err == nil {
		return []error{e.left}
	}

	return []error{e.err, e.left}
}

// carryResidue returns stopped, the error reported in place of err, with
// whatever err says was left behind.
//
// Only the words are carried. err failed because it was stopped, and what
// it wraps, a lost connection say, would have the outcome match errors
// that a caller acts on, by retrying what they had canceled.
func carryResidue(stopped, err error) error {
	left := collectResidue(err)
	if len(left) == 0 {
		return stopped
	}

	return &residueError{err: stopped, left: errors.New(strings.Join(left, "; "))}
}

// collectResidue gathers what every residueError in the tree of err says was
// left behind.
func collectResidue(err error) []string {
	var e *residueError
	if !errors.As(err, &e) {
		return nil
	}

	return append(collectResidue(e.err), e.left.Error())
}
