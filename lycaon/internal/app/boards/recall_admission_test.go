package boards

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/app/execution"
	"github.com/lycaon/lycaon/internal/app/persistence"
	"github.com/lycaon/lycaon/internal/app/sessions"
	"github.com/lycaon/lycaon/internal/oar"
	"github.com/lycaon/lycaon/internal/recall"
	"github.com/lycaon/lycaon/internal/rules"
	"github.com/lycaon/lycaon/internal/session"
	"github.com/lycaon/lycaon/internal/session/coordinatorcontrol"
	"github.com/lycaon/lycaon/internal/session/policyfacts"
	"github.com/lycaon/lycaon/internal/session/policyfeedback"
	"github.com/lycaon/lycaon/internal/session/profiles"
	"github.com/lycaon/lycaon/internal/session/store"
	"github.com/lycaon/lycaon/internal/session/turnguards"
	"github.com/lycaon/lycaon/internal/testdbfixture"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/toolhost"
	"github.com/lycaon/lycaon/internal/toolrejection"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/tools/native"
	"github.com/lycaon/lycaon/pkg/api"
)

type stubRecallWorkspace struct{ root string }

func (w stubRecallWorkspace) ActivePath(context.Context, *api.Session) (string, error) {
	return w.root, nil
}
func (w stubRecallWorkspace) SettingsPath(context.Context, *api.Session) string { return w.root }
func (w stubRecallWorkspace) RootCount(context.Context, *api.Session) int       { return 1 }
func (w stubRecallWorkspace) SettingsRoots(context.Context, *api.Session) []string {
	return []string{w.root}
}

type stubWorkflowDenyRules struct {
	deniedOp string
	evals    int
}

func (s *stubWorkflowDenyRules) Evaluate(_ context.Context, eval rules.EvalContext) (*rules.RuleOutcome, error) {
	if eval.ToolName == s.deniedOp {
		s.evals++
		return &rules.RuleOutcome{
			Allowed:    false,
			RejectCode: "WORKFLOW_GATE_BLOCKED",
			Message:    "workflow gate blocks " + eval.ToolName,
		}, nil
	}
	return &rules.RuleOutcome{Allowed: true}, nil
}

