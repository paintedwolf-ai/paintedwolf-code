package inputs_test

import (
	"context"
	"errors"
	"testing"

	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/vocabulary"
	"github.com/lycaon/lycaon/internal/workflow"
	workflowdef "github.com/lycaon/lycaon/internal/workflow/definition"
	"github.com/lycaon/lycaon/internal/workflow/runstate"
	"github.com/lycaon/lycaon/pkg/api"
)

func requestTestManifest(id string, cadence workflowdef.RequestCadence, fallback string) workflowdef.Manifest {
	return workflowdef.FinalizeManifest(workflowdef.Manifest{
		ID: id, Version: "1.0.0",
		Request: &workflowdef.ManifestRequest{Cadence: cadence, Question: "What should this workflow do?", Default: fallback},
		PhaseDefs: []workflowdef.PhaseDef{{
			ID: "work", ActivityLabel: "Working", CompleteWhen: vocabulary.CompleteWhenGatesSatisfied, Gates: []string{"research_satisfied"}, Next: "done",
		}, {ID: "done", ActivityLabel: "Done", Terminal: true, CompleteWhen: "orchestration_complete"}},
	})
}

func TestWorkflowRequestUsesDefaultOnlyWhenStartIsEmpty(t *testing.T) {
	mgr, _, _, _ := testManager(t)
	manifest := requestTestManifest("default-request", workflowdef.RequestCadenceOnce, "Review the project broadly.")
	mgr.Resolver.Overlay = workflowdef.NewRegistry(map[string]workflowdef.Manifest{"default-request@1.0.0": manifest})

	run, err := mgr.Starts.StartHuman(t.Context(), "sess-1", api.StartWorkflowRunRequest{
		WorkflowID: "default-request", WorkflowVersion: "1.0.0",
	})
	testutil.FailErr(t, "StartHuman", err)
	vars, err := mgr.Store.Runs.GetScaffoldVars(t.Context(), run.ID)
	testutil.FailErr(t, "GetScaffoldVars", err)
	request, ok := runstate.RequestStateFromVars(vars)
	if !ok || request.Text != "Review the project broadly." || request.Source != "default" || request.Status != runstate.RequestStatusResolved {
		t.Fatalf("request = %+v ok=%v", request, ok)
	}
	resolved, err := mgr.Policy.ResolvedRequest(t.Context(), "sess-1")
	testutil.FailErr(t, "resolve request", err)
	if resolved.RunID != run.ID || resolved.OpeningMessageID != run.StartMessageID || resolved.Text != request.Text {
		t.Fatalf("resolved request = %+v", resolved)
	}
	if runstate.FeedbackPending(vars, runstate.WorkflowRequestFeedbackID) {
		t.Fatal("default request opened a question")
	}
}

func TestAmbientEachTurnWaitsUntilSubmitThenAsksOnlyForEmpty(t *testing.T) {
	mgr, _, _, _ := testManager(t)
	manifest := requestTestManifest("ambient-request", workflowdef.RequestCadenceEachTurn, "")
	manifest.Attach.Policy = workflowdef.AttachPolicySessionCreate
	mgr.Resolver.Overlay = workflowdef.NewRegistry(map[string]workflowdef.Manifest{"ambient-request@1.0.0": manifest})

	run, err := mgr.Ambient.StartAmbient(t.Context(), "sess-1", manifest.ID, manifest.Version)
	testutil.FailErr(t, "StartAmbient", err)
	vars, err := mgr.Store.Runs.GetScaffoldVars(t.Context(), run.ID)
	testutil.FailErr(t, "GetScaffoldVars after attach", err)
	request, ok := runstate.RequestStateFromVars(vars)
	if !ok || request.Status != runstate.RequestStatusWaiting || runstate.FeedbackPending(vars, runstate.WorkflowRequestFeedbackID) {
		t.Fatalf("ambient attach request = %+v vars=%v", request, vars)
	}
	ui, err := mgr.Presentation.ComputeRunUI(t.Context(), run)
	testutil.FailErr(t, "ComputeRunUI", err)
	if ui.RequestState == nil || ui.RequestState.Status != runstate.RequestStatusWaiting {
		t.Fatalf("request state UI = %+v", ui.RequestState)
	}
	if !mgr.Requests.AcceptsEmptyRequest(t.Context(), "sess-1") {
		t.Fatal("each-turn request should accept empty submit")
	}

	_, response, handled, err := mgr.Requests.PrepareUserRequest(t.Context(), "sess-1", "")
	testutil.FailErr(t, "PrepareUserRequest empty", err)
	if !handled || response == nil {
		t.Fatalf("handled=%v response=%+v", handled, response)
	}
	vars, err = mgr.Store.Runs.GetScaffoldVars(t.Context(), run.ID)
	testutil.FailErr(t, "GetScaffoldVars after empty", err)
	if !runstate.RequestPending(vars) || !runstate.FeedbackPending(vars, runstate.WorkflowRequestFeedbackID) {
		t.Fatalf("empty submit did not open request: %v", vars)
	}
}

