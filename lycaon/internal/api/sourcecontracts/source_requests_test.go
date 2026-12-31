package sourcecontracts

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	hostapi "github.com/lycaon/lycaon/internal/api"
	contractfixture "github.com/lycaon/lycaon/internal/api/contractfixture"
	"github.com/lycaon/lycaon/internal/api/httpio"
	"github.com/lycaon/lycaon/internal/api/sourceapi"
	"github.com/lycaon/lycaon/internal/desktoptrash"
	"github.com/lycaon/lycaon/internal/documentcore"
	"github.com/lycaon/lycaon/internal/editordoc"
	"github.com/lycaon/lycaon/internal/editordoc/editordoctest"
	"github.com/lycaon/lycaon/internal/events"
	"github.com/lycaon/lycaon/internal/fileops"
	"github.com/lycaon/lycaon/internal/project"
	"github.com/lycaon/lycaon/internal/project/projecttest"
	"github.com/lycaon/lycaon/internal/projectsource"
	sessionstore "github.com/lycaon/lycaon/internal/session/store"
	"github.com/lycaon/lycaon/internal/testdbfixture"
	"github.com/lycaon/lycaon/internal/testutil"
	wire "github.com/lycaon/lycaon/pkg/api"
)

func TestSourceRequestStatusRetainsHistoryHead(t *testing.T) {
	entryID := uuid.NewString()
	body, err := json.Marshal(map[string]string{"expected_entry_id": entryID})
	testutil.FailErr(t, "encode history request", err)
	status := sourceapi.SourceOperationDTO(fileops.Request{Method: http.MethodPost, Body: body})
	if status.ExpectedEntryID != entryID {
		t.Fatalf("history head = %q, want %q", status.ExpectedEntryID, entryID)
	}
}

func TestSourceRequestSurvivesDisconnectAndReturnsOriginalResult(t *testing.T) {
	srv := contractfixture.NewTestServerWithWorkflows(t)
	root := t.TempDir()
	p, err := projecttest.CreateWithRoot(t.Context(), srv.Sources.Workspace.ProjectRegistry, root)
	testutil.FailErr(t, "create project", err)
	testutil.FailErr(t, "seed source", os.WriteFile(filepath.Join(root, "file"), []byte("kept"), 0o600))
	started, release := make(chan struct{}), make(chan struct{})
	var once sync.Once
	unblock := func() { once.Do(func() { close(release) }) }
	t.Cleanup(unblock)
	srv.Sources.Mutations.SourceMutations.Effects.SetTrashMover(func(_ context.Context, path string) (desktoptrash.Receipt, error) {
		close(started)
		<-release
		return desktoptrash.Receipt{}, os.Remove(path)
	})
	id := uuid.NewString()
	path := "/v1/projects/" + p.ID + "/source?path=file&root_id=" + p.Roots[0].ID + "&operation_id=" + id + "&checkout_target=project"
	request := contractfixture.NewAuthedRequest(http.MethodDelete, path, nil)
	ctx, cancel := context.WithCancel(request.Context())
	defer cancel()
	response := httptest.NewRecorder()
	returned := make(chan struct{})
	go func() { srv.ServeHTTP(response, request.WithContext(ctx)); close(returned) }()
	select {
	case <-started:
	case <-returned:
		t.Fatalf("delete returned before trash started: status=%d body=%s", response.Code, response.Body.String())
	case <-t.Context().Done():
		t.Fatal("trash did not start")
	}
	cancel()
	select {
	case <-returned:
	case <-t.Context().Done():
		t.Fatal("disconnected request did not return")
	}
	status := httptest.NewRecorder()
	srv.ServeHTTP(status, contractfixture.NewAuthedRequest(http.MethodGet, "/v1/projects/"+p.ID+"/source/operations/"+id, nil))
	if status.Code != http.StatusOK {
		t.Fatalf("status=%d body=%s", status.Code, status.Body.String())
	}
	var pending wire.SourceOperationStatus
	testutil.FailErr(t, "decode progress", json.Unmarshal(status.Body.Bytes(), &pending))
	if pending.Complete || pending.Cancelable {
		t.Fatalf("commit phase=%+v", pending)
	}
	unblock()
	tick := time.NewTicker(10 * time.Millisecond)
	defer tick.Stop()
	for {
		state, err := srv.Sources.Mutations.FileOperations.Get(t.Context(), id)
		testutil.FailErr(t, "read operation", err)
		if state.Terminal() {
			if state.State != "completed" || state.ResponseStatus != 204 {
				t.Fatalf("result=%+v", state)
			}
			break
		}
		select {
		case <-t.Context().Done():
			t.Fatal("operation did not finish")
		case <-tick.C:
		}
	}
	replay := httptest.NewRecorder()
	srv.ServeHTTP(replay, contractfixture.NewAuthedRequest(http.MethodDelete, path, nil))
	if replay.Code != http.StatusNoContent {
		t.Fatalf("replay=%d body=%s", replay.Code, replay.Body.String())
	}
	missing := httptest.NewRecorder()
	srv.ServeHTTP(missing, contractfixture.NewAuthedRequest(http.MethodGet, "/v1/projects/"+p.ID+"/source/operations/"+uuid.NewString(), nil))
	if missing.Code != http.StatusNotFound {
		t.Fatalf("missing=%d", missing.Code)
	}
}

func awaitTerminalSourceOperation(
	t *testing.T,
	srv *hostapi.Server,
	projectID, opID string,
	terminalCh <-chan fileops.Request,
	wantState wire.SourceOperationState,
	wantStatus int,
) wire.SourceOperationStatus {
	t.Helper()
	var observed fileops.Request
	select {
	case observed = <-terminalCh:
	case <-t.Context().Done():
		t.Fatalf("operation %s did not reach terminal state %q before deadline", opID, wantState)
	}
	if observed.State != wantState || observed.ResponseStatus != wantStatus {
		t.Fatalf("observed terminal operation %s = state %q status %d, want state %q status %d (body=%s)",
			opID, observed.State, observed.ResponseStatus, wantState, wantStatus, observed.ResponseBody)
	}
	statusRec := httptest.NewRecorder()
	srv.ServeHTTP(statusRec, contractfixture.NewAuthedRequest(http.MethodGet, "/v1/projects/"+projectID+"/source/operations/"+opID, nil))
	if statusRec.Code != http.StatusOK {
		t.Fatalf("GET operation %s status = %d, want 200 (body=%s)", opID, statusRec.Code, statusRec.Body.String())
	}
	var dto wire.SourceOperationStatus
	testutil.FailErr(t, "decode operation status", json.Unmarshal(statusRec.Body.Bytes(), &dto))
	if dto.OperationID != opID || !dto.Complete || dto.State != wantState {
		t.Fatalf("operation %s DTO = %+v, want complete state %q", opID, dto, wantState)
	}
	return dto
}

