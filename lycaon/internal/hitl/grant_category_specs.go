package hitl

import "github.com/lycaon/lycaon/pkg/api"

// Additional grant category identifiers shared across settings and capability admin.
// Overlapping categories reuse the authoritative wire constants from pkg/api.
const (
	ApprovalGrantCategoryTool         = string(api.ApprovalGrantCategoryTool)
	ApprovalGrantCategoryCommand      = string(api.ApprovalCategoryCommand)
	ApprovalGrantCategoryHostResource = string(api.ApprovalGrantCategoryHostResource)
	ApprovalGrantCategoryAgentPolicy  = string(api.ApprovalGrantCategoryAgentPolicy)
)

// ApprovalGrantCategorySpec declares the shared host behavior of one grant category.
type ApprovalGrantCategorySpec struct {
	Category string
	// WireCategory is the wire enum value emitted when projecting this grant to
	// Settings/API. Empty means the category is strictly host-internal and must
	// never leak onto the wire.
	WireCategory api.ApprovalGrantCategory
	// InternalOnly marks categories outside the public api.ApprovalGrantCategory enum.
	InternalOnly bool
	// Reusable marks categories that may carry multi-call lease authority (chat,
	// project, or device). Non-reusable categories are limited to single-use permits
	// or external provider-trust deltas and never persist as reusable grants.
	Reusable bool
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

// approvalGrantCategoryRegistry is the single ordered source of truth for all
// host approval grant categories.
var approvalGrantCategoryRegistry = []ApprovalGrantCategorySpec{
	{
		Category:     ApprovalGrantCategoryTool,
		WireCategory: api.ApprovalGrantCategoryTool,
		Reusable:     true,
	},
	{
		Category:     ApprovalGrantCategoryCommand,
		InternalOnly: true,
	},
	{
		Category:          ApprovalGrantCategoryMCP,
		WireCategory:      api.ApprovalGrantCategoryMCP,
		Reusable:          true,
		DeviceRungAllowed: true,
	},
	{
		Category:          ApprovalGrantCategoryPath,
		WireCategory:      api.ApprovalGrantCategoryPath,
		Reusable:          true,
		DeviceRungAllowed: true,
	},
	{
		Category:            ApprovalGrantCategoryHostResource,
		WireCategory:        api.ApprovalGrantCategoryHostResource,
		Reusable:            true,
		TypedOverlayMatcher: true,
		DeviceRungAllowed:   true,
	},
	{
		Category:          ApprovalGrantCategoryHost,
		WireCategory:      api.ApprovalGrantCategoryHost,
		Reusable:          true,
		DeviceRungAllowed: true,
	},
	{
		Category:            ApprovalGrantCategoryAgentPolicy,
		WireCategory:        api.ApprovalGrantCategoryAgentPolicy,
		Reusable:            true,
		TypedOverlayMatcher: true,
	},
	{
		Category:            ApprovalGrantCategoryExecutionCapability,
		WireCategory:        api.ApprovalGrantCategoryExecutionCapability,
		Reusable:            true,
		TypedOverlayMatcher: true,
	},
	{
		Category:            ApprovalGrantCategorySocketPath,
		WireCategory:        api.ApprovalGrantCategorySocketPath,
		Reusable:            true,
		TypedOverlayMatcher: true,
		RuntimeChatBound:    true,
		ElevatedEffect:      api.ElevatedAccessEffectLocalService,
	},
	{
		Category:                ApprovalGrantCategorySocketCapability,
		WireCategory:            api.ApprovalGrantCategorySocketPath,
		InternalOnly:            true,
		Reusable:                true,
		TypedOverlayMatcher:     true,
		RuntimeChatBound:        true,
		StoredInExternalRuntime: true,
		ElevatedEffect:          api.ElevatedAccessEffectLocalService,
	},
	{
		Category:                ApprovalGrantCategoryDirectIP,
		WireCategory:            api.ApprovalGrantCategoryDirectIP,
		Reusable:                true,
		TypedOverlayMatcher:     true,
		RuntimeChatBound:        true,
		StoredInExternalRuntime: true,
		ElevatedEffect:          api.ElevatedAccessEffectDirectNetwork,
	},
	{
		Category:            ApprovalGrantCategoryLocalPort,
		WireCategory:        api.ApprovalGrantCategoryLocalPort,
		Reusable:            true,
		TypedOverlayMatcher: true,
	},
	{
		Category:     ApprovalGrantCategorySecret,
		WireCategory: api.ApprovalGrantCategorySecret,
		Reusable:     true,
	},
	{
		Category:     ApprovalGrantCategorySecretRedact,
		WireCategory: api.ApprovalGrantCategorySecretRedact,
		Reusable:     true,
	},
	{
		Category:     ApprovalGrantCategoryActionSet,
		WireCategory: api.ApprovalGrantCategoryActionSet,
		Reusable:     true,
	},
	{
		Category:     ApprovalGrantCategoryPackageCoordinate,
		WireCategory: api.ApprovalGrantCategoryPackageCoordinate,
		Reusable:     true,
	},
	{
		Category:     ApprovalGrantCategoryEgressCommand,
		WireCategory: api.ApprovalGrantCategoryEgressCommand,
		Reusable:     true,
	},
	{
		Category:     ApprovalGrantCategoryControlPlane,
		InternalOnly: true,
	},
	{
		Category:     ApprovalGrantCategoryTrustDestination,
		InternalOnly: true,
	},
}

var approvalGrantCategoryIndex = buildApprovalGrantCategoryIndex()

func buildApprovalGrantCategoryIndex() map[string]ApprovalGrantCategorySpec {
	idx := make(map[string]ApprovalGrantCategorySpec, len(approvalGrantCategoryRegistry))
	for _, spec := range approvalGrantCategoryRegistry {
		idx[spec.Category] = spec
	}
	return idx
}

// AllApprovalGrantCategories returns every declared approval grant category in registry order.
func AllApprovalGrantCategories() []string {
	out := make([]string, len(approvalGrantCategoryRegistry))
	for i, spec := range approvalGrantCategoryRegistry {
		out[i] = spec.Category
	}
	return out
}

// ApprovalGrantCategorySpecFor returns the declared specification for category.
func ApprovalGrantCategorySpecFor(category string) (ApprovalGrantCategorySpec, bool) {
	spec, ok := approvalGrantCategoryIndex[category]
	return spec, ok
}
