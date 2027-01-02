package inputs

import (
	"context"
	"database/sql"
	"strings"

	"github.com/lycaon/lycaon/internal/workflow/runstate"
)

// NoteWorkflowStartProposalTx records, with the caller's transaction, the
// catalog workflow that the coordinator recommends.
func (m *Scaffold) NoteWorkflowStartProposalTx(ctx context.Context, tx *sql.Tx, sessionID, workflowID, version string) error {
	return m.Store.ChangeVarsTx(ctx, tx, sessionID, func(vars map[string]any) map[string]any {
		return runstate.SetWorkflowStartProposal(vars, workflowID, version, "")
	})
}

// SetPendingBlueprintLaunchPath stores a seeded blueprint path for the next human start
// (Den arm → composer send). The transaction that commits a human start or an exit
// removes it.
func (m *Scaffold) SetPendingBlueprintLaunchPath(ctx context.Context, sessionID, path string) error {
	if m == nil || m.Store == nil {
		return nil
	}
	sessionID = strings.TrimSpace(sessionID)
	path = strings.TrimSpace(path)
	if sessionID == "" || path == "" {
		return nil
	}
	return m.Store.ChangeVars(ctx, sessionID, func(vars map[string]any) map[string]any {
		return runstate.SetPendingBlueprintLaunchPath(vars, path)
	})
}

// BeginBlueprintLaunch records, with the chat it creates, that a launch has yet
// to fill it.
func (m *Scaffold) BeginBlueprintLaunch(ctx context.Context, tx *sql.Tx, sessionID string) error {
	if m == nil || m.Store == nil {
		return nil
	}
	return m.Store.ChangeVarsTx(ctx, tx, sessionID, runstate.BlueprintLaunching)
}

// UnfinishedBlueprintLaunches lists the empty chats of launches that stopped.
func (m *Scaffold) UnfinishedBlueprintLaunches(ctx context.Context) ([]string, error) {
	if m == nil || m.Store == nil {
		return nil, nil
	}
	return m.Store.UnfinishedBlueprintLaunches(ctx)
}

// PendingBlueprintLaunchPath reads the plan that waits for the next human start.
func (m *Scaffold) PendingBlueprintLaunchPath(ctx context.Context, sessionID string) (string, error) {
	if m == nil || m.Store == nil {
		return "", nil
	}
	vars, err := m.Store.GetVars(ctx, sessionID)
	if err != nil {
		return "", err
	}
	return runstate.PendingBlueprintLaunchPath(vars), nil
}

// Scaffold holds a chat's proposed workflow and its waiting plan path.
type Scaffold struct{ Store runstate.ScaffoldRepository }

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
