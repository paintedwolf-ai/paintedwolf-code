package persistence

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/lycaon/lycaon/internal/authzledger"
	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/people"
	"github.com/lycaon/lycaon/internal/timelayout"
	"github.com/lycaon/lycaon/internal/workflow/runstate"
	"github.com/lycaon/lycaon/pkg/api"
)

type Blueprints struct {
	transactions *Transactions
}

func (s *Blueprints) CommitBlueprintApproval(ctx context.Context, run *api.WorkflowRun, projectDir string, vars map[string]any, digest, channel string) error {
	// The session identifies the grant throughout its lifetime.
	if run == nil || strings.TrimSpace(run.ProjectID) == "" || strings.TrimSpace(run.BlueprintPath) == "" ||
		strings.TrimSpace(digest) == "" || strings.TrimSpace(run.SessionID) == "" {
		return fmt.Errorf("canonical blueprint approval is incomplete")
	}
	// Validate the seal before issuing the grant.
	if s.transactions.authz == nil {
		return authzledger.ErrSealFailed
	}
	approver, err := people.Deciding(ctx)
	if err != nil {
		return fmt.Errorf("blueprint approver: %w", err)
	}
	raw, err := json.Marshal(vars)
	if err != nil {
		return err
	}
	tx, err := s.transactions.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	now := time.Now().UTC()
	queries := db.New(tx)
	n, err := queries.UpdateWorkflowRunVars(ctx, db.UpdateWorkflowRunVarsParams{
		ProjectDir: projectDir, VarsJson: string(raw), UpdatedAt: timelayout.Format(now), ID: run.ID, Revision: run.Revision,
	})
	if err != nil {
		return err
	}
	if n == 0 {
		_ = tx.Rollback()
		return s.transactions.revisionConflict(ctx, run.ID, run.Revision)
	}
	if err := queries.UpsertBlueprintApproval(ctx, db.UpsertBlueprintApprovalParams{
		ProjectID: run.ProjectID, Path: run.BlueprintPath, ContentDigest: digest,
		WorkflowRunID: db.NullString(run.ID), WorkflowRevision: run.Revision,
		ApprovedAt: timelayout.Format(now), ApprovedVia: strings.TrimSpace(channel), ApprovedByPersonID: approver.ID,
		SessionID: strings.TrimSpace(run.SessionID),
	}); err != nil {
		return err
	}
	if err := s.transactions.authz.AppendHumanGateTx(ctx, tx, authzledger.HumanGateRecord{
		SessionID:        run.SessionID,
		Action:           authzledger.ActionBlueprintApproved,
		Outcome:          authzledger.OutcomeAllowed,
		ResolvedBy:       authzledger.ResolvedByHuman,
		ResolverPersonID: approver.ID,
		Files:            []string{run.BlueprintPath},
		ProjectDir:       projectDir,
		BlueprintDigest:  digest,
	}); err != nil {
		return err
	}
	next := *run
	next.Revision++
	next.UpdatedAt = now
	if err := s.transactions.enqueueRunTx(ctx, tx, &next, api.WorkflowEventKindRunUpdated, ""); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	*run = next
	s.transactions.outbox.Notify()
	return nil
}

func (s *Blueprints) BlueprintApprovalMatches(ctx context.Context, projectID, path, runID string, revision int64, digest string) (bool, error) {
	count, err := s.transactions.queries.CountMatchingBlueprintApproval(ctx, db.CountMatchingBlueprintApprovalParams{
		ProjectID: projectID, Path: path, WorkflowRunID: db.NullString(runID),
		WorkflowRevision: revision, ContentDigest: digest,
	})
	return count == 1, err
}

// RelocateBlueprintPath moves everything that names the plan at from: its runs
// and their approval, the chats whose next start waits for it, its workers and
// its cards. All of it is one transaction, and move, which moves the file, is
// its last step.
func (s *Blueprints) RelocateBlueprintPath(ctx context.Context, projectID, from, to string, move func() error) (runstate.BlueprintRelocation, error) {
	projectID = strings.TrimSpace(projectID)
	from = strings.TrimSpace(from)
	to = strings.TrimSpace(to)
	if projectID == "" || from == "" || to == "" || from == to {
		return runstate.BlueprintRelocation{}, nil
	}
	tx, err := s.transactions.db.BeginTx(ctx, nil)
	if err != nil {
		return runstate.BlueprintRelocation{}, err
	}
	defer func() { _ = tx.Rollback() }()
	moved, err := s.relocateRecordsTx(ctx, tx, projectID, from, to)
	if err != nil {
		return runstate.BlueprintRelocation{}, err
	}
	if err := move(); err != nil {
		return runstate.BlueprintRelocation{}, err
	}
	if err := tx.Commit(); err != nil {
		return runstate.BlueprintRelocation{}, err
	}
	s.transactions.outbox.Notify()
	return moved, nil
}

