package progress_test

import (
	"testing"

	"github.com/lycaon/lycaon/internal/progress"
	"github.com/lycaon/lycaon/internal/progress/progresstest"
	"github.com/lycaon/lycaon/internal/testutil"
	api "github.com/lycaon/lycaon/pkg/api"
)

func TestRunRefreshUsesTransactionalPredecessor(t *testing.T) {
	for _, kind := range []string{"bootstrap", "new run", "adoption"} {
		t.Run(kind, func(t *testing.T) {
			f := newProgressFixture(t)
			replacePlan(t, f.plans, progresstest.Item{Label: "Deliver"}, progresstest.Item{Label: "Review"}, progresstest.Item{Label: "Extra", State: progress.ProgressStateOptional})
			done, na := progress.ProgressStateDone, progress.ProgressStateNA
			before := updatePlan(t, f.plans, progresstest.Change{ID: "p1", State: &done}, progresstest.Change{ID: "p2", State: &na})
			target := "run"
			refresh := progress.EnsureBootstrap
			if kind != "bootstrap" {
				f.insertChildRun(t)
				target = "child"
			}
			if kind == "adoption" {
				refresh = progress.AdoptActiveRun
				changed, err := refresh(t.Context(), f.plans, "session", "run")
				testutil.FailErr(t, "retain terminal plan", err)
				if changed || !before.Equal(f.snapshot(t)) {
					t.Fatal("same-run adoption cleared the plan")
				}
			}
			f.refuseMessages(t)
			changed, err := refresh(t.Context(), f.plans, "session", target)
			testutil.FailErr(t, "refresh plan", err)
			after := f.snapshot(t)
			if !changed || !after.Missing() || after.RunID != target || after.NextItemSeq() != before.NextItemSeq() || after.DocumentVersion() <= before.DocumentVersion() {
				t.Fatalf("unexpected refresh: %+v", after)
			}
			changed, err = refresh(t.Context(), f.plans, "session", target)
			testutil.FailErr(t, "repeat refresh", err)
			if changed || !after.Equal(f.snapshot(t)) || len(f.messages(t)) != 2 {
				t.Fatal("repeat refresh changed state or history")
			}
		})
	}
}

func (f progressFixture) snapshot(t *testing.T) progress.Snapshot {
	t.Helper()
	snapshot, err := f.plans.Snapshot(t.Context(), "session")
	testutil.FailErr(t, "read plan", err)
	return snapshot
}

func (f progressFixture) insertChildRun(t *testing.T) {
	t.Helper()
	_, err := f.database.ExecContext(t.Context(), `INSERT INTO workflow_runs (id,session_id,project_id,workflow_id,workflow_version,status,current_phase,created_at,updated_at,parent_run_id) SELECT 'child',session_id,project_id,workflow_id,workflow_version,status,current_phase,created_at,updated_at,id FROM workflow_runs WHERE id='run'`)
	testutil.FailErr(t, "insert next run", err)
}

func (f progressFixture) refuseMessages(t *testing.T) {
	t.Helper()
	_, err := f.database.ExecContext(t.Context(), `CREATE TRIGGER reject_reset BEFORE INSERT ON messages BEGIN SELECT RAISE(ABORT,'reset refused'); END`)
	testutil.FailErr(t, "refuse reset publication", err)
}

func TestPendingRunChangePublishesRemovalAtomically(t *testing.T) {
	f := newProgressFixture(t)
	before := replacePlan(t, f.plans, progresstest.Item{Label: "Deliver"})
	f.insertChildRun(t)
	f.refuseMessages(t)
	changed, err := progress.AdoptActiveRun(t.Context(), f.plans, "session", "child")
	if err == nil || changed || !before.Equal(f.snapshot(t)) || len(f.messages(t)) != 1 {
		t.Fatal("failed refresh partially committed")
	}
	_, err = f.database.ExecContext(t.Context(), `DROP TRIGGER reject_reset`)
	testutil.FailErr(t, "allow reset publication", err)
	changed, err = progress.AdoptActiveRun(t.Context(), f.plans, "session", "child")
	testutil.FailErr(t, "refresh plan", err)
	rows := f.messages(t)
	if !changed || !f.snapshot(t).Missing() || len(rows) != 2 || rows[1].WorkflowRunID != "child" {
		t.Fatalf("reset history=%+v", rows)
	}
	assertRemoval(t, rows[1])
}

func assertRemoval(t *testing.T, msg api.Message) {
	t.Helper()
	update := msg.ProgressUpdate
	if update == nil || len(update.Changes) != 1 || update.Changes[0].Kind != api.ProgressChangeRemoved {
		t.Fatalf("expected removal, got %+v", update)
	}
}

func TestUnboundPlanAdoptionPreservesRowsAndItemIdentity(t *testing.T) {
	f := newProgressFixture(t)
	_, err := f.database.ExecContext(t.Context(), `
		INSERT INTO session_progress(session_id,workflow_run_id,updated_at,document_version,next_item_seq) VALUES('session','','2026-01-01T00:00:00Z',1,2);
		INSERT INTO session_progress_items(session_id,item_id,ord,state,label) VALUES('session','p1',0,'pending','Seeded');
	`)
	testutil.FailErr(t, "seed unbound plan", err)
	changed, err := progress.AdoptActiveRun(t.Context(), f.plans, "session", "run")
	testutil.FailErr(t, "adopt seeded plan", err)
	if changed {
		t.Fatal("adoption reported a reset")
	}
	snapshot, err := f.plans.Snapshot(t.Context(), "session")
	testutil.FailErr(t, "read adopted plan", err)
	if snapshot.RunID != "run" || len(snapshot.Rows) != 1 || snapshot.Rows[0].ID != "p1" || snapshot.Rows[0].Label != "Seeded" || len(f.messages(t)) != 0 {
		t.Fatalf("adoption changed visible plan: %+v", snapshot)
	}
	done := progress.ProgressStateDone
	updatePlan(t, f.plans, progresstest.Change{ID: "p1", State: &done})
	rows := f.messages(t)
	if len(rows) != 1 || rows[0].ProgressComplete == nil || rows[0].WorkflowRunID != "run" {
		t.Fatalf("adopted completion=%+v", rows)
	}
}

func TestVisiblePlanWithoutWorkflowRunIsRefused(t *testing.T) {
	f := newProgressFixture(t)
	_, err := f.database.ExecContext(t.Context(), `DELETE FROM workflow_runs WHERE id='run'`)
	testutil.FailErr(t, "remove active run", err)
	if _, err := f.plans.Apply(t.Context(), "session", progresstest.Edit{
		Replace: []progresstest.Item{{Label: "Unbound", State: progress.ProgressStatePending}},
	}, progresstest.Turn{}); err == nil {
		t.Fatal("unbound visible mutation accepted")
	}
	snap, err := f.plans.Snapshot(t.Context(), "session")
	testutil.FailErr(t, "read snapshot", err)
	if len(f.messages(t)) != 0 || !snap.Missing() {
		t.Fatal("unbound mutation partially committed")
	}
}
