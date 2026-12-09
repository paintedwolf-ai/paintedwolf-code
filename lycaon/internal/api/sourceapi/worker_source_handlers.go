package sourceapi

import (
	"context"
	"errors"
	"net/http"
	"strconv"
	"strings"

	"github.com/google/uuid"
	"github.com/lycaon/lycaon/internal/api/httpio"
	"github.com/lycaon/lycaon/internal/api/requestscope"
	"github.com/lycaon/lycaon/internal/project"
	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/projectsource"
	"github.com/lycaon/lycaon/internal/sourceworkspace"
	"github.com/lycaon/lycaon/internal/workerworkspace"
	wire "github.com/lycaon/lycaon/pkg/api"
)

// validateSourceReadSelectors checks worker_id retirement, workspace_key
// formatting, and mutual exclusions against file_id, worktree_id, and
// include_deleted.
func validateSourceReadSelectors(r *http.Request, includeDeleted bool) (workspaceKey, expectedIncarnation, invalidField, invalidReason string) {
	q := r.URL.Query()
	if q.Has("worker_id") {
		return "", "", "worker_id", "worker_id is no longer supported; use workspace_key"
	}
	workspaceKey = strings.TrimSpace(q.Get("workspace_key"))
	expectedIncarnation = strings.TrimSpace(q.Get("expected_incarnation"))
	if expectedIncarnation != "" && workspaceKey == "" {
		return "", "", "expected_incarnation", "requires workspace_key"
	}
	if workspaceKey == "" {
		return "", "", "", ""
	}
	if uuid.Validate(workspaceKey) != nil {
		return "", "", "workspace_key", "must be a UUID"
	}
	if strings.TrimSpace(q.Get("file_id")) != "" {
		return "", "", "file_id", "cannot be combined with workspace_key"
	}
	if len(q["worktree_id"]) > 0 {
		return "", "", "worktree_id", "cannot be combined with workspace_key"
	}
	if q.Has("worktree") {
		return "", "", "worktree", "cannot be combined with workspace_key"
	}
	if includeDeleted {
		return "", "", "include_deleted", "cannot be combined with workspace_key"
	}
	return workspaceKey, expectedIncarnation, "", ""
}

// resolveWorkerScope resolves a worker workspace key for the request's session
// family and narrows the project to that workspace's roots. On success the
// caller releases the returned workspace and revalidates it after reading.
func (s *Workspace) resolveWorkerScope(
	w http.ResponseWriter,
	r *http.Request,
	p *project.Project,
	workspaceKey, expectedIncarnation, rootID string,
) (*workerworkspace.Resolved, *project.Project, bool) {
	if s.WorkerWorkspaces == nil {
		s.responses.Fail(w, wire.ApiErrorCodeWorkerWorkspaceNotFound, "worker workspace not found")
		return nil, nil, false
	}
	sessionID := strings.TrimSpace(r.URL.Query().Get("session_id"))
	resolved, err := s.WorkerWorkspaces.Resolve(
		r.Context(),
		requestscope.Caller(r),
		p.ID,
		sessionID,
		workspaceKey,
		expectedIncarnation,
		workerworkspace.IntentLive,
	)
	if err != nil {
		s.writeWorkerWorkspaceError(w, r, err)
		return nil, nil, false
	}
	if err := resolved.Revalidate(); err != nil {
		resolved.Release()
		s.writeWorkerWorkspaceError(w, r, err)
		return nil, nil, false
	}
	scoped, err := workerProjectFromRootMap(p, resolved.RootMap)
	if err != nil {
		resolved.Release()
		s.writeSourceReadError(w, r, err)
		return nil, nil, false
	}
	if rootID != "" && !workerHasRoot(scoped, rootID) {
		resolved.Release()
		s.responses.Fail(w, wire.ApiErrorCodeSourceNotFound, "file not found")
		return nil, nil, false
	}
	return resolved, scoped, true
}

func (s *Workspace) handleGetWorkerSource(
	w http.ResponseWriter,
	r *http.Request,
	p *project.Project,
	workspaceKey, expectedIncarnation string,
	req projectsource.SourceReadRequest,
) {
	resolved, scoped, ok := s.resolveWorkerScope(w, r, p, workspaceKey, expectedIncarnation, req.RootID)
	if !ok {
		return
	}
	defer resolved.Release()

	observation, err := projectsource.ObserveProjectSource(scoped, req)
	if err != nil {
		s.writeSourceReadError(w, r, err)
		return
	}
	if err := resolved.Revalidate(); err != nil {
		s.writeWorkerWorkspaceError(w, r, err)
		return
	}
	result, err := observation.Project()
	if err != nil {
		s.writeSourceReadError(w, r, err)
		return
	}
	result.Writable = false
	workspaceID := sourceworkspace.ID(p.ID, resolved.RootMap)
	if workspaceID == "" {
		workspaceID = p.WorkspaceID()
	}
	dto := ToProjectSourceReadDTO(result, workspaceID, wire.SourceWorkspaceKindWorker)
	dto.WorkspaceKey = workspaceKey
	dto.Incarnation = resolved.Incarnation
	dto.Writable = false
	httpio.WriteJSON(w, http.StatusOK, dto)
}