func (s *Blueprints) relocateRecordsTx(ctx context.Context, tx *sql.Tx, projectID, from, to string) (runstate.BlueprintRelocation, error) {
	moved := runstate.BlueprintRelocation{Cards: make(map[string][]api.Message)}
	queries := s.transactions.queries.WithTx(tx)
	if err := queries.RelocateBlueprintApproval(ctx, db.RelocateBlueprintApprovalParams{
		ToPath: to, ProjectID: projectID, FromPath: from,
	}); err != nil {
		return moved, err
	}
	if err := queries.RelocateWorkerBlueprintPaths(ctx, db.RelocateWorkerBlueprintPathsParams{
		ToPath: to, ProjectID: projectID, FromPath: from,
	}); err != nil {
		return moved, err
	}
	rows, err := queries.RelocateWorkflowRunBlueprintPaths(ctx, db.RelocateWorkflowRunBlueprintPathsParams{
		ToPath:    db.NullString(to),
		UpdatedAt: timelayout.Format(time.Now().UTC()),
		ProjectID: projectID,
		FromPath:  db.NullString(from),
	})
	if err != nil {
		return moved, err
	}
	for _, row := range rows {
		run, err := s.relocateRunTx(ctx, queries, row, from, to)
		if err != nil {
			return moved, err
		}
		if err := s.transactions.enqueueRunTx(ctx, tx, run, api.WorkflowEventKindRunUpdated, ""); err != nil {
			return moved, err
		}
		moved.SessionIDs = append(moved.SessionIDs, run.SessionID)
	}
	waiting, err := queries.ListSessionsWaitingForBlueprint(ctx, db.ListSessionsWaitingForBlueprintParams{
		ProjectID: projectID, Field: runstate.PendingBlueprintLaunchField, Path: from,
	})
	if err != nil {
		return moved, err
	}
	for _, sessionID := range waiting {
		if err := changeScaffoldVars(ctx, queries, sessionID, func(vars map[string]any) map[string]any {
			return runstate.SetPendingBlueprintLaunchPath(vars, to)
		}); err != nil {
			return moved, err
		}
	}
	moved.SessionIDs = append(moved.SessionIDs, waiting...)
	slices.Sort(moved.SessionIDs)
	moved.SessionIDs = slices.Compact(moved.SessionIDs)
	if len(moved.SessionIDs) > 0 && s.transactions.transcript == nil {
		return moved, fmt.Errorf("workflow transcript transaction participant unavailable")
	}
	for _, sessionID := range moved.SessionIDs {
		cards, err := s.transactions.transcript.RelocateBlueprintCardsTx(ctx, tx, sessionID, from, to)
		if err != nil {
			return moved, err
		}
		if len(cards) > 0 {
			moved.Cards[sessionID] = cards
		}
	}
	return moved, nil
}

// relocateRunTx keeps the approval binding of a moved run on its plan.
func (s *Blueprints) relocateRunTx(ctx context.Context, queries *db.Queries, row db.WorkflowRuns, from, to string) (*api.WorkflowRun, error) {
	vars, err := scaffoldVarsFromJSON(row.VarsJson)
	if err != nil {
		return nil, err
	}
	if bound, _ := runstate.DotPathString(vars, "human_approval.blueprint_path"); bound == from {
		raw, err := json.Marshal(runstate.SetHumanApprovalBlueprintPath(vars, to))
		if err != nil {
			return nil, err
		}
		row.VarsJson = string(raw)
		if err := queries.SetWorkflowRunVarsProjection(ctx, db.SetWorkflowRunVarsProjectionParams{
			VarsJson: row.VarsJson, ID: row.ID,
		}); err != nil {
			return nil, err
		}
	}
	return runFromRow(row)
}
