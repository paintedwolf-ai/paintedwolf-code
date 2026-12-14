package toolexecution_test

import (
	"context"
	"errors"
	"path/filepath"
	"testing"

	"github.com/lycaon/lycaon/internal/authzcontext"
	"github.com/lycaon/lycaon/internal/authzcontext/authztest"
	"github.com/lycaon/lycaon/internal/hitl"
	"github.com/lycaon/lycaon/internal/people"
	"github.com/lycaon/lycaon/internal/platform"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/settings"
	"github.com/lycaon/lycaon/internal/settings/settingstest"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/toolexecution"
	"github.com/lycaon/lycaon/internal/toolprofiles"
	"github.com/lycaon/lycaon/internal/toolrejection"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/pkg/api"
)

type stubPolicy struct {
	decision *platform.PolicyDecision
}

func (s stubPolicy) Evaluate(context.Context, platform.PolicyContext) (*platform.PolicyDecision, error) {
	return s.decision, nil
}

func testApprovalStore(t *testing.T) *settings.ApprovalStore {
	t.Helper()
	tmp := t.TempDir()
	stageApprovals(t, settings.ApprovalEffectAsk)
	store, err := settings.NewApprovalStoreAt(filepath.Join(tmp, "global.yaml"))
	testutil.FailErr(t, "NewApprovalStoreAt", err)
	return store
}

func TestExecutorSilentAutoAllowEmitsNoAuthzEvent(t *testing.T) {
	ledgerStore := authztest.NewStore(t, "sess-auto")
	rec := authzcontext.LedgerRecorder{Ledger: &authzcontext.Ledger{Store: ledgerStore}}
	reg := tools.NewDefaultRegistry()
	if err := reg.Register("read", func(context.Context, map[string]any, tools.ToolContext) (string, error) {
		return "ok", nil
	}); err != nil {
		testutil.FailErr(t, "reg.Register failed", err)
	}
	exec := toolexecution.NewExecutor(stubPolicy{decision: &platform.PolicyDecision{Allowed: true}}, reg, "implement")
	exec.Approvals.SetAuthzRecorder(rec)
	_, err := exec.Invoke(context.Background(), "read", map[string]any{"path": "foo.go"}, tools.ToolContext{
		Identity: tools.InvocationIdentity{SessionID: "sess-auto",
			Agent: "implement"},
	})
	if err != nil {
		testutil.FailErr(t, "invoke", err)
	}
	rows, err := ledgerStore.ListEvents(t.Context(), "sess-auto")
	testutil.FailErr(t, "list events", err)
	if len(rows) != 0 {
		t.Fatalf("silent auto-allow emitted %d authorization events", len(rows))
	}
}

func TestExecutorValidatesBlockedDecisionsBeforeDispatchAndAudit(t *testing.T) {
	for _, tc := range []struct {
		name string
		code policycode.Code
	}{
		{"profile", policycode.ToolProfileDenied},
		{"coordinator", policycode.CoordinatorToolDenied},
		{"missing", policycode.Code{}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			store := authztest.NewStore(t, "sess-deny")
			reg := tools.NewDefaultRegistry()
			called := false
			err := reg.Register("write", func(context.Context, map[string]any, tools.ToolContext) (string, error) {
				called = true
				return "ok", nil
			})
			testutil.FailErr(t, "register", err)
			decision := &platform.PolicyDecision{
				Blocked:     true,
				RejectCode:  tc.code,
				BlockReason: policycode.ToolProfileDenied.String(),
			}
			exec := toolexecution.NewExecutor(stubPolicy{decision: decision}, reg, "implement")
			exec.Approvals.SetAuthzRecorder(authzcontext.LedgerRecorder{Ledger: &authzcontext.Ledger{Store: store}})
			_, invokeErr := exec.Invoke(t.Context(), "write", map[string]any{"path": "x.go", "content": "x"}, tools.ToolContext{
				Identity: tools.InvocationIdentity{SessionID: "sess-deny", Agent: "implement"},
			})
			if called || invokeErr == nil {
				t.Fatalf("blocked dispatch called=%v, err=%v", called, invokeErr)
			}
			rows, err := store.ListEvents(t.Context(), "sess-deny")
			testutil.FailErr(t, "list events", err)
			rej := toolrejection.AsToolReject(invokeErr)
			if tc.code.IsZero() {
				var malformed *toolprofiles.InvalidPolicyDecisionError
				if !errors.As(invokeErr, &malformed) || malformed.Tool != "write" || malformed.ProfileID != "implement" || rej != nil || len(rows) != 0 {
					t.Fatalf("malformed decision: error %T, refusal %v, events %v", invokeErr, rej, rows)
				}
				return
			}
			if rej == nil || rej.Code != tc.code || rej.FailureClass != api.FailureClassPolicyRejection {
				t.Fatalf("wrong refusal: %v", invokeErr)
			}
			if len(rows) != 1 || rows[0].Action != authzcontext.EventActionToolDenied ||
				rows[0].ResolvedBy != authzcontext.ResolvedBySystemDeny || rows[0].RejectCode != tc.code.String() {
				t.Fatalf("wrong policy denial audit: %v", rows)
			}
		})
	}
}

func TestApprovalGateAutoAllow(t *testing.T) {
	store := testApprovalStore(t)
	gate := settings.NewRuleApprovalGate(store, settingstest.EmptySources())
	res, err := gate.Evaluate(context.Background(), hitl.ProposedAction{
		Invocation: hitl.ActionInvocation{
			Tool: "read",
		},
		Scope: hitl.ActionScope{
			SessionID:  "sess-gate",
			ProjectDir: t.TempDir(),
		},
	})
	if err != nil {
		testutil.FailErr(t, "evaluate", err)
	}
	if !res.AutoApproved() {
		t.Fatalf("expected auto-approve at balanced, got %+v", res)
	}
}

// A model's tool call is the agent's effect, never the requesting person's:
// the owner sees no caller even when the request that started the turn had one.
func TestAgentToolCallsCarryNoRequestCaller(t *testing.T) {
	reg := tools.NewDefaultRegistry()
	var sawCaller, invoked bool
	testutil.FailErr(t, "register read owner", reg.Register("read", func(ctx context.Context, _ map[string]any, _ tools.ToolContext) (string, error) {
		invoked = true
		_, sawCaller = people.Caller(ctx)
		return "ok", nil
	}))
	exec := toolexecution.NewExecutor(stubPolicy{decision: &platform.PolicyDecision{Allowed: true}}, reg, "implement")
	ctx := people.WithCaller(context.Background(), people.Person{ID: "person-1", Role: api.PersonRoleOwner})
	if _, ok := people.Caller(ctx); !ok {
		t.Fatal("fixture request carries no caller")
	}
	_, err := exec.Invoke(ctx, "read", map[string]any{"path": "foo.go"}, tools.ToolContext{
		Identity: tools.InvocationIdentity{SessionID: "sess-caller", Agent: "implement"},
	})
	testutil.FailErr(t, "invoke", err)
	if !invoked || sawCaller {
		t.Fatalf("owner invoked=%v saw the request caller=%v", invoked, sawCaller)
	}
}
