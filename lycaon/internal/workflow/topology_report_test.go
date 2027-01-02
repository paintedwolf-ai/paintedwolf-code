package workflow

import (
	"context"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/testutil/conditionstest"
	"github.com/lycaon/lycaon/internal/vocabulary"
	workflowdef "github.com/lycaon/lycaon/internal/workflow/definition"
	workflowgates "github.com/lycaon/lycaon/internal/workflow/gates"
	runstate "github.com/lycaon/lycaon/internal/workflow/runstate"
	"github.com/lycaon/lycaon/pkg/api"
)

func topologyReportTestManifest() workflowdef.Manifest {
	return workflowdef.FinalizeManifest(workflowdef.Manifest{
		ID:       "reporttest",
		Version:  "1.0.0",
		Controls: workflowdef.ManifestControls{PhaseAdvance: workflowdef.PhaseAdvanceHost},
		PhaseDefs: []workflowdef.PhaseDef{
			{
				ID:           "report",
				CompleteWhen: vocabulary.CompleteWhenGatesSatisfied,
				Gates:        []string{"topology_report_delivered"},
				Next:         "done",
			},
			{ID: "done", Terminal: true, CompleteWhen: "orchestration_complete"},
		},
	})
}

func TestMaybeDeliverTopologyReportCompletesRun(t *testing.T) {
	mgr, _, _, _ := testManagerWithRegistry(t)
	manifest := topologyReportTestManifest()
	mgr.Resolver.Overlay = workflowdef.NewRegistry(map[string]workflowdef.Manifest{"reporttest@1.0.0": manifest})
	ctx := context.Background()
	run, err := startRun(ctx, mgr, "sess-1", "reporttest", "1.0.0")
	testutil.FailErr(t, "startRun", err)
	if run.CurrentPhase != "report" {
		t.Fatalf("phase = %q want report", run.CurrentPhase)
	}

	testutil.FailErr(t, "MaybeDeliverTopologyReport", mgr.Reports.MaybeDeliverTopologyReport(ctx, "sess-1", seedTopologyCompletion(t, mgr, run, false, nil)))
	run, err = mgr.Store.Runs.Get(ctx, run.ID)
	testutil.FailErr(t, "Get", err)
	if run.Status != api.WorkflowRunStatusComplete {
		t.Fatalf("status = %q want complete (phase=%q)", run.Status, run.CurrentPhase)
	}
	if run.CurrentPhase != "done" {
		t.Fatalf("phase = %q want done", run.CurrentPhase)
	}
	if run.CompletedAt == nil {
		t.Fatal("completed_at must be set")
	}
}

func seedTopologyCompletion(t *testing.T, mgr *RunManager, run *api.WorkflowRun, document bool, edit func(*api.Message)) string {
	t.Helper()
	scope := api.CompletionReportScopePhase
	if document {
		scope = api.CompletionReportScopeRun
	}
	msg := api.Message{
		ID: uuid.NewString(), Role: api.MessageRoleAssistant, Kind: api.MessageKindCompletionReport,
		Content: "Completed assessment.", CreatedAt: time.Now().UTC(), WorkflowRunID: run.ID,
		Visibility: api.MessageVisibilityTranscript, DraftStatus: api.DraftStatusCommitted,
		Grounding:        &api.CitationGrounding{Traced: true},
		CompletionReport: &api.CompletionReportMeta{Scope: scope, Phase: run.CurrentPhase},
	}
	if edit != nil {
		edit(&msg)
	}
	testutil.FailErr(t, "persist phase completion", mgr.Transcript.TranscriptStore.AppendMessages(t.Context(), run.SessionID, msg))
	return msg.ID
}

