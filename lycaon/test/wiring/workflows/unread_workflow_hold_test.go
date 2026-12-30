package workflows

import (
	"context"
	"slices"
	"sync/atomic"
	"testing"

	"github.com/lycaon/lycaon/internal/llm/modelcall"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/session/store"
	"github.com/lycaon/lycaon/internal/session/turnsettlement"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/testutil/llmtest"
	workflowruntime "github.com/lycaon/lycaon/internal/workflow/runtime"
	"github.com/lycaon/lycaon/pkg/api"
	"github.com/lycaon/lycaon/test/wiring"
)

// unreadOnce fails the first approval read after it is armed.
type unreadOnce struct {
	workflowruntime.ApprovalState
	armed atomic.Bool
}

func (a *unreadOnce) AwaitsHumanApproval(ctx context.Context, run *api.WorkflowRun, vars map[string]any) (bool, error) {
	if a.armed.CompareAndSwap(true, false) {
		return false, errUnreadable
	}
	return a.ApprovalState.AwaitsHumanApproval(ctx, run, vars)
}

// One failed read of the approval holds the turn the host opened. Nobody
// writes, and the chat goes on with its next wake.
func TestTurnHeldByAnUnreadApprovalGoesOnWithTheNextWake(t *testing.T) {
	approvals := &unreadOnce{}
	script := llmtest.NewRecordingClient(&wiring.CitableScriptLLM{Steps: []wiring.CitableStep{{
		Text: func(modelcall.CompletionRequest) string {
			approvals.armed.Store(true)
			return ""
		},
		Tool: "read", Args: map[string]any{"paths": []any{"README.md"}},
	}}})
	h := wiring.BuildForTest(t, wiring.WithLLMClient(script), wiring.WithoutCoordinatorLoop())
	ctx := h.OwnerCtx(t, t.Context())
	sess, err := h.CreateHarnessSession(t, api.CreateSessionRequest{Posture: api.SessionPostureBuild}, h.ProjectDir(t, "held"))
	testutil.FailErr(t, "create session", err)
	wiring.AttachDefaultAmbient(t, h, ctx, sess.ID)
	policy := h.Workflows.Manager.Policy
	approvals.ApprovalState = policy.Approvals
	policy.Approvals = approvals
	host := h.Sessions.Manager

	held, err := host.Submissions.LoopWake(ctx, sess.ID)
	testutil.FailErr(t, "run held turn", err)
	if !held.IsCloseoutBlocked() || held.CloseoutBlocked.Code != turnsettlement.WorkflowUnreadCode || held.CloseoutBlocked.Notice == "" {
		t.Fatalf("held turn = %+v", held)
	}
	if head, err := h.Store.Turns.LatestTurnHeadState(ctx, sess.ID); err != nil || head.Status != store.TurnStatusComplete {
		t.Fatalf("held turn is recorded as %s, %v", head.Status, err)
	}
	current, err := h.Store.Sessions.Get(ctx, sess.ID)
	testutil.FailErr(t, "read session", err)
	if current.Status != api.SessionStatusIdle {
		t.Fatalf("session after the held turn = %s", current.Status)
	}
	calls := len(script.AllRequests())

	_, err = host.Submissions.LoopWake(ctx, sess.ID)
	testutil.FailErr(t, "run next wake", err)
	if len(script.AllRequests()) == calls {
		t.Fatal("the next wake opened no turn")
	}
	msgs, err := h.Store.Transcript.GetMessages(ctx, sess.ID)
	testutil.FailErr(t, "read transcript", err)
	notices, unattempted := 0, 0
	for _, msg := range msgs {
		if msg.HostSignalID == turnsettlement.WorkflowUnreadCode {
			notices++
		}
		if msg.ToolResult != nil && msg.ToolResult.Tool == "read" && slices.Contains(msg.ToolResult.Codes, policycode.ToolBatchNotRun.String()) {
			unattempted++
		}
	}
	if notices != 1 || unattempted != 1 {
		t.Fatalf("notices = %d, unattempted calls = %d, want one each", notices, unattempted)
	}
}
