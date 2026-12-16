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
	"slices"
	"testing"

	hostapi "github.com/lycaon/lycaon/internal/api"
	contractfixture "github.com/lycaon/lycaon/internal/api/contractfixture"
	"github.com/lycaon/lycaon/internal/branchgen"
	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/enginepaths"
	"github.com/lycaon/lycaon/internal/layeredfs/adapter/platform"
	"github.com/lycaon/lycaon/internal/project"
	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/session/store"
	"github.com/lycaon/lycaon/internal/sourceblob"
	"github.com/lycaon/lycaon/internal/testdbfixture"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/worker"
	"github.com/lycaon/lycaon/internal/worker/workertest"

	"github.com/lycaon/lycaon/internal/workspace"
	"github.com/lycaon/lycaon/internal/workspacebaseline"
	wire "github.com/lycaon/lycaon/pkg/api"
)

func TestWorkerWorkspaceRestoreAndIncarnationContract(t *testing.T) {
	database := testdbfixture.Open(t, "worker_workspace_restore.db")
	reg := branchgen.New()
	branchesDir := enginepaths.WorkerBranchesRootUnder(db.DataDir(database))
	mgr := workspace.NewManager(branchesDir, platform.NewSelector(platform.Config{}), workspace.Filesystem{}).WithIncarnations(reg)

	queueServices := worker.NewSQLServices(database, 1)
	queue := queueServices.Queue
	queue.Branches.SetWorkerWorkspaceManager(mgr)

	srv := contractfixture.NewTestServer(t, contractfixture.WithWorkers(queue, queueServices.Tasks), func(d *hostapi.Dependencies) {
		d.Core.Database = database
		d.Core.Store = store.NewSQL(database)
		d.Core.Projects = project.NewSQLRegistry(database)
		d.Workflow.Branches = queue.Branches
		d.Workflow.BranchIncarnations = reg
	})

	primary := t.TempDir()
	testutil.FailErr(t, "write project file", os.WriteFile(filepath.Join(primary, "app.go"), []byte("package project\n"), 0o600))
	p := contractfixture.CreateProjectForTest(t, srv, primary)
	rootID := p.Roots[0].ID
	sess := contractfixture.CreateSessionForProject(t, srv, p.ID)
	otherSess := contractfixture.CreateSessionForProject(t, srv, p.ID)

	roots := []projectroot.RootRef{{ID: rootID, Label: p.Roots[0].Label, Path: primary, IsPrimary: true}}
	branch, _, err := mgr.CreateWorkerBranch(t.Context(), roots, rootID, "job-restore-http")
	testutil.FailErr(t, "create worker branch", err)
	testutil.FailErr(t, "write worker edit", os.WriteFile(filepath.Join(branch.Root, "app.go"), []byte("package worker\n"), 0o600))
	handled, err := workspace.PublishBranchCheckpoint(t.Context(), branch.Root)
	testutil.FailErr(t, "publish checkpoint", err)
	if !handled {
		t.Fatal("expected PublishBranchCheckpoint to handle materialized branch")
	}

	jobID, err := queue.EnqueueWithProjectID(t.Context(), p.ID, wire.WorkerTask{
		ID: "job-restore-http", Prompt: "edit", Brief: "edit", ProjectID: p.ID, ParentSessionID: sess.ID,
		WorkspacePath: primary, WorkspaceRoot: branch.Root,
		Scope: &wire.TaskScope{Mode: wire.TaskScopeModeWrite, Paths: []string{"."}},
	})
	testutil.FailErr(t, "enqueue worker", err)
	workertest.BindBranch(t, database, jobID, branch.Root)
	workspaceKey := workeridentity.WorkspaceKey(p.ID, "", jobID)

	readSource := func(expectedIncarnation string) *httptest.ResponseRecorder {
		q := url.Values{"session_id": {sess.ID}, "workspace_key": {workspaceKey}, "root_id": {rootID}, "path": {"app.go"}}
		if expectedIncarnation != "" {
			q.Set("expected_incarnation", expectedIncarnation)
		}
		rec := httptest.NewRecorder()
		srv.ServeHTTP(rec, contractfixture.NewAuthedRequest(http.MethodGet, "/v1/projects/"+p.ID+"/source?"+q.Encode(), nil))
		return rec
	}
	postRestore := func(sessionID, key string) *httptest.ResponseRecorder {
		rec := httptest.NewRecorder()
		srv.ServeHTTP(rec, contractfixture.NewAuthedRequest(http.MethodPost, "/v1/sessions/"+sessionID+"/worker-workspaces/"+key+"/restore", nil))
		return rec
	}

	// 1. Initial read succeeds and returns incarnation1.
	rec := readSource("")
	if rec.Code != http.StatusOK {
		t.Fatalf("initial read = %d %s", rec.Code, rec.Body.String())
	}
	var read1 wire.ProjectSourceReadResponse
	testutil.FailErr(t, "decode read1", json.Unmarshal(rec.Body.Bytes(), &read1))
	if read1.Content != "package worker\n" || read1.Incarnation == "" {
		t.Fatalf("read1 = %+v", read1)
	}
	inc1 := read1.Incarnation

	// 2. Idempotent restore on a live workspace returns restored: false with unchanged incarnation.
	rec = postRestore(sess.ID, workspaceKey)
	if rec.Code != http.StatusOK {
		t.Fatalf("live restore = %d %s", rec.Code, rec.Body.String())
	}
	var liveRestore wire.RestoreWorkerWorkspaceResponse
	testutil.FailErr(t, "decode live restore", json.Unmarshal(rec.Body.Bytes(), &liveRestore))
	if liveRestore.Restored || liveRestore.Incarnation != inc1 || liveRestore.Descriptor.State != wire.WorkerWorkspaceStateReady {
		t.Fatalf("live restore = %+v, want restored=false inc=%q state=ready", liveRestore, inc1)
	}

	// 3. Evict the workspace; read now fails with 410 worker_workspace_cleared.
	testutil.FailErr(t, "evict branch", mgr.EvictWorkerBranch(t.Context(), branch.Root))
	rec = readSource(inc1)
	if rec.Code != http.StatusGone {
		t.Fatalf("read after eviction = %d %s, want 410", rec.Code, rec.Body.String())
	}
	var clearedErr wire.ErrorResponse
	testutil.FailErr(t, "decode cleared err", json.Unmarshal(rec.Body.Bytes(), &clearedErr))
	if clearedErr.Code != wire.ApiErrorCodeWorkerWorkspaceCleared || clearedErr.Details["restorable"] != true {
		t.Fatalf("cleared err = %+v", clearedErr)
	}

	// 4. Restore after eviction succeeds with restored: true and a new incarnation.
	rec = postRestore(sess.ID, workspaceKey)
	if rec.Code != http.StatusOK {
		t.Fatalf("evicted restore = %d %s", rec.Code, rec.Body.String())
	}
	var restored wire.RestoreWorkerWorkspaceResponse
	testutil.FailErr(t, "decode restored", json.Unmarshal(rec.Body.Bytes(), &restored))
	if !restored.Restored || restored.Incarnation == "" || restored.Incarnation == inc1 || restored.Descriptor.State != wire.WorkerWorkspaceStateReady {
		t.Fatalf("restored = %+v, want restored=true new inc != %q", restored, inc1)
	}
	inc2 := restored.Incarnation

	// 5. Subsequent read with the old incarnation fails with 409 worker_workspace_replaced.
	rec = readSource(inc1)
	if rec.Code != http.StatusConflict {
		t.Fatalf("read with old incarnation = %d %s, want 409", rec.Code, rec.Body.String())
	}
	var replacedErr wire.ErrorResponse
	testutil.FailErr(t, "decode replaced err", json.Unmarshal(rec.Body.Bytes(), &replacedErr))
	if replacedErr.Code != wire.ApiErrorCodeWorkerWorkspaceReplaced {
		t.Fatalf("old incarnation code = %q, want worker_workspace_replaced", replacedErr.Code)
	}

	// 6. Subsequent read with the new incarnation succeeds with the restored worker bytes.
	rec = readSource(inc2)
	if rec.Code != http.StatusOK {
		t.Fatalf("read with new incarnation = %d %s, want 200", rec.Code, rec.Body.String())
	}
	var read2 wire.ProjectSourceReadResponse
	testutil.FailErr(t, "decode read2", json.Unmarshal(rec.Body.Bytes(), &read2))
	if read2.Content != "package worker\n" || read2.Incarnation != inc2 {
		t.Fatalf("read2 = %+v, want worker bytes and inc=%q", read2, inc2)
	}

	// 7. Restore on another chat's workspace returns 404 worker_workspace_not_found.
	rec = postRestore(otherSess.ID, workspaceKey)
	if rec.Code != http.StatusNotFound {
		t.Fatalf("cross-chat restore = %d %s, want 404", rec.Code, rec.Body.String())
	}
	var notFoundErr wire.ErrorResponse
	testutil.FailErr(t, "decode not found err", json.Unmarshal(rec.Body.Bytes(), &notFoundErr))
	if notFoundErr.Code != wire.ApiErrorCodeWorkerWorkspaceNotFound {
		t.Fatalf("cross-chat restore code = %q, want worker_workspace_not_found", notFoundErr.Code)
	}

	// 8. Restore on a gone workspace (evicted with no checkpoint/overlay) returns 410 worker_workspace_gone.
	goneBranch := workertest.NewBranch(t, database)
	testutil.FailErr(t, "write gone meta", workspace.WriteJobMeta(enginepaths.MetaDirForBranchRoot(goneBranch), workspace.JobMeta{
		Roots:            []workspace.JobMetaRoot{{ID: rootID, Label: p.Roots[0].Label, Path: primary, IsPrimary: true}},
		SnapshotComplete: true,
	}))
	goneJobID, err := queue.EnqueueWithProjectID(t.Context(), p.ID, wire.WorkerTask{
		Prompt: "gone", Brief: "gone", ProjectID: p.ID, ParentSessionID: sess.ID,
		WorkspacePath: primary, WorkspaceRoot: goneBranch,
		Scope: &wire.TaskScope{Mode: wire.TaskScopeModeWrite, Paths: []string{"."}},
	})
	testutil.FailErr(t, "enqueue gone worker", err)
	workertest.BindBranch(t, database, goneJobID, goneBranch)
	testutil.FailErr(t, "evict gone branch", workspace.EvictJobTree(t.Context(), goneBranch))
	goneKey := workeridentity.WorkspaceKey(p.ID, "", goneJobID)

	rec = postRestore(sess.ID, goneKey)
	if rec.Code != http.StatusGone {
		t.Fatalf("gone restore = %d %s, want 410", rec.Code, rec.Body.String())
	}
	var goneErr wire.ErrorResponse
	testutil.FailErr(t, "decode gone err", json.Unmarshal(rec.Body.Bytes(), &goneErr))
	if goneErr.Code != wire.ApiErrorCodeWorkerWorkspaceGone {
		t.Fatalf("gone restore code = %q, want worker_workspace_gone", goneErr.Code)
	}

	// 9. Malformed workspace_key returns 400 invalid_request.
	rec = postRestore(sess.ID, "not-a-uuid")
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("malformed key restore = %d %s, want 400", rec.Code, rec.Body.String())
	}
}

