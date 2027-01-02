package workspace

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sync"

	"github.com/lycaon/lycaon/internal/layeredfs/adapter"
	"github.com/lycaon/lycaon/internal/layeredfs/recovery"
)

// branchViews are the adapter views that this process prepared, by branch.
type branchViews struct {
	mu     sync.Mutex
	byRoot map[string]branchViewState
}

type branchViewState struct {
	selection WorkspaceStrategySelection
	views     []*adapter.PreparedView
	losses    releaseLosses
	// writers records processes for a mounted view, whose settlement names them.
	writers *recovery.Coordinator
}

func (v *branchViews) recorded(branchRoot string) (branchViewState, bool) {
	v.mu.Lock()
	defer v.mu.Unlock()
	state, ok := v.byRoot[filepath.Clean(branchRoot)]
	return state, ok
}

func (v *branchViews) keep(branchRoot string, state branchViewState) {
	key := filepath.Clean(branchRoot)
	v.mu.Lock()
	defer v.mu.Unlock()
	if v.byRoot == nil {
		v.byRoot = make(map[string]branchViewState)
	}
	v.byRoot[key] = state
	sharedBranchViews.Store(key, state)
}

// forget drops the record of views a claim settlement already released.
func (v *branchViews) forget(branchRoot string) {
	key := filepath.Clean(branchRoot)
	v.mu.Lock()
	defer v.mu.Unlock()
	delete(v.byRoot, key)
	sharedBranchViews.Delete(key)
}

// release releases the adapter views recorded for a branch and names the ones it settled.
// A view that fails stays recorded with its data in custody, and the caller keeps the branch.
func (v *branchViews) release(ctx context.Context, branchRoot string, services *layeredServices, losses *releaseLosses) (map[string]bool, error) {
	st, ok := v.recorded(branchRoot)
	settled := make(map[string]bool, len(st.views))
	if !ok || st.selection.Adapter == nil {
		return settled, nil
	}
	// The binding can still name a view released before a sibling failed.
	for _, receipt := range st.losses {
		settled[receipt.ViewID] = true
	}
	remaining := make([]*adapter.PreparedView, 0, len(st.views))
	var errs []error
	for _, view := range st.views {
		if view == nil {
			continue
		}
		if err := releaseAdapterView(ctx, st.selection.Adapter, view.ViewID, &st.losses); err != nil {
			errs = append(errs, err)
			remaining = append(remaining, view)
			continue
		}
		settled[view.ViewID] = true
		if services != nil {
			if err := services.privateGit.ReleaseView(view.ViewID); err != nil {
				errs = append(errs, err)
			}
		}
	}
	*losses = append(*losses, st.losses...)
	if len(remaining) > 0 {
		st.views = remaining
		v.keep(branchRoot, st)
	} else {
		v.forget(branchRoot)
	}
	return settled, errors.Join(errs...)
}

// releaseJournaled releases the views of a branch that its worker's journal holds.
func (v *branchViews) releaseJournaled(ctx context.Context, coord *recovery.Coordinator, jobID, root string, losses *releaseLosses) error {
	if _, err := coord.LoadWorkerJournal(jobID); err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		return &recovery.RuntimeBlockedError{Report: recovery.WorkerRuntimeReport{
			WorkerID: jobID, Disposition: recovery.RuntimeRefused, Reason: recovery.ReasonInvalidMetadata, Err: err,
		}}
	}
	key := filepath.Clean(root)
	leave, err := holdFolder(ctx, key, soleUse)
	if err != nil {
		return err
	}
	defer leave()
	state, live := v.recorded(key)
	if !live || state.selection.Adapter == nil {
		return nil
	}
	*losses = append(*losses, state.losses...)
	for i, view := range state.views {
		if view == nil {
			continue
		}
		result, err := coord.CancelAndRelease(ctx, recovery.CancelReleaseRequest{
			WorkerID: jobID, ViewID: view.ViewID, View: view, Adapter: state.selection.Adapter,
		})
		if result != nil {
			losses.record(result.ReleaseReceipt)
		}
		if err != nil {
			state.views = state.views[i:]
			state.losses = *losses
			v.keep(key, state)
			return err
		}
	}
	v.forget(key)
	forgetSettledBranchClaim(key)
	return nil
}

// releaseAdapterView releases one view and requires proof it settled. A view the adapter no longer
// holds has nothing left to release.
func releaseAdapterView(ctx context.Context, adp adapter.Adapter, viewID string, losses *releaseLosses) error {
	receipt, err := adp.Release(context.WithoutCancel(ctx), viewID)
	var adapterErr *adapter.AdapterError
	if errors.As(err, &adapterErr) && adapterErr.ReasonCode == adapter.ReasonViewNotFound {
		return nil
	}
	if err != nil {
		return err
	}
	if !receipt.Settled {
		return fmt.Errorf("adapter %s left view %s unsettled: %s", adp.ID(), viewID, receipt.ReasonCode)
	}
	losses.record(receipt)
	return nil
}
