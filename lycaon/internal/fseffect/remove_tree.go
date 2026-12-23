package fseffect

import (
	"errors"
	"os"
)

// TreeRemoval deletes a tree through held directories without following links.
type TreeRemoval struct {
	// ContinuePastFailures removes every entry it can and reports the rest,
	// for storage that a later pass finishes.
	ContinuePastFailures bool
}

// RemoveTreeGuarded deletes a tree that is still expected and stops at the
// first failure.
func RemoveTreeGuarded(loc Location, expected string) error {
	return TreeRemoval{}.Remove(loc, expected)
}

// keep collects err when removal continues past it and returns it otherwise.
// An entry that is already gone needs no later pass.
func (r TreeRemoval) keep(kept *error, err error) error {
	if err == nil || !r.ContinuePastFailures {
		return err
	}
	if !errors.Is(err, os.ErrNotExist) {
		*kept = errors.Join(*kept, err)
	}
	return nil
}
