package sourcecontracts

import (
	"bytes"
	"encoding/json"
	"github.com/lycaon/lycaon/internal/workeridentity"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"testing"

	"github.com/google/uuid"
	hostapi "github.com/lycaon/lycaon/internal/api"
	contractfixture "github.com/lycaon/lycaon/internal/api/contractfixture"
	"github.com/lycaon/lycaon/internal/enginepaths"
	"github.com/lycaon/lycaon/internal/layeredfs"
	"github.com/lycaon/lycaon/internal/layeredfs/consumer"
	"github.com/lycaon/lycaon/internal/layeredfs/observation"
	"github.com/lycaon/lycaon/internal/project"
	"github.com/lycaon/lycaon/internal/projectsource"
	"github.com/lycaon/lycaon/internal/session/store"
	"github.com/lycaon/lycaon/internal/testdbfixture"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/worker"
	"github.com/lycaon/lycaon/internal/worker/workertest"

	"github.com/lycaon/lycaon/internal/workspace"
	wire "github.com/lycaon/lycaon/pkg/api"
)

// Minimal valid 1x1 PNG bytes for raw image read tests.
var tinyPNG = []byte{
	0x89, 0x50, 0x4e, 0x47, 0x0d, 0x0a, 0x1a, 0x0a,
	0x00, 0x00, 0x00, 0x0d, 0x49, 0x48, 0x44, 0x52,
	0x00, 0x00, 0x00, 0x01, 0x00, 0x00, 0x00, 0x01,
	0x08, 0x06, 0x00, 0x00, 0x00, 0x1f, 0x15, 0xc4,
	0x89, 0x00, 0x00, 0x00, 0x0a, 0x49, 0x44, 0x41,
	0x54, 0x78, 0x9c, 0x63, 0x00, 0x01, 0x00, 0x00,
	0x05, 0x00, 0x01, 0x0d, 0x0a, 0x2d, 0xb4, 0x00,
	0x00, 0x00, 0x00, 0x49, 0x45, 0x4e, 0x44, 0xae,
	0x42, 0x60, 0x82,
}

func setupWorkerSourceFixture(t *testing.T) (*hostapi.Server, *wire.Project, wire.Session, string, string, string, string) {
	t.Helper()
	database := testdbfixture.Open(t, "worker_workspace_http.db")
	queueServices := worker.NewSQLServices(database, 1)
	queue := queueServices.Queue
	srv := contractfixture.NewTestServer(t, contractfixture.WithWorkers(queue, queueServices.Tasks), func(d *hostapi.Dependencies) {
		d.Core.Database = database
		d.Core.Store = store.NewSQL(database)
		d.Core.Projects = project.NewSQLRegistry(database)
	})
	primary := t.TempDir()
	p := contractfixture.CreateProjectForTest(t, srv, primary)
	sess := contractfixture.CreateSessionForProject(t, srv, p.ID)
	branchRoot := workertest.NewBranch(t, database)
	rootID := p.Roots[0].ID
	testutil.FailErr(t, "write job meta", workspace.WriteJobMeta(enginepaths.MetaDirForBranchRoot(branchRoot), workspace.JobMeta{
		Roots:            []workspace.JobMetaRoot{{ID: rootID, Label: p.Roots[0].Label, Path: primary, IsPrimary: true}},
		SnapshotComplete: true,
	}))
	jobID, err := queue.EnqueueWithProjectID(t.Context(), p.ID, wire.WorkerTask{
		AgentType: "implementer",
		Prompt:    "fixture", Brief: "fixture", ProjectID: p.ID, ParentSessionID: sess.ID,
		WorkspacePath: primary, WorkerFolders: wire.WorkerFolders{WorkspaceRoot: branchRoot},
		Scope: &wire.TaskScope{Mode: wire.TaskScopeModeWrite, Paths: []string{"."}},
	})
	testutil.FailErr(t, "enqueue worker", err)
	workertest.BindBranch(t, database, jobID, branchRoot)
	workspaceKey := workeridentity.WorkspaceKey(p.ID, "", jobID)
	return srv, &p, sess, primary, branchRoot, jobID, workspaceKey
}

