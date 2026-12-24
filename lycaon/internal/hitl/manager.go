// Package hitl evaluates approval policy and manages human checkpoints.
package hitl

import (
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/lycaon/lycaon/internal/confine"
	"github.com/lycaon/lycaon/internal/gate"
	"github.com/lycaon/lycaon/internal/packageexec"
	"github.com/lycaon/lycaon/internal/pathgrant"
	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/pkg/api"
)

// DecisionType is the kind of human decision requested.
type DecisionType string

const (
	DecisionTypeApprove DecisionType = "approve"
)

// DefaultCheckpointTimeout is the unanswered-checkpoint expiry. Elapsed
// checkpoints resolve denied so the turn unblocks.
const DefaultCheckpointTimeout = 24 * time.Hour

// DecisionStatus is the lifecycle state of a HITL decision.
type DecisionStatus string

const (
	DecisionStatusPending  DecisionStatus = "pending"
	DecisionStatusApproved DecisionStatus = "approved"
	DecisionStatusRejected DecisionStatus = "rejected"
	DecisionStatusExpired  DecisionStatus = "expired"
	DecisionStatusCanceled DecisionStatus = "canceled"
)

// ProposedAction describes what the agent wants to do, structured into cohesive host fact domains.
type ProposedAction struct {
	Invocation   ActionInvocation
	Scope        ActionScope
	Execution    ActionExecution
	Resources    ActionResources
	Mutations    ActionMutations
	Presentation ActionPresentation
	Sockets      ActionSockets
	Egress       ActionEgress
}

// ActionInvocation captures tool invocation facts.
type ActionInvocation struct {
	NativeInputs  *NativeActionInputs `json:"-"`
	BoundStages   []toolcontract.ExecutionStage
	Tool          string
	EntryTool     string // the program entry that reached Tool; tool rules match either
	Args          map[string]any
	Files         []string
	ResolvedFiles []string
	// Places tells where each of Files lies, in the same order.
	Places []projectroot.FilePlaces `json:"-"`
	// NativePathTargets are the bound command owner's file operands. A present
	// empty slice means the native form has no file operand.
	NativePathTargets []NativePathTarget
	// ApprovedFileAccess carries exact authority already approved for this invocation.
	ApprovedFileAccess []pathgrant.Path `json:"-"`
	// CurrentActionReview carries the exact reasons approved by a human checkpoint for this invocation.
	CurrentActionReview *CurrentActionReview `json:"-"`
	ToolCallID          string
	ActionID            string
}

// CurrentActionReview records the exact policy reasons and subjects reviewed
// and approved by a human checkpoint for the current invocation.
type CurrentActionReview struct {
	SessionID      string
	ToolCallID     string
	InvocationID   string
	ActionID       string
	ActionKey      string
	Cited          []gate.Fact
	ReasonSegments []string
	Detection      *DetectionMatch
	MatchedRules   []ApprovalRuleMatch
	AgentPolicy    []AgentPolicyTarget
	// Files are the files the card named and what it said happens to them.
	Files []NativePathTarget
}

// ReviewedFiles returns the files an action names, each once and at its physical
// path. ResolvedFiles lists those paths in the same order, policy writes last. A
// tool that binds no operands is taken to write the paths it names.
func ReviewedFiles(action ProposedAction) []NativePathTarget {
	var files []NativePathTarget
	inv := action.Invocation
	for i, path := range inv.Files {
		target := NativePathTarget{Path: path, Write: true}
		if i < len(inv.NativePathTargets) {
			target.Write = inv.NativePathTargets[i].Write
		}
		if i < len(inv.ResolvedFiles) && inv.ResolvedFiles[i] != "" {
			target.Path = inv.ResolvedFiles[i]
		} else if canonical := pathgrant.Canonical(path); canonical != "" {
			target.Path = canonical
		}
		if !slices.Contains(files, target) {
			files = append(files, target)
		}
	}
	return files
}

