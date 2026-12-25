package hitl

import (
	"context"
	"github.com/lycaon/lycaon/internal/pathgrant"

	"github.com/lycaon/lycaon/internal/confine"
	"github.com/lycaon/lycaon/internal/gate"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/pkg/api"
)

// ApprovalRuleMatch is one policy rule that governed an approval decision.
type ApprovalRuleMatch struct {
	Category string `json:"category"`
	Pattern  string `json:"pattern"`
	Effect   string `json:"effect"`
	Command  string `json:"command,omitempty"`
	UnitID   string `json:"unit_id,omitempty"`
	PackID   string `json:"pack_id,omitempty"`
	Scope    string `json:"scope,omitempty"`
}

// DetectionMatch records the rule and declared effects that raised an ask.
type DetectionMatch struct {
	PackID        string
	RuleID        string
	RuleTitle     string
	Level         string
	External      bool
	Local         bool
	Unrecoverable bool
	Tagged        bool
	CorrelationID string // informational related-alert grouping; never authorization identity
}

// ActionDetection is a rule that matched an action and the positions of the
// files it matched. It has none when it holds whatever the files are.
type ActionDetection struct {
	DetectionMatch
	Files []int
}

// ApprovalResult is the outcome of approval evaluation.
type ApprovalResult struct {
	Denied bool
	// DenyCode is the machine code for an enforcement block. Empty unless Denied.
	DenyCode policycode.Code
	// DenySubject is the path the block names, so the reject can cite it.
	DenySubject string
	// Decision names the gates and facts requiring an answer.
	Decision *gate.Decision
	// MatchedRules are ordered from device to project scope.
	MatchedRules []ApprovalRuleMatch
	// HostResourceApproval records an independent host-resource ask.
	HostResourceApproval bool
	// Detections are the matched rules in force, most severe first.
	Detections []DetectionMatch
	// GrantDelta explains why exact-action authority did not cover this action.
	GrantDelta string
	// FileAccess freezes exact canonical paths before review. It becomes
	// invocation-local authority only after this action is approved.
	FileAccess []pathgrant.Path
	// Shown is what the approval covers beyond its reasons, taken when asked.
	Shown ShownAction
}

// Required reports whether a human must answer before this action proceeds.
func (r *ApprovalResult) Required() bool { return r != nil && r.Decision != nil && !r.Denied }

// AutoApproved reports whether the action proceeds without an interruption.
func (r *ApprovalResult) AutoApproved() bool { return r != nil && r.Decision == nil && !r.Denied }

// Gate returns the primary gate for this result, or the empty gate when silent.
func (r *ApprovalResult) Gate() api.ApprovalGate {
	if r == nil || r.Decision == nil {
		return ""
	}
	return r.Decision.Primary
}

// HeldRead says why a found file stays out of a result.
type HeldRead struct {
	// Location titles the sensitive place it belongs to; empty when the host
	// refuses the file without naming a place.
	Location string
}

// ReadHolds answers for one call which files it may find but not read, because
// a call that named one would be asked about it or refused.
type ReadHolds struct {
	// Key names the approvals the answers follow from.
	Key string
	// Of judges a read of the file at the canonical path. Named is how a call
	// would name it: relative inside the project, else the path itself.
	Of func(path, named string) (HeldRead, bool)
}

// ApprovalGate evaluates whether an action requires human approval.
type ApprovalGate interface {
	Evaluate(ctx context.Context, action ProposedAction) (*ApprovalResult, error)
	// ReadHolds tells a walk which found files to leave out; nil leaves out none.
	ReadHolds(ctx context.Context, action ProposedAction) *ReadHolds
	// GrantOffers returns reusable choices for the gated action.
	GrantOffers(action ProposedAction, result *ApprovalResult) []ApprovalGrantOffer
	// AbsorbedGrantOffers omits the time rung already supplied by the card.
	AbsorbedGrantOffers(action ProposedAction, result *ApprovalResult) []ApprovalGrantOffer
	// ApplyGrant activates a checkpoint grant.
	ApplyGrant(grant ApprovalGrant) (created bool, err error)
	// GrantCovers is true only for an explicit chat or durable lease.
	GrantCovers(action ProposedAction) bool
	// HostResourceLeaseCovers is true when a live host-resource lease covers
	// every named catalog id. Device scope matches by id only.
	HostResourceLeaseCovers(action ProposedAction) bool
	// RevokeGrant removes a chat or durable grant. found is false when no grant existed.
	RevokeGrant(id string) (found bool, err error)
	// RevokeGrantInstalledBy removes a grant only when its installing operation still identifies it.
	RevokeGrantInstalledBy(id, operationID string) (found bool, err error)
	// ListGrants returns active chat and durable grants visible to a chat.
	ListGrants(chatSessionID string) []ApprovalGrant
	// SecretFingerprintsCovered checks release authority for one outbound seam.
	SecretFingerprintsCovered(chatSessionID, projectID, destinationID, surface string, fingerprints []string) bool
	// SecretRedactionStanding reports complete standing-redaction coverage.
	SecretRedactionStanding(projectID string, fingerprints []string) bool
	// PutAskQuiet installs a chat-keyed ask quiet. ttlSeconds 0 means until revoked.
	PutAskQuiet(q AskQuiet, ttlSeconds int) (AskQuiet, bool)
	// AskQuietLive reports whether key is currently quieted for the chat.
	AskQuietLive(chatSessionID, key string) (AskQuiet, bool)
	// NoteAskQuietSuppressed increments the suppressed counter on a live quiet.
	NoteAskQuietSuppressed(chatSessionID, key string)
	// ListAskQuiets returns live quiets for chat, or all chats when chat is empty.
	ListAskQuiets(chatSessionID string) []AskQuiet
	// RevokeAskQuiet drops one quiet by id. Returns false when unknown.
	RevokeAskQuiet(id string) bool
	// RevokeAskQuietInstalledBy drops a quiet only when its installing operation still identifies it.
	RevokeAskQuietInstalledBy(id, operationID string) bool
	// ForgetSession drops all remembered approvals for a chat session (on session close).
	ForgetSession(chatSessionID string)
}

// CapabilityGrantStore is the unified grant and one-use permit store owned by the approval gate.
type CapabilityGrantStore interface {
	ApplyGrant(grant ApprovalGrant) (created bool, err error)
	RevokeGrant(id string) (found bool, err error)
	RevokeGrantInstalledBy(id, operationID string) (found bool, err error)
	ListGrants(chatSessionID string) []ApprovalGrant
	FindGrantByID(id string) (ApprovalGrant, bool)
	RestoreUnavailableSocketGrant(grant ApprovalGrant) bool
	RetireSocketGrant(chatSessionID, grantID, bindingKey string)
	HasOnceGrant(key string) bool
	ConsumeOnceGrant(key string, check func(ApprovalGrant) error) (ApprovalGrant, bool, error)
	RevokeOnceGrantByKey(key string) bool
	ControlPlanePermit(identity confine.ControlPlaneInvocation, binding confine.ControlPlaneAccessBinding, actionDigest string) *confine.ControlPlanePermit
	ReleaseRun(chatSessionID string)
	ReleaseOnceCategory(chatSessionID string, category ApprovalGrantCategory)
	ForgetSession(chatSessionID string)
	Close()
}

// PathGrantReader lists active path grants visible to a chat session and project.
type PathGrantReader interface {
	PathGrants(session, project string) []pathgrant.Path
}

// PortGrantReader lists active local-port grants visible to a chat session and project.
type PortGrantReader interface {
	PortGrants(session, project string) []LocalPort
}
