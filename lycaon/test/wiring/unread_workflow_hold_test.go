package wiring

import (
	"context"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/lycaon/lycaon/internal/llm/modelcall"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/project"
	"github.com/lycaon/lycaon/internal/session/store"
	"github.com/lycaon/lycaon/internal/session/turnsettlement"
	"github.com/lycaon/lycaon/internal/testutil"
	workflowruntime "github.com/lycaon/lycaon/internal/workflow/runtime"
	"github.com/lycaon/lycaon/pkg/api"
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
	script := &scriptedTurnLLM{steps: []scriptedTurnStep{{calls: func(modelcall.CompletionRequest) []api.ToolCall {
		approvals.armed.Store(true)
		return []api.ToolCall{{ID: "call-held", Name: "read", Args: map[string]any{"paths": []any{"README.md"}}}}
	}}}}
	h := BuildForTest(t, WithLLMClient(script), WithoutCoordinatorLoop())
	ctx := h.OwnerCtx(t, t.Context())
	sess, err := h.CreateHarnessSession(t, api.CreateSessionRequest{Posture: api.SessionPostureBuild}, h.ProjectDir(t, "held"))
	testutil.FailErr(t, "create session", err)
	AttachDefaultAmbient(t, h, ctx, sess.ID)
	policy := h.Workflows.Manager.Policy
	approvals.ApprovalState = policy.Approvals
	policy.Approvals = approvals
	host := h.Sessions.Manager

	held, err := host.Submissions.LoopWake(ctx, sess.ID)
	testutil.FailErr(t, "run held turn", err)
	if !held.IsCloseoutBlocked() || held.CloseoutBlocked.Code != turnsettlement.WorkflowUnreadCode || held.CloseoutBlocked.Notice == "" {
		t.Fatalf("held turn = %+v", held)
	}
	if status, err := h.Store.Turns.LatestTurnStatus(ctx, sess.ID); err != nil || status != store.TurnStatusComplete {
		t.Fatalf("held turn is recorded as %s, %v", status, err)
	}
	current, err := h.Store.Sessions.Get(ctx, sess.ID)
	testutil.FailErr(t, "read session", err)
	if current.Status != api.SessionStatusIdle {
		t.Fatalf("session after the held turn = %s", current.Status)
	}
	calls := len(script.snapshotRequests())

	_, err = host.Submissions.LoopWake(ctx, sess.ID)
	testutil.FailErr(t, "run next wake", err)
	if len(script.snapshotRequests()) == calls {
		t.Fatal("the next wake opened no turn")
	}
	msgs, err := h.Store.Transcript.GetMessages(ctx, sess.ID)
	testutil.FailErr(t, "read transcript", err)
	notices, unattempted := 0, 0
	for _, msg := range msgs {
		if msg.HostSignalID == turnsettlement.WorkflowUnreadCode {
			notices++
		}
		if msg.ToolResult != nil && msg.ToolResult.ToolCallID == "call-held" && strings.Contains(msg.ToolResult.Content, "TOOL_BATCH_NOT_RUN") {
			unattempted++
		}
	}
	if notices != 1 || unattempted != 1 {
		t.Fatalf("notices = %d, unattempted calls = %d, want one each", notices, unattempted)
	}
}

// unreadProjects fails every project read while it is armed.
type unreadProjects struct {
	project.Getter
	armed atomic.Bool
}

func (p *unreadProjects) Get(ctx context.Context, id string) (*project.Project, error) {
	if p.armed.Load() {
		return nil, errUnreadable
	}
	return p.Getter.Get(ctx, id)
}

