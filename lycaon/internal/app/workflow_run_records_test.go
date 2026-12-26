package app

import (
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/lycaon/lycaon/internal/app/workflows"
	"github.com/lycaon/lycaon/internal/recordrelations"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	workflowcatalog "github.com/lycaon/lycaon/internal/workflow/catalog"
	workflowdef "github.com/lycaon/lycaon/internal/workflow/definition"
	"github.com/lycaon/lycaon/internal/workflow/persistence"
	"github.com/lycaon/lycaon/pkg/api"
)

// Every run a chat had is a task: its own status decides the state, and its end
// settles it. The run's phases name the phase an advance would enter. A worker
// of the chat has none of these rows.
func TestEveryWorkflowRunIsATask(t *testing.T) {
	store := openHostRecordsTestDB(t)
	registry, err := workflowdef.RegistryFromDirs("")
	testutil.FailErr(t, "load shipped workflows", err)
	runs := persistence.New(store)
	builder := &serveBuilder{workflows: &workflows.Runtime{Resolver: workflowcatalog.Resolver{Overlay: registry}}}
	read := func(session string, worker bool) *recordrelations.Readers {
		readers := &recordrelations.Readers{}
		newQuestionReadersBinder(store, builder.workflowFacts())(recordrelations.Reach{
			Topology: recordrelations.Topology{SessionID: session, IsWorker: worker},
			Kinds:    map[recordrelations.Kind]bool{recordrelations.SessionKind: true},
		}, readers)
		return readers
	}

	outcomes := map[api.WorkflowRunStatus]string{
		api.WorkflowRunStatusComplete: "succeeded", api.WorkflowRunStatusFailed: "failed",
		api.WorkflowRunStatusCanceled: "canceled", api.WorkflowRunStatusInterrupted: "lost",
	}
	for key, manifest := range registry.All() {
		for _, status := range api.AllWorkflowRunStatusValues() {
			for _, child := range []bool{false, true} {
				session := uuid.NewString()
				testdbseed.InsertSession(t, store, session, testdbseed.DefaultProjectID)
				run := &api.WorkflowRun{
					SessionID: session, WorkflowID: manifest.ID, WorkflowVersion: manifest.Version,
					CurrentPhase: manifest.PhaseDefs[0].ID, Status: api.WorkflowRunStatusRunning,
				}
				if child {
					parent := *run
					parent.Status = api.WorkflowRunStatusPausedOnChild
					testutil.FailErr(t, "create parent run", runs.State.CreateState(t.Context(), &parent, "", nil))
					run.ParentRunID = &parent.ID
				}
				testutil.FailErr(t, "create run", runs.State.CreateState(t.Context(), run, "", nil))
				run.Status = status
				if status.IsTerminal() {
					run.CompletedAt = new(time.Now().UTC())
				}
				if status == api.WorkflowRunStatusFailed {
					run.Failure = &api.WorkflowFailure{Code: "REPORT_NOT_ACCEPTED", Message: "The report was not accepted."}
				}
				testutil.FailErr(t, "set run status", runs.State.Update(t.Context(), run))

				byID := recordrelations.Request{Equal: map[string]any{"id": run.ID}}
				tasks, _, err := read(session, false).Tasks(t.Context(), byID)
				testutil.FailErr(t, "read tasks", err)
				if len(tasks) != 1 {
					t.Fatalf("%s %s: tasks = %+v, want the run", key, status, tasks)
				}
				task := tasks[0]
				if done := task.State == "done"; done != status.IsTerminal() || (task.SettledSeq != nil) != done || task.StartedSeq == nil {
					t.Errorf("%s %s: state %s, started %v, settled %v", key, status, task.State, task.StartedSeq, task.SettledSeq)
				}
				if got := task.Outcome; (got == nil) == status.IsTerminal() || got != nil && *got != outcomes[status] {
					t.Errorf("%s %s: outcome = %v, want %q", key, status, got, outcomes[status])
				}

				details, _, err := read(session, false).WorkflowRunDetails(t.Context(), byID)
				testutil.FailErr(t, "read run details", err)
				if len(details) != 1 || details[0].Revision != run.Revision || (details[0].ParentRunId != nil) != child ||
					(details[0].FailureCode != nil) != (status == api.WorkflowRunStatusFailed) {
					t.Errorf("%s %s: details = %+v", key, status, details)
				}

				phases, gaps, err := read(session, false).WorkflowPhases(t.Context(), recordrelations.Request{Equal: map[string]any{"run_id": run.ID}})
				testutil.FailErr(t, "read phases", err)
				if len(phases) != len(manifest.PhaseDefs) || len(gaps) != 0 {
					t.Fatalf("%s: %d phases and gaps %v, want %d", key, len(phases), gaps, len(manifest.PhaseDefs))
				}
				for i, phase := range phases {
					def := manifest.PhaseDefs[i]
					next, _ := manifest.ResolveAdvanceTargetForRun(run, def.ID)
					if def.Terminal {
						next = ""
					}
					var got string
					if phase.NextPhase != nil {
						got = *phase.NextPhase
					}
					if phase.PhaseId != def.ID || got != next || (phase.IsCurrent == 1) != (def.ID == run.CurrentPhase) ||
						(phase.AdvancesAutomatically == 1) != workflowdef.PhaseHostPhaseAdvance(manifest, def.ID) {
						t.Errorf("%s: phase = %+v, want %s then %q", key, phase, def.ID, next)
					}
				}

				worker := read(session, true)
				workerTasks, _, taskErr := worker.Tasks(t.Context(), byID)
				workerDetails, _, detailErr := worker.WorkflowRunDetails(t.Context(), recordrelations.Request{})
				workerPhases, _, phaseErr := worker.WorkflowPhases(t.Context(), recordrelations.Request{})
				if taskErr != nil || detailErr != nil || phaseErr != nil || len(workerTasks)+len(workerDetails)+len(workerPhases) != 0 {
					t.Errorf("%s: a worker reads tasks %v, details %v, phases %v", key, workerTasks, workerDetails, workerPhases)
				}
			}
		}
	}
}

