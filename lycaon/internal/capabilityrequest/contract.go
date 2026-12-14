package capabilityrequest

import (
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/isolation"
	"github.com/lycaon/lycaon/internal/socketref"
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
	if name := unsupportedCapability(contract, request, args); name != "" {
		return toolrejection.RejectInvalidArguments(policycode.SandboxCapabilityRequestInvalid, map[string]any{
			"reason": "capability is not declared by the tool contract", "capability": name,
		})
	}
	return nil
}

func unsupportedCapability(contract toolcontract.Contract, request *CapabilityRequest, args map[string]any) string {
	if request != nil {
		if request.ProcessControl && !contract.Supports(toolcontract.CapabilityProcessControl) {
			return "process_control"
		}
		if request.CredentialStore && !contract.Supports(toolcontract.CapabilityCredentialStore) {
			return "credential_store"
		}
		if request.HostExecution && !contract.Supports(toolcontract.CapabilityHostExecution) {
			return "host_execution"
		}
		if len(request.HostResources) > 0 && !contract.Supports(toolcontract.CapabilityHostResource) {
			return "host_resource"
		}
		if len(request.SocketPaths) > 0 && !contract.Supports(toolcontract.CapabilitySocket) {
			return "socket"
		}
		if request.DirectIP != nil && !contract.Supports(toolcontract.CapabilityDirectIP) {
			return "direct_ip"
		}
		if request.LocalListen != nil && !contract.Supports(toolcontract.CapabilityLocalListen) {
			return "local_listen"
		}
		if request.LoopbackConnect != nil && !contract.Supports(toolcontract.CapabilityLoopbackConnect) {
			return "loopback_connect"
		}
		if len(request.WriteRoots) > 0 && !contract.Supports(toolcontract.CapabilityWriteRoot) {
			return "write_root"
		}
		if len(request.ReadPaths) > 0 && !contract.Supports(toolcontract.CapabilityReadPath) {
			return "read_path"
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
	return &toolrejection.ToolReject{Code: isolation.CodeSocketPathRefused, Data: map[string]any{
		"path": paths[0], "state": "socket_realization_unavailable", "enforcement": string(adapter.Native),
		"recovery": "use_approved_service_endpoint", "reason": socketref.ErrUnsupported.Error(),
	}}
}
