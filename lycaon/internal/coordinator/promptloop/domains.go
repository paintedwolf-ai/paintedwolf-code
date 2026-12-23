package promptloop

import (
	"context"

	"time"

	"github.com/lycaon/lycaon/internal/agentpresence"
	"github.com/lycaon/lycaon/internal/await"
	"github.com/lycaon/lycaon/internal/coordinator/completioncue"
	"github.com/lycaon/lycaon/internal/coordinator/inject"
	"github.com/lycaon/lycaon/internal/coordinator/surface"
	"github.com/lycaon/lycaon/internal/cost"
	"github.com/lycaon/lycaon/internal/events"
	"github.com/lycaon/lycaon/internal/evidence"
	"github.com/lycaon/lycaon/internal/guidance"
	"github.com/lycaon/lycaon/internal/invocation"
	"github.com/lycaon/lycaon/internal/jsonshape"
	"github.com/lycaon/lycaon/internal/llm"
	"github.com/lycaon/lycaon/internal/llm/compaction"
	"github.com/lycaon/lycaon/internal/llm/modelcall"
	"github.com/lycaon/lycaon/internal/oar"
	"github.com/lycaon/lycaon/internal/observability"
	"github.com/lycaon/lycaon/internal/outputviews"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/promptresult"
	"github.com/lycaon/lycaon/internal/prompts"
	"github.com/lycaon/lycaon/internal/session/store"
	"github.com/lycaon/lycaon/internal/settings"
	"github.com/lycaon/lycaon/internal/spawn"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/internal/toolfeedback"
	"github.com/lycaon/lycaon/internal/toolpolicy"
	"github.com/lycaon/lycaon/internal/toolreach"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/trainingcapture"
	"github.com/lycaon/lycaon/internal/visual"
	"github.com/lycaon/lycaon/internal/workerprogress"
	"github.com/lycaon/lycaon/pkg/api"
)

// WorkerToolAffordances holds transient worker-control tools and the observed
// scoped worker roster captured when one model turn is compiled.
type WorkerToolAffordances struct {
	Tools  []string
	Roster tools.TurnWorkerRoster
}

type ContextDeps struct {
	Limits                func(context.Context, *api.Session) settings.SessionLimits
	Tools                 tools.ToolRegistry
	RootSessionID         func(ctx context.Context, sessionID string) string
	ResolveEffectiveMode  func(ctx context.Context, sessionID string) (store.RootAuthority, error)
	ActivateAgentWorkflow func(ctx context.Context, sessionID string) error
	RefreshRoundMachine   func(context.Context, *api.Session, string) inject.Machine
	Policy                toolpolicy.Engine
	// ProgramReach freezes which native programs and modes a model turn admits.
	ProgramReach          func(ctx context.Context, profileID, surfaceID string) *toolreach.ProgramTable
	BuildMessages         func(ctx context.Context, sess *api.Session, history []api.Message, frame *inject.CoordinatorTurnFrame) ([]api.Message, error)
	ImplementSessionState func(ctx context.Context, sess *api.Session) surface.ImplementSessionState
	// OrchestrateCounts resolves lightweight worker/result counts without enumerating overlay paths.
	OrchestrateCounts   func(ctx context.Context, sess *api.Session) surface.ImplementSessionState
	RefreshToolContext  func(ctx context.Context, sess *api.Session, machine inject.Machine) (tools.ToolContext, error)
	LoadedTools         func(sessionID string) map[string]bool
	RequiredLoadedTools func(sessionID string) map[string]bool
	LiveResources       func(ctx context.Context, sessionID string) toolcontract.ResourcePresence
	// OfferOrder preserves the relative order of surviving tools across
	// membership changes and appends newly offered tools deterministically.
	OfferOrder func(sessionID string, present []string) []string
	// StandingActivations returns active request_tools activations bound to
	// current standing membership without mutating or consuming them.
	StandingActivations func(sessionID string) []modelcall.StandingActivation
	// WorkerAffordances derives transient worker-control tools and observed
	// worker round ordinals from the coordinator session's current workers.
	WorkerAffordances func(ctx context.Context, sess *api.Session, history []api.Message) WorkerToolAffordances
	ProjectRootCount  func(ctx context.Context, sess *api.Session) int
	// HostFacts resolves the session facts every request Reader derives from.
	HostFacts func(ctx context.Context, sess *api.Session) (prompts.HostFacts, error)

	CompletionCues       *completioncue.Tracker
	CompletionCueRules   func(context.Context, string) *oar.RuleSet
	PendingProgressCount func(ctx context.Context, sess *api.Session) (int, bool)
	ConfirmCheckCurrent  func(ctx context.Context, sess *api.Session, check completioncue.CheckFact) bool
	ContextSurfaceDeps
}

