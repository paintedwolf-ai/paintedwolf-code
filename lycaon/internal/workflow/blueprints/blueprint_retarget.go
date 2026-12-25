package blueprints

import (
	"context"
	"log/slog"
	"path/filepath"
	"strings"

	"github.com/lycaon/lycaon/internal/blueprint"
	"github.com/lycaon/lycaon/internal/blueprintfile"
	"github.com/lycaon/lycaon/internal/workflow/runstate"
	"github.com/lycaon/lycaon/pkg/api"
)

// maybeRetargetBoundBlueprint moves a provisional bound file once a title is declared.
func (m *Service) maybeRetargetBoundBlueprint(ctx context.Context, run *api.WorkflowRun) *api.WorkflowRun {
	if m == nil || run == nil || m.Creator == nil || m.Getter == nil {
		return nil
	}
	from := filepath.ToSlash(strings.TrimSpace(run.BlueprintPath))
	if from == "" || !blueprint.IsProvisionalPath(from) {
		return nil
	}
	bp, err := m.Getter.Get(ctx, run.ProjectID, from)
	if err != nil {
		slog.WarnContext(ctx, "read a plan to name it by its title", "run_id", run.ID, "path", from, "error", err)
		return nil
	}
	if bp == nil {
		return nil
	}
	title, ok := blueprintfile.DeclaredTitle(bp.Content)
	if !ok {
		return nil
	}
	to, err := m.Creator.RetargetToTitle(ctx, run.ProjectID, from, title)
	if err != nil {
		slog.WarnContext(ctx, "name a plan by its title", "run_id", run.ID, "path", from, "error", err)
		return nil
	}
	to = filepath.ToSlash(strings.TrimSpace(to))
	if to == "" || to == from {
		return nil
	}
	next, err := m.Runs.Get(ctx, run.ID)
	if err != nil || next == nil {
		run.BlueprintPath = to
		return run
	}
	return next
}

// The service is the journal of the moves that rename a plan by its title.
var _ blueprint.MoveJournal = (*Service)(nil)

func (m *Service) NoteMove(ctx context.Context, move blueprint.Move) error {
	return m.Bindings.NoteMove(ctx, move)
}

func (m *Service) OpenMove(ctx context.Context, projectID string) (blueprint.Move, bool, error) {
	return m.Bindings.OpenMove(ctx, projectID)
}

func (m *Service) MovingProjects(ctx context.Context) ([]string, error) {
	return m.Bindings.MovingProjects(ctx)
}

func (m *Service) DropMove(ctx context.Context, projectID string) error {
	return m.Bindings.DropMove(ctx, projectID)
}

// CommitMove gives every record of the plan its new path. The returned function
// announces the stored change.
func (m *Service) CommitMove(ctx context.Context, move blueprint.Move) (func(context.Context), error) {
	moved, err := m.Bindings.CommitMove(ctx, move)
	return func(ctx context.Context) { m.announceMove(ctx, move, moved) }, err
}

func (m *Service) announceMove(ctx context.Context, move blueprint.Move, moved runstate.BlueprintRelocation) {
	for sessionID, cards := range moved.Cards {
		for _, card := range cards {
			m.Transcript.PublishPatch(ctx, sessionID, card)
		}
	}
	run, err := m.Runs.ActiveByProjectForBlueprint(ctx, move.ProjectID, move.To)
	if err != nil {
		slog.WarnContext(ctx, "read the run of a moved plan", "project_id", move.ProjectID, "path", move.To, "error", err)
	} else if run != nil {
		m.Publication.Publish(ctx, nil, run)
	}
}

// Settle carries out an open move of the project's plan before its files are used.
func (m *Service) Settle(ctx context.Context, projectID string, paths ...string) error {
	if m == nil || m.Getter == nil {
		return nil
	}
	return m.Getter.Settle(ctx, projectID, paths...)
}
