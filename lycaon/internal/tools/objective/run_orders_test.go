package objective

import (
	"strings"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/invocation"
	"github.com/lycaon/lycaon/internal/progress"
	"github.com/lycaon/lycaon/internal/progress/progresstest"
	"github.com/lycaon/lycaon/internal/testdbfixture"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/pkg/api"
)

// runWorld plays one order of what can happen to a program that runs for a
// check. started, program and ended are what a person watching would know.
type runWorld struct {
	t        *testing.T
	db       db.Handle
	store    *progresstest.Store
	bindings *invocation.VerificationBindingStore
	binding  invocation.ProgramObjectiveBinding
	started  bool
	program  string
	// ended is the outcome of the first end that was recorded.
	ended string
}

func (w *runWorld) begin() {
	w.t.Helper()
	testutil.FailErr(w.t, "clear the plan", w.store.Clear(w.t.Context(), "sess-1"))
	// Orders are independent: the checks of one are not read again in the next.
	_, err := w.db.ExecContext(w.t.Context(), `DELETE FROM event_log WHERE session_id = 'sess-1'`)
	testutil.FailErr(w.t, "clear events", err)
	spec := progress.ObjectiveSpec{
		Artifact:  progress.VerificationArtifact{Kind: progress.VerificationArtifactSourceTree, Identity: "root", Version: "1"},
		Predicate: progress.VerificationPredicate{Kind: progress.VerificationPredicateExitStatus, Checker: "make check", Selector: "all", Expected: "0"},
	}
	added, err := w.store.Apply(w.t.Context(), "sess-1", progresstest.Edit{Add: []progresstest.Item{{Label: "Check it", Objective: &spec}}}, progresstest.Turn{ID: "turn-1"})
	testutil.FailErr(w.t, "declare a check", err)
	check := added.Snapshot.Rows[0].Verification
	w.binding = invocation.ProgramObjectiveBinding{
		ProgramID: "prog", SessionID: "sess-1", RootSessionID: "sess-1", ToolCallID: "call", ToolName: "command",
		RunDisposition: api.VerificationRunDispositionExact, CheckID: check.CheckID, Objective: check.Objective, AdmittedAt: time.Now().UTC(),
	}
	w.started, w.ended = false, ""
	w.set("running", nil)
}

func (w *runWorld) set(state string, status *int) {
	w.t.Helper()
	w.program = state
	_, err := w.db.ExecContext(w.t.Context(), `UPDATE invocation_programs SET state = ?, status_code = ? WHERE id = 'prog'`, state, status)
	testutil.FailErr(w.t, "set the program", err)
}

func (w *runWorld) end(outcome string) {
	w.t.Helper()
	end := progress.RunEnd{Start: w.binding.RunStart(), ExecutionState: api.VerificationExecutionStateExecuted}
	var err error
	switch outcome {
	case "succeeded", "failed":
		observed := map[string]string{"succeeded": "0", "failed": "1"}[outcome]
		_, err = w.store.See(w.t.Context(), "sess-1", progress.Observed{Artifact: w.binding.Objective.Artifact, Run: &end, Observation: progress.VerificationObservation{
			CheckID: w.binding.CheckID, ReceiptID: "child-" + observed, Objective: w.binding.Objective,
			Method: progress.VerificationMethodChildExit, Selector: "all", Observed: observed, Executed: true,
		}})
	case "not_run":
		end.ExecutionState, end.RefusalCode = api.VerificationExecutionStateUnstarted, "CAPABILITY_REFUSED"
		err = w.bindings.EndRun(w.t.Context(), w.binding, end)
	default:
		end.ObservedVerdict = api.VerificationObservedVerdictPassed
		err = w.bindings.EndRun(w.t.Context(), w.binding, end)
	}
	testutil.FailErr(w.t, "record an end", err)
	if w.ended == "" {
		w.ended = outcome
	}
}

// want returns the state and outcome of the run's task, or nothing while there is
// no run.
func (w *runWorld) want() string {
	switch {
	case w.ended != "":
		return "done " + w.ended
	case !w.started:
		return ""
	case w.program == "running" || w.program == "waiting":
		return w.program + " "
	}
	return "done partial"
}

func (w *runWorld) got() string {
	w.t.Helper()
	runs, err := invocation.VerificationRuns(w.t.Context(), w.db, "sess-1")
	testutil.FailErr(w.t, "read runs", err)
	var out []string
	for _, run := range runs {
		task, err := run.Task()
		testutil.FailErr(w.t, "read a run as a task", err)
		out = append(out, string(task.State)+" "+string(task.Outcome))
	}
	return strings.Join(out, ", ")
}

// In every order of starting, parking, ending and recording, a run has one task.
// It is running only while its program is, succeeds only by a recorded pass, and
// keeps the first end recorded; its check is decided by that end alone.
func TestARunSaysNoMoreThanItsProgramAndItsFirstRecordedEnd(t *testing.T) {
	steps := map[string]func(*runWorld){
		"start": func(w *runWorld) {
			testutil.FailErr(w.t, "start", w.bindings.RecordProgramObjective(w.t.Context(), w.binding))
			w.started = true
		},
		"park":                   func(w *runWorld) { w.set("waiting", nil) },
		"exit with 0":            func(w *runWorld) { w.set("completed", new(0)) },
		"exit with 1":            func(w *runWorld) { w.set("completed", new(1)) },
		"record a pass":          func(w *runWorld) { w.end("succeeded") },
		"record a failure":       func(w *runWorld) { w.end("failed") },
		"record an unproven end": func(w *runWorld) { w.end("partial") },
		"record a refusal":       func(w *runWorld) { w.end("not_run") },
	}
	storeDB := testdbfixture.Open(t, "run-orders.db")
	testdbseed.InsertWorkflowRun(t, storeDB, "run-1", "sess-1", testdbseed.DefaultProjectID)
	seedMatchedChildForTest(t, storeDB, time.Now().UTC(), "make check", "prog", "rec", "call", "child")
	w := &runWorld{t: t, db: storeDB, store: progresstest.Over(storeDB, progress.NewSQLStore(storeDB)), bindings: invocation.NewSQLRecorder(storeDB).VerificationBindings()}
	decided := map[string]api.VerificationDecision{
		"succeeded": api.VerificationDecisionVerified, "failed": api.VerificationDecisionFailed,
	}
	for first, one := range steps {
		for second, two := range steps {
			for third, three := range steps {
				w.begin()
				one(w)
				two(w)
				three(w)
				if got, want := w.got(), w.want(); got != want {
					t.Fatalf("%s, %s, %s: run is %q, want %q", first, second, third, got, want)
				}
				want, ok := decided[w.ended]
				if !ok {
					want = api.VerificationDecisionUnverified
				}
				snapshot, err := w.store.Snapshot(t.Context(), "sess-1")
				testutil.FailErr(t, "read the check", err)
				if got := snapshot.Rows[0].Verification.Decision.Status; got != want {
					t.Fatalf("%s, %s, %s: check is %q, want %q", first, second, third, got, want)
				}
			}
		}
	}
}
