package workeroutcomes_test

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/lycaon/lycaon/internal/anchorcatalog"
	"github.com/lycaon/lycaon/internal/coordinator/surface"
	"github.com/lycaon/lycaon/internal/extpacks"
	"github.com/lycaon/lycaon/internal/oar"
	"github.com/lycaon/lycaon/internal/orchestration"
	"github.com/lycaon/lycaon/internal/people"
	"github.com/lycaon/lycaon/internal/session/policyfacts"
	"github.com/lycaon/lycaon/internal/session/policyfeedback"
	"github.com/lycaon/lycaon/internal/session/workercompletion"
	"github.com/lycaon/lycaon/internal/session/workeroutcomes"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/workerrecords"
	"github.com/lycaon/lycaon/internal/workerstate"
	"github.com/lycaon/lycaon/pkg/api"
)

// settledRound is the latest round of a worker whose job finished.
var settledRound = workerrecords.Round{JobID: "job", Ordinal: 1, SettledAt: "2026-12-21T12:01:00Z"}

func readingOf(needs ...workeroutcomes.CoordinatorNeed) workeroutcomes.ParentReading {
	reading := workeroutcomes.ParentReading{Known: true}
	for i, need := range needs {
		reading.Workers = append(reading.Workers, workeroutcomes.WorkerReading{
			Key:  workeroutcomes.WorkerRoundKey{WorkerName: fmt.Sprintf("worker-%d", i), JobID: fmt.Sprintf("job-%d", i)},
			Need: need,
		})
	}
	return reading
}

// A finished round needs the coordinator exactly while its worker is open, its
// result needs a decision, and the coordinator has dealt with neither the
// result nor its changes. Dealing with the result does not finish the
// assignment.
func TestNeedFollowsStandingClosingAndDisposition(t *testing.T) {
	dispositions := []workerrecords.Disposition{
		{},
		{AccountedAt: "2026-12-21T12:02:00Z"},
		{ChangeState: workerrecords.ChangeLanded},
		{ChangeState: workerrecords.ChangeRejected},
		{ChangeState: workerrecords.ChangeShelved},
	}
	for _, job := range everyFinishedJob() {
		task := &api.WorkerTask{ID: job.ID, Status: job.Status, Result: job.Result}
		standing := workeroutcomes.TaskResultStanding(task)
		for _, closed := range []bool{false, true} {
			for i, disp := range dispositions {
				want := workeroutcomes.CoordinatorNeed{
					Standing:            standing,
					NeedsCoordinator:    standing == workerstate.StandingNeedsCoordinator && !closed && i == 0,
					StoppedWithWorkLeft: !closed && (standing == workerstate.StandingNeedsCoordinator || standing == workerstate.StandingStopped),
				}
				need := workeroutcomes.NeedOf(closed, settledRound, task, disp)
				if need != want {
					t.Fatalf("%s, closed %v, disposition %+v: need %+v, want %+v", job, closed, disp, need, want)
				}
				reading := readingOf(need)
				if got := workeroutcomes.OpenRepair(reading, false); got != want.NeedsCoordinator {
					t.Fatalf("%s, closed %v, disposition %+v: open repair %v", job, closed, disp, got)
				}
				ready := !want.NeedsCoordinator && !standing.CarriesOn()
				if got := workeroutcomes.BatchReadyForSynthesis(idleBatchReadyState(), reading, allTerminalProgress(), false, false); got != ready {
					t.Fatalf("%s, closed %v, disposition %+v: ready for synthesis %v, want %v", job, closed, disp, got, ready)
				}
			}
		}
	}
}

// A worker with a round running, queued or waiting asks nothing of its
// coordinator and holds synthesis, whatever its earlier rounds delivered.
func TestOpenRoundAsksNothingAndHoldsSynthesis(t *testing.T) {
	open := settledRound
	open.SettledAt = ""
	for _, status := range api.AllWorkerStatusValues() {
		round := settledRound
		if status.IsTerminal() {
			round = open
		}
		need := workeroutcomes.NeedOf(false, round, &api.WorkerTask{ID: "job", Status: status}, workerrecords.Disposition{})
		if need != (workeroutcomes.CoordinatorNeed{}) {
			t.Fatalf("open round with a %s job: need %+v", status, need)
		}
		if workeroutcomes.BatchReadyForSynthesis(idleBatchReadyState(), readingOf(need), allTerminalProgress(), false, false) {
			t.Fatalf("open round with a %s job allowed synthesis", status)
		}
	}
}

// A settled round whose job is gone proves nothing about its result.
func TestSettledRoundWithoutItsJobNeedsTheCoordinator(t *testing.T) {
	if need := workeroutcomes.NeedOf(false, settledRound, nil, workerrecords.Disposition{}); !need.NeedsCoordinator || !need.StoppedWithWorkLeft {
		t.Fatalf("need = %+v, want the coordinator", need)
	}
}

