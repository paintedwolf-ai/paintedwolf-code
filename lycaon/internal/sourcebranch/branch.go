// Package sourcebranch identifies independent lines of source history.
package sourcebranch

import (
	"fmt"
	"strings"

	"github.com/lycaon/lycaon/pkg/api"
)

// ID names one line of source history within a project. Stored IDs follow one
// host-written grammar, read only by Parse: empty is the trunk, a worktree ID
// carries the worktree prefix, and a worker branch is the worker's job ID.
type ID string

// Trunk is the project's primary physical workspace.
const Trunk ID = ""

const worktreePrefix = "worktree:"

// Form is which line of history an ID names.
type Form int

const (
	// FormTrunk is the project's primary workspace.
	FormTrunk Form = iota + 1
	// FormWorktree is a durable registered worktree.
	FormWorktree
	// FormWorker is a write worker's overlay.
	FormWorker
)

// Parse reads the ID's form and the identity it carries: the worktree ID or
// the worker job ID. A worktree prefix with no ID is malformed.
func (id ID) Parse() (Form, string, error) {
	if id == Trunk {
		return FormTrunk, "", nil
	}
	if value, ok := strings.CutPrefix(string(id), worktreePrefix); ok {
		if value == "" {
			return 0, "", fmt.Errorf("source branch %q names no worktree", id)
		}
		return FormWorktree, value, nil
	}
	return FormWorker, string(id), nil
}

// ForWorktree names a durable registered worktree.
func ForWorktree(worktreeID string) ID { return ID(worktreePrefix + worktreeID) }

// ForWorker returns the branch a write worker's overlay records against.
func ForWorker(jobID string) (ID, error) {
	id := strings.TrimSpace(jobID)
	if id == "" || strings.HasPrefix(id, worktreePrefix) {
		return Trunk, fmt.Errorf("worker branch requires a job id")
	}
	return ID(id), nil
}

// String returns the stored column value.
func (id ID) String() string { return string(id) }

// IsWorker reports whether the branch belongs to a write worker's overlay.
func (id ID) IsWorker() bool {
	form, _, err := id.Parse()
	return err == nil && form == FormWorker
}

// Kind is the wire vocabulary describing the kind of tree this branch names.
func (id ID) Kind() api.SourceWorkspaceKind {
	if id.IsWorker() {
		return api.SourceWorkspaceKindWorker
	}
	return api.SourceWorkspaceKindProject
}

// FromKindAndJob resolves the branch a record with this wire kind belongs to.
// A worker kind without a job id is refused: filing it on the trunk would
// record overlay bytes as project history.
func FromKindAndJob(kind api.SourceWorkspaceKind, jobID string) (ID, error) {
	if kind == api.SourceWorkspaceKindWorker {
		return ForWorker(jobID)
	}
	if kind != api.SourceWorkspaceKindProject && strings.TrimSpace(string(kind)) != "" {
		return Trunk, fmt.Errorf("unknown source workspace kind %q", kind)
	}
	return Trunk, nil
}

// WorktreeID returns the durable binding identity for a worktree branch.
func (id ID) WorktreeID() (string, bool) {
	form, value, err := id.Parse()
	return value, err == nil && form == FormWorktree
}
