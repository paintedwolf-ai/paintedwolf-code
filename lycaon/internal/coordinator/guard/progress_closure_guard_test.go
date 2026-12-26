package guard

import (
	"testing"

	"github.com/lycaon/lycaon/internal/oar"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/progress"
	"github.com/lycaon/lycaon/internal/testutil/oartest"
	"github.com/lycaon/lycaon/pkg/api"
)

func TestObserveProgressReconciliationBeforeDispatch_blocksWhenArmed(t *testing.T) {
	sess := &api.Session{ID: "root-1"}
	gc := oar.NewGuardContext()
	ObserveProgressReconciliationBeforeDispatch(sess, 2, "task", &progress.Reconciliation{
		Jobs:        []string{"job-1"},
		Unaccounted: []progress.UnaccountedResult{{Handle: "fixer#1"}},
	}, gc)
	if !hasRejectCode(t, gc, policycode.ProgressReconciliationRequired.String()) {
		t.Fatalf("want %s in %v", policycode.ProgressReconciliationRequired, gc.Invocation.ArgValidationErrors)
	}
}

func TestObserveProgressReconciliationBeforeDispatch_allowsWhenUnarmed(t *testing.T) {
	sess := &api.Session{ID: "root-1"}
	gc := oar.NewGuardContext()
	ObserveProgressReconciliationBeforeDispatch(sess, 1, "task", nil, gc)
	if hasRejectCode(t, gc, policycode.ProgressReconciliationRequired.String()) {
		t.Fatal("unarmed latch must not observe reject")
	}
}

func TestObserveProgressReconciliationBeforeDispatch_allowsRead(t *testing.T) {
	sess := &api.Session{ID: "root-1"}
	gc := oar.NewGuardContext()
	ObserveProgressReconciliationBeforeDispatch(sess, 1, "read", &progress.Reconciliation{Jobs: []string{"job-1"}}, gc)
	if hasRejectCode(t, gc, policycode.ProgressReconciliationRequired.String()) {
		t.Fatal("read must not observe reject")
	}
}

func TestObserveProgressReconciliationBeforeDispatch_terminalDocumentStillNeedsAcknowledgement(t *testing.T) {
	sess := &api.Session{ID: "root-1"}
	gc := oar.NewGuardContext()
	ObserveProgressReconciliationBeforeDispatch(sess, 0, "task", &progress.Reconciliation{Jobs: []string{"job-1"}}, gc)
	if !hasRejectCode(t, gc, policycode.ProgressReconciliationRequired.String()) {
		t.Fatal("document transition bypassed worker acknowledgement")
	}
}

func TestObserveProgressReconciliationBeforeDispatch_skipsWorkerChild(t *testing.T) {
	sess := &api.Session{ID: "child-1", ParentSessionID: "root-1"}
	gc := oar.NewGuardContext()
	ObserveProgressReconciliationBeforeDispatch(sess, 1, "task", &progress.Reconciliation{Jobs: []string{"job-1"}}, gc)
	if hasRejectCode(t, gc, policycode.ProgressReconciliationRequired.String()) {
		t.Fatal("worker child must not observe reject")
	}
}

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
	rec := &progress.Reconciliation{
		Jobs:        []string{"job-1"},
		Settled:     []string{"worker"},
		Unaccounted: []progress.UnaccountedResult{{Handle: "worker#1"}},
	}
	for _, tc := range []struct {
		name                  string
		openSteps             int
		tool                  string
		armed, child, blocked bool
	}{
		{"open checklist", 1, "task", true, false, true},
		{"terminal document", 0, "task", true, false, true},
		{"unarmed", 1, "task", false, false, false},
		{"unarmed zero", 0, "task", false, false, false},
		{"read only", 1, "read", true, false, false},
		{"worker child", 1, "task", true, true, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			session := &api.Session{ID: "session"}
			if tc.child {
				session.ParentSessionID = "root"
			}
			facts := oar.NewGuardContext()
			var active *progress.Reconciliation
			if tc.armed {
				active = rec
			}
			ObserveProgressReconciliationBeforeDispatch(session, tc.openSteps, tc.tool, active, facts)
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
