package editordoc

import (
	"context"
	"errors"
	"fmt"
	"sync"

	"github.com/lycaon/lycaon/internal/projectsource"
)

// ErrServiceClosed ends a wait for a file when the service closes.
var ErrServiceClosed = errors.New("the editor documents are closed")

var errMoveUnsettled = errors.New("a move of the file is not settled")

// errDocumentMoved refuses a document that was read before its file moved.
var errDocumentMoved = fmt.Errorf("the file of the document has moved: %w", projectsource.ErrSourceBusy)

// moveUnsettled names an operation that moves the document's file and is not
// recorded yet.
type moveUnsettled struct {
	operationID string
	document    *Document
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

// settleMove ends a move, which takes its documents along. It waits for a move
// that still runs and finishes one that stopped, as the next start would. The
// caller holds no lock and no file.
func (r externalReconciler) settleMove(ctx context.Context, move *moveUnsettled) error {
	operations, d := r.s.operations, move.document
	cause := operations.SettleOperation(ctx, move.operationID)
	if ctx.Err() != nil || errors.Is(cause, projectsource.ErrSourceBusy) {
		return errors.Join(cause, ctx.Err())
	}
	remaining, err := operations.UnsettledOperation(ctx, d.ProjectID, d.BranchID, d.RootID, d.Path)
	if err != nil {
		return err
	}
	if remaining == move.operationID {
		return &UnfinishedMove{RootID: d.RootID, Path: d.Path, Cause: cause}
	}
	return nil
}

// followedMoves holds the revisions at which a document only followed its file.
type followedMoves struct {
	mu        sync.Mutex
	revisions map[string]map[int64]bool
}

func (f *followedMoves) add(documentID string, revision int64) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.revisions == nil {
		f.revisions = make(map[string]map[int64]bool)
	}
	if f.revisions[documentID] == nil {
		f.revisions[documentID] = make(map[int64]bool)
	}
	f.revisions[documentID][revision] = true
}

func (f *followedMoves) at(documentID string, revision int64) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.revisions[documentID][revision]
}

func (f *followedMoves) forget(documentIDs []string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, id := range documentIDs {
		delete(f.revisions, id)
	}
}