func TestAmbientEachTurnRecordsExplicitRequestWithoutAsk(t *testing.T) {
	mgr, _, _, _ := testManager(t)
	manifest := requestTestManifest("ambient-explicit", workflowdef.RequestCadenceEachTurn, "")
	manifest.Attach.Policy = workflowdef.AttachPolicySessionCreate
	mgr.Resolver.Overlay = workflowdef.NewRegistry(map[string]workflowdef.Manifest{"ambient-explicit@1.0.0": manifest})
	run, err := mgr.Ambient.StartAmbient(context.Background(), "sess-1", manifest.ID, manifest.Version)
	testutil.FailErr(t, "StartAmbient", err)

	text, response, handled, err := mgr.Requests.PrepareUserRequest(t.Context(), "sess-1", "fix the parser")
	testutil.FailErr(t, "PrepareUserRequest explicit", err)
	if text != "fix the parser" || handled || response != nil {
		t.Fatalf("text=%q handled=%v response=%+v", text, handled, response)
	}
	vars, err := mgr.Store.Runs.GetScaffoldVars(t.Context(), run.ID)
	testutil.FailErr(t, "GetScaffoldVars", err)
	request, ok := runstate.RequestStateFromVars(vars)
	if !ok || request.Text != "fix the parser" || request.Source != "explicit" || request.Sequence != 1 {
		t.Fatalf("request = %+v ok=%v", request, ok)
	}
}

func TestTerminalInitialPhaseWaitsForRequiredRequest(t *testing.T) {
	mgr, _, _, _ := testManager(t)
	manifest := workflowdef.FinalizeManifest(workflowdef.Manifest{
		ID: "terminal-request", Version: "1.0.0",
		Request:   &workflowdef.ManifestRequest{Cadence: workflowdef.RequestCadenceOnce, Question: "What should this workflow do?"},
		PhaseDefs: []workflowdef.PhaseDef{{ID: "done", Terminal: true, CompleteWhen: "orchestration_complete"}},
	})
	mgr.Resolver.Overlay = workflowdef.NewRegistry(map[string]workflowdef.Manifest{"terminal-request@1.0.0": manifest})

	run, err := mgr.Starts.StartHuman(t.Context(), "sess-1", api.StartWorkflowRunRequest{
		WorkflowID: "terminal-request", WorkflowVersion: "1.0.0",
	})
	testutil.FailErr(t, "StartHuman", err)
	if run.Status != api.WorkflowRunStatusRunning {
		t.Fatalf("status before answer = %q want running", run.Status)
	}

	run, err = mgr.Requests.ResolveWorkflowRequest(t.Context(), testutil.HostOwner().ID, run.SessionID, run, manifest, "finish it", 1)
	testutil.FailErr(t, "resolveWorkflowRequest", err)
	if run.Status != api.WorkflowRunStatusComplete {
		t.Fatalf("status after answer = %q want complete", run.Status)
	}
	vars, err := mgr.Store.Runs.GetScaffoldVars(t.Context(), run.ID)
	testutil.FailErr(t, "GetScaffoldVars", err)
	if !runstate.RequestPhaseActive(vars) {
		t.Fatal("resolved terminal request did not activate its initial phase")
	}
}

