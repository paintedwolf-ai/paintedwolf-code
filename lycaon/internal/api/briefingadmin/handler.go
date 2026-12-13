package briefingadmin

import (
	"github.com/lycaon/lycaon/internal/api/httpio"
	"github.com/lycaon/lycaon/internal/api/requestscope"
	"github.com/lycaon/lycaon/internal/editordoc"
	"github.com/lycaon/lycaon/internal/filebriefing"
	"github.com/lycaon/lycaon/internal/project"
	"github.com/lycaon/lycaon/internal/sourceledger"
	"github.com/lycaon/lycaon/internal/workerworkspace"
)

type Dependencies struct {
	EditorDocuments  *editordoc.Service
	Briefings        Services
	ProjectRegistry  project.Registry
	SessionStore     requestscope.Sessions
	SourceLedger     *sourceledger.Store
	WorkerWorkspaces *workerworkspace.Service
}
type Handler struct {
	EditorDocuments  *editordoc.Service
	FileBriefings    *filebriefing.Service
	ProjectRegistry  project.Registry
	SessionStore     requestscope.Sessions
	SourceLedger     *sourceledger.Store
	WorkerWorkspaces *workerworkspace.Service
	responses        *httpio.Responder
	Engine           *EngineRoutes
}

func New(responses *httpio.Responder, deps Dependencies) *Handler {
	return &Handler{EditorDocuments: deps.EditorDocuments, FileBriefings: deps.Briefings.Files, ProjectRegistry: deps.ProjectRegistry, SessionStore: deps.SessionStore, SourceLedger: deps.SourceLedger, WorkerWorkspaces: deps.WorkerWorkspaces, responses: responses,
		Engine: &EngineRoutes{services: deps.Briefings, projects: deps.ProjectRegistry, sessions: deps.SessionStore, responses: responses}}
}
