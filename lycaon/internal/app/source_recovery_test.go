package app

import (
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/lycaon/lycaon/internal/api/sourceapi"
	"github.com/lycaon/lycaon/internal/app/configuration"
	"github.com/lycaon/lycaon/internal/bootrecovery"
	"github.com/lycaon/lycaon/internal/fileops"
	"github.com/lycaon/lycaon/internal/fseffect"
	"github.com/lycaon/lycaon/internal/project"
	"github.com/lycaon/lycaon/internal/projectsource"
	"github.com/lycaon/lycaon/internal/sourceeffect"
	"github.com/lycaon/lycaon/internal/sourcefeed"
	"github.com/lycaon/lycaon/internal/sourceledger"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/textfile"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/pkg/api"
)

type sourceRecoveryApp struct {
	app     *ServeApp
	config  configuration.Config
	project *project.Project
}

func newSourceRecoveryApp(t *testing.T) *sourceRecoveryApp {
	t.Helper()
	t.Setenv("LYCAON_LLM_MOCK", "1")
	t.Setenv("LYCAON_API_TOKEN", "test-token")
	f := &sourceRecoveryApp{config: recoveryTestConfig(t)}
	t.Cleanup(func() {
		if f.app != nil {
			testutil.FailErr(t, "close app", f.app.Close())
		}
	})
	f.start(t)
	id, root := uuid.NewString(), t.TempDir()
	rootID := testdbseed.InsertProjectRoot(t, f.app.DB, id, root)
	f.project = &project.Project{ID: id, Roots: []project.Root{{ID: rootID, ProjectID: id, Path: root, IsPrimary: true}}}
	return f
}

func (f *sourceRecoveryApp) start(t *testing.T) {
	t.Helper()
	app, err := Build(t.Context(), f.config)
	testutil.FailErr(t, "start app with source recovery", err)
	f.app = app
	if app.DB == nil {
		t.Fatal("normal store was not opened")
	}
}

func (f *sourceRecoveryApp) status(t *testing.T, id string, want projectsource.SourceMutationStatus) {
	t.Helper()
	var got projectsource.SourceMutationStatus
	err := f.app.DB.QueryRowContext(t.Context(), "SELECT status FROM source_mutations WHERE id=?", id).Scan(&got)
	testutil.FailErr(t, "read source operation", err)
	if got != want {
		t.Fatalf("source operation %s = %s, want %s", id, got, want)
	}
}

func (f *sourceRecoveryApp) interrupt(t *testing.T, id string, apply func() error) {
	t.Helper()
	_, err := f.app.DB.ExecContext(t.Context(), `CREATE TRIGGER stop_completion BEFORE UPDATE OF status ON source_mutations
 WHEN NEW.status='committed' BEGIN SELECT RAISE(ABORT,'recording unavailable'); END`)
	testutil.FailErr(t, "stop settlement after publication", err)
	if err := apply(); err == nil {
		t.Fatal("settlement unexpectedly succeeded")
	}
	_, err = f.app.DB.ExecContext(t.Context(), "DROP TRIGGER stop_completion")
	testutil.FailErr(t, "allow settlement", err)
	f.status(t, id, projectsource.SourceMutationFileApplied)
}

func (f *sourceRecoveryApp) changedSave(t *testing.T) string {
	t.Helper()
	root := f.project.Roots[0]
	file := filepath.Join(root.Path, "saved")
	testutil.FailErr(t, "create saved file", os.WriteFile(file, []byte("before"), 0o600))
	id := uuid.NewString()
	f.interrupt(t, id, func() error {
		_, err := f.app.Server.Sources.Mutations.SourceMutations.Write(t.Context(), id, f.project, projectsource.SourceWriteRequest{
			RootID: root.ID, Path: "saved", Content: "after", Encoding: textfile.UTF8, BaseSHA256: textfile.SHA256([]byte("before")),
		})
		return err
	})
	testutil.FailErr(t, "change saved file", os.WriteFile(file, []byte("later"), 0o600))
	return id
}