func TestReportDeliveryRequiresTheCommittedPhaseCompletion(t *testing.T) {
	for _, tc := range []struct {
		name string
		edit func(*api.Message)
	}{
		{"earlier phase", func(m *api.Message) { m.CompletionReport.Phase = "research" }},
		{"ordinary reply", func(m *api.Message) { m.CompletionReport.Scope = api.CompletionReportScopePhase }},
		{"missing binding", func(m *api.Message) { m.CompletionReport = nil }},
		{"missing grounding", func(m *api.Message) { m.Grounding = nil }},
		{"hidden draft", func(m *api.Message) { m.Visibility = api.MessageVisibilityInternal }},
		{"live draft", func(m *api.Message) { m.DraftStatus = api.DraftStatusLive }},
		{"withdrawn draft", func(m *api.Message) { m.DraftStatus = api.DraftStatusWithdrawn }},
		{"superseded reply", func(m *api.Message) { m.Kind = api.MessageKindSuperseded }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			mgr, _, _, _ := testManagerWithRegistry(t)
			manifest := topologyReportTestManifest()
			manifest.Controls.Report = &workflowdef.ReportControls{Enabled: true}
			mgr.Resolver.Overlay = workflowdef.NewRegistry(map[string]workflowdef.Manifest{"reporttest@1.0.0": manifest})
			run, err := startRun(t.Context(), mgr, "sess-1", manifest.ID, manifest.Version)
			testutil.FailErr(t, "start report run", err)
			id := seedTopologyCompletion(t, mgr, run, true, tc.edit)
			testutil.FailErr(t, "reject unrelated completion", mgr.Reports.MaybeDeliverTopologyReport(t.Context(), run.SessionID, id))
			after, err := mgr.Store.Runs.Get(t.Context(), run.ID)
			testutil.FailErr(t, "read report run", err)
			vars, err := mgr.Store.Runs.GetScaffoldVars(t.Context(), run.ID)
			testutil.FailErr(t, "read report gates", err)
			if after.Status != api.WorkflowRunStatusRunning || workflowgates.SatisfiedInVars(vars, "topology_report_delivered") {
				t.Fatalf("unrelated completion delivered report: %+v", after)
			}
			valid := seedTopologyCompletion(t, mgr, run, true, nil)
			testutil.FailErr(t, "deliver valid completion", mgr.Reports.MaybeDeliverTopologyReport(t.Context(), run.SessionID, valid))
			after, err = mgr.Store.Runs.Get(t.Context(), run.ID)
			testutil.FailErr(t, "read delivered run", err)
			if after.Status != api.WorkflowRunStatusComplete {
				t.Fatalf("valid report did not complete run: %+v", after)
			}
		})
	}
}

func withDefects(m *api.Message) {
	m.CompletionReport.Defects = []api.CompletionReportDefect{{
		Code: api.CompletionReportDefectReportClaimUnreported, Reason: "claims need a finding", Subjects: []string{"c1 (failed)"}, Count: 1,
	}}
}

// A report stored with document defects ends its run as not accepted,
// without satisfying the delivery gate, and stays downloadable.
func TestReportWithDefectsFailsTheRunAsNotAccepted(t *testing.T) {
	mgr, _, _, _ := testManagerWithRegistry(t)
	manifest := topologyReportTestManifest()
	manifest.Controls.Report = &workflowdef.ReportControls{Enabled: true}
	mgr.Resolver.Overlay = workflowdef.NewRegistry(map[string]workflowdef.Manifest{"reporttest@1.0.0": manifest})
	run, err := startRun(t.Context(), mgr, "sess-1", manifest.ID, manifest.Version)
	testutil.FailErr(t, "start report run", err)
	id := seedTopologyCompletion(t, mgr, run, true, withDefects)
	testutil.FailErr(t, "settle unaccepted report", mgr.Reports.MaybeDeliverTopologyReport(t.Context(), run.SessionID, id))
	after, err := mgr.Store.Runs.Get(t.Context(), run.ID)
	testutil.FailErr(t, "read settled run", err)
	if after.Status != api.WorkflowRunStatusFailed || after.Failure == nil ||
		after.Failure.Code != runstate.ReportNotAcceptedFailureCode || after.Failure.Phase != "report" || after.Failure.Retryable {
		t.Fatalf("run = %+v failure = %+v, want failed as not accepted in report", after, after.Failure)
	}
	vars, err := mgr.Store.Runs.GetScaffoldVars(t.Context(), run.ID)
	testutil.FailErr(t, "read report gates", err)
	if workflowgates.SatisfiedInVars(vars, "topology_report_delivered") {
		t.Fatal("an unaccepted report satisfied the delivery gate")
	}
	available, err := mgr.Presentation.ReportAvailable(t.Context(), run.ID)
	testutil.FailErr(t, "authorize unaccepted report", err)
	if !available {
		t.Fatal("unaccepted report must stay downloadable")
	}
}

