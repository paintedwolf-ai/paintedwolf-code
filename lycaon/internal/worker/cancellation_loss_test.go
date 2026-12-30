package worker

import (
	"context"
	"errors"
	"os"
	"testing"

	"github.com/lycaon/lycaon/internal/layeredfs/adapter"
	"github.com/lycaon/lycaon/internal/layeredfs/adapter/adaptertest"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/pkg/api"
)

type cancelLossMount struct {
	*adaptertest.Mounted
	released string
}

func (a *cancelLossMount) Release(ctx context.Context, id string) (adapter.ReleaseReceipt, error) {
	receipt, err := a.Mounted.Release(ctx, id)
	if err == nil && receipt.Settled {
		a.released = id
		receipt.Diagnostic = "root primary lost unstable writes: disk full"
		receipt.LostWrites = []string{receipt.Diagnostic}
	}
	return receipt, err
}

func TestCancelReportsWriteLossAfterSettlingMountedWorker(t *testing.T) {
	selector := fixtureMountedSelector()
	mount := &cancelLossMount{Mounted: selector.LinuxAdapter.(*adaptertest.Mounted)}
	selector.LinuxAdapter = mount
	f := newLayeredWorkerFixture(t, selector)
	task := f.claim(t)
	view := requireMountedView(t, selector, task.WorkspaceRoot)
	won, err := f.queue.RequestCancellation(t.Context(), task.ID)
	if err != nil || !won {
		t.Fatalf("request cancellation: won=%v err=%v", won, err)
	}
	result := &api.WorkerResult{Status: string(api.WorkerStatusCanceled)}
	err = f.queue.FinishCanceled(t.Context(), task.ID, "", result)
	got, ok := f.queue.reads.Get(task.ID)
	if !ok || got.Status != api.WorkerStatusCanceled || got.WorkspaceRoot != "" || mount.released != view.ViewID || mount.IsViewActive(view.ViewID) {
		t.Fatalf("canceled worker=%+v released=%q err=%v", got, mount.released, err)
	}
	if _, statErr := os.Stat(task.WorkspaceRoot); !errors.Is(statErr, os.ErrNotExist) {
		t.Fatalf("cancellation kept an unchanged worker folder: %v", statErr)
	}
	testutil.FailErr(t, "repeat settled cancellation", f.queue.FinishCanceled(t.Context(), task.ID, "", result))
	var loss *adapter.ReleaseWriteLossError
	if !errors.As(err, &loss) || loss.ViewID != view.ViewID || loss.AdapterID != mount.ID() || len(loss.Details) != 1 {
		t.Fatalf("settled cancellation write loss = %v", err)
	}
}
