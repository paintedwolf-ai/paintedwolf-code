package hitl

import (
	"fmt"
	"strings"
	"time"

	"github.com/lycaon/lycaon/internal/socketref"

	"github.com/lycaon/lycaon/internal/authzledger"
	"github.com/lycaon/lycaon/internal/gate"
	"github.com/lycaon/lycaon/internal/pathgrant"
	"github.com/lycaon/lycaon/internal/secretmatch"
	"github.com/lycaon/lycaon/pkg/api"
)

// ApprovalGrantScope is the lifetime and subject boundary of reusable approval.
type ApprovalGrantScope string

const (
	ApprovalGrantScopeOnce    ApprovalGrantScope = "once"
	ApprovalGrantScopeChat    ApprovalGrantScope = "chat"
	ApprovalGrantScopeProject ApprovalGrantScope = "project"
	ApprovalGrantScopeDevice  ApprovalGrantScope = "device"
)

// ApprovalGrantPredicate is a host-derived reuse predicate.
type ApprovalGrantPredicate struct {
	Category     ApprovalGrantCategory       `json:"category"`
	Pattern      string                      `json:"pattern"`
	Path         *pathgrant.Path             `json:"path,omitempty,omitzero" yaml:"path,omitempty"`
	LocalPort    *LocalPort                  `json:"local_port,omitempty,omitzero" yaml:"local_port,omitempty"`
	Socket       *SocketSubject              `json:"socket,omitempty,omitzero" yaml:"socket,omitempty"`
	DirectIP     *DirectIPSubject            `json:"direct_ip,omitempty,omitzero" yaml:"direct_ip,omitempty"`
	ControlPlane *ApprovalControlPlaneAccess `json:"control_plane,omitempty,omitzero" yaml:"-"`
	Host         *HostSubject                `json:"host,omitempty,omitzero" yaml:"host,omitempty"`
}

// ApprovalGrantCategoryPath covers filesystem path access grants.
const ApprovalGrantCategoryPath = ApprovalGrantCategory(api.ApprovalGrantCategoryPath)

// ApprovalGrantCategoryActionSet is the lease-only category for exact planned calls.
const ApprovalGrantCategoryActionSet = ApprovalGrantCategory(api.ApprovalGrantCategoryActionSet)

// ApprovalGrantCategoryPackageCoordinate authorizes execution of verified package coordinates.
const ApprovalGrantCategoryPackageCoordinate = ApprovalGrantCategory(api.ApprovalGrantCategoryPackageCoordinate)

// ApprovalGrantCategorySecret covers exact host-keyed secret identities.
const ApprovalGrantCategorySecret = ApprovalGrantCategory(api.ApprovalGrantCategorySecret)

// ApprovalGrantCategorySecretRedact authorizes redaction, not disclosure.
const ApprovalGrantCategorySecretRedact = ApprovalGrantCategory(api.ApprovalGrantCategorySecretRedact)

// ApprovalGrantCategorySocketCapability marks a synthetic chat offer for AF_UNIX grants.
// Socket authority is recorded by SocketCapabilityRuntime, not sessionGrants.
const ApprovalGrantCategorySocketCapability ApprovalGrantCategory = "socket_capability"

// ApprovalGrantCategorySocketPath is a durable exact AF_UNIX local-service lease.
const ApprovalGrantCategorySocketPath = ApprovalGrantCategory(api.ApprovalGrantCategorySocketPath)

// ApprovalGrantCategoryDirectIP marks a chat lease stored by the capability runtime.
const ApprovalGrantCategoryDirectIP = ApprovalGrantCategory(api.ApprovalGrantCategoryDirectIP)

// ApprovalGrantCategoryHost covers outbound network host patterns.
const ApprovalGrantCategoryHost = ApprovalGrantCategory(api.ApprovalGrantCategoryHost)

// ApprovalGrantCategoryMCP covers MCP tool grants.
const ApprovalGrantCategoryMCP = ApprovalGrantCategory(api.ApprovalGrantCategoryMCP)

// Provider trust is stored with the provider configuration.
const ApprovalGrantCategoryTrustDestination ApprovalGrantCategory = "trust_destination"

// Command-network grants cover the exact command while retaining mediated observation.
const ApprovalGrantCategoryEgressCommand = ApprovalGrantCategory(api.ApprovalGrantCategoryEgressCommand)

// ApprovalGrantCategoryLocalPort covers local-network port grants (listen and/or connect).
const ApprovalGrantCategoryLocalPort = ApprovalGrantCategory(api.ApprovalGrantCategoryLocalPort)

// ApprovalGrantCategoryControlPlane covers one-use control-plane access permits.
const ApprovalGrantCategoryControlPlane ApprovalGrantCategory = "control_plane"

// ApprovalGrantWitness is the attached jail a grant was offered under.
type ApprovalGrantWitness struct {
	FSJailed    bool   `json:"fs_jailed"`
	Egress      string `json:"egress"`
	RootsDigest string `json:"roots_digest"`
	// UnheldPathRules are the path rules the card named as not holding.
	UnheldPathRules []string `json:"unheld_path_rules,omitzero"`
}