// A run whose workflow version is gone keeps its task; its phases are a gap in
// the answer, and the other runs keep theirs.
func TestPhasesOfARemovedWorkflowAreAGap(t *testing.T) {
	store := openHostRecordsTestDB(t)
	registry, err := workflowdef.RegistryFromDirs("")
	testutil.FailErr(t, "load shipped workflows", err)
	runs := persistence.New(store)
	gone := &api.WorkflowRun{
		SessionID: "coord-1", WorkflowID: "removed", WorkflowVersion: "1.0.0", CurrentPhase: "work",
		Status: api.WorkflowRunStatusCanceled, CompletedAt: new(time.Now().UTC()),
	}
	testutil.FailErr(t, "create the old run", runs.State.CreateState(t.Context(), gone, "", nil))
	kept := &api.WorkflowRun{
		SessionID: "coord-1", WorkflowID: "implement", WorkflowVersion: "1.0.0", CurrentPhase: "boot",
		Status: api.WorkflowRunStatusRunning,
	}
	testutil.FailErr(t, "create the current run", runs.State.CreateState(t.Context(), kept, "", nil))
	readers := &recordrelations.Readers{}
	builder := &serveBuilder{workflows: &workflows.Runtime{Resolver: workflowcatalog.Resolver{Overlay: registry}}}
	newQuestionReadersBinder(store, builder.workflowFacts())(recordrelations.Reach{
		Topology: recordrelations.Topology{SessionID: "coord-1"},
		Kinds:    map[recordrelations.Kind]bool{recordrelations.SessionKind: true},
	}, readers)
	tasks, _, err := readers.Tasks(t.Context(), recordrelations.Request{Equal: map[string]any{"kind": "workflow_run"}})
	testutil.FailErr(t, "read tasks", err)
	phases, gaps, err := readers.WorkflowPhases(t.Context(), recordrelations.Request{})
	testutil.FailErr(t, "read phases", err)
	if len(tasks) != 2 || len(gaps) != 1 || gaps[0].Subject != gone.ID || len(phases) == 0 || phases[0].RunId != kept.ID {
		t.Fatalf("tasks = %d, gaps = %+v, phases = %+v", len(tasks), gaps, phases)
	}
}

// Workflow runs omit running_ms so a paused and resumed run never reports pause
// time as running time.
func TestWorkflowRunRunningMsOmittedAcrossPauseAndResume(t *testing.T) {
	store := openHostRecordsTestDB(t)
	registry, err := workflowdef.RegistryFromDirs("")
	testutil.FailErr(t, "load shipped workflows", err)
	runs := persistence.New(store)
	session := uuid.NewString()
	testdbseed.InsertSession(t, store, session, testdbseed.DefaultProjectID)
	run := &api.WorkflowRun{
		SessionID: session, WorkflowID: "implement", WorkflowVersion: "1.0.0",
		CurrentPhase: "boot", Status: api.WorkflowRunStatusRunning,
	}
	testutil.FailErr(t, "create run", runs.State.CreateState(t.Context(), run, "", nil))
	run.Status = api.WorkflowRunStatusPaused
	testutil.FailErr(t, "pause run", runs.State.Update(t.Context(), run))
	run.Status = api.WorkflowRunStatusRunning
	testutil.FailErr(t, "resume run", runs.State.Update(t.Context(), run))

	readers := &recordrelations.Readers{}
	builder := &serveBuilder{workflows: &workflows.Runtime{Resolver: workflowcatalog.Resolver{Overlay: registry}}}
	newQuestionReadersBinder(store, builder.workflowFacts())(recordrelations.Reach{
		Topology: recordrelations.Topology{SessionID: session},
		Kinds:    map[recordrelations.Kind]bool{recordrelations.SessionKind: true},
	}, readers)
	tasks, _, err := readers.Tasks(t.Context(), recordrelations.Request{Equal: map[string]any{"id": run.ID}})
	testutil.FailErr(t, "read tasks", err)
	if len(tasks) != 1 || tasks[0].State != "running" {
		t.Fatalf("tasks = %+v, want 1 running workflow task", tasks)
	}
	if tasks[0].RunningMs != nil {
		t.Fatalf("running_ms = %d, want nil for workflow run", *tasks[0].RunningMs)
	}
}
