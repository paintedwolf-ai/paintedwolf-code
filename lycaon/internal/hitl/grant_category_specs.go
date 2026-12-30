package hitl

import "github.com/lycaon/lycaon/pkg/api"

// ApprovalGrantCategory identifies a grant in the host authority ledger.
type ApprovalGrantCategory string

// Additional grant category identifiers shared across settings and capability admin.
// Overlapping categories reuse the authoritative wire constants from pkg/api.
const (
	ApprovalGrantCategoryTool         = ApprovalGrantCategory(api.ApprovalGrantCategoryTool)
	ApprovalGrantCategoryCommand      = ApprovalGrantCategory(api.ApprovalCategoryCommand)
	ApprovalGrantCategoryHostResource = ApprovalGrantCategory(api.ApprovalGrantCategoryHostResource)
	ApprovalGrantCategoryAgentPolicy  = ApprovalGrantCategory(api.ApprovalGrantCategoryAgentPolicy)
)

// ApprovalGrantCategorySpec declares the shared host behavior of one grant category.
type ApprovalGrantCategorySpec struct {
	Category ApprovalGrantCategory
	// WireCategory is the wire enum value emitted when projecting this grant to
	// Settings/API. Empty means the category is strictly host-internal and must
	// never leak onto the wire.
	WireCategory api.ApprovalGrantCategory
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
	// DeviceCrossProject is true when a device-scoped lease of this category
	// applies across every project even when it records an originating ProjectID.
	DeviceCrossProject bool
	// DeviceAlwaysProjectBound is true when this category never applies across
	// projects at device scope even if ProjectID is empty (secret release,
	// package coordinates).
	DeviceAlwaysProjectBound bool
	// ChatScopeOnly is true when the category is enforced only at chat scope
	// and never applies at device scope (agent_policy).
	ChatScopeOnly bool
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
		Category: ApprovalGrantCategoryCommand,
	},
	{
		Category:          ApprovalGrantCategoryMCP,
		WireCategory:      api.ApprovalGrantCategoryMCP,
		Reusable:          true,
		DeviceRungAllowed: true,
	},
	{
		Category:           ApprovalGrantCategoryPath,
		WireCategory:       api.ApprovalGrantCategoryPath,
		Reusable:           true,
		DeviceRungAllowed:  true,
		DeviceCrossProject: true,
	},
	{
		Category:            ApprovalGrantCategoryHostResource,
		WireCategory:        api.ApprovalGrantCategoryHostResource,
		Reusable:            true,
		TypedOverlayMatcher: true,
		DeviceRungAllowed:   true,
		DeviceCrossProject:  true,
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
		ChatScopeOnly:       true,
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
		DeviceCrossProject:  true,
		ElevatedEffect:      api.ElevatedAccessEffectLocalService,
	},
	{
		Category:                ApprovalGrantCategorySocketCapability,
		WireCategory:            api.ApprovalGrantCategorySocketPath,
		Reusable:                true,
		TypedOverlayMatcher:     true,
		RuntimeChatBound:        true,
		StoredInExternalRuntime: true,
		DeviceCrossProject:      true,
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
		DeviceCrossProject:  true,
	},
	{
		Category:                 ApprovalGrantCategorySecret,
		WireCategory:             api.ApprovalGrantCategorySecret,
		Reusable:                 true,
		DeviceAlwaysProjectBound: true,
	},
	{
		Category:           ApprovalGrantCategorySecretRedact,
		WireCategory:       api.ApprovalGrantCategorySecretRedact,
		Reusable:           true,
		DeviceCrossProject: true,
	},
	{
		Category:     ApprovalGrantCategoryActionSet,
		WireCategory: api.ApprovalGrantCategoryActionSet,
		Reusable:     true,
	},
	{
		Category:                 ApprovalGrantCategoryPackageCoordinate,
		WireCategory:             api.ApprovalGrantCategoryPackageCoordinate,
		Reusable:                 true,
		DeviceAlwaysProjectBound: true,
	},
	{
		Category:     ApprovalGrantCategoryEgressCommand,
		WireCategory: api.ApprovalGrantCategoryEgressCommand,
		Reusable:     true,
	},
	{
		Category: ApprovalGrantCategoryControlPlane,
	},
	{
		Category: ApprovalGrantCategoryTrustDestination,
	},
}

var approvalGrantCategoryIndex = buildApprovalGrantCategoryIndex()

func buildApprovalGrantCategoryIndex() map[ApprovalGrantCategory]ApprovalGrantCategorySpec {
	idx := make(map[ApprovalGrantCategory]ApprovalGrantCategorySpec, len(approvalGrantCategoryRegistry))
	for _, spec := range approvalGrantCategoryRegistry {
		idx[spec.Category] = spec
	}
	return idx
}

// ApprovalGrantCategorySpecFor returns the declared specification for category.
func ApprovalGrantCategorySpecFor(category ApprovalGrantCategory) (ApprovalGrantCategorySpec, bool) {
	spec, ok := approvalGrantCategoryIndex[category]
	return spec, ok
}

// AllApprovalGrantCategorySpecs returns a copy of every declared category spec.
func AllApprovalGrantCategorySpecs() []ApprovalGrantCategorySpec {
	out := make([]ApprovalGrantCategorySpec, len(approvalGrantCategoryRegistry))
	copy(out, approvalGrantCategoryRegistry)
	return out
}
