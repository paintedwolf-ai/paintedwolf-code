package toolexecution

import (
	"github.com/lycaon/lycaon/internal/toolapproval"

	"github.com/lycaon/lycaon/internal/toolfeedback"

	"context"

	"sync"

	"github.com/lycaon/lycaon/internal/packageexec"
	"github.com/lycaon/lycaon/internal/platform"
	"github.com/lycaon/lycaon/internal/presence"
	"github.com/lycaon/lycaon/internal/projectignore"
	"github.com/lycaon/lycaon/internal/secretcap"
	"github.com/lycaon/lycaon/internal/secretmatch"
	"github.com/lycaon/lycaon/internal/socketref"
	"github.com/lycaon/lycaon/internal/toolprofiles"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/toolschema"

	"github.com/lycaon/lycaon/internal/authzledger"
	"github.com/lycaon/lycaon/internal/destconfig"
	"github.com/lycaon/lycaon/internal/gate"
	"github.com/lycaon/lycaon/internal/guidance"
	"github.com/lycaon/lycaon/internal/hitl"
	"github.com/lycaon/lycaon/internal/hostprocess"
	"github.com/lycaon/lycaon/internal/pkgregistry"
)

// Executor owns tool invocation dispatch.
type Executor struct {
	Approvals      *Approvals
	Boundary       *Boundary
	Capabilities   *Capabilities
	Process        *ProcessAuthority
	Metadata       *Metadata
	Network        *Network
	Records        *Records
	Rejections     *Rejections
	Secrets        *Secrets
	defaultProfile string
	// programEntries are tools whose handler is a command program entry: the
	// outer call is only envelope-validated and each reached child is admitted.
	// The entry's retained interactions keep the outer boundary.
	programEntries map[string]func(map[string]any) bool
}

// SetProgramEntry marks tool as a program entry. Its call passes envelope
// schema validation only; per-child InvokeNative admission carries review,
// detection, capability and policy for every native operation and launch.
// retained reports a call of that tool that keeps the outer boundary.
func (e *Executor) SetProgramEntry(tool string, retained func(map[string]any) bool) {
	if e.programEntries == nil {
		e.programEntries = map[string]func(map[string]any) bool{}
	}
	e.programEntries[tool] = retained
}

// Metadata owns tool definitions and schema presentation.
type Metadata struct {
	pythonAvailable func() bool
	secrets         *Secrets
	policy          platform.PolicyEngine
	registry        *tools.DefaultRegistry
	toolSchemas     *toolschema.Config
	schemaSource    func(ctx context.Context, sessionID string) *toolschema.Config
	listingProfile  func(context.Context, string) context.Context
	// recordServes reports whether the host has bound a record write service.
	recordServes func(service string) bool
	// openTerminals lists a session's running terminals.
	openTerminals func(sessionID string) []string
	// externalHidden withdraws the command schema's external selector copy.
	externalHidden bool
}

// Approvals owns approval coordination and checkpoint lifetime.
type Approvals struct {
	Metadata              *Metadata
	Network               *Network
	Rejections            *Rejections
	Secrets               *Secrets
	releaseEgressResolver func(context.Context) error
	checkpointMgr         hitl.CheckpointManager
	approvalGate          hitl.ApprovalGate
	approvalExplainer     ApprovalExplainer
	approvalOutcome       ApprovalOutcomeRenderer
	aiRationale           toolapproval.AIRationaleAttacher
	authzRecorder         authzledger.Recorder
	approvalCoalesce      toolapproval.ToolApprovalCoalesce
	gateRepeat            toolapproval.GateRepeatLedger
	consequence           toolapproval.ConsequenceDeriver
	stoppedJobs           StoppedJobsResolver
	contentReview         FileChangeContentReview
}

// FileChangeContentReview reports whether prepared file changes require a
// person's review under a workflow or review rule.
type FileChangeContentReview interface {
	ReviewNeedForChanges(ctx context.Context, tool string, action hitl.ProposedAction, changes []tools.FileChange) (workflow string, required bool, err error)
}

// SetContentReview attaches the workflow and review-rule checker evaluated on
// every prepared file change.
func (a *Approvals) SetContentReview(review FileChangeContentReview) {
	if a == nil {
		return
	}
	a.contentReview = review
}

// Network owns endpoint discovery and egress fan-in.
type Network struct {
	Approvals          *Approvals
	Boundary           *Boundary
	Rejections         *Rejections
	Secrets            *Secrets
	egressPostureFor   func(projectDir string) gate.Posture
	hostResourceSource HostResourceConnectionSource
	execAlternates     func(name string) []string
	hostLedger         SessionHostLedger
	destinations       *destconfig.Registry
	registries         *pkgregistry.Catalog
}

