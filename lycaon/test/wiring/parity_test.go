package wiring

import (
	"testing"

	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/recordrelations"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/toolrejection"
	wire "github.com/lycaon/lycaon/pkg/api"
)

// The assembled host lets a building chat plan workers from a Blueprint and
// refuses it to one that still plans.
func TestHarnessPostureRulesDecideRows(t *testing.T) {
	h := BuildForTest(t, WithRecordingLLM())
	op, ok := recordrelations.OperationNamed("blueprint_plans.insert")
	if !ok {
		t.Fatal("no operation plans workers from a Blueprint")
	}
	plan := func(posture wire.SessionPosture) error {
		sess, err := h.CreateHarnessSession(t, wire.CreateSessionRequest{Posture: posture}, t.TempDir())
		testutil.FailErr(t, "create session", err)
		return h.Sessions.Manager.Coordinator.Guards.BeforeRow(t.Context(), sess.ID, op, map[string]any{"blueprint_path": "plans/x.md"})
	}
	testutil.FailErr(t, "plan in the build posture", plan(wire.SessionPostureBuild))
	reject := toolrejection.AsToolReject(plan(wire.SessionPostureSpec))
	if reject == nil || reject.Code != policycode.SpecPostureDelegationForbidden {
		t.Fatalf("refusal in the spec posture = %+v, want SPEC_POSTURE_DELEGATION_FORBIDDEN", reject)
	}
}
