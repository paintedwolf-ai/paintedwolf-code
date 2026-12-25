package privategit

import (
	"errors"
	"io/fs"
)

// KeepCause says why a repository's objects did not reach the store. It is empty when nothing says.
type KeepCause string

const (
	CauseCheckTimedOut        KeepCause = "check_timed_out"
	CauseCheckNotConfined     KeepCause = "check_not_confined"
	CauseCheckFailed          KeepCause = "check_failed"
	CauseStoreFailed          KeepCause = "store_failed"
	CauseRepositoryUnreadable KeepCause = "repository_unreadable"
)

// KeepError is a command whose Git ran, while the host could not take over what it wrote.
type KeepError struct {
	// Worktree is the folder of the repository concerned.
	Worktree string
	// Head is the commit that repository is at, empty when it has none that can be read.
	Head string
	// Files is set when files the command wrote were not taken over.
	Files error
	// Objects is set when objects the command wrote may be missing from the store, for Cause.
	Objects error
	Cause   KeepCause
}

func (e *KeepError) Error() string {
	return "keep what the worker's Git wrote: " + errors.Join(e.Files, e.Objects).Error()
}

func (e *KeepError) Unwrap() []error {
	var errs []error
	for _, err := range []error{e.Files, e.Objects} {
		if err != nil {
			errs = append(errs, err)
		}
	}
	return errs
}

type causedError struct {
	cause KeepCause
	err   error
}

func (e *causedError) Error() string { return e.err.Error() }
func (e *causedError) Unwrap() error { return e.err }

// because names err's cause, unless whatever returned it named one already.
func because(cause KeepCause, err error) error {
	if err == nil {
		return nil
	}
	if named, tooMany := (*causedError)(nil), (*TooManyEntriesError)(nil); errors.As(err, &named) || errors.As(err, &tooMany) {
		return err
	}
	return &causedError{cause: cause, err: err}
}

func causeOf(err error) KeepCause {
	if caused := (*causedError)(nil); errors.As(err, &caused) {
		return caused.cause
	}
	return ""
}

// copyFailed names the side a copy into the store failed on, when the system names the file.
func copyFailed(err error, written string) error {
	named := (*fs.PathError)(nil)
	switch {
	case !errors.As(err, &named):
		return err
	case named.Path == written:
		return because(CauseStoreFailed, err)
	default:
		return because(CauseRepositoryUnreadable, err)
	}
}
