package workflows

import (
	"context"
	"slices"
	"testing"
	"time"

	"github.com/lycaon/lycaon/test/wiring"

	"github.com/google/uuid"

	"github.com/lycaon/lycaon/internal/coordinator/anchor"
	"github.com/lycaon/lycaon/internal/coordinator/inject"
	"github.com/lycaon/lycaon/internal/prompts"
	"github.com/lycaon/lycaon/internal/prompts/promptstest"
	"github.com/lycaon/lycaon/internal/sandbox"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/toolsurface"
	"github.com/lycaon/lycaon/internal/workflow/runstate/runstatetest"
	"github.com/lycaon/lycaon/pkg/api"
)

func TestWorkflowVersionDualRun_Concurrent100And200Isolation(t *testing.T) {
	h := wiring.BuildForTest(t, wiring.WithAutoCompleteLegs(), wiring.WithoutCoordinatorLoop())
	ctx := context.Background()
	dirA := h.ProjectDir(t, "security-survey-a")
	dirB := h.ProjectDir(t, "security-survey-b")

	// Session A: runs 1.0.0
	sessA, err := h.CreateHarnessSession(t, api.CreateSessionRequest{Posture: api.SessionPostureVet}, dirA)
	testutil.FailErr(t, "create session A", err)

	now := time.Now().UTC()
	runIDA := "run-100-" + uuid.NewString()
	run100 := &api.WorkflowRun{
		ID:              runIDA,
		SessionID:       sessA.ID,
		WorkflowID:      "security-survey",
		WorkflowVersion: "1.0.0",
		Status:          api.WorkflowRunStatusRunning,
		CurrentPhase:    "challenge",
		CreatedAt:       now,
		UpdatedAt:       now,
		Revision:        1,
	}
	err = runstatetest.Start(ctx, h.Workflows.Manager.Store, run100, dirA, map[string]any{})
	testutil.FailErr(t, "create state for 1.0.0 run", err)

	// Session B: runs 2.0.0
	sessB, err := h.CreateHarnessSession(t, api.CreateSessionRequest{Posture: api.SessionPostureVet}, dirB)
	testutil.FailErr(t, "create session B", err)

	runIDB := "run-200-" + uuid.NewString()
	run200 := &api.WorkflowRun{
		ID:              runIDB,
		SessionID:       sessB.ID,
		WorkflowID:      "security-survey",
		WorkflowVersion: "2.0.0",
		Status:          api.WorkflowRunStatusRunning,
		CurrentPhase:    "challenge",
		CreatedAt:       now,
		UpdatedAt:       now,
		Revision:        1,
	}
	err = runstatetest.Start(ctx, h.Workflows.Manager.Store, run200, dirB, map[string]any{})
	testutil.FailErr(t, "create state for 2.0.0 run", err)

	// Verify both runs query anchors without interference
	match100 := anchor.RunMatch(wiring.RunSource(run100), "phase", "challenge")
	binding100, err := anchor.RegistryFor(ctx, sessA.ID).ResolveInform(anchor.PhaseEntered, match100)
	testutil.FailErr(t, "ResolveInform for 1.0.0", err)
	if binding100 == nil || binding100.Render != "coordinator-security-challenge" {
		t.Fatalf("expected coordinator-security-challenge for 1.0.0, got %+v", binding100)
	}

	match200 := anchor.RunMatch(wiring.RunSource(run200), "phase", "challenge")
	binding200, err := anchor.RegistryFor(ctx, sessB.ID).ResolveInform(anchor.PhaseEntered, match200)
	testutil.FailErr(t, "ResolveInform for 2.0.0", err)
	if binding200 == nil || binding200.Render != "coordinator-security-challenge" {
		t.Fatalf("expected coordinator-security-challenge for 2.0.0, got %+v", binding200)
	}

	// Session Live: no active workflow run, so GateObligations selects the live catalog.
	dirLive := h.ProjectDir(t, "security-survey-live")
	sessLive, err := h.CreateHarnessSession(t, api.CreateSessionRequest{Posture: api.SessionPostureVet}, dirLive)
	testutil.FailErr(t, "create live session", err)

	// Each run resolves its own sealed archive key.
	active100, err := h.Workflows.Manager.Policy.ActiveManifest(ctx, sessA.ID)
	if err != nil || active100.Archive != "security-survey/1.0.0" {
		t.Fatalf("1.0.0 run archive = %+v, want security-survey/1.0.0", active100)
	}
	active200, err := h.Workflows.Manager.Policy.ActiveManifest(ctx, sessB.ID)
	if err != nil || active200.Archive != "security-survey/2.0.0" {
		t.Fatalf("2.0.0 run archive = %+v, want security-survey/2.0.0", active200)
	}

	profiles, err := sandbox.LoadToolProfiles()
	testutil.FailErr(t, "load tool profiles", err)
	plan := toolsurface.Compile([]string{"command", "summarize", "recall"}, nil)
	noTaskReader, err := prompts.NewReader(prompts.HostFacts{
		Profiles:    profiles,
		RootCount:   1,
		HasGit:      true,
		SessionMode: "agent",
	}, prompts.TurnProjection{
		ProfileID: "worker_readonly",
		Plan:      plan,
		Offered:   plan.ImmediateNames(),
	})
	testutil.FailErr(t, "build no-task reader", err)
	heldTaskReader, err := prompts.NewReader(promptstest.WithRecords(prompts.HostFacts{
		Profiles:    profiles,
		RootCount:   1,
		HasGit:      true,
		SessionMode: "agent",
	}), prompts.TurnProjection{
		ProfileID: prompts.CoordinatorProfileID,
		Declared:  true,
	})
	testutil.FailErr(t, "build held-task reader", err)

	const leaf = "evidence_passed:survey_challenged"
	frame := inject.CoordinatorTurnFrame{}
	frame.RunContext.FailedLeaves = []string{leaf}

	project := func(label, sessionID string, reader prompts.Reader) []string {
		t.Helper()
		obs, err := h.Sessions.Manager.Coordinator.Guidance.GateObligations(ctx, sessionID, frame, reader)
		testutil.FailErr(t, label, err)
		if len(obs) != 1 || obs[0].ID != leaf || len(obs[0].Satisfy) == 0 {
			t.Fatalf("%s: expected single nonempty obligation %q, got %+v", label, leaf, obs)
		}
		return obs[0].Satisfy
	}

	// Exercise A -> B -> live -> A through the real GateObligations archive selection path.
	steps100NoTask := project("1.0.0 no-task", sessA.ID, noTaskReader)
	steps100Held := project("1.0.0 held-task", sessA.ID, heldTaskReader)
	steps200NoTask := project("2.0.0 no-task", sessB.ID, noTaskReader)
	steps200Held := project("2.0.0 held-task", sessB.ID, heldTaskReader)
	stepsLiveNoTask := project("live no-task", sessLive.ID, noTaskReader)
	stepsLiveHeld := project("live held-task", sessLive.ID, heldTaskReader)
	steps100Again := project("1.0.0 repeat", sessA.ID, noTaskReader)

	// Both sealed archives remain unconditional across task capability variation, while live branches on it.
	if !slices.Equal(steps100NoTask, steps100Held) {
		t.Fatalf("1.0.0 sealed projection varied with task capability: noTask=%v held=%v", steps100NoTask, steps100Held)
	}
	if !slices.Equal(steps200NoTask, steps200Held) {
		t.Fatalf("2.0.0 sealed projection varied with task capability: noTask=%v held=%v", steps200NoTask, steps200Held)
	}
	if slices.Equal(stepsLiveNoTask, stepsLiveHeld) {
		t.Fatalf("live projection did not vary with task capability: noTask=%v held=%v", stepsLiveNoTask, stepsLiveHeld)
	}

	// Both sealed projections are distinct from each other and from at least one live branch, and A repeats stably.
	if slices.Equal(steps100NoTask, steps200NoTask) {
		t.Fatalf("1.0.0 and 2.0.0 sealed projections must differ: both=%v", steps100NoTask)
	}
	if slices.Equal(steps200NoTask, stepsLiveNoTask) && slices.Equal(steps200Held, stepsLiveHeld) {
		t.Fatalf("2.0.0 sealed projection was indistinguishable from live across both capability states: %v", steps200NoTask)
	}
	if !slices.Equal(steps100NoTask, steps100Again) {
		t.Fatalf("1.0.0 projection drifted after B and live queries: first=%v repeat=%v", steps100NoTask, steps100Again)
	}
}