func TestSourceRequestRetryRestoresJSONBodyMetadata(t *testing.T) {
	srv := contractfixture.NewTestServerWithWorkflows(t)
	root := t.TempDir()
	p, err := projecttest.CreateWithRoot(t.Context(), srv.Sources.Workspace.ProjectRegistry, root)
	testutil.FailErr(t, "create project", err)

	id := uuid.NewString()
	expired := make(chan struct{})
	close(expired)
	srv.Sources.Mutations.SyncWindow = func(context.Context) <-chan struct{} { return expired }

	attempt1Held, release1 := make(chan struct{}), make(chan struct{})
	attempt2Held, release2 := make(chan struct{}), make(chan struct{})
	var release1Once, release2Once sync.Once
	unblock1 := func() { release1Once.Do(func() { close(release1) }) }
	unblock2 := func() { release2Once.Do(func() { close(release2) }) }
	t.Cleanup(unblock1)
	t.Cleanup(unblock2)

	var attempts atomic.Int32
	srv.Sources.Mutations.FileOperations.HoldBeforeWorkForTest(func(ctx context.Context, req fileops.Request) {
		if req.ID != id {
			return
		}
		switch attempts.Add(1) {
		case 1:
			close(attempt1Held)
			select {
			case <-release1:
			case <-ctx.Done():
			}
		case 2:
			close(attempt2Held)
			select {
			case <-release2:
			case <-ctx.Done():
			}
		}
	})

	terminals := make(chan fileops.Request, 4)
	srv.Sources.Mutations.FileOperations.Observe(func(req fileops.Request) {
		if req.ID == id && req.Terminal() {
			terminals <- req
		}
	})

	body, err := json.Marshal(map[string]string{"operation_id": id, "root_id": p.Roots[0].ID, "from": "source", "to": "copy"})
	testutil.FailErr(t, "encode copy", err)

	// Delayed original fails once released because the source file is absent.
	first := httptest.NewRecorder()
	srv.ServeHTTP(first, contractfixture.NewAuthedRequest(http.MethodPost, "/v1/projects/"+p.ID+"/source/copy?checkout_target=project", bytes.NewReader(body)))
	if first.Code != http.StatusAccepted {
		t.Fatalf("delayed initial copy status = %d, want 202 (body=%s)", first.Code, first.Body.String())
	}
	var firstDTO wire.SourceOperationStatus
	testutil.FailErr(t, "decode initial accepted status", json.Unmarshal(first.Body.Bytes(), &firstDTO))
	if firstDTO.OperationID != id || firstDTO.Complete {
		t.Fatalf("initial accepted DTO = %+v, want incomplete operation %q", firstDTO, id)
	}
	select {
	case <-attempt1Held:
	case <-t.Context().Done():
		t.Fatal("initial copy did not enter deterministic hold")
	}
	unblock1()
	failedDTO := awaitTerminalSourceOperation(t, srv, p.ID, id, terminals, wire.SourceOperationStateFailed, http.StatusNotFound)
	if failedDTO.Error == nil {
		t.Fatalf("failed copy DTO = %+v, want recorded error", failedDTO)
	}

	// Seed the source and retry without a Content-Type header; the server must
	// restore JSON body metadata and accept asynchronously before effects land.
	testutil.FailErr(t, "create source", os.WriteFile(filepath.Join(root, "source"), []byte("retry content"), 0o600))
	retry := httptest.NewRecorder()
	request := contractfixture.NewAuthedRequest(http.MethodPost, "/v1/projects/"+p.ID+"/source/operations/"+id+"/retry", nil)
	request.Header.Del("Content-Type")
	srv.ServeHTTP(retry, request)
	if retry.Code != http.StatusAccepted {
		t.Fatalf("retry status = %d, want 202 (body=%s)", retry.Code, retry.Body.String())
	}
	var retryDTO wire.SourceOperationStatus
	testutil.FailErr(t, "decode retry accepted status", json.Unmarshal(retry.Body.Bytes(), &retryDTO))
	if retryDTO.OperationID != id || retryDTO.Complete {
		t.Fatalf("retry accepted DTO = %+v, want incomplete operation %q before durable completion", retryDTO, id)
	}
	select {
	case <-attempt2Held:
	case <-t.Context().Done():
		t.Fatal("retry copy did not enter deterministic hold")
	}
	if _, err := os.Stat(filepath.Join(root, "copy")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("copy target stat while retry held = %v, want not-exist before durable completion", err)
	}
	unblock2()
	completedDTO := awaitTerminalSourceOperation(t, srv, p.ID, id, terminals, wire.SourceOperationStateCompleted, http.StatusOK)
	if completedDTO.Error != nil {
		t.Fatalf("completed retry DTO = %+v, want nil error", completedDTO)
	}

	content, err := os.ReadFile(filepath.Join(root, "copy"))
	testutil.FailErr(t, "read copied file", err)
	if string(content) != "retry content" {
		t.Fatalf("copy content = %q, want %q", content, "retry content")
	}
}

func TestSourceRequestPublishesEveryPersistedState(t *testing.T) {
	hub := events.NewMemoryHub()
	srv := contractfixture.NewTestServerWithWorkflows(t, func(d *hostapi.Dependencies) { d.Host.Events = hub })
	root := t.TempDir()
	p, err := projecttest.CreateWithRoot(t.Context(), srv.Sources.Workspace.ProjectRegistry, root)
	testutil.FailErr(t, "create project", err)
	testutil.FailErr(t, "seed source", os.WriteFile(filepath.Join(root, "file"), []byte("kept"), 0o600))
	stream, unsubscribe, err := hub.Subscribe(t.Context(), events.Subscription{Project: p.ID, Viewer: testutil.HostOwner()})
	testutil.FailErr(t, "subscribe", err)
	t.Cleanup(unsubscribe)

	id := uuid.NewString()
	path := "/v1/projects/" + p.ID + "/source?path=file&root_id=" + p.Roots[0].ID + "&operation_id=" + id + "&checkout_target=project"
	response := httptest.NewRecorder()
	srv.ServeHTTP(response, contractfixture.NewAuthedRequest(http.MethodDelete, path, nil))
	// The handler answers the delete inline when it finishes within its wait window and
	// otherwise hands back the running request; either way every state must still publish.
	if response.Code != http.StatusNoContent && response.Code != http.StatusAccepted {
		t.Fatalf("delete=%d body=%s", response.Code, response.Body.String())
	}

	// The list endpoint is a seed; every later state reaches Den as an event.
	states := map[wire.SourceOperationState]bool{}
	for !states[wire.SourceOperationStateCompleted] {
		select {
		case envelope := <-stream:
			if envelope.Topic != wire.EventTopicSourceOperation {
				continue
			}
			var event wire.SourceOperationEvent
			testutil.FailErr(t, "decode event", json.Unmarshal(envelope.Data, &event))
			if event.ProjectID != p.ID || event.Operation.OperationID != id {
				t.Fatalf("event scope=%+v", event)
			}
			states[event.Operation.State] = true
		case <-t.Context().Done():
			t.Fatalf("states seen = %v", states)
		}
	}
	if !states[wire.SourceOperationStateQueued] || !states[wire.SourceOperationStateRunning] {
		t.Fatalf("states seen = %v", states)
	}
}

