// Package tools defines tool registration and execution.
package tools

import (
	"github.com/lycaon/lycaon/internal/howl/shell"
	"github.com/lycaon/lycaon/internal/howl/workspace"

	"sync"
	"sync/atomic"

	"github.com/lycaon/lycaon/internal/prompts"
	"github.com/lycaon/lycaon/internal/syntaxhealth"
	"github.com/lycaon/lycaon/internal/toolreach"

	"context"
	"net/netip"
	"slices"
	"strings"

	"github.com/lycaon/lycaon/internal/sourcebranch"
	"github.com/lycaon/lycaon/internal/toolprofiles"

	"github.com/lycaon/lycaon/internal/agentpresence"
	"github.com/lycaon/lycaon/internal/authzledger"
	"github.com/lycaon/lycaon/internal/confine"
	"github.com/lycaon/lycaon/internal/evidence"
	"github.com/lycaon/lycaon/internal/guidance"
	"github.com/lycaon/lycaon/internal/hitl"
	"github.com/lycaon/lycaon/internal/osprocess"
	"github.com/lycaon/lycaon/internal/packageexec"
	"github.com/lycaon/lycaon/internal/pathgrant"
	"github.com/lycaon/lycaon/internal/pathrule"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/recordrelations"
	"github.com/lycaon/lycaon/internal/sandbox"
	"github.com/lycaon/lycaon/internal/secretcap"
	"github.com/lycaon/lycaon/internal/secretmatch"
	"github.com/lycaon/lycaon/internal/sourceeffect"
	"github.com/lycaon/lycaon/internal/sourceledger"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/internal/toolrejection"
	"github.com/lycaon/lycaon/internal/toolsurface"
	"github.com/lycaon/lycaon/pkg/api"
)

// VisualCapture is optional visual artifact bytes for store-backed projection.
type VisualCapture struct {
	Mime     string
	Bytes    []byte
	Source   api.VisualArtifactSource
	Caption  string
	Perceive bool
	// Projected confirms capture projection completed.
	Projected bool
	// Width and Height declare a frame archive's viewport; a raster is measured from its bytes.
	Width, Height int
	// ArtifactID names a stored artifact whose exact bytes this result shows
	// again. The result references it and stores nothing new.
	ArtifactID string
}

// WatchEpochSnapshot identifies a root's monotonic watch epoch when a check starts.
type WatchEpochSnapshot struct {
	BootID string
	Value  uint64
}

// VerificationStartSnapshot captures a worker tracker's scope generations at check start.
type VerificationStartSnapshot struct {
	ScopeSourceGeneration uint64
	RootSourceGenerations map[string]uint64
	RootWatchEpochs       map[string]WatchEpochSnapshot
}

// SourceRunCapture is a settled source run.
type SourceRunCapture struct {
	ProgramID         string
	CheckID           string
	IsCheck           bool
	Command           string
	ExitCode          int
	Verdict           string
	SourceRevision    string
	SourceRootDigest  string
	Cwd               string
	UserIntentID      string
	WorkflowRunID     string
	VerificationStart VerificationStartSnapshot
}

// Retrieval identifies the source and visible protocol fields of an external result.
type Retrieval struct {
	Source string
	MCP    *evidence.MCPContent
}

// ToolInvocationOut collects host-side invocation outputs.
type ToolInvocationOut struct {
	// DisplaySubject names the resolved target before durable secret screening.
	DisplaySubject string
	// mu guards a value that several goroutines write, such as a program's.
	mu              sync.Mutex
	sourceLocations map[string]struct{}
	SourceContext   *api.SourceContext
	// ShownFires lists the subscription fires the result shows. They cross to
	// the call with the program's own result.
	ShownFires []ShownFire
	// ChangedFiles tracks observed completed file effect paths in effect order,
	// capped in memory at MaxChangedFiles with overflow spilled to an anonymous spool.
	ChangedFiles ChangedFilesState
	filesChanged bool
	// changedDatabases and recordsWritten name the databases the call changed and
	// the relations it wrote records in.
	changedDatabases []string
	recordsWritten   []string
	// operations are the row operations the call carried out.
	operations []string
	// workerStarts are the workers that those rows gave a round.
	workerStarts []api.WorkerDispatch
	// notes are what those rows told the coordinator.
	notes []api.CoordinatorNote
	// TurnEffect is what an applied record did to the turn of the call.
	TurnEffect *TurnEffect
	// OwnerInvoked is set at the handler boundary.
	OwnerInvoked bool
	// OwnerRef identifies a concrete resource of the selected subsystem.
	OwnerRef string
	// Facts carries the structured outcome.
	Facts guidance.ToolResultFacts
	// Completion is a producer-stated lifecycle completion outcome.
	WorkerReport     *api.WorkerReportAcceptance
	Completion       *api.ToolCompletion
	OverlayPromotion *api.OverlayPromotion
	// FileEdits holds the call's text changes, one per file.
	FileEdits    []api.FileEditSnapshot
	OmittedEdits OmittedFileEdits
	// written follows the call's text files for the syntax check.
	written syntaxhealth.Written
	// writtenSecrets are the values that those texts were written with.
	writtenSecrets []*secretcap.Resolution
	Visual         *VisualCapture
	// ExternalAccess is Den UI metadata for exceptional external-access on this result.
	ExternalAccess *api.ExternalAccess
	// Skill is Den UI metadata for the skill a skills_read activation resolved to.
	Skill *api.SkillActivation
	// Process identifies a live process returned by the tool.
	Process *api.ToolProcessHandle
	// CommandProgram is the settled command program receipt for a portable command call.
	CommandProgram *api.CommandProgramReceipt
	// PythonReceiptID is the durable Python receipt ID stored at settlement; empty if not stored.
	PythonReceiptID          string
	ProgramRefusal           *ProgramRefusalVisibility
	programProgressPublished atomic.Bool
	planItemCompleted        atomic.Bool
	// storeEdits is set once the call of a program has returned.
	storeEdits atomic.Pointer[func(context.Context)]
	// Command is what the evaluated program did beside its receipt.
	Command CommandOutcome
	// SourceDeliveries lists the source deliveries confirmed during the call.
	SourceDeliveries []SourceDeliveryTag
	// RecordDeliveries is what the call showed of the host's records.
	RecordDeliveries RecordDeliveries
	// ShownEnds names the finished work whose end the result shows.
	ShownEnds []api.ShownEnd
	// Listener is Den UI and wire metadata for loopback listener attribution on http_request.
	Listener *api.LoopbackListenerFact
	// CardFacts are facts the handler states for its action card; the model never sees them.
	CardFacts []api.ActionFact
	// SourceRun is nil until a command or verify run exits.
	SourceRun *SourceRunCapture
	Retrieval Retrieval
	// SourceReads is the project text the handler returned, before session output limits.
	SourceReads []agentpresence.Read
	// pendingLanding is true once this call has queued a landings row that will
	// run after the command ends. readsAfterPendingLanding records relative
	// project paths read by later stages of the same command.
	pendingLanding           bool
	readsAfterPendingLanding []string
}

