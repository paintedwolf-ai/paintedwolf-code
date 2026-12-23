package editoradmin

import (
	"context"

	"github.com/lycaon/lycaon/internal/api/httpio"
	"github.com/lycaon/lycaon/internal/api/requestscope"
	"github.com/lycaon/lycaon/internal/api/taskgroup"
	"github.com/lycaon/lycaon/internal/editordoc"
	"github.com/lycaon/lycaon/internal/events"
	"github.com/lycaon/lycaon/internal/project"
	"github.com/lycaon/lycaon/internal/secretcap"
	"github.com/lycaon/lycaon/internal/secretspan"
	"github.com/lycaon/lycaon/internal/sourceledger"
	"github.com/lycaon/lycaon/internal/viewstate"
	wire "github.com/lycaon/lycaon/pkg/api"
)

type Dependencies struct {
	EditorClients    *editordoc.ClientLiveness
	ProjectViews     *viewstate.Service
	EditorDocuments  *editordoc.Service
	Events           events.ReplayHub
	ManagedSecrets   *secretcap.Service
	MutationGate     *project.MutationGate
	ProjectRegistry  project.Registry
	SecretSpans      *secretspan.Screener
	SessionStore     requestscope.Sessions
	SourceLedger     *sourceledger.Store
	TryRunPromotion  func(context.Context, string)
	OnDocumentOpened func(context.Context, *project.Project)
}
type Handler struct {
	EditorClients    *editordoc.ClientLiveness
	ProjectViews     *viewstate.Service
	EditorDocuments  *editordoc.Service
	Events           events.ReplayHub
	ManagedSecrets   *secretcap.Service
	MutationGate     *project.MutationGate
	ProjectRegistry  project.Registry
	SecretSpans      *secretspan.Screener
	SessionStore     requestscope.Sessions
	SourceLedger     *sourceledger.Store
	TryRunPromotion  func(context.Context, string)
	OnDocumentOpened func(context.Context, *project.Project)
	// OnViewReplaced runs after a window reports what it shows.
	OnViewReplaced func(context.Context)
	editorScreens  editorScreenMemo
	background     *taskgroup.Group
	responses      *httpio.Responder
}

func New(responses *httpio.Responder, background *taskgroup.Group, deps Dependencies) *Handler {
	return &Handler{EditorClients: deps.EditorClients, EditorDocuments: deps.EditorDocuments, ProjectViews: deps.ProjectViews, Events: deps.Events, ManagedSecrets: deps.ManagedSecrets, MutationGate: deps.MutationGate, ProjectRegistry: deps.ProjectRegistry, SecretSpans: deps.SecretSpans, SessionStore: deps.SessionStore, SourceLedger: deps.SourceLedger, TryRunPromotion: deps.TryRunPromotion, OnDocumentOpened: deps.OnDocumentOpened, responses: responses, background: background}
}
func (s *Handler) EditorScreen(documentID, digest string) (*wire.SecretScreen, bool) {
	return s.editorScreens.get(documentID, digest)
}
