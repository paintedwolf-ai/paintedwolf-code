package workeroutcomes_test

import (
	"context"
	"os"
	"path/filepath"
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
	"github.com/lycaon/lycaon/pkg/api"
)

func roundSummaryMsg(
	workerRecordID, jobID string,
	round, nextRound int,
	nextRefused api.WorkerRoundNextRefused,
	status api.WorkerSummaryStatus,
	legStatus string,
) api.Message {
	env := workercompletion.WorkerCompletionEnvelope{
		JobID:          jobID,
		ChildSessionID: "child-" + workerRecordID,
		AgentType:      orchestration.ProfileImplementer,
		State:          string(status),
		NextRound:      nextRound,
		NextRefused:    string(nextRefused),
		Report:         workercompletion.WorkerCompletionReport{LegStatus: legStatus, Brief: "round summary"},
	}
	return api.Message{
		Role: api.MessageRoleAssistant,
		WorkerSummary: &api.WorkerSummaryMeta{
			WorkerRecordID: workerRecordID,
			WorkerID:       jobID,
			ChildSessionID: env.ChildSessionID,
			AgentType:      env.AgentType,
			Round:          round,
			NextRound:      nextRound,
			NextRefused:    nextRefused,
			Status:         status,
			Envelope:       workercompletion.FormatWorkerCompletionEnvelope(env),
		},
	}
}

func TestWorkerNeedsCoordinatorTable(t *testing.T) {
	refusals := []api.WorkerRoundNextRefused{
		api.WorkerRoundNextRefusedSpendLimit,
		api.WorkerRoundNextRefusedWorkflowStopped,
		api.WorkerRoundNextRefusedApprovalWithdrawn,
		api.WorkerRoundNextRefusedResultsWaiting,
		api.WorkerRoundNextRefusedResultUnsealed,
		api.WorkerRoundNextRefusedWriteOverlap,
		api.WorkerRoundNextRefusedCoordinationDenied,
	}
	// Complete never needs the coordinator.
	if workeroutcomes.WorkerNeedsCoordinator(api.WorkerSummaryStatusComplete, "complete", 0, "") {
		t.Fatal("complete must not need coordinator")
	}
	// Partial with next_round does not need the coordinator.
	if workeroutcomes.WorkerNeedsCoordinator(api.WorkerSummaryStatusPartial, "partial", 2, "") {
		t.Fatal("partial with next_round must not need coordinator")
	}
	// Partial with every typed next_refused needs the coordinator.
	for _, ref := range refusals {
		if !workeroutcomes.WorkerNeedsCoordinator(api.WorkerSummaryStatusPartial, "partial", 0, ref) {
			t.Fatalf("partial with next_refused=%q must need coordinator", ref)
		}
	}
	// Blocked with next_round does not need the coordinator while that round runs.
	if workeroutcomes.WorkerNeedsCoordinator(api.WorkerSummaryStatusPartial, "blocked", 2, "") {
		t.Fatal("blocked with next_round must not need coordinator")
	}
	// Blocked with no next_round needs the coordinator.
	if !workeroutcomes.WorkerNeedsCoordinator(api.WorkerSummaryStatusPartial, "blocked", 0, "") {
		t.Fatal("blocked with no next_round must need coordinator")
	}
	// Failed and canceled need the coordinator until instructed or closed.
	for _, st := range []api.WorkerSummaryStatus{api.WorkerSummaryStatusFailed, api.WorkerSummaryStatusCanceled} {
		if !workeroutcomes.WorkerNeedsCoordinator(st, "partial", 0, "") {
			t.Fatalf("status %q must need coordinator", st)
		}
	}
}

// I22: A finished chain of part results ending in complete leaves no open
// repair, counts no worker needing the coordinator, and allows synthesis.
func TestFinishedPartChainCanBeClosed(t *testing.T) {
	for _, parts := range []int{1, 2, 5} {
		history := []api.Message{{Role: api.MessageRoleUser, Content: "implement feature"}}
		for r := 1; r <= parts; r++ {
			history = append(history, roundSummaryMsg(
				"w-1", "job-r"+string(rune('0'+r)),
				r, r+1, "",
				api.WorkerSummaryStatusPartial, "partial",
			))
		}
		history = append(history, roundSummaryMsg(
			"w-1", "job-final",
			parts+1, 0, "",
			api.WorkerSummaryStatusComplete, "complete",
		))
		if workeroutcomes.OpenRepairSinceUserIntent(history, false) {
			t.Fatalf("parts=%d: OpenRepairSinceUserIntent = true, want false", parts)
		}
		if needing := workeroutcomes.WorkersNeedingCoordinator(history, 0); len(needing) != 0 {
			t.Fatalf("parts=%d: WorkersNeedingCoordinator = %+v, want empty", parts, needing)
		}
		if !workeroutcomes.BatchReadyForSynthesis(idleBatchReadyState(), history, allTerminalProgress(), false, false) {
			t.Fatalf("parts=%d: BatchReadyForSynthesis = false, want true", parts)
		}
	}
}

