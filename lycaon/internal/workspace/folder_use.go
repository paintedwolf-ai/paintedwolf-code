package workspace

import (
	"context"
	"path/filepath"
	"sync"

	"golang.org/x/sync/semaphore"
)

// folderUse says how a caller uses the view of a branch folder.
type folderUse int64

const (
	// sharedUse reads or captures an open view. Captures take their turns in the view's publisher.
	sharedUse folderUse = 1
	// soleUse opens, holds still or gives up a view while nobody else uses it.
	soleUse folderUse = 1 << 30
)

// folderGates orders the opening, use and release of each folder's view. They belong to the folder, not
// to its record in branchClaimStates, which settling replaces. A function that holds a gate calls none
// that takes it.
var folderGates sync.Map // branch root -> *semaphore.Weighted

func holdFolder(ctx context.Context, branchRoot string, use folderUse) (leave func(), err error) {
	value, _ := folderGates.LoadOrStore(filepath.Clean(branchRoot), semaphore.NewWeighted(int64(soleUse)))
	gate := value.(*semaphore.Weighted)
	// A canceled caller may still clean up a folder that nobody uses.
	if !gate.TryAcquire(int64(use)) {
		if err := gate.Acquire(ctx, int64(use)); err != nil {
			return nil, err
		}
	}
	return sync.OnceFunc(func() { gate.Release(int64(use)) }), nil
}

// tryHoldFolder takes the folder gate without waiting and returns ErrBranchInUse
// when another caller already holds it.
func tryHoldFolder(branchRoot string, use folderUse) (leave func(), err error) {
	value, _ := folderGates.LoadOrStore(filepath.Clean(branchRoot), semaphore.NewWeighted(int64(soleUse)))
	gate := value.(*semaphore.Weighted)
	if !gate.TryAcquire(int64(use)) {
		return nil, ErrBranchInUse
	}
	return sync.OnceFunc(func() { gate.Release(int64(use)) }), nil
}

// enterFolder holds the folder for use and gives its record, whose view it reopens first if an earlier
// process left the folder. The record is empty for a folder that this process does not know.
func enterFolder(ctx context.Context, branchRoot string, use folderUse) (branchClaimRecord, func(), error) {
	clean := filepath.Clean(branchRoot)
	for hold := use; ; {
		leave, err := holdFolder(ctx, clean, hold)
		if err != nil {
			return branchClaimRecord{}, nil, err
		}
		rec := recordedFolder(clean)
		if rec.closed() && hold == soleUse {
			if _, err := rec.reopen(ctx); err != nil {
				leave()
				return branchClaimRecord{}, nil, err
			}
			rec = recordedFolder(clean)
		}
		if !rec.closed() && hold == use {
			return rec, leave, nil
		}
		leave()
		hold = use
		if rec.closed() {
			hold = soleUse
		}
	}
}

func recordedFolder(root string) branchClaimRecord {
	branchClaimsMu.RLock()
	defer branchClaimsMu.RUnlock()
	return branchClaimStates[root]
}

// closed reports a folder whose view must be reopened before use.
func (rec branchClaimRecord) closed() bool { return rec.layered == nil && rec.reopen != nil }
