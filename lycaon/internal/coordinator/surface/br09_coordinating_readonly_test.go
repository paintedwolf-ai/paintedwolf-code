package surface_test

import (
	"testing"

	"github.com/lycaon/lycaon/internal/coordinator/anchor"
	"github.com/lycaon/lycaon/internal/coordinator/surface"
	"github.com/lycaon/lycaon/internal/coordinator/surfacecatalog"
	"github.com/lycaon/lycaon/internal/sandbox"
	"github.com/lycaon/lycaon/internal/settings"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/pkg/api"
)

func TestBR09OverlayAdjudicationHelperAndLimits(t *testing.T) {
	if !surface.IsOverlayAdjudication(surface.SurfaceImplementOverlayPromote) {
		t.Fatal("implement_overlay_promote must be overlay adjudication")
	}
	if !surface.IsOverlayAdjudication(surface.SurfaceImplementOverlayReview) {
		t.Fatal("implement_overlay_review must be overlay adjudication")
	}
	if surface.IsOverlayAdjudication(surface.SurfaceImplementPark) {
		t.Fatal("implement_park must not be overlay adjudication")
	}
	if got := surfacecatalog.ExecutionMode(surface.SurfaceImplementOverlayReview); got != surfacecatalog.ExecutionModeOrchestrate {
		t.Fatalf("surfacecatalog.ExecutionMode(implement_overlay_review) = %q, want %q", got, surfacecatalog.ExecutionModeOrchestrate)
	}
	lim := settings.SessionLimits{MaxIterations: 10, OverlayPromoteMaxIterations: 25}
	if got := surface.EffectivePromptLoopIterations(lim, surface.SurfaceImplementOverlayReview); got != 25 {
		t.Fatalf("EffectivePromptLoopIterations(implement_overlay_review) = %d, want 25", got)
	}
}

func TestBR09ResultsPendingMixedOverlap(t *testing.T) {
	cases := []struct {
		name  string
		state surface.ImplementSessionState
		want  int
	}{
		{
			name:  "empty",
			state: surface.ImplementSessionState{},
			want:  0,
		},
		{
			name: "same_write_job_in_both_sets_counts_once",
			state: surface.ImplementSessionState{
				PendingOverlayIDs: []string{"job-write-1"},
				DeliveredJobIDs:   []string{"job-write-1"},
				WorkersDelivered:  1,
			},
			want: 1,
		},
		{
			name: "acknowledged_write_overlay_plus_different_delivered_read_worker_counts_two",
			state: surface.ImplementSessionState{
				PendingOverlayIDs: []string{"job-write-ack"},
				DeliveredJobIDs:   []string{"job-read-unack"},
				WorkersDelivered:  1,
			},
			want: 2,
		},
		{
			name: "mixed_overlap_three_distinct_jobs",
			state: surface.ImplementSessionState{
				PendingOverlayIDs: []string{"job-a", "job-b"},
				DeliveredJobIDs:   []string{"job-a", "job-c"},
				WorkersDelivered:  2,
			},
			want: 3,
		},
		{
			name: "legacy_delivered_count_without_ids",
			state: surface.ImplementSessionState{
				WorkersDelivered: 2,
			},
			want: 2,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := surface.ResultsPending(tc.state); got != tc.want {
				t.Fatalf("ResultsPending(%+v) = %d, want %d", tc.state, got, tc.want)
			}
		})
	}
}

