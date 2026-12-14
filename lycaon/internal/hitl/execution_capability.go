package hitl

import (
	"github.com/lycaon/lycaon/internal/gate"
	"github.com/lycaon/lycaon/pkg/api"
)

const ApprovalGrantCategoryExecutionCapability = string(api.ApprovalGrantCategoryExecutionCapability)

// ExecutionCapability names a declared execution-boundary capability lease.
type ExecutionCapability string

const (
	ExecutionCapabilityHostExecution   ExecutionCapability = "host_execution"
	ExecutionCapabilityProcessControl  ExecutionCapability = "process_control"
	ExecutionCapabilityCredentialStore ExecutionCapability = "credential_store"
	ExecutionCapabilityProcessList     ExecutionCapability = "process_list"
	ExecutionCapabilityProcessSignal   ExecutionCapability = "process_signal"
)

// ExecutionCapabilitySpec declares the coverage copy and elevated effect for one capability.
type ExecutionCapabilitySpec struct {
	Capability     ExecutionCapability
	Coverage       string
	ElevatedEffect api.ElevatedAccessEffect
}

// executionCapabilityRegistry is the single ordered source of truth for execution capabilities.
var executionCapabilityRegistry = []ExecutionCapabilitySpec{
	{
		Capability:     ExecutionCapabilityHostExecution,
		Coverage:       "commands outside the sandbox in this chat, including sudo and setuid programs; filesystem, network, and process effects are unobserved",
		ElevatedEffect: api.ElevatedAccessEffectHostExecution,
	},
	{
		Capability:     ExecutionCapabilityProcessControl,
		Coverage:       "commands signaling outside their sandbox in this chat; filesystem and network restrictions remain applied",
		ElevatedEffect: api.ElevatedAccessEffectProcessControl,
	},
	{
		Capability:     ExecutionCapabilityCredentialStore,
		Coverage:       "commands reading the OS credential store in this chat; filesystem, write, and network restrictions remain applied",
		ElevatedEffect: api.ElevatedAccessEffectCredentialStore,
	},
	{
		Capability: ExecutionCapabilityProcessList,
		Coverage:   "host process inspection in this chat, without process arguments or environment",
	},
	{
		Capability:     ExecutionCapabilityProcessSignal,
		Coverage:       "signaling host processes in this chat; every call still resolves exact process instances",
		ElevatedEffect: api.ElevatedAccessEffectProcessControl,
	},
}

var executionCapabilityIndex = buildExecutionCapabilityIndex()

func buildExecutionCapabilityIndex() map[ExecutionCapability]ExecutionCapabilitySpec {
	idx := make(map[ExecutionCapability]ExecutionCapabilitySpec, len(executionCapabilityRegistry))
	for _, spec := range executionCapabilityRegistry {
		idx[spec.Capability] = spec
	}
	return idx
}

// AllExecutionCapabilities returns every declared execution capability in registry order.
func AllExecutionCapabilities() []ExecutionCapability {
	out := make([]ExecutionCapability, len(executionCapabilityRegistry))
	for i, spec := range executionCapabilityRegistry {
		out[i] = spec.Capability
	}
	return out
}

// ExecutionCapabilitySpecFor returns the declared specification for capability.
func ExecutionCapabilitySpecFor(capability string) (ExecutionCapabilitySpec, bool) {
	spec, ok := executionCapabilityIndex[ExecutionCapability(capability)]
	return spec, ok
}

// ExecutionCapabilityForAction uses the resolved boundary and process operation.
func ExecutionCapabilityForAction(action ProposedAction) string {
	caps := ExecutionCapabilitiesForAction(action)
	if len(caps) == 0 {
		return ""
	}
	return caps[0]
}

// ExecutionCapabilitiesForAction lists every execution capability on the action.
func ExecutionCapabilitiesForAction(action ProposedAction) []string {
	var out []string
	if action.Execution.Contained.HostExecution {
		out = append(out, string(ExecutionCapabilityHostExecution))
	}
	if action.Execution.Contained.ProcessControl {
		out = append(out, string(ExecutionCapabilityProcessControl))
	}
	if action.Execution.Contained.CredentialStore {
		out = append(out, string(ExecutionCapabilityCredentialStore))
	}
	switch action.Execution.ProcessAccess {
	case gate.ProcessAccessList:
		out = append(out, string(ExecutionCapabilityProcessList))
	case gate.ProcessAccessSignal:
		out = append(out, string(ExecutionCapabilityProcessSignal))
	}
	return out
}

// ExecutionCapabilityCoverage returns the declared coverage copy for capability.
func ExecutionCapabilityCoverage(capability string) string {
	spec, ok := ExecutionCapabilitySpecFor(capability)
	if !ok {
		return ""
	}
	return spec.Coverage
}