// Out-of-order transcript arrival still orders by round, and a new user message
// does not clear a worker that still needs the coordinator over the full span.
func TestLatestWorkerOutcomesOrdersByRoundAndSurvivesUserMessage(t *testing.T) {
	history := []api.Message{
		{Role: api.MessageRoleUser, Content: "start"},
		// Round 2 arrives before round 1 in transcript order.
		roundSummaryMsg("w-1", "job-2", 2, 0, "", api.WorkerSummaryStatusComplete, "complete"),
		roundSummaryMsg("w-1", "job-1", 1, 2, "", api.WorkerSummaryStatusPartial, "partial"),
		// Worker w-2 stopped with next_refused.
		roundSummaryMsg("w-2", "job-w2-1", 1, 0, api.WorkerRoundNextRefusedResultsWaiting, api.WorkerSummaryStatusPartial, "partial"),
		{Role: api.MessageRoleUser, Content: "status update"},
	}
	needing := workeroutcomes.WorkersNeedingCoordinator(history, 0)
	if len(needing) != 1 || needing[0].WorkerRecordID != "w-2" {
		t.Fatalf("WorkersNeedingCoordinator(0) = %+v, want only w-2", needing)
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
		if task.ProjectID == projectID && task.ParentSessionID == parentID && want[task.Status] {
			out = append(out, *task)
		}
	}
	return out, nil
}

func (f *fakeCycleLedger) ListPendingOutcomes(context.Context) ([]api.WorkerTask, error) {
	return append([]api.WorkerTask(nil), f.pending...), nil
}

func (f *fakeCycleLedger) Get(id string) (*api.WorkerTask, bool) {
	t, ok := f.tasks[id]
	return t, ok
}

