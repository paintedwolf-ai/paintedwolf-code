package worker

import (
	"context"
	"errors"
	"testing"

	"github.com/lycaon/lycaon/internal/bootrecovery"
	"github.com/lycaon/lycaon/internal/layeredfs/recovery"
	"github.com/lycaon/lycaon/internal/testdbfixture"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
)

type reportedViews []recovery.WorkerRuntimeReport

func (r reportedViews) RecoverWorkerViews(context.Context) ([]recovery.WorkerRuntimeReport, error) {
	return r, nil
}

func TestStartSettlesTheWorkersBesideADamagedOne(t *testing.T) {
	sqlDB := testdbfixture.Open(t, "store.db")
	queue := NewSQLServices(sqlDB, 8).Queue
	var views reportedViews
	for job, folder := range map[string]string{"a-damaged": "damaged", "b-shared": "shared", "c-shared": "shared", "d-healthy": "healthy"} {
		testdbseed.InsertWorkerJob(t, sqlDB, job, job+"-worker")
		_, err := sqlDB.ExecContext(t.Context(), "UPDATE worker_jobs SET workspace_relpath = 'branches/' || ?, created_at = '2000-01-01T00:00:00Z' WHERE id = ?", folder, job)
		testutil.FailErr(t, "place the worker", err)
	}
	for _, folder := range []string{"damaged", "shared", "healthy"} {
		views = append(views, recovery.WorkerRuntimeReport{WorkerID: folder, Reason: recovery.ReasonUnresolvedSettlement, HadRuntime: true})
	}
	_, err := sqlDB.ExecContext(t.Context(), "CREATE TRIGGER damage BEFORE UPDATE ON worker_jobs WHEN OLD.id = 'a-damaged' BEGIN SELECT RAISE(ABORT, 'damaged'); END")
	testutil.FailErr(t, "damage a job", err)

	items, fault := bootrecovery.SplitItems(SettleWorkerViewsAtStartup(t.Context(), queue, views))
	if fault != nil {
		t.Errorf("one damaged worker failed the step: %v", fault)
	}
	named, damage := map[string]bool{}, map[string]bool{}
	for _, item := range items {
		named[item.ID] = true
		var view *ViewRecoveryError
		if errors.As(item.Err, &view) {
			damage[item.ID] = view.Reason == recovery.ReasonUnresolvedSettlement
		}
	}
	if len(named) != 3 || !named["a-damaged"] || !named["b-shared"] || !named["c-shared"] {
		t.Errorf("reported %v, want the damaged worker and both of the shared folder", items)
	}
	if len(damage) != 2 || !damage["b-shared"] || !damage["c-shared"] {
		t.Errorf("reported %v, want the damage of the shared folder for both of its workers", items)
	}
	for job, want := range map[string]bool{"a-damaged": false, "b-shared": false, "c-shared": false, "d-healthy": true} {
		var stopped bool
		testutil.FailErr(t, "read "+job, sqlDB.QueryRowContext(t.Context(), "SELECT cancel_requested_at IS NOT NULL FROM worker_jobs WHERE id = ?", job).Scan(&stopped))
		if stopped != want {
			t.Errorf("%s: stop requested = %v, want %v", job, stopped, want)
		}
	}
}