// ApprovalGrant is reusable authority minted by the host from one pending checkpoint.
type ApprovalGrant struct {
	ElevatedEffects []api.ElevatedAccessEffect `json:"elevated_effects,omitempty"`
	ID              string                     `json:"id"`
	Scope           ApprovalGrantScope         `json:"scope"`
	Predicate       ApprovalGrantPredicate     `json:"predicate"`
	ChatSessionID   string                     `json:"chat_session_id,omitempty"`
	// ProjectID is the identity a project-scoped lease binds to.
	ProjectID  string     `json:"project_id,omitempty"`
	ProjectDir string     `json:"project_dir,omitempty"`
	Title      string     `json:"title"`
	Coverage   string     `json:"coverage"`
	GrantedAt  time.Time  `json:"granted_at"`
	ExpiresAt  *time.Time `json:"expires_at,omitempty"`
	// TTLSeconds is set on a time-boxed lease before apply; ResolveExpiry
	// materializes ExpiresAt as approval time + TTL (capped by scope expiry).
	TTLSeconds     int                  `json:"ttl_seconds,omitempty"`
	ExpiresWhen    string               `json:"expires_when"`
	ReaskWhen      string               `json:"reask_when"`
	Witness        ApprovalGrantWitness `json:"witness"`
	ExactActionSet []string             `json:"exact_action_set,omitempty"`
	// SecretFingerprints contains host-only secret identities.
	SecretFingerprints []string `json:"secret_fingerprints,omitempty"`
	// SecretDestinationID binds configured provider trust.
	SecretDestinationID string `json:"secret_destination_id,omitempty"`
	// SecretRecipients is the complete reviewed set for a secret-use permission.
	SecretRecipients []secretmatch.Recipient `json:"secret_recipients,omitempty"`
	SecretNames      []string                `json:"secret_names,omitempty"`
	// Socket fields retain the approved and resolved targets.
	ApprovedPath string            `json:"approved_path,omitempty"`
	ResolvedPath string            `json:"resolved_path,omitempty"`
	Unavailable  bool              `json:"-"`
	Binding      socketref.Binding `json:"socket_binding,omitempty,omitzero" yaml:"socket_binding,omitempty"`
	Source       string            `json:"source,omitempty"`
	// GrantedByPersonID and GrantedByPolicy name whoever approved the grant:
	// exactly one is set once the grant is installed.
	GrantedByPersonID string                      `json:"granted_by_person_id,omitempty"`
	GrantedByPolicy   *authzledger.PolicyIdentity `json:"granted_by_policy,omitempty"`
	// OwnerOperationID confines rollback to the operation that installed the grant.
	OwnerOperationID string `json:"-"`
	// DirectoryIdentity binds a created-directory chat grant to its realized inode.
	DirectoryIdentity string `json:"-" yaml:"-"`
	// Permit binds a scope=once grant to one exact invocation and its digests.
	Permit *PermitBinding `json:"permit,omitempty,omitzero" yaml:"-"`
}

// SocketTargets returns the grant's socket targets from Predicate.Socket or legacy top-level fields.
func (g ApprovalGrant) SocketTargets() []ApprovalSocketTarget {
	if g.Predicate.Socket != nil && len(g.Predicate.Socket.Targets) > 0 {
		out := make([]ApprovalSocketTarget, len(g.Predicate.Socket.Targets))
		copy(out, g.Predicate.Socket.Targets)
		return out
	}
	if strings.TrimSpace(g.ApprovedPath) != "" && strings.TrimSpace(g.ResolvedPath) != "" {
		return []ApprovalSocketTarget{{
			ApprovedPath: strings.TrimSpace(g.ApprovedPath),
			ResolvedPath: strings.TrimSpace(g.ResolvedPath),
			Binding:      g.Binding,
		}}
	}
	return nil
}

// Granted reports whether the grant names the person or policy that approved it.
func (g ApprovalGrant) Granted() bool {
	return (strings.TrimSpace(g.GrantedByPersonID) != "") != (g.GrantedByPolicy != nil && g.GrantedByPolicy.Complete())
}

// AppliesInProject is the single host rule answering whether a project- or
// device-scoped grant applies to projectID. Chat- and once-scoped grants
// require chat/permit matching separately and return false here.
func (g ApprovalGrant) AppliesInProject(projectID string) bool {
	spec, ok := ApprovalGrantCategorySpecFor(g.Predicate.Category)
	pid := strings.TrimSpace(projectID)
	grantPID := strings.TrimSpace(g.ProjectID)
	switch g.Scope {
	case ApprovalGrantScopeProject:
		if ok && spec.ChatScopeOnly {
			return false
		}
		return grantPID != "" && grantPID == pid
	case ApprovalGrantScopeDevice:
		if ok && spec.ChatScopeOnly {
			return false
		}
		if ok && spec.DeviceAlwaysProjectBound {
			return grantPID != "" && grantPID == pid
		}
		if ok && spec.DeviceCrossProject {
			return true
		}
		if grantPID == "" {
			return true
		}
		return grantPID == pid
	default:
		return false
	}
}

