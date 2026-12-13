package api

import (
	"context"
	"net/http"
	"os"
	"strings"
	"sync/atomic"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/go-chi/chi/v5/middleware"
	"github.com/go-chi/cors"
	"github.com/lycaon/lycaon/internal/api/capabilityadmin"
	"github.com/lycaon/lycaon/internal/api/extensionadmin"
	"github.com/lycaon/lycaon/internal/api/gitadmin"
	"github.com/lycaon/lycaon/internal/api/historyadmin"
	"github.com/lycaon/lycaon/internal/api/homestartadmin"
	"github.com/lycaon/lycaon/internal/api/httpio"
	"github.com/lycaon/lycaon/internal/api/mcpadmin"
	"github.com/lycaon/lycaon/internal/api/modeladmin"
	"github.com/lycaon/lycaon/internal/api/projectadmin"
	"github.com/lycaon/lycaon/internal/api/promptadmin"
	"github.com/lycaon/lycaon/internal/api/requestscope"
	"github.com/lycaon/lycaon/internal/api/researchadmin"
	"github.com/lycaon/lycaon/internal/api/scanadmin"
	"github.com/lycaon/lycaon/internal/api/searchadmin"
	"github.com/lycaon/lycaon/internal/api/sessionadmin"
	"github.com/lycaon/lycaon/internal/api/sessionview"
	"github.com/lycaon/lycaon/internal/api/settingsadmin"
	"github.com/lycaon/lycaon/internal/api/sourceapi"
	"github.com/lycaon/lycaon/internal/api/taskgroup"
	"github.com/lycaon/lycaon/internal/api/workflowadmin"
	"github.com/lycaon/lycaon/internal/descriptors"
	"github.com/lycaon/lycaon/internal/events"
	"github.com/lycaon/lycaon/internal/filebriefing"
	"github.com/lycaon/lycaon/internal/observability"
	"github.com/lycaon/lycaon/internal/people/peoplestore"
	"github.com/lycaon/lycaon/internal/people/personactions"
	"github.com/lycaon/lycaon/internal/repoinfo"
	"github.com/lycaon/lycaon/internal/session"
	sessionstore "github.com/lycaon/lycaon/internal/session/store"
	"github.com/lycaon/lycaon/internal/watch"
	wire "github.com/lycaon/lycaon/pkg/api"
)

type administrativeHandlers struct {
	Extensions    extensionadmin.Handler
	Scan          scanadmin.Handler
	Settings      settingsadmin.Handler
	Capabilities  capabilityadmin.Handler
	Prompt        promptadmin.Handler
	Project       projectadmin.Handler
	Workflow      workflowadmin.Handler
	SessionAdmin  sessionadmin.Handler
	SessionView   sessionview.Projector
	Git           gitadmin.Handler
	HomeStart     *homestartadmin.Handler
	mcpAdmin      *mcpadmin.Handler
	researchAdmin *researchadmin.Handler
	Models        *modeladmin.Handler
	historyAdmin  *historyadmin.Handler
}

type routeHandlers struct {
	Activity           *Activity
	Artifacts          *Artifacts
	Conversation       *Conversation
	Findings           *Findings
	HarnessControl     *HarnessControl
	HarnessPreparation *HarnessPreparation
	HarnessProviders   *HarnessProviders
	LocalData          *LocalData
	Storage            *Storage
	Watches            *Watches
	Workers            *Workers
}

type Server struct {
	activeStreams descriptors.Streams
	Admin         administrativeHandlers
	Routes        routeHandlers

	Sources        sourceapi.Handler
	router         chi.Router
	background     taskgroup.Group
	responses      httpio.Responder
	apiToken       string
	rateLimits     *rateLimitState
	recovery       *recoveryState
	restorePending atomic.Bool
	Search         searchadmin.Handler
	sessionStore   sessionstore.SessionRepository
	peopleStore    *peoplestore.Store
	personActions  *personactions.Store
	sessions       *session.Host
	watches        *watch.Store
	fileBriefings  *filebriefing.Service
	repoProvider   repoinfo.Provider
	events         events.ReplayHub
	eventPublisher *events.Publisher
	eventOutbox    interface {
		Wait(context.Context) error
		Epoch() uint64
		Busy() bool
	}
	presence *events.Presence
	harness  harnessServices
	// releaseCatalogAttachments withdraws this host's registry from the source catalog.
	releaseCatalogAttachments func()
	storagePaths
	health
}