// WorkerWriteCoordinator coordinates isolated worker writes.
type WorkerWriteCoordinator interface {
	// CheckWorkerScope refuses a change of path when the round only reads.
	CheckWorkerScope(ctx context.Context, tctx ToolContext, path string) error
	// BeforeWorkerWrite reserves the targets of an approved change. EndWorkerCall
	// releases each one that no AfterWorkerWrite or UnconfirmedWorkerWrite named.
	BeforeWorkerWrite(ctx context.Context, tctx ToolContext, targets ...WorkerWriteTarget) error
	// UnconfirmedWorkerWrite keeps the reservation of a change that may have landed.
	UnconfirmedWorkerWrite(jobID, rootID, relPath string)
	// EndWorkerCall releases what the call reserved and did not change.
	EndWorkerCall(ctx context.Context, tctx ToolContext)
	AfterWorkerWrite(ctx context.Context, tctx ToolContext, facts WorkerFileObservationFacts)
	BeginWorkerEffect(jobID string) func(untracked bool)
	ReleaseReservations(ctx context.Context, parentSessionID, jobID string) error
	// EnsureBranch prepares a write worker's private branch.
	EnsureBranch(ctx context.Context, tctx ToolContext) (ToolContext, error)
}

// WorkerWriteTarget is the file a worker is about to change. RootID is empty for
// one that workers do not share: a file outside the attached folders, or a new
// folder, which several workers can make.
type WorkerWriteTarget struct {
	RootID, Path string
}

// WorkerFileObservationFacts carries structured file identity, layer, and digest
// facts captured directly at the read or write operation boundary.
type WorkerFileObservationFacts struct {
	RootID, RelPath, AbsPath, SHA256, Layer string
	Size, ModTimeNS                         int64
	Ino, Dev                                uint64
	Complete                                bool
}

// WorkerObservationCoordinator receives read facts from isolated workers.
type WorkerObservationCoordinator interface {
	ObserveWorkerRead(ctx context.Context, tctx ToolContext, facts WorkerFileObservationFacts)
}

// WorkerVerificationStartSnapshotter captures scope generations when a verification check starts.
type WorkerVerificationStartSnapshotter interface {
	SnapshotVerificationStart(ctx context.Context, tctx ToolContext) VerificationStartSnapshot
}

// PrimaryMutation identifies one primary-tree path for rewind checkpoints.
type PrimaryMutation struct {
	RootID  string
	RelPath string
}

// PrimaryMutationRecorder records primary-tree paths for rewind checkpoints.
type PrimaryMutationRecorder interface {
	RecordPrimaryMutation(ctx context.Context, sessionID, rootID, relPath string)
}

// LoopbackEndpointObserver attributes a loopback destination to its active listener(s).
type LoopbackEndpointObserver interface {
	ObserveLoopbackEndpoint(ctx context.Context, sessionID, workspaceDir string, peer netip.AddrPort) *api.LoopbackListenerFact
}

// ToolContext is per-invocation context for a tool handler.
type ToolContext struct {
	// Invocation is fixed before the handler runs.
	Invocation Invocation
	Identity   InvocationIdentity
	Source     InvocationSource
	Turn       InvocationTurn
	Files      InvocationFiles
	Host       InvocationHost
	Socket     InvocationSocket
	Direct     InvocationDirect
	Execution  InvocationExecution
	Local      InvocationLocal
	Effects    InvocationEffects
}

// InvocationIdentity carries call attribution.
type InvocationIdentity struct {
	ProjectID  string
	SessionID  string
	MessageID  string
	ToolCallID string
	Agent      string
	// UserTurn attributes writes to a user-turn ordinal.
	UserTurn    int
	WorkerJobID string
	// WorkerRecordID names the worker across its rounds; WorkerJobID names one round.
	WorkerRecordID   string
	WorkerLegID      string
	ParentSessionID  string
	RootSessionID    string
	HandoffSessionID string
	HandoffAgentID   string
}

// SourceDeliveryTag is a delivery's handle and the coverage its tag states.
type SourceDeliveryTag struct {
	Handle, Coverage string
}

// RecordDeliveries is what a call showed of the host's records: what its reads
// earned as evidence, and the finished work it reported.
type RecordDeliveries struct {
	// Uncredited lists evidence relations read without earning credit.
	Uncredited []UncreditedRecordRead
	// Emitted lists the record pins sqlite3 emitted, before later pipeline
	// stages, screening or redirection.
	Emitted []EmittedRecordPin
	// Ends lists the finished work whose end sqlite3 wrote, before later
	// pipeline stages or redirection.
	Ends []EmittedEnd
}

