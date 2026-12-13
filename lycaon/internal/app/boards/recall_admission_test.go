package boards

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/app/execution"
	"github.com/lycaon/lycaon/internal/app/persistence"
	"github.com/lycaon/lycaon/internal/app/sessions"
	"github.com/lycaon/lycaon/internal/recall"
	"github.com/lycaon/lycaon/internal/rules"
	"github.com/lycaon/lycaon/internal/session"
	"github.com/lycaon/lycaon/internal/session/store"
	"github.com/lycaon/lycaon/internal/session/turnguards"
	"github.com/lycaon/lycaon/internal/testdbfixture"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/toolrejection"
	"github.com/lycaon/lycaon/internal/tools"
)

type stubWorkflowDenyRules struct {
	deniedOp string
}

func (s stubWorkflowDenyRules) Evaluate(_ context.Context, eval rules.EvalContext) (*rules.RuleOutcome, error) {
	if eval.ToolName == s.deniedOp {
		return &rules.RuleOutcome{Allowed: false, Reason: "workflow gate blocks " + eval.ToolName}, nil
	}
	return &rules.RuleOutcome{Allowed: true}, nil
}

func TestBoardsRecallProductionAdmissionHidesAndBlocksDeniedOperation(t *testing.T) {
	dir := t.TempDir()
	db := testdbfixture.Open(t, "recall_admission.db")
	sessionID := "coord-adm-1"
	testdbseed.InsertSessionWithRoot(t, db, sessionID, testdbseed.DefaultProjectID, dir)

	sqlStore := store.NewSQL(db)
	reg := tools.NewDefaultRegistry()

	workerCalled := 0
	sourceCalled := 0
	testutil.FailErr(t, "register worker_history", reg.Register("worker_history", func(_ context.Context, _ map[string]any, _ tools.ToolContext) (string, error) {
		workerCalled++
		return `{"worker":"scout","messages":[]}`, nil
	}))
	testutil.FailErr(t, "register source_history", reg.Register("source_history", func(_ context.Context, _ map[string]any, _ tools.ToolContext) (string, error) {
		sourceCalled++
		return `{"mode":"overview","entries":[]}`, nil
	}))

	guards := turnguards.New(sqlStore.Sessions, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil)
	guards.SetRules(stubWorkflowDenyRules{deniedOp: "worker_history"})

	mgr := &session.Manager{}
	mgr.Coordinator.Guards = guards

	rt := New(Dependencies{
		Storage: persistence.Runtime{
			Database:  db,
			Directory: dir,
			Sessions:  sqlStore,
		},
		Sessions: &sessions.Runtime{Manager: mgr},
		Execution: execution.Runtime{
			Host: execution.HostRuntime{Registry: reg},
		},
	})
	testutil.FailErr(t, "wireRecallTool", rt.wireRecallTool())

	// Both source_history and worker_history are Callable on the turn,
	// while the host policy denies worker_history by workflow/resource scope.
	tctx := tools.ToolContext{
		Identity: tools.InvocationIdentity{SessionID: sessionID, ProjectID: testdbseed.DefaultProjectID},
		Effects:  tools.InvocationEffects{Out: &tools.ToolInvocationOut{}},
		Turn: tools.InvocationTurn{
			TurnOfferedToolNames: []string{"recall", "source_history", "worker_history"},
		},
	}

	// 1. Help listing must show source.history and HIDE workflow-denied worker.history.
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

	// 2. Scoped help for workflow-denied worker.history must deny.
	_, err = reg.Run(t.Context(), recall.ToolName, map[string]any{
		"record": map[string]any{"view": "help", "params": map[string]any{"view": "worker.history"}},
	}, tctx)
	var rej *toolrejection.ToolReject
	if !errors.As(err, &rej) || rej.Code != "RECALL_SCOPE_NOT_PERMITTED" {
		t.Fatalf("expected RECALL_SCOPE_NOT_PERMITTED for scoped help, got %v", err)
	}

	// 3. Direct call to workflow-denied worker.history must deny with ZERO handler invocations.
	_, err = reg.Run(t.Context(), recall.ToolName, map[string]any{
		"record": map[string]any{"view": "worker.history", "params": map[string]any{"worker": "scout"}},
	}, tctx)
	if err == nil {
		t.Fatal("expected policy-denied worker.history call to fail")
	}
	if workerCalled != 0 {
		t.Fatalf("unauthorized worker_history handler was invoked %d times", workerCalled)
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
