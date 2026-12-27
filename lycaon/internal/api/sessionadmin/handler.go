package sessionadmin

import (
	"sync"

	"github.com/lycaon/lycaon/internal/api/gitadmin"
	"github.com/lycaon/lycaon/internal/api/httpio"
	"github.com/lycaon/lycaon/internal/api/promptadmin"
	"github.com/lycaon/lycaon/internal/api/requestscope"
	"github.com/lycaon/lycaon/internal/api/sessionview"
	"github.com/lycaon/lycaon/internal/api/sourceapi"
	"github.com/lycaon/lycaon/internal/api/taskgroup"
	"github.com/lycaon/lycaon/internal/browser/preview"
	"github.com/lycaon/lycaon/internal/events"
	"github.com/lycaon/lycaon/internal/hitl"
	"github.com/lycaon/lycaon/internal/invocation"
	"github.com/lycaon/lycaon/internal/llm"
	"github.com/lycaon/lycaon/internal/progress"
	"github.com/lycaon/lycaon/internal/project"
	"github.com/lycaon/lycaon/internal/pythonevidence"
	"github.com/lycaon/lycaon/internal/rules"
	"github.com/lycaon/lycaon/internal/session"
	sessionstore "github.com/lycaon/lycaon/internal/session/store"
	"github.com/lycaon/lycaon/internal/settings"
	"github.com/lycaon/lycaon/internal/worker"
	"github.com/lycaon/lycaon/internal/workerrecords"
	"github.com/lycaon/lycaon/internal/workerworkspace"
	"github.com/lycaon/lycaon/internal/workflow"
)

type Deps struct {
	Branches         worker.WorkerBranches
	Checkpoints      hitl.CheckpointManager
	EventPublisher   *events.Publisher
	Events           events.ReplayHub
	Invocations      invocation.Recorder
	LLMService       *llm.Service
	Preview          *preview.Controller
	ProgressStore    progress.Store
	Projects         project.Registry
	ProjectRules     *rules.ProjectRulesOverlay
	Store            *sessionstore.Repositories
	Sessions         *session.Host
	Tasks            worker.WorkerTasks
	WorkerWorkspaces *workerworkspace.Service
	Workflows        *workflow.RunManager
	Settings         *settings.Service
	Sources          *sourceapi.Handler
	SessionView      *sessionview.Projector
	Git              *gitadmin.Handler
	Prompt           *promptadmin.Handler
	PythonEvidence   PythonEvidenceReader
	PythonReceipts   pythonevidence.ReceiptReader
}

type Handler struct {
	Bootstrap        *Bootstrap
	Lifecycle        *Lifecycle
	Navigation       *Navigation
	Recovery         *Recovery
	Rewind           *Rewind
	Transcript       *Transcript
	WorkerWorkspaces *WorkerWorkspaces
}

type Bootstrap struct {
	Checkpoints    hitl.CheckpointManager
	EventPublisher *events.Publisher
	Events         events.ReplayHub
	Preview        *preview.Controller
	ProgressStore  progress.Store
	SessionView    *sessionview.Projector
	Sessions       *session.Host
	SessionStore   requestscope.Sessions
	Tasks          worker.WorkerTasks
	responses      *httpio.Responder
}

type Lifecycle struct {
	Events          events.ReplayHub
	Git             *gitadmin.Handler
	LLMService      *llm.Service
	ProjectRules    *rules.ProjectRulesOverlay
	Projects        project.Registry
	Prompt          *promptadmin.Queue
	SessionView     *sessionview.Projector
	Sessions        *session.Host
	Settings        *settings.Service
	SessionStore    sessionstore.SessionRepository
	TranscriptStore sessionstore.TranscriptRepository
	Workflows       *workflow.RunManager
	background      *taskgroup.Group
	// databaseOperations holds each databaseOperation that runs or was checked.
	databaseOperations sync.Map
	responses          *httpio.Responder
	sourceWatch        *sourceapi.Watch
	sourceWorkspace    *sourceapi.Workspace
}