func TestSourceRequestReplayMatchesAcceptedFirstAnswer(t *testing.T) {
	database := testdbfixture.Open(t, "source-requests-replay.db")
	withDB := func(d *hostapi.Dependencies) {
		d.Core.Database = database
		d.Core.Projects = project.NewSQLRegistry(database)
	}
	srv := contractfixture.NewTestServerWithWorkflows(t, withDB)
	root := t.TempDir()
	p, err := projecttest.CreateWithRoot(t.Context(), srv.Sources.Workspace.ProjectRegistry, root)
	testutil.FailErr(t, "create project", err)

	held, release := make(chan struct{}), make(chan struct{})
	var releaseOnce sync.Once
	unblock := func() { releaseOnce.Do(func() { close(release) }) }
	t.Cleanup(unblock)

	id := uuid.NewString()
	completed := make(chan struct{})
	var completeOnce sync.Once
	srv.Sources.Mutations.FileOperations.Observe(func(req fileops.Request) {
		if req.ID == id && req.Terminal() {
			completeOnce.Do(func() { close(completed) })
		}
	})
	srv.Sources.Mutations.FileOperations.HoldBeforeWorkForTest(func(ctx context.Context, req fileops.Request) {
		if req.ID != id {
			return
		}
		close(held)
		select {
		case <-release:
		case <-ctx.Done():
		}
	})
	expired := make(chan struct{})
	close(expired)
	srv.Sources.Mutations.SyncWindow = func(context.Context) <-chan struct{} { return expired }

	body, err := json.Marshal(wire.CreateProjectSourceEntryRequest{
		OperationID: id,
		RootID:      p.Roots[0].ID,
		Path:        "created.txt",
		Kind:        "file",
	})
	testutil.FailErr(t, "encode create request", err)
	url := "/v1/projects/" + p.ID + "/source?checkout_target=project"

	first := httptest.NewRecorder()
	srv.ServeHTTP(first, contractfixture.NewAuthedRequest(http.MethodPost, url, bytes.NewReader(body)))
	if first.Code != http.StatusAccepted {
		t.Fatalf("first status = %d, want 202 (body=%s)", first.Code, first.Body.String())
	}
	var firstDTO wire.SourceOperationStatus
	testutil.FailErr(t, "decode first 202 DTO", json.Unmarshal(first.Body.Bytes(), &firstDTO))
	if firstDTO.OperationID != id {
		t.Fatalf("first DTO operation_id = %q, want %q", firstDTO.OperationID, id)
	}

	// Wait until the worker is held, then verify an in-flight replay also answers 202.
	select {
	case <-held:
	case <-t.Context().Done():
		t.Fatal("operation did not enter hold")
	}
	inFlightReplay := httptest.NewRecorder()
	srv.ServeHTTP(inFlightReplay, contractfixture.NewAuthedRequest(http.MethodPost, url, bytes.NewReader(body)))
	if inFlightReplay.Code != http.StatusAccepted {
		t.Fatalf("in-flight replay status = %d, want 202 (body=%s)", inFlightReplay.Code, inFlightReplay.Body.String())
	}

	// Let the operation complete and verify a post-completion replay still answers 202.
	unblock()
	select {
	case <-completed:
	case <-t.Context().Done():
		t.Fatal("operation did not reach terminal state")
	}
	afterReplay := httptest.NewRecorder()
	srv.ServeHTTP(afterReplay, contractfixture.NewAuthedRequest(http.MethodPost, url, bytes.NewReader(body)))
	if afterReplay.Code != http.StatusAccepted {
		t.Fatalf("post-completion replay status = %d, want 202 (body=%s)", afterReplay.Code, afterReplay.Body.String())
	}
	var afterDTO wire.SourceOperationStatus
	testutil.FailErr(t, "decode post-completion 202 DTO", json.Unmarshal(afterReplay.Body.Bytes(), &afterDTO))
	if afterDTO.OperationID != id || !afterDTO.Complete || afterDTO.State != "completed" {
		t.Fatalf("post-completion DTO = %+v, want completed operation %q", afterDTO, id)
	}

	// Simulate a host restart against the same persisted database and verify a retry still answers 202.
	restarted := contractfixture.NewTestServerWithWorkflows(t, withDB)
	never := make(chan struct{})
	restarted.Sources.Mutations.SyncWindow = func(context.Context) <-chan struct{} { return never }
	restartReplay := httptest.NewRecorder()
	restarted.ServeHTTP(restartReplay, contractfixture.NewAuthedRequest(http.MethodPost, url, bytes.NewReader(body)))
	if restartReplay.Code != http.StatusAccepted {
		t.Fatalf("post-restart replay status = %d, want 202 (body=%s)", restartReplay.Code, restartReplay.Body.String())
	}
	var restartDTO wire.SourceOperationStatus
	testutil.FailErr(t, "decode post-restart 202 DTO", json.Unmarshal(restartReplay.Body.Bytes(), &restartDTO))
	if restartDTO.OperationID != id || !restartDTO.Complete || restartDTO.State != "completed" {
		t.Fatalf("post-restart DTO = %+v, want completed operation %q", restartDTO, id)
	}
}