// Every worker is judged by its own round: one that needs the coordinator is
// named whatever its siblings are doing.
func TestReadingNamesEachWorkerThatNeedsTheCoordinator(t *testing.T) {
	needs := workeroutcomes.CoordinatorNeed{Standing: workerstate.StandingNeedsCoordinator, NeedsCoordinator: true, StoppedWithWorkLeft: true}
	complete := workeroutcomes.CoordinatorNeed{Standing: workerstate.StandingComplete}
	got := readingOf(complete, needs, workeroutcomes.CoordinatorNeed{}, needs).WorkersNeedingCoordinator()
	if want := []string{"worker-1", "worker-3"}; !slices.Equal(got, want) {
		t.Fatalf("workers needing the coordinator = %v, want %v", got, want)
	}
}

type fakeCycleLedger struct {
	tasks   map[string]*api.WorkerTask
	pending []api.WorkerTask
}

func (f *fakeCycleLedger) ListBySession(_ context.Context, projectID, parentID string, statuses ...api.WorkerStatus) ([]api.WorkerTask, error) {
	want := map[api.WorkerStatus]bool{}
	for _, s := range statuses {
		want[s] = true
	}
	var out []api.WorkerTask
	for _, task := range f.tasks {
		if task.ProjectID == projectID && task.ParentSessionID == parentID && (len(statuses) == 0 || want[task.Status]) {
			out = append(out, *task)
		}
	}
	return out, nil
}

func (f *fakeCycleLedger) ListPendingOutcomesForParent(_ context.Context, projectID, parentSessionID string) ([]api.WorkerTask, error) {
	var out []api.WorkerTask
	for _, task := range f.pending {
		if task.ProjectID == projectID && task.ParentSessionID == parentSessionID {
			out = append(out, task)
		}
	}
	return out, nil
}

func (f *fakeCycleLedger) ListPendingOverlaysForParent(ctx context.Context, projectID, parentSessionID string) ([]api.WorkerTask, error) {
	return f.ListBySession(ctx, projectID, parentSessionID, api.WorkerStatusComplete)
}

func (f *fakeCycleLedger) ParentGeneration(context.Context, string) (int64, error) { return 0, nil }

func (f *fakeCycleLedger) ReadTask(_ context.Context, id string) (*api.WorkerTask, bool, error) {
	task, found := f.Get(id)
	return task, found, nil
}

func (f *fakeCycleLedger) Get(id string) (*api.WorkerTask, bool) {
	t, ok := f.tasks[id]
	return t, ok
}

