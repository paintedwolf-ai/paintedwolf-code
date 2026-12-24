package persistence

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/lycaon/lycaon/internal/authzledger"
	"github.com/lycaon/lycaon/internal/blueprint"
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

// NoteMove stores the note of a plan file that is about to move.
func (s *Blueprints) NoteMove(ctx context.Context, move blueprint.Move) error {
	return s.transactions.queries.InsertBlueprintMove(ctx, db.InsertBlueprintMoveParams{
		ProjectID: move.ProjectID, FromPath: move.From, ToPath: move.To,
		PlanID: move.PlanID, FileEntry: move.Entry, CreatedAt: timelayout.Format(time.Now().UTC()),
	})
}

func (s *Blueprints) OpenMove(ctx context.Context, projectID string) (blueprint.Move, bool, error) {
	row, err := s.transactions.queries.GetBlueprintMove(ctx, projectID)
	if errors.Is(err, sql.ErrNoRows) {
		return blueprint.Move{}, false, nil
	}
	if err != nil {
		return blueprint.Move{}, false, err
	}
	return blueprint.Move{
		ProjectID: row.ProjectID, From: row.FromPath, To: row.ToPath, PlanID: row.PlanID, Entry: row.FileEntry,
	}, true, nil
}

func (s *Blueprints) MovingProjects(ctx context.Context) ([]string, error) {
	return s.transactions.queries.ListBlueprintMoveProjects(ctx)
}

func (s *Blueprints) DropMove(ctx context.Context, projectID string) error {
	return s.transactions.queries.DeleteBlueprintMove(ctx, projectID)
}

// CommitMove changes everything that names the moved plan and removes the note
// of its move: the plan's runs and their approval, the chats whose next start
// waits for it, its workers and its cards. All of it is one transaction.
func (s *Blueprints) CommitMove(ctx context.Context, move blueprint.Move) (runstate.BlueprintRelocation, error) {
	tx, err := s.transactions.db.BeginTx(ctx, nil)
	if err != nil {
		return runstate.BlueprintRelocation{}, err
	}
	defer func() { _ = tx.Rollback() }()
	moved, err := s.relocateRecordsTx(ctx, tx, move.ProjectID, move.From, move.To)
	if err != nil {
		return runstate.BlueprintRelocation{}, err
	}
	if err := s.transactions.queries.WithTx(tx).DeleteBlueprintMove(ctx, move.ProjectID); err != nil {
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
