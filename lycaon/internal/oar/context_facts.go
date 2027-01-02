package oar

import (
	"sync"

	"github.com/lycaon/lycaon/internal/llm/failure"
	"github.com/lycaon/lycaon/internal/recordrelations"
	"github.com/lycaon/lycaon/internal/toolcontract"
)

type InvocationFacts struct {
	CapabilityContract              *toolcontract.ToolCapabilitySnapshot
	Tool                            string
	ToolArgs                        map[string]any
	NativeOperation                 string
	PatternParseOK                  bool
	ArgValidationErrors             []string
	ArgValidationReason             string
	ArgValidationField              string
	ToolIsState                     bool
	ToolIsDelegation                bool
	ToolIsTask                      bool
	ToolIsPython                    bool
	ToolIsProgram                   bool
	ToolPayloadChunkable            bool
	ToolChangesFiles                bool
	CommandNotArgv                  bool
	HTTPRequestWebPage              bool
	HTTPRequestLoopbackOtherSession bool
	GitChangeUnrecorded             bool
	PythonOutsideAttempts           int64
	PythonOutsideLooks              int64
	PythonOutsideReadRoute          PythonOutsideReadRoute
	compiledClasses                 toolcontract.InvocationClasses
	compiledClassesTool             string
	compiledClassesSet              bool
}

// ResolvedClasses returns the single compiled invocation class snapshot for f.Tool.
func (f *InvocationFacts) ResolvedClasses() toolcontract.InvocationClasses {
	if f == nil {
		return toolcontract.InvocationClasses{}
	}
	if !f.compiledClassesSet || f.compiledClassesTool != f.Tool {
		f.compiledClasses = recordrelations.InvocationClassesOf(f.Tool)
		f.compiledClassesTool = f.Tool
		f.compiledClassesSet = true
	}
	return f.compiledClasses
}

type SessionFacts struct {
	// UnpublishedToolTextPending holds a carrier's text with no later note this intent.
	UnpublishedToolTextPending bool
	// ParksOnHostCondition holds while a call that waits for something of the host
	// is held back over that text.
	ParksOnHostCondition bool
	// WaitReached holds when the command of that call had already begun.
	WaitReached bool
	// MidTurnEvidenceUnreadable means the host failed to read evidence, so pending
	// text was never judged and no citation of its is at fault.
	MidTurnEvidenceUnreadable bool
	// MidTurnCitationsRequired holds once this intent has citable observations.
	MidTurnCitationsRequired bool
	// MidTurnDispatchObserved holds when the handles a refused wait names include
	// a worker dispatch.
	MidTurnDispatchObserved bool
	// MidTurnRepairMoot holds when directives corrected a kept answer that the calls
	// beside them retired.
	MidTurnRepairMoot bool
	// MidTurnCitationAttempted holds when the latest unpublished text tried to cite.
	MidTurnCitationAttempted bool
	// MidTurnUncitedTold holds when this intent already told the model that uncited
	// text stays hidden, and the model has published no update since.
	MidTurnUncitedTold bool
	LastAssistant      string
	TurnTools          []string
	ProjectID          string
	SessionID          string
	SessionPosture     string
	SessionMode        string
	Surface            string
	Phase              string
	WorkerLeg          bool
	SurfaceMayFinish   bool
	IsHostCycleTurn    bool
	CloseoutSurface    bool
	PendingUserInput   bool
	StubValid          bool
	PermissionProfile  string
	Principal          string
	PrincipalRoles     []string
	RecentToolNames    []string
	ScratchAvailable   bool
}

type ProgressFacts struct {
	ProgressOpenItems            int64
	ProgressHasOpenSteps         bool
	ProgressClosureArmed         bool
	ProgressGatedTool            bool
	ProgressMissing              bool
	CloseoutHasAnswer            bool
	CloseoutOnlyRepairDirectives bool
	TaskEnvelopeEcho             bool
	VerifyRequired               bool
	VerifierPass                 bool
}

