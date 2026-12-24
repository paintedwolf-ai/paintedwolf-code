package api

import (
	"context"
	"net/http"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/lycaon/lycaon/internal/agentpresence"
	"github.com/lycaon/lycaon/internal/api/gitadmin"
	"github.com/lycaon/lycaon/internal/api/httpio"
	"github.com/lycaon/lycaon/internal/api/scanadmin"
	"github.com/lycaon/lycaon/internal/api/sessionadmin"
	"github.com/lycaon/lycaon/internal/attention"
	"github.com/lycaon/lycaon/internal/board"
	"github.com/lycaon/lycaon/internal/browser/preview"
	"github.com/lycaon/lycaon/internal/cost"
	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/editordoc"
	"github.com/lycaon/lycaon/internal/events"
	"github.com/lycaon/lycaon/internal/extensionstate"
	"github.com/lycaon/lycaon/internal/harnessfixture"
	"github.com/lycaon/lycaon/internal/hitl"
	"github.com/lycaon/lycaon/internal/hostidentity"
	"github.com/lycaon/lycaon/internal/hostresources"
	"github.com/lycaon/lycaon/internal/llm"
	"github.com/lycaon/lycaon/internal/localdata"
	"github.com/lycaon/lycaon/internal/preflight"
	"github.com/lycaon/lycaon/internal/progress"
	"github.com/lycaon/lycaon/internal/project"
	"github.com/lycaon/lycaon/internal/projectliveness"
	"github.com/lycaon/lycaon/internal/promptattach"
	scancadence "github.com/lycaon/lycaon/internal/scan/cadence"
	"github.com/lycaon/lycaon/internal/session"
	"github.com/lycaon/lycaon/internal/session/decisions"
	sessionstore "github.com/lycaon/lycaon/internal/session/store"
	"github.com/lycaon/lycaon/internal/settings"
	"github.com/lycaon/lycaon/internal/sourceledger"
	"github.com/lycaon/lycaon/internal/visual"
	"github.com/lycaon/lycaon/internal/watch"
	"github.com/lycaon/lycaon/internal/webindex"
	"github.com/lycaon/lycaon/internal/worker"
	"github.com/lycaon/lycaon/internal/workerops"
	"github.com/lycaon/lycaon/internal/workerrecords"
	"github.com/lycaon/lycaon/internal/workflow"
)

type Activity struct {
	sessions               *session.Host
	attachmentCaps         promptattach.Caps
	ShuttingDown           func() <-chan struct{}
	editorClients          *editordoc.ClientLiveness
	agentPresence          *agentpresence.Tracker
	attention              *attention.Source
	costTracker            cost.CostTracker
	dataDir                string
	events                 events.ReplayHub
	eventHeartbeatInterval time.Duration
	healthPayload          func() healthResponse
	hostIdentity           hostidentity.Identity
	hostResources          *hostresources.Service
	preflightEnv           preflight.Env
	projectLiveness        *projectliveness.Tracker
	projectRegistry        project.Registry
	responses              *httpio.Responder
	scheduleSourceWatch    func(context.Context, string)
	sessionStore           sessionstore.SessionRepository
	settingsSvc            *settings.Service
}

type Artifacts struct {
	projectRegistry project.Registry
	pythonEvidence  sessionadmin.PythonEvidenceReader
	responses       *httpio.Responder
	sessionStore    sessionstore.SessionRepository
	transcriptStore sessionstore.TranscriptRepository
	visualStore     visual.Store
}

type Conversation struct {
	transcriptStore sessionstore.TranscriptRepository
	ShuttingDown    func() <-chan struct{}
	preview         *preview.Controller
	progressStore   progress.Store
	responses       *httpio.Responder
	sessionStore    sessionstore.SessionRepository
	sessions        *session.Host
}

type Findings struct {
	Scan            *scanadmin.Handler
	projectRegistry project.Registry
	responses       *httpio.Responder
	findingIgnores  *scancadence.IgnoreService
}

