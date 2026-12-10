package contract

import (
	"errors"
	"strings"
	"unicode/utf8"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/capabilityrequest"
	"github.com/lycaon/lycaon/internal/confine"
	"github.com/lycaon/lycaon/internal/hitl"
	"github.com/lycaon/lycaon/internal/hostresources"
	"github.com/lycaon/lycaon/internal/isolation"
	"github.com/lycaon/lycaon/internal/platform"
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
		if rej == nil || rej.Code != wantCode {
			t.Fatalf("%s: got %+v, want *ToolReject(%s)", state, rej, wantCode)
		}
		out = append(out, rejectinventory.Witness{
			Sources: sources,
			Tool:      tool,
			Recipient: "coordinator",
			State:     state,
			Decision:  decision,
			Code:      rej.Code,
		})
	}

	// 1. toolprofiles.PolicyBlockReject (internal/toolprofiles/policy_block_reject.go:26).
	policyRej := toolprofiles.PolicyBlockReject(
		&platform.PolicyDecision{Allowed: false, RejectCode: "TOOL_PROFILE_DENIED"},
		"write",
		"explore_readonly",
	)
	add("policy_block_reject", "write",
		"param github.com/lycaon/lycaon/internal/toolprofiles.PolicyBlockReject.decision",
		"TOOL_PROFILE_DENIED", policyRej)

	// 2. tools.FinalizeDirectIPForSpawn (internal/tools/direct_ip_spawn.go:14, 20, 25).
	baseDirect := tools.ToolContext{}
	baseDirect.Direct.DirectIPRequested = true
	add("direct_ip_missing_runtime", "command",
		"field github.com/lycaon/lycaon/internal/tools.InvocationDirect.DirectIPCapabilityRuntime",
		isolation.CodeDirectIPAuthorizationChanged,
		tools.FinalizeDirectIPForSpawn(baseDirect),
		rejectinventory.Source{Function: rejectinventory.DecisionIdentity(tools.FinalizeDirectIPForSpawn), Target: rejectCarrier, Branch: "if =="})

	errDirect := baseDirect
	errDirect.Direct.DirectIPCapabilityRuntime = stubDirectIPRuntime{err: errors.New("permit expired")}
	add("direct_ip_consume_error", "command",
		"(github.com/lycaon/lycaon/internal/tools.DirectIPCapabilityRuntime).ConsumePermit",
		isolation.CodeDirectIPAuthorizationChanged,
		tools.FinalizeDirectIPForSpawn(errDirect),
		rejectinventory.Source{Function: rejectinventory.DecisionIdentity(tools.FinalizeDirectIPForSpawn), Target: rejectCarrier, Branch: "if !="})

	deniedDirect := baseDirect
	deniedDirect.Direct.DirectIPCapabilityRuntime = stubDirectIPRuntime{allow: false}
	add("direct_ip_consume_false", "command",
		"(github.com/lycaon/lycaon/internal/tools.DirectIPCapabilityRuntime).ConsumePermit",
		isolation.CodeDirectIPAuthorizationChanged,
		tools.FinalizeDirectIPForSpawn(deniedDirect),
		rejectinventory.Source{Function: rejectinventory.DecisionIdentity(tools.FinalizeDirectIPForSpawn), Target: rejectCarrier, Branch: "if !"})

	// 3. capabilityrequest.ParseCapabilityRequest / ParseSocksProxyArg / SocketResolveReject
	//    (internal/capabilityrequest/capability_request.go — all 28 sites).
	_, rej := capabilityrequest.ParseCapabilityRequest(map[string]any{"capability_request": "not-an-object"})
	add("capreq_non_object", "command",
		"param github.com/lycaon/lycaon/internal/capabilityrequest.ParseCapabilityRequest.args",
		isolation.CodeCapabilityRequestInvalid, rej,
		rejectinventory.Source{Function: rejectinventory.DecisionIdentity(capabilityrequest.ParseCapabilityRequest), Target: rejectinventory.DecisionIdentity(toolrejection.RejectInvalidArguments), Branch: "if !ok"})

	_, rej = capabilityrequest.ParseCapabilityRequest(map[string]any{"capability_request": map[string]any{"unknown_field": true}})
	add("capreq_unknown_field", "command",
		rejectinventory.DecisionIdentity(toolcontract.IsCapabilityRequestField),
		isolation.CodeCapabilityRequestInvalid, rej)

	_, rej = capabilityrequest.ParseCapabilityRequest(map[string]any{"capability_request": map[string]any{"process_control": "yes"}})
	add("capreq_process_control_bad_type", "command",
		"field github.com/lycaon/lycaon/internal/capabilityrequest.CapabilityRequest.ProcessControl",
		isolation.CodeCapabilityRequestInvalid, rej,
		rejectinventory.Source{Function: rejectinventory.DecisionIdentity(capabilityrequest.ParseCapabilityRequest), Target: rejectinventory.DecisionIdentity(toolrejection.RejectInvalidArguments), Branch: "if !"})

	_, rej = capabilityrequest.ParseCapabilityRequest(map[string]any{
		"socks_proxy":        true,
		"capability_request": map[string]any{"host_execution": true},
	})
	add("capreq_host_execution_with_socks", "command",
		"field github.com/lycaon/lycaon/internal/capabilityrequest.CapabilityRequest.HostExecution",
		isolation.CodeCapabilityRequestInvalid, rej,
		rejectinventory.Source{Function: rejectinventory.DecisionIdentity(capabilityrequest.ParseCapabilityRequest), Target: rejectinventory.DecisionIdentity(toolrejection.RejectInvalidArguments), Branch: "if BoolArg"})

	_, rej = capabilityrequest.ParseCapabilityRequest(map[string]any{"capability_request": map[string]any{"write_root": 123}})
	add("capreq_path_set_invalid", "command",
		"param github.com/lycaon/lycaon/internal/capabilityrequest.parsePathSet.raw",
		isolation.CodeCapabilityRequestInvalid, rej)

	_, rej = capabilityrequest.ParseCapabilityRequest(map[string]any{"capability_request": map[string]any{"write_root": []any{"relative/path"}}})
	add("capreq_relative_path", "command",
		"param github.com/lycaon/lycaon/internal/capabilityrequest.parseCapabilityPath.raw",
		isolation.CodeCapabilityRequestInvalid, rej)

	_, rej = capabilityrequest.ParseCapabilityRequest(map[string]any{"capability_request": map[string]any{"local_listen": "not-a-list"}})
	add("capreq_local_listen_invalid", "command",
		"param github.com/lycaon/lycaon/internal/capabilityrequest.parsePortCapability.raw",
		isolation.CodeLocalListenRequestInvalid, rej)

	_, rej = capabilityrequest.ParseCapabilityRequest(map[string]any{"capability_request": map[string]any{"loopback_connect": "not-a-list"}})
	add("capreq_loopback_connect_invalid", "command",
		"param github.com/lycaon/lycaon/internal/capabilityrequest.parsePortCapability.raw",
		isolation.CodeLoopbackConnectRequestInvalid, rej)

	_, rej = capabilityrequest.ParseCapabilityRequest(map[string]any{"capability_request": map[string]any{"host_resources": 42}})
	add("capreq_host_resources_bad_list", "command",
		rejectinventory.DecisionIdentity(capabilityrequest.StringList),
		isolation.CodeCapabilityRequestInvalid, rej,
		rejectinventory.Source{Function: "github.com/lycaon/lycaon/internal/capabilityrequest.parseHostResourceIDs", Target: rejectinventory.DecisionIdentity(toolrejection.RejectInvalidArguments), Branch: "if ||"})

	_, rej = capabilityrequest.ParseCapabilityRequest(map[string]any{"capability_request": map[string]any{"host_resources": []any{"bad resource id!"}}})
	add("capreq_host_resources_parse_err", "command",
		rejectinventory.DecisionIdentity(hostresources.ParseRequirements),
		isolation.CodeCapabilityRequestInvalid, rej)

	_, rej = capabilityrequest.ParseCapabilityRequest(map[string]any{"capability_request": map[string]any{"socket_paths": 42}})
	add("capreq_socket_paths_invalid", "command",
		rejectinventory.DecisionIdentity(capabilityrequest.StringList),
		isolation.CodeSocketPathInvalid, rej,
		rejectinventory.Source{Function: "github.com/lycaon/lycaon/internal/capabilityrequest.parseSocketPaths", Target: rejectinventory.DecisionIdentity(toolrejection.RejectInvalidArguments), Branch: "if !="})

	tooManySockets := make([]any, 0, confine.MaxSocketGrants+1)
	for i := 0; i <= confine.MaxSocketGrants; i++ {
		tooManySockets = append(tooManySockets, "/tmp/sock-"+string(rune('a'+i%26))+string(rune('0'+i/26)))
	}
	_, rej = capabilityrequest.ParseCapabilityRequest(map[string]any{"capability_request": map[string]any{"socket_paths": tooManySockets}})
	add("capreq_socket_paths_limit", "command",
		rejectinventory.DecisionIdentity(capabilityrequest.StringList),
		isolation.CodeSocketPathLimit, rej)

	_, rej = capabilityrequest.ParseCapabilityRequest(map[string]any{"capability_request": map[string]any{"direct_ip": 42}})
	add("capreq_direct_ip_raw_invalid", "command",
		"param github.com/lycaon/lycaon/internal/capabilityrequest.parseDirectIP.raw",
		isolation.CodeDirectIPRequestInvalid, rej,
		rejectinventory.Source{Function: "github.com/lycaon/lycaon/internal/capabilityrequest.parseDirectIP", Target: rejectinventory.DecisionIdentity(toolrejection.RejectInvalidArguments), Branch: "default"})

	_, rej = capabilityrequest.ParseCapabilityRequest(map[string]any{"capability_request": map[string]any{"direct_ip": map[string]any{"unknown": true}}})
	add("capreq_direct_ip_object_invalid", "command",
		"param github.com/lycaon/lycaon/internal/capabilityrequest.parseDirectIPObject.obj",
		isolation.CodeDirectIPRequestInvalid, rej,
		rejectinventory.Source{Function: "github.com/lycaon/lycaon/internal/capabilityrequest.parseDirectIPObject", Target: rejectinventory.DecisionIdentity(toolrejection.RejectInvalidArguments), Branch: "if key"})

	_, rej = capabilityrequest.ParseCapabilityRequest(map[string]any{"capability_request": map[string]any{"direct_ip": map[string]any{"hosts": []any{"not-an-ip"}}}})
	add("capreq_direct_ip_hosts_invalid", "command",
		rejectinventory.DecisionIdentity(capabilityrequest.StringList),
		isolation.CodeDirectIPRequestInvalid, rej)

	_, rej = capabilityrequest.ParseSocksProxyArg(map[string]any{"socks_proxy": "not-bool"})
	add("capreq_socks_proxy_invalid", "command",
		"param github.com/lycaon/lycaon/internal/capabilityrequest.ParseSocksProxyArg.args",
		isolation.CodeSocksProxyInvalid, rej)

	add("capreq_socket_resolve_structured", "command",
		"param github.com/lycaon/lycaon/internal/capabilityrequest.SocketResolveReject.err",
		isolation.CodeSocketPathNotFound,
		capabilityrequest.SocketResolveReject(&confine.SocketResolveError{Code: confine.SocketResolveNotFound, Path: "/tmp/missing.sock"}))

	add("capreq_socket_resolve_generic", "command",
		"param github.com/lycaon/lycaon/internal/capabilityrequest.SocketResolveReject.err",
		isolation.CodeSocketPathRefused,
		capabilityrequest.SocketResolveReject(errors.New("permission denied")),
		rejectinventory.Source{Function: rejectinventory.DecisionIdentity(capabilityrequest.SocketResolveReject), Target: rejectCarrier})

	parse := func(state string, fields map[string]any, code, decision string, sources ...rejectinventory.Source) {
		_, reject := capabilityrequest.ParseCapabilityRequest(map[string]any{"capability_request": fields})
		add(state, "command", decision, code, reject, sources...)
	}
	const requestArgs = "param github.com/lycaon/lycaon/internal/capabilityrequest.ParseCapabilityRequest.args"
	parse("empty capability object", map[string]any{}, isolation.CodeCapabilityRequestInvalid, requestArgs,
		rejectinventory.Source{Function: rejectinventory.DecisionIdentity(capabilityrequest.ParseCapabilityRequest), Target: rejectinventory.DecisionIdentity(toolrejection.RejectInvalidArguments), Branch: "if =="})
	parse("inactive credential request", map[string]any{"credential_store": false}, isolation.CodeCapabilityRequestInvalid, requestArgs,
		rejectinventory.Source{Function: rejectinventory.DecisionIdentity(capabilityrequest.ParseCapabilityRequest), Target: rejectinventory.DecisionIdentity(toolrejection.RejectInvalidArguments), Branch: "if ||"})
	parse("no resource after normalization", map[string]any{"host_resources": []string{" "}}, isolation.CodeCapabilityRequestInvalid,
		"field github.com/lycaon/lycaon/internal/capabilityrequest.CapabilityRequest.HostResources",
		rejectinventory.Source{Function: rejectinventory.DecisionIdentity(capabilityrequest.ParseCapabilityRequest), Target: rejectinventory.DecisionIdentity(toolrejection.RejectInvalidArguments)})
	parse("empty write roots", map[string]any{"write_root": []any{}}, isolation.CodeCapabilityRequestInvalid,
		"param github.com/lycaon/lycaon/internal/capabilityrequest.parsePathSet.limit")
	parse("empty socket paths", map[string]any{"socket_paths": []string{}}, isolation.CodeSocketPathInvalid,
		rejectinventory.DecisionIdentity(capabilityrequest.StringList),
		rejectinventory.Source{Function: "github.com/lycaon/lycaon/internal/capabilityrequest.parseSocketPaths", Target: rejectinventory.DecisionIdentity(toolrejection.RejectInvalidArguments), Branch: "if =="})
	parse("empty socket name", map[string]any{"socket_paths": []string{" "}}, isolation.CodeSocketPathInvalid,
		rejectinventory.DecisionIdentity(strings.TrimSpace),
		rejectinventory.Source{Function: "github.com/lycaon/lycaon/internal/capabilityrequest.parseSocketPaths", Target: rejectinventory.DecisionIdentity(toolrejection.RejectInvalidArguments)})
	parse("disabled direct network", map[string]any{"direct_ip": false}, isolation.CodeDirectIPRequestInvalid,
		"param github.com/lycaon/lycaon/internal/capabilityrequest.parseDirectIP.raw",
		rejectinventory.Source{Function: "github.com/lycaon/lycaon/internal/capabilityrequest.parseDirectIP", Target: rejectinventory.DecisionIdentity(toolrejection.RejectInvalidArguments), Branch: "case bool"})
	for _, tc := range []struct {
		state string
		value any
		decision string
		branch string
	}{
		{"destinations require strings", 1, rejectinventory.DecisionIdentity(capabilityrequest.StringList), "if !="},
		{"too many destinations", make([]string, capabilityrequest.MaxDirectIPDeclaredDestinations+1), rejectinventory.DecisionIdentity(capabilityrequest.StringList), "if MaxDirectIPDeclaredDestinations"},
		{"invalid destination UTF-8", []string{string([]byte{0xff}), "if ||"}, rejectinventory.DecisionIdentity(utf8.ValidString), "if ||"},
		{"destination exceeds byte limit", []string{strings.Repeat("a", capabilityrequest.MaxDirectIPDeclaredBytes+1), "if MaxDirectIPDeclaredBytes"}, rejectinventory.DecisionIdentity(utf8.RuneCountInString), "if MaxDirectIPDeclaredBytes"},
	} {
		parse(tc.state, map[string]any{"direct_ip": map[string]any{"declared_destinations": tc.value}}, isolation.CodeDirectIPRequestInvalid, tc.decision,
			rejectinventory.Source{Function: "github.com/lycaon/lycaon/internal/capabilityrequest.parseDirectIPObject", Target: rejectinventory.DecisionIdentity(toolrejection.RejectInvalidArguments), Branch: tc.branch})
	}

	const undeclared = "terminal_capture"
	rej = capabilityrequest.ValidateCapabilityContract("command", toolcontract.Contract{}, map[string]any{undeclared: true})
	if rej == nil || rej.CapabilityContract == nil || rej.Data["capability"] != undeclared {
		t.Fatalf("missing contract refusal for %s: %+v", undeclared, rej)
	}
	add("undeclared terminal capture", "command", "github.com/lycaon/lycaon/internal/capabilityrequest.unsupportedCapability", isolation.CodeCapabilityRequestInvalid, rej)
	return out
}
