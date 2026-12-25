package egressgate

import (
	"testing"

	"github.com/lycaon/lycaon/internal/confine"
	"github.com/lycaon/lycaon/internal/debugpaths"
	"github.com/lycaon/lycaon/internal/debugretention/debugretentiontest"
	"github.com/lycaon/lycaon/internal/egressproxy"
	"github.com/lycaon/lycaon/internal/observability/cmddiag"
	"github.com/lycaon/lycaon/internal/testutil/hosttest"
)

func TestObserveEgressDecisionWEAParityAndSupersession(t *testing.T) {
	cmd := confine.EgressCommand{
		SessionID:  "11111111-2222-3333-4444-555555555555",
		ProjectID:  "proj-1",
		ActionID:   "act-egress-1",
		ToolCallID: "call-egress-1",
	}

	// Disabled with production init() callbacks installed: 0 allocs/op (no host/port formatting!).
	capture := debugretentiontest.NewCapture[cmddiag.Finding](t, debugpaths.KindCommandDiagnostics, cmddiag.Close)
	ep := egressproxy.Endpoint{Host: hosttest.Host("Fixture.Invalid"), Port: 443}
	allocs := testing.AllocsPerRun(100, func() {
		brokerDecisionCallback(cmd, ep, true)
		brokerConnectionCallback(cmd, ep)
	})

	if allocs != 0 {
		t.Fatalf("disabled installed broker callbacks allocated %v allocs/op, want 0", allocs)
	}

	// Enabled: refusal followed by later superseding admission emits 0 warnings.
	capture.Enable()

	observeEgressDecisionWEA(cmd, "fixture.invalid:443", false)
	observeEgressDecisionWEA(cmd, "fixture.invalid:443", true)
	// Independent broker connection arrives after superseding admission -> 0 warnings!
	if !observeBrokerConnectionWEA(cmd, egressproxy.Endpoint{Host: hosttest.Host("fixture.invalid"), Port: 443}) {
		t.Fatal("expected broker connection after superseding admission to enqueue")
	}

	// Contradiction 1: broker observes connection to unrecorded destination -> contradiction.
	if !observeBrokerConnectionWEA(cmd, egressproxy.Endpoint{Host: hosttest.Host("unrecorded.fixture.invalid"), Port: 443}) {
		t.Fatal("expected unrecorded broker connection to enqueue")
	}

	// Contradiction 2: refusal followed by broker connection without superseding admission -> contradiction.
	refusedCmd := cmd
	refusedCmd.ActionID = "act-egress-refused"
	observeEgressDecisionWEA(refusedCmd, "refused.fixture.invalid:443", false)
	if !observeBrokerConnectionWEA(refusedCmd, egressproxy.Endpoint{Host: hosttest.Host("refused.fixture.invalid"), Port: 443}) {
		t.Fatal("expected post-refusal broker connection to enqueue")
	}
	findings := capture.Read()
	if len(findings) != 2 {
		t.Fatalf("expected 2 contradictions (unrecorded + after_refusal), got %d: %+v", len(findings), findings)
	}
	reasons := map[string]bool{}
	for _, f := range findings {
		if f.RuleID != cmddiag.RuleWEAUnrecordedOrRefusedEgress || f.Disposition != cmddiag.DispositionContradiction {
			t.Fatalf("unexpected finding: %+v", f)
		}
		reasons[f.Reason] = true
	}
	if !reasons["egress_connection_unrecorded_by_product"] || !reasons["egress_connection_after_refusal"] {
		t.Fatalf("expected both unrecorded and after_refusal reasons, got %+v", findings)
	}
}