// I23 & I29: Write-worker wake decision filters out the worker's own next round
// without changing ParentSessionWorkerCycleIdle; continuing parts do not wake
// or trigger pending-overlay reminders.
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

	// Continuing write part must not wake and must not make overlay promote due.
	if state.ShouldNudge(ctx, "parent-1", "p1", "write-part") {
		t.Fatal("continuing write part with next_round must not wake coordinator")
	}
	if state.HasWakeablePendingOverlay(ctx, &api.Session{ID: "parent-1", ProjectID: "p1"}) {
		t.Fatal("continuing write part's pending overlay must not trigger overlay-promote wake")
	}
	// Continuing read part must not wake.
	if state.ShouldNudge(ctx, "parent-1", "p1", "read-part") {
		t.Fatal("continuing read part with next_round must not wake coordinator")
	}
	// Refused part must wake.
	if !state.ShouldNudge(ctx, "parent-1", "p1", "read-refused") {
		t.Fatal("partial with next_refused must wake coordinator")
	}
	// Write worker completing with its own next round active MUST wake (own next round filtered).
	if !state.ShouldNudge(ctx, "parent-1", "p1", "write-complete-with-instructed-next") {
		t.Fatal("write worker's own next round must not suppress wake")
	}
	// ParentSessionWorkerCycleIdle MUST remain false while write-next is running.
	idle, err := workeroutcomes.ParentSessionWorkerCycleIdle(ctx, ledger, "p1", "parent-1", "write-complete-with-instructed-next")
	if err != nil || idle {
		t.Fatalf("ParentSessionWorkerCycleIdle = (%v, %v), want (false, nil)", idle, err)
	}
	// Adding a sibling worker suppresses the write worker's wake.
	ledger.tasks["sibling"] = &api.WorkerTask{
		ID:              "sibling",
		ProjectID:       "p1",
		ParentSessionID: "parent-1",
		WorkerRecordID:  "w-sibling",
		Round:           1,
		Status:          api.WorkerStatusRunning,
		Scope:           writeScope,
	}
	if state.ShouldNudge(ctx, "parent-1", "p1", "write-complete-with-instructed-next") {
		t.Fatal("sibling active worker must still defer write worker wake")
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

func TestLatestSettledWorkerRounds(t *testing.T) {
	rounds := []workeroutcomes.WorkerRoundFact{
		// Worker w-instructed: round 1 completed, round 2 is running -> must NOT appear.
		{
			WorkerRecordID: "w-instructed",
			WorkerHandle:   "impl-1",
			JobID:          "job-i1",
			Round:          1,
			Settled:        true,
			JobStatus:      api.WorkerStatusComplete,
			Result:         &api.WorkerResult{Status: string(api.WorkerSummaryStatusComplete)},
		},
		{
			WorkerRecordID: "w-instructed",
			WorkerHandle:   "impl-1",
			JobID:          "job-i2",
			Round:          2,
			Settled:        false,
			JobStatus:      api.WorkerStatusRunning,
		},
		// Worker w-continuing: round 1 partial with next_round=2 (even before round 2 row is visible) -> must NOT appear.
		{
			WorkerRecordID: "w-continuing",
			WorkerHandle:   "impl-2",
			JobID:          "job-c1",
			Round:          1,
			Settled:        true,
			JobStatus:      api.WorkerStatusComplete,
			NextRound:      2,
			Result: &api.WorkerResult{
				Status:           string(api.WorkerSummaryStatusPartial),
				NextRound:        2,
				CompletionReport: &api.WorkerCompletionReport{LegStatus: "partial"},
			},
		},
		// Worker w-refused: round 1 partial (next_round=2), round 2 partial (next_refused=results_waiting) -> appears once for round 2.
		{
			WorkerRecordID: "w-refused",
			WorkerHandle:   "impl-3",
			JobID:          "job-r2",
			Round:          2,
			Settled:        true,
			JobStatus:      api.WorkerStatusComplete,
			NextRefused:    api.WorkerRoundNextRefusedResultsWaiting,
			Result: &api.WorkerResult{
				Status:           string(api.WorkerSummaryStatusPartial),
				NextRefused:      api.WorkerRoundNextRefusedResultsWaiting,
				Summary:          "stopped on results_waiting",
				CompletionReport: &api.WorkerCompletionReport{LegStatus: "partial"},
			},
		},
		{
			WorkerRecordID: "w-refused",
			WorkerHandle:   "impl-3",
			JobID:          "job-r1",
			Round:          1,
			Settled:        true,
			JobStatus:      api.WorkerStatusComplete,
			NextRound:      2,
			Result:         &api.WorkerResult{Status: string(api.WorkerSummaryStatusPartial), NextRound: 2},
		},
		// Worker w-failed: round 1 failed -> appears once with status=failed.
		{
			WorkerRecordID: "w-failed",
			WorkerHandle:   "impl-4",
			JobID:          "job-f1",
			Round:          1,
			Settled:        true,
			JobStatus:      api.WorkerStatusFailed,
		},
		// Standalone job without worker_rounds -> keyed by JobID.
		{
			JobID:     "job-standalone",
			JobStatus: api.WorkerStatusComplete,
		},
	}

	got := workeroutcomes.LatestSettledWorkerRounds(rounds)
	if len(got) != 3 {
		t.Fatalf("LatestSettledWorkerRounds = %+v, want 3 settled workers", got)
	}
	byJob := map[string]workeroutcomes.SettledWorkerRound{}
	for _, s := range got {
		byJob[s.JobID] = s
	}
	if r, ok := byJob["job-r2"]; !ok || r.Status != api.WorkerSummaryStatusPartial || r.WorkerHandle != "impl-3" || r.Round != 2 {
		t.Fatalf("refused worker = %+v, want job-r2 partial impl-3 round 2", r)
	}
	if f, ok := byJob["job-f1"]; !ok || f.Status != api.WorkerSummaryStatusFailed || f.WorkerHandle != "impl-4" {
		t.Fatalf("failed worker = %+v, want job-f1 failed impl-4", f)
	}
	if s, ok := byJob["job-standalone"]; !ok || s.Status != api.WorkerSummaryStatusComplete {
		t.Fatalf("standalone job = %+v, want job-standalone complete", s)
	}
}
