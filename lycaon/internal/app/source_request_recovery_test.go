package app

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/lycaon/lycaon/internal/fileops"
	"github.com/lycaon/lycaon/internal/projectsource"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/pkg/api"
)

func TestFileRequestRecoveryCompletesAfterLiveRecordingFailure(t *testing.T) {
	f := newSourceRecoveryApp(t)
	handler := f.app.Server.Sources.Mutations
	id, root := uuid.NewString(), f.project.Roots[0]
	var person string
	testutil.FailErr(t, "read host person", f.app.DB.QueryRowContext(t.Context(), "SELECT id FROM people WHERE role='owner'").Scan(&person))
	request := fileops.Request{
		ID: id, ProjectID: f.project.ID, PersonID: person, Operation: "createProjectSourceEntry", Method: "POST",
		URI: "/v1/projects/" + f.project.ID + "/source", InputDigest: id, RootScope: root.ID,
	}
	run, created, err := handler.FileOperations.Admit(t.Context(), request, false)
	testutil.FailErr(t, "admit create", err)
	if !created {
		t.Fatal("new request replayed")
	}
	f.interrupt(t, id, func() error {
		var liveErr error
		run.Execute(t.Context(), func(ctx context.Context) fileops.Outcome {
			ctx = projectsource.WithSourceEffect(ctx, func() error { return run.BeginEffect(ctx) })
			_, liveErr = handler.SourceMutations.Create(ctx, id, f.project, projectsource.SourceEntryCreateRequest{
				RootID: root.ID, Path: "created", Kind: projectsource.SourceEntryFile,
			})
			if liveErr == nil {
				return fileops.Outcome{Status: http.StatusCreated}
			}
			response := httptest.NewRecorder()
			f.app.Server.Sources.Workspace.WriteProjectSourceError(response, httptest.NewRequest(request.Method, request.URI, nil), liveErr)
			return fileops.Outcome{Status: response.Code, Body: response.Body.String()}
		})
		return liveErr
	})
	before, err := handler.FileOperations.Get(t.Context(), id)
	testutil.FailErr(t, "read live failure", err)
	if before.State != api.SourceOperationStateFailed || before.ResponseStatus < 400 || before.CompletedAt == nil {
		t.Fatalf("create with failed recording = %+v", before)
	}
	path := filepath.Join(root.Path, "created")
	file, err := os.Stat(path)
	testutil.FailErr(t, "read published file", err)
	testutil.FailErr(t, "close interrupted app", f.app.Close())
	f.app = nil
	f.start(t)
	f.status(t, id, projectsource.SourceMutationCommitted)
	result, err := f.app.Server.Sources.Mutations.FileOperations.Get(t.Context(), id)
	testutil.FailErr(t, "read completed request", err)
	if result.State != api.SourceOperationStateCompleted || result.ResponseStatus != http.StatusCreated ||
		result.Phase != before.Phase || result.CompletedAt == nil || !result.CompletedAt.Equal(*before.CompletedAt) {
		t.Fatalf("recovered create = %+v", result)
	}
	var entry api.ProjectSourceEntryCreatedResponse
	testutil.FailErr(t, "decode create result", json.Unmarshal([]byte(result.ResponseBody), &entry))
	after, err := os.Stat(path)
	testutil.FailErr(t, "read recovered file", err)
	if entry.Path != "created" || !os.SameFile(file, after) {
		t.Fatalf("recovered path = %q, same file = %v", entry.Path, os.SameFile(file, after))
	}
}

func TestFileRequestRecoveryReadsJournalResult(t *testing.T) {
	f := newSourceRecoveryApp(t)
	handler := f.app.Server.Sources.Mutations
	store := fileops.NewStore(f.app.DB)
	var person string
	testutil.FailErr(t, "read host person", f.app.DB.QueryRowContext(t.Context(), "SELECT id FROM people WHERE role='owner'").Scan(&person))
	for _, scenario := range []string{"committed", "failed", "missing"} {
		t.Run(scenario, func(t *testing.T) {
			id := uuid.NewString()
			root := f.project.Roots[0].ID
			if scenario != "missing" {
				ctx := t.Context()
				refused := errors.New("refused before publication")
				if scenario == "failed" {
					ctx = projectsource.WithSourceEffect(ctx, func() error { return refused })
				}
				_, err := handler.SourceMutations.Create(ctx, id, f.project, projectsource.SourceEntryCreateRequest{Path: scenario, RootID: root, Kind: projectsource.SourceEntryFile})
				if scenario == "failed" {
					if !errors.Is(err, refused) {
						t.Fatalf("create failure = %v", err)
					}
					f.status(t, id, projectsource.SourceMutationFailed)
				} else {
					testutil.FailErr(t, "create entry", err)
					f.status(t, id, projectsource.SourceMutationCommitted)
				}
			}
			now := time.Now().UTC()
			testutil.FailErr(t, "store request", store.Insert(t.Context(), fileops.Request{
				ID: id, ProjectID: f.project.ID, PersonID: person, Operation: "createProjectSourceEntry", Method: "POST",
				URI: "/v1/projects/" + f.project.ID + "/source", InputDigest: id, RootScope: root,
				State: api.SourceOperationStateRunning, Phase: api.SourceOperationPhaseApplying, CreatedAt: now, UpdatedAt: now,
			}))
			testutil.FailErr(t, "recover request", handler.RecoverFileOperations(t.Context()))
			result, err := store.Get(t.Context(), id)
			testutil.FailErr(t, "read recovery", err)
			if result.CompletedAt == nil || !result.CompletedAt.Equal(now) || result.Phase != api.SourceOperationPhaseApplying {
				t.Fatalf("progress lost: %+v", result)
			}
			if scenario == "committed" {
				var entry api.ProjectSourceEntryCreatedResponse
				testutil.FailErr(t, "decode completed request", json.Unmarshal([]byte(result.ResponseBody), &entry))
				if result.State != api.SourceOperationStateCompleted || result.ResponseStatus != http.StatusCreated || entry.Path != scenario {
					t.Fatalf("committed request = %+v", result)
				}
			} else if result.State != api.SourceOperationStateInterrupted || result.ResponseStatus != 0 {
				t.Fatalf("retryable request = %+v", result)
			}
		})
	}
}

