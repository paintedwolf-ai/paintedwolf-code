package wiring

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/lycaon/lycaon/internal/coordinator/surface"
	"github.com/lycaon/lycaon/internal/orchestration"
	"github.com/lycaon/lycaon/internal/testutil"
	workflowblueprintfiles "github.com/lycaon/lycaon/internal/workflow/blueprintfiles"
	workflowdef "github.com/lycaon/lycaon/internal/workflow/definition"
	"github.com/lycaon/lycaon/internal/workflow/runstate"
	"github.com/lycaon/lycaon/pkg/api"
)

func TestOptionsSlashRequestStartsFanOut(t *testing.T) {
	h := BuildForTest(t, WithAutoCompleteLegs(), WithoutCoordinatorLoop())
	ctx := context.Background()
	dir := h.ProjectDir(t, "options-slash")
	sess, err := h.CreateHarnessSession(t, api.CreateSessionRequest{Posture: api.SessionPostureOrchestrate}, dir)
	testutil.FailErr(t, "create session", err)
	_, handled, err := h.Workflows.Manager.Slash.TrySlashPrompt(ctx, sess.ID, "/options pick postgres over sqlite", "")
	testutil.FailErr(t, "TrySlashPrompt /options", err)
	if !handled {
		t.Fatal("expected /options slash handled")
	}
	run, err := h.Workflows.Manager.Store.Runs.ActiveBySession(ctx, sess.ID)
	testutil.FailErr(t, "GetActive", err)
	vars, err := h.Workflows.Manager.Store.Runs.GetScaffoldVars(ctx, run.ID)
	testutil.FailErr(t, "GetScaffoldVars", err)
	if got, _ := runstate.DotPathString(vars, "workflow_request.text"); got != "pick postgres over sqlite" {
		t.Fatalf("request = %q", got)
	}
	if got, _ := runstate.DotPathString(vars, "workflow_request.status"); got != "resolved" {
		t.Fatalf("request status = %q want resolved", got)
	}
	waitTopologyStageComplete(t, h.Workflows.Manager, run.ID, orchestration.TopologyBindStageFanOut)
}

