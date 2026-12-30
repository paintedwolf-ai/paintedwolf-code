package security

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/lycaon/lycaon/internal/bgprocess"
	"github.com/lycaon/lycaon/internal/events"
	"github.com/lycaon/lycaon/internal/exec"
	"github.com/lycaon/lycaon/internal/hostcmd"
	"github.com/lycaon/lycaon/internal/project"
	"github.com/lycaon/lycaon/internal/testutil"
	wire "github.com/lycaon/lycaon/pkg/api"
	"github.com/lycaon/lycaon/test/wiring"
)

type removalDigestReq struct {
	OperationID      string   `json:"operation_id"`
	AssessmentToken  string   `json:"assessment_token"`
	RemoveExtensions []string `json:"remove_extensions"`
	Force            bool     `json:"force"`
	DependentsDigest string   `json:"dependents_digest,omitempty"`
}

type removalDigestResp struct {
	OperationID         string                          `json:"operation_id"`
	ProjectID           string                          `json:"project_id"`
	ProjectState        string                          `json:"project_state"`
	FailureCode         string                          `json:"failure_code"`
	DependentsDigest    string                          `json:"dependents_digest"`
	Sessions            int                             `json:"sessions"`
	Workers             int                             `json:"workers"`
	BackgroundProcesses []wire.ProjectBackgroundProcess `json:"background_processes"`
	Progress            map[string]any                  `json:"progress"`
}

func postProjectRemovalAndWait(t *testing.T, h *wiring.Harness, projectID string, req removalDigestReq) removalDigestResp {
	t.Helper()
	body, err := json.Marshal(req)
	testutil.FailErr(t, "marshal removal request", err)
	httpReq := AuthedRequest(t, http.MethodPost, "/v1/projects/"+projectID+"/removals", bytes.NewReader(body))
	httpReq.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	h.Server.ServeHTTP(w, httpReq)
	if w.Code != http.StatusAccepted {
		t.Fatalf("POST removals status = %d want 202; body=%s", w.Code, w.Body.String())
	}
	var res removalDigestResp
	testutil.FailErr(t, "decode removal response", json.Unmarshal(w.Body.Bytes(), &res))
	deadline := time.Now().Add(15 * time.Second)
	for res.Progress != nil || res.ProjectState == "unknown" {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for project removal %s to settle: %+v", req.OperationID, res)
		}
		time.Sleep(25 * time.Millisecond)
		getReq := AuthedRequest(t, http.MethodGet, "/v1/projects/"+projectID+"/removals/"+req.OperationID, nil)
		getW := httptest.NewRecorder()
		h.Server.ServeHTTP(getW, getReq)
		if getW.Code != http.StatusOK {
			t.Fatalf("GET removal status = %d want 200; body=%s", getW.Code, getW.Body.String())
		}
		var next removalDigestResp
		testutil.FailErr(t, "decode polled removal", json.Unmarshal(getW.Body.Bytes(), &next))
		res = next
	}
	return res
}

func assertWorkerRowsDeleted(t *testing.T, h *wiring.Harness, projectID string) {
	t.Helper()
	var count int
	err := h.DB.QueryRowContext(t.Context(), `SELECT COUNT(*) FROM worker_jobs WHERE project_id = ?`, projectID).Scan(&count)
	testutil.FailErr(t, "count remaining worker_jobs rows", err)
	if count != 0 {
		t.Fatalf("remaining worker_jobs rows for deleted project %s = %d, want 0", projectID, count)
	}
}

