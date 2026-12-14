package contract

import (
	"errors"
	"slices"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/capabilityrequest"
	"github.com/lycaon/lycaon/internal/confine"
	"github.com/lycaon/lycaon/internal/hitl"
	"github.com/lycaon/lycaon/internal/hostresources"

	"github.com/lycaon/lycaon/internal/platform"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/internal/toolprofiles"
	"github.com/lycaon/lycaon/internal/toolrejection"
	"github.com/lycaon/lycaon/internal/tools"
	contractcheck "github.com/lycaon/lycaon/test/contract/internal/check"
	"github.com/lycaon/lycaon/test/contract/internal/rejectinventory"
)

type stubDirectIPRuntime struct {
	allow bool
	err   error
}

func (s stubDirectIPRuntime) IssuePermit(hitl.EffectPermitIdentity, string, string, string) {}
func (s stubDirectIPRuntime) ConsumePermit(hitl.EffectPermitIdentity, string, string, string) (bool, error) {
	return s.allow, s.err
}
func (s stubDirectIPRuntime) Authorized(hitl.EffectPermitIdentity, string) bool { return false }
func (s stubDirectIPRuntime) LeaseCovers(string, hitl.DirectIPLease) bool       { return false }
func (s stubDirectIPRuntime) GrantChat(string, hitl.DirectIPLease, string, string, *time.Time) bool {
	return false
}

// expandedCapabilityAuthorityScope selects the capability-request parsing,
// direct-IP spawn finalization, and tool-profile policy-block refusal families
// enforced in this file (disjoint from requestTimeAuthorityScope).
func expandedCapabilityAuthorityScope(site rejectinventory.Site) bool {
	return site.Rel == "internal/capabilityrequest/capability_request.go" ||
		site.Rel == "internal/tools/direct_ip_spawn.go" ||
		site.Rel == "internal/toolprofiles/policy_block_reject.go"
}

