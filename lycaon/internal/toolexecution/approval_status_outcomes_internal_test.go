package toolexecution

import (
	"context"
	"errors"
	"testing"

	"github.com/lycaon/lycaon/internal/authzledger"
	"github.com/lycaon/lycaon/internal/hitl"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/toolrejection"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/pkg/api"
)

type outcomeCheckpointStub struct {
	suppressed   bool
	pollResponse *hitl.CheckpointResponse
	requested    int
}

func (s *outcomeCheckpointStub) RequestCheckpoint(_ context.Context, _ hitl.CheckpointRequest) (*hitl.CheckpointResponse, error) {
	s.requested++
	return &hitl.CheckpointResponse{
		CheckpointID: "chk-outcome",
		Status:       api.CheckpointStatusPending,
	}, nil
}

func (s *outcomeCheckpointStub) PollCheckpoint(_ context.Context, checkpointID string) (*hitl.CheckpointResponse, error) {
	resp := *s.pollResponse
	resp.CheckpointID = checkpointID
	return &resp, nil
}

func (s *outcomeCheckpointStub) ResolveCheckpoint(context.Context, string, string, api.CheckpointKind, *hitl.DecisionResult, *hitl.ContentApplyResolve) (*hitl.CheckpointResponse, error) {
	return nil, nil
}

func (s *outcomeCheckpointStub) ListPending(context.Context, string, *api.CheckpointKind) ([]api.CheckpointEvent, error) {
	return nil, nil
}

func (s *outcomeCheckpointStub) ListPendingForParent(context.Context, string, *api.CheckpointKind) ([]api.CheckpointEvent, error) {
	return nil, nil
}

func (s *outcomeCheckpointStub) SessionApprovalDenied(context.Context, string) (bool, error) {
	return false, nil
}

func (s *outcomeCheckpointStub) ApprovalReviewSuppressed(context.Context, string, string) (bool, error) {
	return s.suppressed, nil
}

func (s *outcomeCheckpointStub) ClearPendingToolApprovalAIRationale(context.Context, string) error {
	return nil
}

func TestRaiseToolApprovalReviewSuppressedReturnsRejected(t *testing.T) {
	mgr := &outcomeCheckpointStub{suppressed: true}
	approvals := &Approvals{checkpointMgr: mgr}
	action := hitl.ProposedAction{
		Scope:      hitl.ActionScope{SessionID: "sess-suppressed"},
		Invocation: hitl.ActionInvocation{Tool: "command", Args: map[string]any{"command": "echo hi"}},
	}

	resp, err := approvals.raiseAndWaitToolApproval(t.Context(), toolApprovalRaise{
		Action:     action,
		Title:      "Run command",
		ToolCallID: "tc-suppressed",
		ReviewKeys: []string{"review-key-1"},
	})
	if err != nil {
		t.Fatalf("raiseAndWaitToolApproval returned error: %v", err)
	}
	if resp == nil || resp.Status != api.CheckpointStatusRejected {
		t.Fatalf("resp = %+v, want status %q", resp, api.CheckpointStatusRejected)
	}
	if mgr.requested != 0 {
		t.Fatalf("expected suppressed review not to request checkpoint, got %d", mgr.requested)
	}
}

func TestRaiseToolApprovalHeldReleaseTracksRejection(t *testing.T) {
	cases := []struct {
		name       string
		status     api.CheckpointStatus
		approved   bool
		wantStatus api.CheckpointStatus
	}{
		{
			name:       "rejected held release",
			status:     api.CheckpointStatusRejected,
			approved:   false,
			wantStatus: api.CheckpointStatusRejected,
		},
		{
			name:       "approved held release",
			status:     api.CheckpointStatusApproved,
			approved:   true,
			wantStatus: api.CheckpointStatusApproved,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			mgr := &outcomeCheckpointStub{
				pollResponse: &hitl.CheckpointResponse{
					Status: tc.status,
					Result: &hitl.DecisionResult{Approved: tc.approved},
				},
			}
			secrets := &Secrets{}
			approvals := &Approvals{
				checkpointMgr: mgr,
				Secrets:       secrets,
			}
			action := hitl.ProposedAction{
				Scope:      hitl.ActionScope{SessionID: "sess-held"},
				Invocation: hitl.ActionInvocation{Tool: "command", Args: map[string]any{"command": "curl example.com"}},
			}

			resp, err := approvals.raiseAndWaitToolApproval(t.Context(), toolApprovalRaise{
				Action:     action,
				Title:      "Release secret",
				ToolCallID: "tc-held",
				Payload: &hitl.SecretScreen{
					Held: &hitl.HeldRelease{
						ChatSessionID: "sess-held",
						UnlockOnly:    false,
					},
				},
			})
			if err != nil {
				t.Fatalf("raiseAndWaitToolApproval returned error: %v", err)
			}
			if resp == nil || resp.Status != tc.wantStatus {
				t.Fatalf("resp = %+v, want status %q", resp, tc.wantStatus)
			}
			if mgr.requested != 1 {
				t.Fatalf("requested = %d, want 1", mgr.requested)
			}
		})
	}
}

