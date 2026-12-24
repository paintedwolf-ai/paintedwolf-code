// Package hitl evaluates approval policy and manages human checkpoints.
package hitl

import (
	"github.com/lycaon/lycaon/internal/pathgrant"
	"github.com/lycaon/lycaon/internal/projectroot"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/lycaon/lycaon/internal/confine"
	"github.com/lycaon/lycaon/internal/gate"
	"github.com/lycaon/lycaon/internal/packageexec"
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
	Detections     []DetectionMatch
	MatchedRules   []ApprovalRuleMatch
	AgentPolicy    []AgentPolicyTarget
	// Files are the files the card named and what it said happens to them.
	Files []NativePathTarget
}

// ReviewedFiles returns the files an action names, each once and at its physical
// path. ResolvedFiles lists those paths in the same order, policy writes last.
func ReviewedFiles(action ProposedAction) []NativePathTarget {
	var files []NativePathTarget
	resolved := action.Invocation.ResolvedFiles
	for i, target := range action.FileTargets() {
		if i < len(resolved) && resolved[i] != "" {
			target.Path = resolved[i]
		} else if canonical := pathgrant.Canonical(target.Path); canonical != "" {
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
// review already covers the evaluated decision, every detection, and the rule matches.
func CurrentActionReviewCovers(
	action ProposedAction,
	decision *gate.Decision,
	detections []DetectionMatch,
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
		if !comparedInFull(segment) && !slices.Contains(review.ReasonSegments, segment) {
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
	if len(detections) == 0 && slices.Contains(gates, api.GateAuthorityMisuse) {
		return false
	}
	for _, detection := range detections {
		if !slices.ContainsFunc(review.Detections, func(reviewed DetectionMatch) bool {
			return detectionIdentityEqual(reviewed, detection)
		}) {
			return false
		}
	}
	for _, match := range matchedRules {
		if !slices.Contains(review.MatchedRules, match) {
			return false
		}
	}
	for _, file := range ReviewedFiles(action) {
		if !slices.ContainsFunc(review.Files, file.within) {
			return false
		}
	}
	return true
}

// comparedInFull reports a reason that names only the first of its subjects. Its
// facts and its detections or files are each compared with the review.
func comparedInFull(segment string) bool {
	reason, ok := gate.ParseReasonSegment(segment)
	return ok && (reason.Gate == api.GateAuthorityMisuse || gate.IsFilesystem(reason.Gate))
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

// NativePathTarget is one file operand and what the action does to it.
type NativePathTarget struct {
	Path string
	// Write marks a file the action writes, replaces, removes or changes the
	// mode of.
	Write bool
	// IndexOnly marks a write that reaches the file's Git index entry and
	// leaves the file itself alone.
	IndexOnly bool
}

// within reports whether what a review said happens to a file includes t. A
// change to the file includes one to its Git index entry alone.
func (t NativePathTarget) within(reviewed NativePathTarget) bool {
	return t.Path == reviewed.Path && t.Write == reviewed.Write && (t.IndexOnly || !reviewed.IndexOnly)
}

// FileTargets pairs every file the action names with whether it writes it. The
// bound operands and the prepared changes decide; for a tool that has neither,
// its contract says whether it writes the paths its arguments name.
func (a ProposedAction) FileTargets() []NativePathTarget {
	if a.Invocation.NativePathTargets != nil {
		return a.Invocation.NativePathTargets
	}
	write := len(a.Mutations.FileChanges) > 0 || toolcontract.WritesDeclaredPaths(a.Invocation.Tool)
	targets := make([]NativePathTarget, 0, len(a.Invocation.Files))
	for _, path := range a.Invocation.Files {
		targets = append(targets, NativePathTarget{Path: path, Write: write})
	}
	return targets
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
	// ContentReviews are the changes a person has to review and has not.
	ContentReviews []gate.ContentReview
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
