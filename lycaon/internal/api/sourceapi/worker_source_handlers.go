package sourceapi

import (
	"context"
	"errors"
	"net/http"
	"strconv"
	"strings"

	"github.com/lycaon/lycaon/internal/api/httpio"
	"github.com/lycaon/lycaon/internal/api/requestscope"
	"github.com/lycaon/lycaon/internal/api/workersource"
	"github.com/lycaon/lycaon/internal/project"
	"github.com/lycaon/lycaon/internal/projectsource"
	"github.com/lycaon/lycaon/internal/sourceworkspace"
	wire "github.com/lycaon/lycaon/pkg/api"
)

// sourceReadSelector reads the worker selector and refuses the source-read
// addresses a worker workspace cannot combine with.
func sourceReadSelector(r *http.Request, includeDeleted bool) (workersource.Selector, *workersource.Invalid) {
	q := r.URL.Query()
	sel, invalid := workersource.QuerySelector(q)
	if invalid != nil || !sel.Selected() {
		return sel, invalid
	}
	var conflict string
	switch {
	case strings.TrimSpace(q.Get("file_id")) != "":
		conflict = "file_id"
	case len(q["worktree_id"]) > 0:
		conflict = "worktree_id"
	case q.Has("worktree"):
		conflict = "worktree"
	case includeDeleted:
		conflict = "include_deleted"
	default:
		return sel, nil
	}
	return workersource.Selector{}, &workersource.Invalid{Field: conflict, Reason: "cannot be combined with workspace_key"}
}

func (s *Workspace) handleGetWorkerSource(
	w http.ResponseWriter,
	r *http.Request,
	p *project.Project,
	sel workersource.Selector,
	req projectsource.SourceReadRequest,
) {
	scope, err := workersource.Open(r.Context(), s.WorkerWorkspaces, requestscope.Caller(r), p,
		r.URL.Query().Get("session_id"), sel, req.RootID)
	if err != nil {
		s.writeWorkerSourceError(w, r, err)
		return
	}
	defer scope.Release()
	observation, err := projectsource.ObserveProjectSource(scope.Project, req)
	if err != nil {
		s.writeSourceReadError(w, r, err)
		return
	}
	if err := scope.Revalidate(); err != nil {
		s.writeWorkerSourceError(w, r, err)
		return
	}
	result, err := observation.Project()
	if err != nil {
		s.writeSourceReadError(w, r, err)
		return
	}
	result.Writable = false
	workspaceID := sourceworkspace.ID(p.ID, scope.RootMap())
	if workspaceID == "" {
		workspaceID = p.WorkspaceID()
	}
	dto := ToProjectSourceReadDTO(result, workspaceID, wire.SourceWorkspaceKindWorker)
	dto.WorkspaceKey = sel.WorkspaceKey
	dto.Incarnation = scope.Incarnation()
	dto.Writable = false
	httpio.WriteJSON(w, http.StatusOK, dto)
}

func (s *Workspace) handleGetWorkerSourceRaw(
	w http.ResponseWriter,
	r *http.Request,
	p *project.Project,
	sel workersource.Selector,
) {
	q := r.URL.Query()
	req := projectsource.SourceReadRequest{
		Path:   strings.TrimSpace(q.Get("path")),
		RootID: strings.TrimSpace(q.Get("root_id")),
	}
	scope, err := workersource.Open(r.Context(), s.WorkerWorkspaces, requestscope.Caller(r), p,
		q.Get("session_id"), sel, req.RootID)
	if err != nil {
		s.writeWorkerSourceError(w, r, err)
		return
	}
	defer scope.Release()
	result, err := projectsource.ReadProjectSourceRaw(scope.Project, req)
	if err != nil {
		s.writeSourceReadError(w, r, err)
		return
	}
	if err := scope.Revalidate(); err != nil {
		s.writeWorkerSourceError(w, r, err)
		return
	}
	w.Header().Set("Content-Type", result.ContentType)
	w.Header().Set("Content-Length", strconv.Itoa(len(result.Bytes)))
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("Content-Security-Policy", "sandbox; default-src 'none'; style-src 'unsafe-inline'; img-src data:")
	w.WriteHeader(http.StatusOK)
	// #nosec G705 -- sniffed image bytes; sandbox CSP disables active SVG content.
	_, _ = w.Write(result.Bytes)
}

func (s *Workspace) handleBrowseWorkerSource(
	w http.ResponseWriter,
	r *http.Request,
	p *project.Project,
	sel workersource.Selector,
) {
	q := r.URL.Query()
	rootID := strings.TrimSpace(q.Get("root_id"))
	scope, err := workersource.Open(r.Context(), s.WorkerWorkspaces, requestscope.Caller(r), p, q.Get("session_id"), sel, rootID)
	if err != nil {
		s.writeWorkerSourceError(w, r, err)
		return
	}
	defer scope.Release()

	listing, err := projectsource.BrowseProjectSource(scope.Project, rootID, q.Get("dir"))
	if err != nil {
		s.writeSourceReadError(w, r, err)
		return
	}
	if err := scope.Revalidate(); err != nil {
		s.writeWorkerSourceError(w, r, err)
		return
	}
	httpio.WriteJSON(w, http.StatusOK, toSourceDirListingDTO(listing))
}

// writeWorkerSourceError answers a worker workspace fault, or a source read
// error raised while narrowing the workspace.
func (s *Workspace) writeWorkerSourceError(w http.ResponseWriter, r *http.Request, err error) {
	if failure, ok := workersource.FailureFor(err); ok {
		s.responses.FailDetails(w, failure.Code, failure.Details, failure.Message)
		return
	}
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		s.responses.Fail(w, wire.ApiErrorCodeSourceUnavailable, "worker workspace read canceled")
		return
	}
	s.writeSourceReadError(w, r, err)
}