func TestSourceRequestReplayMatchesCompletedFirstAnswer(t *testing.T) {
	srv := contractfixture.NewTestServerWithWorkflows(t)
	root := t.TempDir()
	p, err := projecttest.CreateWithRoot(t.Context(), srv.Sources.Workspace.ProjectRegistry, root)
	testutil.FailErr(t, "create project", err)

	never := make(chan struct{})
	srv.Sources.Mutations.SyncWindow = func(context.Context) <-chan struct{} { return never }

	id := uuid.NewString()
	body, err := json.Marshal(wire.CreateProjectSourceEntryRequest{
		OperationID: id,
		RootID:      p.Roots[0].ID,
		Path:        "inline.txt",
		Kind:        "file",
	})
	testutil.FailErr(t, "encode create request", err)
	url := "/v1/projects/" + p.ID + "/source?checkout_target=project"

	first := httptest.NewRecorder()
	srv.ServeHTTP(first, contractfixture.NewAuthedRequest(http.MethodPost, url, bytes.NewReader(body)))
	if first.Code != http.StatusCreated {
		t.Fatalf("first status = %d, want 201 (body=%s)", first.Code, first.Body.String())
	}
	replay := httptest.NewRecorder()
	srv.ServeHTTP(replay, contractfixture.NewAuthedRequest(http.MethodPost, url, bytes.NewReader(body)))
	if replay.Code != http.StatusCreated {
		t.Fatalf("replay status = %d, want 201 (body=%s)", replay.Code, replay.Body.String())
	}
	if replay.Body.String() != first.Body.String() {
		t.Fatalf("replay body = %s, want %s", replay.Body.String(), first.Body.String())
	}
}

type durableSourceOpCase struct {
	name           string
	wantOperation  string
	method         string
	path           func(opID string) string
	body           func(opID string) []byte
	prepareFail    func()
	wantFailStatus int
	fixCondition   func()
	wantOKStatus   int
	verifyEffect   func()
}

func buildDurableSourceOpCases(
	t *testing.T,
	srv *hostapi.Server,
	projectID, root, rootID, seedRenameID string,
	watchOp func(string) chan fileops.Request,
	serveAsync func(*http.Request) *httptest.ResponseRecorder,
	mustJSON func(any) []byte,
) []durableSourceOpCase {
	t.Helper()
	cases := buildDurableHistoryOpCases(t, srv, projectID, root, rootID, seedRenameID, watchOp, serveAsync, mustJSON)
	return append(cases, buildDurableEntryOpCases(t, projectID, root, rootID, mustJSON)...)
}

func buildDurableHistoryOpCases(
	t *testing.T,
	srv *hostapi.Server,
	projectID, root, rootID, seedRenameID string,
	watchOp func(string) chan fileops.Request,
	serveAsync func(*http.Request) *httptest.ResponseRecorder,
	mustJSON func(any) []byte,
) []durableSourceOpCase {
	t.Helper()
	var extraRenameID, redoSeedID string
	return []durableSourceOpCase{
		{
			name:          "undo",
			wantOperation: "undoProjectSourceHistory",
			method:        http.MethodPost,
			path: func(string) string {
				return "/v1/projects/" + projectID + "/source/history/undo?checkout_target=project"
			},
			body: func(opID string) []byte {
				return mustJSON(wire.SourceHistoryMutationRequest{
					OperationID: opID, ExpectedEntryID: seedRenameID,
				})
			},
			prepareFail: func() {
				// Push a newer rename on top of seedRenameID so expected_entry_id fails first.
				testutil.FailErr(t, "seed extra file", os.WriteFile(filepath.Join(root, "extra.txt"), []byte("tmp"), 0o600))
				extraRenameID = uuid.NewString()
				extraCh := watchOp(extraRenameID)
				rec := serveAsync(contractfixture.NewAuthedRequest(http.MethodPost, "/v1/projects/"+projectID+"/source/rename?checkout_target=project", bytes.NewReader(mustJSON(wire.RenameProjectSourceRequest{
					OperationID: extraRenameID, RootID: rootID, From: "extra.txt", To: "extra-moved.txt",
				}))))
				if rec.Code != http.StatusAccepted {
					t.Fatalf("extra rename status = %d, want 202 (body=%s)", rec.Code, rec.Body.String())
				}
				awaitTerminalSourceOperation(t, srv, projectID, extraRenameID, extraCh, wire.SourceOperationStateCompleted, http.StatusOK)
			},
			wantFailStatus: http.StatusConflict,
			fixCondition: func() {
				// Undo extraRenameID so seedRenameID is once again the undo head.
				undoExtraID := uuid.NewString()
				undoExtraCh := watchOp(undoExtraID)
				rec := serveAsync(contractfixture.NewAuthedRequest(http.MethodPost, "/v1/projects/"+projectID+"/source/history/undo?checkout_target=project", bytes.NewReader(mustJSON(wire.SourceHistoryMutationRequest{
					OperationID: undoExtraID, ExpectedEntryID: extraRenameID,
				}))))
				if rec.Code != http.StatusAccepted {
					t.Fatalf("undo extra rename status = %d, want 202 (body=%s)", rec.Code, rec.Body.String())
				}
				awaitTerminalSourceOperation(t, srv, projectID, undoExtraID, undoExtraCh, wire.SourceOperationStateCompleted, http.StatusOK)
			},
			wantOKStatus: http.StatusOK,
			verifyEffect: func() {
				raw, err := os.ReadFile(filepath.Join(root, "hist.txt"))
				testutil.FailErr(t, "read undone file", err)
				if string(raw) != "history-bytes" {
					t.Fatalf("undone file = %q, want %q", raw, "history-bytes")
				}
			},
		},
		{
			name:          "redo",
			wantOperation: "redoProjectSourceHistory",
			method:        http.MethodPost,
			path: func(string) string {
				return "/v1/projects/" + projectID + "/source/history/redo?checkout_target=project"
			},
			body: func(opID string) []byte {
				return mustJSON(wire.SourceHistoryMutationRequest{
					OperationID: opID, ExpectedEntryID: redoSeedID,
				})
			},
			prepareFail: func() {
				// Seed an independent rename so redo does not depend on undo subtest order;
				// history.Redo is empty right after rename, so the first redo attempt fails with 409.
				testutil.FailErr(t, "seed redo file", os.WriteFile(filepath.Join(root, "redo-hist.txt"), []byte("redo-bytes"), 0o600))
				redoSeedID = uuid.NewString()
				seedCh := watchOp(redoSeedID)
				rec := serveAsync(contractfixture.NewAuthedRequest(http.MethodPost, "/v1/projects/"+projectID+"/source/rename?checkout_target=project", bytes.NewReader(mustJSON(wire.RenameProjectSourceRequest{
					OperationID: redoSeedID, RootID: rootID, From: "redo-hist.txt", To: "moved/redo-hist.txt",
				}))))
				if rec.Code != http.StatusAccepted {
					t.Fatalf("seed redo rename status = %d, want 202 (body=%s)", rec.Code, rec.Body.String())
				}
				awaitTerminalSourceOperation(t, srv, projectID, redoSeedID, seedCh, wire.SourceOperationStateCompleted, http.StatusOK)
			},
			wantFailStatus: http.StatusConflict,
			fixCondition: func() {
				// Undo redoSeedID so redoSeedID is at the redo head.
				prepUndoID := uuid.NewString()
				prepUndoCh := watchOp(prepUndoID)
				rec := serveAsync(contractfixture.NewAuthedRequest(http.MethodPost, "/v1/projects/"+projectID+"/source/history/undo?checkout_target=project", bytes.NewReader(mustJSON(wire.SourceHistoryMutationRequest{
					OperationID: prepUndoID, ExpectedEntryID: redoSeedID,
				}))))
				if rec.Code != http.StatusAccepted {
					t.Fatalf("prep undo status = %d, want 202 (body=%s)", rec.Code, rec.Body.String())
				}
				awaitTerminalSourceOperation(t, srv, projectID, prepUndoID, prepUndoCh, wire.SourceOperationStateCompleted, http.StatusOK)
			},
			wantOKStatus: http.StatusOK,
			verifyEffect: func() {
				raw, err := os.ReadFile(filepath.Join(root, "moved", "redo-hist.txt"))
				testutil.FailErr(t, "read redone file", err)
				if string(raw) != "redo-bytes" {
					t.Fatalf("redone file = %q, want %q", raw, "redo-bytes")
				}
			},
		},
	}
}