// ActionKeyForCurrentReview returns the action identity for current-call review
// matching; ExecutionBoundaryDigest is verified separately against confine.Request.
func ActionKeyForCurrentReview(action ProposedAction) string {
	action.Execution.ExecutionBoundaryDigest = ""
	return GrantKey(action).String()
}

// CurrentActionReviewCovers reports whether the current invocation's human
// review already covers the evaluated decision, detection, and rule matches.
func CurrentActionReviewCovers(
	action ProposedAction,
	decision *gate.Decision,
	citation *DetectionMatch,
	matchedRules []ApprovalRuleMatch,
) bool {
	review := action.Invocation.CurrentActionReview
	if review == nil || decision == nil {
		return false
	}
	if review.SessionID == "" || review.SessionID != action.Scope.SessionID ||
		review.ActionID != action.Invocation.ActionID {
		return false
	}
	actionKey := ActionKeyForCurrentReview(action)
	if actionKey == "" || review.ActionKey != actionKey {
		return false
	}
	gates := decision.Gates()
	if len(gates) == 0 || len(decision.Cited) == 0 || len(review.Cited) == 0 {
		return false
	}
	for _, fact := range decision.Cited {
		if fact.IsExecutionBoundary() || !slices.Contains(review.Cited, fact) {
			return false
		}
	}
	segments := decision.ReasonSegments()
	if strings.TrimSpace(decision.ReasonKey) != "" && len(segments) == 0 {
		return false
	}
	for _, segment := range segments {
		if !slices.Contains(review.ReasonSegments, segment) {
			return false
		}
	}
	if slices.Contains(gates, api.GateAgentPolicyChange) {
		if len(action.Mutations.AgentPolicy) == 0 {
			return false
		}
		for _, target := range action.Mutations.AgentPolicy {
			if !slices.Contains(review.AgentPolicy, target) {
				return false
			}
		}
	}
	if citation != nil || slices.Contains(gates, api.GateAuthorityMisuse) {
		if review.Detection == nil || citation == nil || !detectionIdentityEqual(*review.Detection, *citation) {
			return false
		}
	}
	for _, match := range matchedRules {
		if !slices.Contains(review.MatchedRules, match) {
			return false
		}
	}
	for _, file := range ReviewedFiles(action) {
		// A folder the card named stands for the files in it.
		if !slices.ContainsFunc(review.Files, func(named NativePathTarget) bool {
			return (named.Write || !file.Write) && confine.PathAtOrUnder(file.Path, named.Path)
		}) {
			return false
		}
	}
	return true
}

func detectionIdentityEqual(a, b DetectionMatch) bool {
	return a.PackID == b.PackID &&
		a.RuleID == b.RuleID &&
		a.RuleTitle == b.RuleTitle &&
		a.Level == b.Level &&
		a.External == b.External &&
		a.Local == b.Local &&
		a.Unrecoverable == b.Unrecoverable &&
		a.Tagged == b.Tagged
}

type NativePathTarget struct {
	Path  string
	Write bool
}

// OnTargets returns the action on those of its file operands that keep accepts.
func (a ProposedAction) OnTargets(keep func(NativePathTarget) bool) ProposedAction {
	inv := a.Invocation
	targets, files, resolved, places := []NativePathTarget{}, []string{}, []string{}, []projectroot.FilePlaces{}
	for i, target := range inv.NativePathTargets {
		if !keep(target) {
			continue
		}
		targets, files = append(targets, target), append(files, target.Path)
		if i < len(inv.ResolvedFiles) {
			resolved = append(resolved, inv.ResolvedFiles[i])
		}
		if i < len(inv.Places) {
			places = append(places, inv.Places[i])
		}
	}
	inv.NativePathTargets, inv.Files, inv.ResolvedFiles, inv.Places = targets, files, resolved, places
	a.Invocation = inv
	return a
}

