// Package residue carries what a failed transfer could not put right at
// its destination: a temporary file it could not remove, a directory
// whose mode it could not restore.
//
// Nothing else will ever clean these up, so the error has to say so
// whatever else it says. A transfer that is stopped fails with an error
// made by whoever stopped it, in place of the transfer's own, and [Carry]
// is how what was left behind gets across.
package residue

import (
	"errors"
	"fmt"
	"strings"
)

// Error is a failure that left something behind. It wraps both parts.
type Error struct {
	// Err is why the transfer failed, or nil if what was left behind is
	// the whole of it.
	Err error

	// Left says what was left behind, and where.
	Left error
}

func (e *Error) Error() string {
	if e.Err == nil {
		return e.Left.Error()
	}

	return fmt.Sprintf("%v (%v)", e.Err, e.Left)
}

// Unwrap returns both parts, so the error matches either.
func (e *Error) Unwrap() []error {
	if e.Err == nil {
		return []error{e.Left}
	}

	return []error{e.Err, e.Left}
}

// Carry returns stopped, the error reported in place of err, with
// whatever err says was left behind.
//
// Only the words are carried. err failed because it was stopped, and what
// it wraps, a lost connection say, would have the outcome match errors
// that a caller acts on, by retrying what they had canceled.
func Carry(stopped, err error) error {
	left := collect(err)
	if len(left) == 0 {
		return stopped
	}

	return &Error{Err: stopped, Left: errors.New(strings.Join(left, "; "))}
}

// collect gathers what every Error in err's tree says was left behind.
func collect(err error) []string {
	var e *Error
	if !errors.As(err, &e) {
		return nil
	}

	return append(collect(e.Err), e.Left.Error())
}