func TestWorkerSourceReadPipelineAndEncodings(t *testing.T) {
	srv, p, sess, primary, branchRoot, _, workspaceKey := setupWorkerSourceFixture(t)
	rootID := p.Roots[0].ID

	// Distinct project vs worker bytes at the same path.
	testutil.FailErr(t, "project config", os.WriteFile(filepath.Join(primary, "config.ts"), []byte("export const src = 'project';\n"), 0o644))
	testutil.FailErr(t, "worker config", os.WriteFile(filepath.Join(branchRoot, "config.ts"), []byte("export const src = 'worker';\n"), 0o644))
	// UTF-16LE with BOM.
	testutil.FailErr(t, "worker utf16", os.WriteFile(filepath.Join(branchRoot, "utf16.txt"), []byte{0xff, 0xfe, 'h', 0x00, 'i', 0x00}, 0o644))
	// Unsupported Latin-1 bytes.
	testutil.FailErr(t, "worker latin1", os.WriteFile(filepath.Join(branchRoot, "latin1.txt"), []byte("caf\xe9\n"), 0o644))
	// Binary / PNG image.
	testutil.FailErr(t, "worker png", os.WriteFile(filepath.Join(branchRoot, "pixel.png"), tinyPNG, 0o644))
	// Over-limit file (>4 MiB).
	testutil.FailErr(t, "worker huge", os.WriteFile(filepath.Join(branchRoot, "huge.txt"), bytes.Repeat([]byte("a"), projectsource.SourceReadMaxBytes+10), 0o644))
	// File present only in project (must 404 source_not_found in worker).
	testutil.FailErr(t, "project only", os.WriteFile(filepath.Join(primary, "only-project.txt"), []byte("project\n"), 0o644))

	get := func(endpoint string, q url.Values) *httptest.ResponseRecorder {
		rec := httptest.NewRecorder()
		srv.ServeHTTP(rec, contractfixture.NewAuthedRequest(http.MethodGet, "/v1/projects/"+p.ID+endpoint+"?"+q.Encode(), nil))
		return rec
	}

	// 1. Text read returns worker bytes, writable: false, incarnation, sha256.
	rec := get("/source", url.Values{"session_id": {sess.ID}, "workspace_key": {workspaceKey}, "root_id": {rootID}, "path": {"config.ts"}})
	if rec.Code != http.StatusOK {
		t.Fatalf("worker text read = %d %s", rec.Code, rec.Body.String())
	}
	var textRes wire.ProjectSourceReadResponse
	testutil.FailErr(t, "decode", json.Unmarshal(rec.Body.Bytes(), &textRes))
	if textRes.Content != "export const src = 'worker';\n" || textRes.Writable || textRes.WorkspaceKind != wire.SourceWorkspaceKindWorker || textRes.WorkspaceKey != workspaceKey || textRes.Incarnation == "" || textRes.SHA256 == "" {
		t.Fatalf("worker text response = %+v", textRes)
	}

	// 2. UTF-16LE decoded identically to project read.
	rec = get("/source", url.Values{"session_id": {sess.ID}, "workspace_key": {workspaceKey}, "root_id": {rootID}, "path": {"utf16.txt"}})
	if rec.Code != http.StatusOK {
		t.Fatalf("utf16 read = %d %s", rec.Code, rec.Body.String())
	}
	var u16Res wire.ProjectSourceReadResponse
	testutil.FailErr(t, "decode utf16", json.Unmarshal(rec.Body.Bytes(), &u16Res))
	if u16Res.Content != "hi" || u16Res.Writable {
		t.Fatalf("utf16 response = %+v", u16Res)
	}

	// 3. Latin-1 refused with 415 unsupported_encoding.
	rec = get("/source", url.Values{"session_id": {sess.ID}, "workspace_key": {workspaceKey}, "root_id": {rootID}, "path": {"latin1.txt"}})
	if rec.Code != http.StatusUnsupportedMediaType {
		t.Fatalf("latin1 read = %d %s, want 415", rec.Code, rec.Body.String())
	}

	// 4. Binary image returns metadata on /source and raw PNG bytes on /source/raw.
	rec = get("/source", url.Values{"session_id": {sess.ID}, "workspace_key": {workspaceKey}, "root_id": {rootID}, "path": {"pixel.png"}})
	if rec.Code != http.StatusOK {
		t.Fatalf("binary meta read = %d %s", rec.Code, rec.Body.String())
	}
	var binRes wire.ProjectSourceReadResponse
	testutil.FailErr(t, "decode bin", json.Unmarshal(rec.Body.Bytes(), &binRes))
	if !binRes.Binary || binRes.Content != "" || binRes.Writable {
		t.Fatalf("binary meta = %+v", binRes)
	}
	rawRec := get("/source/raw", url.Values{"session_id": {sess.ID}, "workspace_key": {workspaceKey}, "root_id": {rootID}, "path": {"pixel.png"}})
	if rawRec.Code != http.StatusOK || !bytes.Equal(rawRec.Body.Bytes(), tinyPNG) {
		t.Fatalf("raw png = %d len=%d", rawRec.Code, rawRec.Body.Len())
	}

	// 5. Over-limit file returns over_limit: true with empty content.
	rec = get("/source", url.Values{"session_id": {sess.ID}, "workspace_key": {workspaceKey}, "root_id": {rootID}, "path": {"huge.txt"}})
	if rec.Code != http.StatusOK {
		t.Fatalf("over-limit read = %d %s", rec.Code, rec.Body.String())
	}
	var hugeRes wire.ProjectSourceReadResponse
	testutil.FailErr(t, "decode huge", json.Unmarshal(rec.Body.Bytes(), &hugeRes))
	if !hugeRes.OverLimit || hugeRes.Content != "" || hugeRes.Writable {
		t.Fatalf("over-limit response = %+v", hugeRes)
	}

	// 6. Missing in worker returns 404 source_not_found even when present in project.
	rec = get("/source", url.Values{"session_id": {sess.ID}, "workspace_key": {workspaceKey}, "root_id": {rootID}, "path": {"only-project.txt"}})
	if rec.Code != http.StatusNotFound {
		t.Fatalf("missing worker file = %d %s, want 404", rec.Code, rec.Body.String())
	}
	var missingErr wire.ErrorResponse
	testutil.FailErr(t, "decode missing err", json.Unmarshal(rec.Body.Bytes(), &missingErr))
	if missingErr.Code != wire.ApiErrorCodeSourceNotFound {
		t.Fatalf("missing code = %q want source_not_found", missingErr.Code)
	}
}

