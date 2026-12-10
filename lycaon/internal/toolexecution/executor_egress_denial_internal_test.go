package toolexecution

import (
	"github.com/lycaon/lycaon/internal/policycode"
	"testing"

	"github.com/lycaon/lycaon/internal/confine"
	"github.com/lycaon/lycaon/internal/tools"
)

// A decided pre-run denial names its authored rule when one decided it and
// otherwise reports the package boundary it reached past.
func TestPreRunEgressDenialCodes(t *testing.T) {
	args := map[string]any{"command": "curl https://denied.example"}
	tc := tools.ToolContext{Identity: tools.InvocationIdentity{Agent: "implement"}}

	ruled := preRunEgressDenial("command", args, tc, confine.EgressPreDialDecision{
		Decided: true, Reason: "egress_rule_deny",
		Rule: &confine.EgressUserRule{Category: "host", Pattern: "denied.example", UnitID: "unit", PackID: "pack", Scope: "project"},
	})
	if ruled.Code != policycode.ApprovalRuleDenied || ruled.Data["rule_pattern"] != "denied.example" || ruled.Data["rule_unit_id"] != "unit" {
		t.Fatalf("rule deny = %s %v, want %s naming the rule", ruled.Code, ruled.Data, policycode.ApprovalRuleDenied)
	}

	pkg := preRunEgressDenial("command", args, tc, confine.EgressPreDialDecision{Decided: true, Reason: "package_destination_undeclared"})
	if pkg.Code != policycode.RemotePackageExecutionCapabilityDenied || pkg.Data["command"] != "curl https://denied.example" {
		t.Fatalf("package denial = %s %v, want %s with the command", pkg.Code, pkg.Data, policycode.RemotePackageExecutionCapabilityDenied)
	}
}
