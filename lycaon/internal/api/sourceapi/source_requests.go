package sourceapi

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	"github.com/lycaon/lycaon/internal/api/httpio"
	"github.com/lycaon/lycaon/internal/api/requestscope"
	"github.com/lycaon/lycaon/internal/events"
	"github.com/lycaon/lycaon/internal/fileops"
	"github.com/lycaon/lycaon/internal/projectsource"
	wire "github.com/lycaon/lycaon/pkg/api"
)

// publishSourceRequest sends each persisted file operation state as a source_operation event.
func publishSourceRequest(hub events.ReplayHub, request fileops.Request) {
	if hub == nil {
		return
	}
	_ = hub.Publish(context.Background(), wire.EventTopicSourceOperation,
		events.PublishKey{Project: request.ProjectID},
		wire.SourceOperationEvent{ProjectID: request.ProjectID, Operation: SourceOperationDTO(request)})
}

type sourceRequestProjectKey struct{}

type durableSourceOperation struct {
	operation Operation
	handler   http.HandlerFunc
}

// SourceRequestHandler wraps a durable source mutation handler for HTTP
// registration and records the operation-to-handler mapping for retry dispatch.
func (s *Mutations) SourceRequestHandler(operation Operation, next http.HandlerFunc) http.HandlerFunc {
	s.registerDurableOperation(operation, next)
	return func(w http.ResponseWriter, r *http.Request) { s.startSourceRequest(w, r, operation, next, false) }
}

func (s *Mutations) registerDurableOperation(operation Operation, handler http.HandlerFunc) {
	if operation.ID == "" || handler == nil {
		panic("sourceapi: durable source operation requires an operation ID and handler")
	}
	if !s.isDurableOperation(operation) {
		panic(fmt.Sprintf("sourceapi: operation %+v is not a declared durable source operation", operation))
	}
	s.durableMu.Lock()
	defer s.durableMu.Unlock()
	if s.durableHandlers == nil {
		s.durableHandlers = make(map[string]durableSourceOperation)
	}
	if _, exists := s.durableHandlers[operation.ID]; exists {
		panic(fmt.Sprintf("sourceapi: durable source operation %q is already registered", operation.ID))
	}
	s.durableHandlers[operation.ID] = durableSourceOperation{operation: operation, handler: handler}
}

func (s *Mutations) isDurableOperation(operation Operation) bool {
	switch operation {
	case s.operations.CreateProjectSourceEntry,
		s.operations.DeleteProjectSource,
		s.operations.UndoProjectSourceHistory,
		s.operations.RedoProjectSourceHistory,
		s.operations.RenameProjectSource,
		s.operations.CopyProjectSource:
		return true
	default:
		return false
	}
}