func TestProjectDeleteDigestBindingRejectsChangedDependentsBeforeSideEffects(t *testing.T) {
	h := wiring.BuildForTest(t)
	httpSrv := httptest.NewServer(h.Server)
	t.Cleanup(httpSrv.Close)
	base := httpSrv.URL
	ctx := t.Context()

	dir := t.TempDir()
	proj := CreateAPIProjectAtPath(t, base, dir)
	rootID := proj.Roots[0].ID

	sess := OpenAPIPostJSON[wire.Session](t, base, "/v1/sessions", nil,
		`{"project_id":"`+proj.ID+`","posture":"build"}`, http.StatusAccepted)

	_, err := h.Workers.Queue.Enqueue(ctx, wire.WorkerTask{
		Prompt:          "delete-fixture-1",
		Brief:           "delete-fixture-1",
		ID:              "job-del-reviewed-1",
		ParentSessionID: sess.ID,
		ProjectID:       proj.ID,
		WorkspaceRootID: rootID,
		WorkspacePath:   dir,
		AgentType:       "implementer",
		Status:          wire.WorkerStatusRunning,
		Scope:           &wire.TaskScope{Mode: wire.TaskScopeModeRead},
	})
	testutil.FailErr(t, "enqueue first worker", err)

	// 1. Guarded removal returns root_busy with dependents_digest and keeps worker + project.
	res1 := postProjectRemovalAndWait(t, h, proj.ID, removalDigestReq{
		OperationID:      uuid.NewString(),
		RemoveExtensions: []string{},
		Force:            false,
	})
	if res1.FailureCode != string(wire.ApiErrorCodeRootBusy) || res1.DependentsDigest == "" || res1.ProjectState != "retained" {
		t.Fatalf("guarded delete result = %+v, want root_busy + non-empty dependents_digest + retained", res1)
	}
	digest1 := res1.DependentsDigest

	// 2. Forced removal without dependents_digest while dependents exist fails closed.
	resNoDigest := postProjectRemovalAndWait(t, h, proj.ID, removalDigestReq{
		OperationID:      uuid.NewString(),
		RemoveExtensions: []string{},
		Force:            true,
	})
	if resNoDigest.FailureCode != string(wire.ApiErrorCodeRootBusy) || resNoDigest.DependentsDigest != digest1 || resNoDigest.ProjectState != "retained" {
		t.Fatalf("no-digest forced delete = %+v, want root_busy + digest %q + retained", resNoDigest, digest1)
	}
	if got, ok := h.Workers.Tasks.Get("job-del-reviewed-1"); !ok || got.Status != wire.WorkerStatusRunning {
		t.Fatalf("worker job-del-reviewed-1 = %+v (ok=%v), want still running", got, ok)
	}

	// 3. A second worker arrives after review; forced delete with stale digest refuses and cancels nothing.
	_, err = h.Workers.Queue.Enqueue(ctx, wire.WorkerTask{
		Prompt:          "delete-fixture-2",
		Brief:           "delete-fixture-2",
		ID:              "job-del-added-2",
		ParentSessionID: sess.ID,
		ProjectID:       proj.ID,
		WorkspaceRootID: rootID,
		WorkspacePath:   dir,
		AgentType:       "implementer",
		Status:          wire.WorkerStatusRunning,
		Scope:           &wire.TaskScope{Mode: wire.TaskScopeModeRead},
	})
	testutil.FailErr(t, "enqueue second worker", err)

	resStale := postProjectRemovalAndWait(t, h, proj.ID, removalDigestReq{
		OperationID:      uuid.NewString(),
		RemoveExtensions: []string{},
		Force:            true,
		DependentsDigest: digest1,
	})
	if resStale.FailureCode != string(wire.ApiErrorCodeRootBusy) || resStale.DependentsDigest == "" || resStale.DependentsDigest == digest1 || resStale.ProjectState != "retained" {
		t.Fatalf("stale forced delete = %+v, want root_busy + new digest != %q + retained", resStale, digest1)
	}
	digest2 := resStale.DependentsDigest
	for _, id := range []string{"job-del-reviewed-1", "job-del-added-2"} {
		if got, ok := h.Workers.Tasks.Get(id); !ok || got.Status != wire.WorkerStatusRunning {
			t.Fatalf("worker %s = %+v (ok=%v), want still running after stale digest reject", id, got, ok)
		}
	}
	_ = OpenAPIGetJSON[wire.Project](t, base, "/v1/projects/{id}", map[string]string{"id": proj.ID}, http.StatusOK)

	// 4. Repeating with the new digest cancels both workers before deleting the project and its worker rows.
	stream, unsub, err := h.Events.Subscribe(ctx, events.Subscription{Viewer: testutil.HostOwner()})
	testutil.FailErr(t, "subscribe events", err)
	defer unsub()

	resFresh := postProjectRemovalAndWait(t, h, proj.ID, removalDigestReq{
		OperationID:      uuid.NewString(),
		RemoveExtensions: []string{},
		Force:            true,
		DependentsDigest: digest2,
	})
	if resFresh.ProjectState != "deleted" || resFresh.FailureCode != "" {
		t.Fatalf("fresh forced delete = %+v, want deleted with no failure", resFresh)
	}
	canceledBeforeDelete := map[string]bool{}
	sawDeleted := false
	for !sawDeleted {
		select {
		case env := <-stream:
			if env.Topic == wire.EventTopicWorker {
				var ev wire.WorkerEvent
				if json.Unmarshal(env.Data, &ev) == nil && ev.Status == wire.WorkerStatusCanceled {
					canceledBeforeDelete[ev.WorkerID] = true
				}
			}
			if env.Topic == wire.EventTopicProject {
				var ev wire.ProjectEvent
				if json.Unmarshal(env.Data, &ev) == nil && ev.ID == proj.ID && ev.Action == wire.ProjectEventDeleted {
					sawDeleted = true
				}
			}
		case <-time.After(5 * time.Second):
			t.Fatalf("timed out waiting for project deleted event; canceled before delete=%v", canceledBeforeDelete)
		}
	}
	for _, id := range []string{"job-del-reviewed-1", "job-del-added-2"} {
		if !canceledBeforeDelete[id] {
			t.Fatalf("worker %s was not canceled before project_deleted event (canceled=%v)", id, canceledBeforeDelete)
		}
	}
	assertWorkerRowsDeleted(t, h, proj.ID)
}