func TestAwaitDirectIPCapabilityTerminalLifecycleEvents(t *testing.T) {
	cases := []struct {
		name       string
		resp       hitl.CheckpointResponse
		wantSource string
	}{
		{
			name: "rejected emits human denied lifecycle",
			resp: hitl.CheckpointResponse{
				Status: api.CheckpointStatusRejected,
				Result: &hitl.DecisionResult{Approved: false},
			},
			wantSource: authzledger.AuthorizationSourceHuman,
		},
		{
			name: "expired emits expiry denied lifecycle",
			resp: hitl.CheckpointResponse{
				Status: api.CheckpointStatusExpired,
			},
			wantSource: authzledger.AuthorizationSourceExpiry,
		},
		{
			name: "canceled by user emits user stop lifecycle",
			resp: hitl.CheckpointResponse{
				Status:     api.CheckpointStatusCanceled,
				ResolvedBy: "user",
			},
			wantSource: authzledger.AuthorizationSourceUserStop,
		},
		{
			name: "canceled by host stop emits host stop lifecycle",
			resp: hitl.CheckpointResponse{
				Status:     api.CheckpointStatusCanceled,
				ResolvedBy: authzledger.ResolvedByHostStop,
			},
			wantSource: authzledger.AuthorizationSourceHostStop,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			resp := tc.resp
			mgr := &outcomeCheckpointStub{pollResponse: &resp}
			var events []tools.DirectIPLifecycleEvent
			caps := &Capabilities{
				Approvals: &Approvals{checkpointMgr: mgr},
				Secrets:   &Secrets{},
				directIPLifecycle: func(ev tools.DirectIPLifecycleEvent) {
					events = append(events, ev)
				},
			}
			action := hitl.ProposedAction{
				Scope:        hitl.ActionScope{SessionID: "sess-direct-ip"},
				Invocation:   hitl.ActionInvocation{Tool: "command", Args: map[string]any{"command": "curl 1.1.1.1"}},
				Presentation: hitl.ActionPresentation{Command: "curl 1.1.1.1"},
			}
			lease := hitl.DirectIPLease{
				ActionDigest:         "act-digest",
				RequestDigest:        "req-digest",
				ConfinementDigest:    "conf-digest",
				DeclaredDestinations: []string{"1.1.1.1:443"},
			}
			tctx := tools.ToolContext{
				Identity: tools.InvocationIdentity{
					SessionID:  "sess-direct-ip",
					ToolCallID: "tc-direct-ip",
				},
			}

			err := caps.awaitDirectIPCapability(t.Context(), action, lease, tctx, nil)
			var reject *toolrejection.ToolReject
			if !errors.As(err, &reject) {
				t.Fatalf("err = %v, want *toolrejection.ToolReject", err)
			}
			if reject.Code != policycode.SandboxDirectIpDenied {
				t.Fatalf("reject.Code = %q, want %q", reject.Code, policycode.SandboxDirectIpDenied)
			}
			if len(events) != 1 {
				t.Fatalf("len(events) = %d, want 1 (%+v)", len(events), events)
			}
			if events[0].Phase != tools.DirectIPLifecycleDenied || events[0].AuthorizationSource != tc.wantSource {
				t.Fatalf("event = %+v, want phase=%q source=%q", events[0], tools.DirectIPLifecycleDenied, tc.wantSource)
			}
		})
	}
}
