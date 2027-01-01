package security

import (
	"context"
	"errors"
	"testing"

	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/recordrelations"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/internal/toolrejection"
	wire "github.com/lycaon/lycaon/pkg/api"
	"github.com/lycaon/lycaon/test/wiring"
)

func TestAPlanningChatMayReadButNotStartPlannedWork(t *testing.T) {
	h := wiring.BuildForTest(t, wiring.WithRecordingLLM())
	sess := createSessionWithPostureHTTP(t, h.Server, t.TempDir(), wire.SessionPostureSpec)
	ctx := context.Background()
	sessionRec, err := h.Store.Sessions.Get(ctx, sess.ID)
	testutil.FailErr(t, "store.Get failed", err)
	guards := h.Sessions.Manager.Coordinator.Guards
	op, ok := recordrelations.OperationNamed("blueprint_plans.insert")
	if !ok {
		t.Fatal("no operation plans workers from a Blueprint")
	}

	err = guards.BeforeRow(ctx, sess.ID, op, map[string]any{"blueprint_path": "plans/x.md"})
	var reject *toolrejection.ToolReject
	if !errors.As(err, &reject) || reject.Code != policycode.SpecPostureDelegationForbidden {
		t.Fatalf("a blueprint plan in spec posture: err = %v, want SPEC_POSTURE_DELEGATION_FORBIDDEN", err)
	}
	if err := guards.Policy().EvaluateInvoke(ctx, sessionRec, toolcontract.ToolCommand, map[string]any{"command": "cat README.md"}); err != nil {
		t.Fatalf("on-surface read in spec posture: %v", err)
	}
}