func TestProjectDeleteDigestBindingSurvivesRestartBetweenReviewAndExecution(t *testing.T) {
	h := wiring.BuildForTest(t)
	httpSrv := httptest.NewServer(h.Server)
	t.Cleanup(httpSrv.Close)
	base := httpSrv.URL
	ctx := t.Context()

	dir := t.TempDir()
	proj := CreateAPIProjectAtPath(t, base, dir)
	rootID := proj.Roots[0].ID

	sess := OpenAPIPostJSON[wire.Session](t, base, "/v1/sessions", nil,
		`{"project_id":"`+proj.ID+`","posture":"build"}`, http.StatusAccepted)

	_, err := h.Workers.Queue.Enqueue(ctx, wire.WorkerTask{
		Prompt:          "restart-fixture-1",
		Brief:           "restart-fixture-1",
		ID:              "job-restart-1",
		ParentSessionID: sess.ID,
		ProjectID:       proj.ID,
		WorkspaceRootID: rootID,
		WorkspacePath:   dir,
		AgentType:       "implementer",
		Status:          wire.WorkerStatusRunning,
		Scope:           &wire.TaskScope{Mode: wire.TaskScopeModeRead},
	})
	testutil.FailErr(t, "enqueue worker 1", err)

	// Review before restart.
	op1 := uuid.NewString()
	res1 := postProjectRemovalAndWait(t, h, proj.ID, removalDigestReq{
		OperationID:      op1,
		RemoveExtensions: []string{},
		Force:            false,
	})
	if res1.FailureCode != string(wire.ApiErrorCodeRootBusy) || res1.DependentsDigest == "" {
		t.Fatalf("pre-restart review = %+v, want root_busy with dependents_digest", res1)
	}
	digest1 := res1.DependentsDigest

	// Simulate host restart: re-initialize the project removal owner from durable SQLite storage.
	h.Server.Admin.Project.Removal.InitProjectRemoval()

	// Stored operation still carries its dependents_digest after restart.
	getReq := AuthedRequest(t, http.MethodGet, "/v1/projects/"+proj.ID+"/removals/"+op1, nil)
	getW := httptest.NewRecorder()
	h.Server.ServeHTTP(getW, getReq)
	if getW.Code != http.StatusOK {
		t.Fatalf("GET stored removal after restart status = %d want 200; body=%s", getW.Code, getW.Body.String())
	}
	var replayed removalDigestResp
	testutil.FailErr(t, "decode replayed removal", json.Unmarshal(getW.Body.Bytes(), &replayed))
	if replayed.DependentsDigest != digest1 {
		t.Fatalf("replayed dependents_digest = %q, want %q", replayed.DependentsDigest, digest1)
	}

	// A second worker arrives after restart; forcing with pre-restart digest1 is refused.
	_, err = h.Workers.Queue.Enqueue(ctx, wire.WorkerTask{
		Prompt:          "restart-fixture-2",
		Brief:           "restart-fixture-2",
		ID:              "job-restart-2",
		ParentSessionID: sess.ID,
		ProjectID:       proj.ID,
		WorkspaceRootID: rootID,
		WorkspacePath:   dir,
		AgentType:       "implementer",
		Status:          wire.WorkerStatusRunning,
		Scope:           &wire.TaskScope{Mode: wire.TaskScopeModeRead},
	})
	testutil.FailErr(t, "enqueue worker 2", err)

	staleOp := uuid.NewString()
	resStale := postProjectRemovalAndWait(t, h, proj.ID, removalDigestReq{
		OperationID:      staleOp,
		RemoveExtensions: []string{},
		Force:            true,
		DependentsDigest: digest1,
	})
	if resStale.FailureCode != string(wire.ApiErrorCodeRootBusy) || resStale.DependentsDigest == "" || resStale.DependentsDigest == digest1 || resStale.ProjectState != "retained" {
		t.Fatalf("post-restart stale forced delete = %+v, want root_busy + new digest != %q", resStale, digest1)
	}
	digest2 := resStale.DependentsDigest
	for _, id := range []string{"job-restart-1", "job-restart-2"} {
		if got, ok := h.Workers.Tasks.Get(id); !ok || got.Status != wire.WorkerStatusRunning {
			t.Fatalf("worker %s = %+v (ok=%v), want still running after post-restart stale reject", id, got, ok)
		}
	}

	// Repeating the same stale operation_id with a different digest is rejected as idempotency_conflict.
	conflictBody, err := json.Marshal(removalDigestReq{
		OperationID:      staleOp,
		RemoveExtensions: []string{},
		Force:            true,
		DependentsDigest: digest2,
	})
	testutil.FailErr(t, "marshal conflict request", err)
	conflictReq := AuthedRequest(t, http.MethodPost, "/v1/projects/"+proj.ID+"/removals", bytes.NewReader(conflictBody))
	conflictReq.Header.Set("Content-Type", "application/json")
	conflictW := httptest.NewRecorder()
	h.Server.ServeHTTP(conflictW, conflictReq)
	if conflictW.Code != http.StatusConflict {
		t.Fatalf("conflict op id status = %d want 409; body=%s", conflictW.Code, conflictW.Body.String())
	}

	// New operation with the refreshed post-restart digest succeeds.
	resFresh := postProjectRemovalAndWait(t, h, proj.ID, removalDigestReq{
		OperationID:      uuid.NewString(),
		RemoveExtensions: []string{},
		Force:            true,
		DependentsDigest: digest2,
	})
	if resFresh.ProjectState != "deleted" || resFresh.FailureCode != "" {
		t.Fatalf("post-restart fresh forced delete = %+v, want deleted", resFresh)
	}
	assertWorkerRowsDeleted(t, h, proj.ID)
}

