package blueprints

import (
	"context"
	"path/filepath"
	"strings"

	"github.com/lycaon/lycaon/pkg/api"
)

// AfterWrite implements native.BlueprintWriteObserver.
func (m *Service) AfterWrite(ctx context.Context, sessionID, relPath string) {
	m.NotifyBlueprintPathWritten(ctx, sessionID, "", relPath)
}

// NotifyBlueprintPathWritten advances the active run when its bound blueprint file
// was written.
func (m *Service) NotifyBlueprintPathWritten(ctx context.Context, sessionID, projectID, relPath string) {
	if m == nil {
		return
	}
	relPath = filepath.ToSlash(strings.TrimSpace(relPath))
	if relPath == "" {
		return
	}
	var (
		active *api.WorkflowRun
		err    error
	)
	sessionID = strings.TrimSpace(sessionID)
	if sessionID != "" {
		active, err = m.Runs.ActiveBySession(ctx, sessionID)
	} else {
		active, err = m.Runs.ActiveByProjectForBlueprint(ctx, projectID, relPath)
	}
	if err != nil || active == nil {
		return
	}
	bound := filepath.ToSlash(strings.TrimSpace(active.BlueprintPath))
	if bound == "" || bound != relPath {
		return
	}
	if moved := m.maybeRetargetBoundBlueprint(ctx, active); moved != nil {
		active = moved
	}
	run, err := m.Phases.TryAutoAdvanceThroughCommittedGates(ctx, active.ID, 8)
	committed := run
	if committed == nil || err != nil {
		if fresh, getErr := m.Runs.Get(ctx, active.ID); getErr == nil && fresh != nil {
			committed = fresh
		}
	}
	if committed == nil {
		return
	}
	_ = m.SyncTranscriptForRun(ctx, committed, true)
	if committed.Revision == active.Revision {
		// The run row did not change, so no committed event shows what the new
		// blueprint text means for its approval.
		m.Publication.PublishView(ctx, committed)
	}
}
