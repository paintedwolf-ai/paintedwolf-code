package questionrelations

import (
	"context"
	"errors"

	"github.com/lycaon/lycaon/internal/progress"
	"github.com/lycaon/lycaon/internal/recordrelations"
)

const verificationTask = "verification"

// readVerificationTasks lists every recorded run of the session's checks, those
// of replaced checks and removed items included. The place of a run in the
// event sequence is not recorded, so its bounds read NULL.
func readVerificationTasks(ctx context.Context, rc ReaderContext, sessionID, id string) ([]recordrelations.TasksRow, error) {
	var out []recordrelations.TasksRow
	err := eachVerification(ctx, rc, sessionID, id, func(_ progress.Check, attempt progress.VerificationAttempt) error {
		task, err := attempt.Task()
		if err != nil {
			return err
		}
		out = append(out, recordrelations.TasksRow{
			Id: attempt.VerificationID(), Kind: verificationTask,
			State: string(task.State), SubState: optString(task.SubState), Outcome: optString(string(task.Outcome)),
		})
		return nil
	})
	return out, err
}

// ReadVerificationDetails reads what each verification task observed and whether
// that still describes the same content.
func ReadVerificationDetails(ctx context.Context, rc ReaderContext, req recordrelations.Request) ([]recordrelations.VerificationDetailsRow, error) {
	if rc.Tx == nil {
		return nil, errors.New("questionrelations: read transaction required")
	}
	sessionID := rc.sessionID()
	if sessionID == "" || !rc.canReadKind(recordrelations.SessionKind) {
		return nil, nil
	}
	var out []recordrelations.VerificationDetailsRow
	err := eachVerification(ctx, rc, sessionID, stringFilter(req, "id"), func(check progress.Check, attempt progress.VerificationAttempt) error {
		same, err := attempt.SameContent(ctx, rc.Content)
		if err != nil {
			return err
		}
		observed := attempt.Observation
		row := recordrelations.VerificationDetailsRow{
			Id: attempt.VerificationID(), CheckId: int64(check.Record.CheckID), //nolint:gosec // G115 — the store counts in int64.
			ReceiptId: observed.ReceiptID, Method: string(observed.Method), Executed: *optBool(&observed.Executed),
			Observed: optString(observed.Observed), Decision: string(attempt.Decision.Status), Reason: optString(attempt.Decision.Reason),
			RefusalCode: optString(observed.RefusalCode), Note: optString(observed.InspectionNote), SameContent: optBool(same),
			RowUntrusted: true,
		}
		if observed.Count > 0 {
			count := int64(observed.Count)
			row.Count = &count
		}
		out = append(out, row)
		return nil
	})
	return out, err
}

func eachVerification(ctx context.Context, rc ReaderContext, sessionID, id string, visit func(progress.Check, progress.VerificationAttempt) error) error {
	checks, err := progress.ChecksTx(ctx, rc.Tx, sessionID)
	if err != nil {
		return err
	}
	for _, check := range checks {
		for _, attempt := range check.Record.History {
			if id != "" && id != attempt.VerificationID() {
				continue
			}
			if err := visit(check, attempt); err != nil {
				return err
			}
		}
	}
	return nil
}
