package blueprints

import (
	"context"
	"log/slog"
	"path/filepath"
	"strings"

	"github.com/lycaon/lycaon/internal/blueprint"
	"github.com/lycaon/lycaon/internal/blueprintfile"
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

// RebindBlueprintPath moves every record that names from together with the
// file, which move moves.
func (m *Service) RebindBlueprintPath(ctx context.Context, projectID, from, to string, move func() error) error {
	projectID = strings.TrimSpace(projectID)
	from = filepath.ToSlash(strings.TrimSpace(from))
	to = filepath.ToSlash(strings.TrimSpace(to))
	moved, err := m.Bindings.RelocateBlueprintPath(ctx, projectID, from, to, move)
	if err != nil {
		return err
	}
	// The move is stored; what follows only announces it.
	for sessionID, cards := range moved.Cards {
		for _, card := range cards {
			m.Transcript.PublishPatch(ctx, sessionID, card)
		}
	}
	run, err := m.Runs.ActiveByProjectForBlueprint(ctx, projectID, to)
	if err != nil {
		slog.WarnContext(ctx, "read the run of a moved plan", "project_id", projectID, "path", to, "error", err)
	} else if run != nil {
		m.Publication.Publish(ctx, nil, run)
	}
	return nil
}