type Navigation struct {
	Branches         worker.WorkerBranches
	Records          *workerrecords.Store
	Sessions         *session.Host
	SessionStore     requestscope.Sessions
	Tasks            worker.WorkerTasks
	WorkerWorkspaces *workerworkspace.Service
	responses        *httpio.Responder
	sourceWorkspace  *sourceapi.Workspace
}

type Recovery struct {
	Sessions  *session.Host
	responses *httpio.Responder
}

type Rewind struct {
	Sessions  *session.Host
	responses *httpio.Responder
}

type Transcript struct {
	Events          events.ReplayHub
	Invocations     invocation.Recorder
	Projects        project.Registry
	PythonEvidence  PythonEvidenceReader
	PythonReceipts  pythonevidence.ReceiptReader
	Sessions        *session.Host
	SessionStore    sessionstore.SessionRepository
	TranscriptStore sessionstore.TranscriptRepository
	responses       *httpio.Responder
}

func New(responses *httpio.Responder, background *taskgroup.Group, deps Deps) Handler {
	httpio.RequireDependencies("sessionadmin",
		httpio.Required{Name: "Invocations", Present: deps.Invocations != nil},
		httpio.Required{Name: "Projects", Present: deps.Projects != nil},
		httpio.Required{Name: "Sessions", Present: deps.Sessions != nil},
		httpio.Required{Name: "Store.Sessions", Present: deps.Store != nil && deps.Store.Sessions != nil},
		httpio.Required{Name: "Store.Transcript", Present: deps.Store != nil && deps.Store.Transcript != nil},
		httpio.Required{Name: "Branches", Present: deps.Branches != nil},
		httpio.Required{Name: "Workflows", Present: deps.Workflows != nil},
	)
	h := Handler{}
	h.Bootstrap = &Bootstrap{Checkpoints: deps.Checkpoints, EventPublisher: deps.EventPublisher, Events: deps.Events, Preview: deps.Preview, ProgressStore: deps.ProgressStore, SessionView: deps.SessionView, Sessions: deps.Sessions, SessionStore: deps.Store.Sessions, Tasks: deps.Tasks, responses: responses}
	h.Lifecycle = &Lifecycle{Events: deps.Events, Git: deps.Git, LLMService: deps.LLMService, ProjectRules: deps.ProjectRules, Projects: deps.Projects, Prompt: deps.Prompt.Queue, SessionView: deps.SessionView, Sessions: deps.Sessions, Settings: deps.Settings, SessionStore: deps.Store.Sessions, TranscriptStore: deps.Store.Transcript, Workflows: deps.Workflows, background: background, responses: responses, sourceWatch: deps.Sources.Watch, sourceWorkspace: deps.Sources.Workspace}
	var navRecords *workerrecords.Store
	if deps.Store != nil && deps.Store.DB() != nil {
		navRecords = workerrecords.New(deps.Store.DB())
	}
	h.Navigation = &Navigation{Branches: deps.Branches, Records: navRecords, Sessions: deps.Sessions, SessionStore: deps.Store.Sessions, Tasks: deps.Tasks, WorkerWorkspaces: deps.WorkerWorkspaces, responses: responses, sourceWorkspace: deps.Sources.Workspace}
	h.Recovery = &Recovery{Sessions: deps.Sessions, responses: responses}
	h.Rewind = &Rewind{Sessions: deps.Sessions, responses: responses}
	h.Transcript = &Transcript{Events: deps.Events, Invocations: deps.Invocations, Projects: deps.Projects, PythonEvidence: deps.PythonEvidence, PythonReceipts: deps.PythonReceipts, Sessions: deps.Sessions, SessionStore: deps.Store.Sessions, TranscriptStore: deps.Store.Transcript, responses: responses}
	h.WorkerWorkspaces = &WorkerWorkspaces{SessionStore: deps.Store.Sessions, Workspaces: deps.WorkerWorkspaces, responses: responses}
	return h
}