func TestReportWithAdvisoryDefectCompletesRun(t *testing.T) {
	mgr, _, _, _ := testManagerWithRegistry(t)
	manifest := topologyReportTestManifest()
	manifest.Controls.Report = &workflowdef.ReportControls{Enabled: true}
	mgr.Resolver.Overlay = workflowdef.NewRegistry(map[string]workflowdef.Manifest{"reporttest@1.0.0": manifest})
	run, err := startRun(t.Context(), mgr, "sess-1", manifest.ID, manifest.Version)
	testutil.FailErr(t, "start report run", err)
	advisory := func(m *api.Message) {
		m.CompletionReport.Defects = []api.CompletionReportDefect{{
			Code:     api.CompletionReportDefectReportFenceUnreadable,
			Reason:   "unrecognized non-substantive member",
			Subjects: []string{"headline_note"},
			Count:    1,
		}}
	}
	id := seedTopologyCompletion(t, mgr, run, true, advisory)
	testutil.FailErr(t, "deliver report with advisory defect", mgr.Reports.MaybeDeliverTopologyReport(t.Context(), run.SessionID, id))
	after, err := mgr.Store.Runs.Get(t.Context(), run.ID)
	testutil.FailErr(t, "read settled run", err)
	if after.Status != api.WorkflowRunStatusComplete {
		t.Fatalf("run status = %q, want complete", after.Status)
	}
	if after.CurrentPhase != "done" {
		t.Fatalf("phase = %q, want done", after.CurrentPhase)
	}
}

func TestLateReportCannotCompleteReplacementRun(t *testing.T) {
	mgr, _, _, _ := testManagerWithRegistry(t)
	manifest := topologyReportTestManifest()
	mgr.Resolver.Overlay = workflowdef.NewRegistry(map[string]workflowdef.Manifest{"reporttest@1.0.0": manifest})
	old, err := startRun(t.Context(), mgr, "sess-1", manifest.ID, manifest.Version)
	testutil.FailErr(t, "start original run", err)
	messageID := seedTopologyCompletion(t, mgr, old, false, nil)
	_, err = mgr.Controls.Cancel(t.Context(), old.ID, "replaced")
	testutil.FailErr(t, "cancel original run", err)
	replacement, err := startRun(t.Context(), mgr, "sess-1", manifest.ID, manifest.Version)
	testutil.FailErr(t, "start replacement run", err)
	testutil.FailErr(t, "handle late completion", mgr.Reports.MaybeDeliverTopologyReport(t.Context(), old.SessionID, messageID))
	after, err := mgr.Store.Runs.Get(t.Context(), replacement.ID)
	testutil.FailErr(t, "read replacement", err)
	if after.Status != api.WorkflowRunStatusRunning || after.CurrentPhase != "report" {
		t.Fatalf("late completion advanced replacement: %+v", after)
	}
}

func TestSuccessfulTurnWithoutCloseoutDoesNotDeliverReport(t *testing.T) {
	mgr, _, _, _ := testManagerWithRegistry(t)
	manifest := topologyReportTestManifest()
	mgr.Resolver.Overlay = workflowdef.NewRegistry(map[string]workflowdef.Manifest{"reporttest@1.0.0": manifest})
	run, err := startRun(t.Context(), mgr, "sess-1", manifest.ID, manifest.Version)
	testutil.FailErr(t, "start report run", err)
	testutil.FailErr(t, "finish turn without closeout", mgr.Reports.MaybeDeliverTopologyReport(t.Context(), run.SessionID, ""))
	after, err := mgr.Store.Runs.Get(t.Context(), run.ID)
	testutil.FailErr(t, "read unfinished run", err)
	if after.Status != api.WorkflowRunStatusRunning {
		t.Fatalf("turn without closeout completed run: %+v", after)
	}
}