func (f *sourceRecoveryApp) interruptedUndo(t *testing.T, unreadable bool) string {
	t.Helper()
	root := f.project.Roots[0]
	dir := filepath.Join(root.Path, "folder")
	file := filepath.Join(dir, "item")
	testutil.FailErr(t, "create source folder", os.Mkdir(dir, 0o700))
	testutil.FailErr(t, "create source", os.WriteFile(file, []byte("saved"), 0o600))
	limits, err := toolcontract.CatalogProgramMemoryLimits()
	testutil.FailErr(t, "read memory limits", err)
	memory, err := toolcontract.NewProgramMemory(limits)
	testutil.FailErr(t, "allocate removal memory", err)
	mutations := f.app.Server.Sources.Mutations.SourceMutations
	entry, err := mutations.RemoveEntry(t.Context(), sourceeffect.Removal{
		RootPath: root.Path, Memory: memory, ReviewedKind: fseffect.RemoveFile, ReviewedSHA256: textfile.SHA256([]byte("saved")),
		Record: sourceledger.RecordInput{
			RecordLocation: sourceledger.RecordLocation{RootID: root.ID, Path: "folder/item"},
			ProjectID: f.project.ID, Op: api.SourceChangeOpDelete, Origin: api.SourceChangeOriginAgent,
			SessionID: uuid.NewString(), Turn: 1, ToolCallID: uuid.NewString(), ToolName: "delete",
		},
		Change: sourcefeed.Change{ProjectID: f.project.ID, WorkspaceID: f.project.WorkspaceID(), WorkspaceKind: api.SourceWorkspaceKindProject},
	})
	testutil.FailErr(t, "retain deleted item", err)
	id := uuid.NewString()
	f.interrupt(t, id, func() error {
		_, err := mutations.Undo(t.Context(), id, f.project, projectsource.SourceHistoryMutationRequest{ExpectedEntryID: entry})
		return err
	})
	var person, digest string
	err = f.app.DB.QueryRowContext(t.Context(), "SELECT json_extract(plan_json,'$.person_id'), input_digest FROM source_mutations WHERE id=?", id).Scan(&person, &digest)
	testutil.FailErr(t, "read interrupted Undo", err)
	now := time.Now().UTC()
	testutil.FailErr(t, "retain running request", fileops.NewStore(f.app.DB).Insert(t.Context(), fileops.Request{
		ID: id, ProjectID: f.project.ID, PersonID: person, Operation: "undoProjectSourceHistory", Method: "POST",
		URI: "/v1/projects/" + f.project.ID + "/source/history/undo", InputDigest: digest, RootScope: root.ID,
		State: api.SourceOperationStateRunning, Phase: api.SourceOperationPhaseApplying, CreatedAt: now, UpdatedAt: now,
	}))
	if unreadable {
		testutil.FailErr(t, "move restored folder", os.Rename(dir, dir+".saved"))
		testutil.FailErr(t, "make restored path unreadable", os.Symlink(dir, dir))
	} else {
		testutil.FailErr(t, "remove restored item", os.Remove(file))
	}
	return id
}

func (f *sourceRecoveryApp) request(t *testing.T, id string, want api.SourceOperationState) {
	t.Helper()
	request, err := f.app.Server.Sources.Mutations.FileOperations.Get(t.Context(), id)
	testutil.FailErr(t, "read recovered file request", err)
	if request.State != want || request.Terminal() != (request.CompletedAt != nil) {
		t.Fatalf("request state=%s status=%d completed=%v", request.State, request.ResponseStatus, request.CompletedAt)
	}
	if want == api.SourceOperationStateFailed {
		live := httptest.NewRecorder()
		f.app.Server.Sources.Workspace.WriteProjectSourceError(live, httptest.NewRequest("POST", request.URI, nil), projectsource.ErrSourceMutationDiverged)
		dto := sourceapi.SourceOperationDTO(request)
		if request.Phase != api.SourceOperationPhaseApplying || request.ResponseStatus != live.Code ||
			request.ResponseBody != live.Body.String() || dto.Error == nil || dto.Error.Code != api.ApiErrorCodeSourceMutationDiverged || dto.Error.Retryable {
			t.Fatalf("recovered failure differs from live: %+v, live %d %s", request, live.Code, live.Body.String())
		}
	}
}

