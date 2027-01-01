package hitl

import (
	"github.com/lycaon/lycaon/internal/gate"
	"github.com/lycaon/lycaon/pkg/api"
)

const ApprovalGrantCategoryExecutionCapability = ApprovalGrantCategory(api.ApprovalGrantCategoryExecutionCapability)

// ExecutionCapability names a declared execution-boundary capability lease.
type ExecutionCapability string

const (
	ExecutionCapabilityHostExecution   ExecutionCapability = "host_execution"
	ExecutionCapabilityProcessControl  ExecutionCapability = "process_control"
	ExecutionCapabilityCredentialStore ExecutionCapability = "credential_store"
	ExecutionCapabilityProcessList     ExecutionCapability = "process_list"
	ExecutionCapabilityProcessSignal   ExecutionCapability = "process_signal"
)

// ExecutionCapabilitySpec declares what an approval of one capability covers and its elevated effect.
type ExecutionCapabilitySpec struct {
	Capability ExecutionCapability
	// Reach names everything the approval allows, beyond the command that asked.
	Reach string
	// Limits completes the coverage with what stays restricted or unseen.
	Limits         string
	ElevatedEffect api.ElevatedAccessEffect
	// Within names the wider capability whose approval also allows this one.
	Within ExecutionCapability
}

// executionCapabilityRegistry is the single ordered source of truth for execution capabilities.
var executionCapabilityRegistry = []ExecutionCapabilitySpec{
	{
		Capability:     ExecutionCapabilityHostExecution,
		Reach:          "commands outside the sandbox",
		Limits:         ", including sudo and setuid programs; filesystem, network, and process effects are unobserved",
		ElevatedEffect: api.ElevatedAccessEffectHostExecution,
	},
	{
		Capability:     ExecutionCapabilityProcessControl,
		Reach:          "commands with process control",
		Limits:         ", which can signal outside their sandbox and list other programs' processes and open ports; filesystem and network restrictions remain applied",
		ElevatedEffect: api.ElevatedAccessEffectProcessControl,
	},
	{
		Capability:     ExecutionCapabilityCredentialStore,
		Reach:          "commands reading the OS credential store",
		Limits:         "; filesystem, write, and network restrictions remain applied",
		ElevatedEffect: api.ElevatedAccessEffectCredentialStore,
	},
	{
		Capability: ExecutionCapabilityProcessList,
		Reach:      "listings of other programs' processes and open ports",
		Limits:     ", without arguments or environment",
		Within:     ExecutionCapabilityProcessControl,
	},
	{
		Capability:     ExecutionCapabilityProcessSignal,
		Reach:          "signals to processes this session started",
		Limits:         "; every call still resolves exact process instances",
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
	return coverageOfReach(spec.Reach) + spec.Limits
}

// DirectIPReach names everything a direct network approval allows.
const DirectIPReach = "commands with direct network access"

// CoverageDirectIP is the coverage of a direct network approval.
func CoverageDirectIP() string {
	return coverageOfReach(DirectIPReach) + " under these project roots, to any destination"
}

func coverageOfReach(reach string) string { return "all " + reach + " in this chat" }

// reach names what the grant allows beyond the action that asked, or nothing
// when the card's own subject already shows all of it.
func (p ApprovalGrantPredicate) reach() string {
	switch p.Category {
	case ApprovalGrantCategoryExecutionCapability:
		spec, _ := ExecutionCapabilitySpecFor(p.Pattern)
		return spec.Reach
	case ApprovalGrantCategoryDirectIP:
		return DirectIPReach
	}
	return ""
}

// ChatTitle is the title of the choice that grants p for the chat.
func (p ApprovalGrantPredicate) ChatTitle() string {
	if reach := p.reach(); reach != "" {
		return "Allow all " + reach + " for this chat"
	}
	return TitleAllowForThisChat
}

// DayTitle is the title of the choice that grants p for one day.
func (p ApprovalGrantPredicate) DayTitle() string {
	if reach := p.reach(); reach != "" {
		return "Allow all " + reach + " for 1 day"
	}
	return TitleAllowFor1Day
}