// EmittedEnd is one end that a sqlite3 stage wrote, with where its stdout went.
type EmittedEnd struct {
	End  api.ShownEnd
	Sink RecordSink
	Pipe any
}

// UncreditedRecordRead records an evidence relation read that did not earn
// delivery credit and its typed citation_uncredited_reason value.
type UncreditedRecordRead struct {
	Relation     string
	EvidenceKind string
	Reason       string
	RecordID     string
	// Database is the quoted command word of the database that served it.
	Database string
	RootID   string
}

// RecordSink classifies the immediate stdout destination of a sqlite3 stage.
type RecordSink string

const (
	RecordSinkUnknown    RecordSink = ""
	RecordSinkStdout     RecordSink = "stdout"
	RecordSinkRedirected RecordSink = "redirected"
	RecordSinkPiped      RecordSink = "piped"
)

type recordSinkContextKey struct{}

type recordSinkContextValue struct {
	sink RecordSink
	pipe any
}

// WithRecordSink attaches a stage's stdout sink classification and pipe token to ctx.
func WithRecordSink(ctx context.Context, sink RecordSink, pipe any) context.Context {
	if ctx == nil || (sink == RecordSinkUnknown && pipe == nil) {
		return ctx
	}
	return context.WithValue(ctx, recordSinkContextKey{}, recordSinkContextValue{sink: sink, pipe: pipe})
}

// RecordSinkFromContext returns the stage's stdout sink classification and pipe token, if any.
func RecordSinkFromContext(ctx context.Context) (RecordSink, any) {
	if ctx == nil {
		return RecordSinkUnknown, nil
	}
	val, _ := ctx.Value(recordSinkContextKey{}).(recordSinkContextValue)
	return val.sink, val.pipe
}

// EmittedRecordPin records a record:<relation>/<identity> pin emitted by
// sqlite3 before downstream pipeline stages, screening, or redirection.
type EmittedRecordPin struct {
	SourceID     string
	Relation     string
	EvidenceKind string
	RecordID     string
	// Database is the quoted command word of the database that served it.
	Database string
	RootID   string
	Sink     RecordSink
	Pipe     any
}

// InvocationSource carries the source workspace and mutation services.
type InvocationSource struct {
	// AskMode is the root authority captured for the model round.
	AskMode             bool
	ProjectSourceBranch sourcebranch.ID
	ProjectRootBranches map[string]sourcebranch.ID
	// EditorReadBases freezes reads known before this response; accepted writes advance it.
	EditorReadBases *AgentReadBases
	Roots           []projectroot.RootRef
	// OutsideRoot is the project's namespace for files beyond every root.
	OutsideRoot projectroot.RootRef
	// RootHistory is the project's attachment generation when Roots was
	// captured; it answers stale spellings and later removals from facts.
	RootHistory         projectroot.HistoryView
	ActiveRootID        string
	SourceWorkspaceKind api.SourceWorkspaceKind
	WorkerBranchRoot    string
	// WorkerBranchName is what the worker's folder is called over all its rounds. WorkerBranchRoot can
	// narrow to one repository of it.
	WorkerBranchName string
	WorkerBranchID   string
	// ReadOnly forbids this invocation to change project files: path
	// resolution refuses writes and its processes may write only the session
	// scratch. A reviewer reads its sealed subject's view this way.
	ReadOnly bool
	// RecordViewProcess durably names a process started in the worker's view, so recovery can settle it.
	RecordViewProcess func(osprocess.Incarnation) error
	// WorkerViewBoundary reads what a process of this worker must not reach, as of its launch.
	WorkerViewBoundary func() confine.ViewBoundary
	// WorkerBaselinePath is the manifest sealed when the branch was prepared.
	WorkerBaselinePath string
	// WorkerSourceRoots are primary roots captured into the private branch.
	WorkerSourceRoots []string
	// BranchWorkspace validates the branch.
	BranchWorkspace BranchWorkspace
	WorkerCoord     WorkerWriteCoordinator
	// MutationRecorder accrues writes for the next rewind checkpoint.
	MutationRecorder PrimaryMutationRecorder
	// SourceLedger records project mutations in this app instance.
	SourceLedger    sourceledger.Recorder
	OutsideReads    sourceledger.ChatFileRecorder
	History         SourceHistory
	Commands        sourceledger.CommandWindowOpener
	GitMutations    SourceGitMutations
	Observations    *sourceledger.Inventory
	SourceMutations sourceeffect.Journal
	CheckoutUsage   CheckoutUsageRecorder
	// EditorDocuments serves and lands text for files the person has open; nil without an editor host.
	EditorDocuments EditorDocuments
	// RepoFileCount is the active root's observed file count.
	RepoFileCount int
	// RepoFileCountKnown distinguishes zero from unknown.
	RepoFileCountKnown bool
	// RepoTopLevel is the observed top-level layout.
	RepoTopLevel []string
}

// TurnWorkerRoster freezes the scoped worker round ordinals observed when a
// model turn was compiled, distinguishing an unreadable roster, an absent
// worker, a known roundless worker (ordinal 0), and a known round.
type TurnWorkerRoster struct {
	// Known is true when the host successfully read the scoped worker roster.
	Known bool
	// Unreadable is true when reading the scoped worker roster failed.
	Unreadable bool
	// Rounds maps each non-closed observed worker name to its latest round
	// ordinal (0 when the worker had no rounds yet).
	Rounds map[string]int64
}

