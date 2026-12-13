package hitl

import "github.com/lycaon/lycaon/pkg/api"

// Additional grant category identifiers shared across settings and capability admin.
const (
	ApprovalGrantCategoryTool         = "tool"
	ApprovalGrantCategoryCommand      = "command"
	ApprovalGrantCategoryHostResource = "host_resource"
	ApprovalGrantCategoryAgentPolicy  = "agent_policy"
)

// ApprovalGrantCategorySpec declares the shared host behavior of one grant category.
type ApprovalGrantCategorySpec struct {
	Category string
	// TypedOverlayMatcher is true when grant matching is handled by a dedicated
	// typed cover function instead of generic rule/predicate matching.
	TypedOverlayMatcher bool
	// RuntimeChatBound is true when chat leases bind directly to the root chat
	// without a project field in storage.
	RuntimeChatBound bool
	// StoredInExternalRuntime is true when leases are owned by a capability
	// runtime rather than persisted in durable approvals.yaml.
	StoredInExternalRuntime bool
	// DeviceRungAllowed is true when a predicate subject may offer the 30-day device rung.
	DeviceRungAllowed bool
	// ElevatedEffect is the fixed elevated-access descriptor implied by this category.
	ElevatedEffect api.ElevatedAccessEffect
}

var approvalGrantCategorySpecs = map[string]ApprovalGrantCategorySpec{
	ApprovalGrantCategoryTool: {
		Category: ApprovalGrantCategoryTool,
	},
	ApprovalGrantCategoryCommand: {
		Category: ApprovalGrantCategoryCommand,
	},
	ApprovalGrantCategoryMCP: {
		Category:          ApprovalGrantCategoryMCP,
		DeviceRungAllowed: true,
	},
	ApprovalGrantCategoryPath: {
		Category:          ApprovalGrantCategoryPath,
		DeviceRungAllowed: true,
	},
	ApprovalGrantCategoryHostResource: {
		Category:            ApprovalGrantCategoryHostResource,
		TypedOverlayMatcher: true,
		DeviceRungAllowed:   true,
	},
	ApprovalGrantCategoryHost: {
		Category:          ApprovalGrantCategoryHost,
		DeviceRungAllowed: true,
	},
	ApprovalGrantCategoryAgentPolicy: {
		Category:            ApprovalGrantCategoryAgentPolicy,
		TypedOverlayMatcher: true,
	},
	ApprovalGrantCategoryExecutionCapability: {
		Category:            ApprovalGrantCategoryExecutionCapability,
		TypedOverlayMatcher: true,
	},
	ApprovalGrantCategorySocketPath: {
		Category:            ApprovalGrantCategorySocketPath,
		TypedOverlayMatcher: true,
		RuntimeChatBound:    true,
		ElevatedEffect:      api.ElevatedAccessEffectLocalService,
	},
	ApprovalGrantCategorySocketCapability: {
		Category:                ApprovalGrantCategorySocketCapability,
		TypedOverlayMatcher:     true,
		RuntimeChatBound:        true,
		StoredInExternalRuntime: true,
		ElevatedEffect:          api.ElevatedAccessEffectLocalService,
	},
	ApprovalGrantCategoryDirectIP: {
		Category:                ApprovalGrantCategoryDirectIP,
		TypedOverlayMatcher:     true,
		RuntimeChatBound:        true,
		StoredInExternalRuntime: true,
		ElevatedEffect:          api.ElevatedAccessEffectDirectNetwork,
	},
	ApprovalGrantCategoryLocalPort: {
		Category:            ApprovalGrantCategoryLocalPort,
		TypedOverlayMatcher: true,
	},
	ApprovalGrantCategorySecret: {
		Category: ApprovalGrantCategorySecret,
	},
	ApprovalGrantCategorySecretRedact: {
		Category: ApprovalGrantCategorySecretRedact,
	},
	ApprovalGrantCategoryActionSet: {
		Category: ApprovalGrantCategoryActionSet,
	},
	ApprovalGrantCategoryPackageCoordinate: {
		Category: ApprovalGrantCategoryPackageCoordinate,
	},
	ApprovalGrantCategoryEgressCommand: {
		Category: ApprovalGrantCategoryEgressCommand,
	},
	ApprovalGrantCategoryControlPlane: {
		Category: ApprovalGrantCategoryControlPlane,
	},
	ApprovalGrantCategoryTrustDestination: {
		Category: ApprovalGrantCategoryTrustDestination,
	},
}

// AllApprovalGrantCategories returns every declared approval grant category.
func AllApprovalGrantCategories() []string {
	return []string{
		ApprovalGrantCategoryTool,
		ApprovalGrantCategoryCommand,
		ApprovalGrantCategoryMCP,
		ApprovalGrantCategoryPath,
		ApprovalGrantCategoryHostResource,
		ApprovalGrantCategoryHost,
		ApprovalGrantCategoryAgentPolicy,
		ApprovalGrantCategoryExecutionCapability,
		ApprovalGrantCategorySocketPath,
		ApprovalGrantCategorySocketCapability,
		ApprovalGrantCategoryDirectIP,
		ApprovalGrantCategoryLocalPort,
		ApprovalGrantCategorySecret,
		ApprovalGrantCategorySecretRedact,
		ApprovalGrantCategoryActionSet,
		ApprovalGrantCategoryPackageCoordinate,
		ApprovalGrantCategoryEgressCommand,
		ApprovalGrantCategoryControlPlane,
		ApprovalGrantCategoryTrustDestination,
	}
}

// ApprovalGrantCategorySpecFor returns the declared specification for category.
func ApprovalGrantCategorySpecFor(category string) (ApprovalGrantCategorySpec, bool) {
	spec, ok := approvalGrantCategorySpecs[category]
	return spec, ok
}
