package guard

import (
	"testing"

	"github.com/lycaon/lycaon/internal/oar"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/progress"
	"github.com/lycaon/lycaon/internal/testutil/oartest"
	"github.com/lycaon/lycaon/pkg/api"
)

func hasRejectCode(t *testing.T, gc *oar.GuardContext, code string) bool {
	return oartest.EvaluateHasCode(t, gc, oar.AnchorCoordinatorPreInvoke, code) ||
		oartest.EvaluateHasCode(t, gc, oar.AnchorToolPreInvoke, code) ||
		oartest.EvaluateHasCode(t, gc, oar.AnchorCoordinatorCloseoutCheck, code)
}

func TestProgressReconciliationSuccessorSelectsFromCurrentFacts(t *testing.T) {
	pipeline := oartest.NewCoordinatorGuardPipeline(t)
	if pipeline == nil {
		t.Fatal("stock progress rules failed to load")
	}
	results := &progress.Reconciliation{
		Settled:     []string{"worker"},
		Unaccounted: []progress.UnaccountedResult{{Handle: "worker#1"}},
	}
	for _, tc := range []struct {
		name                  string
		openSteps             int
		tool                  string
		waits, child, blocked bool
	}{
		{"open checklist", 1, "workers.insert", true, false, true},
		{"terminal document", 0, "workers.insert", true, false, true},
		{"nothing waits", 1, "workers.insert", false, false, false},
		{"nothing waits, terminal document", 0, "workers.insert", false, false, false},
		{"write", 1, "write", true, false, true},
		{"read only", 1, "read", true, false, false},
		{"worker child", 1, "workers.insert", true, true, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			session := &api.Session{ID: "session"}
			if tc.child {
				session.ParentSessionID = "root"
			}
			facts := oar.NewGuardContext()
			waiting := results
			if !tc.waits {
				waiting = nil
			}
			ObserveProgressReconciliationBeforeDispatch(session, tc.openSteps, tc.tool, waiting, facts)
			result, err := pipeline.EvaluateBlock(t.Context(), oar.AnchorCoordinatorPreInvoke, facts)
			if err != nil {
				t.Fatalf("stock progress selection failed: %v", err)
			}
			selected := ""
			if result != nil && result.Decision != nil {
				selected = result.Decision.Code.String()
			}
			if tc.blocked && selected != policycode.ProgressReconciliationRequired.String() || !tc.blocked && selected != "" {
				t.Fatalf("selected=%q blocked=%v", selected, tc.blocked)
			}
		})
	}
}
