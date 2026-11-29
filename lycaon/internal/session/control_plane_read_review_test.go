package session

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/lycaon/lycaon/internal/confine"
	"github.com/lycaon/lycaon/internal/hitl"
	"github.com/lycaon/lycaon/internal/session/approvalstate"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/tools/native/command"
)

func TestControlPlaneReadReviewInstallsOnlyTheCurrentCall(t *testing.T) {
	state := t.TempDir()
	t.Setenv("LYCAON_CONFIG_DIR", state)
	t.Setenv("LYCAON_SANDBOX_DENY_READ", "")
	target := filepath.Join(state, "authority")
	testutil.FailErr(t, "seed state", os.WriteFile(target, []byte("fixture"), 0o600))
	runtime := approvalstate.NewSandboxPathGrantRuntime()
	broker := &WriteRootCheckpointBroker{
		Checkpoints:       unusedWriteRootCheckpoints{t: t},
		ReadRuntime:       runtime,
		ApprovalsDisabled: func(string) bool { return true },
	}
	in := command.SandboxReadPathAsk{
		SessionID: "session", ToolCallID: "first-call", ToolName: "command",
		Command: "cat", ProposedReadPath: target,
	}
	reviews := 0
	review := func(_ context.Context, request sandboxAskRequest) (sandboxAskResolution, error) {
		reviews++
		card, err := request.BuildCard()
		testutil.FailErr(t, "build read checkpoint", err)
		if len(card.Plan.Options) != 1 || card.Plan.Options[0].Rung != hitl.ApprovalRungOnce {
			t.Fatalf("unexpected approved scope: %+v", card.Plan.Options)
		}
		option := card.Plan.Options[0]
		if len(option.Authority) != 1 || option.Authority[0].Kind != hitl.AuthorityControlPlanePermit {
			t.Fatalf("unexpected authority: %+v", option.Authority)
		}
		delta := option.Authority[0]
		binding := delta.ControlPlaneAccess.Binding
		if binding.Path != target || binding.Access != confine.AccessRead || binding.Subject != confine.ControlPlaneStateTree {
			t.Fatalf("unexpected binding: %+v", binding)
		}
		if reviews == 2 {
			return sandboxAskResolution{Answered: true, Raised: true, Denied: true, HumanDeclined: true}, nil
		}
		identity := confine.ControlPlaneInvocation{
			SessionID: delta.SessionID, ToolCallID: delta.ToolCallID,
		}
		created, err := runtime.InstallControlPlaneAccess(identity, binding, delta.ActionDigest, "checkpoint")
		testutil.FailErr(t, "install reviewed read", err)
		if !created {
			t.Fatal("first checkpoint did not issue a permit")
		}
		return sandboxAskResolution{Answered: true, Raised: true, Authorized: true}, nil
	}
	first, err := broker.authorizeReadPath(t.Context(), in, review)
	testutil.FailErr(t, "review first call", err)
	if !first.Authorized || first.ControlPlanePermit == nil {
		t.Fatalf("review did not authorize the exact read: %+v", first)
	}
	again, err := broker.authorizeReadPath(t.Context(), in, review)
	testutil.FailErr(t, "resume first call", err)
	if again.ControlPlanePermit != first.ControlPlanePermit || reviews != 1 {
		t.Fatal("resuming the same call minted another permit")
	}
	in.ToolCallID = "second-call"
	second, err := broker.authorizeReadPath(t.Context(), in, review)
	testutil.FailErr(t, "review second call", err)
	if !second.Denied || second.Authorized || second.ControlPlanePermit != nil || reviews != 2 {
		t.Fatalf("the previous review covered another call: %+v", second)
	}
	if roots := runtime.SessionWriteRoots(in.SessionID); len(roots) != 0 {
		t.Fatalf("one-use review installed reusable access: %v", roots)
	}
}
