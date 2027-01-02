package objective

import (
	"database/sql"
	"testing"

	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/invocation"
	"github.com/lycaon/lycaon/internal/progress"
	"github.com/lycaon/lycaon/internal/progress/progresstest"
	"github.com/lycaon/lycaon/internal/sourceledger"
	"github.com/lycaon/lycaon/internal/testdbfixture"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/pkg/api"
)

// A run that passes after its item was given the same check anew verifies the
// check it was started for, and leaves the new one open.
func TestALateRunSettlesTheCheckItWasStartedFor(t *testing.T) {
	const checker = "tox -e full"
	storeDB := testdbfixture.Open(t, "late-run.db")
	testdbseed.InsertWorkflowRun(t, storeDB, "run-1", "sess-1", testdbseed.DefaultProjectID)
	store := progresstest.Over(storeDB, progress.NewSQLStore(storeDB))
	recorder := invocation.NewSQLRecorder(storeDB)
	bindings := recorder.VerificationBindings()

	workspace := t.TempDir()
	ledger := sourceledger.New(storeDB, t.TempDir(), sourceledger.Timing{})
	t.Cleanup(func() { testutil.FailErr(t, "close source snapshot store", ledger.Snapshots.Close()) })
	revision, root := sourceledger.VerificationState(t.Context(), ledger.Inventory, workspace)

	spec := progress.ObjectiveSpec{
		Artifact:  progress.VerificationArtifact{Kind: progress.VerificationArtifactSourceTree, Identity: root, Version: revision},
		Predicate: progress.VerificationPredicate{Kind: progress.VerificationPredicateExitStatus, Checker: checker, Selector: "full", Expected: "0"},
	}
	added, err := store.Apply(t.Context(), "sess-1",
		progresstest.Edit{Add: []progresstest.Item{{Label: "Run the gate", Objective: &spec}}}, progresstest.Turn{ID: "turn-1"})
	testutil.FailErr(t, "declare a check", err)
	started := added.Snapshot.Rows[0].Verification

	var tc tools.ToolContext
	tc.Identity.SessionID, tc.Identity.ToolCallID = "sess-1", "call-late"
	tc.Turn.UserIntentID = "turn-1"
	tc.Source.WorkerBranchRoot, tc.Source.Observations = workspace, ledger.Inventory
	resolved, err := Resolve(t.Context(), store, tc, "command", "p1")
	testutil.FailErr(t, "resolve the check", err)
	binding := BindAdmission(t.Context(), resolved, tc, "command", checker)
	binding.ProgramID = "prog-late"
	seedMatchedChildForTest(t, storeDB, started.DeclaredAt, checker, "prog-late", "rec-late", "call-late", "child-late")
	settler := Settler{Recorder: recorder, ProgressStore: store}
	testutil.FailErr(t, "keep the binding while the run is parked", settler.RecordBinding(t.Context(), binding))

	number, err := store.MintCheck(t.Context(), "sess-1")
	testutil.FailErr(t, "number another check", err)
	testutil.FailErr(t, "declare the same check anew", db.InTx(t.Context(), storeDB, nil, nil, func(_ *db.Queries, tx *sql.Tx) error {
		_, err := store.WriteTx(t.Context(), tx, "sess-1", progress.Writes{
			TurnID: "turn-1", Checks: []progress.CheckWrite{{Number: uint64(number), Item: 1, Spec: spec}},
		})
		return err
	}))

	tc.Effects.Out = &tools.ToolInvocationOut{SourceRun: &tools.SourceRunCapture{
		CheckID: "call-late", ProgramID: "prog-late", IsCheck: true, Command: checker, Verdict: api.SourceVerdictPassed,
		SourceRevision: revision, SourceRootDigest: root, UserIntentID: "turn-1",
	}}
	_, err = settler.SettleProgram(t.Context(), nil, tc, TerminalOutcome{ProgramID: "prog-late", State: "completed", Check: passedCheck("child-late")})
	testutil.FailErr(t, "settle the run", err)

	_, checks, err := store.Plan(t.Context(), "sess-1")
	testutil.FailErr(t, "read checks", err)
	if len(checks) != 2 || checks[0].Record.Decision.Status != api.VerificationDecisionVerified || checks[0].Record.Decision.ReceiptID != "child-late" {
		t.Fatalf("checks = %+v, want the first one verified", checks)
	}
	if open := checks[1].Record; open.CheckID != uint64(number) || open.Decision.Status != api.VerificationDecisionUnverified || len(open.History) != 0 {
		t.Errorf("the check declared anew is %+v", open)
	}
	_, settlements, err := bindings.ListCheckRuns(t.Context(), "sess-1")
	testutil.FailErr(t, "read settlements", err)
	if len(settlements) != 1 || settlements[0].CheckID != started.CheckID || settlements[0].ObjectiveDecision != api.VerificationDecisionVerified {
		t.Errorf("settlements = %+v, want the first check verified", settlements)
	}
}