type ContextSurfaceDeps struct {
	BatchSnapshot func(sessionID, leaseID string) (int, await.BatchClaims)
	ObservePrompt func(ctx context.Context, sessionID string) func(inject.CoordinatorTurnFrame)
	// CommitTurnContext advances delivered findings and messages after a successful response.
	CommitTurnContext   func(context.Context, string, string) error
	PrepareAgentPolicy  func(context.Context, *api.Session, []api.Message) (tools.AgentPolicyBinding, error)
	ToolProcedures      func(ctx context.Context, sess *api.Session, reader prompts.Reader) (string, error)
	ToolProcedureInputs func(ctx context.Context, reader prompts.Reader) ([]string, error)
	// PromptSurface reports the host facts that selected a request's tools and units.
	PromptSurface                   func(ctx context.Context, sess *api.Session, reader prompts.Reader, offered []string) (trainingcapture.PromptSurface, error)
	CoordinatorSurfaceActivityLabel func(surfaceID string) string
	WebSearchEnabled                func() bool
	CoordinatorFrame                inject.CoordinatorTurnFrameSource
	CoordinatorPostureRules         func(ctx context.Context, sess *api.Session) ([]string, error)
	OverlayRootPaths                func(ctx context.Context, sess *api.Session) []string
	MCPAlwaysLoad                   func(context.Context, *api.Session) map[string]bool
	SetPromptTurnSurface            func(sessionID, surfaceID string)
	ToolObserved                    func(ctx context.Context, sess *api.Session, toolCtx tools.ToolContext, tool string)
	SwapObservedSessionMode         func(sessionID string, mode api.SessionMode) (api.SessionMode, bool)
	ReconcileStandingTools          func(ctx context.Context, sess *api.Session, permitted []tools.ToolMeta)
	OnModelFailover                 func(ctx context.Context, sess *api.Session, fromProvider, fromModel, toProvider, toModel string)
}

type ModelDeps struct {
	FitRequest                       func(context.Context, *api.Session, []api.Message, modelcall.CompletionRequest) (modelcall.CompletionRequest, error)
	PreviewFitRequest                func(context.Context, *api.Session, []api.Message, modelcall.CompletionRequest) error
	LLM                              modelcall.LLMClient
	LLMService                       *llm.Service
	Cost                             cost.CostTracker
	CompactionConfig                 func(ctx context.Context, sess *api.Session) compaction.CompactionConfig
	RecordCompactionTokenObservation func(sessionID, providerID, model string, reportedPromptTokens, transcriptEstimate int)
	CompactAfterContextOverflow      func(ctx context.Context, sess *api.Session, history []api.Message, reportedWindow int) ([]api.Message, error)
	SessionAreasFor                  func(ctx context.Context, sessionID string) projectroot.SessionAreas
	PrepClock                        observability.PhaseClock
}