// InvocationTurn carries the compiled model turn.
type InvocationTurn struct {
	ToolAccess    sandbox.ToolAccess
	TurnSurfaceID string
	UserIntentID  string
	WorkflowRunID string
	// WorkflowPhase is the active workflow phase name, empty when no workflow runs.
	WorkflowPhase string
	// LaterPhaseSurfaces are the coordinator surfaces of non-terminal phases
	// reachable after WorkflowPhase in the running workflow.
	LaterPhaseSurfaces []string
	// TurnOfferedToolNames binds execution to the schemas on this model request.
	// Nil leaves non-model callers unconstrained; empty permits no tools.
	TurnOfferedToolNames []string
	// TurnOfferedToolSchemas freezes argument shapes from the model request.
	TurnOfferedToolSchemas  map[string]map[string]any
	TurnOfferedToolBindings map[string]string
	// TurnToolPlan freezes availability for this model turn.
	// Zero indicates a caller without a compiled model surface.
	TurnToolPlan toolsurface.Plan
	// CitationRepair marks a turn that only corrects the citations of a kept answer.
	CitationRepair bool
	// TurnWorkerRoster freezes the scoped worker observation captured when the
	// model turn was compiled, for invocation-time round revalidation.
	TurnWorkerRoster TurnWorkerRoster
	// Closing marks the call of a worker's last request: it may read and deliver.
	Closing bool
	// TurnPrograms freezes which native programs and modes this model turn admits.
	TurnPrograms *toolreach.ProgramTable
	// Reader projects the model request that carried the call; it is invalid
	// for non-model callers and when the request's host facts were unavailable.
	Reader prompts.Reader
	// TurnWritePinRootID and Globs constrain writes to one root.
	TurnWritePinRootID string
	TurnWritePinGlobs  []string
	// WorkersInFlight, ResultsPending, and DirectWorkReturns snapshot live
	// orchestration state for coordinator write-denial facts.
	WorkersInFlight   int
	ResultsPending    int
	DirectWorkReturns bool
	// SpendWindDown marks the last round before the spend limit, in which no
	// worker gets work.
	SpendWindDown bool
}

// ExplicitWriteTarget records a validated write destination declared for one
// invocation so outside observation can track explicit targets without
// broadening authority or leaking across invocations.
type ExplicitWriteTarget struct {
	Path      string
	ExactFile bool
}

// InvocationFiles carries reviewed file authority.
type InvocationFiles struct {
	// ResolveProtectedAttachment checks a specifically named file against the current attachments.
	ResolveProtectedAttachment func(context.Context, string) (string, error) `json:"-"`
	// ApprovedFileAccess is exact path authority for this invocation only.
	ApprovedFileAccess []pathgrant.Path
	// ProgramReads is shared by the commands of one program.
	ProgramReads *ProgramReads `json:"-"`
	// PreparedFileAccess permits staging; FileChangeReview authorizes the mutation.
	PreparedFileAccess []pathgrant.Path
	// OutputApproval is the answer a redirect's destination got before its
	// command started.
	OutputApproval *OutputApproval
	// GrantedWriteRoots holds this invocation’s reviewed write roots.
	GrantedWriteRoots []string
	// StandingWriteRoots holds write roots inherited from prior-call standing
	// grants or reviewed parents; they remain in GrantedWriteRoots for sandbox
	// authority but never select a folder for observation without an explicit
	// current-action target.
	StandingWriteRoots []string
	// ExplicitWriteTargets holds invocation-scoped validated write destinations.
	ExplicitWriteTargets []ExplicitWriteTarget
	// PathGrants holds active session and project path grants from the gate.
	PathGrants []pathgrant.Path
	// AnsweredPaths are the path grants among PathGrants that a person gave.
	AnsweredPaths []pathgrant.Path
	// PathGrantsSource queries live path grants for this invocation's session and project.
	PathGrantsSource func(session, project string) []pathgrant.Path `json:"-"`
	// PersonalPlaces are the person's own folders closed to programs of this call.
	PersonalPlaces confine.PersonalPlaces
	// ChangeRule is the project rule that forbids this call to change the
	// project's files, or nil.
	ChangeRule *ProjectChangeRule
	// PathRules are the path rules that hold for a program of this call.
	PathRules []pathrule.Rule
	// ClosedPlaces are those rules for the files that the host itself opens,
	// with what the person approved for this call.
	ClosedPlaces        *pathrule.Closed
	PolicyWriteGrants   []confine.ProtectedPathGrant
	ControlPlanePermits []*confine.ControlPlanePermit
	FileChangeReview    FileChangeReviewer
	FileChangeAsks      FileChangeAsks
	FolderQuestion      *FolderQuestion
	FileReadReview      FileReadReviewer
	changesAfterRead    []string
	FileAsks            FileAsks
	contentReviews      *contentReviews
	// SessionReadPaths are exact protected-read grants.
	SessionReadPaths []string
	// ReadRoots are host-selected read-only confinement exceptions.
	ReadRoots []string
	// PackageExecution carries the host-resolved package action.
	PackageExecution *packageexec.Execution
}