func TestRequiredRequestPrecedesInitialPhaseFeedback(t *testing.T) {
	mgr, _, _, _ := testManager(t)
	manifest := workflowdef.FinalizeManifest(workflowdef.Manifest{
		ID: "ordered-request", Version: "1.0.0",
		Request: &workflowdef.ManifestRequest{Cadence: workflowdef.RequestCadenceOnce, Question: "What should this workflow do?"},
		PhaseDefs: []workflowdef.PhaseDef{{
			ID: "clarify", OnEnter: workflowdef.PhaseOnEnter{RequestUserFeedback: &workflowdef.UserFeedbackPrompt{Prompt: "Which API?"}},
			CompleteWhen: vocabulary.CompleteWhenGatesSatisfied, Gates: []string{"user_feedback_received:clarify"}, Next: "done",
		}, {ID: "done", Terminal: true, CompleteWhen: "orchestration_complete"}},
	})
	mgr.Resolver.Overlay = workflowdef.NewRegistry(map[string]workflowdef.Manifest{"ordered-request@1.0.0": manifest})

	run, err := mgr.Starts.StartHuman(t.Context(), "sess-1", api.StartWorkflowRunRequest{
		WorkflowID: "ordered-request", WorkflowVersion: "1.0.0",
	})
	testutil.FailErr(t, "StartHuman", err)
	vars, err := mgr.Store.Runs.GetScaffoldVars(t.Context(), run.ID)
	testutil.FailErr(t, "GetScaffoldVars before answer", err)
	if !runstate.FeedbackPending(vars, runstate.WorkflowRequestFeedbackID) {
		t.Fatal("workflow request is not pending")
	}
	if runstate.FeedbackPending(vars, "clarify") {
		t.Fatal("initial phase feedback opened before the workflow request was answered")
	}

	run, err = mgr.Requests.ResolveWorkflowRequest(t.Context(), testutil.HostOwner().ID, run.SessionID, run, manifest, "review the API", 1)
	testutil.FailErr(t, "resolveWorkflowRequest", err)
	vars, err = mgr.Store.Runs.GetScaffoldVars(t.Context(), run.ID)
	testutil.FailErr(t, "GetScaffoldVars after answer", err)
	if runstate.FeedbackPending(vars, runstate.WorkflowRequestFeedbackID) {
		t.Fatal("workflow request remained pending after answer")
	}
	if !runstate.FeedbackPending(vars, "clarify") {
		t.Fatal("initial phase feedback did not open after the workflow request was answered")
	}
}

func TestTopologyRequestAdmission(t *testing.T) {
	for _, tc := range []struct {
		name, request, fallback    string
		ambient, requestless, want bool
	}{
		{name: "pending"},
		{name: "explicit", request: "Inspect the project", want: true},
		{name: "default", fallback: "Inspect the project", want: true},
		{name: "ambient waiting", ambient: true},
		{name: "without request contract", requestless: true, want: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			mgr, _, _, _ := testManager(t)
			manifest := requestTestManifest("topology-request", workflowdef.RequestCadenceOnce, tc.fallback)
			if tc.requestless {
				manifest.Request = nil
			}
			if tc.ambient {
				manifest.Attach.Policy = workflowdef.AttachPolicySessionCreate
			}
			mgr.Resolver.Overlay = workflowdef.NewRegistry(map[string]workflowdef.Manifest{"topology-request@1.0.0": manifest})
			var run *api.WorkflowRun
			var err error
			if tc.ambient {
				run, err = mgr.Ambient.StartAmbient(t.Context(), "sess-1", manifest.ID, manifest.Version)
			} else {
				run, err = mgr.Starts.StartHuman(t.Context(), "sess-1", api.StartWorkflowRunRequest{
					WorkflowID: manifest.ID, WorkflowVersion: manifest.Version, Request: tc.request,
				})
			}
			testutil.FailErr(t, "start workflow", err)
			ready, err := mgr.Requests.TopologyRequestReady(t.Context(), run.ID)
			testutil.FailErr(t, "check topology request", err)
			if ready != tc.want {
				t.Fatalf("topology ready = %v, want %v", ready, tc.want)
			}
		})
	}
}

