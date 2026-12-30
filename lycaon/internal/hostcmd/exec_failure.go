package hostcmd

import (
	"errors"

	"github.com/lycaon/lycaon/internal/exec"
)

// ExecFailureKind names why a run failed apart from its exit status.
type ExecFailureKind string

const (
	// ExecFailureRedirectCommit: redirected output did not land in its file.
	ExecFailureRedirectCommit ExecFailureKind = "redirect_commit"
	// ExecFailureStageLaunch: a sequenced stage's process never started.
	ExecFailureStageLaunch ExecFailureKind = "stage_launch"
	// ExecFailureStopIncomplete: a program of the stopped command may still run.
	ExecFailureStopIncomplete ExecFailureKind = "stop_incomplete"
	// ExecFailureRun: the run ended with an error of its own.
	ExecFailureRun ExecFailureKind = "run"
)

// ExecFailure is a run error that the exit status alone does not carry.
type ExecFailure struct {
	Kind   ExecFailureKind `json:"kind"`
	Detail string          `json:"detail"`
}

// ExecFailureOf classifies the error a finished run returned. The termination
// reason reports a timeout, so one is a failure here only with another beside it.
func ExecFailureOf(err error) *ExecFailure {
	var timeout *exec.TimeoutError
	if err == nil || errors.As(err, &timeout) && !errors.Is(err, exec.ErrStopIncomplete) && !errors.Is(err, exec.ErrRedirectCommit) {
		return nil
	}
	kind := ExecFailureRun
	switch {
	case errors.Is(err, exec.ErrRedirectCommit):
		kind = ExecFailureRedirectCommit
	case errors.Is(err, exec.ErrStageNotLaunched):
		kind = ExecFailureStageLaunch
	case errors.Is(err, exec.ErrStopIncomplete):
		kind = ExecFailureStopIncomplete
	}
	return &ExecFailure{Kind: kind, Detail: err.Error()}
}