type HarnessControl struct {
	HarnessPreparation *HarnessPreparation
	HarnessProviders   *HarnessProviders
	Workflow           *workflow.RunManager
	checkpoints        hitl.CheckpointManager
	eventPublisher     *events.Publisher
	harness            *harnessServices
	manualLLM          *llm.ManualProvider
	requireClientAuth  func(http.Handler) http.Handler
	responses          *httpio.Responder
	router             chi.Router
	sessionStore       sessionstore.SessionRepository
	transcriptStore    sessionstore.TranscriptRepository
	sessions           *session.Host
	visualStore        visual.Store
}

type HarnessPreparation struct {
	branches        *worker.BranchService
	turnsStore      sessionstore.TurnRepository
	Workflow        *workflow.RunManager
	dataDir         string
	database        db.Handle
	harness         *harnessServices
	harnessWorkers  *harnessfixture.Workers
	llmSvc          *llm.Service
	projectRegistry project.Registry
	responses       *httpio.Responder
	sessionStore    sessionstore.SessionRepository
	evidenceStore   sessionstore.EvidenceRepository
	transcriptStore sessionstore.TranscriptRepository
	sessions        *session.Host
	workers         worker.WorkerQueue
	tasks           worker.WorkerTasks
}

type HarnessProviders struct {
	costTracker cost.CostTracker
	llmSvc      *llm.Service
	responses   *httpio.Responder
}

type LocalData struct {
	branches         *worker.BranchService
	extensionOwner   *extensionstate.Owner
	dataDir          string
	localData        *localdata.Registry
	responses        *httpio.Responder
	sessions         *session.Host
	sourceLedger     *sourceledger.Store
	webIndex         *webindex.Store
	workerBranchRoot string
	workers          worker.WorkerQueue
}

type Storage struct {
	dataDir            string
	database           db.Handle
	markRestorePending func()
	recovery           *recoveryState
	responses          *httpio.Responder
	storePath          string
}

type Watches struct {
	projectRegistry project.Registry
	responses       *httpio.Responder
	sessionStore    sessionstore.SessionRepository
	watches         *watch.Store
}

type Workers struct {
	Git             *gitadmin.Handler
	board           *board.SnapshotBuilder
	database        db.Handle
	projectRegistry project.Registry
	responses       *httpio.Responder
	sessionStore    sessionstore.SessionRepository
	workerCancel    *worker.CancelService
	workerOps       *workerops.Service
	tasks           worker.WorkerTasks
}

