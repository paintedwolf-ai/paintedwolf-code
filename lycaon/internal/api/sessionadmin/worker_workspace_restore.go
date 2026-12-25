package sessionadmin

import (
	"context"
	"errors"
	"net/http"
	"strings"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	"github.com/lycaon/lycaon/internal/api/httpio"
	"github.com/lycaon/lycaon/internal/api/requestscope"
	"github.com/lycaon/lycaon/internal/api/workersource"
	"github.com/lycaon/lycaon/internal/session/store"
	"github.com/lycaon/lycaon/internal/workerworkspace"
	wire "github.com/lycaon/lycaon/pkg/api"
)

// WorkerWorkspaces serves session-scoped worker workspace actions.
type WorkerWorkspaces struct {
	SessionStore requestscope.Sessions
	Workspaces   *workerworkspace.Service
	responses    *httpio.Responder
}

func (s *WorkerWorkspaces) HandleRestoreWorkerWorkspace(w http.ResponseWriter, r *http.Request) {
	sessionID := strings.TrimSpace(chi.URLParam(r, "id"))
	workspaceKey := strings.TrimSpace(chi.URLParam(r, "workspace_key"))
	if uuid.Validate(workspaceKey) != nil {
		s.responses.InvalidField(w, "workspace_key", "must be a UUID")
		return
	}
	sess, err := s.SessionStore.Get(r.Context(), sessionID)
	if err != nil {
		if errors.Is(err, store.ErrSessionNotFound) {
			s.responses.Fail(w, wire.ApiErrorCodeSessionNotFound, "chat not found")
			return
		}
		s.responses.InternalError(w, r, err)
		return
	}
	if s.Workspaces == nil {
		s.responses.Fail(w, wire.ApiErrorCodeWorkerWorkspaceNotFound, "worker workspace not found")
		return
	}
	resolved, err := s.Workspaces.Resolve(
		r.Context(),
		requestscope.Caller(r),
		sess.ProjectID,
		sessionID,
		workspaceKey,
		"",
		workerworkspace.IntentRestore,
	)
	if err != nil {
		s.writeRestoreError(w, r, err)
		return
	}
	defer resolved.Release()

	res := resolved.Restore
	unavailable := res.UnavailableFiles
	if unavailable == nil {
		unavailable = []string{}
	}
	substituted := res.SubstitutedFiles
	if substituted == nil {
		substituted = []string{}
	}
	httpio.WriteJSON(w, http.StatusOK, wire.RestoreWorkerWorkspaceResponse{
		Descriptor:       workersource.Descriptor(res.Descriptor, nil),
		Restored:         res.Restored,
		Incarnation:      res.Incarnation,
		UnavailableFiles: unavailable,
		SubstitutedFiles: substituted,
	})
}

// HandleGetWorkerJobWorkspace names the worker workspace that holds a job's
// writes, so links that carry only the job can read and list that workspace.
func (s *WorkerWorkspaces) HandleGetWorkerJobWorkspace(w http.ResponseWriter, r *http.Request) {
	sessionID := strings.TrimSpace(chi.URLParam(r, "id"))
	jobID := strings.TrimSpace(chi.URLParam(r, "worker_id"))
	if uuid.Validate(jobID) != nil {
		s.responses.InvalidField(w, "worker_id", "must be a UUID")
		return
	}
	sess, err := s.SessionStore.Get(r.Context(), sessionID)
	if err != nil {
		if errors.Is(err, store.ErrSessionNotFound) {
			s.responses.Fail(w, wire.ApiErrorCodeSessionNotFound, "chat not found")
			return
		}
		s.responses.InternalError(w, r, err)
		return
	}
	if s.Workspaces == nil {
		s.responses.Fail(w, wire.ApiErrorCodeWorkerWorkspaceNotFound, "worker workspace not found")
		return
	}
	desc, err := s.Workspaces.DescriptorForJob(r.Context(), requestscope.Caller(r), sess.ProjectID, sessionID, jobID)
	if err != nil {
		s.writeJobWorkspaceError(w, r, err)
		return
	}
	httpio.WriteJSON(w, http.StatusOK, workersource.Descriptor(desc, nil))
}

// writeJobWorkspaceError maps the faults DescriptorForJob returns: a job
// without its own workspace is not found, and any other fault is transient.
func (s *WorkerWorkspaces) writeJobWorkspaceError(w http.ResponseWriter, r *http.Request, err error) {
	var fault *workerworkspace.Fault
	switch {
	case errors.As(err, &fault) && fault.Kind == workerworkspace.FaultNotFound:
		s.responses.Fail(w, wire.ApiErrorCodeWorkerWorkspaceNotFound, "worker workspace not found")
	case fault != nil, errors.Is(err, context.Canceled), errors.Is(err, context.DeadlineExceeded):
		s.responses.Fail(w, wire.ApiErrorCodeSourceUnavailable, "worker workspace is temporarily unavailable")
	default:
		s.responses.InternalError(w, r, err)
	}
}
func (s *WorkerWorkspaces) writeRestoreError(w http.ResponseWriter, r *http.Request, err error) {
	var fault *workerworkspace.Fault
	if errors.As(err, &fault) {
		switch fault.Kind {
		case workerworkspace.FaultNotFound:
			s.responses.Fail(w, wire.ApiErrorCodeWorkerWorkspaceNotFound, "worker workspace not found")
		case workerworkspace.FaultReplaced:
			s.responses.Fail(w, wire.ApiErrorCodeWorkerWorkspaceReplaced, "worker workspace was replaced")
		case workerworkspace.FaultGone:
			s.responses.Fail(w, wire.ApiErrorCodeWorkerWorkspaceGone, "worker workspace is no longer available")
		case workerworkspace.FaultVolumeUnavailable:
			s.responses.Fail(w, wire.ApiErrorCodeWorkerWorkspaceVolumeUnavailable, "worker workspace volume is not connected")
		case workerworkspace.FaultStorageFull:
			s.responses.Fail(w, wire.ApiErrorCodeWorkerWorkspaceDiskFull, "not enough free space for the worker workspace; free some space and try again")
		default:
			s.responses.Fail(w, wire.ApiErrorCodeSourceUnavailable, "worker workspace is temporarily unavailable")
		}
		return
	}
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		s.responses.Fail(w, wire.ApiErrorCodeSourceUnavailable, "worker workspace restore canceled")
		return
	}
	s.responses.InternalError(w, r, err)
}