// While the project cannot be read, its call is refused and the turn is held.
// Both name the project's settings, and the chat goes on once the read works.
func TestTurnHeldByAnUnreadProjectGoesOnWithTheNextWake(t *testing.T) {
	projects := &unreadProjects{}
	script := &scriptedTurnLLM{steps: []scriptedTurnStep{{calls: func(modelcall.CompletionRequest) []api.ToolCall {
		projects.armed.Store(true)
		return []api.ToolCall{{ID: "call-refused", Name: "read", Args: map[string]any{"paths": []any{"README.md"}}}}
	}}}}
	h := BuildForTest(t, WithLLMClient(script), WithoutCoordinatorLoop())
	ctx := h.OwnerCtx(t, t.Context())
	sess, err := h.CreateHarnessSession(t, api.CreateSessionRequest{Posture: api.SessionPostureBuild}, h.ProjectDir(t, "unread"))
	testutil.FailErr(t, "create session", err)
	AttachDefaultAmbient(t, h, ctx, sess.ID)
	projects.Getter = project.NewSQLRegistry(h.DB)
	host := h.Sessions.Manager
	host.Workspace.SetProjects(projects)

	held, err := host.Submissions.LoopWake(ctx, sess.ID)
	testutil.FailErr(t, "run held turn", err)
	if !held.IsCloseoutBlocked() || held.CloseoutBlocked.Code != string(api.NoticeCodeProjectSettingsUnreadable) || held.CloseoutBlocked.Notice == "" {
		t.Fatalf("held turn = %+v", held)
	}
	msgs, err := h.Store.Transcript.GetMessages(ctx, sess.ID)
	testutil.FailErr(t, "read transcript", err)
	refused := 0
	for _, msg := range msgs {
		if msg.ToolResult != nil && msg.ToolResult.ToolCallID == "call-refused" && strings.Contains(msg.ToolResult.Content, policycode.ProjectSettingsUnreadable.String()) {
			refused++
		}
	}
	if refused != 1 {
		t.Fatalf("refused calls = %d, want one", refused)
	}
	calls := len(script.snapshotRequests())

	projects.armed.Store(false)
	next, err := host.Submissions.LoopWake(ctx, sess.ID)
	testutil.FailErr(t, "run next wake", err)
	if next.IsCloseoutBlocked() || len(script.snapshotRequests()) == calls {
		t.Fatalf("next wake = %+v after %d model calls", next, len(script.snapshotRequests())-calls)
	}
}

// A user message that arrives while the project's settings are already unreadable
// is kept in the transcript and held with the reason; the next prompt goes on
// once the read works.
func TestAUserMessageBeforeAnUnreadProjectIsKept(t *testing.T) {
	projects := &unreadProjects{}
	script := &scriptedTurnLLM{steps: []scriptedTurnStep{{text: func(modelcall.CompletionRequest) string { return "Done." }}}}
	h := BuildForTest(t, WithLLMClient(script), WithoutCoordinatorLoop())
	ctx := h.OwnerCtx(t, t.Context())
	sess, err := h.CreateHarnessSession(t, api.CreateSessionRequest{Posture: api.SessionPostureBuild}, h.ProjectDir(t, "unread-user"))
	testutil.FailErr(t, "create session", err)
	AttachDefaultAmbient(t, h, ctx, sess.ID)
	projects.Getter = project.NewSQLRegistry(h.DB)
	host := h.Sessions.Manager
	host.Workspace.SetProjects(projects)

	projects.armed.Store(true)
	held, err := host.Submissions.Prompt(ctx, sess.ID, "Look at the parser.")
	testutil.FailErr(t, "send a message while project settings are unread", err)
	if !held.IsCloseoutBlocked() || held.CloseoutBlocked.Code != string(api.NoticeCodeProjectSettingsUnreadable) || len(script.snapshotRequests()) != 0 {
		t.Fatalf("held turn = %+v after %d model calls", held, len(script.snapshotRequests()))
	}
	msgs, err := h.Store.Transcript.GetMessages(ctx, sess.ID)
	testutil.FailErr(t, "read transcript", err)
	kept, reasons := 0, 0
	for _, msg := range msgs {
		if msg.Role == api.MessageRoleUser && msg.Content == "Look at the parser." {
			kept++
		}
		if msg.HostSignalID == string(api.NoticeCodeProjectSettingsUnreadable) {
			reasons++
		}
	}
	if kept != 1 || reasons != 1 {
		t.Fatalf("message kept %d times with %d reasons", kept, reasons)
	}

	projects.armed.Store(false)
	_, err = host.Submissions.Prompt(ctx, sess.ID, "Go on.")
	testutil.FailErr(t, "send a message once project settings are readable", err)
	if len(script.snapshotRequests()) == 0 {
		t.Fatal("the chat did not go on")
	}
}
