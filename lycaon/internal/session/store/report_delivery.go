package store

import (
	"context"
	"database/sql"
	"errors"

	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/pkg/api"
)

// CommitReportIdle fences the eligibility read against concurrent session changes.
func CommitReportIdle(ctx context.Context, sessions SessionRepository, sessionID, runID string, guard PromotionVersionGuard, eligible func([]api.Message) (bool, error)) (bool, error) {
	q := db.New(sessions.DB())
	run, err := reportRun(ctx, q, sessionID)
	if err != nil {
		return false, err
	}
	if run.ID != runID || (runID != "" && run.Status != string(api.WorkflowRunStatusRunning)) {
		return false, nil
	}
	seq, err := q.GetSessionTranscriptSeq(ctx, sessionID)
	if err != nil {
		return false, err
	}
	history, err := ReadMessages(ctx, q, sessionID)
	if err != nil {
		return false, err
	}
	ok, err := eligible(history)
	if err != nil || !ok {
		return false, err
	}
	var busy bool
	err = sessions.UpdateSessionWith(ctx, sessionID, func(sess *api.Session) {
		busy = sess.Status == api.SessionStatusBusy
		if busy {
			sess.Status = api.SessionStatusIdle
		}
	}, func(tx *sql.Tx) error {
		qtx := q.WithTx(tx)
		current, err := reportRun(ctx, qtx, sessionID)
		if err != nil {
			return err
		}
		latest, err := qtx.GetSessionTranscriptSeq(ctx, sessionID)
		if err != nil {
			return err
		}
		if !busy || current.ID != run.ID || current.Status != run.Status || current.Revision != run.Revision || latest != seq {
			return ErrStalePromotionVersion
		}
		return verifyPromotionVersionsTx(ctx, qtx, sessionID, guard)
	})
	if errors.Is(err, ErrStalePromotionVersion) {
		return false, nil
	}
	return err == nil, err
}

func reportRun(ctx context.Context, q *db.Queries, sessionID string) (db.WorkflowRuns, error) {
	run, err := q.ActiveWorkflowRunBySession(ctx, sessionID)
	if errors.Is(err, sql.ErrNoRows) {
		return db.WorkflowRuns{}, nil
	}
	return run, err
}