// UnplacedFile is the place of a file named by a path alone.
func UnplacedFile(path string) projectroot.Place {
	path = filepath.ToSlash(path)
	return projectroot.Place{Rel: path, Abs: path}
}

// FilePlaces tells where the files the action names lie.
func (a ProposedAction) FilePlaces() []projectroot.FilePlaces {
	if len(a.Invocation.Places) == len(a.Invocation.Files) {
		return a.Invocation.Places
	}
	places := make([]projectroot.FilePlaces, 0, len(a.Invocation.Files))
	for _, file := range a.Invocation.Files {
		places = append(places, projectroot.FilePlaces{Own: []projectroot.Place{UnplacedFile(file)}})
	}
	return places
}

// ActionScope binds an action to its project and session context.
type ActionScope struct {
	ProjectID  string
	ProjectDir string
	// Folders are the project's attached folders.
	Folders            []projectroot.RootRef `json:"-"`
	SessionID          string
	RootSessionID      string
	SessionScratchRoot string
	SessionOutputRoot  string
	GrantedWriteRoots  []string
}

// ChatSession returns the chat that chat-scoped authority belongs to:
// RootSessionID when set, else the action's own SessionID.
func (s ActionScope) ChatSession() string {
	if s.RootSessionID != "" {
		return s.RootSessionID
	}
	return s.SessionID
}

// HasProjectIdentity reports whether the scope carries a project id.
func (s ActionScope) HasProjectIdentity() bool {
	return strings.TrimSpace(s.ProjectID) != ""
}

// ActionExecution captures execution boundaries, process targets, and packages.
type ActionExecution struct {
	Contained                       Contained
	ProcessAccess                   gate.ProcessAccess
	ProcessTargets                  []ApprovalTarget
	ExecutionBoundaryDigest         string
	AuthorizedExecutionCapabilities []string `json:"-"`
	PackageExecution                *packageexec.Execution
}

// ActionResources carries host-resolved policy identity and resource targets.
type ActionResources struct {
	ApprovalCategory     string
	ApprovalSubject      string
	HostResources        []string
	HostResourceFamilies []string
}

// ActionMutations carries pending file and policy mutations.
type ActionMutations struct {
	// RecoveryLoss marks host-observed loss of undo for a prepared removal.
	RecoveryLoss bool `json:"recovery_loss,omitempty"`
	FileChanges  []api.ApprovalFileChange
	AgentPolicy  []AgentPolicyTarget
}

// ActionPresentation captures card presentation facts.
type ActionPresentation struct {
	Command          string
	PresentationTool string
	EstimatedImpact  string
}

// ActionSockets captures UNIX domain socket grants and authorization facts.
type ActionSockets struct {
	SocketGrants            []confine.SocketGrant
	SocketScopes            map[string]confine.SocketScope
	AuthorizedSocketDigests []string
}

// ActionEgress captures network egress facts.
type ActionEgress struct {
	AuthorizedDirectIP   bool
	DirectIPRequested    bool
	Visibility           string
	DeclaredDestinations []string
}

// ChatSession returns the chat that chat-scoped authority belongs to.
func (a ProposedAction) ChatSession() string {
	return a.Scope.ChatSession()
}

// HasProjectIdentity reports whether the action carries a project id.
func (a ProposedAction) HasProjectIdentity() bool {
	return a.Scope.HasProjectIdentity()
}

// DecisionResult is the human resolution payload.
type DecisionResult struct {
	Approved bool
	// OptionID is the exact plan option selected by the human.
	OptionID string
	Comments string
	// RedactSecrets selects the host-authored plan’s redacted outbound payload.
	RedactSecrets bool
	// TrackSecrets stores detected values and replaces them with capabilities.
	TrackSecrets bool
	// GrantIDs are every reusable authority installed by the selected option.
	// A composed option can install more than one and they revoke as one choice.
	GrantIDs   []string
	GrantScope ApprovalGrantScope
	GrantTitle string
}
