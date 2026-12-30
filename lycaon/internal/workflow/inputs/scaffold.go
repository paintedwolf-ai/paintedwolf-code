package inputs

import (
	"context"
	"database/sql"
	"github.com/lycaon/lycaon/internal/workflow/runstate"
	"strings"

	workflowdef "github.com/lycaon/lycaon/internal/workflow/definition"
)

// ValidateUserFacingStart allows catalog-tier bundled workflows or composed/persisted overlays.

// SessionScaffoldStore persists per-session workflow proposal state.

// NoteWorkflowStartProposal records the catalog workflow the coordinator recommended.
func (m *Scaffold) NoteWorkflowStartProposal(ctx context.Context, sessionID, workflowID, version string) error {
	if m == nil || m.Store == nil {
		return nil
	}
	workflowID = strings.TrimSpace(workflowID)
	version = strings.TrimSpace(version)
	if workflowID == "" || version == "" {
		return workflowdef.ErrUnknownWorkflow
	}
	vars, err := m.Store.GetVars(ctx, sessionID)
	if err != nil {
		return err
	}
	vars = runstate.SetWorkflowStartProposal(vars, workflowID, version, "")
	return m.Store.UpsertVars(ctx, sessionID, vars)
}

// SetPendingBlueprintLaunchPath stores a seeded blueprint path for the next human start
// (Den arm → composer send). Cleared on start or exit.
func (m *Scaffold) SetPendingBlueprintLaunchPath(ctx context.Context, sessionID, path string) error {
	if m == nil || m.Store == nil {
		return nil
	}
	sessionID = strings.TrimSpace(sessionID)
	path = strings.TrimSpace(path)
	if sessionID == "" || path == "" {
		return nil
	}
	vars, err := m.Store.GetVars(ctx, sessionID)
	if err != nil {
		return err
	}
	vars = runstate.SetPendingBlueprintLaunchPath(vars, path)
	return m.Store.UpsertVars(ctx, sessionID, vars)
}

// BeginBlueprintLaunch records, with the chat it creates, that a launch has yet
// to fill it.
func (m *Scaffold) BeginBlueprintLaunch(ctx context.Context, tx *sql.Tx, sessionID string) error {
	if m == nil || m.Store == nil {
		return nil
	}
	return m.Store.InsertVarsTx(ctx, tx, sessionID, runstate.BlueprintLaunching())
}

// UnfinishedBlueprintLaunches lists the empty chats of launches that stopped.
func (m *Scaffold) UnfinishedBlueprintLaunches(ctx context.Context) ([]string, error) {
	if m == nil || m.Store == nil {
		return nil, nil
	}
	return m.Store.UnfinishedBlueprintLaunches(ctx)
}

// PendingBlueprintLaunchPath reads a deferred launch seed path without clearing it.
func (m *Scaffold) PendingBlueprintLaunchPath(ctx context.Context, sessionID string) string {
	path, err := m.PendingBlueprintLaunchPathChecked(ctx, sessionID)
	if err != nil {
		return ""
	}
	return path
}

// PendingBlueprintLaunchPathChecked reads a deferred launch seed path without
// clearing it, returning any store read error.
func (m *Scaffold) PendingBlueprintLaunchPathChecked(ctx context.Context, sessionID string) (string, error) {
	if m == nil || m.Store == nil {
		return "", nil
	}
	sessionID = strings.TrimSpace(sessionID)
	if sessionID == "" {
		return "", nil
	}
	vars, err := m.Store.GetVars(ctx, sessionID)
	if err != nil {
		return "", err
	}
	return runstate.PendingBlueprintLaunchPath(vars), nil
}

// ClearPendingBlueprintLaunchPath clears a deferred launch seed path once a run
// has committed. When path is non-empty, it clears only if it still matches.
func (m *Scaffold) ClearPendingBlueprintLaunchPath(ctx context.Context, sessionID, path string) error {
	if m == nil || m.Store == nil {
		return nil
	}
	sessionID = strings.TrimSpace(sessionID)
	if sessionID == "" {
		return nil
	}
	vars, err := m.Store.GetVars(ctx, sessionID)
	if err != nil {
		return err
	}
	cur := runstate.PendingBlueprintLaunchPath(vars)
	if cur == "" || (path != "" && cur != strings.TrimSpace(path)) {
		return nil
	}
	vars = runstate.SetPendingBlueprintLaunchPath(vars, "")
	return m.Store.UpsertVars(ctx, sessionID, vars)
}

// TakePendingBlueprintLaunchPath returns and clears a deferred launch seed path.
func (m *Scaffold) TakePendingBlueprintLaunchPath(ctx context.Context, sessionID string) (string, error) {
	if m == nil || m.Store == nil {
		return "", nil
	}
	sessionID = strings.TrimSpace(sessionID)
	if sessionID == "" {
		return "", nil
	}
	vars, err := m.Store.GetVars(ctx, sessionID)
	if err != nil {
		return "", err
	}
	path := runstate.PendingBlueprintLaunchPath(vars)
	if path == "" {
		return "", nil
	}
	vars = runstate.SetPendingBlueprintLaunchPath(vars, "")
	if err := m.Store.UpsertVars(ctx, sessionID, vars); err != nil {
		return "", err
	}
	return path, nil
}

func (m *Scaffold) ClearStartState(ctx context.Context, sessionID string) {
	if m == nil || m.Store == nil {
		return
	}
	vars, err := m.Store.GetVars(ctx, sessionID)
	if err != nil {
		return
	}
	vars = runstate.ClearWorkflowStartState(vars)
	_ = m.Store.UpsertVars(ctx, sessionID, vars)
}

type Scaffold struct{ Store runstate.ScaffoldRepository }

func (m *Scaffold) RebindPendingLaunchPath(ctx context.Context, sessionID, from, to string) {
	if m == nil || m.Store == nil {
		return
	}
	vars, err := m.Store.GetVars(ctx, sessionID)
	if err != nil {
		return
	}
	if runstate.PendingBlueprintLaunchPath(vars) != from {
		return
	}
	_ = m.Store.UpsertVars(ctx, sessionID, runstate.SetPendingBlueprintLaunchPath(vars, to))
}

// ProposedStart reads the pending catalog selection from the session scaffold.
func (m *Scaffold) ProposedStart(ctx context.Context, sessionID string) (workflowID, version, presetID string, ok bool, err error) {
	if m == nil || m.Store == nil {
		return
	}
	vars, err := m.Store.GetVars(ctx, sessionID)
	if err != nil {
		return "", "", "", false, err
	}
	workflowID, version, ok = runstate.ProposedWorkflow(vars)
	return workflowID, version, runstate.ProposedPresetID(vars), ok, nil
}
