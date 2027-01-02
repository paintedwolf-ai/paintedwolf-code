package confine

import (
	"errors"
	"fmt"
	"io/fs"
	"syscall"
)

const (
	// HelperFailureExit is the helper's exit status for every failure except an
	// unresolvable argv0 and a boundary the host cannot provide.
	HelperFailureExit = 126
	// HelperUnavailableExit is the helper's exit status when the kernel lacks a
	// capability the boundary needs; stderr carries the typed reason.
	HelperUnavailableExit = 125
	execDeniedText        = "exec denied"
)

// ExecDeniedError is a resolved argv0 that syscall.Exec refused with EACCES or EPERM.
type ExecDeniedError struct {
	Path  string
	cause error
}

func (e *ExecDeniedError) Unwrap() error { return e.cause }

func (e *ExecDeniedError) Error() string {
	if e == nil {
		return execDeniedText
	}
	return fmt.Sprintf("%s: %q", execDeniedText, e.Path)
}

// ExecFailedError is a program that the system did not start for a reason other
// than a missing permission.
type ExecFailedError struct {
	Path  string
	cause error
}

func (e *ExecFailedError) Unwrap() error { return e.cause }

func (e *ExecFailedError) Error() string { return fmt.Sprintf("exec %q: %v", e.Path, e.cause) }

// StartRefusal is the path of a program that the system did not start, and the
// system's reason. It reports false for an error of another kind.
func StartRefusal(err error) (path string, reason syscall.Errno, ok bool) {
	var denied *ExecDeniedError
	if errors.As(err, &denied) {
		if !errors.As(denied.cause, &reason) {
			reason = syscall.EACCES
		}
		return denied.Path, reason, true
	}
	var failed *ExecFailedError
	if errors.As(err, &failed) && errors.As(failed.cause, &reason) {
		return failed.Path, reason, true
	}
	return "", 0, false
}

// ClassifyExecError maps EACCES/EPERM from syscall.Exec to ExecDeniedError;
// syscall.Errno matches fs.ErrPermission for exactly those two.
func ClassifyExecError(path string, err error) error {
	if err == nil {
		return nil
	}
	if errors.Is(err, fs.ErrPermission) {
		return &ExecDeniedError{Path: path, cause: err}
	}
	return &ExecFailedError{Path: path, cause: err}
}

// Helper diagnostics are for display only. The ready pipe reports launch errors.
const (
	// HelperStderrPrefix heads every line the helper writes before exiting.
	HelperStderrPrefix = "confine: "
	// commandNotFoundText is the message body for an unresolvable argv0.
	commandNotFoundText = "command not found"
	// CommandNotFoundExit is the helper's exit status for it (Unix convention).
	CommandNotFoundExit = 127
)

// execFailureReported says that the host has the system's reason for not starting
// the program. The helper then writes nothing on the program's stderr.
var execFailureReported bool

// HelperFailureLine renders a diagnostic before the helper exits.
func HelperFailureLine(err error) string {
	return HelperStderrPrefix + err.Error() + "\n"
}

// CommandNotFoundError is returned when the confine helper cannot resolve argv0 on PATH
// before applying the sandbox.
type CommandNotFoundError struct {
	Name string
}

func (e *CommandNotFoundError) Error() string {
	if e == nil {
		return commandNotFoundText
	}
	return fmt.Sprintf("%s: %q", commandNotFoundText, e.Name)
}

// IsCommandNotFound reports whether err is or wraps a CommandNotFoundError.
func IsCommandNotFound(err error) bool {
	var nf *CommandNotFoundError
	return errors.As(err, &nf)
}
