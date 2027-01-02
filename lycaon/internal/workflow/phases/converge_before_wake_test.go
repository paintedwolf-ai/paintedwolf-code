package phases_test

import (
	"context"
	"testing"

	"github.com/lycaon/lycaon/internal/events"
	"github.com/lycaon/lycaon/internal/session/store"
	"github.com/lycaon/lycaon/internal/testdbfixture"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/vocabulary"
	workflow "github.com/lycaon/lycaon/internal/workflow"
	workflowdef "github.com/lycaon/lycaon/internal/workflow/definition"
	workflowpersistence "github.com/lycaon/lycaon/internal/workflow/persistence"
	"github.com/lycaon/lycaon/pkg/api"
)

func TestFinishPhaseEntryConvergesTransientObligationPhaseBeforeWake(t *testing.T) {
	sqlDB := testdbfixture.Open(t, "converge-before-wake.db")
	sessStore := store.NewSQL(sqlDB)
	hub := events.NewMemoryHub()
	wfStore := workflowpersistence.New(sqlDB)

	manifest := workflowdef.FinalizeManifest(workflowdef.Manifest{
		ID:       "transient-converge",
		Version:  "1.0.0",
		Controls: workflowdef.ManifestControls{PhaseAdvance: workflowdef.PhaseAdvanceHost},
		PhaseDefs: []workflowdef.PhaseDef{
			{
				ID:                 "start",
				AdvanceWhenGateMet: api.AdvanceWhenGateMetCoordinator,
				Next:               "transient",
			},
			{
				ID:           "transient",
				CompleteWhen: vocabulary.CompleteWhenGatesSatisfied,
				Gates:        []string{workflowdef.ObligationGateLeaf("scan")},
				OnEnter: workflowdef.PhaseOnEnter{Obligations: []workflowdef.ObligationDef{{
					Kind: "scan", Params: map[string]any{"categories": []any{"security"}},
				}}},
				Next: "settled",
			},
			{
				ID:           "settled",
				CompleteWhen: "user_feedback_received:settled",
				Next:         "done",
			},
			{ID: "done", Terminal: true, CompleteWhen: "orchestration_complete"},
		},
	})
	manifestReg := workflowdef.NewRegistry(map[string]workflowdef.Manifest{
		workflowdef.ManifestKey(manifest.ID, manifest.Version): manifest,
	})
	mgr := workflow.NewManager(wfStore, sessStore, manifestReg, &events.Publisher{Hub: hub})
	obligation := &stubWorkflowObligation{
		status: api.WorkflowRunObligation{
			Kind:   "scan",
			Status: "complete",
		},
	}
	wireTestObligation(t, mgr, obligation)

	ctx := t.Context()
	dir := t.TempDir()
	testdbseed.InsertProjectRoot(t, sqlDB, testdbseed.DefaultProjectID, dir)
	sess, err := sessStore.Sessions.Create(ctx, api.CreateSessionRequest{}, testdbseed.DefaultProjectID)
	testutil.FailErr(t, "create session", err)

	ch, unsub, err := hub.Subscribe(ctx, events.Subscription{Project: sess.ProjectID, Viewer: testutil.HostOwner()})
	testutil.FailErr(t, "subscribe hub", err)
	defer unsub()

	run, err := mgr.Starts.StartHuman(ctx, sess.ID, api.StartWorkflowRunRequest{
		WorkflowID: "transient-converge", WorkflowVersion: "1.0.0",
	})
	testutil.FailErr(t, "StartHuman", err)
	_ = drainPhaseAdvancedEvents(t, ch)

	var wakes []string
	mgr.Children.EnsurePhaseWork = func(_ context.Context, r *api.WorkflowRun, _ workflow.PhaseWorkRequest) (workflow.WakeOutcome, error) {
		wakes = append(wakes, r.CurrentPhase)
		return workflow.WakeOutcomeWoken, nil
	}

	advanced, err := mgr.Phases.Advance(ctx, run.ID)
	testutil.FailErr(t, "Advance", err)
	if advanced.CurrentPhase != "settled" {
		t.Fatalf("CurrentPhase = %q, want settled", advanced.CurrentPhase)
	}
	for _, phase := range wakes {
		if phase == "transient" {
			t.Fatalf("WakePhase called for transient phase before convergence: wakes=%v", wakes)
		}
	}
	if len(wakes) != 1 || wakes[0] != "settled" {
		t.Fatalf("wakes = %v, want [settled]", wakes)
	}
	evs := drainPhaseAdvancedEvents(t, ch)
	for _, ev := range evs {
		if ev.Phase == "transient" {
			t.Fatalf("published phase_advanced for transient phase before convergence: events=%+v", evs)
		}
	}
}
