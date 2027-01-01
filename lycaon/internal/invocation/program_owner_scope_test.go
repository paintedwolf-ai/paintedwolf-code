package invocation_test

import (
	"testing"

	"github.com/lycaon/lycaon/internal/invocation"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/toolcontract"
)

func TestReviewedOwnerStartRejectsForeignCaptureBeforeStorage(t *testing.T) {
	for _, mismatch := range []string{"program", "session", "project", "recorder", "projector", "state", "outputs"} {
		t.Run(mismatch, func(t *testing.T) {
			f := newProgramReceiptFixture(t)
			bound := f.child(t)
			counted := &countedOwnerTransactions{Handle: f.database}
			f.recorder = invocation.NewSQLRecorder(counted)
			capture := f.capture(t)
			review, release, err := toolcontract.NewReviewedOperationInputs(t.Context(), capture.State, map[string]any{"value": "reviewed"})
			testutil.FailErr(t, "freeze reviewed input", err)
			defer release()
			recorder := f.recorder
			switch mismatch {
			case "program":
				capture.ProgramID = "foreign-program"
			case "session":
				capture.Scope.SessionID = "foreign-session"
			case "project":
				capture.Scope.ProjectID = "foreign-project"
			case "recorder":
				recorder = invocation.NewSQLRecorder(counted)
			case "projector":
				capture.Projector = nil
			case "state":
				capture.State = nil
			case "outputs":
				capture.Outputs = nil
			}
			observer := invocation.ProgramAdmissionRecorder{Recorder: recorder, Inputs: capture}
			before := counted.starts
			err = observer.BeforeNativeOwner(t.Context(), bound, "actual-model-call", review)
			if err == nil || observer.OwnerStartRecorded || counted.starts != before {
				t.Fatalf("foreign capture reached persistence: error=%v started=%t transactions=%d", err, observer.OwnerStartRecorded, counted.starts-before)
			}
			var inputs, started int
			testutil.FailErr(t, "inspect rejected input persistence", f.database.QueryRowContext(t.Context(), `SELECT count(*) FROM invocation_program_outputs WHERE program_id=?`, f.program).Scan(&inputs))
			testutil.FailErr(t, "inspect rejected owner persistence", f.database.QueryRowContext(t.Context(), `SELECT owner_started FROM invocation_program_executions WHERE id=?`, bound.Invocation().Identity.ExecutionID).Scan(&started))
			if inputs != 0 || started != 0 {
				t.Fatalf("foreign capture left inputs=%d started=%d", inputs, started)
			}
		})
	}
}
