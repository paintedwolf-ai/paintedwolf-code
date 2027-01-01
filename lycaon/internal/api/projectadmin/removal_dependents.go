package projectadmin

import (
	"context"
	"errors"
	"log/slog"
	"strings"

	"github.com/lycaon/lycaon/internal/project"
	"github.com/lycaon/lycaon/internal/projectremoval"
	"github.com/lycaon/lycaon/internal/session/projectcontrol"
	wire "github.com/lycaon/lycaon/pkg/api"
)

// remove runs one accepted removal.
func (s *Removal) remove(ctx context.Context, removal projectremoval.Removal) error {
	var err error
	if removal.RootID != "" {
		err = s.removeRoot(ctx, removal)
	} else {
		err = s.deleteProject(ctx, removal)
	}
	return refusal(err)
}

// refusal names a project that is busy for the person who asked.
func refusal(err error) error {
	switch {
	case errors.Is(err, project.ErrMutationInProgress):
		return &projectremoval.Failure{Code: wire.ApiErrorCodeProjectMutationInProgress, Message: "This project is already changing. Try again when that has finished."}
	case errors.Is(err, project.ErrProjectBusy), errors.Is(err, project.ErrRootBusy):
		return &projectremoval.Failure{Code: wire.ApiErrorCodeProjectBusy, Message: "The project has work in progress. Try again when it has finished."}
	}
	return err
}

// hold keeps new turns of the project away for a removal. It returns a wait for
// the end of the turns that were already admitted, and the release.
func (s *Removal) hold(ctx context.Context, id string) (func(context.Context) error, func(), error) {
	drain, err := s.MutationGate.BeginDrainingMutation(id)
	if err != nil {
		return nil, nil, refusal(err)
	}
	release := func() { s.MutationGate.EndMutation(id) }
	if s.sourceWatch.SourceInventory == nil {
		return drain, release, nil
	}
	resume, err := s.sourceWatch.SourceInventory.SuspendInventory(ctx, id)
	finish := func() {
		resume()
		release()
		// A surviving project resumes with its current folders.
		s.sourceWatch.ScheduleSourceInventory(context.WithoutCancel(ctx), id)
	}
	if err != nil {
		finish()
		return nil, nil, refusal(err)
	}
	return drain, finish, nil
}

// dependents lists the work that uses the folder, or any of the project. Such
// work refuses the removal, unless it is forced and the person confirmed exactly
// this work.
func (s *Removal) dependents(ctx context.Context, removal projectremoval.Removal) (projectcontrol.RootDependents, error) {
	found, err := s.currentDependents(ctx, removal)
	if err != nil || !found.HasAny() {
		return found, err
	}
	digest, err := found.Digest()
	if err != nil {
		return found, err
	}
	if !removal.Force || removal.DependentsDigest != digest {
		err = stillInUse(removal, projectcontrol.StillInUseError{Dependents: found})
	}
	return found, err
}

func (s *Removal) currentDependents(ctx context.Context, removal projectremoval.Removal) (projectcontrol.RootDependents, error) {
	return s.Sessions.ProjectControl.CurrentDependents(ctx, removal.ProjectID, removal.RootID, s.openDocuments(removal))
}

func (s *Removal) openDocuments(removal projectremoval.Removal) func(context.Context) ([]projectcontrol.RootDependentDocument, error) {
	return func(ctx context.Context) ([]projectcontrol.RootDependentDocument, error) {
		return s.Roots.openEditorDocuments(ctx, removal.ProjectID, removal.RootID)
	}
}

// recheck finds what appeared while the project came to rest. Only documents
// that the person confirmed may be left.
func (s *Removal) recheck(ctx context.Context, removal projectremoval.Removal, confirmed projectcontrol.RootDependents) (projectcontrol.RootDependents, error) {
	left, err := s.currentDependents(ctx, removal)
	if err != nil {
		return left, err
	}
	work := left
	work.Documents = nil
	if work.HasAny() || confirmed.Adds(left) {
		return left, stillInUse(removal, projectcontrol.StillInUseError{Dependents: left, Unconfirmed: true})
	}
	return left, nil
}

// endDependents ends the work of a forced removal, which records what it leaves.
func (s *Removal) endDependents(ctx context.Context, removal projectremoval.Removal, dependents projectcontrol.RootDependents) (projectcontrol.RootDependents, error) {
	if !dependents.HasAny() {
		return projectcontrol.RootDependents{}, nil
	}
	hooks := projectcontrol.ForceCancelHooks{
		ReadDocuments: s.openDocuments(removal), LeavesChanged: removal.LeavesChanged,
		OnWorkStopped: removal.Gate.RecordWorkStopped, OnOverlayDiscarded: removal.Gate.RecordOverlayDiscarded,
	}
	var ended projectcontrol.RootDependents
	var err error
	if removal.RootID != "" {
		ended, err = s.Sessions.ProjectControl.ForceCancelForRootDetach(ctx, removal.ProjectID, removal.RootID, dependents, hooks)
	} else {
		ended, err = s.Sessions.ProjectControl.ForceCancelForProjectDelete(ctx, removal.ProjectID, dependents, hooks)
	}
	if left, ok := errors.AsType[*projectcontrol.StillInUseError](err); ok {
		slog.WarnContext(ctx, "work did not end for a forced removal", "project_id", removal.ProjectID, "root_id", removal.RootID, "error", err)
		return ended, stillInUse(removal, *left)
	}
	return ended, err
}

// awaitAdmittedTurns waits for them in a forced removal; otherwise they are the
// reason to ask.
func (s *Removal) awaitAdmittedTurns(ctx context.Context, removal projectremoval.Removal) error {
	if removal.Force {
		return removal.Drained(ctx)
	}
	if s.MutationGate.MutationDrained(removal.ProjectID) {
		return nil
	}
	// The answer names nothing that could be stopped; confirming it waits.
	return stillInUse(removal, projectcontrol.StillInUseError{})
}

func stillInUse(removal projectremoval.Removal, left projectcontrol.StillInUseError) error {
	dependents := left.Dependents
	// The question and its digest describe the same observation, even when
	// commands start or exit while the removal settles.
	commands := make([]wire.ProjectBackgroundProcess, 0, len(dependents.BackgroundProcesses))
	for _, process := range dependents.BackgroundProcesses {
		commands = append(commands, process.ProjectBackgroundProcess)
	}
	message := "The project has in-flight dependents."
	if removal.RootID != "" {
		message = "The folder has in-flight dependents."
	}
	if running := dependents.Running(); left.Err != nil && len(running) > 0 {
		message = "Some work could not be stopped: " + strings.Join(running, ", ") + "."
	}
	if removal.Gate.WorkMayHaveBeenStopped() {
		message += " In-flight work may already have been stopped."
	}
	digest, err := dependents.Digest()
	if err != nil {
		return err
	}
	return &projectremoval.Failure{
		Code: wire.ApiErrorCodeRootBusy, Message: message,
		Documents: len(dependents.Documents), Sessions: len(dependents.Sessions), Workers: len(dependents.Workers), Overlays: len(dependents.Overlays),
		FailedOverlays: dependents.OverlaysOf(wire.WorkerStatusFailed), CanceledOverlays: dependents.OverlaysOf(wire.WorkerStatusCanceled),
		DocumentPaths: dependents.DocumentPaths(), SessionTitles: dependents.SessionTitles(), UnreadableWorkers: dependents.UnreadableWorkers(),
		MergedFiles: left.MergedFiles(), BackgroundProcesses: commands, DependentsDigest: digest,
	}
}
