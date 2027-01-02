package command

import (
	"context"

	"github.com/lycaon/lycaon/internal/confine"
	"github.com/lycaon/lycaon/internal/hitl"
	"github.com/lycaon/lycaon/internal/isolation"
	"github.com/lycaon/lycaon/internal/pathgrant"
	"github.com/lycaon/lycaon/internal/pathrule"
)

// SandboxWriteRootAsk is the structured pre-spawn input for write authority.
type SandboxWriteRootAsk struct {
	// ReviewExecutionID separates reached redirects within one model call.
	ReviewExecutionID string
	// AfterRefusal requires an explicit review for a future attempt.
	AfterRefusal    bool
	SessionID       string
	ParentSessionID string
	ProjectID       string
	ToolCallID      string
	ExecutionID     string
	ProjectDir      string
	// Folders are the project folders of the call.
	Folders []pathrule.Folder
	// ToolName is the argv-running tool.
	ToolName          string
	Command           string
	ProposedWriteRoot string
	// Subject is the pre-built pathgrant.Subject when already constructed from a
	// structured input (output redirect or boundary refusal). When nil, the broker
	// constructs it via pathgrant.CapabilityRequestSubject or BoundaryRefusalSubject.
	Subject *pathgrant.Subject
	// CreateDirectory asks to create the exact missing directory on approval.
	CreateDirectory bool
	// SessionScratchRoot is the invoking session's scratch folder, the same
	// fact its confinement and control-plane verdict carry.
	SessionScratchRoot string
	SessionOutputRoot  string
	ControlPlaneScope  confine.ControlPlaneAccessScope
}

// SandboxWriteRootResult is the gate outcome after optional HITL.
type SandboxWriteRootResult struct {
	// Raised reports whether an approval was awaited.
	Raised bool
	// Authorized reports whether the root was granted.
	Authorized bool
	// Denied reports a rejected ask, deny rule, or control-plane block.
	Denied bool
	// DenialCause classifies why authority was refused.
	DenialCause isolation.PathDenialCause
	// ApprovalResolvedBy names who ended a rejected approval no person decided.
	ApprovalResolvedBy string
	// DeniedRules are the matched deny rules when DenialCause is isolation.PathDenialApprovalRule.
	DeniedRules []hitl.ApprovalRuleMatch
	// ProposedWriteRoot is the approved root.
	ProposedWriteRoot string
	// ValidatedSubject carries the canonical path and folder/file shape resolved
	// during preflight so callers never re-stat after review.
	ValidatedSubject *pathgrant.Subject
	// Access is the exact authority an answered card approved for this call;
	// a single-use answer installs no grant, so the call carries it.
	Access *pathgrant.Path
	// UserGuidance is explicit composer direction attached to a denial.
	UserGuidance       string
	ControlPlanePermit *confine.ControlPlanePermit
}

// SandboxReadPathAsk is the structured pre-spawn input for read authority.
type SandboxReadPathAsk struct {
	NativeRead bool
	// AfterRefusal requires an explicit review for a future attempt.
	AfterRefusal    bool
	SessionID       string
	ParentSessionID string
	ProjectID       string
	ToolCallID      string
	ExecutionID     string
	ProjectDir      string
	// Folders are the project folders of the call.
	Folders []pathrule.Folder
	// ToolName is the argv-running tool.
	ToolName           string
	Command            string
	ProposedReadPath   string
	Subject            *pathgrant.Subject
	SessionScratchRoot string
	SessionOutputRoot  string
	// ReadDenyPaths are additional host-resolved exclusions for this action.
	ReadDenyPaths []string
	// PersonalPlaces are the person's own folders closed to this action.
	PersonalPlaces    []string
	ControlPlaneScope confine.ControlPlaneAccessScope
}

// SandboxReadPathResult is the gate outcome after optional HITL.
type SandboxReadPathResult struct {
	Raised      bool
	Authorized  bool
	Denied      bool
	DenialCause isolation.PathDenialCause
	// ApprovalResolvedBy names who ended a rejected approval no person decided.
	ApprovalResolvedBy string
	DeniedRules        []hitl.ApprovalRuleMatch
	ControlPlanePermit *confine.ControlPlanePermit
	// ProposedReadPath is the approved path.
	ProposedReadPath string
	// Access is the exact read authority approved for this call.
	Access *pathgrant.Path
	// UserGuidance is explicit composer direction attached to a denial.
	UserGuidance string
}

// SandboxWriteRootGate resolves explicit path authority before spawn and
// exposes the chat-scoped overlays used by command confinement. Write roots
// and read paths are separate namespaces: a grant in one never covers the other.
type SandboxWriteRootGate interface {
	PathRefusalReviewer
	Authorize(ctx context.Context, in SandboxWriteRootAsk) (SandboxWriteRootResult, error)
	SessionWriteRoots(ctx context.Context, sessionID, parentSessionID string) []string
	AuthorizeRead(ctx context.Context, in SandboxReadPathAsk) (SandboxReadPathResult, error)
	SessionReadPaths(ctx context.Context, sessionID, parentSessionID string) []string
}