func TestProjectDeleteDigestCoversWaitingWorkerAloneAndAddedAfterReview(t *testing.T) {
	h := wiring.BuildForTest(t)
	httpSrv := httptest.NewServer(h.Server)
	t.Cleanup(httpSrv.Close)
	base := httpSrv.URL
	ctx := t.Context()

	dir := t.TempDir()
	proj := CreateAPIProjectAtPath(t, base, dir)
	rootID := proj.Roots[0].ID

	sess := OpenAPIPostJSON[wire.Session](t, base, "/v1/sessions", nil,
		`{"project_id":"`+proj.ID+`","posture":"build"}`, http.StatusAccepted)

	// 1. A waiting worker alone must block guarded delete and produce a dependents_digest.
	_, err := h.Workers.Queue.Enqueue(ctx, wire.WorkerTask{
		Prompt:          "waiting-1",
		Brief:           "waiting-1",
		ID:              "job-del-waiting-1",
		ParentSessionID: sess.ID,
		ProjectID:       proj.ID,
		WorkspaceRootID: rootID,
		WorkspacePath:   dir,
		AgentType:       "implementer",
		Status:          wire.WorkerStatusWaiting,
		Scope:           &wire.TaskScope{Mode: wire.TaskScopeModeRead},
	})
	testutil.FailErr(t, "enqueue waiting worker 1", err)

	res1 := postProjectRemovalAndWait(t, h, proj.ID, removalDigestReq{
		OperationID:      uuid.NewString(),
		RemoveExtensions: []string{},
		Force:            false,
	})
	if res1.FailureCode != string(wire.ApiErrorCodeRootBusy) || res1.DependentsDigest == "" || res1.Workers != 1 || res1.ProjectState != "retained" {
		t.Fatalf("guarded delete with waiting worker = %+v, want root_busy + workers=1 + non-empty digest", res1)
	}
	digest1 := res1.DependentsDigest

	// 2. A second waiting worker added after review changes the digest and blocks stale forced delete.
	_, err = h.Workers.Queue.Enqueue(ctx, wire.WorkerTask{
		Prompt:          "waiting-2",
		Brief:           "waiting-2",
		ID:              "job-del-waiting-2",
		ParentSessionID: sess.ID,
		ProjectID:       proj.ID,
		WorkspaceRootID: rootID,
		WorkspacePath:   dir,
		AgentType:       "implementer",
		Status:          wire.WorkerStatusWaiting,
		Scope:           &wire.TaskScope{Mode: wire.TaskScopeModeRead},
	})
	testutil.FailErr(t, "enqueue waiting worker 2", err)

	resStale := postProjectRemovalAndWait(t, h, proj.ID, removalDigestReq{
		OperationID:      uuid.NewString(),
		RemoveExtensions: []string{},
		Force:            true,
		DependentsDigest: digest1,
	})
	if resStale.FailureCode != string(wire.ApiErrorCodeRootBusy) || resStale.DependentsDigest == "" || resStale.DependentsDigest == digest1 || resStale.Workers != 2 {
		t.Fatalf("stale forced delete after waiting worker added = %+v, want root_busy + workers=2 + new digest != %q", resStale, digest1)
	}

	// 3. Forced delete with the refreshed digest cancels both waiting workers and deletes the project.
	resFresh := postProjectRemovalAndWait(t, h, proj.ID, removalDigestReq{
		OperationID:      uuid.NewString(),
		RemoveExtensions: []string{},
		Force:            true,
		DependentsDigest: resStale.DependentsDigest,
	})
	if resFresh.ProjectState != "deleted" || resFresh.FailureCode != "" {
		t.Fatalf("fresh forced delete with waiting workers = %+v, want deleted", resFresh)
	}
	assertWorkerRowsDeleted(t, h, proj.ID)
}