type WorkflowFacts struct {
	BatchPhase                   string
	BatchClosed                  bool
	SynthesisWrapupToolForbidden bool
	ReviewLoopActive             bool
	ReviewVerdictGateOpen        bool
	VerdictDelayCount            int64
	CloseoutGatesOpen            bool
	CloseoutGateOpenLeaves       string
	WorkflowReportPhasePending   bool
	PhaseObligationPending       bool
	PhaseObligationKinds         string
}

type WorkersFacts struct {
	AskWorkerWrites         bool
	WorkersIdle             bool
	WorkerSpawnBlocked      bool
	ActiveWorkerCount       int64
	PendingOverlayPromote   bool
	PathIsWorkerBranch      bool
	WorkerAttemptedMutation bool
	ScopeMode               string
	ProfileMutationCapable  bool
	BaseOverlayID           string
	BaseOverlayResolves     bool
	BaseOverlayChecked      bool
	BaseOverlayPending      bool
	ActiveReadCount         int64
	ActiveWriteCount        int64
	MaxWorkers              int64
	MaxReadWorkers          int64
	MaxWriteWorkers         int64
	AgentIsScout            bool
	AgentIsImplementer      bool
}

type GroundingFacts struct {
	UnobservedCitedPaths       []string
	UnobservedCitedURLs        []string
	UnobservedCitedHandles     []string
	ClaimsCompletion           bool
	HasMatchingLedgerJob       bool
	WorkerSummaryPresent       bool
	WorkerArtifactPresent      bool
	WorkerArtifactMeasured     bool
	CitationUnverifiable       bool
	ScoutSurveyEvidencePresent bool
	SurfaceClaimUngrounded     bool
	PageMeasureUngrounded      bool
	ProfileSurveysProjectTree  bool
	RepoKnownEmpty             bool
	LastAuditUngrounded        bool
	GroundingEscalated         bool
}

// GitTransportFailure is why a Git command could not reach its remote.
type GitTransportFailure struct {
	GitTransportCause             string
	GitTransportStage             string
	GitTransportDestination       string
	GitTransportPort              string
	GitTransportLoopbackRetryable bool
	GitTransportPolicyReason      string
	GitTransportErrorClass        string
	GitTransportCommand           string
	GitTransportExitCode          int64
}

// SSHFailure is why an SSH connection did not open.
type SSHFailure struct {
	SSHFailureCause      string
	SSHStage             string
	SSHDestination       string
	SSHTrustPath         string
	SSHAgentSocket       string
	SSHProbedPaths       []string
	SSHClientIsNativeGit bool
}

type ExecutionFacts struct {
	ConfineApplied           bool
	CheckUnverifiable        bool
	NetworkMode              string
	DenialSubject            string
	ConfineSignals           []string
	FailedStages             []string
	ProcessRunning           bool
	RefusedFailedCommands    []string
	RefusedFailedOperations  []string
	RefusedStoppedCommands   []string
	RefusedStoppedOperations []string
	SettledProcesses         int64
	SettledPrograms          []string
	SettledSandboxed         bool
	SettledUnsandboxed       bool
	SettledAtEnd             bool
	SettledAtStop            bool
	SettledAtTimeLimit       bool
	OutputLeftOpen           bool
	CompletedStages          []string
	GHCredentialStoreRefused bool
	GitTransportFailure
	SSHFailure
}

// SandboxAdviceApplies reports a command that has ended and in which a program
// failed after a refusal. Until then, and where every refused program went on to
// succeed, what was refused may have no effect.
func (e ExecutionFacts) SandboxAdviceApplies() bool {
	return e.ConfineApplied && !e.ProcessRunning && len(e.RefusedFailedCommands) > 0
}

// LeftOutFiles are files that built-in commands did not read because a path rule denies them or
// asks first.
type LeftOutFiles struct {
	LeftOutDenied []string
	LeftOutAsked  []string
	// LeftOutRules are the patterns of those rules. LeftOutMore reports further
	// files that are not named.
	LeftOutRules []string
	LeftOutMore  bool
}

