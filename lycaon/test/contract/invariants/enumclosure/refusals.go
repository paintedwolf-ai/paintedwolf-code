package enumclosure

import (
	"go/constant"
	"path"
	"strings"

	"github.com/lycaon/lycaon/test/contract/invariants"
)

const refusalPolicyDir = "lycaon/config/packs/painted-wolf/security/policy/"

var refusalRecoveryRule = invariants.Invariant{
	Name:    "refusal-recoveries-name-their-request",
	Claim:   "Every confine.RefusalRecovery constant is named as capability_request.<field> in an after-refusal policy.",
	Anchors: []invariants.Anchor{invariants.Decl("internal/confine", "RefusalRecovery"), invariants.Dir(strings.TrimSuffix(refusalPolicyDir, "/"))},
	Exempt: []invariants.Exemption{
		{Call: "check", Finding: "violation", Key: "RecoverNone", Reason: "a floor no approval opens"},
		{Call: "check", Finding: "violation", Key: "RecoverOutboundPort", Reason: "the kernel reports a port without its address, so no exact request is known"},
		{Call: "check", Finding: "violation", Key: "RecoverNestedSandbox", Reason: "macOS forbids nested sandbox initialization; SANDBOX_TRY_HOST_EXECUTION recovers it via capability_request.host_execution"},
	},
	Check: refusalRecoveriesNameTheirRequest,
}

// Every recovery a refusal can carry is a capability request some
// after-refusal policy spells out, so no kind of refusal ends without a route
// to approval.
func refusalRecoveriesNameTheirRequest(r *invariants.Run) {
	var policies strings.Builder
	count := 0
	for _, f := range r.Tree(strings.TrimSuffix(refusalPolicyDir, "/"), ".yaml") {
		if strings.HasPrefix(path.Base(f.Rel), "SANDBOX_TRY_") {
			policies.Write(f.Bytes())
			count++
		}
	}
	r.Expect(count, "after-refusal policies")
	recoveries := typedConsts(r, "internal/confine", "RefusalRecovery")
	for _, name := range sortedKeys(recoveries) {
		c := recoveries[name]
		field := constant.StringVal(c.Val())
		id := invariants.ID{Call: "check", Finding: "violation", Key: name}
		if !strings.Contains(policies.String(), "capability_request."+field) && !r.Exempt(id) {
			r.ReportAt(c.Pos(), id, "no after-refusal policy names capability_request.%s for confine.%s", field, name)
		}
	}
}
