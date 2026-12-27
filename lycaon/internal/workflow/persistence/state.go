package persistence

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/timelayout"
	"github.com/lycaon/lycaon/internal/workflow/runstate"
	"github.com/lycaon/lycaon/pkg/api"
)

type State struct {
	transactions *Transactions
}

func (s *State) CreateState(ctx context.Context, run *api.WorkflowRun, projectDir string, vars map[string]any) error {
	tx, err := s.transactions.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	if err := s.transactions.createState(ctx, db.New(tx), run, projectDir, vars); err != nil {
		return err
	}
	if err := s.transactions.enqueueRunTx(ctx, tx, run, api.WorkflowEventKindRunStarted, ""); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	s.transactions.outbox.Notify()
	return nil
}

func (s *State) Update(ctx context.Context, run *api.WorkflowRun) error {
	if run == nil {
		return fmt.Errorf("workflow run required")
	}
	if run.UpdatedAt.IsZero() {
		run.UpdatedAt = time.Now().UTC()
	}
	tx, err := s.transactions.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	queries := db.New(tx)
	previous, err := queries.GetWorkflowRun(ctx, run.ID)
	if err != nil {
		return err
	}
	failureJSON, err := db.MarshalJSON(run.Failure)
	if err != nil {
		return fmt.Errorf("encode workflow failure: %w", err)
	}
	n, err := queries.UpdateWorkflowRun(ctx, db.UpdateWorkflowRunParams{
		Status:       string(run.Status),
		CurrentPhase: run.CurrentPhase,
		PauseReason:  db.NullString(run.PauseReason),
		FailureJson:  failureJSON,
		UpdatedAt:    timelayout.Format(run.UpdatedAt),
		PausedAt:     db.NullTimePtr(run.PausedAt),
		CompletedAt:  db.NullTimePtr(run.CompletedAt),
		ID:           run.ID,
		Revision:     run.Revision,
	})
	if err != nil {
		return err
	}
	if n == 0 {
		_ = tx.Rollback()
		return s.transactions.revisionConflict(ctx, run.ID, run.Revision)
	}
	next := *run
	next.Revision++
	event, previousPhase := workflowMutationEvent(previous.CurrentPhase, next.CurrentPhase)
	if err := s.transactions.enqueueRunTx(ctx, tx, &next, event, previousPhase); err != nil {
		return err
	}
	if endsPause(previous.Status, next.Status) {
		if err := s.transactions.jobs.EnqueueRunJobEventsTx(ctx, tx, s.transactions.outbox, next.ID); err != nil {
			return err
		}
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	*run = next
	s.transactions.announce()
	return nil
}

func (s *State) CommitState(ctx context.Context, run *api.WorkflowRun, projectDir string, vars map[string]any) error {
	if run == nil {
		return fmt.Errorf("workflow run required")
	}
	if vars == nil {
		vars = map[string]any{}
	}
	raw, err := json.Marshal(vars)
	if err != nil {
		return err
	}
	if run.UpdatedAt.IsZero() {
		run.UpdatedAt = time.Now().UTC()
	}
	tx, err := s.transactions.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	queries := db.New(tx)
	previous, err := queries.GetWorkflowRun(ctx, run.ID)
	if err != nil {
		return err
	}
	failureJSON, err := db.MarshalJSON(run.Failure)
	if err != nil {
		return fmt.Errorf("encode workflow failure: %w", err)
	}
	n, err := queries.CommitWorkflowRunState(ctx, db.CommitWorkflowRunStateParams{
		Status:       string(run.Status),
		CurrentPhase: run.CurrentPhase,
		ProjectDir:   projectDir,
		VarsJson:     string(raw),
		PauseReason:  db.NullString(run.PauseReason),
		FailureJson:  failureJSON,
		UpdatedAt:    timelayout.Format(run.UpdatedAt),
		PausedAt:     db.NullTimePtr(run.PausedAt),
		CompletedAt:  db.NullTimePtr(run.CompletedAt),
		ID:           run.ID,
		Revision:     run.Revision,
	})
	if err != nil {
		return err
	}
	if n == 0 {
		_ = tx.Rollback()
		return s.transactions.revisionConflict(ctx, run.ID, run.Revision)
	}
	next := *run
	next.Revision++
	event, previousPhase := workflowMutationEvent(previous.CurrentPhase, next.CurrentPhase)
	if err := s.transactions.enqueueRunTx(ctx, tx, &next, event, previousPhase); err != nil {
		return err
	}
	if endsPause(previous.Status, next.Status) {
		if err := s.transactions.jobs.EnqueueRunJobEventsTx(ctx, tx, s.transactions.outbox, next.ID); err != nil {
			return err
		}
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	*run = next
	s.transactions.announce()
	return nil
}

func (s *State) UpdateVars(ctx context.Context, run *api.WorkflowRun, projectDir string, vars map[string]any) error {
	if run == nil {
		return fmt.Errorf("workflow run required")
	}
	if vars == nil {
		vars = map[string]any{}
	}
	b, err := json.Marshal(vars)
	if err != nil {
		return err
	}
	tx, err := s.transactions.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	now := time.Now().UTC()
	n, err := db.New(tx).UpdateWorkflowRunVars(ctx, db.UpdateWorkflowRunVarsParams{
		ProjectDir: projectDir,
		VarsJson:   string(b),
		UpdatedAt:  timelayout.Format(now),
		ID:         run.ID,
		Revision:   run.Revision,
	})
	if err != nil {
		return err
	}
	if n == 0 {
		_ = tx.Rollback()
		return s.transactions.revisionConflict(ctx, run.ID, run.Revision)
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

// UpdateTopologyVars marks completed topology stages inside one SQLite
// transaction. Every stage must name the worker(s) its result came from; any
// stage with a missing or closed/superseded worker is ignored, and an unchanged
// vars payload performs no write, revision bump, or event emission.
func (s *State) UpdateTopologyVars(
	ctx context.Context,
	run *api.WorkflowRun,
	projectDir string,
	vars map[string]any,
	outputs map[string]string,
	workerIDs map[string][]string,
	designForkCriterion string,
) error {
	if run == nil {
		return fmt.Errorf("workflow run required")
	}
	if vars == nil {
		vars = map[string]any{}
	}
	beforeJSON, err := json.Marshal(vars)
	if err != nil {
		return err
	}
	tx, err := s.transactions.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	queries := db.New(tx)
	stages := make([]string, 0, len(outputs))
	for stage := range outputs {
		stages = append(stages, stage)
	}
	slices.Sort(stages)
	marked := 0
	for _, stage := range stages {
		wids := workerIDs[stage]
		if len(wids) == 0 {
			return fmt.Errorf("topology stage %q requires worker IDs", stage)
		}
		closed := false
		for _, rawWID := range wids {
			wid := strings.TrimSpace(rawWID)
			if wid == "" {
				return fmt.Errorf("topology stage %q requires non-empty worker IDs", stage)
			}
			closedReason, err := queries.GetWorkerClosedReason(ctx, db.GetWorkerClosedReasonParams{
				ID:            wid,
				WorkflowRunID: db.NullString(run.ID),
			})
			if errors.Is(err, sql.ErrNoRows) || strings.TrimSpace(closedReason) != "" {
				closed = true
				break
			}
			if err != nil {
				return err
			}
		}
		if closed {
			continue
		}
		vars = markTopologyStage(vars, stage, outputs[stage])
		marked++
	}
	if len(outputs) > 0 && marked == 0 {
		return nil
	}
	if c := strings.TrimSpace(designForkCriterion); c != "" {
		vars = runstate.SetHostVar(vars, "options.criterion", c)
		vars = runstate.SetHostVar(vars, "artifact.selection.criterion", c)
	} else if marked == 0 {
		return nil
	}
	b, err := json.Marshal(vars)
	if err != nil {
		return err
	}
	if bytes.Equal(beforeJSON, b) {
		return nil
	}
	now := time.Now().UTC()
	n, err := queries.UpdateWorkflowRunVars(ctx, db.UpdateWorkflowRunVarsParams{
		ProjectDir: projectDir,
		VarsJson:   string(b),
		UpdatedAt:  timelayout.Format(now),
		ID:         run.ID,
		Revision:   run.Revision,
	})
	if err != nil {
		return err
	}
	if n == 0 {
		_ = tx.Rollback()
		return s.transactions.revisionConflict(ctx, run.ID, run.Revision)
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

func markTopologyStage(vars map[string]any, stage, output string) map[string]any {
	vars = runstate.CloneVars(vars)
	stages, _ := vars["topology_stages"].(map[string]any)
	if stages == nil {
		stages = map[string]any{}
		vars["topology_stages"] = stages
	}
	entry := map[string]any{"complete": true}
	output = strings.TrimSpace(output)
	if output != "" {
		entry["output"] = output
	}
	stages[stage] = entry
	return vars
}
