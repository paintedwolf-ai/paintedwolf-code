package capabilityrequest

import (
	"github.com/lycaon/lycaon/internal/isolation"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/internal/toolrejection"
)

// ValidateCapabilityContract checks capabilities against the tool contract.
func ValidateCapabilityContract(tool string, contract toolcontract.Contract, args map[string]any) (result *toolrejection.ToolReject) {
	defer func() {
		if result == nil {
			return
		}
		if result.Data == nil {
			result.Data = map[string]any{}
		}
		result.CapabilityContract = &toolcontract.ToolCapabilitySnapshot{Tool: tool, Capabilities: contract.Capabilities}
		result.Data["capability_request_fields"] = contract.CapabilityRequestFields()
		result.Data["supports_local_listen"] = contract.Supports(toolcontract.CapabilityLocalListen)
		result.Data["supports_loopback_connect"] = contract.Supports(toolcontract.CapabilityLoopbackConnect)
	}()
	request, reject := ParseCapabilityRequest(args)
	if reject != nil {
		return reject
	}
	unsupported := func(name string) *toolrejection.ToolReject {
		return toolrejection.RejectInvalidArguments(isolation.CodeCapabilityRequestInvalid, map[string]any{
			"reason": "capability is not declared by the tool contract", "capability": name,
		})
	}
	for _, field := range request.requestedFields() {
		capability, _ := toolcontract.CapabilityForRequestField(field)
		if !contract.Supports(capability) {
			return unsupported(field)
		}
	}
	if _, present := args["terminal_capture"]; present && !contract.Supports(toolcontract.CapabilityTerminalCapture) {
		return unsupported("terminal_capture")
	}
	return nil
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