func TestProjectDeleteDigestCoversBackgroundCommandOutsideProjectFolders(t *testing.T) {
	h := wiring.BuildForTest(t)
	httpSrv := httptest.NewServer(h.Server)
	t.Cleanup(httpSrv.Close)
	base := httpSrv.URL
	ctx := t.Context()

	projectDir := t.TempDir()
	outsideDir := t.TempDir()
	proj := CreateAPIProjectAtPath(t, base, projectDir)

	sess := OpenAPIPostJSON[wire.Session](t, base, "/v1/sessions", nil,
		`{"project_id":"`+proj.ID+`","posture":"build"}`, http.StatusAccepted)

	runner := hostcmd.NewRunner()
	bg := h.Sessions.Manager.Processes.Background
	outsideHandle, err := bg.StartPipeline(ctx, bgprocess.PipelineSpec{
		SessionID: sess.ID, ProjectID: proj.ID, Runner: runner, Mode: bgprocess.JobModeBackground,
		Request: hostcmd.Request{
			Launch:     exec.HostLaunch("outside-folder command"),
			ProjectDir: outsideDir,
			Stages:     []exec.Stage{{Name: "sleep", Args: []string{"30"}}},
		},
	})
	testutil.FailErr(t, "start outside-folder background command", err)

	// Guarded delete must see and count the command running outside the project's folders.
	res1 := postProjectRemovalAndWait(t, h, proj.ID, removalDigestReq{
		OperationID:      uuid.NewString(),
		RemoveExtensions: []string{},
		Force:            false,
	})
	if res1.FailureCode != string(wire.ApiErrorCodeRootBusy) || res1.DependentsDigest == "" || len(res1.BackgroundProcesses) != 1 || res1.BackgroundProcesses[0].ProcessID != outsideHandle {
		t.Fatalf("guarded delete with outside-folder command = %+v, want root_busy + digest + process %s", res1, outsideHandle)
	}

	// Forced delete with the reviewed digest stops the outside-folder command and deletes the project.
	resFresh := postProjectRemovalAndWait(t, h, proj.ID, removalDigestReq{
		OperationID:      uuid.NewString(),
		RemoveExtensions: []string{},
		Force:            true,
		DependentsDigest: res1.DependentsDigest,
	})
	if resFresh.ProjectState != "deleted" || resFresh.FailureCode != "" {
		t.Fatalf("forced delete with outside-folder command = %+v, want deleted", resFresh)
	}
}

