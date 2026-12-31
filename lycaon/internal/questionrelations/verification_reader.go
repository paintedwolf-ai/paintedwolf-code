package questionrelations

import (
	"cmp"
	"context"
	"errors"

	"github.com/lycaon/lycaon/internal/invocation"
	"github.com/lycaon/lycaon/internal/progress"
	"github.com/lycaon/lycaon/internal/questionledgers"
	"github.com/lycaon/lycaon/internal/recordrelations"
	"github.com/lycaon/lycaon/pkg/api"
)

// readVerificationTasks lists every run of the session's checks, those of
// replaced checks and removed items included.
func readVerificationTasks(ctx context.Context, rc ReaderContext, sessionID, id, activeEpoch, permScope string) ([]recordrelations.TasksRow, error) {
	var out []recordrelations.TasksRow
	now := rc.nowUTC()
	err := eachVerification(ctx, rc, sessionID, id, func(run invocation.VerificationRun) error {
		task, err := run.Task()
		if err != nil {
			return err
		}
		started, settled, err := readTaskBounds(ctx, rc, run.VerificationID, activeEpoch, permScope, task.State)
		if err != nil {
			return err
		}
		row := recordrelations.TasksRow{
			Id: run.VerificationID, Kind: progress.VerificationTask,
			State: string(task.State), SubState: optString(task.SubState), Outcome: optString(string(task.Outcome)),
			StartedSeq: started, SettledSeq: settled,
		}
		if task.State == questionledgers.TaskRunning {
			row.RunningMs = new(max(int64(0), now.Sub(run.StartedAt).Milliseconds()))
		}
		out = append(out, row)
		return nil
	})
	return out, err
}

// ReadVerificationDetails reads what each finished run of a check observed and
// whether that still describes the same content.
func ReadVerificationDetails(ctx context.Context, rc ReaderContext, req recordrelations.Request) ([]recordrelations.VerificationDetailsRow, error) {
	if rc.Tx == nil {
		return nil, errors.New("questionrelations: read transaction required")
	}
	sessionID := rc.sessionID()
	if sessionID == "" || !rc.Reach.AllowedKind(recordrelations.SessionKind) {
		return nil, nil
	}
	var out []recordrelations.VerificationDetailsRow
	err := eachVerification(ctx, rc, sessionID, stringFilter(req, "id"), func(run invocation.VerificationRun) error {
		if run.Running() {
			return nil
		}
		row, err := verificationDetails(ctx, rc, run)
		if err != nil {
			return err
		}
		out = append(out, row)
		return nil
	})
	return out, err
}

func verificationDetails(ctx context.Context, rc ReaderContext, run invocation.VerificationRun) (recordrelations.VerificationDetailsRow, error) {
	row := recordrelations.VerificationDetailsRow{
		Id: run.VerificationID, CheckId: int64(run.CheckID), RowUntrusted: true, //nolint:gosec // G115 — the store counts in int64.
	}
	if run.Start != nil {
		row.ToolCallId, row.Disposition = optString(run.Start.ToolCallID), optString(string(run.Start.Disposition))
	}
	if settled, ok := run.Outcome(); ok {
		row.RefusalCode = optString(settled.RefusalCode)
		row.ReceiptId = optString(settled.ChildReceiptID)
		if settled.ExitCode != nil {
			row.ExitStatus = new(int64(*settled.ExitCode))
		}
		if settled.ExecutionState != api.VerificationExecutionStateUnknown {
			row.Executed = optBool(new(settled.ExecutionState == api.VerificationExecutionStateExecuted))
		}
	}
	if run.Attempt == nil {
		return row, nil
	}
	same, err := run.Attempt.SameContent(ctx, rc.Content)
	if err != nil {
		return row, err
	}
	observed, decision := run.Attempt.Observation, run.Attempt.Decision
	row.ReceiptId, row.Method, row.Executed = optString(observed.ReceiptID), optString(string(observed.Method)), optBool(&observed.Executed)
	row.Observed, row.Note = optString(observed.Observed), optString(observed.InspectionNote)
	row.RefusalCode = cmp.Or(row.RefusalCode, optString(observed.RefusalCode))
	row.Decision, row.Reason, row.SameContent = optString(string(decision.Status)), optString(decision.Reason), optBool(same)
	if observed.Count > 0 {
		row.Count = new(int64(observed.Count))
	}
	return row, nil
}

func eachVerification(ctx context.Context, rc ReaderContext, sessionID, id string, visit func(invocation.VerificationRun) error) error {
	runs, err := invocation.VerificationRuns(ctx, rc.Tx, sessionID)
	if err != nil {
		return err
	}
	for _, run := range runs {
		if id != "" && id != run.VerificationID {
			continue
		}
		if err := visit(run); err != nil {
			return err
		}
	}
	return nil
}