// InvocationHost carries host realization and scratch paths.
type InvocationHost struct {
	Databases *workspace.Frame `json:"-"`
	// DatabaseFault is why Databases is nil although this caller may have
	// databases. Nil means that it has none.
	DatabaseFault error `json:"-"`
	// BindRecords attaches record readers and worker lineage when an invocation
	// opens a managed database, after its worker identity and roots are final.
	BindRecords   func(context.Context, *ToolContext) error `json:"-"`
	RecordReaders *recordrelations.Readers                  `json:"-"`
	// RootRecordReaders returns the readers of one root's database, by logical
	// root and roots generation.
	RootRecordReaders func(rootID, incarnation string) *recordrelations.Readers `json:"-"`
	RecordRequests    *shell.RecordRequestHost                                  `json:"-"`
	// RecordRequestsInto is RecordRequests with out in place of the call's result.
	RecordRequestsInto func(out *ToolInvocationOut) *shell.RecordRequestHost `json:"-"`
	// BindRecordReadersForReach adds the relations whose rows depend on the
	// reach of the connection that reads them, and on what that invocation can read.
	BindRecordReadersForReach func(ToolContext, *recordrelations.Reach, *recordrelations.Readers) `json:"-"`
	// HostDataDir contains readable project-scoped host data.
	HostDataDir string
	// SessionScratchDir contains writable session-scoped scratch data.
	SessionScratchDir string
	ActionWorkspace   confine.ActionWorkspace `json:"-"`
	// SessionOutputDir contains host-published session output, never a command write root.
	SessionOutputDir string
	// OutputReleased reports whether a missing file of SessionOutputDir made room
	// for newer output.
	OutputReleased func(ctx context.Context, rel string) (bool, error) `json:"-"`
	// MaxToolSpillBytes shares the retention bound with recovery reads.
	MaxToolSpillBytes int
	// ModelContextWindow is the active model's context window in tokens.
	ModelContextWindow int
	// HostResources are exact catalog ids attached to the structured action.
	HostResources        []string
	HostResourceFamilies []string
	// HostResourceAsk is the subset carrying an additive organizational ask.
	HostResourceAsk []string
	// HostResourcePathExtra appends helper directories to the child PATH.
	HostResourcePathExtra []string
	// HostResourceEnv points a declared resource's client at its reviewed endpoint.
	HostResourceEnv []string
	// ExecutableAlternates names the resolvable catalog equivalents of an executable.
	ExecutableAlternates func(name string) []string
	// RealizationWriteRoots extend this spawn's confinement overlay.
	RealizationWriteRoots []string
	// RealizationSockets are AF_UNIX targets from host resources.
	RealizationSockets []string
	// BoundPython preserves host-bound Python cwd and script targets across the
	// approval pause so execution revalidates the exact reviewed identity.
	BoundPython any `json:"-"`
	// SandboxID is the authoritative sandbox isolation identity for records topology filtering.
	// It stays empty unless bound by the actual isolation owner (never populated from runner ID).
	SandboxID string `json:"-"`
	// ReviewAssignments pins authoritative review assignment IDs for a reviewer worker.
	ReviewAssignments map[string]bool `json:"-"`
	// ChildWorkerSessions maps each authoritative descendant worker ID to its paired
	// child session ID (empty when no child session is bound).
	ChildWorkerSessions map[string]string `json:"-"`
	// CoordinationOpen reports outstanding work for this invocation's actor.
	CoordinationOpen func(context.Context) (bool, error) `json:"-"`
}

// InvocationSocket carries socket permits.
type InvocationSocket struct {
	// SocketGrants are host-authorized AF_UNIX literals for this invocation (set by executor preflight).
	SocketGrants []confine.SocketGrant
	SocketScopes map[string]confine.SocketScope
	// DurableSocketGrants are project/device exact AF_UNIX overlays stamped at preflight.
	DurableSocketGrants []confine.SocketGrant
	// AuthorizedSocketDigests are digests already covered by chat overlay or current-call permit.
	AuthorizedSocketDigests []string
	// SocketActionDigest binds current-call socket permits for spawn consumption.
	SocketActionDigest string
	// SocketCapabilityRuntime is wired by the executor for spawn-time permit consumption.
	SocketCapabilityRuntime SocketCapabilityRuntime
	// SocketAuthorizationSource is human|never_ask when socket authority was freshly authorized.
	SocketAuthorizationSource string
}

// InvocationDirect carries direct network permits.
type InvocationDirect struct {
	// DirectIPRequested is true when command asked for one-action direct outbound IP.
	DirectIPRequested bool
	// DirectIPDeclared are optional declared destination strings (audit context only).
	DirectIPDeclared []string
	// DirectIPActionDigest binds the current-call direct-IP permit for spawn consumption.
	DirectIPActionDigest string
	// DirectIPRequestDigest is the canonical declared-destination digest for the permit.
	DirectIPRequestDigest string
	// DirectIPConfineDigest is the would-be confinement digest for the permit.
	DirectIPConfineDigest string
	// DirectIPAuthorized is true after a current-call permit covers this invocation.
	DirectIPAuthorized bool
	// DirectIPCapabilityRuntime is wired by the executor for spawn-time permit consumption.
	DirectIPCapabilityRuntime DirectIPCapabilityRuntime
	// DirectIPLifecycle optionally receives started/completed facts at the spawn boundary.
	DirectIPLifecycle DirectIPLifecycleHook
	// DirectIPBackground is true when the approved direct action is a background command job.
	DirectIPBackground bool
}

// InvocationExecution carries process authority.
type InvocationExecution struct {
	// VerificationCheck is host-resolved check intent for command execution.
	VerificationCheck bool
	ProcessReview     ProcessReviewer
	ProcessControl    bool
	CredentialStore   bool
	HostExecution     bool
	executionPermit   *executionPermit
	// observesHost carries a call's approved process control to its steps as
	// sight of the host's processes, never as authority to signal.
	observesHost bool
	// HostListing is what a person allowed the call to list while it runs.
	HostListing         *HostListing
	currentActionReview *currentActionReview
}