// Capabilities owns pre-spawn network authority.
type Capabilities struct {
	Approvals           *Approvals
	Boundary            *Boundary
	Rejections          *Rejections
	Secrets             *Secrets
	socketAdapter       *socketref.Adapter
	socketRuntime       tools.SocketCapabilityRuntime
	durableSockets      tools.DurableSocketSource
	directIPRuntime     tools.DirectIPCapabilityRuntime
	directIPLifecycle   tools.DirectIPLifecycleHook
	approvalsDisabled   func(projectDir string) bool
	localListenGate     tools.LocalListenGate
	loopbackConnectGate tools.LoopbackConnectGate
	localNetworkGate    tools.LocalNetworkGate
	portInventory       hostprocess.PortInventory
}

// ProcessAuthority reviews execution privilege and host process access.
type ProcessAuthority struct {
	Approvals    *Approvals
	Boundary     *Boundary
	Capabilities *Capabilities
	Secrets      *Secrets
}

// Records owns what a tool call's record writes may do and who approves them.
type Records struct {
	Approvals *Approvals
	Boundary  *Boundary
	Secrets   *Secrets
	writes    RecordWrites
}

// Boundary owns the confinement request and path review.
type Boundary struct {
	Approvals            *Approvals
	Metadata             *Metadata
	Rejections           *Rejections
	sessionOverlay       SessionWriteRootOverlay
	sessionListenGrant   tools.SessionListenGrant
	sessionLoopbackGrant tools.SessionLoopbackGrant
	writeRootPreflight   WriteRootPreflight
	readPathPreflight    ReadPathPreflight
	packageExecution     *packageexec.Service
	packageExecutionErr  error
	sessionReadOverlay   SessionReadPathOverlay
	pathGrantsSource     PathGrantsSource
	pathRulesSource      PathRulesSource
	personalPlacesSource PersonalPlacesSource
}

// Secrets owns screening, resolution and held-value release.
type Secrets struct {
	Rejections          *Rejections
	Approvals           *Approvals
	Boundary            *Boundary
	Capabilities        *Capabilities
	Network             *Network
	presenceAvailableFn func() bool
	vaultUnlocks        *presence.Unlocks
	heldAsks            heldAskCounter
	secretMatcher       *secretmatch.Matcher
	secretIgnores       *projectignore.SecretService
	secretService       *secretcap.Service
	secretResolver      func(context.Context, map[string]any, secretcap.ResolveContext) (*secretcap.Resolution, error)
	secretReceiptOnce   sync.Once
	secretReceiptRT     *secretReceiptRuntime
	secretExposure      func(ctx context.Context, chatSessionID string) (bool, error)
	untrustedIngestion  func(ctx context.Context, chatSessionID string) (bool, error)
}

// Rejections owns structured refusal presentation.
type Rejections struct {
	blockPlane        *toolfeedback.BlockPlane
	capabilityDenials sync.Map
	rejectFmt         *guidance.StaticRejectFormatter
}

func NewExecutor(policy platform.PolicyEngine, registry *tools.DefaultRegistry, defaultProfile string) *Executor {
	if defaultProfile == "" {
		defaultProfile = toolprofiles.DefaultToolProfileID
	}
	executor := &Executor{}
	metadata := &Metadata{}
	approvals := &Approvals{}
	network := &Network{}
	capabilities := &Capabilities{}
	process := &ProcessAuthority{}
	boundary := &Boundary{}
	secrets := &Secrets{}
	rejections := &Rejections{}
	executor.defaultProfile = defaultProfile
	metadata.secrets = secrets
	metadata.policy = policy
	metadata.registry = registry
	boundary.packageExecution, boundary.packageExecutionErr = packageexec.NewService()
	executor.Metadata = metadata
	executor.Secrets = secrets
	executor.Rejections = rejections
	executor.Network = network
	executor.Boundary = boundary
	executor.Capabilities = capabilities
	executor.Process = process
	executor.Records = &Records{Approvals: approvals, Boundary: boundary, Secrets: secrets}
	process.Approvals = approvals
	process.Boundary = boundary
	process.Capabilities = capabilities
	process.Secrets = secrets
	executor.Approvals = approvals
	approvals.Network = network
	approvals.Metadata = metadata
	approvals.Secrets = secrets
	approvals.Rejections = rejections
	network.Boundary = boundary
	network.Secrets = secrets
	network.Rejections = rejections
	network.Approvals = approvals
	capabilities.Boundary = boundary
	capabilities.Secrets = secrets
	capabilities.Rejections = rejections
	capabilities.Approvals = approvals
	boundary.Metadata = metadata
	boundary.Rejections = rejections
	boundary.Approvals = approvals
	secrets.Rejections = rejections
	secrets.Network = network
	secrets.Boundary = boundary
	secrets.Capabilities = capabilities
	secrets.Approvals = approvals
	return executor
}