type ToolsDeps struct {
	// ProgramReach freezes which native programs and modes a model turn admits.
	ProgramReach                func(ctx context.Context, profileID, surfaceID string) *toolreach.ProgramTable
	Invocations                 invocation.Recorder
	VisualStore                 visual.Store
	AgentPresence               *agentpresence.Tracker
	DesignateProjectCover       func(ctx context.Context, projectID, rootSessionID, artifactID string) error
	BlockPlane                  *toolfeedback.BlockPlane
	BeforeToolRun               func(ctx context.Context, sess *api.Session, history []api.Message, tool string, args map[string]any) (output string, skipRun bool, err error)
	AfterToolRun                func(ctx context.Context, sess *api.Session, tool string, args map[string]any, output string, succeeded bool, out *tools.ToolInvocationOut) string
	EnrichToolOutput            func(ctx context.Context, sess *api.Session, tool string, args map[string]any, output string, raised guidance.ToolResultFacts, completion *api.ToolCompletion, doomCompletionCountAfter int) (string, guidance.ToolResultFacts)
	BeginTurn                   func(sessionID, turnID string)
	EndTurn                     func(sessionID, turnID string)
	DataDir                     string
	ReloadHistory               func(ctx context.Context, sessionID string, sess *api.Session, surfaceID string) ([]api.Message, error)
	CompactOversizedToolResults func(ctx context.Context, sessionID string, sess *api.Session) error
	CompactToolWire             func(ctx context.Context, sess *api.Session, toolName, content string, opts compaction.CompactToolWireOpts) (string, *api.CompactedChunkMeta)
	HeldCalls                   HeldCallRunner
	HeldCallBudget              time.Duration
	CommitProgramObservation    func(ctx context.Context, sessionID, tool string, receipt *api.CommandProgramReceipt, content string) (string, error)
	CommitEvidenceToolResult    func(ctx context.Context, sessionID string, sess *api.Session, toolName string, args map[string]any, content, artifactID string) (handle string, patchedContent string, err error)
	ResolveEvidenceHandleFull   func(ctx context.Context, sessionID, handle, expectedSHA256 string, expectedBytes int64) bool
	RecordSourceRunEvidence     func(ctx context.Context, sessionID string, sess *api.Session, toolName string, run tools.SourceRunCapture)
	OutputViews                 OutputViewPublisher
	// RecordResultOrigin records which sources the text of a kept result came
	// from, under the file's path, where every later copy finds them.
	RecordResultOrigin func(ctx context.Context, sess *api.Session, tool, path string, sources []string) error
	// PolicyCode resolves a code carried by identifier against the policy rows
	// of the session's catalog, including pack and project rows. Required.
	PolicyCode func(ctx context.Context, sessionID, id string) (policycode.Code, bool)
}

// OutputViewPublisher commits and materializes shortened tool-result views
// under a session's @output/results/<host-id>/body.{txt,json} namespace.
type OutputViewPublisher interface {
	Publish(ctx context.Context, req outputviews.PublishRequest) (outputviews.View, error)
}

type CloseoutDeps struct {
	AssertCompletion       func(context.Context, *api.Session, promptresult.CompletionBarrierMode) error
	RejectFmt              *guidance.StaticRejectFormatter
	HintConfig             *guidance.HintConfig
	HintNextSteps          guidance.NextStepsResolver
	EvaluateContentAnchor  func(ctx context.Context, sess *api.Session, anchor string, observation oar.ContentObservation, tool string, args map[string]any) (reject *guidance.Refusal, blocked bool)
	EvaluateCloseoutBlock  func(ctx context.Context, sess *api.Session, gc *oar.GuardContext) (*oar.Decision, error)
	EvaluateMidTurnNote    func(ctx context.Context, sess *api.Session, gc *oar.GuardContext) error
	AssembleLedgerCloseout func(ctx context.Context, sessionID, surfaceID string, forcedBy []string, draft guidance.CloseoutDraft, retryCount int) (guidance.CoordinatorCompletionReport, *api.CitationGrounding)
	CheckRunReportDocument func(ctx context.Context, sessionID string, report guidance.CoordinatorCompletionReport) ([]guidance.ReportDocumentIssue, error)
	VerificationSummary    func(ctx context.Context, sess *api.Session, history []api.Message) *api.CompletionReportVerificationSummary
	EvidenceLedger         guidance.CloseoutEvidenceReader
	MidTurnNoteRepairs     store.MidTurnNoteRepairRepository
	CloseoutStallState     func(ctx context.Context, sessionID string) guidance.RetainedCloseout
	CloseoutTrackingDeps
}

