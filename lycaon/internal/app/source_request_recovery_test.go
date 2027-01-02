package app

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"maps"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/lycaon/lycaon/internal/fileops"
	"github.com/lycaon/lycaon/internal/projectsource"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/textfile"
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

func jsonObjectKeys(t *testing.T, label string, raw []byte) (map[string]any, []string) {
	t.Helper()
	var obj map[string]any
	testutil.FailErr(t, "decode "+label, json.Unmarshal(raw, &obj))
	keys := slices.Sorted(maps.Keys(obj))
	return obj, keys
}

func TestFileRequestRecoveryCreateEntryMatchesNormalResponse(t *testing.T) {
	filled := "hello\n"
	empty := ""
	cases := []struct {
		name     string
		kind     projectsource.SourceEntryKind
		content  *string
		encoding string
		wantKeys []string
		wantSHA  string
		wantSize *float64
	}{
		{
			name:     "filled_file",
			kind:     projectsource.SourceEntryFile,
			content:  &filled,
			encoding: textfile.UTF8,
			wantKeys: []string{"path", "sha256", "size_bytes"},
			wantSHA:  textfile.SHA256([]byte(filled)),
			wantSize: func() *float64 { v := float64(len(filled)); return &v }(),
		},
		{
			name:     "empty_file",
			kind:     projectsource.SourceEntryFile,
			content:  &empty,
			encoding: textfile.UTF8,
			wantKeys: []string{"path", "sha256", "size_bytes"},
			wantSHA:  textfile.SHA256(nil),
			wantSize: func() *float64 { v := float64(0); return &v }(),
		},
		{
			name:     "folder",
			kind:     projectsource.SourceEntryFolder,
			wantKeys: []string{"path"},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f := newSourceRecoveryApp(t)
			root := f.project.Roots[0]
			var person string
			testutil.FailErr(t, "read host person", f.app.DB.QueryRowContext(t.Context(), "SELECT id FROM people WHERE role='owner'").Scan(&person))

			// 1. Capture the normal HTTP response for the same entry kind and payload.
			never := make(chan struct{})
			f.app.Server.Sources.Mutations.SyncWindow = func(context.Context) <-chan struct{} { return never }
			livePayload := map[string]any{
				"operation_id": uuid.NewString(),
				"root_id":      root.ID,
				"path":         "live-" + tc.name,
				"kind":         string(tc.kind),
			}
			if tc.content != nil {
				livePayload["content"] = *tc.content
				livePayload["encoding"] = tc.encoding
			}
			liveBytes, err := json.Marshal(livePayload)
			testutil.FailErr(t, "encode live request", err)
			httpReq := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/v1/projects/"+f.project.ID+"/source?checkout_target=project", bytes.NewReader(liveBytes))
			httpReq.Header.Set("Authorization", "Bearer test-token")
			httpReq.Header.Set("Content-Type", "application/json")
			httpRec := httptest.NewRecorder()
			f.app.Server.ServeHTTP(httpRec, httpReq)
			if httpRec.Code != http.StatusCreated {
				t.Fatalf("normal create status = %d, want 201; body=%s", httpRec.Code, httpRec.Body.String())
			}
			normalObj, normalKeys := jsonObjectKeys(t, "normal create response", httpRec.Body.Bytes())

			// 2. Commit the same kind/payload, interrupt before recording completion, and restart.
			handler := f.app.Server.Sources.Mutations
			recID := uuid.NewString()
			recPath := "recovered-" + tc.name
			request := fileops.Request{
				ID: recID, ProjectID: f.project.ID, PersonID: person, Operation: "createProjectSourceEntry", Method: "POST",
				URI: "/v1/projects/" + f.project.ID + "/source", InputDigest: recID, RootScope: root.ID,
			}
			run, created, err := handler.FileOperations.Admit(t.Context(), request, false)
			testutil.FailErr(t, "admit create", err)
			if !created {
				t.Fatal("new request replayed")
			}
			f.interrupt(t, recID, func() error {
				var liveErr error
				run.Execute(t.Context(), func(ctx context.Context) fileops.Outcome {
					ctx = projectsource.WithSourceEffect(ctx, func() error { return run.BeginEffect(ctx) })
					_, liveErr = handler.SourceMutations.Create(ctx, recID, f.project, projectsource.SourceEntryCreateRequest{
						RootID: root.ID, Path: recPath, Kind: tc.kind, Content: tc.content, Encoding: tc.encoding,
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

			testutil.FailErr(t, "close interrupted app", f.app.Close())
			f.app = nil
			f.start(t)
			f.status(t, recID, projectsource.SourceMutationCommitted)

			recovered, err := f.app.Server.Sources.Mutations.FileOperations.Get(t.Context(), recID)
			testutil.FailErr(t, "read recovered request", err)
			if recovered.State != api.SourceOperationStateCompleted || recovered.ResponseStatus != http.StatusCreated {
				t.Fatalf("recovered create = %+v, want completed 201", recovered)
			}
			recoveredObj, recoveredKeys := jsonObjectKeys(t, "recovered create response", []byte(recovered.ResponseBody))

			if !slices.Equal(normalKeys, tc.wantKeys) {
				t.Errorf("normal raw JSON keys = %v, want %v (body=%s)", normalKeys, tc.wantKeys, httpRec.Body.String())
			}
			if !slices.Equal(recoveredKeys, normalKeys) {
				t.Errorf("recovered raw JSON keys = %v, want normal keys %v (recovered=%s, normal=%s)", recoveredKeys, normalKeys, recovered.ResponseBody, httpRec.Body.String())
			}
			if !slices.Equal(recoveredKeys, tc.wantKeys) {
				t.Errorf("recovered raw JSON keys = %v, want %v (body=%s)", recoveredKeys, tc.wantKeys, recovered.ResponseBody)
			}
			if recoveredObj["path"] != recPath {
				t.Errorf("recovered path = %v, want %q", recoveredObj["path"], recPath)
			}
			if tc.wantSHA != "" {
				if normalObj["sha256"] != tc.wantSHA {
					t.Errorf("normal sha256 = %v, want %q", normalObj["sha256"], tc.wantSHA)
				}
				if recoveredObj["sha256"] != tc.wantSHA {
					t.Errorf("recovered sha256 = %v, want %q", recoveredObj["sha256"], tc.wantSHA)
				}
			}
			if tc.wantSize != nil {
				if normalObj["size_bytes"] != *tc.wantSize {
					t.Errorf("normal size_bytes = %v, want %v", normalObj["size_bytes"], *tc.wantSize)
				}
				if recoveredObj["size_bytes"] != *tc.wantSize {
					t.Errorf("recovered size_bytes = %v, want %v", recoveredObj["size_bytes"], *tc.wantSize)
				}
			}
		})
	}
}

func TestFileRequestRecoveryCreateEntryLegacyJournalWithoutDigest(t *testing.T) {
	f := newSourceRecoveryApp(t)
	handler := f.app.Server.Sources.Mutations
	store := fileops.NewStore(f.app.DB)
	root := f.project.Roots[0]
	var person string
	testutil.FailErr(t, "read host person", f.app.DB.QueryRowContext(t.Context(), "SELECT id FROM people WHERE role='owner'").Scan(&person))

	id := uuid.NewString()
	_, err := handler.SourceMutations.Create(t.Context(), id, f.project, projectsource.SourceEntryCreateRequest{
		RootID: root.ID, Path: "legacy.txt", Kind: projectsource.SourceEntryFile,
	})
	testutil.FailErr(t, "create legacy entry", err)
	f.status(t, id, projectsource.SourceMutationCommitted)

	// Simulate an older journal entry recorded before digest/size_bytes were stored.
	_, err = f.app.DB.ExecContext(t.Context(), "UPDATE source_mutations SET response_json=? WHERE id=?", `{"path":"legacy.txt"}`, id)
	testutil.FailErr(t, "rewrite journal to legacy shape", err)

	now := time.Now().UTC()
	testutil.FailErr(t, "store running request", store.Insert(t.Context(), fileops.Request{
		ID: id, ProjectID: f.project.ID, PersonID: person, Operation: "createProjectSourceEntry", Method: "POST",
		URI: "/v1/projects/" + f.project.ID + "/source", InputDigest: id, RootScope: root.ID,
		State: api.SourceOperationStateRunning, Phase: api.SourceOperationPhaseApplying, CreatedAt: now, UpdatedAt: now,
	}))

	testutil.FailErr(t, "close app before legacy recovery", f.app.Close())
	f.app = nil
	f.start(t)

	got, err := f.app.Server.Sources.Mutations.FileOperations.Get(t.Context(), id)
	testutil.FailErr(t, "read legacy recovered request", err)
	if got.State != api.SourceOperationStateCompleted || got.ResponseStatus != http.StatusCreated {
		t.Fatalf("legacy recovered create = %+v, want completed 201", got)
	}
	obj, keys := jsonObjectKeys(t, "legacy recovered create response", []byte(got.ResponseBody))
	if !slices.Equal(keys, []string{"path"}) || obj["path"] != "legacy.txt" {
		t.Fatalf("legacy recovered body = %s, want path-only legacy.txt", got.ResponseBody)
	}
}