func TestRecoverOpenRunsStartupUsefulSteps(t *testing.T) {
	t.Run("resumes_answered_request", func(t *testing.T) {
		mgr, _, _, _ := testManagerWithRegistry(t)
		manifest := workflowdef.FinalizeManifest(workflowdef.Manifest{
			ID: "startup-resume-req", Version: "1.0.0",
			Request: &workflowdef.ManifestRequest{Cadence: workflowdef.RequestCadenceOnce, Question: "What next?"},
			PhaseDefs: []workflowdef.PhaseDef{
				{ID: "work", ActivityLabel: "Work", Next: "done"},
				{ID: "done", ActivityLabel: "Done", Terminal: true},
			},
		})
		mgr.Resolver.Overlay = workflowdef.NewRegistry(map[string]workflowdef.Manifest{"startup-resume-req@1.0.0": manifest})
		run, err := mgr.Starts.StartHuman(t.Context(), "sess-1", api.StartWorkflowRunRequest{
			WorkflowID: "startup-resume-req", WorkflowVersion: "1.0.0",
		})
		testutil.FailErr(t, "StartHuman", err)

		wakeCount := 0
		mgr.Children.EnsurePhaseWork = func(_ context.Context, active *api.WorkflowRun, req PhaseWorkRequest) (WakeOutcome, error) {
			if active.ID == run.ID && req.NudgeCoordinator {
				wakeCount++
				return WakeOutcomeWoken, nil
			}
			return WakeOutcomeHeld, nil
		}
		vars, err := mgr.Store.Runs.GetScaffoldVars(t.Context(), run.ID)
		testutil.FailErr(t, "GetScaffoldVars", err)
		vars = runstate.SetRequestState(vars, manifest.Request, runstate.RequestStatusResolved, "ship it", "explicit", 1, false)
		testutil.FailErr(t, "UpdateVars", mgr.Store.State.UpdateVars(t.Context(), run, "", vars))

		testutil.FailErr(t, "RecoverOpenRuns", mgr.Children.RecoverOpenRuns(t.Context()))

		vars, err = mgr.Store.Runs.GetScaffoldVars(t.Context(), run.ID)
		testutil.FailErr(t, "GetScaffoldVars after RecoverOpenRuns", err)
		if !runstate.RequestPhaseActive(vars) {
			t.Fatal("expected RequestPhaseActive after RecoverOpenRuns")
		}
		if wakeCount != 1 {
			t.Fatalf("wake count after RecoverOpenRuns = %d, want 1", wakeCount)
		}
	})

	for _, tc := range []struct {
		name      string
		edit      func(*api.Message)
		want      api.WorkflowRunStatus
		available bool
	}{
		{"earlier_phase_stays_running", func(m *api.Message) { m.CompletionReport.Phase = "research" }, api.WorkflowRunStatusRunning, false},
		{"delivers_committed_report", nil, api.WorkflowRunStatusComplete, true},
		{"fails_unaccepted_report", withDefects, api.WorkflowRunStatusFailed, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			mgr, _, _, _ := testManagerWithRegistry(t)
			manifest := topologyReportTestManifest()
			manifest.Controls.Report = &workflowdef.ReportControls{Enabled: true}
			mgr.Resolver.Overlay = workflowdef.NewRegistry(map[string]workflowdef.Manifest{"reporttest@1.0.0": manifest})
			run, err := startRun(t.Context(), mgr, "sess-1", manifest.ID, manifest.Version)
			testutil.FailErr(t, "start report run", err)
			seedTopologyCompletion(t, mgr, run, true, tc.edit)
			testutil.FailErr(t, "ack initial wake", mgr.Children.AcknowledgePhaseEntry(t.Context(), run.ID, 1, run.CurrentPhase))
			testutil.FailErr(t, "RecoverOpenRuns", mgr.Children.RecoverOpenRuns(t.Context()))
			after, err := mgr.Store.Runs.Get(t.Context(), run.ID)
			testutil.FailErr(t, "read recovered run", err)
			if after.Status != tc.want {
				t.Fatalf("recovered status = %s, want %s", after.Status, tc.want)
			}
			available, err := mgr.Presentation.ReportAvailable(t.Context(), run.ID)
			testutil.FailErr(t, "read recovered report availability", err)
			if available != tc.available {
				t.Fatalf("recovered report available = %v, want %v", available, tc.available)
			}
		})
	}
}