func TestBoardsRecallProductionAdmissionSideEffectFreeHelpAndDispatchReject(t *testing.T) {
	dir := t.TempDir()
	db := testdbfixture.Open(t, "recall_admission.db")
	sessionID := "coord-adm-1"
	testdbseed.InsertSessionWithRoot(t, db, sessionID, testdbseed.DefaultProjectID, dir)

	sqlStore := store.NewSQL(db)
	reg := tools.NewDefaultRegistry()

	workerCalled := 0
	sourceCalled := 0

	// Wire a real OAR GuardPipeline observing every BlockPlane.RejectObservation
	// call so we prove help listing and help detail emit ZERO synthetic
	// tool.rejected occurrences while ordinary dispatch records exactly one.
	rejectedEvents := 0
	pipeline := oar.NewGuardPipeline(oar.NewRuleSet(nil), nil, nil)
	pipeline.EnableAnchor(oar.AnchorToolRejected)
	pipeline.SetRuleSetFor(func(context.Context, string) *oar.RuleSet {
		rejectedEvents++
		return oar.NewRuleSet(nil)
	})
	toolPolicySvc := policyfacts.New(nil)
	toolPolicySvc.SetPipeline(pipeline)
	feedbackSvc := policyfeedback.New()

	ruleSpy := &stubWorkflowDenyRules{deniedOp: "worker_history"}
	guards := turnguards.New(sqlStore.Sessions, toolPolicySvc, nil, feedbackSvc, nil, nil, stubRecallWorkspace{root: dir}, nil, nil, nil, &profiles.Service{}, nil)
	guards.SetRules(ruleSpy)

	mgr := &session.Host{Coordinator: &coordinatorcontrol.Service{Guards: guards}}

	rt := New(Dependencies{
		Storage: persistence.Runtime{
			Database:  db,
			Directory: dir,
			Sessions:  sqlStore,
		},
		Sessions: &sessions.Runtime{Manager: mgr},
		Execution: execution.Runtime{
			Host: &toolhost.Runtime{Registry: reg},
		},
	})
	testutil.FailErr(t, "wireRecallTool", rt.wireRecallTool())
	// Bind domain-service probes directly onto r.Recall without registering
	// executable legacy standalone tools on reg.
	testutil.FailErr(t, "BindRecallDomainViews", rt.BindRecallDomainViews(native.DomainViewBindings{
		WorkerHistory: func(_ context.Context, _ map[string]any, _ tools.ToolContext) (string, error) {
			workerCalled++
			return `{"worker":"scout","messages":[]}`, nil
		},
		SourceHistory: func(_ context.Context, _ map[string]any, _ tools.ToolContext) (string, error) {
			sourceCalled++
			return `{"mode":"overview","entries":[]}`, nil
		},
	}))

	// Both source_history and worker_history are Callable on the turn,
	// while the host policy denies worker_history by workflow/resource scope.
	tctx := tools.ToolContext{
		Identity: tools.InvocationIdentity{SessionID: sessionID, ProjectID: testdbseed.DefaultProjectID},
		Effects:  tools.InvocationEffects{Out: &tools.ToolInvocationOut{}},
		Turn: tools.InvocationTurn{
			TurnOfferedToolNames: []string{"recall"},
			RecallViewGrants:     map[string]bool{"source.history": true, "worker.history": true},
			TurnRootCount:        1,
			TurnRootCountKnown:   true,
		},
	}

	// 1. Help listing must show source.history, HIDE worker.history, and emit
	// ZERO synthetic tool.rejected occurrences.
	helpOut, err := reg.Run(t.Context(), recall.ToolName, map[string]any{
		"record": map[string]any{"view": "help"},
	}, tctx)
	testutil.FailErr(t, "recall help", err)
	if !strings.Contains(helpOut, `"source.history"`) {
		t.Fatalf("authorized source.history missing from help: %s", helpOut)
	}
	if strings.Contains(helpOut, `"worker.history"`) {
		t.Fatalf("policy-denied worker.history leaked into help: %s", helpOut)
	}
	if rejectedEvents != 0 {
		t.Fatalf("help listing emitted %d synthetic tool.rejected events, want 0", rejectedEvents)
	}

	// 2. Scoped help for workflow-denied worker.history must deny with ZERO
	// synthetic tool.rejected occurrences.
	_, err = reg.Run(t.Context(), recall.ToolName, map[string]any{
		"record": map[string]any{"view": "help", "params": map[string]any{"view": "worker.history"}},
	}, tctx)
	var rej *toolrejection.ToolReject
	if !errors.As(err, &rej) || rej.Code != "RECALL_SCOPE_NOT_PERMITTED" {
		t.Fatalf("expected RECALL_SCOPE_NOT_PERMITTED for scoped help, got %v", err)
	}
	if rejectedEvents != 0 {
		t.Fatalf("scoped help emitted %d synthetic tool.rejected events, want 0", rejectedEvents)
	}
	if workerCalled != 0 {
		t.Fatalf("help invoked worker_history %d times", workerCalled)
	}

	// 3. Ordinary dispatch of workflow-denied worker.history runs EvaluateInvoke,
	// records the single appropriate rejection, and invokes ZERO domain handlers.
	_, err = reg.Run(t.Context(), recall.ToolName, map[string]any{
		"record": map[string]any{"view": "worker.history", "params": map[string]any{"worker": "scout"}},
	}, tctx)
	if err == nil {
		t.Fatal("expected policy-denied worker.history call to fail")
	}
	if workerCalled != 0 {
		t.Fatalf("unauthorized worker_history handler was invoked %d times", workerCalled)
	}
	if rejectedEvents != 1 {
		t.Fatalf("ordinary dispatch emitted %d tool.rejected events, want 1", rejectedEvents)
	}

	// 4. Authorized source.history succeeds through the real production admission gate.
	out, err := reg.Run(t.Context(), recall.ToolName, map[string]any{
		"record": map[string]any{"view": "source.history", "params": map[string]any{"mode": "overview"}},
	}, tctx)
	testutil.FailErr(t, "authorized source.history", err)
	if !strings.Contains(out, `"source.history"`) || sourceCalled != 1 {
		t.Fatalf("unexpected source.history output: %s (called=%d)", out, sourceCalled)
	}
}