func TestSourceRecoveryRegistry(t *testing.T) {
	for _, scenario := range []string{"removed", "changed", "journal failure", "mixed"} {
		t.Run(scenario, func(t *testing.T) {
			f := newSourceRecoveryApp(t)
			var save, undo string
			if scenario != "removed" {
				save = f.changedSave(t)
			}
			if scenario == "removed" || scenario == "mixed" {
				undo = f.interruptedUndo(t, scenario == "mixed")
			}
			if scenario == "journal failure" {
				_, err := f.app.DB.ExecContext(t.Context(), `CREATE TRIGGER reject_divergence BEFORE UPDATE OF status ON source_mutations
 WHEN NEW.status='diverged' BEGIN SELECT RAISE(ABORT,'journal unavailable'); END`)
				testutil.FailErr(t, "refuse divergence write", err)
			}
			blocked := scenario == "journal failure" || scenario == "mixed"
			report, err := f.app.recovery.Run(t.Context(), bootrecovery.PhaseBuild)
			testutil.FailErr(t, "run startup registry", err)
			if (report.Err() != nil) != blocked {
				t.Errorf("build recovery = %v", report.Err())
			}
			seen := make(map[string]bool)
			for _, result := range report.Outcomes {
				switch result.Name {
				case "source-mutations":
					if result.Skipped() || result.Degraded() != blocked {
						t.Errorf("mutation recovery = %+v", result)
					}
					if scenario == "mixed" && errors.Is(result.Err, projectsource.ErrSourceMutationDiverged) {
						t.Error("reported an already settled save as pending")
					}
				case "editor-documents", "source-file-requests":
					if result.Degraded() || result.Skipped() != blocked {
						t.Errorf("dependent recovery = %+v", result)
					}
				default:
					continue
				}
				seen[result.Name] = true
			}
			if len(seen) != 3 {
				t.Fatalf("source recovery entries = %v", seen)
			}
			if save != "" {
				status := projectsource.SourceMutationDiverged
				if scenario == "journal failure" {
					status = projectsource.SourceMutationFileApplied
				}
				f.status(t, save, status)
				data, err := os.ReadFile(filepath.Join(f.project.Roots[0].Path, "saved"))
				if err != nil || string(data) != "later" {
					t.Fatalf("recovered save = %q: %v", data, err)
				}
			}
			if undo != "" {
				if blocked {
					f.status(t, undo, projectsource.SourceMutationFileApplied)
					f.request(t, undo, api.SourceOperationStateRunning)
				} else {
					f.status(t, undo, projectsource.SourceMutationDiverged)
					f.request(t, undo, api.SourceOperationStateFailed)
				}
			}
		})
	}
}

func TestBuildOpensAfterRestoredItemDisappears(t *testing.T) {
	f := newSourceRecoveryApp(t)
	id := f.interruptedUndo(t, false)
	testutil.FailErr(t, "close interrupted app", f.app.Close())
	f.app = nil
	f.start(t)
	f.status(t, id, projectsource.SourceMutationDiverged)
	f.request(t, id, api.SourceOperationStateFailed)
	if _, err := os.Lstat(filepath.Join(f.project.Roots[0].Path, "folder", "item")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("unexpected restoration during boot: %v", err)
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
		_, err := handler.SourceMutations.Create(t.Context(), id, f.project, projectsource.SourceEntryCreateRequest{Path: string(state), RootID: root, Kind: projectsource.SourceEntryFile})
		testutil.FailErr(t, "create committed operation", err)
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
