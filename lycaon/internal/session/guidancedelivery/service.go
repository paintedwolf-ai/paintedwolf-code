package guidancedelivery

import (
	"context"

	"github.com/lycaon/lycaon/internal/coordinator/anchor"
	"github.com/lycaon/lycaon/internal/coordinator/guard"
	"github.com/lycaon/lycaon/internal/coordinator/inject"
	"github.com/lycaon/lycaon/internal/coordinator/kick"
	"github.com/lycaon/lycaon/internal/coordinator/surface"
	"github.com/lycaon/lycaon/internal/guidance"
	"github.com/lycaon/lycaon/internal/guidance/feedback"
	"github.com/lycaon/lycaon/internal/oar"
	"github.com/lycaon/lycaon/internal/progress"
	"github.com/lycaon/lycaon/internal/prompts"
	"github.com/lycaon/lycaon/internal/session/workeroutcomes"
	"github.com/lycaon/lycaon/internal/session/workflowfacts"
	"github.com/lycaon/lycaon/pkg/api"
)

type Sessions interface {
	Get(ctx context.Context, id string) (*api.Session, error)
}

type TranscriptStore interface {
	GetMessage(ctx context.Context, sessionID, messageID string) (api.Message, error)
	GetMessages(ctx context.Context, id string) ([]api.Message, error)
}
type Transcript interface {
	Append(context.Context, string, ...api.Message) error
	AppendWorkerNotice(context.Context, string, api.Message, api.WorkerResultRef) (api.Message, error)
}
type CycleState interface {
	ForSession(context.Context, *api.Session) surface.ImplementSessionState
}
type RoundNotices interface {
	RoundRunning(context.Context, string) (bool, error)
	CompletionOwed(context.Context, string, string) (bool, workeroutcomes.ResultFacts, error)
	ObserveCompletion(context.Context, string, string) (workeroutcomes.CompletionObservation, error)
}
type WorkflowDomains struct {
	Policy WorkflowPolicy
	Runs   WorkflowRuns
}
type WorkflowPolicy interface {
	ActiveReviewVerdictPending(ctx context.Context, sessionID string) (bool, error)
	ScaffoldVarsForSession(ctx context.Context, sessionID string) (map[string]any, error)
	ActiveManifest(ctx context.Context, sessionID string) (workflowfacts.ActiveWorkflowManifest, error)
}
type WorkflowRuns interface {
	ActiveBySession(context.Context, string) (*api.WorkflowRun, error)
}

type Progress interface {
	Snapshot(context.Context, string) (progress.Snapshot, error)
}
type Closure interface {
	Baseline(string) (guard.ProgressClosureBaseline, bool)
}

// RequestReader projects a session's next model request.
type RequestReader func(ctx context.Context, sess *api.Session, history []api.Message) (prompts.Reader, error)

// ToolResults writes the results of settled calls that a stopped turn left out.
type ToolResults interface {
	ReconcileToolResults(ctx context.Context, sessionID string) error
}
type Service struct {
	sessionStore    Sessions
	transcriptStore TranscriptStore
	transcript      Transcript
	state           CycleState
	rounds          RoundNotices
	workers         workeroutcomes.CycleLedger
	workflows       *WorkflowDomains
	frame           inject.CoordinatorTurnFrameSource
	progress        Progress
	closure         Closure
	requestReader   RequestReader
	toolResults     ToolResults
	gateFeedback    *feedback.GateFeedbackCatalog
	rejectFmt       *guidance.StaticRejectFormatter
	renderer        *oar.Renderer
	kicks           *kick.KickEngine
	anchors         *anchor.Bus
	onKickAdmitted  func(ctx context.Context, sessionID, kickID, subject, receiptID string)
	canResumeWait   func(sessionID string) bool
}

func New(sessionStore Sessions, transcriptStore TranscriptStore, transcript Transcript, state CycleState, rounds RoundNotices, closure Closure) *Service {
	return &Service{sessionStore: sessionStore, transcriptStore: transcriptStore, transcript: transcript, state: state, rounds: rounds, closure: closure}
}
func (m *Service) Bind(kicks *kick.KickEngine, anchors *anchor.Bus) {
	m.kicks = kicks
	m.anchors = anchors
}
func (m *Service) SetKickAdmittedObserver(fn func(ctx context.Context, sessionID, kickID, subject, receiptID string)) {
	if m != nil {
		m.onKickAdmitted = fn
	}
}
func (m *Service) SetWorkers(workers workeroutcomes.CycleLedger)     { m.workers = workers }
func (m *Service) SetWorkflow(workflows *WorkflowDomains)            { m.workflows = workflows }
func (m *Service) SetFrame(frame inject.CoordinatorTurnFrameSource)  { m.frame = frame }
func (m *Service) SetProgress(progress Progress)                     { m.progress = progress }
func (m *Service) SetRequestReader(reader RequestReader)             { m.requestReader = reader }
func (m *Service) SetToolResults(results ToolResults)                { m.toolResults = results }
func (m *Service) SetFeedback(catalog *feedback.GateFeedbackCatalog) { m.gateFeedback = catalog }
func (m *Service) SetRejectFormatter(formatter *guidance.StaticRejectFormatter) {
	m.rejectFmt = formatter
}
func (m *Service) SetRenderer(renderer *oar.Renderer) { m.renderer = renderer }
func (m *Service) SetCanResumeWait(fn func(sessionID string) bool) {
	if m != nil {
		m.canResumeWait = fn
	}
}