func TestBR09RoutingAndReadOnlyCommandEffectsBesideWorkers(t *testing.T) {
	table, err := surface.ShippedCoordinatorFlowTable()
	testutil.FailErr(t, "ShippedCoordinatorFlowTable", err)
	profiles, err := sandbox.LoadToolProfiles()
	testutil.FailErr(t, "LoadToolProfiles", err)
	readOnlyOnly, err := toolcontract.NewCommandEffects(toolcontract.CommandReadOnly)
	testutil.FailErr(t, "NewCommandEffects(read_only)", err)

	postures := api.AllSessionPostureValues()
	for _, inFlight := range []int{0, 1, 3} {
		for _, delivered := range []int{0, 1} {
			for _, pending := range []int{0, 1} {
				for _, posture := range postures {
					sess := &api.Session{Posture: posture, Mode: api.SessionModeAgent}
					state := surface.ImplementSessionState{
						WorkersInFlight:  inFlight,
						WorkersDelivered: delivered,
					}
					if pending > 0 {
						state.PendingOverlayIDs = []string{"ov-1"}
					}
					history := []api.Message{{
						Role:       api.MessageRoleUser,
						Origin:     api.MessageOriginUser,
						Visibility: api.MessageVisibilityTranscript,
						Content:    "continue",
					}}
					facts := surface.ComputeSurfaceFacts(api.CoordinatorRunContext{}, sess, history, state)
					ev, err := surface.EvaluateFlow(table, facts)
					testutil.FailErr(t, "EvaluateFlow", err)

					// Routing assertions.
					if inFlight > 0 && (delivered > 0 || pending > 0) {
						want := surface.SurfaceImplementOverlayReview
						if posture == api.SessionPostureVet {
							want = "observe_investigate"
						}
						if ev.SurfaceID != want {
							t.Fatalf("inFlight=%d delivered=%d pending=%d posture=%s: surface=%q want %q",
								inFlight, delivered, pending, posture, ev.SurfaceID, want)
						}
					} else if inFlight == 0 && (delivered > 0 || pending > 0) {
						want := surface.SurfaceImplementOverlayPromote
						if pending == 0 {
							want = toolcontract.SurfaceImplementInvestigate
						}
						if posture == api.SessionPostureVet {
							want = "observe_investigate"
						}
						if ev.SurfaceID != want {
							t.Fatalf("inFlight=%d delivered=%d pending=%d posture=%s: surface=%q want %q",
								inFlight, delivered, pending, posture, ev.SurfaceID, want)
						}
					}

					// No inline execution beside a worker (non-manifest-bound).
					if inFlight > 0 {
						eff, err := surfacecatalog.AdmittedCommandEffects(profiles, toolcontract.CoordinatorProfileID, ev.SurfaceID)
						testutil.FailErr(t, "AdmittedCommandEffects "+ev.SurfaceID, err)
						if eff&toolcontract.AllCommandEffects() != readOnlyOnly {
							t.Fatalf("inFlight=%d delivered=%d pending=%d posture=%s surface=%s: effects=%v want read_only only",
								inFlight, delivered, pending, posture, ev.SurfaceID, eff)
						}
					}
				}
			}
		}
	}

	// Manifest-bound workflow phase keeps its own surface when no overlay is pending.
	manifestFacts := surface.ComputeSurfaceFacts(
		api.CoordinatorRunContext{PhaseCoordinatorSurface: "plan_research"},
		&api.Session{Posture: api.SessionPostureBuild, Mode: api.SessionModeAgent},
		nil,
		surface.ImplementSessionState{WorkersInFlight: 1, WorkersDelivered: 1},
	)
	ev, err := surface.EvaluateFlow(table, manifestFacts)
	testutil.FailErr(t, "EvaluateFlow manifest-bound", err)
	if ev.SurfaceID != "plan_research" {
		t.Fatalf("manifest-bound surface = %q, want plan_research", ev.SurfaceID)
	}
}

