// Package platform defines cross-cutting host contracts.
package platform

import (
	"context"
	"strings"

	"github.com/lycaon/lycaon/internal/confine"
	"github.com/lycaon/lycaon/internal/hitl"
	"github.com/lycaon/lycaon/internal/packageexec"
	"github.com/lycaon/lycaon/internal/pathgrant"
	"github.com/lycaon/lycaon/internal/pathrule"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/recordrelations"
	"github.com/lycaon/lycaon/internal/sandbox"
	"github.com/lycaon/lycaon/internal/toolcontract"
)

// PolicyContext is input for unified pre-tool policy evaluation.
type PolicyContext struct {
	// Row is the operation of a row change in the host's records, whose lasting
	// name is ToolName. A tool call has none.
	Row             *hitl.RowOperation
	NativeInputs    *hitl.NativeActionInputs
	NativeOperation *toolcontract.BoundOperation
	BoundStages     []toolcontract.ExecutionStage
	hitl.ActionEntry
	ProfileID     string
	ToolAccess    sandbox.ToolAccess
	ToolName      string
	ToolArgs      map[string]any
	PathArguments []string
	// EntryFiles and ResolvedFiles are the absolute places of the call's files
	// before and after links are followed.
	EntryFiles         []string
	ResolvedFiles      []string
	NativePathTargets  []hitl.NativePathTarget
	ApprovedFileAccess []pathgrant.Path
	// Dynamic tool identities come from the host registry.
	ApprovalCategory string
	ApprovalSubject  string
	// HostResources are exact ids resolved from the structured capability request.
	HostResources        []string
	HostResourceFamilies []string
	// Durable leases bind to ProjectID, not ProjectDir.
	ProjectID  string
	ProjectDir string
	// Folders are the project folders of the call.
	Folders   []pathrule.Folder
	SessionID string
	ActionID  string
	// ParentSessionID scopes worker grants to the coordinator session.
	ParentSessionID string
	RootSessionID   string
	// ConfineRequest is the executor's per-action confinement.
	ConfineRequest confine.Request
	// SocketGrants are host-resolved AF_UNIX grants for policy/approval (optional).
	SocketGrants []confine.SocketGrant
	SocketScopes map[string]confine.SocketScope
	// AuthorizedSocketDigests are per-grant digests already authorized for this invocation.
	AuthorizedSocketDigests []string
	// AuthorizedExecutionCapabilities are execution capabilities covered by a current-call permit.
	AuthorizedExecutionCapabilities []string
	// CurrentActionReview carries the exact reasons approved by a human checkpoint for this invocation.
	CurrentActionReview *hitl.CurrentActionReview
	// DirectIP holds direct-IP authorization and request state for this invocation.
	DirectIP PolicyDirectIP
	// BoundaryApprovalSatisfied is true when the current action's typed capability
	// checkpoint already resolved the approval result produced for this boundary.
	BoundaryApprovalSatisfied bool
	// PolicyWritesReviewed includes instruction-file authority in that resolved review.
	PolicyWritesReviewed bool
	// PackageExecution is the resolved package action.
	PackageExecution *packageexec.Execution
}

// PolicyDirectIP groups direct-IP policy state for a single invocation.
type PolicyDirectIP struct {
	// Authorized is true when a current-call direct-IP permit covers this invocation.
	Authorized bool
	// Requested is true when the would-be confinement selects NetworkDirectIP.
	Requested            bool
	Visibility           string
	DeclaredDestinations []string
}

// ChatSessionID returns the chat's root session, the identity chat-lifetime
// authority is keyed on, falling back to ParentSessionID, then SessionID.
func (p PolicyContext) ChatSessionID() string {
	if root := strings.TrimSpace(p.RootSessionID); root != "" {
		return root
	}
	if parent := strings.TrimSpace(p.ParentSessionID); parent != "" {
		return parent
	}
	return strings.TrimSpace(p.SessionID)
}

// PolicyDecision is the outcome of policy evaluation before tool invoke.
type PolicyDecision struct {
	Allowed bool
	Blocked bool
	// The executor renders structured refusals into the tool envelope.
	RejectCode policycode.Code
	RejectData map[string]any
	// BlockReason is the operator-facing cause recorded in the authz ledger.
	BlockReason        string
	Hints              []string
	RequiresApproval   bool
	ApprovalActionType string
	// The checkpoint reuses this gate result.
	Approval *hitl.ApprovalResult
	// Deferred tools load their schemas through request_tools.
	Deferred bool
}

// PolicyEngine evaluates tool invocations against rules, guidance, and profiles.
// A successful invocation evaluation must return a non-nil decision with a
// single disposition (Allowed, Blocked, or RequiresApproval).
type PolicyEngine interface {
	Evaluate(ctx context.Context, eval PolicyContext) (*PolicyDecision, error)
}

// ToolFilter limits listed tools for a profile.
type ToolFilter struct {
	// SurfaceID pins the coordinator declaration for typed native operations.
	SurfaceID string
	// WorkflowPhase is the active workflow phase name, empty when no workflow runs.
	WorkflowPhase string
	// LaterPhaseSurfaces are the coordinator surfaces of non-terminal phases
	// reachable after WorkflowPhase in the running workflow.
	LaterPhaseSurfaces []string
	ProfileID          string
	ToolAccess         sandbox.ToolAccess
	Namespace          string
	ProjectRootCount   int
	PythonSession      toolcontract.PythonSession
	Rootless           bool
	// ProjectID and ProjectDir select the approval rules a turn runs under.
	ProjectID, ProjectDir string
	// RecordsDatabase is the quoted command word by which the turn addresses the
	// session records, or empty when it cannot.
	RecordsDatabase string
	// RootDatabases are the quoted command words by which the turn addresses the
	// database of each folder, by root id.
	RootDatabases map[string]string
	// RecordTopology is the turn's session position, which decides the record
	// relations it can have rows of.
	RecordTopology recordrelations.Topology
	// RecordWriteMode is the session mode for the turn's record writes, or empty
	// for a turn that states none.
	RecordWriteMode recordrelations.WriteMode
}