func TestFileRequestRecoveryWaitsForReadableResult(t *testing.T) {
	f := newSourceRecoveryApp(t)
	id := f.interruptedUndo(t, false)
	for _, unreadable := range []bool{false, true} {
		if unreadable {
			_, err := f.app.DB.ExecContext(t.Context(), "UPDATE source_mutations SET plan_json='[]' WHERE id=?", id)
			testutil.FailErr(t, "damage pending plan", err)
		}
		if err := f.app.Server.Sources.Mutations.RecoverFileOperations(t.Context()); err == nil {
			t.Errorf("accepted unresolved result, unreadable=%v", unreadable)
		}
		f.request(t, id, api.SourceOperationStateRunning)
	}
}

func TestFileRequestRecoveryCorrectsInterruptedDivergenceOnce(t *testing.T) {
	f := newSourceRecoveryApp(t)
	id := f.interruptedUndo(t, false)
	store := fileops.NewStore(f.app.DB)
	prior, err := store.Get(t.Context(), id)
	testutil.FailErr(t, "read request", err)
	prior.State, prior.CompletedAt = api.SourceOperationStateInterrupted, &prior.UpdatedAt
	testutil.FailErr(t, "retain previous interruption", store.Update(t.Context(), prior))
	source := f.app.Server.Sources.Mutations
	testutil.FailErr(t, "recover published Undo", source.SourceMutations.Recover(t.Context()))
	testutil.FailErr(t, "correct interruption", source.RecoverFileOperations(t.Context()))
	f.request(t, id, api.SourceOperationStateFailed)
	got, err := store.Get(t.Context(), id)
	testutil.FailErr(t, "read correction", err)
	if got.CompletedAt == nil || !got.CompletedAt.Equal(*prior.CompletedAt) {
		t.Fatalf("correction changed completion time: %+v", got)
	}
	_, err = f.app.DB.ExecContext(t.Context(), "CREATE TRIGGER reject_rewrite BEFORE UPDATE ON source_file_requests BEGIN SELECT RAISE(ABORT,'already settled'); END")
	testutil.FailErr(t, "detect redundant writes", err)
	testutil.FailErr(t, "recover again", source.RecoverFileOperations(t.Context()))
	f.request(t, id, api.SourceOperationStateFailed)
}

func TestFileRequestRecoveryPreservesFinishedAnswers(t *testing.T) {
	f := newSourceRecoveryApp(t)
	handler := f.app.Server.Sources.Mutations
	store := fileops.NewStore(f.app.DB)
	now := time.Now().UTC()
	var person string
	testutil.FailErr(t, "read person", f.app.DB.QueryRowContext(t.Context(), "SELECT id FROM people WHERE role='owner'").Scan(&person))
	for _, state := range []api.SourceOperationState{api.SourceOperationStateFailed, api.SourceOperationStateCompleted, api.SourceOperationStateCanceled} {
		id := uuid.NewString()
		root := f.project.Roots[0].ID
		if state != api.SourceOperationStateFailed {
			_, err := handler.SourceMutations.Create(t.Context(), id, f.project, projectsource.SourceEntryCreateRequest{Path: string(state), RootID: root, Kind: projectsource.SourceEntryFile})
			testutil.FailErr(t, "create committed operation", err)
		}
		testutil.FailErr(t, "persist existing answer", store.Insert(t.Context(), fileops.Request{
			ID: id, ProjectID: f.project.ID, PersonID: person, Operation: "createProjectSourceEntry", Method: "POST",
			URI: "/v1/projects/" + f.project.ID + "/source", InputDigest: id, RootScope: root,
			State: state, Phase: api.SourceOperationPhaseApplying, CreatedAt: now, UpdatedAt: now, CompletedAt: &now,
		}))
		testutil.FailErr(t, "recover existing answer", handler.RecoverFileOperations(t.Context()))
		got, err := store.Get(t.Context(), id)
		testutil.FailErr(t, "read existing answer", err)
		if got.State != state || !got.UpdatedAt.Equal(now) {
			t.Fatalf("rewrote prior %s answer: %+v", state, got)
		}
	}
}