func (s *Workspace) handleGetWorkerSourceRaw(
	w http.ResponseWriter,
	r *http.Request,
	p *project.Project,
	workspaceKey, expectedIncarnation string,
) {
	q := r.URL.Query()
	req := projectsource.SourceReadRequest{
		Path:   strings.TrimSpace(q.Get("path")),
		RootID: strings.TrimSpace(q.Get("root_id")),
	}
	resolved, scoped, ok := s.resolveWorkerScope(w, r, p, workspaceKey, expectedIncarnation, req.RootID)
	if !ok {
		return
	}
	defer resolved.Release()

	result, err := projectsource.ReadProjectSourceRaw(scoped, req)
	if err != nil {
		s.writeSourceReadError(w, r, err)
		return
	}
	if err := resolved.Revalidate(); err != nil {
		s.writeWorkerWorkspaceError(w, r, err)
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
	workspaceKey, expectedIncarnation string,
) {
	q := r.URL.Query()
	rootID := strings.TrimSpace(q.Get("root_id"))
	resolved, scoped, ok := s.resolveWorkerScope(w, r, p, workspaceKey, expectedIncarnation, rootID)
	if !ok {
		return
	}
	defer resolved.Release()

	listing, err := projectsource.BrowseProjectSource(scoped, rootID, q.Get("dir"))
	if err != nil {
		s.writeSourceReadError(w, r, err)
		return
	}
	if err := resolved.Revalidate(); err != nil {
		s.writeWorkerWorkspaceError(w, r, err)
		return
	}
	httpio.WriteJSON(w, http.StatusOK, toSourceDirListingDTO(listing))
}

func workerProjectFromRootMap(p *project.Project, rootMap []projectroot.RootRef) (*project.Project, error) {
	if p == nil || len(rootMap) == 0 {
		return nil, projectsource.ErrSourceNoRoot
	}
	attached := make(map[string]bool, len(p.Roots))
	for _, r := range p.Roots {
		attached[r.ID] = true
	}
	scoped := *p
	scoped.Outside = project.Root{}
	scoped.Roots = make([]project.Root, 0, len(rootMap))
	for _, r := range rootMap {
		if !attached[r.ID] {
			continue
		}
		scoped.Roots = append(scoped.Roots, project.Root{
			ID:        r.ID,
			Path:      r.Path,
			Label:     r.Label,
			Variable:  r.Variable,
			IsPrimary: r.IsPrimary,
		})
	}
	if len(scoped.Roots) == 0 {
		return nil, projectsource.ErrSourceNoRoot
	}
	return &scoped, nil
}

func workerHasRoot(p *project.Project, rootID string) bool {
	want := strings.TrimSpace(rootID)
	for _, r := range p.Roots {
		if r.ID == want {
			return true
		}
	}
	return false
}

func (s *Workspace) writeWorkerWorkspaceError(w http.ResponseWriter, r *http.Request, err error) {
	var fault *workerworkspace.Fault
	if errors.As(err, &fault) {
		switch fault.Kind {
		case workerworkspace.FaultNotFound:
			s.responses.Fail(w, wire.ApiErrorCodeWorkerWorkspaceNotFound, "worker workspace not found")
		case workerworkspace.FaultReplaced:
			s.responses.Fail(w, wire.ApiErrorCodeWorkerWorkspaceReplaced, "worker workspace was replaced")
		case workerworkspace.FaultCleared:
			s.responses.FailDetails(w, wire.ApiErrorCodeWorkerWorkspaceCleared, map[string]any{"restorable": true}, "worker workspace was cleared to save space")
		case workerworkspace.FaultGone:
			s.responses.Fail(w, wire.ApiErrorCodeWorkerWorkspaceGone, "worker workspace is no longer available")
		case workerworkspace.FaultVolumeUnavailable:
			s.responses.Fail(w, wire.ApiErrorCodeWorkerWorkspaceVolumeUnavailable, "worker workspace volume is not connected")
		default:
			s.responses.Fail(w, wire.ApiErrorCodeSourceUnavailable, "worker workspace is temporarily unavailable")
		}
		return
	}
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		s.responses.Fail(w, wire.ApiErrorCodeSourceUnavailable, "worker workspace read canceled")
		return
	}
	s.responses.InternalError(w, r, err)
}