// InvocationLocal carries local network grants and audit.
type InvocationLocal struct {
	PortReviews *InvocationPortReviews
	// OwnedLoopbackPorts requires fresh exact listener proof at every mediated write.
	OwnedLoopbackPorts []uint16
	// LoopbackObserver reads current host-observed listener facts.
	LoopbackObserver LoopbackEndpointObserver
	// SocksProxyEnv is true when the invocation asked for ALL_PROXY (mediated SOCKS).
	SocksProxyEnv bool
	// LocalListenGranted covers this invocation's local listener.
	LocalListenGranted bool
	// LocalListenPorts narrows the applied listener grant; empty means any local port.
	LocalListenPorts []uint16
	// LoopbackConnectGranted is true when chat authority covers outbound local connections.
	LoopbackConnectGranted bool
	// LoopbackConnectPorts narrows the local destination ports; empty means any.
	LoopbackConnectPorts []uint16
	// AuthzRecorder optionally records capability / mediated / direct lifecycle audit rows.
	AuthzRecorder authzledger.Recorder
}

// InvocationEffects carries invocation results and observations.
type InvocationEffects struct {
	// ReportTerminalStop delivers a host stop alongside the owner's settled result.
	ReportTerminalStop func(*toolrejection.ToolReject)
	// RenderRefusal renders a structured refusal through the invocation's own
	// policy plane and reject formatter, without inventing a second renderer.
	RenderRefusal func(context.Context, *toolrejection.ToolReject) error
	// CheckMutationProgress admits a reached project file creation or edit.
	// Command programs install it; ReviewFileChanges calls it.
	CheckMutationProgress func(context.Context, string, string) error
	// ReportProgress publishes host-measured work on this invocation's activity.
	ReportProgress func(api.ToolProgress)
	// ArgsTruncated marks arguments cut before parsing.
	ArgsTruncated bool
	// ArgsMalformed marks invalid JSON arguments.
	ArgsMalformed bool
	// CanonicalArgs preserve reference-bearing arguments for display.
	CanonicalArgs map[string]any
	// RequestedArgs are the arguments as sent, before the host expanded command
	// globs into CanonicalArgs; nil when nothing expanded.
	RequestedArgs          map[string]any
	Secrets                *secretcap.Resolution
	ResolveFileSecretWrite FileSecretWriteResolver
	// DerivedTexts are the texts that the running program made from secrets.
	DerivedTexts secretmatch.DerivedTexts
	// ResolveInputSecrets puts secrets into a started program's input.
	ResolveInputSecrets InputSecretResolver
	// CredentialFiles receives credential-file reads and model-authored writes.
	CredentialFiles CredentialFiles
	Out             *ToolInvocationOut
	// GitNoRepository records that a native Git read on this program's worker
	// branch found no repository. Program children have no Out and may run
	// concurrently, so they share this.
	GitNoRepository *atomic.Bool
	// RetainGitTransport persists the transport check before its facts are shown.
	RetainGitTransport func(context.Context, confine.GitTransportObservation) error
	// GrepStops receives multi-file grep inputs stopped on a record budget.
	GrepStops *GrepStops
	// DatabaseLimits collects files that this program's completed database
	// statements left out at the resource limit and whether any omission was
	// unscoped.
	DatabaseLimits *workspace.StatementLimits
	// LeftOut receives what the walks of this call left out. A program's
	// commands share the program's.
	LeftOut *LeftOutRecord
	// Presence receives what this call does to project files as the handler
	// resolves it: targets, resolved mutations, approval holds, and landings.
	Presence PresenceReporter
}

// ChatSessionID returns the chat's root session, the identity chat-lifetime
// authority is keyed on, falling back to ParentSessionID, then SessionID.
func (tc ToolContext) ChatSessionID() string {
	if root := strings.TrimSpace(tc.Identity.RootSessionID); root != "" {
		return root
	}
	if parent := strings.TrimSpace(tc.Identity.ParentSessionID); parent != "" {
		return parent
	}
	return strings.TrimSpace(tc.Identity.SessionID)
}

// ApprovalScope says where an action of this call takes place. The approval
// rules of a project are read from its folder, so an action without one is
// judged by the device's rules alone. The roots of a worker with its own branch
// are the project's folders, so its copy of the rules judges nothing.
func (tc ToolContext) ApprovalScope(grantedWriteRoots ...string) hitl.ActionScope {
	return hitl.ActionScope{
		ProjectID:          tc.Identity.ProjectID,
		ProjectDir:         tc.ActiveRootPath(),
		Folders:            tc.RuleFolders(),
		SessionID:          tc.Identity.SessionID,
		RootSessionID:      tc.ChatSessionID(),
		SessionScratchRoot: tc.Host.SessionScratchDir,
		SessionOutputRoot:  tc.Host.SessionOutputDir,
		GrantedWriteRoots:  append([]string(nil), grantedWriteRoots...),
	}
}

// RuleFolders are the project folders of the call and where it has each: in
// the project, or in the worker's own copy. The chat's own folders follow.
func (tc ToolContext) RuleFolders() []pathrule.Folder {
	here := make([]string, 0, len(tc.Source.Roots))
	for _, root := range tc.Source.Roots {
		here = append(here, root.Path)
	}
	if branch := strings.TrimSpace(tc.Source.WorkerBranchRoot); branch != "" {
		// A call is not bound to a branch whose record lacks a folder's ID, so
		// every folder has its copy.
		if copies, err := projectroot.BranchRootPaths(branch, tc.Source.Roots); err == nil {
			here = copies
		}
	}
	folders := make([]pathrule.Folder, 0, len(here)+2)
	for i, root := range tc.Source.Roots {
		if isProjectFolder(root) {
			folders = append(folders, pathrule.Folder{ID: root.ID, Label: root.Label, Primary: root.IsPrimary, Project: root.Path, Here: here[i]})
		}
	}
	// The folders and their order are part of what an approval is given for.
	for _, area := range []pathrule.Folder{
		{Label: projectroot.VirtualScratchLabel, Project: tc.Host.SessionScratchDir},
		{Label: projectroot.VirtualOutputLabel, Project: tc.Host.SessionOutputDir},
	} {
		if area.Project != "" {
			area.Here, area.Area = area.Project, true
			folders = append(folders, area)
		}
	}
	return folders
}

