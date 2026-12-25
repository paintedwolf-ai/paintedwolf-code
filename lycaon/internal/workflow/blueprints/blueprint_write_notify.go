package blueprints

import (
	"context"
	"log/slog"
	"path/filepath"
	"strings"

	"github.com/lycaon/lycaon/internal/scaffoldvars"
	"github.com/lycaon/lycaon/pkg/api"
)

// AfterWrite implements native.BlueprintWriteObserver.
func (m *Service) AfterWrite(ctx context.Context, sessionID, relPath string) {
	m.NotifyBlueprintPathWritten(ctx, sessionID, "", relPath)
}

// NotifyBlueprintPathWritten advances the active run when its bound blueprint file
// was written. A step that fails is made up for when the run's next turn ends.
func (m *Service) NotifyBlueprintPathWritten(ctx context.Context, sessionID, projectID, relPath string) {
	if m == nil {
		return
	}
	relPath = filepath.ToSlash(strings.TrimSpace(relPath))
	if relPath == "" {
		return
	}
	if err := m.blueprintWritten(ctx, strings.TrimSpace(sessionID), projectID, relPath); err != nil {
		slog.WarnContext(ctx, "Workflow did not follow a written blueprint", "session_id", sessionID, "project_id", projectID, "path", relPath, "error", err)
	}
}

func (m *Service) blueprintWritten(ctx context.Context, sessionID, projectID, relPath string) error {
	var active *api.WorkflowRun
	var err error
	if sessionID != "" {
		active, err = m.Runs.ActiveBySession(ctx, sessionID)
	} else {
		active, err = m.Runs.ActiveByProjectForBlueprint(ctx, projectID, relPath)
	}
	if err != nil || active == nil {
		return err
	}
	bound := filepath.ToSlash(strings.TrimSpace(active.BlueprintPath))
	if bound == "" || bound != relPath {
		return nil
	}
	if moved := m.maybeRetargetBoundBlueprint(ctx, active); moved != nil {
		active = moved
	}
	vars, err := m.Runs.GetScaffoldVars(ctx, active.ID)
	if err != nil {
		return err
	}
	if err := m.SyncTranscriptForRun(ctx, active, scaffoldvars.HumanApprovalAwaiting(vars)); err != nil {
		return err
	}
	_, err = m.Phases.TryAutoAdvanceThroughCommittedGates(ctx, active.ID, 8)
	return err
}
