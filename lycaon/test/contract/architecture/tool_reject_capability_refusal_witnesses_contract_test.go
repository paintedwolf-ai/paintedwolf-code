package contract

import (
	"errors"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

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

func collectExpandedCapabilityAuthorityWitnesses(t *testing.T) []rejectinventory.Witness {
	t.Helper()
	var out []rejectinventory.Witness
	add := func(state, tool, decision, wantCode string, rej *toolrejection.ToolReject, sources ...rejectinventory.Source) {
		t.Helper()
		if rej == nil || rej.Code.String() != wantCode {
			t.Fatalf("%s: got %+v, want *ToolReject(%s)", state, rej, wantCode)
		}
		out = append(out, rejectinventory.Witness{
			Sources:   sources,
			Tool:      tool,
			Recipient: "coordinator",
			State:     state,
			Decision:  decision,
			Code:      rej.Code.String(),
		})
	}

	profile := toolprofiles.NewProfilePolicyEngine(nil)
	profile.SetRuntimeToolDeny(func(name string) bool { return name == "web_search" })
	eval := platform.PolicyContext{ToolName: "web_search", ProfileID: "implement"}
	decision, err := profile.Evaluate(t.Context(), eval)
	if err != nil || decision == nil || !decision.Blocked {
		t.Fatalf("runtime exclusion: decision %+v, error %v", decision, err)
	}
	policyRej, err := toolprofiles.PolicyBlockReject(decision, eval.ToolName, eval.ProfileID)
	if err != nil {
		t.Fatalf("runtime refusal: %v", err)
	}
	add("policy_block_reject", eval.ToolName,
		"param github.com/lycaon/lycaon/internal/toolprofiles.PolicyBlockReject.decision",
		policycode.WebSearchDisabled.String(), policyRej)

	baseDirect := tools.ToolContext{}
	baseDirect.Direct.DirectIPRequested = true
	add("direct_ip_missing_runtime", "command",
		"field github.com/lycaon/lycaon/internal/tools.InvocationDirect.DirectIPCapabilityRuntime",
		policycode.SandboxDirectIpAuthorizationChanged.String(),
		tools.FinalizeDirectIPForSpawn(baseDirect),
		rejectinventory.Source{Function: rejectinventory.DecisionIdentity(tools.FinalizeDirectIPForSpawn), Target: rejectCarrier, Branch: "if =="})

	errDirect := baseDirect
	errDirect.Direct.DirectIPCapabilityRuntime = stubDirectIPRuntime{err: errors.New("permit expired")}
	add("direct_ip_consume_error", "command",
		"(github.com/lycaon/lycaon/internal/tools.DirectIPCapabilityRuntime).ConsumePermit",
		policycode.SandboxDirectIpAuthorizationChanged.String(),
		tools.FinalizeDirectIPForSpawn(errDirect),
		rejectinventory.Source{Function: rejectinventory.DecisionIdentity(tools.FinalizeDirectIPForSpawn), Target: rejectCarrier, Branch: "if !="})

	deniedDirect := baseDirect
	deniedDirect.Direct.DirectIPCapabilityRuntime = stubDirectIPRuntime{allow: false}
	add("direct_ip_consume_false", "command",
		"(github.com/lycaon/lycaon/internal/tools.DirectIPCapabilityRuntime).ConsumePermit",
		policycode.SandboxDirectIpAuthorizationChanged.String(),
		tools.FinalizeDirectIPForSpawn(deniedDirect),
		rejectinventory.Source{Function: rejectinventory.DecisionIdentity(tools.FinalizeDirectIPForSpawn), Target: rejectCarrier, Branch: "if !"})

	_, rej := capabilityrequest.ParseCapabilityRequest(map[string]any{"capability_request": "not-an-object"})
	add("capreq_non_object", "command",
		"param github.com/lycaon/lycaon/internal/capabilityrequest.ParseCapabilityRequest.args",
		policycode.SandboxCapabilityRequestInvalid.String(), rej,
		rejectinventory.Source{Function: rejectinventory.DecisionIdentity(capabilityrequest.ParseCapabilityRequest), Target: rejectinventory.DecisionIdentity(toolrejection.RejectInvalidArguments), Branch: "if !ok"})

	_, rej = capabilityrequest.ParseCapabilityRequest(map[string]any{"capability_request": map[string]any{"unknown_field": true}})
	add("capreq_unknown_field", "command",
		rejectinventory.DecisionIdentity(toolcontract.IsCapabilityRequestField),
		policycode.SandboxCapabilityRequestInvalid.String(), rej)

	_, rej = capabilityrequest.ParseCapabilityRequest(map[string]any{"capability_request": map[string]any{"process_control": "yes"}})
	add("capreq_process_control_bad_type", "command",
		"param github.com/lycaon/lycaon/internal/capabilityrequest.parseTrueOrEmpty.target",
		policycode.SandboxCapabilityRequestInvalid.String(), rej,
		rejectinventory.Source{Function: "github.com/lycaon/lycaon/internal/capabilityrequest.parseTrueOrEmpty", Target: rejectinventory.DecisionIdentity(toolrejection.RejectInvalidArguments)})

	_, rej = capabilityrequest.ParseCapabilityRequest(map[string]any{
		"socks_proxy":        true,
		"capability_request": map[string]any{"host_execution": true},
	})
	add("capreq_host_execution_with_socks", "command",
		"field github.com/lycaon/lycaon/internal/capabilityrequest.CapabilityRequest.HostExecution",
		policycode.SandboxCapabilityRequestInvalid.String(), rej,
		rejectinventory.Source{Function: rejectinventory.DecisionIdentity(capabilityrequest.ParseCapabilityRequest), Target: rejectinventory.DecisionIdentity(toolrejection.RejectInvalidArguments), Branch: "if BoolArg"})

	_, rej = capabilityrequest.ParseCapabilityRequest(map[string]any{"capability_request": map[string]any{"write_root": 123}})
	add("capreq_path_element_bad_type", "command",
		"param github.com/lycaon/lycaon/internal/capabilityrequest.parseCapabilityPath.raw",
		policycode.SandboxCapabilityRequestInvalid.String(), rej,
		rejectinventory.Source{Function: "github.com/lycaon/lycaon/internal/capabilityrequest.parseCapabilityPath", Target: rejectinventory.DecisionIdentity(toolrejection.RejectInvalidArguments)})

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
		policycode.SandboxCapabilityRequestInvalid.String(), rej,
		rejectinventory.Source{Function: "github.com/lycaon/lycaon/internal/capabilityrequest.parseHostResourceIDs", Target: rejectinventory.DecisionIdentity(toolrejection.RejectInvalidArguments), Branch: "if ||"})

	_, rej = capabilityrequest.ParseCapabilityRequest(map[string]any{"capability_request": map[string]any{"host_resources": []any{"bad resource id!"}}})
	add("capreq_host_resources_parse_err", "command",
		rejectinventory.DecisionIdentity(hostresources.ParseRequirements),
		policycode.SandboxCapabilityRequestInvalid.String(), rej,
		rejectinventory.Source{Function: "github.com/lycaon/lycaon/internal/capabilityrequest.parseHostResourceIDs", Target: rejectinventory.DecisionIdentity(toolrejection.RejectInvalidArguments), Branch: "if !="})

	_, rej = capabilityrequest.ParseCapabilityRequest(map[string]any{"capability_request": map[string]any{"socket_paths": 42}})
	add("capreq_socket_paths_invalid", "command",
		rejectinventory.DecisionIdentity(capabilityrequest.StringList),
		policycode.SandboxSocketPathInvalid.String(), rej,
		rejectinventory.Source{Function: "github.com/lycaon/lycaon/internal/capabilityrequest.parseSocketPaths", Target: rejectinventory.DecisionIdentity(toolrejection.RejectInvalidArguments), Branch: "if !="})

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
		policycode.SandboxDirectIpRequestInvalid.String(), rej,
		rejectinventory.Source{Function: "github.com/lycaon/lycaon/internal/capabilityrequest.parseDirectIP", Target: rejectinventory.DecisionIdentity(toolrejection.RejectInvalidArguments), Branch: "default"})

	_, rej = capabilityrequest.ParseCapabilityRequest(map[string]any{"capability_request": map[string]any{"direct_ip": map[string]any{"unknown": true}}})
	add("capreq_direct_ip_object_invalid", "command",
		"param github.com/lycaon/lycaon/internal/capabilityrequest.parseDirectIPObject.obj",
		policycode.SandboxDirectIpRequestInvalid.String(), rej,
		rejectinventory.Source{Function: "github.com/lycaon/lycaon/internal/capabilityrequest.parseDirectIPObject", Target: rejectinventory.DecisionIdentity(toolrejection.RejectInvalidArguments), Branch: "if key"})

	_, rej = capabilityrequest.ParseSocksProxyArg(map[string]any{"socks_proxy": "not-bool"})
	add("capreq_socks_proxy_invalid", "command",
		"param github.com/lycaon/lycaon/internal/capabilityrequest.ParseSocksProxyArg.args",
		policycode.SandboxSocksProxyInvalid.String(), rej)

	add("capreq_socket_resolve_structured", "command",
		"param github.com/lycaon/lycaon/internal/capabilityrequest.SocketResolveReject.err",
		policycode.SandboxSocketPathNotFound.String(),
		capabilityrequest.SocketResolveReject(&confine.SocketResolveError{Code: confine.SocketResolveNotFound, Path: "/tmp/missing.sock"}))

	socketRefusal := func(state string, err error, branch string) {
		add(state, "command",
			"param github.com/lycaon/lycaon/internal/capabilityrequest.SocketResolveReject.err",
			policycode.SandboxSocketPathRefused.String(),
			capabilityrequest.SocketResolveReject(err),
			rejectinventory.Source{
				Function: rejectinventory.DecisionIdentity(capabilityrequest.SocketResolveReject),
				Target:   rejectinventory.DecisionIdentity(toolrejection.RejectInvalidArguments),
				Branch:   branch,
			})
	}
	socketRefusal("capreq_socket_resolve_generic", errors.New("permission denied"), "if ||")
	socketRefusal("capreq_socket_resolve_typed_nil", (*confine.SocketResolveError)(nil), "if ||")
	socketRefusal("capreq_socket_resolve_nil", nil, "if ==")

	parse := func(state string, fields map[string]any, code, decision string, sources ...rejectinventory.Source) {
		_, reject := capabilityrequest.ParseCapabilityRequest(map[string]any{"capability_request": fields})
		add(state, "command", decision, code, reject, sources...)
	}
	const requestArgs = "param github.com/lycaon/lycaon/internal/capabilityrequest.ParseCapabilityRequest.args"
	parse("empty capability object", map[string]any{}, policycode.SandboxCapabilityRequestInvalid.String(), requestArgs,
		rejectinventory.Source{Function: rejectinventory.DecisionIdentity(capabilityrequest.ParseCapabilityRequest), Target: rejectinventory.DecisionIdentity(toolrejection.RejectInvalidArguments), Branch: "if =="})
	parse("inactive credential request", map[string]any{"credential_store": false}, policycode.SandboxCapabilityRequestInvalid.String(),
		"param (*github.com/lycaon/lycaon/internal/capabilityrequest.fieldParser).CredentialStore.raw",
		rejectinventory.Source{Function: "(*github.com/lycaon/lycaon/internal/capabilityrequest.fieldParser).CredentialStore", Target: rejectinventory.DecisionIdentity(toolrejection.RejectInvalidArguments), Branch: "if ||"})
	parse("no resource after normalization", map[string]any{"host_resources": []string{" "}}, policycode.SandboxCapabilityRequestInvalid.String(),
		"github.com/lycaon/lycaon/internal/hostresources.ParseRequirements",
		rejectinventory.Source{Function: "github.com/lycaon/lycaon/internal/capabilityrequest.parseHostResourceIDs", Target: rejectinventory.DecisionIdentity(toolrejection.RejectInvalidArguments), Branch: "if =="})
	parse("empty write roots", map[string]any{"write_root": []any{}}, policycode.SandboxCapabilityRequestInvalid.String(),
		"param github.com/lycaon/lycaon/internal/capabilityrequest.parsePathSet.limit")
	parse("empty socket paths", map[string]any{"socket_paths": []string{}}, policycode.SandboxSocketPathInvalid.String(),
		rejectinventory.DecisionIdentity(capabilityrequest.StringList),
		rejectinventory.Source{Function: "github.com/lycaon/lycaon/internal/capabilityrequest.parseSocketPaths", Target: rejectinventory.DecisionIdentity(toolrejection.RejectInvalidArguments), Branch: "if =="})
	parse("empty socket name", map[string]any{"socket_paths": []string{" "}}, policycode.SandboxSocketPathInvalid.String(),
		rejectinventory.DecisionIdentity(strings.TrimSpace),
		rejectinventory.Source{Function: "github.com/lycaon/lycaon/internal/capabilityrequest.parseSocketPaths", Target: rejectinventory.DecisionIdentity(toolrejection.RejectInvalidArguments)})
	parse("disabled direct network", map[string]any{"direct_ip": false}, policycode.SandboxDirectIpRequestInvalid.String(),
		"param github.com/lycaon/lycaon/internal/capabilityrequest.parseDirectIP.raw",
		rejectinventory.Source{Function: "github.com/lycaon/lycaon/internal/capabilityrequest.parseDirectIP", Target: rejectinventory.DecisionIdentity(toolrejection.RejectInvalidArguments), Branch: "case bool"})
	for _, tc := range []struct {
		state    string
		value    any
		decision string
		branch   string
	}{
		{"destinations require strings", 1, rejectinventory.DecisionIdentity(capabilityrequest.StringList), "if !="},
		{"too many destinations", make([]string, capabilityrequest.MaxDirectIPDeclaredDestinations+1), rejectinventory.DecisionIdentity(capabilityrequest.StringList), "if MaxDirectIPDeclaredDestinations"},
		{"invalid destination UTF-8", []string{string([]byte{0xff}), "if ||"}, rejectinventory.DecisionIdentity(utf8.ValidString), "if ||"},
		{"destination exceeds byte limit", []string{strings.Repeat("a", capabilityrequest.MaxDirectIPDeclaredBytes+1), "if MaxDirectIPDeclaredBytes"}, rejectinventory.DecisionIdentity(utf8.RuneCountInString), "if MaxDirectIPDeclaredBytes"},
	} {
		parse(tc.state, map[string]any{"direct_ip": map[string]any{"declared_destinations": tc.value}}, policycode.SandboxDirectIpRequestInvalid.String(), tc.decision,
			rejectinventory.Source{Function: "github.com/lycaon/lycaon/internal/capabilityrequest.parseDirectIPObject", Target: rejectinventory.DecisionIdentity(toolrejection.RejectInvalidArguments), Branch: tc.branch})
	}

	const undeclared = "terminal_capture"
	rej = capabilityrequest.ValidateCapabilityContract("command", toolcontract.Contract{}, map[string]any{undeclared: true})
	if rej == nil || rej.CapabilityContract == nil || rej.Data["capability"] != undeclared {
		t.Fatalf("missing contract refusal for %s: %+v", undeclared, rej)
	}
	add("undeclared terminal capture", "command", "github.com/lycaon/lycaon/internal/capabilityrequest.unsupportedCapability", policycode.SandboxCapabilityRequestInvalid.String(), rej)
	return out
}
