package workspace

import (
	"errors"
	"fmt"

	"github.com/lycaon/lycaon/internal/howl/shell"
)

// Each result is decided once, where the fact is read, and callers pass it on.
// ErrUnavailable and ErrStale answer a question about the caller's authority.
// They never stand for a failure to find that answer.
var (
	// ErrUnavailable reports that this caller has no such database. Hidden and
	// nonexistent databases are indistinguishable.
	ErrUnavailable = shell.Classify(shell.UnknownObject, errors.New("no such database for this caller"))
	// ErrStale reports that the caller's assignment or permission changed
	// after it was captured.
	ErrStale = shell.Classify(shell.Stale, errors.New("database assignment or permission changed"))
	// ErrBusy reports a database another operation holds for now.
	ErrBusy = shell.Classify(shell.Busy, errors.New("database in use"))
	// ErrMoving is the ErrBusy of a root whose folder is being moved.
	ErrMoving = fmt.Errorf("%w: root is being moved", ErrBusy)
	// ErrUnreadable reports that the host could not read what it needed. It
	// says nothing about the caller's authority or the saved data.
	ErrUnreadable = shell.Classify(shell.Unreadable, errors.New("database could not be read"))
	// ErrFolderUnread is the ErrUnreadable of one folder. Whether the caller
	// may still use its database is not known now, and may be on the next try.
	ErrFolderUnread = fmt.Errorf("%w: folder could not be checked", ErrUnreadable)
)

// Unreadable reports a failed read as ErrUnreadable and keeps its cause. An
// error that already has a meaning, a cancellation included, is unchanged. A
// store held by another operation is busy, not unreadable.
func Unreadable(cause error) error {
	if cause == nil || shell.Decided(cause) {
		return cause
	}
	if shell.Kind(cause) == shell.Busy {
		return fmt.Errorf("%w: %w", ErrBusy, cause)
	}
	return fmt.Errorf("%w: %w", ErrUnreadable, cause)
}

// unreadable describes a storage state that prevents a read.
func unreadable(cause string) error { return Unreadable(errors.New(cause)) }

// corrupt reports saved data that contradicts its own records.
func corrupt(cause string) error { return shell.Classify(shell.Recovery, errors.New(cause)) }
