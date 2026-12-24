package editordoc

import (
	"context"
	"database/sql"
	_ "embed"
	"errors"

	"github.com/lycaon/lycaon/internal/projectsource"
)

// ErrServiceClosed ends a wait for a file when the service closes.
var ErrServiceClosed = errors.New("the editor documents are closed")

// sourceMoves ends a file operation that stopped before it was recorded.
type sourceMoves interface {
	SettleOperation(ctx context.Context, operationID string) error
}

var errMoveUnsettled = errors.New("a move of the file is not settled")

// moveUnsettled names a move its document does not follow yet.
type moveUnsettled struct {
	id, operationID string
	document        *Document
}

func (*moveUnsettled) Error() string   { return errMoveUnsettled.Error() }
func (*moveUnsettled) Unwrap() []error { return []error{errMoveUnsettled, projectsource.ErrSourceBusy} }

// UnfinishedMove is a move that needs a person: a part of it is done, and it can
// neither end nor be taken back until its cause is gone.
type UnfinishedMove struct {
	RootID, Path string
	Cause        error
}

func (e *UnfinishedMove) Error() string { return "the move of " + e.Path + " is not finished" }
func (e *UnfinishedMove) Unwrap() error { return e.Cause }

//go:embed pending_retarget.sql
var pendingRetargetSQL string

func (r externalReconciler) noUnsettledMove(ctx context.Context, d *Document) error {
	move := &moveUnsettled{document: d}
	err := r.s.store.db.QueryRowContext(ctx, pendingRetargetSQL, d.ProjectID, d.BranchID, d.RootID, d.Path, d.Path).Scan(&move.id, &move.operationID)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	return move
}

// settleMove ends a move and lets its documents follow. It waits for a move that
// still runs and finishes one that stopped, as the next start would. The caller
// holds no lock and no file.
func (r externalReconciler) settleMove(ctx context.Context, move *moveUnsettled) error {
	s := r.s
	var cause error
	if s.moves != nil {
		cause = s.moves.SettleOperation(ctx, move.operationID)
	}
	if ctx.Err() != nil || errors.Is(cause, projectsource.ErrSourceBusy) {
		return errors.Join(cause, ctx.Err())
	}
	if err := s.ReconcileRetarget(ctx, move.id); err != nil {
		return err
	}
	var remaining *moveUnsettled
	err := r.noUnsettledMove(ctx, move.document)
	if errors.As(err, &remaining) {
		if remaining.id != move.id {
			return nil
		}
		return &UnfinishedMove{RootID: move.document.RootID, Path: move.document.Path, Cause: cause}
	}
	return err
}