type CloseoutTrackingDeps struct {
	TurnCloseoutNudge                   TurnCloseoutNudge
	IterationRunwayNudge                IterationRunwayNudge
	BeforeFinishNoToolTurn              func(ctx context.Context, sess *api.Session, history []api.Message, lastAssistant string, draft guidance.CloseoutDraft, surfaceID string, workersIdle bool, turnTools []string, invokeAllowed bool) (reject *guidance.Refusal, block bool)
	CheckReportEligibility              func(ctx context.Context, sess *api.Session, history []api.Message, surfaceID string, turnTools []string) *promptresult.EligibilityDisposition
	CitationRoots                       func(ctx context.Context, sess *api.Session) evidence.CitationRoots
	OnGroundedSynthesisAccepted         func(ctx context.Context, sess *api.Session, sessionID string)
	MaxCloseoutCitationGroundingRetries int
	RenderRepairKick                    func(ctx context.Context, reader prompts.Reader, kickID string, data map[string]any) (string, error)
	RenderHostKick                      func(ctx context.Context, reader prompts.Reader, kickID string, data map[string]any) (string, error)
	BeginCloseoutIntent                 func(ctx context.Context, sessionID string)
	RecordGroundingFriction             func(ctx context.Context, sessionID string) guidance.GroundingFriction
	NoteCloseoutGroundingReject         func(ctx context.Context, sessionID, code, offenderKey string, draft guidance.CloseoutDraft, unread []jsonshape.Issue) (attempt int, prevKey string)
	ResumeCloseoutWork                  func(ctx context.Context, sessionID string)
	ClearCloseoutStall                  func(ctx context.Context, sessionID string)
}

type ProjectionDeps struct {
	Events                      *events.Publisher
	RedactMessageForStorage     func(ctx context.Context, msg api.Message) (api.Message, bool)
	AppendMessages              func(ctx context.Context, sessionID string, msgs ...api.Message) error
	Streams                     MessageStreams
	OnToolReject                func(ctx context.Context, sessionID, toolCallID, code, content string, facts guidance.ToolResultFacts)
	AnnouncePendingToolAsk      func(ctx context.Context, sessionID string)
	UpdateMessage               func(ctx context.Context, sessionID, messageID string, msg api.Message) error
	PromoteMessageIfCurrent     func(ctx context.Context, sessionID, messageID string, msg api.Message, guard store.PromotionVersionGuard) error
	AdmitModelResponse          func(ctx context.Context, sessionID, attemptID string) error
	SettledModelOutputIteration func(ctx context.Context, attemptID string) (int, error)
	SettleModelOutput           func(ctx context.Context, out store.ModelOutput) (store.ModelOutput, error)
	MarkModelOutputProjected    func(ctx context.Context, outputID string) error
	CheckpointTurn              func(ctx context.Context, turnID, attemptID string, phase store.TurnPhase, checkpointJSON string) error
	// TouchTurnProgress records that a running turn made durable progress.
	TouchTurnProgress  func(ctx context.Context, turnID string) error
	AppendDraftVersion func(ctx context.Context, sessionID, slotID, body, outcomeCode string) (int, error)
	CountDraftVersions func(ctx context.Context, sessionID, slotID string) (int, error)
}

type NudgesDeps struct {
	DoomLoop              DoomLoopGuard
	FormatDoomLoopReject  func(ctx context.Context, sessionID, tool string, args map[string]any, count int, repeatedCode string) (*guidance.Refusal, error)
	EscalateRepeatedCode  func(ctx context.Context, sessionID, tool string, original *guidance.Refusal) *guidance.Refusal
	CheckSpendCeiling     func(ctx context.Context, sessionID string, sess *api.Session) (SpendCeilingCheck, error)
	IsSpendCeiling        func(error) bool
	SecretWithheldNudge   SecretWithheldNudge
	SurveyStreakNudge     SurveyStreakNudge
	SpendRunwayNudge      SpendRunwayNudge
	SpendSoftStopNudge    SpendSoftStopNudge
	PublishWorkerProgress func(ctx context.Context, workerJobID string, snap workerprogress.Snapshot, checkpoint bool)
	WorkerJob             func(ctx context.Context, workerJobID string) (*api.WorkerTask, bool)
	// WorkerRounds bounds tool-less worker responses and sets round notice thresholds.
	WorkerRounds spawn.RoundPolicy
	// WorkerRoundConsumption tells the worker's coordinator its round crossed a
	// consumption threshold at modelCalls.
	WorkerRoundConsumption func(ctx context.Context, sess *api.Session, workerJobID string, modelCalls int)
}

