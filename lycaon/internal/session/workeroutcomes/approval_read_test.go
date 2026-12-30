package workeroutcomes_test

import (
	"context"
	"errors"
	"testing"

	"github.com/lycaon/lycaon/internal/session/workeroutcomes"
	"github.com/lycaon/lycaon/internal/workerops"
	"github.com/lycaon/lycaon/internal/workerroster"
	"github.com/lycaon/lycaon/pkg/api"
)

type failedApprovals struct{ err error }

func (a failedApprovals) ListPending(context.Context, string, *api.CheckpointKind) ([]api.CheckpointEvent, error) {
	return nil, a.err
}

func TestUnreadableApprovalWait(t *testing.T) {
	f := newLifecycleFixture(t)
	w := f.createWorker(t, "worker", "child", "implementer", "write", "")
	f.enqueueAndAdmit(t, w, "job", api.WorkerStatusRunning, api.TaskScope{Mode: api.TaskScopeModeWrite}, "", nil)
	failure := errors.New("approval store unavailable")
	reader := workerops.NewReader(f.records, f.tasks, f.decisions, failedApprovals{err: failure})
	if _, err := reader.Read(t.Context(), f.actor, w); !errors.Is(err, failure) {
		t.Errorf("worker admission lost approval failure: %v", err)
	}
	if _, err := reader.ReadBounded(t.Context(), f.actor, w, 0); !errors.Is(err, failure) {
		t.Errorf("bounded history lost approval failure: %v", err)
	}
	board := workerroster.Source{Reader: reader}
	if rows, err := board.Board(t.Context(), f.parentID); !errors.Is(err, failure) || len(rows) != 0 {
		t.Errorf("board returned %v, %v with unreadable approvals", rows, err)
	}
	req := workeroutcomes.ReadParentRequest{
		ProjectID:            f.projectID,
		CoordinatorSessionID: f.parentID,
		WorkerEnabled:        true,
		Ledger:               f.tasks,
		BoundedLedger:        f.tasks.ParentReads,
		Facts:                workeroutcomes.WorkerFactsPort{Records: f.records, ApprovalWait: reader.ApprovalWait},
	}
	for _, route := range []string{"round", "job"} {
		if route == "job" {
			req.Facts.Records = nil
		}
		reading, err := workeroutcomes.ReadParent(t.Context(), req)
		unknown, ok := workeroutcomes.IsReadUnknown(err)
		if !ok || unknown.Kind != workeroutcomes.ReadUnknownReadFailed || !errors.Is(err, failure) || reading.Known || reading.WholeSetWait("").Satisfied {
			t.Errorf("%s read: known=%v, err=%v", route, reading.Known, err)
		}
	}
}