func composeDomains(s *Server, deps Dependencies) {
	s.Routes.Activity = &Activity{sessions: s.sessions, attachmentCaps: s.Admin.Prompt.Submission.Caps, ShuttingDown: s.ShuttingDown, editorClients: s.Sources.Editor.EditorClients, agentPresence: deps.Source.AgentPresence, attention: deps.Host.Attention, costTracker: deps.Providers.CostTracker, dataDir: s.dataDir, events: s.events, eventHeartbeatInterval: deps.Host.EventHeartbeatInterval, healthPayload: s.healthPayload, hostIdentity: deps.Host.HostIdentity, hostResources: deps.Host.HostResources, preflightEnv: deps.Host.PreflightEnv, projectLiveness: deps.Source.ProjectLiveness, projectRegistry: deps.Core.Projects, responses: &s.responses, scheduleSourceWatch: s.Sources.Watch.ScheduleSourceWatch, sessionStore: deps.Core.Store.Sessions, settingsSvc: deps.Core.Settings}
	s.Routes.Artifacts = &Artifacts{projectRegistry: deps.Core.Projects, pythonEvidence: deps.Core.PythonEvidence, responses: &s.responses, sessionStore: deps.Core.Store.Sessions, transcriptStore: deps.Core.Store.Transcript, visualStore: deps.Source.VisualStore}
	s.Routes.Conversation = &Conversation{ShuttingDown: s.ShuttingDown, preview: deps.Host.Preview, progressStore: deps.Source.ProgressStore, responses: &s.responses, sessionStore: deps.Core.Store.Sessions, transcriptStore: deps.Core.Store.Transcript, sessions: s.sessions}
	var findingIgnores *scancadence.IgnoreService
	if deps.Scans.ScanCadence != nil {
		findingIgnores = deps.Scans.ScanCadence.Ignores
	}
	s.Routes.Findings = &Findings{Scan: &s.Admin.Scan, projectRegistry: deps.Core.Projects, responses: &s.responses, findingIgnores: findingIgnores}
	s.Routes.HarnessControl = &HarnessControl{Workflow: deps.Workflow.Workflows, checkpoints: deps.Approvals.Checkpoints, eventPublisher: s.eventPublisher, harness: &s.harness, manualLLM: deps.Harness.ManualLLM, requireClientAuth: s.requireClientAuth, responses: &s.responses, router: s.router, sessionStore: deps.Core.Store.Sessions, transcriptStore: deps.Core.Store.Transcript, sessions: s.sessions, visualStore: deps.Source.VisualStore}
	s.Routes.HarnessPreparation = &HarnessPreparation{branches: deps.Workflow.Branches, Workflow: deps.Workflow.Workflows, dataDir: s.dataDir, database: deps.Core.Database, harness: &s.harness, harnessWorkers: deps.Harness.HarnessWorkers, llmSvc: deps.Providers.LLM, projectRegistry: deps.Core.Projects, responses: &s.responses, sessionStore: deps.Core.Store.Sessions, turnsStore: deps.Core.Store.Turns, evidenceStore: deps.Core.Store.Evidence, transcriptStore: deps.Core.Store.Transcript, sessions: s.sessions, workers: deps.Workflow.Workers, tasks: deps.Workflow.Tasks}
	s.Routes.HarnessProviders = &HarnessProviders{costTracker: deps.Providers.CostTracker, llmSvc: deps.Providers.LLM, responses: &s.responses}
	s.Routes.LocalData = &LocalData{branches: deps.Workflow.Branches, extensionOwner: s.Admin.Extensions.Mutations.Owner, dataDir: s.dataDir, responses: &s.responses, sessions: s.sessions, sourceLedger: s.Sources.Workspace.SourceLedger, webIndex: deps.External.WebIndex, workerBranchRoot: s.workerBranchRoot, workers: deps.Workflow.Workers}
	s.Routes.Storage = &Storage{dataDir: s.dataDir, database: deps.Core.Database, markRestorePending: s.markRestorePending, recovery: s.recovery, responses: &s.responses, storePath: s.storePath}
	s.Routes.Watches = &Watches{projectRegistry: deps.Core.Projects, responses: &s.responses, sessionStore: deps.Core.Store.Sessions, watches: s.watches}
	s.Routes.Workers = &Workers{Git: &s.Admin.Git, board: deps.Workflow.Board, database: deps.Core.Database, projectRegistry: deps.Core.Projects, responses: &s.responses, sessionStore: deps.Core.Store.Sessions, workerCancel: deps.Workflow.WorkerCancel, workerOps: buildWorkerOps(deps), tasks: deps.Workflow.Tasks}
	s.Routes.HarnessControl.HarnessPreparation = s.Routes.HarnessPreparation
	s.Routes.HarnessControl.HarnessProviders = s.Routes.HarnessProviders
}

func buildWorkerOps(deps Dependencies) *workerops.Service {
	if deps.Core.Database == nil {
		return nil
	}
	return &workerops.Service{Reader: workerops.NewReader(
		workerrecords.New(deps.Core.Database), deps.Workflow.Tasks,
		decisions.NewSQL(deps.Core.Database), deps.Workflow.Branches, deps.Approvals.Checkpoints,
	)}
}