func TestTopologyRequestAdmissionFailsOnUnreadableState(t *testing.T) {
	mgr, _, _, _ := testManager(t)
	readErr := errors.New("request state unavailable")
	mgr.Requests.Runs = topologyRequestFailingRuns{RunsRepository: mgr.Requests.Runs, err: readErr}
	ready, err := mgr.Requests.TopologyRequestReady(t.Context(), "run")
	if ready || !errors.Is(err, readErr) {
		t.Fatalf("unreadable state admitted topology: ready=%v err=%v", ready, err)
	}
}

type topologyRequestFailingRuns struct {
	runstate.RunsRepository
	err error
}

func (s topologyRequestFailingRuns) GetScaffoldVars(context.Context, string) (map[string]any, error) {
	return nil, s.err
}

func TestResumeResolvedRequestPhaseActivatesRunningAndChildPhases(t *testing.T) {
	t.Run("running_phase_activates_and_wakes_once", func(t *testing.T) {
		mgr, _, _, _ := testManager(t)
		manifest := workflowdef.FinalizeManifest(workflowdef.Manifest{
			ID: "resume-running-req", Version: "1.0.0",
			Request: &workflowdef.ManifestRequest{Cadence: workflowdef.RequestCadenceOnce, Question: "What next?"},
			PhaseDefs: []workflowdef.PhaseDef{
				{ID: "work", ActivityLabel: "Work", Next: "done"},
				{ID: "done", ActivityLabel: "Done", Terminal: true},
			},
		})
		mgr.Resolver.Overlay = workflowdef.NewRegistry(map[string]workflowdef.Manifest{"resume-running-req@1.0.0": manifest})

		run, err := mgr.Starts.StartHuman(t.Context(), "sess-1", api.StartWorkflowRunRequest{
			WorkflowID: "resume-running-req", WorkflowVersion: "1.0.0",
		})
		testutil.FailErr(t, "StartHuman", err)

		// While pending, ResumeResolvedRequestPhase does nothing.
		resumed, err := mgr.Requests.ResumeResolvedRequestPhase(t.Context(), run)
		testutil.FailErr(t, "ResumeResolvedRequestPhase pending", err)
		if resumed {
			t.Fatal("pending request must not resume initial phase")
		}

		// Simulate crash after saving resolved answer but before MarkRequestPhaseActive.
		wakeCount := 0
		mgr.Children.EnsurePhaseWork = func(_ context.Context, active *api.WorkflowRun, req workflow.PhaseWorkRequest) (workflow.WakeOutcome, error) {
			if active.ID == run.ID && req.NudgeCoordinator {
				wakeCount++
				return workflow.WakeOutcomeWoken, nil
			}
			return workflow.WakeOutcomeHeld, nil
		}
		vars, err := mgr.Store.Runs.GetScaffoldVars(t.Context(), run.ID)
		testutil.FailErr(t, "GetScaffoldVars", err)
		vars = runstate.SetRequestState(vars, manifest.Request, runstate.RequestStatusResolved, "ship it", "explicit", 1, false)
		testutil.FailErr(t, "UpdateVars", mgr.Store.State.UpdateVars(t.Context(), run, "", vars))

		resumed, err = mgr.Requests.ResumeResolvedRequestPhase(t.Context(), run)
		testutil.FailErr(t, "ResumeResolvedRequestPhase resolved", err)
		if !resumed {
			t.Fatal("expected resolved-not-begun request to activate initial phase")
		}
		if wakeCount != 1 {
			t.Fatalf("running phase wake count = %d, want 1", wakeCount)
		}
		vars, err = mgr.Store.Runs.GetScaffoldVars(t.Context(), run.ID)
		testutil.FailErr(t, "GetScaffoldVars after resume", err)
		if !runstate.RequestPhaseActive(vars) {
			t.Fatal("expected RequestPhaseActive after ResumeResolvedRequestPhase")
		}
	})

	t.Run("child_phase_activates_and_reconciles_child", func(t *testing.T) {
		mgr, _, _, _ := testManager(t)
		childManifest := workflowdef.FinalizeManifest(workflowdef.Manifest{
			ID: "resume-child-target", Version: "1.0.0",
			PhaseDefs: []workflowdef.PhaseDef{
				{ID: "work", ActivityLabel: "Work", Next: "done"},
				{ID: "done", ActivityLabel: "Done", Terminal: true},
			},
		})
		parentManifest := workflowdef.FinalizeManifest(workflowdef.Manifest{
			ID: "resume-child-parent", Version: "1.0.0",
			Request: &workflowdef.ManifestRequest{Cadence: workflowdef.RequestCadenceOnce, Question: "What next?"},
			PhaseDefs: []workflowdef.PhaseDef{
				{
					ID: "delegate", ActivityLabel: "Delegate",
					InvokeWorkflow: &workflowdef.InvokeWorkflowSpec{WorkflowID: "resume-child-target", Version: "1.0.0", Blueprint: workflowdef.ChildBlueprintNone},
					InvokeTrigger:  workflowdef.InvokeTriggerPhaseEnter,
					CompleteWhen:   "gates_satisfied",
					Gates:          []string{"child_run_complete"},
					Next:           "done",
				},
				{ID: "done", ActivityLabel: "Done", Terminal: true},
			},
		})
		mgr.Resolver.Overlay = workflowdef.NewRegistry(map[string]workflowdef.Manifest{
			"resume-child-target@1.0.0": childManifest,
			"resume-child-parent@1.0.0": parentManifest,
		})

		run, err := mgr.Starts.StartHuman(t.Context(), "sess-1", api.StartWorkflowRunRequest{
			WorkflowID: "resume-child-parent", WorkflowVersion: "1.0.0",
		})
		testutil.FailErr(t, "StartHuman parent", err)

		vars, err := mgr.Store.Runs.GetScaffoldVars(t.Context(), run.ID)
		testutil.FailErr(t, "GetScaffoldVars", err)
		vars = runstate.SetRequestState(vars, parentManifest.Request, runstate.RequestStatusResolved, "run child", "explicit", 1, false)
		testutil.FailErr(t, "UpdateVars", mgr.Store.State.UpdateVars(t.Context(), run, "", vars))

		childWakeCount := 0
		mgr.Children.EnsurePhaseWork = func(_ context.Context, active *api.WorkflowRun, req workflow.PhaseWorkRequest) (workflow.WakeOutcome, error) {
			if active.ID != run.ID && req.NudgeCoordinator {
				childWakeCount++
				return workflow.WakeOutcomeWoken, nil
			}
			return workflow.WakeOutcomeHeld, nil
		}
		resumed, err := mgr.Requests.ResumeResolvedRequestPhase(t.Context(), run)
		testutil.FailErr(t, "ResumeResolvedRequestPhase child", err)
		if !resumed {
			t.Fatal("expected resolved-not-begun child parent to activate")
		}
		if childWakeCount != 1 {
			t.Fatalf("child phase wake count = %d, want 1", childWakeCount)
		}
		updated, err := mgr.Store.Runs.Get(t.Context(), run.ID)
		testutil.FailErr(t, "Get parent", err)
		if updated.Status != api.WorkflowRunStatusPausedOnChild {
			t.Fatalf("parent status = %q, want paused_on_child", updated.Status)
		}
	})
}