// Every workspace kind lists its own entries: each holds one entry per kind
// under a shared name whose kind differs in the other workspace, so a listing
// that crossed workspaces would misclassify it.
func TestSourceBrowseClassifiesEntriesPerWorkspace(t *testing.T) {
	srv, p, sess, primary, branchRoot, _, workspaceKey := setupWorkerSourceFixture(t)
	rootID := p.Roots[0].ID
	const missing = "missing"
	kinds := []string{missing}
	for _, kind := range wire.AllNavigationEntryKindValues() {
		kinds = append(kinds, string(kind))
	}
	workspaces := map[wire.SourceWorkspaceKind]struct {
		dir   string
		query url.Values
	}{
		wire.SourceWorkspaceKindProject: {primary, url.Values{"session_id": {sess.ID}, "root_id": {rootID}}},
		wire.SourceWorkspaceKindWorker:  {branchRoot, url.Values{"session_id": {sess.ID}, "root_id": {rootID}, "workspace_key": {workspaceKey}}},
	}
	allWorkspaces := wire.AllSourceWorkspaceKindValues()
	for offset, workspaceKind := range allWorkspaces {
		workspace, ok := workspaces[workspaceKind]
		if !ok {
			t.Fatalf("no browse fixture for workspace kind %q", workspaceKind)
		}
		for i := range kinds {
			name := "entry-" + kinds[i]
			path := filepath.Join(workspace.dir, name)
			switch kinds[(i+offset)%len(kinds)] {
			case string(wire.NavigationEntryKindFile):
				testutil.FailErr(t, "write "+path, os.WriteFile(path, []byte("x\n"), 0o644))
			case string(wire.NavigationEntryKindFolder):
				testutil.FailErr(t, "mkdir "+path, os.Mkdir(path, 0o755))
			case missing:
			default:
				t.Fatalf("no fixture for entry kind %q", kinds[(i+offset)%len(kinds)])
			}
		}
	}

	for offset, workspaceKind := range allWorkspaces {
		workspace := workspaces[workspaceKind]
		rec := httptest.NewRecorder()
		srv.ServeHTTP(rec, contractfixture.NewAuthedRequest(http.MethodGet, "/v1/projects/"+p.ID+"/source/browse?"+workspace.query.Encode(), nil))
		if rec.Code != http.StatusOK {
			t.Fatalf("%s browse = %d %s", workspaceKind, rec.Code, rec.Body.String())
		}
		var listing wire.SourceDirListing
		testutil.FailErr(t, "decode listing", json.Unmarshal(rec.Body.Bytes(), &listing))
		for i := range kinds {
			name := "entry-" + kinds[i]
			got := missing
			for _, entry := range listing.Entries {
				if entry.Name != name {
					continue
				}
				got = string(wire.NavigationEntryKindFile)
				if entry.IsDir {
					got = string(wire.NavigationEntryKindFolder)
				}
			}
			if want := kinds[(i+offset)%len(kinds)]; got != want {
				t.Errorf("%s listing classifies %s as %s, want %s", workspaceKind, name, got, want)
			}
		}
	}
}