func buildDurableEntryOpCases(
	t *testing.T,
	projectID, root, rootID string,
	mustJSON func(any) []byte,
) []durableSourceOpCase {
	t.Helper()
	return []durableSourceOpCase{
		{
			name:          "create",
			wantOperation: "createProjectSourceEntry",
			method:        http.MethodPost,
			path:          func(string) string { return "/v1/projects/" + projectID + "/source?checkout_target=project" },
			body: func(opID string) []byte {
				return mustJSON(wire.CreateProjectSourceEntryRequest{
					OperationID: opID, RootID: rootID, Path: "created-retry.txt", Kind: "file",
				})
			},
			prepareFail: func() {
				testutil.FailErr(t, "seed blocker", os.WriteFile(filepath.Join(root, "created-retry.txt"), []byte("blocker"), 0o600))
			},
			wantFailStatus: http.StatusConflict,
			fixCondition: func() {
				testutil.FailErr(t, "remove blocker", os.Remove(filepath.Join(root, "created-retry.txt")))
			},
			wantOKStatus: http.StatusCreated,
			verifyEffect: func() {
				info, err := os.Stat(filepath.Join(root, "created-retry.txt"))
				if err != nil {
					t.Fatalf("created-retry.txt missing after retry: %v", err)
				}
				if !info.Mode().IsRegular() {
					t.Fatalf("created-retry.txt mode = %v, want regular file", info.Mode())
				}
			},
		},
		{
			name:          "delete",
			wantOperation: "deleteProjectSource",
			method:        http.MethodDelete,
			path: func(opID string) string {
				return "/v1/projects/" + projectID + "/source?path=delete-retry.txt&root_id=" + rootID + "&operation_id=" + opID + "&checkout_target=project"
			},
			body:           func(string) []byte { return nil },
			prepareFail:    func() {},
			wantFailStatus: http.StatusNotFound,
			fixCondition: func() {
				testutil.FailErr(t, "seed delete target", os.WriteFile(filepath.Join(root, "delete-retry.txt"), []byte("bye"), 0o600))
			},
			wantOKStatus: http.StatusNoContent,
			verifyEffect: func() {
				if _, err := os.Stat(filepath.Join(root, "delete-retry.txt")); !errors.Is(err, os.ErrNotExist) {
					t.Fatalf("delete-retry.txt stat after retry = %v, want not-exist", err)
				}
			},
		},
		{
			name:          "rename",
			wantOperation: "renameProjectSource",
			method:        http.MethodPost,
			path:          func(string) string { return "/v1/projects/" + projectID + "/source/rename?checkout_target=project" },
			body: func(opID string) []byte {
				return mustJSON(wire.RenameProjectSourceRequest{
					OperationID: opID, RootID: rootID, From: "rename-src.txt", To: "rename-dst.txt",
				})
			},
			prepareFail:    func() {},
			wantFailStatus: http.StatusNotFound,
			fixCondition: func() {
				testutil.FailErr(t, "seed rename source", os.WriteFile(filepath.Join(root, "rename-src.txt"), []byte("renamed"), 0o600))
			},
			wantOKStatus: http.StatusOK,
			verifyEffect: func() {
				raw, err := os.ReadFile(filepath.Join(root, "rename-dst.txt"))
				testutil.FailErr(t, "read renamed target", err)
				if string(raw) != "renamed" {
					t.Fatalf("renamed target = %q, want %q", raw, "renamed")
				}
				if _, err := os.Stat(filepath.Join(root, "rename-src.txt")); !errors.Is(err, os.ErrNotExist) {
					t.Fatalf("rename-src.txt stat after rename retry = %v, want not-exist", err)
				}
			},
		},
		{
			name:          "copy",
			wantOperation: "copyProjectSource",
			method:        http.MethodPost,
			path:          func(string) string { return "/v1/projects/" + projectID + "/source/copy?checkout_target=project" },
			body: func(opID string) []byte {
				return mustJSON(wire.CopyProjectSourceRequest{
					OperationID: opID, RootID: rootID, From: "copy-src.txt", To: "copy-dst.txt",
				})
			},
			prepareFail:    func() {},
			wantFailStatus: http.StatusNotFound,
			fixCondition: func() {
				testutil.FailErr(t, "seed copy source", os.WriteFile(filepath.Join(root, "copy-src.txt"), []byte("copied"), 0o600))
			},
			wantOKStatus: http.StatusOK,
			verifyEffect: func() {
				raw, err := os.ReadFile(filepath.Join(root, "copy-dst.txt"))
				testutil.FailErr(t, "read copied target", err)
				if string(raw) != "copied" {
					t.Fatalf("copied target = %q, want %q", raw, "copied")
				}
				srcRaw, err := os.ReadFile(filepath.Join(root, "copy-src.txt"))
				testutil.FailErr(t, "read copy source after copy retry", err)
				if string(srcRaw) != "copied" {
					t.Fatalf("copy-src.txt = %q, want %q", srcRaw, "copied")
				}
			},
		},
	}
}