// ProfileID is the calling agent's tool profile, defaulting an unspecified
// agent to the shared tool profile.
func (c ToolContext) ProfileID() string {
	if c.Identity.Agent != "" {
		return c.Identity.Agent
	}
	return toolprofiles.DefaultToolProfileID
}

// HoldForApproval marks a call's pending mutations as held by a checkpoint
// until the returned release runs.
func HoldForApproval(presence PresenceReporter, checkpointID string) func() {
	if presence == nil || checkpointID == "" {
		return func() {}
	}
	presence.AwaitingApproval(checkpointID)
	return presence.Approved
}

// PresenceReporter receives the structured file facts one tool call's handler holds.
type PresenceReporter interface {
	// Target names a project file the call works on.
	Target(target agentpresence.Target, kind api.AgentActivityKind)
	// Intents records resolved, unlanded mutations, replacing the call's earlier ones for the same targets.
	Intents(intents []agentpresence.Intent)
	// AwaitingApproval marks the call's intents as held by a checkpoint.
	AwaitingApproval(checkpointID string)
	// Approved releases a held call's intents.
	Approved()
	// Landed names the document revisions the call's mutations produced.
	Landed(documents []agentpresence.Document)
}

// ActiveRootPath returns the on-disk path for the session's active workspace root.
func (c ToolContext) ActiveRootPath() string {
	if len(c.Source.Roots) == 0 {
		return ""
	}
	if r, err := projectroot.ActiveRoot(c.Source.Roots, c.Source.ActiveRootID); err == nil {
		return r.Path
	}
	return ""
}

// FolderID names the attached folder that holds dir, or is empty. A place in a
// worker's own copy lies in none.
func (c ToolContext) FolderID(dir string) string {
	root, _, _ := projectroot.MatchRoot(c.Source.Roots, dir)
	return root.ID
}

// ToolHandler executes a registered tool.
type ToolHandler func(ctx context.Context, args map[string]any, tctx ToolContext) (string, error)

// ToolSourceMCP marks a tool published from an enabled MCP provider.
const ToolSourceMCP = "mcp"

// ToolMeta describes a tool for listing and JSON Schema args.
type ToolMeta struct {
	pathArguments      []string
	Name               string
	Description        string
	DescriptionEffects map[string]string `json:"-"`
	DescriptionParts   []string          `json:"-"`
	Tags               []string
	ArgsSchema         map[string]any
	// ApprovalCategory and ApprovalSubject identify structured grants.
	ApprovalCategory string
	ApprovalSubject  string
	// UntrustedMetadata marks externally supplied descriptions and schemas.
	UntrustedMetadata bool
	// Deferred marks tools loaded on demand.
	Deferred bool
	// ReadOnlyHint carries the server's read-only annotation.
	ReadOnlyHint bool
	// Source is the registration origin. Empty for native catalog tools.
	Source string
	// SourceID is the origin instance (MCP provider id). Empty for native tools.
	SourceID string
	// AlwaysLoad keeps this dynamic schema on every eligible model call.
	AlwaysLoad bool
}

// IsMCP reports a tool published from an enabled MCP provider.
func (m ToolMeta) IsMCP() bool {
	if m.Source == ToolSourceMCP {
		return true
	}
	return strings.HasPrefix(strings.TrimSpace(m.Name), "mcp_")
}

// BindingIdentity distinguishes providers behind the same tool name.
func (m ToolMeta) BindingIdentity() (string, bool) {
	if !m.IsMCP() {
		return "", true
	}
	id := strings.TrimSpace(m.SourceID)
	if id == "" {
		return "", false
	}
	return ToolSourceMCP + ":" + id, true
}

// OffersConnectedTool reports that the request offers a tool of an MCP provider.
func (turn InvocationTurn) OffersConnectedTool() bool {
	return slices.ContainsFunc(turn.TurnOfferedToolNames, func(name string) bool { return turn.TurnOfferedToolBindings[name] != "" })
}

// BindingDenial keeps a replacement provider from inheriting an offered call.
func (turn InvocationTurn) BindingDenial(meta ToolMeta) policycode.Code {
	if turn.TurnOfferedToolNames == nil && turn.TurnOfferedToolBindings == nil {
		return policycode.Code{}
	}
	id, ok := turn.TurnOfferedToolBindings[meta.Name]
	current, known := meta.BindingIdentity()
	if ok && known && id == current {
		return policycode.Code{}
	}
	return policycode.ToolNotOffered
}

func (turn InvocationTurn) RejectBinding(meta ToolMeta) *toolrejection.ToolReject {
	code := turn.BindingDenial(meta)
	if code.IsZero() {
		return nil
	}
	return &toolrejection.ToolReject{
		Code: code, FailureClass: api.FailureClassPolicyRejection, BeforeEffect: true,
		Data: map[string]any{"tool": meta.Name, "surface": turn.TurnSurfaceID, "tool_loadable": false},
	}
}

