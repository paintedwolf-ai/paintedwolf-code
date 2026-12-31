//go:build integration

package inputs_test

import (
	"context"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/conditions"
	"github.com/lycaon/lycaon/internal/coordinator/anchor"
	"github.com/lycaon/lycaon/internal/llm"
	"github.com/lycaon/lycaon/internal/session"
	"github.com/lycaon/lycaon/internal/session/store"
	"github.com/lycaon/lycaon/internal/settings"
	"github.com/lycaon/lycaon/internal/testdbfixture"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/testutil/extpackstest"
	"github.com/lycaon/lycaon/internal/tools/toolstest"
	"github.com/lycaon/lycaon/internal/workflow"
	workflowcomposition "github.com/lycaon/lycaon/internal/workflow/composition"
	workflowdef "github.com/lycaon/lycaon/internal/workflow/definition"
	workflowpersistence "github.com/lycaon/lycaon/internal/workflow/persistence"
	wire "github.com/lycaon/lycaon/pkg/api"
)

func feedbackFlowManifest() workflowdef.Manifest {
	return workflowdef.FinalizeManifest(workflowdef.Manifest{
		ID:      "feedback-flow",
		Version: "1.0.0",
		Controls: workflowdef.ManifestControls{
			PhaseAdvance: workflowdef.PhaseAdvanceHost,
		},
		PhaseDefs: []workflowdef.PhaseDef{{
			ID:           "clarify",
			CompleteWhen: "user_feedback_received:clarify",
			Next:         "done",
			OnEnter: workflowdef.PhaseOnEnter{
				RequestUserFeedback: &workflowdef.UserFeedbackPrompt{Prompt: "REST or GraphQL?"},
			},
		}, {ID: "done"}},
	})
}

func setupFeedbackIntegration(t *testing.T) (*workflow.RunManager, *session.Host, *wire.Session, context.Context) {
	t.Helper()
	sqlDB := testdbfixture.Open(t, "feedback-int.db")

	store := store.NewSQL(sqlDB)
	sessMgr := session.NewHost(store, session.Models{Client: llm.NewMockProvider(nil), Limits: settings.DefaultSessionLimits()}, toolstest.NewRegistry())
	testutil.FailErr(t, "install anchor registry", sessMgr.Coordinator.Guidance.InstallAnchorRegistry())

	manifest := feedbackFlowManifest()
	manifestReg := workflowdef.NewRegistry(map[string]workflowdef.Manifest{
		manifest.ID + "@" + manifest.Version: manifest,
	})
	wfMgr := workflow.NewManager(workflowpersistence.New(sqlDB), store, manifestReg, nil)
	reg, err := conditions.NewDefaultRegistry(conditions.RegistryDeps{})
	testutil.FailErr(t, "build conditions registry", err)
	wfMgr.SetConditionRegistry(reg)
	wfMgr.Feedback.OnFeedbackPending = func(_ context.Context, sessionID, _ string) {
		sessMgr.Coordinator.Guidance.Emit(context.Background(), sessionID, anchor.FeedbackPending, anchor.Envelope{})
	}

	dir := t.TempDir()

	testdbseed.InsertProjectRoot(t, sqlDB, testdbseed.DefaultProjectID, dir)

	sess, err := store.Sessions.Create(context.Background(), wire.CreateSessionRequest{
		Posture: wire.SessionPostureSpec,
	}, testdbseed.DefaultProjectID)
	testutil.FailErr(t, "create session in store", err)
	sessMgr.SetWorkflowDomains(&session.WorkflowDomains{Runs: wfMgr.Store.Runs, Policy: wfMgr.Policy, Ambient: wfMgr.Ambient, Blueprints: wfMgr.Blueprints, Batch: wfMgr.Batch, Slash: wfMgr.Slash, Requests: wfMgr.Requests, Feedback: wfMgr.Feedback, Transcript: wfMgr.Transcript, Asks: wfMgr.Asks, Fanout: wfMgr.Fanout, Phases: wfMgr.Phases, Reports: wfMgr.Reports, Recovery: wfMgr.Recovery, Cleanup: wfMgr})
	return wfMgr, sessMgr, sess, testdbseed.OwnerCaller(t, context.Background(), sqlDB)
}

func TestClarifyTemplateChatSatisfies(t *testing.T) {
	wfMgr, _, sess, _ := setupFeedbackIntegration(t)
	ctx := context.Background()
	run, err := wfMgr.Starts.StartHuman(ctx, sess.ID, wire.StartWorkflowRunRequest{
		WorkflowID: "feedback-flow", WorkflowVersion: "1.0.0",
	})
	testutil.FailErr(t, "wfMgr.Starts.StartHuman failed", err)
	if run.CurrentPhase != "clarify" {
		t.Fatalf("phase = %q", run.CurrentPhase)
	}
	if err := wfMgr.Feedback.TryResolveUserFeedback(ctx, sess.ID, "", testutil.HostOwner().ID, "Use GraphQL"); err != nil {
		testutil.FailErr(t, "wfMgr.Feedback.TryResolveUserFeedback failed", err)
	}
	run, err = wfMgr.Store.Runs.Get(ctx, run.ID)
	testutil.FailErr(t, "wfMgr.Presentation.Get failed", err)
	if run.CurrentPhase != "done" {
		t.Fatalf("phase = %q want done after chat feedback", run.CurrentPhase)
	}
}