func (s *Mutations) startSourceRequest(w http.ResponseWriter, r *http.Request, operation Operation, next http.HandlerFunc, retry bool) {
	p, release, ok := s.beginProjectSourceMutation(w, r)
	if !ok {
		return
	}
	body, id, ok := s.admitSourceRequestBody(w, r, operation)
	if !ok {
		release()
		return
	}
	digest := sha256.Sum256(append([]byte(r.Method+"\x00"+r.URL.Path+"?"+r.URL.Query().Encode()+"\x00"), body...))
	sessionID, turn := s.Workspace.UserSourceChatAffiliation(r)
	request := fileops.Request{SessionID: sessionID, Turn: turn, ID: id, ProjectID: chi.URLParam(r, "id"), PersonID: requestscope.Caller(r).ID,
		Operation: operation.ID, Method: r.Method, URI: r.URL.RequestURI(), Body: body, InputDigest: hex.EncodeToString(digest[:]), RootScope: sourceTreeCursorScope(p, "", "")}
	run, created, err := s.FileOperations.Admit(r.Context(), request, retry)
	if err != nil {
		release()
		s.writeSourceRequestError(w, r, err)
		return
	}
	if created {
		// The mutation lease protects the admitted root binding while the job is queued.
		owned, route := cloneSourceRequest(r, body)
		s.background.Go(r.Context(), func(ctx context.Context) {
			defer release()
			run.Execute(ctx, func(ctx context.Context) fileops.Outcome {
				ctx = projectsource.WithSourceProgress(ctx, func(progress projectsource.SourceProgress) {
					run.Report(ctx, progress.Phase, progress.Entries, progress.Bytes)
				})
				ctx = projectsource.WithSourceEffect(ctx, func() error { return run.BeginEffect(ctx) })
				ctx = context.WithValue(ctx, sourceRequestProjectKey{}, p)
				affiliation := run.Snapshot()
				ctx = context.WithValue(ctx, sourceRequestAffiliationKey{}, sourceRequestAffiliation{sessionID: affiliation.SessionID, turn: affiliation.Turn})
				response := &sourceResponse{header: make(http.Header)}
				next(response, owned.WithContext(context.WithValue(ctx, chi.RouteCtxKey, route)))
				return response.outcome()
			})
		})
	} else {
		release()
	}
	var syncCh <-chan struct{}
	var timerC <-chan time.Time
	if created || retry {
		if s.SyncWindow != nil {
			syncCh = s.SyncWindow(r.Context())
		} else {
			timer := time.NewTimer(time.Second)
			defer timer.Stop()
			timerC = timer.C
		}
	}
	if retry {
		select {
		case <-run.Done():
			httpio.WriteJSON(w, http.StatusAccepted, SourceOperationDTO(run.Snapshot()))
		case <-syncCh:
			httpio.WriteJSON(w, http.StatusAccepted, SourceOperationDTO(run.Snapshot()))
		case <-timerC:
			httpio.WriteJSON(w, http.StatusAccepted, SourceOperationDTO(run.Snapshot()))
		case <-r.Context().Done():
		}
		return
	}
	kind := run.FirstAnswer()
	var recordErr error
	if created {
		select {
		case <-run.Done():
			kind, recordErr = recordTerminalFirstAnswer(r.Context(), run)
		case <-syncCh:
			kind, recordErr = run.RecordFirstAnswer(r.Context(), fileops.FirstAnswerAccepted)
		case <-timerC:
			kind, recordErr = run.RecordFirstAnswer(r.Context(), fileops.FirstAnswerAccepted)
		case <-r.Context().Done():
			return
		}
	} else if kind == fileops.FirstAnswerPending {
		select {
		case <-run.FirstAnswerReady():
			kind = run.FirstAnswer()
		case <-run.Done():
			kind, recordErr = recordTerminalFirstAnswer(r.Context(), run)
		case <-r.Context().Done():
			return
		}
	}
	if recordErr != nil {
		s.responses.InternalError(w, r, recordErr)
		return
	}
	if kind == fileops.FirstAnswerAccepted {
		httpio.WriteJSON(w, http.StatusAccepted, SourceOperationDTO(run.Snapshot()))
		return
	}
	select {
	case <-run.Done():
	case <-r.Context().Done():
		return
	}
	state := run.Snapshot()
	if state.State.IsStopped() {
		httpio.WriteJSON(w, http.StatusAccepted, SourceOperationDTO(state))
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(state.ResponseStatus)
	_, _ = io.WriteString(w, state.ResponseBody)
}

func recordTerminalFirstAnswer(ctx context.Context, run *fileops.Run) (fileops.FirstAnswerKind, error) {
	state := run.Snapshot()
	if state.State.IsStopped() {
		return run.RecordFirstAnswer(ctx, fileops.FirstAnswerAccepted)
	}
	return run.RecordFirstAnswer(ctx, fileops.FirstAnswerResult)
}

// sourceRequestBody is the request body a journaled operation carries, along
// with its admission byte limit, for strict decoding before admission; a
// bodyless delete carries none.
func (s *Mutations) sourceRequestBody(operationID string) (any, int64, bool) {
	switch operationID {
	case s.operations.CreateProjectSourceEntry.ID:
		return new(wire.CreateProjectSourceEntryRequest), httpio.SourceJSONBodyLimit(), true
	case s.operations.RenameProjectSource.ID:
		return new(wire.RenameProjectSourceRequest), httpio.MaxJSONBody, true
	case s.operations.CopyProjectSource.ID:
		return new(wire.CopyProjectSourceRequest), httpio.MaxJSONBody, true
	case s.operations.UndoProjectSourceHistory.ID, s.operations.RedoProjectSourceHistory.ID:
		return new(wire.SourceHistoryMutationRequest), httpio.MaxJSONBody, true
	default:
		return nil, 0, false
	}
}

// admitSourceRequestBody reads and validates the request a file operation
// journals: its body strictly against the operation's schema, and its
// operation_id, from the body or, for a bodyless delete, the query.
func (s *Mutations) admitSourceRequestBody(w http.ResponseWriter, r *http.Request, operation Operation) ([]byte, string, bool) {
	dst, limit, carriesBody := s.sourceRequestBody(operation.ID)
	if !carriesBody {
		id, err := uuid.Parse(strings.TrimSpace(r.URL.Query().Get("operation_id")))
		if err != nil {
			s.responses.InvalidQueryParam(w, "operation_id", "must be a UUID")
			return nil, "", false
		}
		return nil, id.String(), true
	}
	if err := httpio.RequireRequestMediaType(r, httpio.MediaTypeJSON); err != nil {
		s.responses.DecodeError(w, r, err)
		return nil, "", false
	}
	body, err := httpio.ReadAllBodyLimit(w, r, limit)
	if err != nil {
		s.responses.DecodeError(w, r, err)
		return nil, "", false
	}
	if err := httpio.DecodeStrictJSON(bytes.NewReader(body), dst); err != nil {
		s.responses.DecodeError(w, r, err)
		return nil, "", false
	}
	var keyed struct {
		OperationID  string `json:"operation_id"`
		WorkspaceKey string `json:"workspace_key"`
	}
	_ = json.Unmarshal(body, &keyed)
	if s.rejectWorkerMutation(w, keyed.WorkspaceKey) {
		return nil, "", false
	}
	id, err := uuid.Parse(strings.TrimSpace(keyed.OperationID))
	if err != nil {
		s.responses.FailDetails(w, wire.ApiErrorCodeInvalidRequest,
			map[string]any{"field": "operation_id", "reason": "must be a UUID"}, "operation_id must be a UUID")
		return nil, "", false
	}
	return body, id.String(), true
}

func cloneSourceRequest(r *http.Request, body []byte) (*http.Request, *chi.Context) {
	owned := r.Clone(r.Context())
	route := chi.NewRouteContext()
	if current := chi.RouteContext(r.Context()); current != nil {
		route.URLParams.Keys = append([]string(nil), current.URLParams.Keys...)
		route.URLParams.Values = append([]string(nil), current.URLParams.Values...)
	}
	owned = owned.WithContext(context.WithValue(r.Context(), chi.RouteCtxKey, route))
	owned.Body = io.NopCloser(bytes.NewReader(body))
	return owned, route
}

type sourceResponse struct {
	header http.Header
	status int
	body   bytes.Buffer
}

func (w *sourceResponse) outcome() fileops.Outcome {
	return fileops.Outcome{Status: w.status, Body: w.body.String()}
}

func (w *sourceResponse) Header() http.Header { return w.header }
func (w *sourceResponse) WriteHeader(status int) {
	if w.status == 0 {
		w.status = status
	}
}
func (w *sourceResponse) Write(body []byte) (int, error) {
	if w.status == 0 {
		w.status = http.StatusOK
	}
	return w.body.Write(body)
}

func (s *Mutations) sourceRequestOperation(id string) (Operation, http.HandlerFunc, bool) {
	s.durableMu.RLock()
	entry, ok := s.durableHandlers[id]
	s.durableMu.RUnlock()
	if !ok {
		return Operation{}, nil, false
	}
	return entry.operation, entry.handler, true
}

func (s *Mutations) writeSourceRequestError(w http.ResponseWriter, r *http.Request, err error) {
	switch {
	case errors.Is(err, fileops.ErrConflict):
		s.responses.Fail(w, wire.ApiErrorCodeIdempotencyConflict, "operation_id was already used for a different file request")
	case errors.Is(err, fileops.ErrCapacity):
		w.Header().Set("Retry-After", "1")
		s.responses.Fail(w, wire.ApiErrorCodeFileOperationCapacity, "file operation queue is full")
	case errors.Is(err, fileops.ErrNotCancelable):
		s.responses.Fail(w, wire.ApiErrorCodeFileOperationNotCancelable, "file operation has entered its commit phase")
	default:
		s.responses.InternalError(w, r, err)
	}
}

// RecoverFileOperations runs after filesystem and editor-document reconciliation.
func (s *Mutations) RecoverFileOperations(ctx context.Context) error {
	return s.FileOperations.Recover(ctx, s.recoverFileRequest)
}

func (s *Mutations) recoverFileRequest(ctx context.Context, job fileops.Request) (fileops.Outcome, wire.SourceOperationState, error) {
	state, raw, err := s.SourceMutations.Journal.SourceResult(ctx, job.ID)
	if err != nil {
		return fileops.Outcome{}, "", err
	}
	switch state {
	case "", projectsource.SourceMutationFailed:
		return fileops.Outcome{}, wire.SourceOperationStateInterrupted, nil
	case projectsource.SourceMutationDiverged:
		response := &sourceResponse{header: make(http.Header)}
		s.Workspace.writeSourceMutationDiverged(response)
		return response.outcome(), wire.SourceOperationStateFailed, nil
	case projectsource.SourceMutationCommitted:
		outcome, err := s.committedFileOutcome(job, raw)
		return outcome, wire.SourceOperationStateCompleted, err
	default:
		return fileops.Outcome{}, "", fmt.Errorf("source operation %s has unresolved status %q", job.ID, state)
	}
}

func (s *Mutations) committedFileOutcome(job fileops.Request, raw json.RawMessage) (fileops.Outcome, error) {
	var result any
	status := http.StatusOK
	switch job.Operation {
	case s.operations.DeleteProjectSource.ID:
		return fileops.Outcome{Status: http.StatusNoContent}, nil
	case s.operations.CreateProjectSourceEntry.ID:
		var value projectsource.SourceEntryCreateResult
		if err := json.Unmarshal(raw, &value); err != nil {
			return fileops.Outcome{}, err
		}
		result = projectSourceEntryCreatedResponse(value)
		status = http.StatusCreated
	case s.operations.CopyProjectSource.ID, s.operations.RenameProjectSource.ID:
		var value projectsource.SourceLifecycleResult
		if err := json.Unmarshal(raw, &value); err != nil {
			return fileops.Outcome{}, err
		}
		result = wire.ProjectSourceLifecycleResponse{RootID: value.RootID, Path: value.Path}
	case s.operations.UndoProjectSourceHistory.ID, s.operations.RedoProjectSourceHistory.ID:
		var value projectsource.SourceHistoryMutationResult
		if err := json.Unmarshal(raw, &value); err != nil {
			return fileops.Outcome{}, err
		}
		result = wire.SourceHistoryMutationResponse{EntryID: value.EntryID, RootID: value.RootID, Path: value.Path, FromPath: value.FromPath, Op: wire.SourceChangeOp(value.Op), IsDir: value.IsDir}
	default:
		return fileops.Outcome{}, fmt.Errorf("cannot recover unknown source operation %q", job.Operation)
	}
	encoded, err := json.Marshal(result)
	return fileops.Outcome{Status: status, Body: string(encoded)}, err
}

type sourceRequestAffiliationKey struct{}
type sourceRequestAffiliation struct {
	sessionID string
	turn      int
}
