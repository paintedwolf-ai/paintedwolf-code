package workercompletion

import (
	"context"
	"errors"
	"log/slog"
	"slices"
	"strings"

	"github.com/lycaon/lycaon/internal/git"
	"github.com/lycaon/lycaon/internal/gitexec"
	"github.com/lycaon/lycaon/internal/orchestration"
	"github.com/lycaon/lycaon/pkg/api"
)

var (
	// ErrNoSettledObservation marks a finished round with no usable inspection.
	// Its folder may already have been assigned to a different round.
	ErrNoSettledObservation = errors.New("settled workspace observation unavailable")
	// ErrWorkspaceBaseRevisionMissing reports that no recorded base revision is
	// available to rule out commits in a clean Git checkout.
	ErrWorkspaceBaseRevisionMissing = errors.New("workspace base revision missing")
	// ErrWorkspaceCheckerUnavailable reports that the Git probe is unconfigured.
	ErrWorkspaceCheckerUnavailable = errors.New("git workspace checker unavailable")
)

// ChangesUnread reports whether report is of a round whose changes could not all be
// read. Such a report is dirty and has no summary. Any paths it names did change,
// but others may have too.
func ChangesUnread(report *api.WorkerChangeReport) bool {
	return report != nil && report.WorkspaceDirty && report.Changed == nil
}

// WorkspaceChangeObservation is the host inspection of a worker-owned baseline.
// Reported file names and primary-workspace dirt are not baseline observations.
type WorkspaceChangeObservation struct {
	Paths []string
	Err   error
}

// WorkspaceChangeChecker reads what a worker changed.
type WorkspaceChangeChecker interface {
	// HasChanges reports whether the worker's checkout differs from baseRevision
	// through uncommitted changes or commits since baseRevision.
	HasChanges(ctx context.Context, projectDir, baseRevision string) (bool, error)
	// ScratchChanged reports whether a change in the worker's scratch is recorded.
	ScratchChanged(ctx context.Context, childSessionID string) (bool, error)
}

// GitWorkspaceChangeChecker compares a Git checkout against the leg's recorded
// base revision (uncommitted changes or commits since the base).
type GitWorkspaceChangeChecker struct {
	Git git.GitManager
	// Scratch reads the recorded changes of a session's scratch.
	Scratch func(ctx context.Context, sessionID string) (bool, error)
}

func (c *GitWorkspaceChangeChecker) ScratchChanged(ctx context.Context, childSessionID string) (bool, error) {
	if c == nil || c.Scratch == nil {
		return false, ErrWorkspaceCheckerUnavailable
	}
	return c.Scratch(ctx, childSessionID)
}

func (c *GitWorkspaceChangeChecker) HasChanges(ctx context.Context, projectDir, baseRevision string) (bool, error) {
	projectDir = strings.TrimSpace(projectDir)
	if c == nil || c.Git == nil || projectDir == "" {
		return false, ErrWorkspaceCheckerUnavailable
	}
	// A delivery is checked inside the worker's tool-call agent context; mark
	// this host-side workspace probe with a named host purpose so gitexec allows
	// the read-only Status and Compare checks.
	ctx = gitexec.WithHostPurpose(ctx, "worker_artifact_probe")
	st, err := c.Git.Status(ctx, projectDir)
	if err != nil {
		return false, err
	}
	if st != nil && st.Dirty {
		return true, nil
	}
	baseRevision = strings.TrimSpace(baseRevision)
	if baseRevision == "" {
		return false, ErrWorkspaceBaseRevisionMissing
	}
	cmp, err := c.Git.Compare(ctx, projectDir, baseRevision, "HEAD")
	if err != nil {
		return false, err
	}
	return cmp.HeadOID != cmp.BaseOID, nil
}

// artifactProof is the implementer artifact verdict. "Ran and found nothing"
// and "could not run" are different facts.
type artifactProof int

const (
	// artifactAbsent means the probe ran and found no artifact.
	artifactAbsent artifactProof = iota
	// artifactPresent means a mutation ledger or workspace change proves one.
	artifactPresent
	// artifactInScratch means the worker's only changes lie in its scratch.
	artifactInScratch
	// artifactUndetermined means the workspace probe could not answer.
	artifactUndetermined
)

// implementerArtifact decides what the worker changed: files of the project, or
// else files in its own scratch. Landing takes only the former.
func implementerArtifact(ctx context.Context, childSessionID, projectDir, baseRevision string, msgs []api.Message, wc WorkspaceChangeChecker, changes *WorkspaceChangeObservation) artifactProof {
	proof := childHadImplementerArtifact(ctx, projectDir, baseRevision, msgs, wc, changes)
	if proof == artifactPresent || wc == nil {
		return proof
	}
	changed, err := wc.ScratchChanged(ctx, childSessionID)
	switch {
	case err != nil:
		slog.WarnContext(ctx, "worker scratch changes unread; artifact undetermined",
			"component", "worker_completion", "session_id", childSessionID, "error", err)
		return artifactUndetermined
	case changed:
		return artifactInScratch
	}
	return proof
}

// childHadImplementerArtifact checks for mutation ledger records or workspace modifications.
func childHadImplementerArtifact(ctx context.Context, projectDir, baseRevision string, msgs []api.Message, wc WorkspaceChangeChecker, changes *WorkspaceChangeObservation) artifactProof {
	if childChangedFiles(msgs) {
		return artifactPresent
	}
	if changes != nil {
		if len(changes.Paths) > 0 {
			return artifactPresent
		}
		return artifactAbsent
	}
	unknown := slices.ContainsFunc(msgs, func(msg api.Message) bool { return msg.ToolResult.MayHaveChangedFiles() })
	if wc == nil || strings.TrimSpace(projectDir) == "" {
		if unknown {
			return artifactUndetermined
		}
		return artifactAbsent
	}
	if !unknown && !childHadAnySuccessfulTool(msgs) {
		return artifactAbsent
	}
	changed, err := wc.HasChanges(ctx, projectDir, baseRevision)
	if err != nil {
		slog.WarnContext(ctx, "worker artifact workspace probe failed; artifact undetermined",
			"component", "worker_completion", "project_dir", projectDir, "error", err)
		return artifactUndetermined
	}
	if changed {
		return artifactPresent
	}
	return artifactAbsent
}

// childChangedFiles reports whether any of the worker's calls changed a file,
// also one that a later stage of the call failed after.
func childChangedFiles(msgs []api.Message) bool {
	return slices.ContainsFunc(msgs, func(msg api.Message) bool {
		return msg.ToolResult.ChangedFiles()
	})
}

// childHadAnySuccessfulTool returns true when the worker executed at least one
// tool call that did not return a failure result.
func childHadAnySuccessfulTool(msgs []api.Message) bool {
	hasPending := false
	for _, msg := range msgs {
		switch msg.Role {
		case api.MessageRoleAssistant:
			hasPending = false
			for _, tc := range msg.ToolCalls {
				if strings.TrimSpace(tc.ID) == "" {
					continue
				}
				hasPending = true
			}
		case api.MessageRoleTool:
			if !hasPending {
				continue
			}
			if !toolMessageFailed(msg) {
				return true
			}
			hasPending = false
		case api.MessageRoleUser, api.MessageRoleSystem:
		}
	}
	return false
}

func isImplementerAgent(agent string) bool {
	return strings.TrimSpace(agent) == orchestration.ProfileImplementer
}