func TestOptionsWorkflowEndToEnd(t *testing.T) {
	h := BuildForTest(t, WithAutoCompleteLegs(), WithoutCoordinatorLoop())
	ctx := h.OwnerCtx(t, context.Background())
	dir := h.ProjectDir(t, "options")
	sess, err := h.CreateHarnessSession(t, api.CreateSessionRequest{Posture: api.SessionPostureOrchestrate}, dir)
	testutil.FailErr(t, "create session", err)

	run, err := h.Workflows.Manager.Starts.StartHuman(ctx, sess.ID, api.StartWorkflowRunRequest{
		WorkflowID: "options", WorkflowVersion: "1.0.1",
	})
	testutil.FailErr(t, "StartHuman options", err)
	if run.CurrentPhase != "fan_out" {
		t.Fatalf("phase = %q want fan_out", run.CurrentPhase)
	}

	// Pending request input holds the initial topology phase.
	testutil.FailErr(t, "start pending topology", h.Server.Admin.Workflow.Topology.StartOrchestratedTopologyForRun(ctx, sess.ID, run))
	testutil.FailErr(t, "recover pending topology", h.Workflows.Manager.Children.RecoverOpenRuns(ctx))
	pendingCtx := t.Context()
	if err := h.Server.WaitForBackground(pendingCtx); err != nil {
		t.Fatalf("pending topology background work did not settle: %v", err)
	}

	preWorkers, err := h.Workers.Records.ByWorkflowRun(ctx, run.ID)
	testutil.FailErr(t, "ByWorkflowRun before request", err)
	if len(preWorkers) != 0 {
		t.Fatal("research fan-out started before the request was answered")
	}

	run, err = h.Workflows.Manager.Feedback.ResolveUserFeedback(ctx, sess.ID, run.ID, "workflow_request", "Pick the persistence layer; must stay embeddable and avoid new deps.")
	testutil.FailErr(t, "ResolveUserFeedback request", err)
	if run.CurrentPhase != "fan_out" && run.CurrentPhase != "judge" {
		t.Fatalf("phase = %q want fan_out or completed fan-out after request", run.CurrentPhase)
	}

	// Resolution launches the bound topology.
	waitTopologyStageComplete(t, h.Workflows.Manager, run.ID, orchestration.TopologyBindStageFanOut)
	WaitWorkflowPhase(t, ctx, h.Workflows.Manager, run.ID, "judge")
	settleCtx := t.Context()
	if err := h.Server.WaitForBackground(settleCtx); err != nil {
		t.Fatalf("topology background work did not settle: %v", err)
	}

	assertManifestBoundSurface(t, h, ctx, sess, surface.HostLoopWakeSentinel, "decision_adjudicate")

	workers := fanOutWorkersForRun(t, h, run.ID)
	assertFanOutWorkersMatchTopology(t, h, run.ID, workers)
	scaffoldTopologyOutput(t, h.Workflows.Manager, run.ID, orchestration.TopologyBindStageFanOut)

	vars, err := h.Workflows.Manager.Store.Runs.GetScaffoldVars(ctx, run.ID)
	testutil.FailErr(t, "GetScaffoldVars after fan_out", err)
	if got, _ := runstate.DotPathString(vars, "options.criterion"); got == "" {
		t.Fatal("options.criterion missing after fan_out")
	}

	installOptionsSelectionReport(t, dir, run.BlueprintPath, vars)

	// A non-terminal verdict keeps the judge phase open.
	needsRevision := map[string]string{"verdict": "NEEDS_REVISION", "winner": "undecided", "rationale": "the skeptic surfaced an unaddressed failure mode; re-research."}
	_, err = h.Workflows.Manager.Verdicts.RecordReviewLoopVerdict(ctx, sess.ID, needsRevision, nil, nil)
	testutil.FailErr(t, "RecordReviewLoopVerdict NEEDS_REVISION", err)
	run, err = h.Workflows.Manager.Store.Runs.Get(ctx, run.ID)
	testutil.FailErr(t, "Get run after NEEDS_REVISION", err)
	if run.CurrentPhase != "judge" {
		t.Fatalf("phase = %q want judge (non-terminal verdict must hold)", run.CurrentPhase)
	}

	skepticChild := appendSucceededReviewAgent(t, h, ctx, sess, "skeptic", "")

	// A grounded terminal verdict advances the judge phase.
	verdict := map[string]string{"verdict": "SELECTED", "winner": "Approach B", "rationale": "B survives the skeptic on integration boundaries."}
	selected, err := h.Workflows.Manager.Verdicts.RecordReviewLoopVerdict(ctx, sess.ID, verdict,
		[]api.CitationGroundingCitedEvidence{reviewerCitation(skepticChild, "skeptic")}, nil)
	testutil.FailErr(t, "RecordReviewLoopVerdict SELECTED", err)
	run, err = h.Workflows.Manager.Store.Runs.Get(ctx, run.ID)
	testutil.FailErr(t, "Get run after judge verdict", err)
	if run.CurrentPhase != "select" {
		t.Fatalf("phase = %q want select (terminal verdict should advance); verdict outcome = %+v", run.CurrentPhase, selected)
	}

	content, _ := workflowblueprintfiles.ResolveContent(ctx, run, dir, run.BlueprintPath)
	run, err = h.Workflows.Manager.Approvals.SyncHumanApproval(ctx, run.ID, dir, workflowdef.HashBlueprintContent(content))
	testutil.FailErr(t, "SyncHumanApproval", err)
	if run.CurrentPhase != "done" {
		t.Fatalf("phase = %q want done", run.CurrentPhase)
	}

	run, err = h.Workflows.Manager.Phases.TryAutoAdvance(ctx, run.ID)
	testutil.FailErr(t, "TryAutoAdvance done", err)
	run, err = h.Workflows.Manager.Store.Runs.Get(ctx, run.ID)
	testutil.FailErr(t, "Get run after select", err)
	if run.Status != api.WorkflowRunStatusComplete {
		t.Fatalf("status = %q want complete (phase=%q)", run.Status, run.CurrentPhase)
	}
}

func installOptionsSelectionReport(t *testing.T, projectDir, blueprintPath string, vars map[string]any) {
	t.Helper()
	criterion, _ := runstate.DotPathString(vars, "options.criterion")
	content := "---\ncriterion: " + criterion + "\nwinner: Approach B\n---\n\n# Selection\n\nApproach B wins on integration boundaries.\n"
	path := filepath.Join(projectDir, filepath.FromSlash(blueprintPath))
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		testutil.FailErr(t, "mkdir overlay", err)
	}
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		testutil.FailErr(t, "write selection report", err)
	}
}
