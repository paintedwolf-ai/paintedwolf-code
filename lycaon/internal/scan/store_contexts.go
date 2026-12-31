package scan

import (
	"context"
	"database/sql"
	"fmt"
	"strings"
	"time"

	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/owedresults"
	"github.com/lycaon/lycaon/internal/questionledgers"
	"github.com/lycaon/lycaon/internal/timelayout"
	"github.com/lycaon/lycaon/pkg/api"
)

// BindContexts records the contexts using reusable evidence.
func (s *RunStore) BindContexts(ctx context.Context, id, assessmentID, workflowRunID, sessionID string) (*api.CodeScan, error) {
	if s == nil {
		return nil, fmt.Errorf("scan store not configured")
	}
	id = strings.TrimSpace(id)
	assessmentID = strings.TrimSpace(assessmentID)
	workflowRunID = strings.TrimSpace(workflowRunID)
	sessionID = strings.TrimSpace(sessionID)
	if id == "" || (assessmentID == "" && workflowRunID == "" && sessionID == "") {
		return nil, fmt.Errorf("bind scan contexts requires id and an assessment, workflow, or session")
	}
	err := s.tx.inTx(ctx, func(qtx *db.Queries, tx *sql.Tx) error {
		if _, err := qtx.GetCodeScan(ctx, id); err != nil {
			if db.IsNoRows(err) {
				return fmt.Errorf("scan %s not found", id)
			}
			return err
		}
		changed, err := bindScanContextsTx(ctx, qtx, tx, id, assessmentID, workflowRunID, sessionID, time.Now().UTC())
		if err != nil {
			return err
		}
		if !changed {
			return nil
		}
		return s.tx.emitScanTx(ctx, tx, id)
	})
	if err != nil {
		return nil, err
	}
	row, err := s.reads.Get(ctx, id)
	if err != nil {
		return nil, err
	}
	if row == nil {
		return nil, fmt.Errorf("scan %s not found", id)
	}
	row.AssessmentID = assessmentID
	row.WorkflowRunID = workflowRunID
	row.SessionID = sessionID
	return row, nil
}

// TerminalWorkflowBinding identifies one workflow refresh awaiting delivery.
type TerminalWorkflowBinding struct {
	WorkflowRunID string
	ScanID        string
}

// PendingTerminalWorkflowBindings lists unacknowledged terminal deliveries.
func (s *RunStore) PendingTerminalWorkflowBindings(ctx context.Context, scanID string, limit int) ([]TerminalWorkflowBinding, error) {
	if s == nil || s.tx.db == nil {
		return nil, nil
	}
	if limit <= 0 {
		limit = 256
	}
	rows, err := s.tx.queries.ListPendingTerminalWorkflowScanBindings(ctx, db.ListPendingTerminalWorkflowScanBindingsParams{
		ScanID: strings.TrimSpace(scanID), BindingLimit: int64(limit),
	})
	if err != nil {
		return nil, err
	}
	out := make([]TerminalWorkflowBinding, len(rows))
	for i := range rows {
		out[i] = TerminalWorkflowBinding{WorkflowRunID: rows[i].WorkflowRunID, ScanID: rows[i].ScanID}
	}
	return out, nil
}

// BindWorkflowRun binds an existing scan to a workflow run, so the run's
// inventory and coverage include it.
func (s *RunStore) BindWorkflowRun(ctx context.Context, scanID, workflowRunID string) error {
	if s == nil || s.tx.db == nil {
		return fmt.Errorf("scan store not configured")
	}
	return s.tx.inTx(ctx, func(qtx *db.Queries, tx *sql.Tx) error {
		changed, err := bindScanContextsTx(ctx, qtx, tx, strings.TrimSpace(scanID), "", workflowRunID, "", time.Now().UTC())
		if err != nil || !changed {
			return err
		}
		return s.tx.emitScanTx(ctx, tx, strings.TrimSpace(scanID))
	})
}

// MarkWorkflowTerminalNotified acknowledges a terminal delivery.
func (s *RunStore) MarkWorkflowTerminalNotified(ctx context.Context, scanID, workflowRunID string) error {
	if s == nil || s.tx.db == nil {
		return fmt.Errorf("scan store not configured")
	}
	return s.tx.queries.MarkWorkflowScanTerminalNotified(ctx, db.MarkWorkflowScanTerminalNotifiedParams{
		TerminalNotifiedAt: db.NullString(timelayout.Format(time.Now().UTC())),
		WorkflowRunID:      strings.TrimSpace(workflowRunID), ScanID: strings.TrimSpace(scanID),
	})
}