// SocketRefusals are the sockets a command could not use and how it can reach them.
type SocketRefusals struct {
	RefusedSocketPaths []string
	// RefusedOwnSocketPaths are chat-owned sockets refused by raw path that are
	// reachable by reference without review.
	RefusedOwnSocketPaths       []string
	OwnSocketReferences         []string
	OwnSocketReferenceAvailable bool
	// RefusedSocketHostResources are available resources whose local service a refused socket is.
	RefusedSocketHostResources []string
	// ApprovedSocketPaths are the refused sockets a saved approval still covers.
	ApprovedSocketPaths []string
}

// PathReviews are the refused paths whose review was answered or remained open when the result was
// published.
type PathReviews struct {
	ApprovedWritePaths []string
	ApprovedReadPaths  []string
	DeclinedWritePaths []string
	DeclinedReadPaths  []string
	PendingWritePaths  []string
	PendingReadPaths   []string
}

type RefusalsFacts struct {
	OrdinaryWritePaths          []string
	OrdinaryWriteGrants         []string
	RefusedWritePaths           []string
	RefusedWriteGrants          []string
	RefusedReadPaths            []string
	OptionalReadPaths           []string
	RefusedReadGrants           []string
	RefusedCredentialStorePaths []string
	RefusedTerminalReadPaths    []string
	RefusedTerminalWritePaths   []string
	// RefusedRecoveryPaths are writes to what the host keeps to restore a project.
	RefusedRecoveryPaths []string
	// RefusedRulePaths are paths a path rule denies, and RefusedPathRules the
	// patterns of those rules.
	RefusedRulePaths []string
	RefusedPathRules []string
	// RefusedProjectRule is the code of the project's own rule that forbade
	// changing some of those paths. Its message and its file follow.
	RefusedProjectRule        string
	RefusedProjectRuleMessage string
	RefusedProjectRuleFile    string
	// RefusedProjectFolders are names project configuration is read through
	// that nothing prepared elsewhere may take.
	RefusedProjectFolders []string
	// MadeProjectFolders are folders at such names the host then created, empty.
	MadeProjectFolders []string
	// UnfinishedClones are folders whose first checkout such a refusal ended.
	UnfinishedClones              []string
	RefusedConnectPorts           []string
	RefusedListenPorts            []string
	RefusedListenAnyPort          bool
	RefusedSignals                []string
	UnsandboxedRefusals           []string
	RefusedNestedSandboxProcesses []string
	LeftOutFiles
	SocketRefusals
	PathReviews
}

// capabilityFamilyCount counts the capability families the sandbox
// refused on this call: read grants, write grants, the credential store,
// unsandboxed execution, ports, signals, and sockets. Each family has its own
// capability request.
func (r RefusalsFacts) capabilityFamilyCount() int64 {
	var n int64
	for _, refused := range []bool{
		len(r.RefusedReadGrants) > 0,
		len(r.OrdinaryWriteGrants) > 0,
		len(r.RefusedCredentialStorePaths) > 0,
		len(r.UnsandboxedRefusals) > 0 || len(r.RefusedNestedSandboxProcesses) > 0,
		len(r.RefusedListenPorts) > 0 || r.RefusedListenAnyPort || len(r.RefusedConnectPorts) > 0,
		len(r.RefusedSignals) > 0,
		len(r.RefusedSocketPaths) > 0 || r.OwnSocketReferenceAvailable,
	} {
		if refused {
			n++
		}
	}
	return n
}

type SourceFacts struct {
	WorktreeStalePaths        []string
	WorktreeLeftoverPaths     []string
	WorktreeConflictPaths     []string
	EditorConfigMismatch      bool
	GitNoRepositoryOnWriteLeg bool
	SyntaxChecked             bool
	EditUnmatched             bool
	UnreadChangeReplaced      bool
	ReproducedSourceLines     int64
	ReproducedSourceFileLines int64
	ReproducedSourcePath      string
	ReproducedSourceStartLine int64
	ReproducedSourceEndLine   int64
}