// Invocation is the immutable action envelope passed to a subsystem owner.
type Invocation struct {
	PathArguments   []string
	NativeReview    *hitl.NativeActionReview
	NativeInputs    *hitl.NativeActionInputs
	NativeOperation *toolcontract.BoundOperation
	NativeStages    []toolcontract.ExecutionStage
	// Row is set where the invocation stands for a row change in the host's records.
	Row *hitl.RowOperation
	hitl.ActionEntry
	ID                   string
	ProjectID            string
	SessionID            string
	MessageID            string
	ToolCallID           string
	ToolName             string
	ArgsDigest           string
	ContractDigest       string
	Contract             toolcontract.Contract
	DeferredManagedWrite *FileSecretWriteRequest
	// PlacesSecrets says that the owner works with stand-ins of its secrets.
	PlacesSecrets bool
	// TextPlace is where the text a file write carries begins and ends.
	TextPlace secretcap.TextPlace
	// SubmittedCommand is the whole command this operation is a step of.
	SubmittedCommand string
	// markStarted records on the receipt that the call reaches its handler.
	markStarted func(context.Context) error
}

// StartMarker records that a begun receipt's call is being handed to its tool.
type StartMarker interface {
	MarkStarted(ctx context.Context, id string) error
}

// RecordedInvocation binds a begun receipt to its call. The registry marks the
// receipt before the handler runs, so a receipt without the mark proves that
// the tool did not run.
func RecordedInvocation(
	receipt *api.InvocationReceipt, marker StartMarker,
	projectID, sessionID, messageID, toolCallID, toolName, argsDigest string,
	contract toolcontract.Contract,
) Invocation {
	inv := Invocation{
		ProjectID: projectID, SessionID: sessionID, MessageID: messageID,
		ToolCallID: toolCallID, ToolName: toolName, ArgsDigest: argsDigest,
		ContractDigest: contract.Digest(), Contract: contract,
	}
	if receipt == nil {
		return inv
	}
	inv.ID = receipt.ID
	inv.markStarted = func(ctx context.Context) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		return marker.MarkStarted(context.WithoutCancel(ctx), receipt.ID)
	}
	return inv
}

// Definition is one atomically published registry entry.
type Definition struct {
	Operation toolcontract.OperationDefinition
	Meta      ToolMeta
	Contract  toolcontract.Contract
	Handler   ToolHandler
}

// ToolRegistry registers and runs tool definitions.
type ToolRegistry interface {
	Register(name string, handler ToolHandler) error
	RegisterDefinition(def Definition) error
	Definition(name string) (Definition, bool)
	Run(ctx context.Context, name string, args map[string]any, tctx ToolContext) (string, error)
	List() []ToolMeta
}

// ProcessReviewer checks approval to list listeners outside the session.
type ProcessReviewer func(context.Context) error

// SetDisplaySubject retains the readable target for durable screening and presentation.
func (c ToolContext) SetDisplaySubject(subject string) {
	if c.Effects.Out != nil {
		c.Effects.Out.DisplaySubject = subject
	}
}

// ExternalAccessBuildInput is the tools-layer input for stamping ToolResult.external_access.
// Built via SetExternalAccessBuilder to avoid an authzcontext import cycle.
type ExternalAccessBuildInput struct {
	Endpoints            []ExternalAccessEndpointFact
	Sockets              []authzledger.CapabilitySocket
	DeclaredDestinations []string
	Direct               bool
	FullBypass           bool
}

// ExternalAccessEndpointFact is one mediated observation.
type ExternalAccessEndpointFact struct {
	Host      string
	Port      uint16
	Transport string
	Allowed   bool
	Attempts  int
}

var ExternalAccessBuilder func(ExternalAccessBuildInput) *api.ExternalAccess

// SetExternalAccessBuilder installs the authzcontext builder.
func SetExternalAccessBuilder(fn func(ExternalAccessBuildInput) *api.ExternalAccess) {
	ExternalAccessBuilder = fn
}

// CaptureExternalAccess builds ToolResult.external_access from applied machine
// facts on this invocation and stamps it on Out when present.
func CaptureExternalAccess(tctx ToolContext, hosts []confine.EgressHost, directApplied bool) {
	if tctx.Effects.Out == nil || ExternalAccessBuilder == nil {
		return
	}
	in := ExternalAccessBuildInput{
		Direct:     directApplied,
		FullBypass: confine.BypassEnabled() || confine.SandboxDisabled(),
	}
	if directApplied {
		in.DeclaredDestinations = append([]string(nil), tctx.Direct.DirectIPDeclared...)
	}
	for _, h := range hosts {
		in.Endpoints = append(in.Endpoints, ExternalAccessEndpointFact{
			Host:      h.Host,
			Port:      h.Port,
			Transport: h.Transport,
			Allowed:   h.Allowed,
			Attempts:  h.Attempts,
		})
	}
	in.Sockets = appliedSockets(tctx, tctx.Socket.SocketGrants)
	if len(in.Endpoints) == 0 && len(in.Sockets) == 0 && !in.Direct && !in.FullBypass {
		return
	}
	ea := ExternalAccessBuilder(in)
	if ea == nil {
		return
	}
	tctx.Effects.Out.ExternalAccess = ea
}

// ExternalAccessFromCapture returns a copy for ToolResult stamping.
func ExternalAccessFromCapture(ea *api.ExternalAccess) *api.ExternalAccess {
	if ea == nil {
		return nil
	}
	out := *ea
	if ea.Endpoints != nil {
		out.Endpoints = append([]api.ExternalAccessEndpoint(nil), ea.Endpoints...)
	}
	if ea.Sockets != nil {
		out.Sockets = append([]api.ExternalAccessSocket(nil), ea.Sockets...)
	}
	if ea.DeclaredDestinations != nil {
		out.DeclaredDestinations = append([]string(nil), ea.DeclaredDestinations...)
	}
	if ea.Detections != nil {
		out.Detections = append([]api.ExternalAccessDetection(nil), ea.Detections...)
	}
	if ea.Direct != nil {
		d := *ea.Direct
		out.Direct = &d
	}
	if ea.Modes != nil {
		out.Modes = append([]api.ExternalAccessMode(nil), ea.Modes...)
	}
	return &out
}