func bindScanContextsTx(ctx context.Context, qtx *db.Queries, tx *sql.Tx, scanID, assessmentID, workflowRunID, sessionID string, at time.Time) (bool, error) {
	createdAt := timelayout.Format(at)
	changed := false
	if assessmentID = strings.TrimSpace(assessmentID); assessmentID != "" {
		rows, err := qtx.BindScanAssessment(ctx, db.BindScanAssessmentParams{
			AssessmentID: assessmentID, ScanID: scanID, CreatedAt: createdAt,
		})
		if err != nil {
			return false, err
		}
		changed = rows > 0
		passBound, err := bindFullPassRequestersTx(ctx, qtx, tx, assessmentID, scanID, at)
		if err != nil {
			return false, err
		}
		changed = changed || passBound
	}
	bound, err := bindScanRecipientsTx(ctx, qtx, tx, scanID, workflowRunID, sessionID, createdAt)
	return changed || bound, err
}

func bindScanRecipientsTx(ctx context.Context, qtx *db.Queries, tx *sql.Tx, scanID, workflowRunID, sessionID, createdAt string) (bool, error) {
	changed := false
	if workflowRunID = strings.TrimSpace(workflowRunID); workflowRunID != "" {
		rows, err := qtx.BindScanWorkflowRun(ctx, db.BindScanWorkflowRunParams{
			WorkflowRunID: workflowRunID, ScanID: scanID, CreatedAt: createdAt,
		})
		if err != nil {
			return false, err
		}
		changed = changed || rows > 0
	}
	if sessionID = strings.TrimSpace(sessionID); sessionID != "" {
		rows, err := qtx.BindScanSession(ctx, db.BindScanSessionParams{
			SessionID: sessionID, ScanID: scanID, CreatedAt: createdAt,
		})
		if err != nil {
			return false, err
		}
		if rows > 0 {
			// A scan that already ended has no transition of its own left.
			scan, err := qtx.GetCodeScan(ctx, scanID)
			if err != nil {
				return false, err
			}
			if StatusTerminal(api.CodeScanStatus(scan.Status)) {
				if err := owedresults.OpenTx(ctx, tx, sessionID, owedresults.Occurrence{
					Kind: owedresults.KindScan, SourceID: scanID,
				}, time.Now().UTC()); err != nil {
					return false, err
				}
			}
			if err := joinScanTaskTx(ctx, tx, scanID, sessionID); err != nil {
				return false, err
			}
		}
		changed = changed || rows > 0
	}
	return changed, nil
}

func attachTransferredScanAudienceTx(ctx context.Context, qtx *db.Queries, tx *sql.Tx, scanID string) error {
	sessions, err := qtx.ListScanSessionIDs(ctx, scanID)
	if err != nil {
		return err
	}
	for _, sid := range sessions {
		if err := joinScanTaskTx(ctx, tx, scanID, sid); err != nil {
			return err
		}
	}
	return nil
}

// joinScanTaskTx records where the scan starts for a session bound to it late,
// then attaches the completion another session's binding already recorded, so
// the completion falls inside the task's bounds.
func joinScanTaskTx(ctx context.Context, tx *sql.Tx, scanID, sessionID string) error {
	if err := questionledgers.RecordTaskStartedTx(ctx, tx, "scan", scanID); err != nil {
		return err
	}
	_, err := questionledgers.AttachScanAudienceTx(ctx, tx, scanID, sessionID)
	return err
}

func bindFullPassRequestersTx(ctx context.Context, qtx *db.Queries, tx *sql.Tx, passID, scanID string, at time.Time) (bool, error) {
	sessions, err := qtx.ListFullPassSessions(ctx, passID)
	if err != nil {
		return false, err
	}
	workflowRuns, err := qtx.ListFullPassWorkflowRuns(ctx, passID)
	if err != nil {
		return false, err
	}
	createdAt := timelayout.Format(at)
	changed := false
	for _, sessionID := range sessions {
		bound, err := bindScanRecipientsTx(ctx, qtx, tx, scanID, "", sessionID, createdAt)
		if err != nil {
			return false, err
		}
		changed = changed || bound
	}
	for _, workflowRunID := range workflowRuns {
		bound, err := bindScanRecipientsTx(ctx, qtx, tx, scanID, workflowRunID, "", createdAt)
		if err != nil {
			return false, err
		}
		changed = changed || bound
	}
	return changed, nil
}