func collectExpandedCapabilityAuthorityWitnesses(t *testing.T) []rejectinventory.Witness {
	t.Helper()
	var out []rejectinventory.Witness
	add := func(state, tool, decision, wantCode string, rej *toolrejection.ToolReject) {
		t.Helper()
		if rej == nil || rej.Code.String() != wantCode {
			t.Fatalf("%s: got %+v, want *ToolReject(%s)", state, rej, wantCode)
		}
		out = append(out, rejectinventory.Witness{
			Tool:      tool,
			Recipient: "coordinator",
			State:     state,
			Decision:  decision,
			Code:      rej.Code.String(),
		})
	}

	// 1. toolprofiles.PolicyBlockReject (internal/toolprofiles/policy_block_reject.go).
	profile := toolprofiles.NewProfilePolicyEngine(nil)
	profile.SetRuntimeToolDeny(func(name string) bool { return name == "web_search" })
	eval := platform.PolicyContext{ToolName: "web_search", ProfileID: "implement"}
	decision, policyEvalErr := profile.Evaluate(t.Context(), eval)
	contractcheck.FailErr(t, "runtime exclusion evaluate", policyEvalErr)
	if decision == nil || !decision.Blocked {
		t.Fatalf("runtime exclusion: decision %+v", decision)
	}
	policyRej, policyErr := toolprofiles.PolicyBlockReject(decision, eval.ToolName, eval.ProfileID)
	contractcheck.FailErr(t, "PolicyBlockReject valid decision", policyErr)
	add("policy_block_reject", eval.ToolName,
		"param github.com/lycaon/lycaon/internal/toolprofiles.PolicyBlockReject.decision",
		policycode.WebSearchDisabled.String(), policyRej)

	// 2. tools.FinalizeDirectIPForSpawn (internal/tools/direct_ip_spawn.go:14, 20, 25).
	baseDirect := tools.ToolContext{}
	baseDirect.Direct.DirectIPRequested = true
	add("direct_ip_missing_runtime", "command",
		"field github.com/lycaon/lycaon/internal/tools.InvocationDirect.DirectIPCapabilityRuntime",
		policycode.SandboxDirectIpAuthorizationChanged.String(),
		tools.FinalizeDirectIPForSpawn(baseDirect))

	errDirect := baseDirect
	errDirect.Direct.DirectIPCapabilityRuntime = stubDirectIPRuntime{err: errors.New("permit expired")}
	add("direct_ip_consume_error", "command",
		"(github.com/lycaon/lycaon/internal/tools.DirectIPCapabilityRuntime).ConsumePermit",
		policycode.SandboxDirectIpAuthorizationChanged.String(),
		tools.FinalizeDirectIPForSpawn(errDirect))

	deniedDirect := baseDirect
	deniedDirect.Direct.DirectIPCapabilityRuntime = stubDirectIPRuntime{allow: false}
	add("direct_ip_consume_false", "command",
		"(github.com/lycaon/lycaon/internal/tools.DirectIPCapabilityRuntime).ConsumePermit",
		policycode.SandboxDirectIpAuthorizationChanged.String(),
		tools.FinalizeDirectIPForSpawn(deniedDirect))

	// 3. capabilityrequest.ParseCapabilityRequest / ParseSocksProxyArg / SocketResolveReject
	//    (internal/capabilityrequest/capability_request.go — every site).
	_, rej := capabilityrequest.ParseCapabilityRequest(map[string]any{"capability_request": "not-an-object"})
	add("capreq_non_object", "command",
		"param github.com/lycaon/lycaon/internal/capabilityrequest.ParseCapabilityRequest.args",
		policycode.SandboxCapabilityRequestInvalid.String(), rej)

	_, rej = capabilityrequest.ParseCapabilityRequest(map[string]any{"capability_request": map[string]any{"unknown_field": true}})
	add("capreq_unknown_field", "command",
		rejectinventory.DecisionIdentity(toolcontract.IsCapabilityRequestField),
		policycode.SandboxCapabilityRequestInvalid.String(), rej)

	_, rej = capabilityrequest.ParseCapabilityRequest(map[string]any{"capability_request": map[string]any{"process_control": "yes"}})
	add("capreq_process_control_bad_type", "command",
		"param github.com/lycaon/lycaon/internal/capabilityrequest.parseTrueOrEmpty.target",
		policycode.SandboxCapabilityRequestInvalid.String(), rej)

	_, rej = capabilityrequest.ParseCapabilityRequest(map[string]any{"capability_request": map[string]any{"credential_store": "yes"}})
	add("capreq_credential_store_bad_type", "command",
		"param (*github.com/lycaon/lycaon/internal/capabilityrequest.fieldParser).CredentialStore.raw",
		policycode.SandboxCapabilityRequestInvalid.String(), rej)

	_, rej = capabilityrequest.ParseCapabilityRequest(map[string]any{
		"socks_proxy":        true,
		"capability_request": map[string]any{"host_execution": true},
	})
	add("capreq_host_execution_with_socks", "command",
		"field github.com/lycaon/lycaon/internal/capabilityrequest.CapabilityRequest.HostExecution",
		policycode.SandboxCapabilityRequestInvalid.String(), rej)

	_, rej = capabilityrequest.ParseCapabilityRequest(map[string]any{"capability_request": map[string]any{"write_root": 123}})
	add("capreq_path_set_invalid", "command",
		"param github.com/lycaon/lycaon/internal/capabilityrequest.parsePathSet.raw",
		policycode.SandboxCapabilityRequestInvalid.String(), rej)

	_, rej = capabilityrequest.ParseCapabilityRequest(map[string]any{"capability_request": map[string]any{"write_root": []any{"relative/path"}}})
	add("capreq_relative_path", "command",
		"param github.com/lycaon/lycaon/internal/capabilityrequest.parseCapabilityPath.raw",
		policycode.SandboxCapabilityRequestInvalid.String(), rej)

	_, rej = capabilityrequest.ParseCapabilityRequest(map[string]any{"capability_request": map[string]any{"local_listen": "not-a-list"}})
	add("capreq_local_listen_invalid", "command",
		"param github.com/lycaon/lycaon/internal/capabilityrequest.parsePortCapability.raw",
		policycode.SandboxLocalListenRequestInvalid.String(), rej)

	_, rej = capabilityrequest.ParseCapabilityRequest(map[string]any{"capability_request": map[string]any{"loopback_connect": "not-a-list"}})
	add("capreq_loopback_connect_invalid", "command",
		"param github.com/lycaon/lycaon/internal/capabilityrequest.parsePortCapability.raw",
		policycode.SandboxLoopbackConnectRequestInvalid.String(), rej)

	_, rej = capabilityrequest.ParseCapabilityRequest(map[string]any{"capability_request": map[string]any{"host_resources": 42}})
	add("capreq_host_resources_bad_list", "command",
		rejectinventory.DecisionIdentity(capabilityrequest.StringList),
		policycode.SandboxCapabilityRequestInvalid.String(), rej)

	_, rej = capabilityrequest.ParseCapabilityRequest(map[string]any{"capability_request": map[string]any{"host_resources": []any{"bad resource id!"}}})
	add("capreq_host_resources_parse_err", "command",
		rejectinventory.DecisionIdentity(hostresources.ParseRequirements),
		policycode.SandboxCapabilityRequestInvalid.String(), rej)

	_, rej = capabilityrequest.ParseCapabilityRequest(map[string]any{"capability_request": map[string]any{"socket_paths": 42}})
	add("capreq_socket_paths_invalid", "command",
		rejectinventory.DecisionIdentity(capabilityrequest.StringList),
		policycode.SandboxSocketPathInvalid.String(), rej)

	tooManySockets := make([]any, 0, confine.MaxSocketGrants+1)
	for i := 0; i <= confine.MaxSocketGrants; i++ {
		tooManySockets = append(tooManySockets, "/tmp/sock-"+string(rune('a'+i%26))+string(rune('0'+i/26)))
	}
	_, rej = capabilityrequest.ParseCapabilityRequest(map[string]any{"capability_request": map[string]any{"socket_paths": tooManySockets}})
	add("capreq_socket_paths_limit", "command",
		rejectinventory.DecisionIdentity(capabilityrequest.StringList),
		policycode.SandboxSocketPathLimit.String(), rej)

	_, rej = capabilityrequest.ParseCapabilityRequest(map[string]any{"capability_request": map[string]any{"direct_ip": 42}})
	add("capreq_direct_ip_raw_invalid", "command",
		"param github.com/lycaon/lycaon/internal/capabilityrequest.parseDirectIP.raw",
		policycode.SandboxDirectIpRequestInvalid.String(), rej)

	_, rej = capabilityrequest.ParseCapabilityRequest(map[string]any{"capability_request": map[string]any{"direct_ip": map[string]any{"unknown": true}}})
	add("capreq_direct_ip_object_invalid", "command",
		"param github.com/lycaon/lycaon/internal/capabilityrequest.parseDirectIPObject.obj",
		policycode.SandboxDirectIpRequestInvalid.String(), rej)

	_, rej = capabilityrequest.ParseCapabilityRequest(map[string]any{"capability_request": map[string]any{"direct_ip": map[string]any{"hosts": []any{"not-an-ip"}}}})
	add("capreq_direct_ip_hosts_invalid", "command",
		rejectinventory.DecisionIdentity(capabilityrequest.StringList),
		policycode.SandboxDirectIpRequestInvalid.String(), rej)

	_, rej = capabilityrequest.ParseSocksProxyArg(map[string]any{"socks_proxy": "not-bool"})
	add("capreq_socks_proxy_invalid", "command",
		"param github.com/lycaon/lycaon/internal/capabilityrequest.ParseSocksProxyArg.args",
		policycode.SandboxSocksProxyInvalid.String(), rej)

	add("capreq_socket_resolve_structured", "command",
		"param github.com/lycaon/lycaon/internal/capabilityrequest.SocketResolveReject.se",
		policycode.SandboxSocketPathNotFound.String(),
		capabilityrequest.SocketResolveReject(&confine.SocketResolveError{Code: confine.SocketResolveNotFound, Path: "/tmp/missing.sock"}))

	add("capreq_socket_resolve_generic", "command",
		"param github.com/lycaon/lycaon/internal/capabilityrequest.SocketResolveReject.se",
		policycode.SandboxSocketPathRefused.String(),
		capabilityrequest.SocketPathReject("/tmp/refused.sock", errors.New("permission denied")))

	return out
}

