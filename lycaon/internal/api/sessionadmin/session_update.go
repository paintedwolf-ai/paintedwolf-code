package sessionadmin

import (
	"errors"
	"net/http"
	"strings"

	"github.com/go-chi/chi/v5"
	"github.com/lycaon/lycaon/internal/api/httpio"
	"github.com/lycaon/lycaon/internal/api/requestscope"
	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/session/chats"
	"github.com/lycaon/lycaon/internal/session/naming"
	"github.com/lycaon/lycaon/internal/session/store"
	wire "github.com/lycaon/lycaon/pkg/api"
)

func (s *Lifecycle) HandleUpdateSession(w http.ResponseWriter, r *http.Request) {
	id := strings.TrimSpace(chi.URLParam(r, "id"))
	var req wire.UpdateSessionRequest
	if err := httpio.DecodeJSON(w, r, &req); err != nil {
		s.responses.DecodeError(w, r, err)
		return
	}
	var (
		sess *wire.Session
		err  error
	)
	fields := 0
	if req.Title != nil {
		fields++
	}
	if req.Archived != nil {
		fields++
	}
	if req.Pinned != nil {
		fields++
	}
	if req.PinPosition != nil {
		fields++
	}
	if req.Mode != nil {
		fields++
	}
	if fields != 1 {
		s.responses.Fail(w, wire.ApiErrorCodeInvalidRequest, "patch requires exactly one of title, archived, pinned, pin_position, or mode")
		return
	}
	if req.PinPosition != nil && *req.PinPosition < 1 {
		s.responses.Fail(w, wire.ApiErrorCodeInvalidRequest, "pin_position must be at least 1")
		return
	}
	switch {
	case req.Mode != nil:
		sess, err = s.Sessions.Chats.SetMode(r.Context(), id, *req.Mode)
	case req.Title != nil:
		sess, err = s.Sessions.Chats.Naming.SetTitle(r.Context(), id, *req.Title)
	case req.Archived != nil:
		sess, err = s.Sessions.Chats.SetArchived(r.Context(), id, *req.Archived)
	case req.Pinned != nil:
		sess, err = s.Sessions.Chats.SetPinned(r.Context(), id, *req.Pinned)
	case req.PinPosition != nil:
		sess, err = s.Sessions.Chats.MovePinned(r.Context(), id, *req.PinPosition)
	}
	if err != nil {
		if req.Mode != nil && requestscope.WriteSessionModeError(s.responses, w, err) {
			return
		}
		s.writeSessionLifecycleError(w, r, err)
		return
	}
	if err := s.SessionView.EnrichSession(r.Context(), sess); err != nil {
		s.responses.InternalError(w, r, err)
		return
	}
	httpio.WriteJSON(w, http.StatusOK, sess)
}

func (s *Lifecycle) HandleDeleteSession(w http.ResponseWriter, r *http.Request) {
	id := strings.TrimSpace(chi.URLParam(r, "id"))
	query := r.URL.Query()
	var opts chats.DeleteOptions
	if rawModes, present := query["background_admission"]; present {
		if len(rawModes) != 1 {
			s.responses.InvalidQueryParam(w, "background_admission", "must be reviewed or uncertain")
			return
		}
		mode := chats.DeleteAdmissionMode(strings.TrimSpace(rawModes[0]))
		if mode != chats.DeleteAdmissionReviewed && mode != chats.DeleteAdmissionUncertain {
			s.responses.InvalidQueryParam(w, "background_admission", "must be reviewed or uncertain")
			return
		}
		opts.BackgroundAdmission = mode
	}
	if rawExpected, present := query["expected_background_processes"]; present {
		if opts.BackgroundAdmission != chats.DeleteAdmissionReviewed {
			s.responses.InvalidQueryParam(w, "expected_background_processes", "requires background_admission=reviewed")
			return
		}
		for _, handle := range rawExpected {
			if strings.TrimSpace(handle) == "" {
				s.responses.InvalidQueryParam(w, "expected_background_processes", "must not contain blank handles")
				return
			}
		}
		opts.ExpectedBackgroundProcesses = rawExpected
	}
	if err := s.Sessions.Chats.DeleteWithOptions(r.Context(), id, opts); err != nil {
		s.writeSessionLifecycleError(w, r, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (s *Lifecycle) writeSessionLifecycleError(w http.ResponseWriter, r *http.Request, err error) {
	switch {
	case errors.Is(err, naming.ErrInvalidDisplayTitle):
		s.responses.Fail(w, wire.ApiErrorCodeInvalidRequest, "title must be 1–80 characters without control characters")
	case errors.Is(err, chats.ErrInvalidDeleteAdmission):
		s.responses.Fail(w, wire.ApiErrorCodeInvalidRequest, err.Error())
	case errors.Is(err, chats.ErrWorkerChildLifecycle), errors.Is(err, store.ErrWorkerChildPin):
		s.responses.Fail(w, wire.ApiErrorCodeInvalidRequest, "worker child sessions have no chat lifecycle")
	case errors.Is(err, store.ErrSessionArchived):
		s.responses.Fail(w, wire.ApiErrorCodeSessionArchived, "Unarchive this chat before pinning it.")
	case errors.Is(err, store.ErrSessionNotPinned):
		s.responses.Fail(w, wire.ApiErrorCodeSessionNotPinned, "Pin this chat before moving it.")
	case errors.Is(err, chats.ErrSessionBusy):
		s.responses.Fail(w, wire.ApiErrorCodeSessionNotIdle, "session has a turn in flight — stop it first")
	case errors.Is(err, chats.ErrSessionBackgroundChanged):
		s.responses.Fail(w, wire.ApiErrorCodeSessionBackgroundChanged, "Background commands are running that were not in the list you confirmed.")
	case errors.Is(err, chats.ErrSessionWorktreeBound):
		s.responses.Fail(w, wire.ApiErrorCodeWorktreeAlreadyBound, "Unbind this chat's worktree before deleting it.")
	case errors.Is(err, store.ErrSessionNotFound):
		s.responses.Fail(w, wire.ApiErrorCodeSessionNotFound, "chat not found")
	default:
		var crossTree *db.CrossTreeSessionDeleteError
		if errors.As(err, &crossTree) {
			s.responses.Fail(w, wire.ApiErrorCodeInvalidRequest, crossTree.Error())
			return
		}
		s.responses.InternalError(w, r, err)
	}
}
