package questionrelations

import (
	"context"
	"database/sql"
	"errors"
	"fmt"

	"github.com/lycaon/lycaon/internal/questionledgers"
	"github.com/lycaon/lycaon/internal/recordrelations"
	workflowdef "github.com/lycaon/lycaon/internal/workflow/definition"
	"github.com/lycaon/lycaon/internal/workflow/runstate"
	"github.com/lycaon/lycaon/pkg/api"
)

// WorkflowFacts reads a session's workflow runs.
type WorkflowFacts struct {
	// Runs returns every run of the session, child runs included, as tx sees them.
	Runs func(ctx context.Context, tx *sql.Tx, sessionID string) ([]api.WorkflowRun, error)
	// Manifest returns the definition a run follows. It fails with
	// runstate.WorkflowVersionUnavailableError when that version is gone.
	Manifest func(ctx context.Context, run *api.WorkflowRun) (workflowdef.Manifest, error)
}

// readWorkflowRuns returns the runs of the reader's own chat, or the one named
// by id. A worker follows its coordinator's run without owning it, so it has none.
func readWorkflowRuns(ctx context.Context, rc ReaderContext, id string) ([]api.WorkflowRun, error) {
	if rc.Tx == nil {
		return nil, errors.New("questionrelations: read transaction required")
	}
	if rc.isWorker() || rc.sessionID() == "" || !rc.canReadKind(recordrelations.SessionKind) {
		return nil, nil
	}
	if rc.Workflows.Runs == nil {
		return nil, fmt.Errorf("%w: workflow runs", ErrGuardUnavailable)
	}
	runs, err := rc.Workflows.Runs(ctx, rc.Tx, rc.sessionID())
	if err != nil {
		return nil, fmt.Errorf("read workflow runs: %w", err)
	}
	if id == "" {
		return runs, nil
	}
	for _, run := range runs {
		if run.ID == id {
			return []api.WorkflowRun{run}, nil
		}
	}
	return nil, nil
}

func readWorkflowRunTasks(ctx context.Context, rc ReaderContext, id, activeEpoch, permScope string) ([]recordrelations.TasksRow, error) {
	runs, err := readWorkflowRuns(ctx, rc, id)
	if err != nil {
		return nil, err
	}
	now := rc.nowUTC()
	out := make([]recordrelations.TasksRow, 0, len(runs))
	for _, run := range runs {
		mapped, err := questionledgers.MapWorkflowRunStatus(run.Status)
		if err != nil {
			return nil, fmt.Errorf("map status of workflow run %s: %w", run.ID, err)
		}
		startedSeq, settledSeq, err := readTaskBounds(ctx, rc, run.ID, activeEpoch, permScope, mapped.State)
		if err != nil {
			return nil, err
		}
		row := recordrelations.TasksRow{
			Id:         run.ID,
			Kind:       questionledgers.TaskKindWorkflowRun,
			State:      string(mapped.State),
			SubState:   optString(mapped.SubState),
			Outcome:    optString(string(mapped.Outcome)),
			StartedSeq: startedSeq,
			SettledSeq: settledSeq,
		}
		if mapped.State == questionledgers.TaskRunning && !run.CreatedAt.IsZero() {
			ms := max(int64(0), now.Sub(run.CreatedAt.UTC()).Milliseconds())
			row.RunningMs = &ms
		}
		out = append(out, row)
	}
	return out, nil
}

// ReadWorkflowRunDetails computes workflow_run_details rows inside rc.Tx.
func ReadWorkflowRunDetails(ctx context.Context, rc ReaderContext, req recordrelations.Request) ([]recordrelations.WorkflowRunDetailsRow, error) {
	runs, err := readWorkflowRuns(ctx, rc, stringFilter(req, "id"))
	if err != nil {
		return nil, err
	}
	out := make([]recordrelations.WorkflowRunDetailsRow, 0, len(runs))
	for _, run := range runs {
		row := recordrelations.WorkflowRunDetailsRow{
			Id:              run.ID,
			WorkflowId:      run.WorkflowID,
			WorkflowVersion: run.WorkflowVersion,
			CurrentPhase:    optString(run.CurrentPhase),
			ParentRunId:     run.ParentRunID,
			Revision:        run.Revision,
			PauseReason:     optString(run.PauseReason),
			AttachPolicy:    optString(run.AttachPolicy),
			BlueprintPath:   optString(run.BlueprintPath),
			StartMessageId:  optString(run.StartMessageID),
			EndMessageId:    optString(run.EndMessageID),
		}
		if run.Failure != nil {
			row.FailureCode = optString(run.Failure.Code)
			row.FailurePhase = optString(run.Failure.Phase)
			row.FailureStage = optString(run.Failure.Stage)
			row.FailureRetryable = new(boolInt(run.Failure.Retryable))
			row.FailureMessage = optString(run.Failure.Message)
		}
		row.RowUntrusted = row.PauseReason != nil || row.FailureMessage != nil
		out = append(out, row)
	}
	return out, nil
}

// ReadWorkflowPhases computes workflow_phases rows inside rc.Tx. A run whose
// workflow version is no longer installed is reported as a gap.
func ReadWorkflowPhases(ctx context.Context, rc ReaderContext, req recordrelations.Request) ([]recordrelations.WorkflowPhasesRow, []recordrelations.Incomplete, error) {
	runs, err := readWorkflowRuns(ctx, rc, stringFilter(req, "run_id"))
	if err != nil || len(runs) == 0 {
		return nil, nil, err
	}
	if rc.Workflows.Manifest == nil {
		return nil, nil, fmt.Errorf("%w: workflow definitions", ErrGuardUnavailable)
	}
	var out []recordrelations.WorkflowPhasesRow
	var gaps []recordrelations.Incomplete
	for _, run := range runs {
		manifest, err := rc.Workflows.Manifest(ctx, &run)
		if _, gone := errors.AsType[*runstate.WorkflowVersionUnavailableError](err); gone {
			gaps = append(gaps, recordrelations.Incomplete{
				Reason: recordrelations.ReasonUnrecordedHistory, Subject: run.ID, Count: 1,
			})
			continue
		}
		if err != nil {
			return nil, nil, fmt.Errorf("read workflow of run %s: %w", run.ID, err)
		}
		for i, phase := range manifest.PhaseDefs {
			row := recordrelations.WorkflowPhasesRow{
				RunId:                 run.ID,
				PhaseId:               phase.ID,
				Ordinal:               int64(i + 1),
				IsCurrent:             boolInt(phase.ID == run.CurrentPhase),
				Terminal:              boolInt(phase.Terminal),
				HumanApproval:         boolInt(phase.HumanApproval != nil),
				AdvancesAutomatically: boolInt(workflowdef.PhaseHostPhaseAdvance(manifest, phase.ID)),
			}
			if next, ok := manifest.ResolveAdvanceTargetForRun(&run, phase.ID); ok && !phase.Terminal {
				row.NextPhase = optString(next)
			}
			out = append(out, row)
		}
	}
	return out, gaps, nil
}

func boolInt(v bool) int64 {
	if v {
		return 1
	}
	return 0
}
