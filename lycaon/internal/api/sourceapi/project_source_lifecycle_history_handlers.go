package sourceapi

import (
	"net/http"
	"strings"

	"github.com/google/uuid"
	"github.com/lycaon/lycaon/internal/api/httpio"
	"github.com/lycaon/lycaon/internal/api/requestscope"
	"github.com/lycaon/lycaon/internal/projectsource"
	wire "github.com/lycaon/lycaon/pkg/api"
)

func (s *Mutations) HandleGetProjectSourceHistory(w http.ResponseWriter, r *http.Request) {
	p, ok := requestscope.ProjectByURLID(s.ProjectRegistry, s.responses, w, r)
	if !ok {
		return
	}
	p, ok = requestscope.ProjectForRequest(s.SessionQueries, s.responses, w, r, p)
	if !ok {
		return
	}
	state, err := s.SourceMutations.History.State(r.Context(), p.ID)
	if err != nil {
		s.Workspace.writeSourceReadError(w, r, err)
		return
	}
	httpio.WriteJSON(w, http.StatusOK, toSourceHistoryStateDTO(state))
}

func (s *Mutations) HandleUndoProjectSourceHistory(w http.ResponseWriter, r *http.Request) {
	s.handleProjectSourceHistoryMutation(w, r, "undo")
}

func (s *Mutations) HandleRedoProjectSourceHistory(w http.ResponseWriter, r *http.Request) {
	s.handleProjectSourceHistoryMutation(w, r, "redo")
}

func (s *Mutations) handleProjectSourceHistoryMutation(w http.ResponseWriter, r *http.Request, direction string) {
	p, release, ok := s.beginProjectSourceMutation(w, r)
	if !ok {
		return
	}
	defer release()
	var req wire.SourceHistoryMutationRequest
	if err := httpio.DecodeJSON(w, r, &req); err != nil {
		s.responses.DecodeError(w, r, err)
		return
	}
	operationID, err := uuid.Parse(strings.TrimSpace(req.OperationID))
	if err != nil {
		s.responses.FailReason(w, wire.ApiErrorCodeInvalidRequest, "operation_id must be a UUID")
		return
	}
	if _, err := uuid.Parse(strings.TrimSpace(req.ExpectedEntryID)); err != nil {
		s.responses.FailReason(w, wire.ApiErrorCodeInvalidRequest, "expected_entry_id must be a UUID")
		return
	}
	sessionID, turn := s.Workspace.UserSourceChatAffiliation(r)
	historyReq := projectsource.SourceHistoryMutationRequest{
		ExpectedEntryID: strings.TrimSpace(req.ExpectedEntryID),
		SessionID:       sessionID,
		Turn:            turn,
	}
	var result *projectsource.SourceHistoryMutationResult
	if direction == "redo" {
		result, err = s.SourceMutations.Redo(r.Context(), operationID.String(), p, historyReq)
	} else {
		result, err = s.SourceMutations.Undo(r.Context(), operationID.String(), p, historyReq)
	}
	if err != nil {
		s.Workspace.WriteProjectSourceError(w, r, err)
		return
	}
	httpio.WriteJSON(w, http.StatusOK, wire.SourceHistoryMutationResponse{
		EntryID: result.EntryID, RootID: result.RootID, Path: result.Path,
		FromPath: result.FromPath, Op: wire.SourceChangeOp(result.Op), IsDir: result.IsDir,
	})
}

func toSourceHistoryStateDTO(state projectsource.SourceHistoryState) wire.SourceHistoryState {
	return wire.SourceHistoryState{
		Undo: toSourceHistoryActionDTO(state.Undo),
		Redo: toSourceHistoryActionDTO(state.Redo),
	}
}

func toSourceHistoryActionDTO(action *projectsource.SourceHistoryAction) *wire.SourceHistoryAction {
	if action == nil {
		return nil
	}
	return &wire.SourceHistoryAction{
		ID: action.ID, Label: action.Label, Kind: action.Kind, RootID: action.RootID,
		Path: action.Path, FromPath: action.FromPath, ToPath: action.ToPath,
		IsDir: action.IsDir, RemovesPath: action.RemovesPath,
	}
}