func TestBR09DirectWorkReturnsPropertyAndLifecycle(t *testing.T) {
	table, err := surface.ShippedCoordinatorFlowTable()
	testutil.FailErr(t, "ShippedCoordinatorFlowTable", err)

	userMsg := api.Message{
		Role:       api.MessageRoleUser,
		Origin:     api.MessageOriginUser,
		Visibility: api.MessageVisibilityTranscript,
		Content:    "build it",
	}
	kickMsg := api.Message{
		Role:         api.MessageRoleUser,
		Kind:         api.MessageKindHostKick,
		HostSignalID: anchor.WorkerTaskFinished.String(),
		Content:      "worker finished",
	}

	cases := []struct {
		name    string
		runCtx  api.CoordinatorRunContext
		sess    *api.Session
		history []api.Message
		state   surface.ImplementSessionState
		want    bool
	}{
		{
			name:    "ambient_build_with_worker_and_pending",
			sess:    &api.Session{Posture: api.SessionPostureBuild, Mode: api.SessionModeAgent},
			history: []api.Message{userMsg, kickMsg},
			state:   surface.ImplementSessionState{WorkersInFlight: 1, WorkersDelivered: 1, PendingOverlayIDs: []string{"ov-1"}},
			want:    true,
		},
		{
			name:    "ambient_vet_never_returns_direct_writes",
			sess:    &api.Session{Posture: api.SessionPostureVet, Mode: api.SessionModeAgent},
			history: []api.Message{userMsg},
			state:   surface.ImplementSessionState{WorkersInFlight: 1},
			want:    false,
		},
		{
			name:    "ask_mode_never_returns_direct_writes",
			sess:    &api.Session{Posture: api.SessionPostureBuild, Mode: api.SessionModeAsk},
			history: []api.Message{userMsg},
			state:   surface.ImplementSessionState{WorkersInFlight: 1},
			want:    false,
		},
		{
			name:    "declared_orchestrate_workflow_never_returns_direct_writes",
			runCtx:  api.CoordinatorRunContext{WorkflowID: "wf-1", WorkflowDefaultExecutionMode: surfacecatalog.ExecutionModeOrchestrate},
			sess:    &api.Session{Posture: api.SessionPostureBuild, Mode: api.SessionModeAgent},
			history: []api.Message{userMsg},
			state:   surface.ImplementSessionState{WorkersInFlight: 2},
			want:    false,
		},
		{
			name:    "manifest_bound_phase_never_returns_direct_writes",
			runCtx:  api.CoordinatorRunContext{WorkflowID: "wf-1", PhaseCoordinatorSurface: "plan_research"},
			sess:    &api.Session{Posture: api.SessionPostureBuild, Mode: api.SessionModeAgent},
			history: []api.Message{userMsg},
			state:   surface.ImplementSessionState{WorkersInFlight: 1},
			want:    false,
		},
		{
			name:    "compose_draft_hard_block_never_returns_direct_writes",
			runCtx:  api.CoordinatorRunContext{HasComposeDraft: true},
			sess:    &api.Session{Posture: api.SessionPostureBuild, Mode: api.SessionModeAgent},
			history: []api.Message{userMsg},
			state:   surface.ImplementSessionState{WorkersInFlight: 1},
			want:    false,
		},
		{
			name:    "child_subroutine_hard_block_never_returns_direct_writes",
			runCtx:  api.CoordinatorRunContext{RunStatus: string(api.WorkflowRunStatusPausedOnChild)},
			sess:    &api.Session{Posture: api.SessionPostureBuild, Mode: api.SessionModeAgent},
			history: []api.Message{userMsg},
			state:   surface.ImplementSessionState{WorkersInFlight: 1},
			want:    false,
		},
		{
			name:    "declared_investigate_workflow_returns_direct_writes",
			runCtx:  api.CoordinatorRunContext{WorkflowID: "wf-1", WorkflowDefaultExecutionMode: surfacecatalog.ExecutionModeInvestigate},
			sess:    &api.Session{Posture: api.SessionPostureBuild, Mode: api.SessionModeAgent},
			history: []api.Message{userMsg},
			state:   surface.ImplementSessionState{WorkersInFlight: 1, PendingOverlayIDs: []string{"ov-1"}},
			want:    true,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := surface.DirectWorkReturns(table, tc.runCtx, tc.history, tc.state, tc.sess)
			if got != tc.want {
				t.Fatalf("DirectWorkReturns = %v, want %v", got, tc.want)
			}
			// Lifecycle check (I13): when DirectWorkReturns is true and worker/result counts
			// reach zero (after settling), ResolveTurnProfile must select a surface admitting product writes.
			if got {
				settled := tc.state
				settled.WorkersInFlight = 0
				settled.WorkersDelivered = 0
				settled.PendingOverlayIDs = nil
				settledHistory := []api.Message{userMsg}
				prof := surface.ResolveTurnProfile(tc.runCtx, tc.sess, settledHistory, settled)
				if !toolcontract.SurfaceAdmitsProductWrites(prof.SurfaceID) {
					t.Fatalf("DirectWorkReturns=true but settled surface %q does not admit product writes", prof.SurfaceID)
				}
			}
		})
	}
}