// storagePaths names host-managed durable storage.
type storagePaths struct {
	dataDir          string
	storePath        string
	workerBranchRoot string
}

// health is the boot metadata GET /health reports.
type health struct {
	storeRevision      uint64
	previousAppVersion string
	minDenVersion      string
}

func (s *Server) setupMiddleware() {
	s.router.Use(middleware.RequestID)
	s.router.Use(observability.PerformanceHTTPMiddleware())
	s.router.Use(observability.HTTPDebugMiddleware(observability.HTTPBodyCapturePolicy{
		CredentialRequest: requestBodyCarriesCredential,
		WithholdResponse:  responseBodyMustBeWithheld,
	}))
	// Suppressed in tests; targets interactive terminals.
	if os.Getenv("LYCAON_TEST") != "1" {
		s.router.Use(requestLogger())
	}
	s.router.Use(cors.Handler(corsOptions()))
	s.router.Use(s.recoverHTTPPanics)
}

// rejectEmptyPathSegments rejects ambiguous route parameters.
func (s *Server) rejectEmptyPathSegments(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.Contains(r.URL.Path, "//") {
			s.responses.Fail(w, wire.ApiErrorCodeInvalidRequest, "url path contains empty segment")
			return
		}
		next.ServeHTTP(w, r)
	})
}

// markUserPresence treats mutating requests as user activity.
func (s *Server) markUserPresence(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.Method {
		case http.MethodGet, http.MethodHead, http.MethodOptions:
		default:
			s.presence.MarkUserAction()
		}
		next.ServeHTTP(w, r)
	})
}

func (s *Server) boundedControlRead(r *http.Request) bool {
	if r.Method != http.MethodGet {
		return false
	}
	route := s.router.Find(chi.NewRouteContext(), r.Method, r.URL.Path)
	switch route {
	case operationGetHost.Path, operationGetApprovalsSettings.Path, operationGetChatVault.Path:
		return true
	default:
		return false
	}
}
func (s *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if descriptors.IsControl(r.Context()) {
		w.Header().Set("Connection", "close")
		r.Close = true
		// Only authenticated, bounded reads can spend the provisional slot.
		// Every other path, including harness and public health routes, must wait
		// for ordinary capacity. Authenticate before exposing the capacity state.
		if !s.boundedControlRead(r) {
			s.requireClientAuth(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Retry-After", "1")
				s.responses.Fail(w, wire.ApiErrorCodeRateLimited, "engine capacity temporarily unavailable")
			})).ServeHTTP(w, r)
			return
		}
		deadline := time.Now().Add(5 * time.Second)
		ctx, cancel := context.WithDeadline(r.Context(), deadline)
		defer cancel()
		r = r.WithContext(ctx)
		_ = http.NewResponseController(w).SetWriteDeadline(deadline)
	}
	if r.URL.Path != "/health" && s.Routes.Storage.failure() != nil {
		s.responses.Fail(w, wire.ApiErrorCodeStoreIncompatible, "History storage failed its integrity check; the engine is stopping for recovery.")
		return
	}
	s.router.ServeHTTP(w, r)
}

func (s *Server) rejectRestorePending(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if s.restorePending.Load() {
			s.responses.Fail(w, wire.ApiErrorCodeBackupRestorePending,
				"restore is staged; restart before making another request")
			return
		}
		next.ServeHTTP(w, r)
	})
}

func (s *Server) markRestorePending() {
	s.restorePending.Store(true)
}

func (s *Server) handleGetSession(w http.ResponseWriter, r *http.Request) {
	id := chi.URLParam(r, "id")
	sess, ok := requestscope.Session(s.sessionStore, &s.responses, w, r, id)
	if !ok {
		return
	}
	s.Admin.SessionView.HydrateSessionWorkspace(r.Context(), sess)
	s.Admin.SessionView.EnrichSession(r.Context(), sess)
	httpio.WriteJSON(w, http.StatusOK, sess)
}

// OperationSpec describes one generated HTTP operation for security suite coverage.
type OperationSpec struct {
	ID     string
	Method string
	Path   string
}

// OperationCatalog returns every generated API operation in catalog order.
func OperationCatalog() []OperationSpec {
	out := make([]OperationSpec, len(allGeneratedOperations))
	for i, op := range allGeneratedOperations {
		out[i] = OperationSpec{ID: op.ID, Method: op.Method, Path: op.Path}
	}
	return out
}
