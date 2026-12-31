package blueprints_test

import (
	"context"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/blueprint"
	"github.com/lycaon/lycaon/internal/conditions"
	"github.com/lycaon/lycaon/internal/settingsoverlay"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	workflowblueprints "github.com/lycaon/lycaon/internal/workflow/blueprints"
	workflowdef "github.com/lycaon/lycaon/internal/workflow/definition"
	"github.com/lycaon/lycaon/internal/workflow/runstate"
	"github.com/lycaon/lycaon/pkg/api"
)

func TestPlanStartMintsConventionPath(t *testing.T) {
	mgr, sessionID, _, repositories := testWorkflowManager(t)
	ctx := context.Background()
	testutil.FailErr(t, "nil SyncBlueprintTranscript", (&workflowblueprints.Service{}).SyncBlueprintTranscript(ctx, "", "", false))
	if _, err := mgr.Blueprints.ResolvePlanForStart(ctx, api.StartWorkflowRunRequest{}, testdbseed.DefaultProjectID, "", "plan", "", ""); err != nil {
		t.Fatalf("ResolvePlanForStart without session: %v", err)
	}
	testutil.FailErr(t, "seed user intent message", repositories.Transcript.AppendMessages(ctx, sessionID, api.Message{
		ID: "user-1", Role: api.MessageRoleUser, Content: "Design the blueprint",
	}))
	run, err := mgr.Starts.StartHuman(ctx, sessionID, api.StartWorkflowRunRequest{
		WorkflowID: "plan", WorkflowVersion: "1.0.1",
	})
	testutil.FailErr(t, "StartHuman plan", err)
	path := filepath.ToSlash(strings.TrimSpace(run.BlueprintPath))
	if path == "" {
		t.Fatal("expected minted blueprint path")
	}
	if path == settingsoverlay.DirName()+"/blueprints/blueprint.md" {
		t.Fatalf("plan must not force blueprint.md; got %q", path)
	}
	if err := blueprint.ValidateConventionPath(path); err != nil {
		t.Fatalf("path %q: %v", path, err)
	}
}

func TestOptionsStartUsesFixedBlueprintPath(t *testing.T) {
	mgr, sessionID, _, _ := testWorkflowManager(t)
	ctx := context.Background()
	run, err := mgr.Starts.StartHuman(ctx, sessionID, api.StartWorkflowRunRequest{
		WorkflowID: "options", WorkflowVersion: "1.0.1",
	})
	testutil.FailErr(t, "StartHuman options", err)
	want := settingsoverlay.Rel("blueprints/options-selection.md")
	if filepath.ToSlash(run.BlueprintPath) != want {
		t.Fatalf("BlueprintPath = %q want %q", run.BlueprintPath, want)
	}
}

func TestNotifyBlueprintPathWrittenAdvancesExpand(t *testing.T) {
	mgr, sessStore, blueprintMgr, _ := testManager(t)
	setTestRegistry(t, mgr, blueprintMgr, conditions.RegistryDeps{})
	ctx := context.Background()
	sess, err := sessStore.Sessions.Create(ctx, api.CreateSessionRequest{
		Posture:   api.SessionPostureBuild,
		ProjectID: testdbseed.DefaultProjectID,
	}, testdbseed.DefaultProjectID)
	testutil.FailErr(t, "Create session", err)
	sessionID := sess.ID
	run, err := startPlanRun(ctx, mgr, sessionID)
	testutil.FailErr(t, "start plan", err)
	run = completePlanIntakeT(ctx, t, mgr, run)
	run, err = completePlanResearchAtDepthNone(ctx, mgr, run)
	testutil.FailErr(t, "complete research at depth none", err)
	if run.CurrentPhase != "expand" {
		t.Fatalf("phase = %q want expand", run.CurrentPhase)
	}
	seedValidPlanContent(t, blueprintMgr, run.BlueprintPath)
	mgr.Blueprints.NotifyBlueprintPathWritten(ctx, sessionID, "", run.BlueprintPath)
	run, err = mgr.Store.Runs.Get(ctx, run.ID)
	testutil.FailErr(t, "Get after notify", err)
	if run.CurrentPhase == "expand" {
		t.Fatal("bound write must advance past expand")
	}
	msgs, err := sessStore.Transcript.GetMessages(ctx, sessionID)
	testutil.FailErr(t, "GetMessages after notify", err)
	card, ok := findBlueprintTranscriptMessage(msgs, run.BlueprintPath)
	if !ok || card.Blueprint == nil {
		t.Fatal("expected blueprint transcript card after notify")
	}
	if card.Blueprint.Phase == api.BlueprintCardPhaseDrafting {
		t.Fatalf("blueprint card after committed advance still shows pre-advance phase: %+v", card.Blueprint)
	}
}

