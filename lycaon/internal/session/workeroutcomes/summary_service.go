package workeroutcomes

import (
	"context"

	"github.com/lycaon/lycaon/internal/guidance"
	"github.com/lycaon/lycaon/internal/oar"
	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/scratch"
	"github.com/lycaon/lycaon/internal/session/workercompletion"
	"github.com/lycaon/lycaon/pkg/api"
)

type SummaryLimits interface {
	WorkerSummaryMaxChars(context.Context, *api.Session) int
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
	DisposeRuntime(context.Context, string) error
}
type SummaryDelivery interface {
	Evaluate(context.Context, workercompletion.WorkerCompletionEnvelope) (DeliveryResult, error)
}

type Summaries struct {
	sessionStore    Sessions
	transcriptStore Transcript
	evidenceStore   Evidence
	tasks           TaskReader
	limits          SummaryLimits
	decisions       SummaryDecisions
	verification    SummaryVerification
	resources       SummaryResources
	delivery        SummaryDelivery
	cards           ParentCards
	digests         *Digests
	grounding       GroundingReset
	workspaceCheck  workercompletion.WorkspaceChangeChecker
	workflowHints   *guidance.HintConfig
	oarPipeline     *oar.GuardPipeline
	inspectChanges  func(context.Context, *api.WorkerTask, []projectroot.RootRef) ([]string, error)
	inspectEntries  func(context.Context, *api.WorkerTask, []projectroot.RootRef) ([]workercompletion.ChangedEntry, error)
	overlayStatus   func(context.Context, api.WorkerSummaryStatus, *api.WorkerTask) api.WorkerSummaryStatus
	overlayPending  func(context.Context, *api.WorkerTask) bool
	programsLeft    func(*api.WorkerTask) bool
	holdBranch      func(string)
	names           workercompletion.WorkerNames
	scratch         *scratch.Folders
}

// SetWorkerNames names the worker a summarized job's round belongs to.
func (m *Summaries) SetWorkerNames(names workercompletion.WorkerNames) { m.names = names }

// SetScratch supplies read-only session-area lookup for worker summaries.
func (m *Summaries) SetScratch(folders *scratch.Folders) { m.scratch = folders }

type SummaryPorts struct {
	SessionStore    Sessions
	TranscriptStore Transcript
	EvidenceStore   Evidence
	Tasks           TaskReader
	Limits          SummaryLimits
	Decisions       SummaryDecisions
	Verification    SummaryVerification
	Resources       SummaryResources
	Delivery        SummaryDelivery
	Cards           ParentCards
	Digests         *Digests
	InspectChanges  func(context.Context, *api.WorkerTask, []projectroot.RootRef) ([]string, error)
	InspectEntries  func(context.Context, *api.WorkerTask, []projectroot.RootRef) ([]workercompletion.ChangedEntry, error)
	OverlayStatus   func(context.Context, api.WorkerSummaryStatus, *api.WorkerTask) api.WorkerSummaryStatus
	OverlayPending  func(context.Context, *api.WorkerTask) bool
}

func NewSummaries(p SummaryPorts) *Summaries {
	return &Summaries{sessionStore: p.SessionStore, transcriptStore: p.TranscriptStore, evidenceStore: p.EvidenceStore, tasks: p.Tasks, limits: p.Limits, decisions: p.Decisions, verification: p.Verification, resources: p.Resources, delivery: p.Delivery, cards: p.Cards, digests: p.Digests, inspectChanges: p.InspectChanges, inspectEntries: p.InspectEntries, overlayStatus: p.OverlayStatus, overlayPending: p.OverlayPending}
}

// SetProgramsLeft supplies the durable record of the programs in a worker's folder.
func (m *Summaries) SetProgramsLeft(left func(task *api.WorkerTask) bool) { m.programsLeft = left }

// SetHoldBranch holds a worker's folder when a round ends with programs still running.
func (m *Summaries) SetHoldBranch(hold func(branchRoot string)) { m.holdBranch = hold }

func (m *Summaries) SetTasks(p TaskReader)           { m.tasks = p }
func (m *Summaries) SetDecisions(p SummaryDecisions) { m.decisions = p }
func (m *Summaries) SetGrounding(p GroundingReset)   { m.grounding = p }
func (m *Summaries) SetEvaluation(check workercompletion.WorkspaceChangeChecker, hints *guidance.HintConfig, pipeline *oar.GuardPipeline) {
	m.workspaceCheck = check
	m.workflowHints = hints
	m.oarPipeline = pipeline
}
