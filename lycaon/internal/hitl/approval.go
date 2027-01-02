package hitl

import (
	"context"

	"github.com/lycaon/lycaon/internal/pathgrant"
	"github.com/lycaon/lycaon/internal/pathrule"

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
	// Folder is the attached folder that a path rule comes from and holds in.
	Folder string `json:"folder,omitempty"`
	// CalledTool is set when a tool rule names the tool that was called, not
	// only one that the call reached.
	CalledTool bool `json:"-"`
}

// SameRule reports whether two matches cite one rule, whatever they matched.
func (m ApprovalRuleMatch) SameRule(other ApprovalRuleMatch) bool {
	m.Command, other.Command = "", ""
	m.CalledTool, other.CalledTool = false, false
	return m == other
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
	// DenyReadAsks reports that a person can release DenySubject to one exact read.
	DenyReadAsks bool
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
	// FurtherStages names the program whose further stages in this call the
	// answer covers, where the same rules ask about them.
	FurtherStages string
	// WholeCommand marks an answer about a command as a whole, which holds for
	// what each of its stages does.
	WholeCommand bool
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

// ApprovalGate evaluates whether an action requires human approval.
type ApprovalGate interface {
	Evaluate(ctx context.Context, action ProposedAction) (*ApprovalResult, error)
	// ReadHolds tells which files the action may not read without an answer, so
	// that a walk leaves them out and an opening asks; nil holds none.
	ReadHolds(ctx context.Context, action ProposedAction) *ReadHolds
	// RulesForPath returns the person's path rules that decide about path for a
	// call: those that deny it, or every one that asks.
	RulesForPath(ctx context.Context, scope ActionScope, path string) (asking, denying []ApprovalRuleMatch, err error)
	// GrantOffers returns reusable choices for the gated action.
	GrantOffers(action ProposedAction, result *ApprovalResult) ([]ApprovalGrantOffer, error)
	// AbsorbedGrantOffers omits the time rung already supplied by the card.
	AbsorbedGrantOffers(action ProposedAction, result *ApprovalResult) ([]ApprovalGrantOffer, error)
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

// PathRuleReader lists the path rules that hold for a program of an action.
type PathRuleReader interface {
	PathRules(ctx context.Context, scope ActionScope) []pathrule.Rule
}

// PersonalPlaceReader lists the person's own folders that are closed to the
// programs of an action, because the gate would ask before it reads them.
type PersonalPlaceReader interface {
	ClosedPersonalPlaces(ctx context.Context, scope ActionScope) []string
}

// PortGrantReader lists active local-port grants visible to a chat session and project.
type PortGrantReader interface {
	PortGrants(session, project string) []LocalPort
}