func TestDurableSourceOperationsRetryAllSixKindsAndExcludeSynchronousReplace(t *testing.T) {
	ledger, database, withLedger := contractfixture.TestSourceLedger(t)
	srv := contractfixture.NewTestServerWithWorkflows(t, withLedger, contractfixture.WithSessionStore(sessionstore.NewSQL(database)), func(d *hostapi.Dependencies) {
		d.Source.EditorDocuments = editordoc.New(editordoctest.NewStore(database), ledger, ledger.History, d.Core.Projects, documentcore.New)
	})
	root := t.TempDir()
	trashDir := t.TempDir()
	srv.Sources.Mutations.SourceMutations.Effects.SetTrashMover(func(_ context.Context, absPath string) (desktoptrash.Receipt, error) {
		dest := filepath.Join(trashDir, filepath.Base(absPath)+"-"+uuid.NewString())
		if err := os.Rename(absPath, dest); err != nil {
			return desktoptrash.Receipt{}, err
		}
		return desktoptrash.Receipt{Path: dest}, nil
	})
	p, err := projecttest.CreateWithRoot(t.Context(), srv.Sources.Workspace.ProjectRegistry, root)
	testutil.FailErr(t, "create project", err)
	rootID := p.Roots[0].ID

	// Hold background work while each async HTTP request is in flight so SyncWindow
	// deterministically returns 202 Accepted before the operation completes.
	var holdMu sync.Mutex
	var holdRelease chan struct{}
	srv.Sources.Mutations.FileOperations.HoldBeforeWorkForTest(func(ctx context.Context, _ fileops.Request) {
		holdMu.Lock()
		ch := holdRelease
		holdMu.Unlock()
		if ch == nil {
			return
		}
		select {
		case <-ch:
		case <-ctx.Done():
		}
	})
	expired := make(chan struct{})
	close(expired)
	srv.Sources.Mutations.SyncWindow = func(context.Context) <-chan struct{} { return expired }
	serveAsync := func(req *http.Request) *httptest.ResponseRecorder {
		release := make(chan struct{})
		holdMu.Lock()
		holdRelease = release
		holdMu.Unlock()
		rec := httptest.NewRecorder()
		srv.ServeHTTP(rec, req)
		close(release)
		return rec
	}

	var obsMu sync.Mutex
	obsChans := map[string]chan fileops.Request{}
	srv.Sources.Mutations.FileOperations.Observe(func(req fileops.Request) {
		if !req.Terminal() {
			return
		}
		obsMu.Lock()
		ch := obsChans[req.ID]
		obsMu.Unlock()
		if ch != nil {
			ch <- req
		}
	})
	watchOp := func(opID string) chan fileops.Request {
		ch := make(chan fileops.Request, 4)
		obsMu.Lock()
		obsChans[opID] = ch
		obsMu.Unlock()
		return ch
	}

	mustJSON := func(v any) []byte {
		raw, err := json.Marshal(v)
		testutil.FailErr(t, "marshal request", err)
		return raw
	}

	// Seed a committed rename so undo and redo have a real history entry ID.
	testutil.FailErr(t, "seed history note", os.WriteFile(filepath.Join(root, "hist.txt"), []byte("history-bytes"), 0o600))
	seedRenameID := uuid.NewString()
	seedCh := watchOp(seedRenameID)
	seedRec := serveAsync(contractfixture.NewAuthedRequest(http.MethodPost, "/v1/projects/"+p.ID+"/source/rename?checkout_target=project", bytes.NewReader(mustJSON(wire.RenameProjectSourceRequest{
		OperationID: seedRenameID, RootID: rootID, From: "hist.txt", To: "moved/hist.txt",
	}))))
	if seedRec.Code != http.StatusAccepted {
		t.Fatalf("seed rename status = %d, want 202 (body=%s)", seedRec.Code, seedRec.Body.String())
	}
	awaitTerminalSourceOperation(t, srv, p.ID, seedRenameID, seedCh, wire.SourceOperationStateCompleted, http.StatusOK)

	cases := buildDurableSourceOpCases(t, srv, p.ID, root, rootID, seedRenameID, watchOp, serveAsync, mustJSON)

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			tc.prepareFail()
			opID := uuid.NewString()
			ch := watchOp(opID)
			var bodyReader *bytes.Reader
			if raw := tc.body(opID); raw != nil {
				bodyReader = bytes.NewReader(raw)
			}
			var initReq *http.Request
			if bodyReader != nil {
				initReq = contractfixture.NewAuthedRequest(tc.method, tc.path(opID), bodyReader)
			} else {
				initReq = contractfixture.NewAuthedRequest(tc.method, tc.path(opID), nil)
			}
			initRec := serveAsync(initReq)
			if initRec.Code != http.StatusAccepted {
				t.Fatalf("%s initial status = %d, want 202 (body=%s)", tc.name, initRec.Code, initRec.Body.String())
			}
			failedDTO := awaitTerminalSourceOperation(t, srv, p.ID, opID, ch, wire.SourceOperationStateFailed, tc.wantFailStatus)
			if failedDTO.Operation != tc.wantOperation {
				t.Fatalf("%s failed operation = %q, want %q", tc.name, failedDTO.Operation, tc.wantOperation)
			}

			tc.fixCondition()
			retryReq := contractfixture.NewAuthedRequest(http.MethodPost, "/v1/projects/"+p.ID+"/source/operations/"+opID+"/retry", nil)
			retryReq.Header.Del("Content-Type")
			retryRec := serveAsync(retryReq)
			if retryRec.Code != http.StatusAccepted {
				t.Fatalf("%s retry status = %d, want 202 (body=%s)", tc.name, retryRec.Code, retryRec.Body.String())
			}
			doneDTO := awaitTerminalSourceOperation(t, srv, p.ID, opID, ch, wire.SourceOperationStateCompleted, tc.wantOKStatus)
			if doneDTO.Operation != tc.wantOperation {
				t.Fatalf("%s completed operation = %q, want %q", tc.name, doneDTO.Operation, tc.wantOperation)
			}
			tc.verifyEffect()
		})
	}

	// Synchronous replace executes inline and is excluded from the durable retry table.
	testutil.FailErr(t, "seed sync file", os.WriteFile(filepath.Join(root, "sync.txt"), []byte("before"), 0o600))
	beforeSum := sha256.Sum256([]byte("before"))
	syncOpID := uuid.NewString()
	replaceRec := httptest.NewRecorder()
	srv.ServeHTTP(replaceRec, contractfixture.NewAuthedRequest(http.MethodPut, "/v1/projects/"+p.ID+"/source?checkout_target=project", bytes.NewReader(mustJSON(wire.PutProjectSourceRequest{
		OperationID: syncOpID, RootID: rootID, Path: "sync.txt", Content: "after",
		Encoding: "utf-8", BaseSHA256: hex.EncodeToString(beforeSum[:]),
	}))))
	if replaceRec.Code != http.StatusOK {
		t.Fatalf("synchronous replace status = %d, want 200 (body=%s)", replaceRec.Code, replaceRec.Body.String())
	}
	syncBytes, err := os.ReadFile(filepath.Join(root, "sync.txt"))
	testutil.FailErr(t, "read synchronously replaced file", err)
	if string(syncBytes) != "after" {
		t.Fatalf("sync.txt = %q, want %q", syncBytes, "after")
	}
	listRec := httptest.NewRecorder()
	srv.ServeHTTP(listRec, contractfixture.NewAuthedRequest(http.MethodGet, "/v1/projects/"+p.ID+"/source/operations", nil))
	if listRec.Code != http.StatusOK {
		t.Fatalf("list operations status = %d, want 200 (body=%s)", listRec.Code, listRec.Body.String())
	}
	var listed wire.SourceOperationList
	testutil.FailErr(t, "decode listed operations", json.Unmarshal(listRec.Body.Bytes(), &listed))
	if len(listed.Operations) < len(cases) {
		t.Fatalf("durable operations count = %d, want at least %d", len(listed.Operations), len(cases))
	}
	for _, op := range listed.Operations {
		if op.OperationID == syncOpID || op.Operation == "replaceProjectSource" {
			t.Fatalf("synchronous replaceProjectSource unexpectedly appeared in durable operation list: %+v", op)
		}
	}
}

