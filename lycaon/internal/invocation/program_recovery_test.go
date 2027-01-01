package invocation_test

import (
	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/pkg/api"
	"reflect"
	"testing"
)

func TestProgramBootRecoverySettlesParentAndChildrenAtomically(t *testing.T) {
	f := newProgramReceiptFixture(t)
	child := f.child(t)
	f.start(t, child)
	// A parent ledger fault must roll back child interruption too. No worker is
	// restarted and no owner callback is reachable through this recovery operation.
	_, err := f.database.ExecContext(t.Context(), `CREATE TRIGGER fixture_parent_fault BEFORE UPDATE ON invocation_receipts WHEN NEW.status='interrupted' BEGIN SELECT RAISE(ABORT,'fixture ledger fault'); END`)
	testutil.FailErr(t, "install actual transaction fault", err)
	if _, err = f.recorder.InterruptRunning(t.Context()); err == nil {
		t.Fatal("parent ledger fault accepted")
	}
	page, err := f.recorder.ReadProgramPage(t.Context(), f.session, f.program, "", 10)
	testutil.FailErr(t, "inspect rolled back interruption", err)
	if page.Program.State != "running" || page.Executions[0].State != "running" {
		t.Fatalf("partial recovery commit: %+v", page)
	}
	_, err = f.database.ExecContext(t.Context(), `DROP TRIGGER fixture_parent_fault`)
	testutil.FailErr(t, "release fixture fault", err)
	count, err := f.recorder.InterruptRunningSession(t.Context(), f.session)
	testutil.FailErr(t, "interrupt actual parent and program", err)
	if count != 1 {
		t.Fatalf("parent interruption count=%d", count)
	}
	page, err = f.recorder.ReadProgramPage(t.Context(), f.session, f.program, "", 10)
	testutil.FailErr(t, "inspect durable interrupted children", err)
	if page.Program.State != "interrupted" || page.Executions[0].State != "interrupted" || page.Executions[0].EffectCertainty != "unknown" || page.Executions[0].StatusCode != nil || page.Nodes[1].State != "not_started" {
		t.Fatalf("incorrect recovery facts: %+v", page)
	}
	receipts, err := f.recorder.ListSession(t.Context(), f.session)
	testutil.FailErr(t, "inspect actual model receipt", err)
	if len(receipts) != 1 || receipts[0].Status != api.InvocationStatusInterrupted || receipts[0].Failure == nil || receipts[0].Failure.Retryable {
		t.Fatalf("program marked safe to replay: %+v", receipts)
	}
	count, err = f.recorder.InterruptRunning(t.Context())
	testutil.FailErr(t, "repeat boot reconciliation", err)
	if count != 0 {
		t.Fatalf("repeated interruption=%d", count)
	}
}

// A command is safe to repeat only while nothing in it has started.
func TestInterruptedCommandStatesWhatItsProgramDid(t *testing.T) {
	for name, tc := range map[string]struct {
		reach func(*testing.T, programReceiptFixture)
		want  *bool
	}{
		"nothing reached": {reach: func(*testing.T, programReceiptFixture) {}, want: new(false)},
		"waiting for approval": {reach: func(t *testing.T, f programReceiptFixture) {
			child := f.childFor(t, "write")
			testutil.FailErr(t, "hold child", f.recorder.WaitChild(t.Context(), child.Invocation().Identity.ExecutionID, "approval:1"))
		}, want: new(false)},
		"started": {reach: func(t *testing.T, f programReceiptFixture) { f.start(t, f.childFor(t, "write")) }},
		"finished": {reach: func(t *testing.T, f programReceiptFixture) {
			_, err := f.database.ExecContext(t.Context(), `UPDATE invocation_programs SET state=? WHERE id=?`, db.InvocationProgramStateCompleted, f.program)
			testutil.FailErr(t, "finish program", err)
		}, want: new(true)},
	} {
		t.Run(name, func(t *testing.T) {
			f := newProgramReceiptFixture(t)
			tc.reach(t, f)
			open, err := f.recorder.ListSession(t.Context(), f.session)
			testutil.FailErr(t, "list open receipts", err)
			live, err := f.recorder.InterruptedCallRan(t.Context(), open[0].ID)
			testutil.FailErr(t, "read the live call", err)
			_, err = f.recorder.InterruptRunningSession(t.Context(), f.session)
			testutil.FailErr(t, "interrupt", err)
			receipts, err := f.recorder.ListSession(t.Context(), f.session)
			testutil.FailErr(t, "list receipts", err)
			if len(receipts) != 1 || receipts[0].Failure == nil {
				t.Fatalf("receipts = %+v", receipts)
			}
			got := receipts[0]
			if (got.Invoked == nil) != (tc.want == nil) || got.WasInvoked() != (tc.want != nil && *tc.want) || got.Failure.Retryable != got.NotInvoked() {
				t.Fatalf("invoked = %v, retryable = %v", got.Invoked, got.Failure.Retryable)
			}
			if !reflect.DeepEqual(live, got.Invoked) {
				t.Fatalf("the live call read %v, recovery %v", live, got.Invoked)
			}
		})
	}
}
