package toolhost_test

import (
	"context"
	"testing"

	"github.com/lycaon/lycaon/internal/evidence"
	"github.com/lycaon/lycaon/internal/grounding"
	"github.com/lycaon/lycaon/internal/oar"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/toolfeedback"
	"github.com/lycaon/lycaon/internal/toolhost"
	"github.com/lycaon/lycaon/internal/toolrejection"
	"github.com/lycaon/lycaon/internal/tools"
)

type emptyFindingLedger struct{}

func (emptyFindingLedger) LoadLedger(context.Context, string) (evidence.Ledger, error) {
	return evidence.Ledger{}, nil
}

func TestFindingBreakerPublicationTracksLiveAudit(t *testing.T) {
	t.Parallel()
	service := toolhost.GroundingService{
		State:  grounding.NewStateStore(),
		Ledger: emptyFindingLedger{},
		Config: grounding.GroundingConfig{
			Write: grounding.GroundingModeConfig{Mode: "block"},
			CircuitBreaker: grounding.CircuitBreakerConfig{
				MaxUngroundedWarnings:    2,
				MaxConsecutiveUngrounded: 2,
				EscalateMode:             "block",
			},
		},
	}
	check := func(session string, want bool) {
		t.Helper()
		tc := tools.ToolContext{Identity: tools.InvocationIdentity{SessionID: session}}
		err := service.AuditFinding(t.Context(), "", "grep#99", tc)
		tr := toolrejection.AsToolReject(err)
		if tr == nil || tr.Code != policycode.FindingUngrounded {
			t.Fatalf("%s: expected ungrounded finding, got %v", session, err)
		}
		// Conflicting diagnostic details must neither forge nor erase the decision.
		tr.Data = map[string]any{"grounding_escalated": !want, "reason": "grounding_escalated"}
		for _, ambient := range []bool{false, true} {
			gc := oar.NewGuardContext()
			gc.Anchor = oar.AnchorToolRejected
			gc.ObserveToolCall("record_finding", nil)
			gc.Grounding.GroundingEscalated = ambient
			toolfeedback.ApplyToolRejectObservations(gc, tr)
			values, err := oar.ProjectActivation(gc)
			testutil.FailErr(t, "publish finding rejection", err)
			if got, _ := values["paintedwolf.grounding_escalated"].(bool); got != (ambient || want) {
				t.Fatalf("%s: ambient=%t blocked=%t yielded %v (%T)", session, ambient, want, values["paintedwolf.grounding_escalated"], values["paintedwolf.grounding_escalated"])
			}
		}
	}
	check("a", false)
	check("a", true)
	check("a", true)
	check("b", false)
	service.Config.CircuitBreaker.EscalateMode = "flag"
	check("a", false)
	check("b", false)
	service.State.Reset("a")
	service.Config.CircuitBreaker.EscalateMode = "block"
	check("a", false)
}