func TestSourceRequestBodyLimitsAndLargeCreateRetryAfterRestart(t *testing.T) {
	t.Run("create with 2 MiB content succeeds", testSourceCreate2MiBSucceeds)
	t.Run("create over source content limit is rejected", testSourceCreateOverContentLimitRejected)
	t.Run("create over source body limit is rejected", testSourceCreateOverBodyLimitRejected)
	t.Run("retry after restart with 2 MiB payload succeeds", testSourceRetryAfterRestartWith2MiB)
	t.Run("non-content operation over 1 MiB is rejected", testSourceNonContentOver1MiBRejected)
}

func testSourceCreate2MiBSucceeds(t *testing.T) {
	srv := contractfixture.NewTestServerWithWorkflows(t)
	root := t.TempDir()
	p, err := projecttest.CreateWithRoot(t.Context(), srv.Sources.Workspace.ProjectRegistry, root)
	testutil.FailErr(t, "create project", err)

	never := make(chan struct{})
	srv.Sources.Mutations.SyncWindow = func(context.Context) <-chan struct{} { return never }

	content := strings.Repeat("a", 2<<20)
	wantSum := sha256.Sum256([]byte(content))
	body, err := json.Marshal(wire.CreateProjectSourceEntryRequest{
		OperationID: uuid.NewString(),
		RootID:      p.Roots[0].ID,
		Path:        "large-create.txt",
		Kind:        "file",
		Content:     content,
		Encoding:    "utf-8",
	})
	testutil.FailErr(t, "encode create request", err)

	rec := httptest.NewRecorder()
	srv.ServeHTTP(rec, contractfixture.NewAuthedRequest(http.MethodPost, "/v1/projects/"+p.ID+"/source?checkout_target=project", bytes.NewReader(body)))
	if rec.Code != http.StatusCreated {
		t.Fatalf("2 MiB create status = %d, want 201 (body=%s)", rec.Code, rec.Body.String())
	}
	var created wire.ProjectSourceEntryCreatedResponse
	testutil.FailErr(t, "decode create response", json.Unmarshal(rec.Body.Bytes(), &created))
	if created.Path != "large-create.txt" || created.SizeBytes == nil || *created.SizeBytes != int64(len(content)) || created.SHA256 != hex.EncodeToString(wantSum[:]) {
		t.Fatalf("created response = %+v, want path=large-create.txt size=%d sha256=%s", created, len(content), hex.EncodeToString(wantSum[:]))
	}
	disk, err := os.ReadFile(filepath.Join(root, "large-create.txt"))
	testutil.FailErr(t, "read created file", err)
	if string(disk) != content {
		t.Fatalf("created file length = %d, want %d", len(disk), len(content))
	}
}

func testSourceCreateOverContentLimitRejected(t *testing.T) {
	srv := contractfixture.NewTestServerWithWorkflows(t)
	root := t.TempDir()
	p, err := projecttest.CreateWithRoot(t.Context(), srv.Sources.Workspace.ProjectRegistry, root)
	testutil.FailErr(t, "create project", err)

	never := make(chan struct{})
	srv.Sources.Mutations.SyncWindow = func(context.Context) <-chan struct{} { return never }

	content := strings.Repeat("b", projectsource.SourceWriteMaxBytes+1)
	body, err := json.Marshal(wire.CreateProjectSourceEntryRequest{
		OperationID: uuid.NewString(),
		RootID:      p.Roots[0].ID,
		Path:        "over-content-limit.txt",
		Kind:        "file",
		Content:     content,
		Encoding:    "utf-8",
	})
	testutil.FailErr(t, "encode create request", err)

	rec := httptest.NewRecorder()
	srv.ServeHTTP(rec, contractfixture.NewAuthedRequest(http.MethodPost, "/v1/projects/"+p.ID+"/source?checkout_target=project", bytes.NewReader(body)))
	if rec.Code != http.StatusRequestEntityTooLarge {
		t.Fatalf("over-content-limit create status = %d, want 413 (body=%s)", rec.Code, rec.Body.String())
	}
	var errResp wire.ErrorResponse
	testutil.FailErr(t, "decode error response", json.Unmarshal(rec.Body.Bytes(), &errResp))
	if errResp.Code != wire.ApiErrorCodeSourceContentTooLarge {
		t.Fatalf("over-content-limit error code = %q, want %q", errResp.Code, wire.ApiErrorCodeSourceContentTooLarge)
	}
	if _, err := os.Stat(filepath.Join(root, "over-content-limit.txt")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("over-content-limit file stat = %v, want not-exist", err)
	}
}