// TestExpandedCapabilityRefusalSitesHaveExecutableWitnesses enforces executable
// production occurrence witnesses across every structured authority refusal
// sites in capabilityrequest, direct_ip_spawn, and toolprofiles.
func TestExpandedCapabilityRefusalSitesHaveExecutableWitnesses(t *testing.T) {
	t.Parallel()
	inv := scanToolRejectEmission(t)
	inScopeTotal := 0
	for _, s := range inv.Sites {
		if s.Authority && expandedCapabilityAuthorityScope(s) {
			inScopeTotal++
		}
	}
	if inScopeTotal == 0 {
		t.Fatal("expanded capability authority scope matched zero sites")
	}
	witnesses := collectExpandedCapabilityAuthorityWitnesses(t)
	unwitnessed := rejectinventory.UnwitnessedDecisions(inv, expandedCapabilityAuthorityScope, witnesses)
	t.Logf("expanded capability/policy authority refusals: %d/%d witnessed (%d unwitnessed)",
		inScopeTotal-len(unwitnessed), inScopeTotal, len(unwitnessed))
	for _, f := range unwitnessed {
		t.Errorf("unwitnessed expanded authority refusal: %s", f.String())
	}
}

// Negative control: dropping an executable witness from the expanded capability
// refusal suite must fail rejectinventory.UnwitnessedDecisions and identify the
// affected site by file, code, and decision route.
func TestExpandedCapabilityRefusalWitnessGateDetectsUnwitnessedSite(t *testing.T) {
	t.Parallel()
	inv := scanToolRejectEmission(t)
	witnesses := collectExpandedCapabilityAuthorityWitnesses(t)
	if got := rejectinventory.UnwitnessedDecisions(inv, expandedCapabilityAuthorityScope, witnesses); len(got) != 0 {
		t.Fatalf("unmodified neighbour had unwitnessed sites: %v", got)
	}
	withoutPolicy := slices.DeleteFunc(slices.Clone(witnesses), func(w rejectinventory.Witness) bool {
		return w.State == "policy_block_reject"
	})
	findings := rejectinventory.UnwitnessedDecisions(inv, expandedCapabilityAuthorityScope, withoutPolicy)
	if len(findings) != 1 || findings[0].Site.Rel != "internal/toolprofiles/policy_block_reject.go" {
		t.Fatalf("expected 1 finding for policy_block_reject.go, got %v", findings)
	}
	withoutSocks := slices.DeleteFunc(slices.Clone(witnesses), func(w rejectinventory.Witness) bool {
		return w.State == "capreq_socks_proxy_invalid"
	})
	socksFindings := rejectinventory.UnwitnessedDecisions(inv, expandedCapabilityAuthorityScope, withoutSocks)
	if len(socksFindings) != 1 || socksFindings[0].Site.Rel != "internal/capabilityrequest/capability_request.go" {
		t.Fatalf("expected 1 finding for capability_request.go socks_proxy, got %v", socksFindings)
	}
}