// Reach reports the real enforcement reach of the lease across chats and
// projects, derived directly from AppliesInProject so wire projection and
// enforcement never drift.
func (g ApprovalGrant) Reach() api.ApprovalGrantReach {
	switch g.Scope {
	case ApprovalGrantScopeProject:
		if spec, ok := ApprovalGrantCategorySpecFor(g.Predicate.Category); ok && spec.ChatScopeOnly {
			return api.ApprovalGrantReachChat
		}
		return api.ApprovalGrantReachProject
	case ApprovalGrantScopeDevice:
		if spec, ok := ApprovalGrantCategorySpecFor(g.Predicate.Category); ok && spec.ChatScopeOnly {
			return api.ApprovalGrantReachChat
		}
		if g.AppliesInProject("") && g.AppliesInProject("__reach_probe__") {
			return api.ApprovalGrantReachAllProjects
		}
		return api.ApprovalGrantReachProject
	default:
		return api.ApprovalGrantReachChat
	}
}

// DayRungTTLSeconds is the one-day rung lifetime.
const DayRungTTLSeconds = 24 * 60 * 60

// TimeBounded includes once, chat lifetime, and explicit expiry, independently of scope.
func (g ApprovalGrant) TimeBounded() bool {
	return g.Scope == ApprovalGrantScopeOnce || g.Scope == ApprovalGrantScopeChat || g.TTLSeconds > 0
}

// ValidateDurableIdentity requires project_id on a project-scoped grant.
func (g ApprovalGrant) ValidateDurableIdentity() error {
	if g.Predicate.Category == ApprovalGrantCategorySocketPath {
		if err := g.Binding.ValidateShape(); err != nil {
			return err
		}
		if g.Predicate.Socket != nil {
			for _, target := range g.Predicate.Socket.Targets {
				if err := target.Binding.ValidateShape(); err != nil {
					return err
				}
			}
		}
	}
	if err := ValidateElevatedEffects(g.ElevatedEffects); err != nil {
		return err
	}
	if g.Scope == ApprovalGrantScopeProject && strings.TrimSpace(g.ProjectID) == "" {
		return fmt.Errorf("project grant requires project_id")
	}
	return nil
}

// ResolveExpiry calculates expiry from approval time and the scope ceiling.
func (g ApprovalGrant) ResolveExpiry(approvedAt time.Time) *time.Time {
	if g.TTLSeconds <= 0 {
		return g.ExpiresAt
	}
	ttl := approvedAt.UTC().Add(time.Duration(g.TTLSeconds) * time.Second)
	if g.ExpiresAt != nil && g.ExpiresAt.Before(ttl) {
		return g.ExpiresAt
	}
	return &ttl
}

// DayRung derives the one-day option from a base offer.
func DayRung(base ApprovalGrantOffer) ApprovalGrantOffer {
	offer := base
	offer.Rung = ApprovalRungDay
	offer.TTLSeconds = DayRungTTLSeconds
	offer.Grant.TTLSeconds = DayRungTTLSeconds
	offer.Title = base.Grant.Predicate.DayTitle()
	offer.Grant.Title = offer.Title
	if base.Scope == ApprovalGrantScopeChat {
		offer.ExpiresWhen = ExpiresIn1DayOrChatDeleted
	} else {
		offer.ExpiresWhen = ExpiresIn1DayOrRevoked
	}
	offer.Grant.ExpiresWhen = offer.ExpiresWhen
	offer.ID = base.ID + "-1d"
	offer.Grant.ID = offer.ID
	return offer
}

// ApprovalGrantOffer is the bounded choice attached to a checkpoint. Grant contains
// host-only authority; the wire exposes only the opaque offer id and reviewed copy.
type ApprovalGrantOffer struct {
	ID          string             `json:"id"`
	Rung        ApprovalOptionRung `json:"rung"`
	Scope       ApprovalGrantScope `json:"scope"`
	Group       string             `json:"group,omitempty"`
	Title       string             `json:"title"`
	Coverage    string             `json:"coverage"`
	ExpiresWhen string             `json:"expires_when"`
	ReaskWhen   string             `json:"reask_when"`
	// Subject is the reuse shape installed by this offer.
	Subject gate.ReuseShape `json:"-"`
	// TTLSeconds starts at approval and respects the scope expiry.
	TTLSeconds int           `json:"ttl_seconds,omitempty"`
	Grant      ApprovalGrant `json:"grant"`
	// Authority lists runtime-specific deltas installed with the lease.
	Authority []ApprovalAuthorityDelta `json:"authority,omitempty"`
	// Disabled keeps the offer in its ladder slot without making it selectable;
	// Note says why, in host copy.
	Disabled bool   `json:"disabled,omitempty"`
	Note     string `json:"note,omitempty"`
}

// DisabledOffer marks an offer as present-but-unavailable with its reason.
func DisabledOffer(offer ApprovalGrantOffer, note string) ApprovalGrantOffer {
	offer.Disabled = true
	offer.Note = note
	return offer
}