func TestWorkerSourceErrorRowsAndReadOnlyMutations(t *testing.T) {
	srv, p, sess, primary, branchRoot, jobID, workspaceKey := setupWorkerSourceFixture(t)
	otherSess := contractfixture.CreateSessionForProject(t, srv, p.ID)
	rootID := p.Roots[0].ID
	testutil.FailErr(t, "worker file", os.WriteFile(filepath.Join(branchRoot, "a.txt"), []byte("worker\n"), 0o644))
	testutil.FailErr(t, "project file", os.WriteFile(filepath.Join(primary, "a.txt"), []byte("project\n"), 0o644))

	decodeErr := func(t *testing.T, rec *httptest.ResponseRecorder, wantStatus int, wantCode wire.ApiErrorCode) wire.ErrorResponse {
		t.Helper()
		if rec.Code != wantStatus {
			t.Fatalf("status = %d (%s), want %d (%s)", rec.Code, rec.Body.String(), wantStatus, wantCode)
		}
		var e wire.ErrorResponse
		testutil.FailErr(t, "decode error", json.Unmarshal(rec.Body.Bytes(), &e))
		if e.Code != wantCode {
			t.Fatalf("code = %q, want %q", e.Code, wantCode)
		}
		return e
	}

	// 400 invalid_request cases on GET /source and GET /source/raw.
	badQueries := []struct {
		name      string
		endpoint  string
		q         url.Values
		wantField string
	}{
		{"retired worker_id text", "/source", url.Values{"worker_id": {jobID}, "path": {"a.txt"}}, "worker_id"},
		{"retired worker_id raw", "/source/raw", url.Values{"worker_id": {jobID}, "path": {"a.txt"}}, "worker_id"},
		{"retired worker_id browse", "/source/browse", url.Values{"worker_id": {jobID}}, "worker_id"},
		{"worktree_id with workspace_key browse", "/source/browse", url.Values{"session_id": {sess.ID}, "workspace_key": {workspaceKey}, "worktree_id": {uuid.NewString()}}, "worktree_id"},
		{"expected_incarnation without workspace_key browse", "/source/browse", url.Values{"expected_incarnation": {"inc_1"}}, "expected_incarnation"},
		{"include_deleted with workspace_key", "/source", url.Values{"session_id": {sess.ID}, "workspace_key": {workspaceKey}, "root_id": {rootID}, "path": {"a.txt"}, "include_deleted": {"true"}}, "include_deleted"},
		{"file_id with workspace_key", "/source", url.Values{"session_id": {sess.ID}, "workspace_key": {workspaceKey}, "file_id": {uuid.NewString()}}, "file_id"},
		{"worktree_id with workspace_key", "/source", url.Values{"session_id": {sess.ID}, "workspace_key": {workspaceKey}, "worktree_id": {uuid.NewString()}, "path": {"a.txt"}}, "worktree_id"},
		{"expected_incarnation without workspace_key", "/source", url.Values{"expected_incarnation": {"inc_1"}, "path": {"a.txt"}}, "expected_incarnation"},
		{"malformed workspace_key", "/source", url.Values{"workspace_key": {"not-a-uuid"}, "path": {"a.txt"}}, "workspace_key"},
	}
	for _, tc := range badQueries {
		t.Run(tc.name, func(t *testing.T) {
			rec := httptest.NewRecorder()
			srv.ServeHTTP(rec, contractfixture.NewAuthedRequest(http.MethodGet, "/v1/projects/"+p.ID+tc.endpoint+"?"+tc.q.Encode(), nil))
			e := decodeErr(t, rec, http.StatusBadRequest, wire.ApiErrorCodeInvalidRequest)
			if e.Details["field"] != tc.wantField {
				t.Fatalf("details.field = %v, want %q", e.Details["field"], tc.wantField)
			}
		})
	}

	// 404 worker_workspace_not_found for other chat in same project and unknown key.
	t.Run("cross-chat workspace_key returns 404 worker_workspace_not_found", func(t *testing.T) {
		q := url.Values{"session_id": {otherSess.ID}, "workspace_key": {workspaceKey}, "root_id": {rootID}, "path": {"a.txt"}}
		rec := httptest.NewRecorder()
		srv.ServeHTTP(rec, contractfixture.NewAuthedRequest(http.MethodGet, "/v1/projects/"+p.ID+"/source?"+q.Encode(), nil))
		decodeErr(t, rec, http.StatusNotFound, wire.ApiErrorCodeWorkerWorkspaceNotFound)
	})

	// A root outside the worker workspace is not found rather than read from the project.
	for _, endpoint := range []string{"/source", "/source/raw", "/source/browse"} {
		t.Run("foreign root_id on "+endpoint+" returns 404 source_not_found", func(t *testing.T) {
			q := url.Values{"session_id": {sess.ID}, "workspace_key": {workspaceKey}, "root_id": {uuid.NewString()}, "path": {"a.txt"}}
			rec := httptest.NewRecorder()
			srv.ServeHTTP(rec, contractfixture.NewAuthedRequest(http.MethodGet, "/v1/projects/"+p.ID+endpoint+"?"+q.Encode(), nil))
			decodeErr(t, rec, http.StatusNotFound, wire.ApiErrorCodeSourceNotFound)
		})
	}

	// 409 worker_workspace_replaced when expected_incarnation is stale.
	for _, endpoint := range []string{"/source", "/source/browse"} {
		t.Run("stale expected_incarnation on "+endpoint+" returns 409 worker_workspace_replaced", func(t *testing.T) {
			q := url.Values{"session_id": {sess.ID}, "workspace_key": {workspaceKey}, "expected_incarnation": {"inc_stale_0"}, "root_id": {rootID}, "path": {"a.txt"}}
			rec := httptest.NewRecorder()
			srv.ServeHTTP(rec, contractfixture.NewAuthedRequest(http.MethodGet, "/v1/projects/"+p.ID+endpoint+"?"+q.Encode(), nil))
			decodeErr(t, rec, http.StatusConflict, wire.ApiErrorCodeWorkerWorkspaceReplaced)
		})
	}

	// Every mutation endpoint and editor admission refuses workspace_key with 403 source_read_only.
	t.Run("mutations and editor admission refuse workspace_key with 403 source_read_only", func(t *testing.T) {
		opID := uuid.NewString()
		cases := []struct {
			name   string
			method string
			path   string
			body   any
		}{
			{"PUT /source query", http.MethodPut, "/v1/projects/" + p.ID + "/source?workspace_key=" + workspaceKey + "&checkout_target=project", wire.PutProjectSourceRequest{
				OperationID: opID, Path: "a.txt", RootID: rootID, Content: "x", Encoding: wire.SourceEncodingUTF8, BaseSHA256: "abc",
			}},
			{"PUT /source body", http.MethodPut, "/v1/projects/" + p.ID + "/source?checkout_target=project", map[string]any{
				"operation_id": opID, "path": "a.txt", "root_id": rootID, "workspace_key": workspaceKey, "content": "x", "encoding": wire.SourceEncodingUTF8, "base_sha256": "abc",
			}},
			{"POST /source create", http.MethodPost, "/v1/projects/" + p.ID + "/source?checkout_target=project", wire.CreateProjectSourceEntryRequest{
				OperationID: opID, Path: "new.txt", Kind: "file", RootID: rootID, WorkspaceKey: workspaceKey,
			}},
			{"POST /source/editable", http.MethodPost, "/v1/projects/" + p.ID + "/source/editable?checkout_target=project", wire.MakeProjectSourceEditableRequest{
				Path: "a.txt", RootID: rootID, WorkspaceKey: workspaceKey, BaseSHA256: "abc",
			}},
			{"POST /source/rename", http.MethodPost, "/v1/projects/" + p.ID + "/source/rename?checkout_target=project", wire.RenameProjectSourceRequest{
				OperationID: opID, RootID: rootID, WorkspaceKey: workspaceKey, From: "a.txt", To: "b.txt",
			}},
			{"POST /source/copy", http.MethodPost, "/v1/projects/" + p.ID + "/source/copy?checkout_target=project", wire.CopyProjectSourceRequest{
				OperationID: opID, RootID: rootID, WorkspaceKey: workspaceKey, From: "a.txt", To: "c.txt",
			}},
			{"DELETE /source", http.MethodDelete, "/v1/projects/" + p.ID + "/source?path=a.txt&operation_id=" + opID + "&workspace_key=" + workspaceKey + "&checkout_target=project", nil},
			{"POST /editor-documents", http.MethodPost, "/v1/projects/" + p.ID + "/editor-documents?checkout_target=project", wire.OpenEditorDocumentRequest{
				ClientID: "client-1", RootID: rootID, Path: "a.txt", WorkspaceKey: workspaceKey,
			}},
		}
		for _, tc := range cases {
			var bodyReader *bytes.Reader
			if tc.body != nil {
				raw, err := json.Marshal(tc.body)
				testutil.FailErr(t, "marshal "+tc.name, err)
				bodyReader = bytes.NewReader(raw)
			} else {
				bodyReader = bytes.NewReader(nil)
			}
			req := contractfixture.NewAuthedRequest(tc.method, tc.path, bodyReader)
			if tc.body != nil {
				req.Header.Set("Content-Type", "application/json")
			}
			rec := httptest.NewRecorder()
			srv.ServeHTTP(rec, req)
			decodeErr(t, rec, http.StatusForbidden, wire.ApiErrorCodeSourceReadOnly)
		}
		// Worker bytes remain untouched.
		got, err := os.ReadFile(filepath.Join(branchRoot, "a.txt"))
		testutil.FailErr(t, "read worker file after refused mutations", err)
		if string(got) != "worker\n" {
			t.Fatalf("worker bytes mutated: %q", got)
		}
	})

	// 410 worker_workspace_gone after eviction with no checkpoint/overlay.
	t.Run("evicted unrecoverable workspace returns 410 worker_workspace_gone", func(t *testing.T) {
		testutil.FailErr(t, "evict", os.RemoveAll(branchRoot))
		q := url.Values{"session_id": {sess.ID}, "workspace_key": {workspaceKey}, "root_id": {rootID}, "path": {"a.txt"}}
		rec := httptest.NewRecorder()
		srv.ServeHTTP(rec, contractfixture.NewAuthedRequest(http.MethodGet, "/v1/projects/"+p.ID+"/source?"+q.Encode(), nil))
		decodeErr(t, rec, http.StatusGone, wire.ApiErrorCodeWorkerWorkspaceGone)
	})

	// 410 worker_workspace_cleared with details.restorable: true when a checkpoint is recorded.
	t.Run("evicted recoverable workspace returns 410 worker_workspace_cleared", func(t *testing.T) {
		testutil.FailErr(t, "record checkpoint meta", workspace.WriteJobMeta(enginepaths.MetaDirForBranchRoot(branchRoot), workspace.JobMeta{
			Roots:                     []workspace.JobMetaRoot{{ID: rootID, Label: p.Roots[0].Label, Path: primary, IsPrimary: true}},
			SnapshotComplete:          false,
			LastPublishedCheckpointID: "cp-1",
			CheckpointStoreDir:        t.TempDir(),
		}))
		q := url.Values{"session_id": {sess.ID}, "workspace_key": {workspaceKey}, "root_id": {rootID}, "path": {"a.txt"}}
		rec := httptest.NewRecorder()
		srv.ServeHTTP(rec, contractfixture.NewAuthedRequest(http.MethodGet, "/v1/projects/"+p.ID+"/source?"+q.Encode(), nil))
		e := decodeErr(t, rec, http.StatusGone, wire.ApiErrorCodeWorkerWorkspaceCleared)
		if e.Details["restorable"] != true {
			t.Fatalf("details.restorable = %v, want true", e.Details["restorable"])
		}
	})
}