func TestWorkerWorkspaceRestoreReportsSubstitutedAndUnavailableFiles(t *testing.T) {
	database := testdbfixture.Open(t, "worker_workspace_restore_opaque.db")
	dataDir := db.DataDir(database)
	reg := branchgen.New()
	branchesDir := enginepaths.WorkerBranchesRootUnder(dataDir)
	mgr := workspace.NewManager(branchesDir, platform.NewSelector(platform.Config{}), workspace.Filesystem{}).WithIncarnations(reg)

	queueServices := worker.NewSQLServices(database, 1)
	queue := queueServices.Queue
	queue.Branches.SetWorkerWorkspaceManager(mgr)

	srv := contractfixture.NewTestServer(t, contractfixture.WithWorkers(queue, queueServices.Tasks), func(d *hostapi.Dependencies) {
		d.Core.Database = database
		d.Core.Store = store.NewSQL(database)
		d.Core.Projects = project.NewSQLRegistry(database)
		d.Workflow.Branches = queue.Branches
		d.Workflow.BranchIncarnations = reg
	})

	primary := t.TempDir()
	large := bytes.Repeat([]byte("L"), workspacebaseline.MaxContentBytes+1)
	testutil.FailErr(t, "write app.go", os.WriteFile(filepath.Join(primary, "app.go"), []byte("package project\n"), 0o600))
	testutil.FailErr(t, "write big-keep.bin", os.WriteFile(filepath.Join(primary, "big-keep.bin"), large, 0o600))
	testutil.FailErr(t, "write big-missing.bin", os.WriteFile(filepath.Join(primary, "big-missing.bin"), large, 0o600))

	p := contractfixture.CreateProjectForTest(t, srv, primary)
	rootID := p.Roots[0].ID
	sess := contractfixture.CreateSessionForProject(t, srv, p.ID)

	roots := []projectroot.RootRef{{ID: rootID, Label: p.Roots[0].Label, Path: primary, IsPrimary: true}}
	branchRoot := workertest.NewBranch(t, database)
	testutil.FailErr(t, "write branch job meta", workspace.WriteJobMeta(enginepaths.MetaDirForBranchRoot(branchRoot), workspace.JobMeta{
		Roots:            []workspace.JobMetaRoot{{ID: rootID, Label: p.Roots[0].Label, Path: primary, IsPrimary: true}},
		SnapshotComplete: true,
	}))
	testutil.FailErr(t, "seed branch app.go", os.WriteFile(filepath.Join(branchRoot, "app.go"), []byte("package project\n"), 0o600))
	testutil.FailErr(t, "seed branch big-keep.bin", os.WriteFile(filepath.Join(branchRoot, "big-keep.bin"), large, 0o600))
	testutil.FailErr(t, "seed branch big-missing.bin", os.WriteFile(filepath.Join(branchRoot, "big-missing.bin"), large, 0o600))

	jobID, err := queue.EnqueueWithProjectID(t.Context(), p.ID, wire.WorkerTask{
		ID: "job-opaque-restore", Prompt: "opaque", Brief: "opaque", ProjectID: p.ID, ParentSessionID: sess.ID,
		WorkspacePath: primary, WorkspaceRoot: branchRoot,
		Scope: &wire.TaskScope{Mode: wire.TaskScopeModeWrite, Paths: []string{"."}},
	})
	testutil.FailErr(t, "enqueue worker", err)
	workertest.BindBranch(t, database, jobID, branchRoot)

	blobs := sourceblob.New(filepath.Join(dataDir, enginepaths.SourceContentDirName))
	baselineStore := workspacebaseline.New(database, blobs, filepath.Join(dataDir, enginepaths.WorkerBaselinesDirName))
	baselinePath, err := baselineStore.Capture(t.Context(), jobID, workspacebaseline.Branch(roots, branchRoot))
	testutil.FailErr(t, "capture baseline", err)

	testutil.FailErr(t, "write worker edit", os.WriteFile(filepath.Join(branchRoot, "app.go"), []byte("package worker\n"), 0o600))
	overlay, err := baselineStore.CaptureOverlay(t.Context(), jobID, baselinePath, roots, branchRoot)
	testutil.FailErr(t, "capture overlay", err)

	baselineID, err := workspacebaseline.ID(baselinePath)
	testutil.FailErr(t, "baseline id", err)
	overlayID, err := workspacebaseline.ID(overlay.Path)
	testutil.FailErr(t, "overlay id", err)

	_, err = database.ExecContext(t.Context(),
		`UPDATE worker_jobs SET workspace_baseline_id = ?, workspace_overlay_id = ? WHERE id = ?`,
		baselineID, overlayID, jobID,
	)
	testutil.FailErr(t, "record baseline and overlay ids", err)

	// Remove big-missing.bin from project so it has no stand-in; keep big-keep.bin so it is substituted.
	testutil.FailErr(t, "remove big-missing.bin from project", os.Remove(filepath.Join(primary, "big-missing.bin")))
	testutil.FailErr(t, "evict branch", workspace.EvictJobTree(t.Context(), branchRoot))

	workspaceKey := workeridentity.WorkspaceKey(p.ID, "", jobID)
	rec := httptest.NewRecorder()
	srv.ServeHTTP(rec, contractfixture.NewAuthedRequest(http.MethodPost, "/v1/sessions/"+sess.ID+"/worker-workspaces/"+workspaceKey+"/restore", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("POST restore = %d %s", rec.Code, rec.Body.String())
	}
	var resp wire.RestoreWorkerWorkspaceResponse
	testutil.FailErr(t, "decode restore response", json.Unmarshal(rec.Body.Bytes(), &resp))
	if !resp.Restored || resp.Incarnation == "" {
		t.Fatalf("restore response = %+v, want restored=true with incarnation", resp)
	}
	if !slices.Equal(resp.SubstitutedFiles, []string{"big-keep.bin"}) {
		t.Fatalf("substituted_files = %v, want [big-keep.bin]", resp.SubstitutedFiles)
	}
	if !slices.Equal(resp.UnavailableFiles, []string{"big-missing.bin"}) {
		t.Fatalf("unavailable_files = %v, want [big-missing.bin]", resp.UnavailableFiles)
	}
}