type ControlDeps struct {
	HumanApprovalAwaiting       func(ctx context.Context, sessionID string) bool
	HostObligationHeld          func(ctx context.Context, sessionID string) bool
	ParkBlockedLiveCommands     func(ctx context.Context, sessionID string) bool
	AssertRunnable              func(ctx context.Context, sessionID string) error
	WorkerGracefulCancelPending func(ctx context.Context, sess *api.Session) (reason string, pending bool)
	ReconcileCoordinatorBatch   func(ctx context.Context, sessionID string)
}

type InboxDeps struct {
	TakePolicyFeedback func(context.Context, string) ([]api.Message, error)
	TakeUserSend       func(ctx context.Context, sessionID string) ([]api.Message, error)
	TakePhaseGuidance  func(ctx context.Context, sessionID string) ([]api.Message, error)
}

type promptContext struct {
	Deps     ContextDeps
	Closeout *turnCloseout
}

type modelTurn struct {
	Deps       ModelDeps
	Closeout   *turnCloseout
	Context    *promptContext
	Inbox      *turnInbox
	Nudges     *turnNudges
	Projection *turnProjection
	Tools      *toolInvocations
}

type toolInvocations struct {
	Deps       ToolsDeps
	Batch      *toolBatch
	Closeout   *turnCloseout
	Context    *promptContext
	Control    *turnControl
	Nudges     *turnNudges
	Projection *turnProjection
}

type toolBatch struct {
	Closeout   *turnCloseout
	Context    *promptContext
	Control    *turnControl
	Nudges     *turnNudges
	Projection *turnProjection
	Tools      *toolInvocations
}

type turnCloseout struct {
	Deps       CloseoutDeps
	Batch      *toolBatch
	Context    *promptContext
	Model      *modelTurn
	Nudges     *turnNudges
	Projection *turnProjection
	Tools      *toolInvocations
}

type turnProjection struct {
	Deps     ProjectionDeps
	Closeout *turnCloseout
	Nudges   *turnNudges
}

type turnNudges struct {
	Deps       NudgesDeps
	Closeout   *turnCloseout
	Context    *promptContext
	Control    *turnControl
	Model      *modelTurn
	Projection *turnProjection
}

type turnControl struct {
	Deps ControlDeps
}

type turnInbox struct {
	Deps     InboxDeps
	Closeout *turnCloseout
}

func NewPromptLoop(deps PromptLoopDeps) *PromptLoop {
	context := &promptContext{Deps: deps.Context}
	model := &modelTurn{Deps: deps.Model}
	tools := &toolInvocations{Deps: deps.Tools}
	batch := &toolBatch{}
	closeout := &turnCloseout{Deps: deps.Closeout}
	projection := &turnProjection{Deps: deps.Projection}
	nudges := &turnNudges{Deps: deps.Nudges}
	control := &turnControl{Deps: deps.Control}
	inbox := &turnInbox{Deps: deps.Inbox}
	context.Closeout = closeout
	model.Closeout = closeout
	model.Context = context
	model.Inbox = inbox
	model.Nudges = nudges
	model.Projection = projection
	model.Tools = tools
	tools.Batch = batch
	tools.Closeout = closeout
	tools.Context = context
	tools.Control = control
	tools.Nudges = nudges
	tools.Projection = projection
	batch.Closeout = closeout
	batch.Context = context
	batch.Control = control
	batch.Nudges = nudges
	batch.Projection = projection
	batch.Tools = tools
	closeout.Batch = batch
	closeout.Context = context
	closeout.Model = model
	closeout.Nudges = nudges
	closeout.Projection = projection
	closeout.Tools = tools
	projection.Closeout = closeout
	projection.Nudges = nudges
	nudges.Closeout = closeout
	nudges.Context = context
	nudges.Control = control
	nudges.Model = model
	nudges.Projection = projection
	inbox.Closeout = closeout
	return &PromptLoop{Context: context, Model: model, Tools: tools, Batch: batch, Closeout: closeout, Projection: projection, Nudges: nudges, Control: control, Inbox: inbox}
}