func TestMountedWorkerReadRecordsZeroObservationsAndZeroNegativeLookups(t *testing.T) {
	srv, p, sess, primary, branchRoot, _, workspaceKey := setupWorkerSourceFixture(t)
	rootID := p.Roots[0].ID
	testutil.FailErr(t, "write trunk file", os.WriteFile(filepath.Join(primary, "app.go"), []byte("package trunk\n"), 0o644))
	testutil.FailErr(t, "write worker file", os.WriteFile(filepath.Join(branchRoot, "app.go"), []byte("package worker\n"), 0o644))
	testutil.FailErr(t, "write worker png", os.WriteFile(filepath.Join(branchRoot, "img.png"), tinyPNG, 0o644))

	roots := []layeredfs.RootSpec{{ID: rootID, Label: p.Roots[0].Label, TrunkPath: primary, IsPrimary: true}}
	core, err := layeredfs.New(layeredfs.Config{ViewID: "view-h4", BackingDir: t.TempDir(), Roots: roots})
	testutil.FailErr(t, "new core", err)
	t.Cleanup(func() { _ = core.ReleaseView() })
	tracker, err := observation.NewTracker(observation.TrackerConfig{
		ViewID: "view-h4",
		Facts: observation.VisibilityFacts{
			AdapterName:                        "fuse-linux",
			UntouchedVisibility:                observation.VisibilityLive,
			SupportsInvalidation:               true,
			SupportsNegativeLookupInvalidation: true,
			AttributionCompleteness:            observation.CompletenessComplete,
		},
	})
	testutil.FailErr(t, "new tracker", err)
	engine, err := consumer.NewEngine(consumer.EngineConfig{
		ViewID: "view-h4", Roots: roots, MountedRootPaths: map[string]string{rootID: branchRoot},
		BackingDir: t.TempDir(), Core: core, Tracker: tracker,
	})
	testutil.FailErr(t, "new engine", err)
	t.Cleanup(func() { consumer.UnregisterEngine(engine) })

	// Issue hits, misses, and raw reads against the mounted worker workspace.
	for _, tc := range []struct {
		endpoint string
		path     string
		want     int
	}{
		{"/source", "app.go", http.StatusOK},
		{"/source", "does-not-exist.go", http.StatusNotFound},
		{"/source/raw", "img.png", http.StatusOK},
		{"/source/raw", "missing.png", http.StatusNotFound},
	} {
		q := url.Values{"session_id": {sess.ID}, "workspace_key": {workspaceKey}, "root_id": {rootID}, "path": {tc.path}}
		rec := httptest.NewRecorder()
		srv.ServeHTTP(rec, contractfixture.NewAuthedRequest(http.MethodGet, "/v1/projects/"+p.ID+tc.endpoint+"?"+q.Encode(), nil))
		if rec.Code != tc.want {
			t.Fatalf("%s %s = %d %s, want %d", tc.endpoint, tc.path, rec.Code, rec.Body.String(), tc.want)
		}
	}

	if obs := len(tracker.BindVerificationReceipt("reads", "", nil).ObservedSources); obs != 0 {
		t.Fatalf("human reads polluted worker observations: count=%d", obs)
	}
	// Prove zero negative lookups via the existing production CoherenceTracker
	// reader embedded on Tracker: RecordWorkerMutation(TrunkWriteInPlace) emits
	// InvalidateNegativeName if and only if the path was recorded as a negative lookup.
	for _, missingPath := range []string{"does-not-exist.go", "missing.png"} {
		events := tracker.RecordWorkerMutation(layeredfs.QualifiedPath{RootID: rootID, Rel: missingPath}, observation.TrunkWriteInPlace)
		for _, ev := range events {
			if ev.Kind == observation.InvalidateNegativeName {
				t.Fatalf("human miss for %q polluted worker negative lookups: %+v", missingPath, ev)
			}
		}
	}

	// Positive control (H4): prove the tracker is wired and records observations
	// and negative lookups when the agent itself reads through ReadEvidence.
	if _, err := engine.ReadEvidence(t.Context(), layeredfs.QualifiedPath{RootID: rootID, Rel: "app.go"}); err != nil {
		t.Fatalf("agent ReadEvidence(app.go) failed: %v", err)
	}
	if _, err := engine.ReadEvidence(t.Context(), layeredfs.QualifiedPath{RootID: rootID, Rel: "agent-missing.go"}); err == nil {
		t.Fatal("agent ReadEvidence(agent-missing.go) unexpectedly succeeded")
	}
	if obs := len(tracker.BindVerificationReceipt("reads", "", nil).ObservedSources); obs != 1 {
		t.Fatalf("positive control: agent ReadEvidence observations = %d, want 1", obs)
	}
	negEvents := tracker.RecordWorkerMutation(layeredfs.QualifiedPath{RootID: rootID, Rel: "agent-missing.go"}, observation.TrunkWriteInPlace)
	negCount := 0
	for _, ev := range negEvents {
		if ev.Kind == observation.InvalidateNegativeName {
			negCount++
		}
	}
	if negCount != 1 {
		t.Fatalf("positive control: agent ReadEvidence negative lookup invalidations = %d, want 1 (events=%+v)", negCount, negEvents)
	}
}
