package workeroutcomes

import (
	"context"

	"github.com/lycaon/lycaon/internal/guidance"
	"github.com/lycaon/lycaon/internal/oar"
	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/scratch"
	"github.com/lycaon/lycaon/internal/session/workercompletion"
	"github.com/lycaon/lycaon/internal/session/workerdeliveries"
	"github.com/lycaon/lycaon/internal/session/workerresults"
	"github.com/lycaon/lycaon/pkg/api"
)

type SummaryLimits interface {
	WorkerSummaryMaxChars(context.Context, *api.Session) (int, error)
}
type SummaryDecisions interface {
	GetByJob(context.Context, string) (api.WorkerDecisionRequest, bool, error)
}
type SummaryVerification interface {
	Revision(context.Context, string) (string, string)
	SourceVerifyCommand(context.Context, string) string
	WorkerSourceRuns(context.Context, string) ([]workercompletion.WorkerInvocationReceipt, error)
}
type SummaryResources interface {
	StopPrograms(context.Context, string) error
	ResetRuntime(context.Context, string) error
}
type SummaryDelivery interface {
	Evaluate(context.Context, workercompletion.WorkerCompletionEnvelope) (DeliveryResult, error)
}

type Summaries struct {
	sessionStore    Sessions
	transcriptStore Transcript
	deliveries      workerdeliveries.Reader
	evidenceStore   Evidence
	tasks           workerresults.TaskLookup
	limits          SummaryLimits
	decisions       SummaryDecisions
	verification    SummaryVerification
	resources       SummaryResources
	delivery        SummaryDelivery
	cards           ParentCards
	changed         *ChangedSummaries
	grounding       GroundingReset
	workspaceCheck  workercompletion.WorkspaceChangeChecker
	workflowHints   *guidance.HintConfig
	oarPipeline     *oar.GuardPipeline
	inspectEntries  func(context.Context, *api.WorkerTask, []projectroot.RootRef) ([]workercompletion.ChangedEntry, error)
	overlayStatus   func(context.Context, api.WorkerSummaryStatus, *api.WorkerTask) api.WorkerSummaryStatus
	overlayPending  func(context.Context, *api.WorkerTask) bool
	programsLeft    func(*api.WorkerTask) bool
	names           workercompletion.WorkerNames
	scratch         *scratch.Folders
	dataDir         func() string
}

// SetWorkerNames names the worker a summarized job's round belongs to.
func (m *Summaries) SetWorkerNames(names workercompletion.WorkerNames) { m.names = names }

// SetScratch supplies read-only session-area lookup for worker summaries.
func (m *Summaries) SetScratch(folders *scratch.Folders) { m.scratch = folders }

type SummaryPorts struct {
	SessionStore    Sessions
	TranscriptStore Transcript
	Deliveries      workerdeliveries.Reader
	EvidenceStore   Evidence
	Tasks           workerresults.TaskLookup
	Limits          SummaryLimits
	Decisions       SummaryDecisions
	Verification    SummaryVerification
	Resources       SummaryResources
	Delivery        SummaryDelivery
	Cards           ParentCards
	Changed         *ChangedSummaries
	DataDir         func() string
	InspectEntries  func(context.Context, *api.WorkerTask, []projectroot.RootRef) ([]workercompletion.ChangedEntry, error)
	OverlayStatus   func(context.Context, api.WorkerSummaryStatus, *api.WorkerTask) api.WorkerSummaryStatus
	OverlayPending  func(context.Context, *api.WorkerTask) bool
}

func NewSummaries(p SummaryPorts) *Summaries {
	return &Summaries{deliveries: p.Deliveries, sessionStore: p.SessionStore, transcriptStore: p.TranscriptStore, evidenceStore: p.EvidenceStore, tasks: p.Tasks, limits: p.Limits, decisions: p.Decisions, verification: p.Verification, resources: p.Resources, delivery: p.Delivery, cards: p.Cards, changed: p.Changed, dataDir: p.DataDir, inspectEntries: p.InspectEntries, overlayStatus: p.OverlayStatus, overlayPending: p.OverlayPending}
}

// SetProgramsLeft supplies the durable record of the programs in a worker's folder.
func (m *Summaries) SetProgramsLeft(left func(task *api.WorkerTask) bool) { m.programsLeft = left }

func (m *Summaries) SetTasks(p workerresults.TaskLookup) { m.tasks = p }
func (m *Summaries) SetDecisions(p SummaryDecisions)     { m.decisions = p }
func (m *Summaries) SetGrounding(p GroundingReset)       { m.grounding = p }
func (m *Summaries) SetEvaluation(check workercompletion.WorkspaceChangeChecker, hints *guidance.HintConfig, pipeline *oar.GuardPipeline) {
	m.workspaceCheck = check
	m.workflowHints = hints
	m.oarPipeline = pipeline
}
