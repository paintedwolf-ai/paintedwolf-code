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

// errDocumentMoved refuses a document that was read before its file moved.
var errDocumentMoved = fmt.Errorf("the file of the document has moved: %w", projectsource.ErrSourceBusy)

// moveUnsettled refuses a document whose file an unrecorded operation moves. The
// change goes on once settleMove has ended that operation.
type moveUnsettled struct{ document *Document }

func (e *moveUnsettled) Error() string { return e.Unwrap().Error() }
func (e *moveUnsettled) Unwrap() error {
	return &projectsource.UnfinishedOperationError{Path: e.document.Path}
}

// settleMove ends the operation, which takes its documents along. The caller
// holds no lock and no file.
func (r externalReconciler) settleMove(ctx context.Context, move *moveUnsettled) error {
	d := move.document
	p, err := r.s.projectBranch(ctx, d.ProjectID, d.BranchID)
	if err != nil {
		return err
	}
	_, err = r.s.settlePlace(ctx, p, d.RootID, d.Path)
	return err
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
