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

func (s *State) UpdateVars(ctx context.Context, run *api.WorkflowRun, projectDir string, vars map[string]any) error {
	tx, err := s.transactions.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	err = s.updateVarsTx(ctx, tx, run, projectDir, vars, tx.Commit)
	if errors.Is(err, errVarsMoved) {
		_ = tx.Rollback()
		return s.transactions.revisionConflict(ctx, run.ID, run.Revision)
	}
	if err != nil {
		return err
	}
	s.transactions.outbox.Notify()
	return nil
}

// ActiveVarsTx is ActiveStateInTx.
func (s *State) ActiveVarsTx(ctx context.Context, tx *sql.Tx, sessionID string) (*api.WorkflowRun, map[string]any, error) {
	return ActiveStateInTx(ctx, tx, sessionID)
}

// UpdateVarsTx is UpdateVars inside the caller's transaction. Its event is
// delivered once the caller commits and wakes the outbox.
func (s *State) UpdateVarsTx(ctx context.Context, tx *sql.Tx, run *api.WorkflowRun, vars map[string]any) error {
	if run == nil {
		return fmt.Errorf("workflow run required")
	}
	stored, err := db.New(tx).GetWorkflowRun(ctx, run.ID)
	if err != nil {
		return err
	}
	return s.updateVarsTx(ctx, tx, run, stored.ProjectDir, vars, func() error { return nil })
}

var errVarsMoved = errors.New("the run has another revision")

// updateVarsTx stores vars and gives run its new revision once commit succeeds.
func (s *State) updateVarsTx(ctx context.Context, tx *sql.Tx, run *api.WorkflowRun, projectDir string, vars map[string]any, commit func() error) error {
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
		return errVarsMoved
	}
	next := *run
	next.Revision++
	next.UpdatedAt = now
	if err := s.transactions.enqueueRunTx(ctx, tx, &next, api.WorkflowEventKindRunUpdated, ""); err != nil {
		return err
	}
	if err := commit(); err != nil {
		return err
	}
	*run = next
	return nil
}

// AcknowledgeWake stores vars without a new revision, so a command that a person
// sends about the run they see is still accepted.
func (s *State) AcknowledgeWake(ctx context.Context, run *api.WorkflowRun, vars map[string]any) error {
	raw, err := json.Marshal(vars)
	if err != nil {
		return err
	}
	n, err := s.transactions.queries.AcknowledgeWorkflowRunWake(ctx, db.AcknowledgeWorkflowRunWakeParams{
		VarsJson: string(raw), ID: run.ID, Revision: run.Revision,
	})
	if err != nil {
		return err
	}
	if n == 0 {
		return s.transactions.revisionConflict(ctx, run.ID, run.Revision)
	}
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
				return runstate.NotWritten(err)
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