func TestNotifyRetargetsProvisionalPathOnce(t *testing.T) {
	mgr, sessStore, blueprintMgr, _ := testManager(t)
	setTestRegistry(t, mgr, blueprintMgr, conditions.RegistryDeps{})
	ctx := workflowCaller(t, sessStore)
	sess, err := sessStore.Sessions.Create(ctx, api.CreateSessionRequest{
		Posture:   api.SessionPostureBuild,
		ProjectID: testdbseed.DefaultProjectID,
	}, testdbseed.DefaultProjectID)
	testutil.FailErr(t, "Create session", err)
	if _, err := mgr.Blueprints.ResolvePlanForStart(ctx, api.StartWorkflowRunRequest{}, testdbseed.DefaultProjectID, settingsoverlay.Rel("blueprints/empty-session.md"), "options", "", ""); err != nil {
		t.Fatalf("ResolvePlanForStart empty sessionID: %v", err)
	}
	titledSess, err := sessStore.Sessions.Create(ctx, api.CreateSessionRequest{
		Posture:   api.SessionPostureBuild,
		ProjectID: testdbseed.DefaultProjectID,
	}, testdbseed.DefaultProjectID)
	testutil.FailErr(t, "Create titled session", err)
	testutil.FailErr(t, "seed titled session message", sessStore.Transcript.AppendMessages(ctx, titledSess.ID, api.Message{
		ID: "u1", Role: api.MessageRoleUser, Content: "Design the blueprint",
	}))
	if _, err := mgr.Blueprints.ResolvePlanForStart(ctx, api.StartWorkflowRunRequest{}, testdbseed.DefaultProjectID, settingsoverlay.Rel("blueprints/titled-session.md"), "options", titledSess.ID, ""); err != nil {
		t.Fatalf("ResolvePlanForStart titled session: %v", err)
	}
	run, err := mgr.Starts.StartHuman(ctx, sess.ID, api.StartWorkflowRunRequest{
		WorkflowID: "plan", WorkflowVersion: "1.0.1",
	})
	testutil.FailErr(t, "start plan", err)
	if !blueprint.IsProvisionalPath(run.BlueprintPath) {
		t.Fatalf("start path %q should be provisional", run.BlueprintPath)
	}
	run, err = mgr.Feedback.ResolveUserFeedback(ctx, sess.ID, run.ID, runstate.WorkflowRequestFeedbackID, "retarget this blueprint")
	testutil.FailErr(t, "resolve workflow request", err)
	run, err = completePlanResearchAtDepthNone(ctx, mgr, run)
	testutil.FailErr(t, "complete research at depth none", err)
	from := run.BlueprintPath
	testutil.FailErr(t, "sync provisional transcript", mgr.Blueprints.SyncBlueprintTranscript(ctx, run.ProjectID, from, false))
	seedValidPlanContent(t, blueprintMgr, from)
	mgr.Blueprints.NotifyBlueprintPathWritten(ctx, sess.ID, "", from)
	run, err = mgr.Store.Runs.Get(ctx, run.ID)
	testutil.FailErr(t, "Get after retarget", err)
	if run.BlueprintPath == from {
		t.Fatal("provisional path must retarget once a title is declared")
	}
	if blueprint.IsProvisionalPath(run.BlueprintPath) {
		t.Fatalf("retargeted path still provisional: %q", run.BlueprintPath)
	}
	if _, err := blueprintMgr.Get(ctx, run.ProjectID, run.BlueprintPath); err != nil {
		testutil.FailErr(t, "get retargeted file", err)
	}
	if _, err := blueprintMgr.Get(ctx, run.ProjectID, from); err == nil {
		t.Fatal("old provisional path must be gone")
	}
	mgr.Blueprints.TranscriptStore = nil
	testutil.FailErr(t, "rebind without transcript store", mgr.Blueprints.RebindBlueprintPath(ctx, run.ProjectID, run.BlueprintPath, settingsoverlay.Rel("blueprints/rebound.md")))
}

func TestNotifyBlueprintPathWrittenNonBoundNoop(t *testing.T) {
	mgr, sessionID, _, _ := testWorkflowManager(t)
	ctx := context.Background()
	run, err := startPlanRun(ctx, mgr, sessionID)
	testutil.FailErr(t, "start plan", err)
	run = completePlanIntakeT(ctx, t, mgr, run)
	run, err = completePlanResearchAtDepthNone(ctx, mgr, run)
	testutil.FailErr(t, "complete research at depth none", err)
	phase := run.CurrentPhase
	mgr.Blueprints.NotifyBlueprintPathWritten(ctx, sessionID, "", settingsoverlay.DirName()+"/blueprints/other.md")
	run, err = mgr.Store.Runs.Get(ctx, run.ID)
	testutil.FailErr(t, "Get", err)
	if run.CurrentPhase != phase {
		t.Fatalf("non-bound write advanced phase %q → %q", phase, run.CurrentPhase)
	}
}

func TestStampHumanApprovalUsesRunBlueprintPath(t *testing.T) {
	cfg := &workflowdef.HumanApprovalConfig{Blueprint: settingsoverlay.Rel("blueprints/blueprint.md")}
	vars := runstate.StampHumanApprovalPhase(nil, cfg, settingsoverlay.DirName()+"/blueprints/weather-abcd1234.md")
	got, _ := runstate.DotPathString(vars, "human_approval.blueprint_path")
	if got != settingsoverlay.DirName()+"/blueprints/weather-abcd1234.md" {
		t.Fatalf("stamped path = %q", got)
	}
}
