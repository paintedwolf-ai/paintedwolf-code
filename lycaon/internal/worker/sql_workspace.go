package worker

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"time"

	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/questionledgers"
	sessionstore "github.com/lycaon/lycaon/internal/session/store"
	"github.com/lycaon/lycaon/internal/timelayout"
	"github.com/lycaon/lycaon/internal/workerplacement"
	"github.com/lycaon/lycaon/internal/workspace"
	"github.com/lycaon/lycaon/internal/workspacebaseline"
)

// SetChildSessionID records the child session for transcript drill-down and
// binds its task start watermark in the same committing transaction.
func (s *SQLStore) SetChildSessionID(ctx context.Context, jobID, childSessionID string) error {
	jobID = strings.TrimSpace(jobID)
	childSessionID = strings.TrimSpace(childSessionID)
	if jobID == "" || childSessionID == "" {
		return fmt.Errorf("job_id and child_session_id required")
	}
	return s.inTx(ctx, func(q *db.Queries, tx *sql.Tx) error {
		if err := bindChatTx(ctx, tx, q, jobID, childSessionID); err != nil {
			return err
		}
		return s.emitJobTx(ctx, tx, jobID)
	})
}

func bindChatTx(ctx context.Context, tx *sql.Tx, q *db.Queries, jobID, chatID string) error {
	if err := q.SetWorkerJobChildSession(ctx, db.SetWorkerJobChildSessionParams{ChildSessionID: db.NullString(chatID), ID: jobID}); err != nil {
		return err
	}
	if _, err := q.BindWorkerChildByJob(ctx, db.BindWorkerChildByJobParams{
		ChildSessionID: db.NullString(chatID), UpdatedAt: timelayout.Format(time.Now().UTC()), JobID: jobID,
	}); err != nil {
		return err
	}
	return questionledgers.RecordTaskStartedTx(ctx, tx, "worker", jobID)
}

// bindInterruptedChatTx gives a job that ends the chat that an interrupted start stored for it.
func bindInterruptedChatTx(ctx context.Context, tx *sql.Tx, q *db.Queries, jobID string) error {
	chatID := sessionstore.WorkerChatID(jobID)
	unbound, err := q.JobHasUnboundChat(ctx, db.JobHasUnboundChatParams{JobID: jobID, ChatID: chatID})
	if err != nil || unbound == 0 {
		return err
	}
	return bindChatTx(ctx, tx, q, jobID, chatID)
}

// errRoundStartUnread leaves a round without its folder, so another attempt can
// bind both.
var errRoundStartUnread = errors.New("the state a worker round starts from could not be recorded")

// SetWorkerWorkspace binds one branch snapshot and its exact baseline.
func (s *SQLStore) SetWorkerWorkspace(ctx context.Context, jobID, root, baselinePath string) (bool, error) {
	jobID = strings.TrimSpace(jobID)
	root = strings.TrimSpace(root)
	baselinePath = strings.TrimSpace(baselinePath)
	if jobID == "" || root == "" {
		return false, nil
	}
	if baselinePath == "" {
		checkpoints, err := workspace.BranchUsesCheckpoints(root)
		if err != nil || !checkpoints {
			return false, err
		}
	}
	baselineID, relpath, err := s.workspaceIdentity(root, baselinePath)
	if err != nil {
		return false, err
	}
	var start sql.NullString
	if baselinePath == "" {
		if _, err := s.queries.GetWorkerRoundByJob(ctx, jobID); err == nil {
			stateRoot, err := s.jobs.DataDir()
			if err != nil {
				return false, err
			}
			id, err := workspace.RoundStart(ctx, stateRoot, root)
			if err != nil {
				return false, fmt.Errorf("%w: %w", errRoundStartUnread, err)
			}
			start = sql.NullString{String: id, Valid: true}
		} else if !db.IsNoRows(err) {
			return false, err
		}
	} else {
		// A captured baseline already names the exact bytes at binding.
		start.Valid = true
	}
	var won bool
	err = s.inTx(ctx, func(q *db.Queries, tx *sql.Tx) error {
		if err := q.BindWorkerRoundStart(ctx, db.BindWorkerRoundStartParams{JobID: jobID, StartCheckpointID: start, PreparationRef: root}); err != nil {
			return err
		}
		rows, err := q.SetWorkerJobWorkspace(ctx, db.SetWorkerJobWorkspaceParams{
			WorkspaceRelpath:    db.NullString(relpath),
			WorkspaceBaselineID: db.NullString(baselineID),
			ID:                  jobID,
		})
		if err != nil {
			return err
		}
		if rows == 0 {
			return nil
		}
		won = true
		if start.Valid && start.String != "" {
			if err := s.saveWorkspaceChangesTx(ctx, tx, jobID, root); err != nil {
				return err
			}
		}
		return s.jobs.EnqueueJobEventTx(ctx, tx, s.outbox, jobID)
	})
	if err == nil && won {
		s.notify()
	}
	return won, err
}

// PendingOverlay is a completed job whose overlay awaits promotion.
type LandableOverlay struct {
	JobID string
	// ParentSessionID is the session that dispatched the job.
	ParentSessionID string
}

// ListLandableOverlays returns finished write jobs whose overlays can still be
// landed (including shelved results), oldest first.
func (s *SQLStore) ListLandableOverlays(ctx context.Context) ([]LandableOverlay, error) {
	rows, err := s.queries.ListLandableOverlayWorkerJobs(ctx)
	if err != nil {
		return nil, err
	}
	out := make([]LandableOverlay, 0, len(rows))
	for _, row := range rows {
		out = append(out, LandableOverlay{JobID: row.ID, ParentSessionID: strings.TrimSpace(row.ParentSessionID.String)})
	}
	return out, nil
}

// workspaceIdentity maps a branch and its baseline to their stored addresses.
func (s *SQLStore) workspaceIdentity(root, baseline string) (string, string, error) {
	dataDir, err := s.jobs.DataDir()
	if err != nil {
		return "", "", err
	}
	// A branch captured by checkpoint records no baseline.
	id := ""
	if strings.TrimSpace(baseline) != "" {
		id, err = workspacebaseline.ID(baseline)
		if err != nil {
			return "", "", err
		}
		resolved, err := workspacebaseline.Path(dataDir, id)
		if err != nil {
			return "", "", err
		}
		if filepath.Clean(baseline) != resolved {
			return "", "", fmt.Errorf("worker baseline is outside the active installation")
		}
	}
	rel, ok, err := workerplacement.LogicalFromPhysical(dataDir, root)
	if err != nil {
		return "", "", err
	}
	if !ok {
		return "", "", fmt.Errorf("worker branch is outside the active installation")
	}
	return id, rel, nil
}
