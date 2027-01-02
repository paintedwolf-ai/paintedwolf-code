package capabilityrequest

import (
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/socketref"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/internal/toolrejection"
)

// ValidateCapabilityContract checks capabilities against the tool contract.
func ValidateCapabilityContract(tool string, contract toolcontract.Contract, args map[string]any) *toolrejection.ToolReject {
	reject := refusedCapability(contract, args)
	if reject == nil {
		return nil
	}
	reject = reject.Clone()
	reject.CapabilityContract = &toolcontract.ToolCapabilitySnapshot{Tool: tool, Capabilities: contract.Capabilities}
	reject.Data["capability_request_fields"] = contract.CapabilityRequestFields()
	reject.Data["supports_local_listen"] = contract.Supports(toolcontract.CapabilityLocalListen)
	reject.Data["supports_loopback_connect"] = contract.Supports(toolcontract.CapabilityLoopbackConnect)
	return reject
}

func refusedCapability(contract toolcontract.Contract, args map[string]any) *toolrejection.ToolReject {
	request, reject := ParseCapabilityRequest(args)
	if reject != nil {
		return reject
	}
	if name := unsupportedCapability(contract, request, args); name != "" {
		return toolrejection.RejectInvalidArguments(policycode.SandboxCapabilityRequestInvalid, map[string]any{
			"reason": "capability is not declared by the tool contract", "capability": name,
		})
	}
	return nil
}

func unsupportedCapability(contract toolcontract.Contract, request *CapabilityRequest, args map[string]any) string {
	for _, field := range request.requestedFields() {
		capability, _ := toolcontract.CapabilityForRequestField(field)
		if !contract.Supports(capability) {
			return capability.Name()
		}
	}
	if _, present := args["terminal_capture"]; present && !contract.Supports(toolcontract.CapabilityTerminalCapture) {
		return "terminal_capture"
	}
	return ""
}

// ValidateNativeSocketSupport checks that a native consumer can retain the requested endpoint before review.
func ValidateNativeSocketSupport(contract toolcontract.Contract, paths []string, adapter socketref.Adapter) *toolrejection.ToolReject {
	if len(paths) == 0 || contract.SocketArg == "" || adapter.Native == socketref.RetainedObject {
		return nil
	}
	return &toolrejection.ToolReject{Code: policycode.SandboxSocketPathRefused, Data: map[string]any{
		"path": paths[0], "state": "socket_realization_unavailable", "enforcement": string(adapter.Native),
		"recovery": "use_approved_service_endpoint", "reason": socketref.ErrUnsupported.Error(),
	}}
}

// requestFieldPresence reports, per capability_request field, whether a parsed
// request asks for it.
var requestFieldPresence = map[string]func(*CapabilityRequest) bool{
	"host_resources":   func(r *CapabilityRequest) bool { return len(r.HostResources) > 0 },
	"socket_paths":     func(r *CapabilityRequest) bool { return len(r.SocketPaths) > 0 },
	"process_control":  func(r *CapabilityRequest) bool { return r.ProcessControl },
	"credential_store": func(r *CapabilityRequest) bool { return r.CredentialStore },
	"host_execution":   func(r *CapabilityRequest) bool { return r.HostExecution },
	"direct_ip":        func(r *CapabilityRequest) bool { return r.DirectIP != nil },
	"local_listen":     func(r *CapabilityRequest) bool { return r.LocalListen != nil },
	"loopback_connect": func(r *CapabilityRequest) bool { return r.LoopbackConnect != nil },
	"write_root":       func(r *CapabilityRequest) bool { return len(r.WriteRoots) > 0 },
	"read_path":        func(r *CapabilityRequest) bool { return len(r.ReadPaths) > 0 },
}

// requestedFields returns the capability_request fields r asks for, in
// declared field order.
func (r *CapabilityRequest) requestedFields() []string {
	if r == nil {
		return nil
	}
	var out []string
	for _, field := range toolcontract.CapabilityRequestFields() {
		if present := requestFieldPresence[field]; present != nil && present(r) {
			out = append(out, field)
		}
	}
	return out
}