// The wake decision for a write worker filters out that worker's own next round
// without changing ParentSessionWorkerCycleIdle; continuing parts do not wake.
func TestShouldNudgeFiltersOwnNextRoundAndSkipsContinuingParts(t *testing.T) {
	ctx := context.Background()
	writeScope := &api.TaskScope{Mode: api.TaskScopeModeWrite}
	readScope := &api.TaskScope{Mode: api.TaskScopeModeRead}

	ledger := &fakeCycleLedger{
		tasks: map[string]*api.WorkerTask{
			"write-part": {
				ID:              "write-part",
				ProjectID:       "p1",
				ParentSessionID: "parent-1",
				WorkerRecordID:  "w-write",
				Round:           1,
				Status:          api.WorkerStatusComplete,
				Scope:           writeScope,
				WorkspaceRoot:   "/tmp/ws",
				MergeStatus:     api.WorkerMergeStatusPending,
				Result: &api.WorkerResult{
					Status:           string(api.WorkerSummaryStatusPartial),
					NextRound:        2,
					CompletionReport: &api.WorkerCompletionReport{LegStatus: "partial"},
				},
			},
			"write-next": {
				ID:              "write-next",
				ProjectID:       "p1",
				ParentSessionID: "parent-1",
				WorkerRecordID:  "w-write",
				Round:           2,
				Status:          api.WorkerStatusRunning,
				Scope:           writeScope,
			},
			"write-complete-with-instructed-next": {
				ID:              "write-complete-with-instructed-next",
				ProjectID:       "p1",
				ParentSessionID: "parent-1",
				WorkerRecordID:  "w-write",
				Round:           1,
				Status:          api.WorkerStatusComplete,
				Scope:           writeScope,
				Result: &api.WorkerResult{
					Status:           string(api.WorkerSummaryStatusComplete),
					NextRound:        2,
					CompletionReport: &api.WorkerCompletionReport{LegStatus: "complete"},
				},
			},
			"read-part": {
				ID:              "read-part",
				ProjectID:       "p1",
				ParentSessionID: "parent-1",
				WorkerRecordID:  "w-read",
				Round:           1,
				Status:          api.WorkerStatusComplete,
				Scope:           readScope,
				Result: &api.WorkerResult{
					Status:           string(api.WorkerSummaryStatusPartial),
					NextRound:        2,
					CompletionReport: &api.WorkerCompletionReport{LegStatus: "partial"},
				},
			},
			"read-refused": {
				ID:              "read-refused",
				ProjectID:       "p1",
				ParentSessionID: "parent-1",
				WorkerRecordID:  "w-read-2",
				Round:           1,
				Status:          api.WorkerStatusComplete,
				Scope:           readScope,
				Result: &api.WorkerResult{
					Status:           string(api.WorkerSummaryStatusPartial),
					NextRefused:      api.WorkerRoundNextRefusedResultsWaiting,
					CompletionReport: &api.WorkerCompletionReport{LegStatus: "partial"},
				},
			},
		},
	}

	state := workeroutcomes.NewState(workeroutcomes.StatePorts{Workers: ledger})

	// Continuing write part must not wake.
	if state.ShouldNudge(ctx, "parent-1", "p1", "write-part") {
		t.Fatal("continuing write part with next_round must not wake coordinator")
	}
	// Continuing read part must not wake.
	if state.ShouldNudge(ctx, "parent-1", "p1", "read-part") {
		t.Fatal("continuing read part with next_round must not wake coordinator")
	}
	// Refused part must wake.
	if !state.ShouldNudge(ctx, "parent-1", "p1", "read-refused") {
		t.Fatal("partial with next_refused must wake coordinator")
	}
	// A complete result with next_round does NOT wake (assignment is not complete).
	if state.ShouldNudge(ctx, "parent-1", "p1", "write-complete-with-instructed-next") {
		t.Fatal("complete with next_round must not wake coordinator")
	}
	// ParentSessionWorkerCycleIdle MUST remain false while write-next is running.
	idle, err := workeroutcomes.ParentSessionWorkerCycleIdle(ctx, ledger, "p1", "parent-1", "write-complete-with-instructed-next")
	if err != nil || idle {
		t.Fatalf("ParentSessionWorkerCycleIdle = (%v, %v), want (false, nil)", idle, err)
	}
	// A finished write worker wakes even while a sibling worker is active.
	ledger.tasks["write-final"] = &api.WorkerTask{
		ID:              "write-final",
		ProjectID:       "p1",
		ParentSessionID: "parent-1",
		WorkerRecordID:  "w-write-done",
		Round:           1,
		Status:          api.WorkerStatusComplete,
		Scope:           writeScope,
		Result: &api.WorkerResult{
			Status:           string(api.WorkerSummaryStatusComplete),
			CompletionReport: &api.WorkerCompletionReport{LegStatus: "complete"},
		},
	}
	ledger.tasks["sibling"] = &api.WorkerTask{
		ID:              "sibling",
		ProjectID:       "p1",
		ParentSessionID: "parent-1",
		WorkerRecordID:  "w-sibling",
		Round:           1,
		Status:          api.WorkerStatusRunning,
		Scope:           writeScope,
	}
	if !state.ShouldNudge(ctx, "parent-1", "p1", "write-final") {
		t.Fatal("finished write worker must wake even while sibling worker is active")
	}
}

func TestCompletionOwedReturnsFalseForContinuingPart(t *testing.T) {
	ledger := &fakeCycleLedger{
		tasks: map[string]*api.WorkerTask{
			"part-1": {
				ID:             "part-1",
				WorkerRecordID: "w-1",
				Round:          1,
				Status:         api.WorkerStatusComplete,
				Result: &api.WorkerResult{
					Status:           string(api.WorkerSummaryStatusPartial),
					NextRound:        2,
					CompletionReport: &api.WorkerCompletionReport{LegStatus: "partial"},
				},
			},
		},
	}
	results := workeroutcomes.NewResults(workeroutcomes.ResultPorts{Tasks: ledger})
	owed, _, err := results.CompletionOwed(context.Background(), "parent-1", "part-1")
	if err != nil || owed {
		t.Fatalf("CompletionOwed(part-1) = (%v, %v), want (false, nil)", owed, err)
	}
	obs, err := results.ObserveCompletion(context.Background(), "parent-1", "part-1")
	if err != nil || obs.Owed {
		t.Fatalf("ObserveCompletion(part-1) = (%+v, %v), want Owed=false", obs, err)
	}
}