type AccessFacts struct {
	WriteRoots                []string
	PathOutsideScope          bool
	PathOutsideScopeByTool    map[string]bool
	ActionHostResourceDenials []string
}

type ContentFacts struct {
	ContentLength            int64
	ContentRoles             []string
	ContentOrigins           []string
	ContentAuthorities       []string
	ContentTrustTiers        []string
	ContentSources           []string
	ContentSegmentCount      int64
	ContentContainsUntrusted bool
	Content                  string
	ContentSet               bool
	PromptInjectionScore     float64
	JailbreakScore           float64
	PIIEntities              []any
	SecretMatches            []any
	ToolCallDiagnostic       failure.ToolCallJSONDiagnostic
}

type RejectionFacts struct {
	IsDirectory       bool
	NotFound          bool
	PathDenied        bool
	BulkDenied        bool
	BinaryDenied      bool
	ModeDenied        bool
	PathEscape        bool
	NotRunning        bool
	Unsupported       bool
	ResourceLimit     bool
	Conflict          bool
	PathRequired      bool
	IDRequired        bool
	PolicyDenied      bool
	UnknownTarget     bool
	Missing           bool
	Forbidden         bool
	SelectorEmpty     bool
	SelectorAmbiguous bool
	RejectObservation string
}

// Reject observations the host compares outside the rejection catalog.
const (
	RejectObservationCloseoutNoNewEvidence = "closeout_no_new_evidence"
)

type MCPFacts struct {
	MCPServerID         string
	MCPToolName         string
	MCPQualifiedTool    string
	MCPServerConfigured bool
	MCPServerEnabled    bool
	MCPCallOK           bool
	MCPErrorCode        string
	MCPSchemaMatched    bool
	MCPFields           map[string]any
	MCPResultText       string
	MCPCatalog          MCPCatalogView
}

type CountersFacts struct {
	FireCount    int64
	BreakerCount int64
	// SameCodeRejectRun and SameCallRun are computed by the engine from the
	// session's earlier occurrences ([OAR-FIRE-8], [OAR-FIRE-9]).
	SameCodeRejectRun int64
	SameCallRun       int64
	// CredentialDecisions counts earlier credential.assignment occurrences in
	// the session that delivered a decision for the same fingerprint.
	CredentialDecisions int64
	// RepeatedRejectCode is the rejection code the loop guard observed
	// repeating, or empty.
	RepeatedRejectCode  string
	RepeatCount         int64
	FruitlessSearchRun  int64
	CodeRejectResponses int64
	DeferredUnactivated int64
}

// CredentialFacts holds typed credential-candidate observations captured at
// credential.assignment occurrences.
type CredentialFacts struct {
	Assignment              string
	Listed                  bool
	CredentialLength        int64
	CredentialDistinctWords int64
	CredentialLongestRun    int64
	CredentialRunClasses    int64
	CredentialFingerprint   string
	CredentialHarvested     bool
	CredentialIgnored       bool
}

type lazyObservation struct {
	sourceSymbol string
	value        any
}

// registeredProvider is a lazy fact provider and what running it may change.
type registeredProvider struct {
	run FactProvider
	// observes reports that run only publishes lazy observations.
	observes bool
}

type providerState struct {
	mu              sync.Mutex
	providers       map[string]registeredProvider
	computed        map[string]bool
	providerRunning map[string]chan struct{}
	providerCalls   uint64
	providerErrors  map[string]error
	observations    map[string]lazyObservation
	// observed lists observation names in the order they were published.
	observed []string
	// version counts provider runs that may have changed any fact. Publishing
	// an observation changes only its own and is listed in observed instead.
	version           uint64
	mcpSchemaComputed bool
	mcpSchemaError    error
}