func TestRecoverReportDeliveryWithSecondUnmetGateSettlesAndWakes(t *testing.T) {
	mgr, sessStore, blueprintMgr, _ := testManagerWithRegistry(t)
	manifest := workflowdef.FinalizeManifest(workflowdef.Manifest{
		ID:      "report-two-gates",
		Version: "1.0.0",
		Controls: workflowdef.ManifestControls{
			PhaseAdvance: workflowdef.PhaseAdvanceHost,
			Report:       &workflowdef.ReportControls{Enabled: true},
		},
		PhaseDefs: []workflowdef.PhaseDef{
			{
				ID:           "report",
				CompleteWhen: vocabulary.CompleteWhenGatesSatisfied,
				Gates:        []string{"topology_report_delivered", "human_approval"},
				Next:         "done",
			},
			{ID: "done", Terminal: true, CompleteWhen: "orchestration_complete"},
		},
	})
	overlay := workflowdef.NewRegistry(map[string]workflowdef.Manifest{"report-two-gates@1.0.0": manifest})
	mgr.Resolver.Overlay = overlay

	ctx := t.Context()
	run, err := startRun(ctx, mgr, "sess-1", manifest.ID, manifest.Version)
	testutil.FailErr(t, "startRun", err)
	seedTopologyCompletion(t, mgr, run, true, nil)

	runningWakes := 0
	mgr.Children.EnsurePhaseWork = func(_ context.Context, active *api.WorkflowRun, req PhaseWorkRequest) (WakeOutcome, error) {
		if active.ID == run.ID && req.NudgeCoordinator {
			runningWakes++
			return WakeOutcomeWoken, nil
		}
		return WakeOutcomeHeld, nil
	}

	// Reconcile twice while running: first delivers the report gate, second sees it already satisfied.
	for i := 1; i <= 2; i++ {
		got, err := mgr.Children.ReconcileRun(ctx, run.ID)
		if err != nil {
			t.Fatalf("ReconcileRun #%d error = %v, want nil", i, err)
		}
		if got == nil || got.Status != api.WorkflowRunStatusRunning || got.CurrentPhase != "report" {
			t.Fatalf("ReconcileRun #%d run = %+v, want running in report", i, got)
		}
	}
	vars, err := mgr.Store.Runs.GetScaffoldVars(ctx, run.ID)
	testutil.FailErr(t, "GetScaffoldVars", err)
	if !workflowgates.SatisfiedInVars(vars, "topology_report_delivered") {
		t.Fatal("topology_report_delivered gate should be satisfied")
	}
	if workflowgates.SatisfiedInVars(vars, "human_approval") {
		t.Fatal("human_approval gate should still be unmet")
	}
	if runningWakes != 1 {
		t.Fatalf("wakes while running = %d, want 1", runningWakes)
	}

	// Simulate a process restart with a fresh RunManager on the same store.
	rawDB, ok := testManagerDBs.Load(mgr)
	if !ok {
		t.Fatal("missing test DB handle")
	}
	restarted := NewManager(testRunStore(t, rawDB.(db.Handle)), sessStore, overlay, nil)
	restarted.Resolver.Overlay = overlay
	setTestRegistry(t, restarted, blueprintMgr, conditionstest.Dependencies())

	restartWakes := 0
	restarted.Children.EnsurePhaseWork = func(_ context.Context, active *api.WorkflowRun, req PhaseWorkRequest) (WakeOutcome, error) {
		if active.ID == run.ID && req.NudgeCoordinator {
			restartWakes++
			return WakeOutcomeWoken, nil
		}
		return WakeOutcomeHeld, nil
	}

	testutil.FailErr(t, "RecoverOpenRuns after restart", restarted.Children.RecoverOpenRuns(ctx))
	after, err := restarted.Store.Runs.Get(ctx, run.ID)
	testutil.FailErr(t, "Get after restart", err)
	if after.Status != api.WorkflowRunStatusRunning || after.CurrentPhase != "report" {
		t.Fatalf("after restart run = %+v, want running in report (pause_reason=%q)", after, after.PauseReason)
	}
	if restartWakes != 1 {
		t.Fatalf("wakes after restart = %d, want 1", restartWakes)
	}
}
