package promptadmin

import (
	"context"
	"errors"
	"net/http"
	"strings"

	"github.com/go-chi/chi/v5"
	"github.com/lycaon/lycaon/internal/api/httpio"
	"github.com/lycaon/lycaon/internal/api/requestscope"
	queuestore "github.com/lycaon/lycaon/internal/queue"
	"github.com/lycaon/lycaon/internal/session/chats"
	"github.com/lycaon/lycaon/internal/session/store"
	"github.com/lycaon/lycaon/pkg/api"
)

func (s *Queue) HandleGetQueue(w http.ResponseWriter, r *http.Request) {
	id := chi.URLParam(r, "id")
	if !requestscope.SessionExists(s.SessionQueries, s.responses, w, r, id) {
		return
	}
	httpio.WriteJSON(w, http.StatusOK, s.Sessions.Chats.Drafts.Snapshot(id))
}

func (s *Queue) HandleUpdateSessionQueue(w http.ResponseWriter, r *http.Request) {
	id := chi.URLParam(r, "id")
	var req api.QueueMutateRequest
	if err := httpio.DecodeJSON(w, r, &req); err != nil {
		s.responses.DecodeError(w, r, err)
		return
	}
	if !requestscope.SessionExists(s.SessionQueries, s.responses, w, r, id) {
		return
	}

	ctx := r.Context()
	if req.Mode != nil {
		if *req.Mode != api.SessionModeAgent || (req.Op != api.QueueMutateOpSend && req.Op != api.QueueMutateOpFireNow) {
			s.responses.Fail(w, api.ApiErrorCodeInvalidRequest, "Queued sends can only carry an upgrade to Agent mode.")
			return
		}
		if sess, getErr := s.SessionQueries.Get(ctx, id); getErr == nil && sess != nil && sess.ParentSessionID != "" {
			s.responses.Fail(w, api.ApiErrorCodeInvalidRequest, "Worker chats inherit the root chat’s mode.")
			return
		}
	}
	var (
		draft api.QueueDraft
		err   error
	)
	switch req.Op {
	case api.QueueMutateOpReorder:
		draft, err = s.Sessions.Chats.Drafts.Reorder(ctx, id, req.ExpectedRevision, req.ItemIDs)
	case api.QueueMutateOpLink:
		draft, err = s.Sessions.Chats.Drafts.Link(ctx, id, req.ExpectedRevision, req.ItemIDs)
	case api.QueueMutateOpUnlink:
		draft, err = s.Sessions.Chats.Drafts.Unlink(ctx, id, req.ExpectedRevision, req.ItemIDs)
	case api.QueueMutateOpRemove:
		if len(req.ItemIDs) == 0 {
			s.responses.Fail(w, api.ApiErrorCodeInvalidRequest, "remove requires item_ids")
			return
		}
		draft, err = s.Sessions.Chats.Drafts.Remove(ctx, id, req.ExpectedRevision, req.ItemIDs)
	case api.QueueMutateOpUpdate:
		if len(req.ItemIDs) != 1 || req.Text == nil {
			s.responses.Fail(w, api.ApiErrorCodeInvalidRequest, "update requires one item id and text")
			return
		}
		draft, err = s.Sessions.Chats.Drafts.UpdateText(ctx, id, req.ExpectedRevision, req.ItemIDs[0], *req.Text)
	case api.QueueMutateOpHold:
		if req.Hold == nil {
			s.responses.Fail(w, api.ApiErrorCodeInvalidRequest, "hold requires hold")
			return
		}
		if req.Transient {
			clientID := strings.TrimSpace(req.ClientID)
			if clientID == "" {
				s.responses.Fail(w, api.ApiErrorCodeInvalidRequest, "transient hold requires client_id")
				return
			}
			draft, err = s.Sessions.Chats.Drafts.SetTransientHold(ctx, id, clientID, *req.Hold)
		} else {
			draft, err = s.Sessions.Chats.Drafts.SetHold(ctx, id, req.ExpectedRevision, *req.Hold)
		}
	case api.QueueMutateOpFireNow:
		draft, err = s.Sessions.Chats.Drafts.FireNowWithMode(ctx, id, req.ExpectedRevision, req.ItemIDs, req.Mode)
	case api.QueueMutateOpSend:
		draft, err = s.Sessions.Chats.Drafts.SendWithMode(ctx, id, req.ExpectedRevision, req.Mode)
	case api.QueueMutateOpCancelSend:
		draft, err = s.Sessions.Chats.Drafts.CancelSend(ctx, id, req.ExpectedRevision)
	default:
		s.responses.FailReason(w, api.ApiErrorCodeInvalidRequest, "unknown op: "+string(req.Op))
		return
	}
	if err != nil {
		s.writeQueueError(w, r, err, draft)
		return
	}

	s.MaybeDrainQueue(ctx, id)
	httpio.WriteJSON(w, http.StatusOK, draft)
}

// writeQueueError maps queue rejections to client-rendered error codes.
func (s *Queue) writeQueueError(w http.ResponseWriter, r *http.Request, err error, draft api.QueueDraft) {
	switch {
	case requestscope.WriteSessionModeError(s.responses, w, err):
		return
	case errors.Is(err, chats.ErrWorkerChildLifecycle), errors.Is(err, store.ErrChildSessionMode):
		s.responses.Fail(w, api.ApiErrorCodeInvalidRequest, "Worker chats inherit the root chat’s mode.")
	case errors.Is(err, queuestore.ErrRevisionConflict):
		var conflict *queuestore.RevisionConflictError
		_ = errors.As(err, &conflict)
		details := map[string]any{"current_revision": draft.Revision}
		if conflict != nil {
			details["expected_revision"] = conflict.Expected
		}
		s.responses.FailDetails(w, api.ApiErrorCodeQueueRevisionConflict, details, "the queue changed since it was read")
	case errors.Is(err, queuestore.ErrNoDraft), errors.Is(err, queuestore.ErrNothingToSend):
		s.responses.Fail(w, api.ApiErrorCodeQueueEmpty, "the queue has nothing to send")
	case errors.Is(err, queuestore.ErrSendPending):
		s.responses.Fail(w, api.ApiErrorCodeQueueSendPending, "a queued send is already pending")
	case errors.Is(err, queuestore.ErrSendReserved):
		s.responses.Fail(w, api.ApiErrorCodeQueueSendReserved, "the queued send is already being delivered")
	case errors.Is(err, queuestore.ErrNoSendToCancel):
		s.responses.Fail(w, api.ApiErrorCodeQueueNoSendToCancel, "there is no queued send to cancel")
	default:
		s.responses.InternalError(w, r, err)
	}
}

// MaybeDrainQueue drains only when no prompt loop can consume Send.
func (s *Queue) MaybeDrainQueue(parent context.Context, id string) {
	if s.Sessions.Runner.Execution.Running(id) {
		return
	}
	s.background.Go(parent, func(ctx context.Context) {
		s.Sessions.Submissions.DrainQueue(ctx, id)
	})
}