func testSourceCreateOverBodyLimitRejected(t *testing.T) {
	srv := contractfixture.NewTestServerWithWorkflows(t)
	root := t.TempDir()
	p, err := projecttest.CreateWithRoot(t.Context(), srv.Sources.Workspace.ProjectRegistry, root)
	testutil.FailErr(t, "create project", err)

	limit := httpio.SourceJSONBodyLimit()
	prefix := `{"operation_id":"` + uuid.NewString() + `","root_id":"` + p.Roots[0].ID + `","path":"over-body-limit.txt","kind":"file","encoding":"utf-8","content":"`
	payload := make([]byte, int(limit)+1)
	copy(payload, prefix)
	for i := len(prefix); i < len(payload)-2; i++ {
		payload[i] = 'c'
	}
	payload[len(payload)-2] = '"'
	payload[len(payload)-1] = '}'

	rec := httptest.NewRecorder()
	srv.ServeHTTP(rec, contractfixture.NewAuthedRequest(http.MethodPost, "/v1/projects/"+p.ID+"/source?checkout_target=project", bytes.NewReader(payload)))
	if rec.Code != http.StatusRequestEntityTooLarge {
		t.Fatalf("over-body-limit create status = %d, want 413 (body=%s)", rec.Code, rec.Body.String())
	}
	var errResp wire.ErrorResponse
	testutil.FailErr(t, "decode error response", json.Unmarshal(rec.Body.Bytes(), &errResp))
	if errResp.Code != wire.ApiErrorCodeBodyTooLarge {
		t.Fatalf("over-body-limit error code = %q, want %q", errResp.Code, wire.ApiErrorCodeBodyTooLarge)
	}
	if _, err := os.Stat(filepath.Join(root, "over-body-limit.txt")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("over-body-limit file stat = %v, want not-exist", err)
	}
}

func testSourceRetryAfterRestartWith2MiB(t *testing.T) {
	database := testdbfixture.Open(t, "source-requests-large-retry.db")
	withDB := func(d *hostapi.Dependencies) {
		d.Core.Database = database
		d.Core.Projects = project.NewSQLRegistry(database)
	}
	srv := contractfixture.NewTestServerWithWorkflows(t, withDB)
	root := t.TempDir()
	p, err := projecttest.CreateWithRoot(t.Context(), srv.Sources.Workspace.ProjectRegistry, root)
	testutil.FailErr(t, "create project", err)

	expired := make(chan struct{})
	close(expired)
	srv.Sources.Mutations.SyncWindow = func(context.Context) <-chan struct{} { return expired }

	opID := uuid.NewString()
	terminals := make(chan fileops.Request, 4)
	srv.Sources.Mutations.FileOperations.Observe(func(req fileops.Request) {
		if req.ID == opID && req.Terminal() {
			terminals <- req
		}
	})

	// Keep the first attempt pending until the route acknowledges it.
	release := make(chan struct{})
	unblock := sync.OnceFunc(func() { close(release) })
	t.Cleanup(unblock)
	srv.Sources.Mutations.FileOperations.HoldBeforeWorkForTest(func(ctx context.Context, req fileops.Request) {
		if req.ID == opID {
			select {
			case <-release:
			case <-ctx.Done():
			}
		}
	})

	// Seed a blocker so the first attempt fails and stays retryable in the journal.
	targetPath := filepath.Join(root, "retry-large.txt")
	testutil.FailErr(t, "seed blocker", os.WriteFile(targetPath, []byte("blocker"), 0o600))

	content := strings.Repeat("r", 2<<20)
	body, err := json.Marshal(wire.CreateProjectSourceEntryRequest{
		OperationID: opID,
		RootID:      p.Roots[0].ID,
		Path:        "retry-large.txt",
		Kind:        "file",
		Content:     content,
		Encoding:    "utf-8",
	})
	testutil.FailErr(t, "encode create request", err)

	first := httptest.NewRecorder()
	srv.ServeHTTP(first, contractfixture.NewAuthedRequest(http.MethodPost, "/v1/projects/"+p.ID+"/source?checkout_target=project", bytes.NewReader(body)))
	if first.Code != http.StatusAccepted {
		t.Fatalf("initial large create status = %d, want 202 (body=%s)", first.Code, first.Body.String())
	}
	unblock()
	awaitTerminalSourceOperation(t, srv, p.ID, opID, terminals, wire.SourceOperationStateFailed, http.StatusConflict)

	// Clear the blocker and restart against the same persisted database.
	testutil.FailErr(t, "remove blocker", os.Remove(targetPath))
	restarted := contractfixture.NewTestServerWithWorkflows(t, withDB)
	restarted.Sources.Mutations.SyncWindow = func(context.Context) <-chan struct{} { return expired }
	testutil.FailErr(t, "recover operations after restart", restarted.Sources.Mutations.RecoverFileOperations(t.Context()))

	retryTerminals := make(chan fileops.Request, 4)
	restarted.Sources.Mutations.FileOperations.Observe(func(req fileops.Request) {
		if req.ID == opID && req.Terminal() {
			retryTerminals <- req
		}
	})

	retryReq := contractfixture.NewAuthedRequest(http.MethodPost, "/v1/projects/"+p.ID+"/source/operations/"+opID+"/retry", nil)
	retryReq.Header.Del("Content-Type")
	retryRec := httptest.NewRecorder()
	restarted.ServeHTTP(retryRec, retryReq)
	if retryRec.Code != http.StatusAccepted {
		t.Fatalf("post-restart retry status = %d, want 202 (body=%s)", retryRec.Code, retryRec.Body.String())
	}
	awaitTerminalSourceOperation(t, restarted, p.ID, opID, retryTerminals, wire.SourceOperationStateCompleted, http.StatusCreated)

	disk, err := os.ReadFile(targetPath)
	testutil.FailErr(t, "read retried file", err)
	if string(disk) != content {
		t.Fatalf("retried file length = %d, want %d", len(disk), len(content))
	}
}

func testSourceNonContentOver1MiBRejected(t *testing.T) {
	srv := contractfixture.NewTestServerWithWorkflows(t)
	root := t.TempDir()
	p, err := projecttest.CreateWithRoot(t.Context(), srv.Sources.Workspace.ProjectRegistry, root)
	testutil.FailErr(t, "create project", err)

	body, err := json.Marshal(wire.RenameProjectSourceRequest{
		OperationID: uuid.NewString(),
		RootID:      p.Roots[0].ID,
		From:        "a.txt",
		To:          strings.Repeat("x", httpio.MaxJSONBody+1024),
	})
	testutil.FailErr(t, "encode rename request", err)

	rec := httptest.NewRecorder()
	srv.ServeHTTP(rec, contractfixture.NewAuthedRequest(http.MethodPost, "/v1/projects/"+p.ID+"/source/rename?checkout_target=project", bytes.NewReader(body)))
	if rec.Code != http.StatusRequestEntityTooLarge {
		t.Fatalf("oversized rename status = %d, want 413 (body=%s)", rec.Code, rec.Body.String())
	}
	var errResp wire.ErrorResponse
	testutil.FailErr(t, "decode error response", json.Unmarshal(rec.Body.Bytes(), &errResp))
	if errResp.Code != wire.ApiErrorCodeBodyTooLarge {
		t.Fatalf("oversized rename error code = %q, want %q", errResp.Code, wire.ApiErrorCodeBodyTooLarge)
	}
}
