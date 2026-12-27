package app

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"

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