func TestProjectDeleteCoversPreparingChatFolderlessProjectAndMutationGateBusy(t *testing.T) {
	h := wiring.BuildForTest(t)
	ctx := t.Context()

	// 1. Folderless project with a preparing chat (WorkspaceRootID == "") and a
	// running worker must be listed, forced, and deleted.
	dir := t.TempDir()
	folderless, err := h.Server.Sources.Workspace.ProjectRegistry.Create(ctx, project.CreateParams{
		Name:  "Empty Project",
		Roots: []project.AttachRootParams{{Path: dir}},
	})
	testutil.FailErr(t, "create project", err)
	rootID := folderless.Roots[0].ID

	prepSess, err := h.Store.Sessions.CreateReserved(ctx, uuid.NewString(), wire.CreateSessionRequest{
		ProjectID: folderless.ID,
		Posture:   wire.SessionPostureBuild,
	}, folderless.ID, wire.SessionStatusPreparing, nil)
	testutil.FailErr(t, "create preparing session", err)

	_, err = h.Server.Sources.Workspace.ProjectRegistry.DetachRoot(project.WithForcedLifecycle(ctx), folderless.ID, rootID)
	testutil.FailErr(t, "detach last root", err)
	h.Sessions.Manager.ProjectControl.ReassignSessionsAfterRootDetach(ctx, folderless.ID, rootID, nil)

	_, err = h.Workers.Queue.Enqueue(ctx, wire.WorkerTask{
		Prompt:          "folderless-worker",
		Brief:           "folderless-worker",
		ID:              "job-folderless-1",
		ParentSessionID: prepSess.ID,
		ProjectID:       folderless.ID,
		AgentType:       "implementer",
		Status:          wire.WorkerStatusRunning,
		Scope:           &wire.TaskScope{Mode: wire.TaskScopeModeRead},
	})
	testutil.FailErr(t, "enqueue folderless worker", err)

	res1 := postProjectRemovalAndWait(t, h, folderless.ID, removalDigestReq{
		OperationID:      uuid.NewString(),
		RemoveExtensions: []string{},
		Force:            false,
	})
	if res1.FailureCode != string(wire.ApiErrorCodeRootBusy) || res1.DependentsDigest == "" || res1.ProjectState != "retained" {
		t.Fatalf("guarded delete of folderless project = %+v, want root_busy + digest + retained", res1)
	}
	if res1.Sessions < 1 || res1.Workers < 1 {
		t.Fatalf("guarded delete of folderless project counts = (sessions=%d, workers=%d), want >=1 each", res1.Sessions, res1.Workers)
	}

	res2 := postProjectRemovalAndWait(t, h, folderless.ID, removalDigestReq{
		OperationID:      uuid.NewString(),
		RemoveExtensions: []string{},
		Force:            true,
		DependentsDigest: res1.DependentsDigest,
	})
	if res2.ProjectState != "deleted" || res2.FailureCode != "" {
		t.Fatalf("forced delete of folderless project = %+v, want deleted", res2)
	}
	assertWorkerRowsDeleted(t, h, folderless.ID)

	// 2. Unlisted mutation-gate runtime without force returns structured root_busy with a digest.
	busyProj, err := h.Server.Sources.Workspace.ProjectRegistry.Create(ctx, project.CreateParams{Name: "Gate Busy Project"})
	testutil.FailErr(t, "create gate-busy project", err)
	releaseRuntime, err := h.Server.Sources.Workspace.MutationGate.BeginRuntime(busyProj.ID)
	testutil.FailErr(t, "begin runtime on gate", err)
	defer releaseRuntime()

	resBusy := postProjectRemovalAndWait(t, h, busyProj.ID, removalDigestReq{
		OperationID:      uuid.NewString(),
		RemoveExtensions: []string{},
		Force:            false,
	})
	if resBusy.FailureCode != string(wire.ApiErrorCodeRootBusy) || resBusy.DependentsDigest == "" || resBusy.ProjectState != "retained" {
		t.Fatalf("guarded delete with active mutation gate = %+v, want root_busy + digest + retained", resBusy)
	}

	// 3. Forced delete on an empty-list busy project waits for drain and can be canceled.
	waitOpID := uuid.NewString()
	waitBody, err := json.Marshal(removalDigestReq{
		OperationID:      waitOpID,
		RemoveExtensions: []string{},
		Force:            true,
		DependentsDigest: resBusy.DependentsDigest,
	})
	testutil.FailErr(t, "marshal waiting removal", err)
	postW := httptest.NewRecorder()
	postReq := AuthedRequest(t, http.MethodPost, "/v1/projects/"+busyProj.ID+"/removals", bytes.NewReader(waitBody))
	postReq.Header.Set("Content-Type", "application/json")
	h.Server.ServeHTTP(postW, postReq)
	if postW.Code != http.StatusAccepted {
		t.Fatalf("POST waiting removal status = %d, want 202; body=%s", postW.Code, postW.Body.String())
	}

	delW := httptest.NewRecorder()
	delReq := AuthedRequest(t, http.MethodDelete, "/v1/projects/"+busyProj.ID+"/removals/"+waitOpID, nil)
	h.Server.ServeHTTP(delW, delReq)
	if delW.Code != http.StatusOK {
		t.Fatalf("DELETE cancel waiting removal status = %d, want 200; body=%s", delW.Code, delW.Body.String())
	}

	deadline := time.Now().Add(10 * time.Second)
	var settled removalDigestResp
	for {
		getW := httptest.NewRecorder()
		h.Server.ServeHTTP(getW, AuthedRequest(t, http.MethodGet, "/v1/projects/"+busyProj.ID+"/removals/"+waitOpID, nil))
		if getW.Code != http.StatusOK {
			t.Fatalf("GET canceled removal status = %d, want 200; body=%s", getW.Code, getW.Body.String())
		}
		var next removalDigestResp
		testutil.FailErr(t, "decode canceled removal", json.Unmarshal(getW.Body.Bytes(), &next))
		settled = next
		if settled.Progress == nil && settled.ProjectState != "unknown" {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for canceled removal %s to settle: %+v", waitOpID, settled)
		}
		time.Sleep(25 * time.Millisecond)
	}
	if settled.ProjectState != "retained" || settled.FailureCode != "project_removal_canceled" {
		t.Fatalf("canceled waiting removal = %+v, want retained + project_removal_canceled", settled)
	}

	// 4. Canceling an already-finished operation returns 409, not 200.
	delAgainW := httptest.NewRecorder()
	h.Server.ServeHTTP(delAgainW, AuthedRequest(t, http.MethodDelete, "/v1/projects/"+busyProj.ID+"/removals/"+waitOpID, nil))
	if delAgainW.Code != http.StatusConflict {
		t.Fatalf("DELETE already-finished removal status = %d, want 409; body=%s", delAgainW.Code, delAgainW.Body.String())
	}
}
