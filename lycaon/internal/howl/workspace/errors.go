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
	// ErrNoReceipt answers a receipt check: the operation committed nothing.
	ErrNoReceipt = shell.Classify(shell.Missing, errors.New("operation has no committed receipt"))
	// ErrBusy reports a database another operation holds for now.
	ErrBusy = shell.Classify(shell.Busy, errors.New("database in use"))
	// ErrReviewsFull reports that a database has no room for another edit
	// proposal until a person decides one.
	ErrReviewsFull = shell.Classify(shell.ReviewsFull, errors.New("too many undecided edit proposals"))
	// ErrMoving is the ErrBusy of a root whose folder is being moved.
	ErrMoving = fmt.Errorf("%w: root is being moved", ErrBusy)
	// ErrUnreadable reports that the host could not read what it needed. It
	// says nothing about the caller's authority or the saved data.
	ErrUnreadable = shell.Classify(shell.Unreadable, errors.New("database could not be read"))
	// ErrSourceChanged is the ErrStale of a source file that was read and no
	// longer holds what a proposal was made from.
	ErrSourceChanged = fmt.Errorf("%w: source file changed", ErrStale)
)

// SourceReason is why a proposal cannot change its source files as they are.
type SourceReason string

const (
	SourceOutOfScope  SourceReason = "destination_scope"
	SourceReadOnly    SourceReason = "destination_read_only"
	SourceTooLarge    SourceReason = "destination_too_large"
	SourceUnavailable SourceReason = "destination_unavailable"
	SourceIncomplete  SourceReason = "incomplete_source"
)

// refuses reports a reason that says nothing about what the source holds.
func (r SourceReason) refuses() bool {
	switch r {
	case SourceOutOfScope, SourceReadOnly, SourceTooLarge, SourceUnavailable, SourceIncomplete:
		return true
	}
	return false
}

// SourceError reports files a proposal cannot change now. They were not shown
// to differ from the proposal, so it stays open.
type SourceError struct{ Reason SourceReason }

func (e *SourceError) Error() string { return string(e.Reason) }
func (e *SourceError) Unwrap() error { return errSourceRefused }

var errSourceRefused = shell.Classify(shell.Admission, errors.New("source files cannot be changed"))

// Unconfirmed reports a failure after a change may have been saved. Whatever
// failed, the caller must not learn that nothing was saved, so only the text
// of the cause is kept.
func Unconfirmed(cause error) error {
	if cause == nil {
		return nil
	}
	return shell.Classify(shell.Uncertain, errors.New("after the commit: "+cause.Error()))
}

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

// damaged reports saved data that contradicts its own records.
func damaged(cause string) error { return shell.Classify(shell.Recovery, errors.New(cause)) }
