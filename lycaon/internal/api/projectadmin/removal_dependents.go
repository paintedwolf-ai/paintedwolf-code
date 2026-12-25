package projectadmin

import (
	"context"
	"errors"
	"log/slog"
	"slices"

	"github.com/lycaon/lycaon/internal/project"
	"github.com/lycaon/lycaon/internal/projectremoval"
	"github.com/lycaon/lycaon/internal/session/projectcontrol"
	wire "github.com/lycaon/lycaon/pkg/api"
)

// remove runs one accepted removal and names a refusal for the person who asked.
func (s *Removal) remove(ctx context.Context, removal projectremoval.Removal) error {
	var err error
	if removal.RootID != "" {
		err = s.removeRoot(ctx, removal)
	} else {
		err = s.deleteProject(ctx, removal)
	}
	switch {
	case errors.Is(err, project.ErrMutationInProgress):
		return &projectremoval.Failure{Code: wire.ApiErrorCodeProjectMutationInProgress, Message: "This project is already changing. Try again when that has finished."}
	case errors.Is(err, project.ErrProjectBusy), errors.Is(err, project.ErrRootBusy):
		return &projectremoval.Failure{Code: wire.ApiErrorCodeProjectBusy, Message: "The project has work in progress. Try again when it has finished."}
	}
	return err
}

// begin holds the project for a removal. The returned wait lasts until the
// turns that were already admitted have ended.
func (s *Removal) begin(ctx context.Context, id string) (release func(), wait func(context.Context) error, err error) {
	drain, err := s.MutationGate.BeginDrainingMutation(id)
	if err != nil {
		return nil, nil, err
	}
	release = func() { s.MutationGate.EndMutation(id) }
	if s.sourceWatch.SourceInventory == nil {
		return release, drain, nil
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
		return nil, nil, err
	}
	return finish, drain, nil
}

// dependents lists the work that uses the folder, or any of the project. Without
// force, any such work refuses the removal.
func (s *Removal) dependents(ctx context.Context, removal projectremoval.Removal) (projectcontrol.RootDependents, error) {
	var found projectcontrol.RootDependents
	var err error
	if removal.RootID != "" {
		found, err = s.Sessions.ProjectControl.RootDependents(ctx, removal.ProjectID, removal.RootID)
	} else {
		found, err = s.Sessions.ProjectControl.ProjectDependents(ctx, removal.ProjectID)
	}
	if err != nil {
		return found, err
	}
	found, err = s.Roots.withEditorDocumentDependents(ctx, found, removal.ProjectID, removal.RootID)
	if err == nil && found.HasAny() && !removal.Force {
		err = s.stillInUse(ctx, removal, projectcontrol.StillInUseError{Dependents: found})
	}
	return found, err
}

// endDependents ends the work of a forced removal and records what it leaves.
func (s *Removal) endDependents(ctx context.Context, removal projectremoval.Removal, dependents projectcontrol.RootDependents) (projectcontrol.RootDependents, error) {
	if !dependents.HasAny() {
		return projectcontrol.RootDependents{}, nil
	}
	if err := removal.LeavesChanged(dependents.MergedFiles()); err != nil {
		return projectcontrol.RootDependents{}, err
	}
	var ended projectcontrol.RootDependents
	var err error
	if removal.RootID != "" {
		ended, err = s.Sessions.ProjectControl.ForceCancelForRootDetach(ctx, removal.ProjectID, removal.RootID, dependents)
	} else {
		ended, err = s.Sessions.ProjectControl.ForceCancelForProjectDelete(ctx, removal.ProjectID, dependents)
	}
	if left, ok := errors.AsType[*projectcontrol.StillInUseError](err); ok {
		slog.WarnContext(ctx, "work did not end for a forced removal", "project_id", removal.ProjectID, "root_id", removal.RootID, "error", err)
		left.Dependents.Documents = dependents.Documents
		return ended, s.stillInUse(ctx, removal, *left)
	}
	if err != nil {
		return ended, err
	}
	return ended, removal.LeavesChanged(ended.MergedFiles())
}

// awaitAdmittedTurns waits for them in a forced removal; otherwise they refuse it.
func (s *Removal) awaitAdmittedTurns(ctx context.Context, removal projectremoval.Removal, wait func(context.Context) error) error {
	if removal.Force {
		return wait(ctx)
	}
	if !s.MutationGate.MutationDrained(removal.ProjectID) {
		return project.ErrProjectBusy
	}
	return nil
}

func (s *Removal) stillInUse(ctx context.Context, removal projectremoval.Removal, left projectcontrol.StillInUseError) error {
	dependents := left.Dependents
	commands, err := s.Sessions.ProjectControl.RunningProjectBackground(ctx, removal.ProjectID)
	if err != nil {
		return err
	}
	message := "The project has in-flight dependents."
	if removal.RootID != "" {
		message = "The folder has in-flight dependents."
		commands = slices.DeleteFunc(commands, func(command wire.ProjectBackgroundProcess) bool {
			return !slices.ContainsFunc(dependents.BackgroundProcesses, func(kept projectcontrol.RootDependentBackgroundProcess) bool {
				return kept.Handle == command.ProcessID && kept.SessionID == command.SessionID
			})
		})
	}
	return &projectremoval.Failure{
		Code: wire.ApiErrorCodeRootBusy, Message: message,
		Documents: len(dependents.Documents), Sessions: len(dependents.Sessions), Workers: len(dependents.Workers), Overlays: len(dependents.Overlays),
		FailedOverlays: dependents.OverlaysOf(wire.WorkerStatusFailed), CanceledOverlays: dependents.OverlaysOf(wire.WorkerStatusCanceled),
		MergedFiles: left.MergedFiles(), BackgroundProcesses: commands,
	}
}
