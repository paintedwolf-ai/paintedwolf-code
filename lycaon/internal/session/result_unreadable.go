package session

import (
	"errors"
	"fmt"
	"sync"

	"github.com/lycaon/lycaon/internal/layeredfs/checkpoint"
	"github.com/lycaon/lycaon/pkg/api"
)

// ResultUnreadableError reports that the saved copy of a finished round's changes is missing or
// damaged. Asking again does not help; the worker's folder may still hold its files.
type ResultUnreadableError struct {
	WorkspaceRoot string
	Err           error
}

func (e *ResultUnreadableError) Error() string {
	return fmt.Sprintf("saved result of the worker in %s cannot be read: %v", e.WorkspaceRoot, e.Err)
}

func (e *ResultUnreadableError) Unwrap() error { return e.Err }

// unreadableResults holds the jobs whose own result could not be read when it was last opened.
var unreadableResults sync.Map

// ResultUnreadable reports whether a job's result could not be read when it was last opened.
func ResultUnreadable(jobID string) bool {
	_, unreadable := unreadableResults.Load(jobID)
	return unreadable
}

// ObserveResult records what opening a job's own result showed and names the damage.
func ObserveResult(task *api.WorkerTask, err error) error {
	return observeResult(task, err)
}

// observeResult records what opening a job's own result showed and names the damage.
func observeResult(task *api.WorkerTask, err error) error {
	for _, damage := range []error{checkpoint.ErrCheckpointNotFound, checkpoint.ErrInvalidManifest, checkpoint.ErrMissingBaseBlob, checkpoint.ErrCorruptBlob} {
		if errors.Is(err, damage) {
			unreadableResults.Store(task.ID, struct{}{})
			return &ResultUnreadableError{WorkspaceRoot: task.WorkspaceRoot, Err: err}
		}
	}
	if err == nil {
		unreadableResults.Delete(task.ID)
	}
	return err
}