func TestClarifyTemplateHTTPSatisfies(t *testing.T) {
	wfMgr, _, sess, ctx := setupFeedbackIntegration(t)
	run, err := wfMgr.Starts.StartHuman(ctx, sess.ID, wire.StartWorkflowRunRequest{
		WorkflowID: "feedback-flow", WorkflowVersion: "1.0.0",
	})
	testutil.FailErr(t, "wfMgr.Starts.StartHuman failed", err)
	run, err = wfMgr.Feedback.ResolveUserFeedback(ctx, sess.ID, run.ID, "clarify", "REST please")
	testutil.FailErr(t, "wfMgr.Feedback.ResolveUserFeedback failed", err)
	if run.CurrentPhase != "done" {
		t.Fatalf("phase = %q want done after HTTP feedback", run.CurrentPhase)
	}
}

func TestFeedbackKickQueuedOnPhaseEntry(t *testing.T) {
	sqlDB := testdbfixture.Open(t, "feedback-kick.db")

	store := store.NewSQL(sqlDB)
	sessMgr := session.NewHost(store, session.Models{Client: llm.NewMockProvider(nil), Limits: settings.DefaultSessionLimits()}, toolstest.NewRegistry())
	testutil.FailErr(t, "install anchor registry", sessMgr.Coordinator.Guidance.InstallAnchorRegistry())

	manifest := feedbackFlowManifest()
	wfMgr := workflow.NewManager(workflowpersistence.New(sqlDB), store, workflowdef.NewRegistry(map[string]workflowdef.Manifest{
		manifest.ID + "@" + manifest.Version: manifest,
	}), nil)
	reg, err := conditions.NewDefaultRegistry(conditions.RegistryDeps{})
	testutil.FailErr(t, "build conditions registry", err)
	wfMgr.SetConditionRegistry(reg)
	kicked := false
	wfMgr.Feedback.OnFeedbackPending = func(_ context.Context, sessionID, phaseID string) {
		kicked = true
		if phaseID != "clarify" {
			t.Fatalf("phase = %q want clarify", phaseID)
		}
		sessMgr.Coordinator.Guidance.Emit(context.Background(), sessionID, anchor.FeedbackPending, anchor.Envelope{})
	}

	dir := t.TempDir()

	testdbseed.InsertProjectRoot(t, sqlDB, testdbseed.DefaultProjectID, dir)

	sess, err := store.Sessions.Create(context.Background(), wire.CreateSessionRequest{
		Posture: wire.SessionPostureSpec,
	}, testdbseed.DefaultProjectID)
	testutil.FailErr(t, "create session in store", err)
	if _, err := wfMgr.Starts.StartHuman(context.Background(), sess.ID, wire.StartWorkflowRunRequest{
		WorkflowID: "feedback-flow", WorkflowVersion: "1.0.0",
	}); err != nil {
		testutil.FailErr(t, "wfMgr.Starts.StartHuman failed", err)
	}
	if !kicked {
		t.Fatal("OnFeedbackPending hook not invoked")
	}
	anchorReg, err := anchor.LoadRegistryFromConfigRoot()
	testutil.FailErr(t, "load anchor registry", err)
	binding, ok := anchorReg.Inform(anchor.FeedbackPending)
	if !ok || binding == nil || binding.HintCode == "" {
		t.Fatalf("feedback.pending binding = %+v, want hint binding", binding)
	}
	msg, ok := anchorReg.HintMessage(binding.HintCode)
	if !ok || !strings.Contains(msg, "pending_feedback") {
		t.Fatalf("hint %s = %q (ok=%v)", binding.HintCode, msg, ok)
	}
}

func TestClarifyThenImplementTemplateOverridesPlanStub(t *testing.T) {
	templates, err := workflowcomposition.LoadTemplatesEffective(extpackstest.StockCatalog(t))
	testutil.FailErr(t, "load workflow templates", err)
	tpl, ok := templates["clarify-then-implement-template"]
	if !ok {
		t.Fatal("missing clarify-then-implement-template")
	}
	const question = "REST or GraphQL?"
	expanded, err := tpl.Expand(map[string]any{"workflow_id": "clarify-first", "question": question})
	testutil.FailErr(t, "expand template", err)
	manifest, err := workflowdef.ParseManifestYAML(expanded)
	testutil.FailErr(t, "parse expanded manifest", err)
	if research, ok := manifest.PhaseByID("research"); !ok || research.Next != "clarify" {
		t.Fatalf("research phase = %+v (ok=%v), want it to lead to clarify", research, ok)
	}
	clarify, ok := manifest.PhaseByID("clarify")
	if !ok || clarify.CompleteWhen != "user_feedback_received:clarify" || clarify.Next != "build" {
		t.Fatalf("clarify phase = %+v (ok=%v), want it to wait for the answer before build", clarify, ok)
	}
	if ask := clarify.OnEnter.RequestUserFeedback; ask == nil || ask.Prompt != question {
		t.Fatalf("clarify asks %+v, want %q", ask, question)
	}
}