// Delivery rules rewrite worker content but preserve host next_round and next_refused.
func TestDeliveryPolicyPreservesNextRoundAndNextRefused(t *testing.T) {
	testutil.FailErr(t, "install anchor catalogue", anchorcatalog.InstallBundled())
	dir := t.TempDir()
	document := "spec_version: '1.0'\nid: DELIVERY_POLICY\nkind: policy\non: agent.finalize\nselector: {}\nrequires_facts: [paintedwolf.content_length, paintedwolf.principal]\nwhen: paintedwolf.content_length > 0 && paintedwolf.principal == \"person\"\neffect: block\non_fire: [increment_counter]\n"
	testutil.FailErr(t, "write delivery policy", os.WriteFile(filepath.Join(dir, "policy.yaml"), []byte(document), 0o600))
	loader, err := oar.NewLoader("")
	testutil.FailErr(t, "create loader", err)
	rules, err := loader.LoadDir(extpacks.OnDisk(dir))
	testutil.FailErr(t, "load finalization policy", err)
	pipeline := oar.NewGuardPipeline(rules, loader, nil)
	pipeline.EnableAnchor(oar.AnchorWorkerFinalize)
	dp := workeroutcomes.NewDeliveryPolicy(workeroutcomes.DeliveryPolicyPorts{
		Pipeline: pipeline,
		Facts:    policyfacts.New(nil),
		Feedback: policyfeedback.New(),
	})
	ctx := people.WithCaller(t.Context(), people.Person{ID: "person", Role: api.PersonRoleOwner})
	res, err := dp.Evaluate(ctx, workercompletion.WorkerCompletionEnvelope{
		Worker:         "impl",
		JobID:          "job-1",
		ChildSessionID: "child-1",
		AgentType:      orchestration.ProfileImplementer,
		State:          string(api.WorkerSummaryStatusPartial),
		NextRound:      2,
		NextRefused:    string(api.WorkerRoundNextRefusedResultsWaiting),
		Summary:        "raw worker prose",
	})
	testutil.FailErr(t, "evaluate worker delivery", err)
	if !res.Blocked {
		t.Fatal("expected blocked delivery result")
	}
	if res.Envelope.NextRound != 2 {
		t.Fatalf("NextRound = %d, want 2", res.Envelope.NextRound)
	}
	if res.Envelope.NextRefused != string(api.WorkerRoundNextRefusedResultsWaiting) {
		t.Fatalf("NextRefused = %q, want %q", res.Envelope.NextRefused, api.WorkerRoundNextRefusedResultsWaiting)
	}
	formatted := workercompletion.FormatWorkerCompletionEnvelope(res.Envelope)
	parsed, ok := workercompletion.ParseWorkerCompletionEnvelope(formatted)
	if !ok {
		t.Fatalf("ParseWorkerCompletionEnvelope failed on %q", formatted)
	}
	if parsed.NextRound != 2 || parsed.NextRefused != string(api.WorkerRoundNextRefusedResultsWaiting) {
		t.Fatalf("parsed next facts = (%d, %q), want (2, %q)", parsed.NextRound, parsed.NextRefused, api.WorkerRoundNextRefusedResultsWaiting)
	}
	_ = surface.ImplementSessionState{}
}

// An earlier part's unlanded changes wait on the coordinator once the worker
// has no round running or queued.
func TestEarlierPartChangesWaitOnceTheWorkerFinishes(t *testing.T) {
	ctx := context.Background()
	writeScope := &api.TaskScope{Mode: api.TaskScopeModeWrite}
	ledger := &fakeCycleLedger{
		tasks: map[string]*api.WorkerTask{
			"part-1": {
				ID:              "part-1",
				ProjectID:       "p1",
				ParentSessionID: "parent-1",
				WorkerRecordID:  "w-write",
				Round:           1,
				Status:          api.WorkerStatusComplete,
				Scope:           writeScope,
				WorkspaceRoot:   "/tmp/ws",
				MergeStatus:     api.WorkerMergeStatusPending,
				Result: &api.WorkerResult{
					Status:           string(api.WorkerSummaryStatusPartial),
					NextRound:        2,
					CompletionReport: &api.WorkerCompletionReport{LegStatus: "partial"},
				},
			},
			"final-2": {
				ID:              "final-2",
				ProjectID:       "p1",
				ParentSessionID: "parent-1",
				WorkerRecordID:  "w-write",
				Round:           2,
				Status:          api.WorkerStatusComplete,
				Scope:           writeScope,
				Result: &api.WorkerResult{
					Status:           string(api.WorkerSummaryStatusComplete),
					CompletionReport: &api.WorkerCompletionReport{LegStatus: "complete"},
				},
			},
		},
	}
	state := workeroutcomes.NewState(workeroutcomes.StatePorts{Workers: ledger})
	wakeable, err := state.HasWakeablePendingOverlay(ctx, &api.Session{ID: "parent-1", ProjectID: "p1"})
	testutil.FailErr(t, "state.HasWakeablePendingOverlay failed", err)
	if !wakeable {
		t.Fatal("HasWakeablePendingOverlay = false, want true for earlier unlanded part after worker finished")
	}
}
