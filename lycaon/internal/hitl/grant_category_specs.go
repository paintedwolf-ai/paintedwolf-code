package hitl

import (
	"strings"

	"github.com/lycaon/lycaon/pkg/api"
)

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
	// NamesMachine is true when the subject belongs to the machine and not to a
	// project. A device grant of it is saved without a project.
	NamesMachine bool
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
		Category:          ApprovalGrantCategoryPath,
		WireCategory:      api.ApprovalGrantCategoryPath,
		Reusable:          true,
		DeviceRungAllowed: true,
		NamesMachine:      true,
	},
	{
		Category:            ApprovalGrantCategoryHostResource,
		WireCategory:        api.ApprovalGrantCategoryHostResource,
		Reusable:            true,
		TypedOverlayMatcher: true,
		DeviceRungAllowed:   true,
		NamesMachine:        true,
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
		NamesMachine:        true,
	},
	{
		Category:                ApprovalGrantCategorySocketCapability,
		WireCategory:            api.ApprovalGrantCategorySocketPath,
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
		NamesMachine:        true,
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
		NamesMachine: true,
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
		Category: ApprovalGrantCategoryControlPlane,
	},
	{
		Category:     ApprovalGrantCategoryTrustDestination,
		NamesMachine: true,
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

// ForDevice returns the device grant of g's subject. Something of the machine is
// granted without a project; a site or an MCP tool keeps the project of its card.
func (g ApprovalGrant) ForDevice() ApprovalGrant {
	g.Scope, g.ChatSessionID = ApprovalGrantScopeDevice, ""
	if spec, _ := ApprovalGrantCategorySpecFor(g.Predicate.Category); spec.NamesMachine {
		g.ProjectID, g.ProjectDir = "", ""
	}
	return g
}

// Reach says where a grant holds, from the grant alone: a device grant that
// names a project holds there, and one without a project in every project.
func (g ApprovalGrant) Reach() api.ApprovalGrantReach {
	switch g.Scope {
	case ApprovalGrantScopeProject:
		return api.ApprovalGrantReachProject
	case ApprovalGrantScopeDevice:
		if strings.TrimSpace(g.ProjectID) == "" {
			return api.ApprovalGrantReachEveryProject
		}
		return api.ApprovalGrantReachProject
	case ApprovalGrantScopeOnce, ApprovalGrantScopeChat:
	}
	return api.ApprovalGrantReachChat
}

// HoldsIn reports whether a grant's reach includes work in one project. A chat
// grant holds in the chat's own project; the caller matches the chat.
func (g ApprovalGrant) HoldsIn(projectID string) bool {
	bound, here := strings.TrimSpace(g.ProjectID), strings.TrimSpace(projectID)
	switch g.Reach() {
	case api.ApprovalGrantReachEveryProject:
		return true
	case api.ApprovalGrantReachProject:
		return bound != "" && bound == here
	default:
		return bound == here
	}
}

// CoverageWithReach returns the grant's coverage as a card states it. A device
// grant says in which projects it will hold, before the person answers.
func (g ApprovalGrant) CoverageWithReach() string {
	if g.Scope != ApprovalGrantScopeDevice {
		return g.Coverage
	}
	if g.Reach() == api.ApprovalGrantReachEveryProject {
		return g.Coverage + ", in every project"
	}
	return g.Coverage + ", in this project"
}
